package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"golang.org/x/crypto/ssh"
)

func TestMain(m *testing.M) {
	if os.Getenv("SANDBOXCTL_MANAGED_SSH_TEST_PROCESS") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fixtureSSHSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func fixtureSSHPublicKey(t *testing.T) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(fixtureSSHSigner(t).PublicKey())))
}

func fixtureAliasKey(w http.ResponseWriter, r *http.Request, linked *atomic.Pointer[string]) {
	if r.URL.Query().Get("purpose") != "aliases" {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodPut {
		var key struct {
			Public string `json:"public_key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&key); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		linked.Store(&key.Public)
	}
	if key := linked.Load(); key != nil {
		fmt.Fprintf(w, `{"public_key":%q}`, *key)
	} else {
		http.NotFound(w, r)
	}
}

func serveCreateTerminal(t *testing.T, w http.ResponseWriter, r *http.Request, output string, code int, echo bool) {
	t.Helper()
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{terminalProtocol}})
	if err != nil {
		t.Error(err)
		return
	}
	defer ws.CloseNow()
	var request struct{ User string }
	if err := wsjson.Read(r.Context(), ws, &request); err != nil || request.User != "pock" {
		t.Errorf("terminal user %q: %v", request.User, err)
		return
	}
	_ = wsjson.Write(r.Context(), ws, terminalFrame{Type: "ready"})
	if echo {
		for {
			var frame terminalInput
			if err := wsjson.Read(r.Context(), ws, &frame); err != nil {
				t.Error(err)
				return
			}
			output += string(frame.Data)
			if frame.EOF {
				break
			}
		}
	}
	_ = ws.Write(r.Context(), websocket.MessageBinary, []byte(output))
	_ = wsjson.Write(r.Context(), ws, terminalFrame{Type: "exit", ExitCode: &code})
}

func serveManagedFixtureSSHPeer(conn *net.TCPConn, config *ssh.ServerConfig, transferDir string) error {
	sshConn, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return err
	}
	defer sshConn.Close()
	go ssh.DiscardRequests(requests)
	incoming, ok := <-channels
	if !ok || incoming.ChannelType() != "session" {
		return errors.New("client did not open an SSH session")
	}
	channel, session, err := incoming.Accept()
	if err != nil {
		return err
	}
	defer channel.Close()
	req, ok := <-session
	if !ok {
		return errors.New("client did not submit an SSH request")
	}
	var remote struct{ Command string }
	if err := ssh.Unmarshal(req.Payload, &remote); err != nil {
		return err
	}
	var transfer *exec.Cmd
	status := uint32(17)
	switch {
	case req.Type == "exec" && remote.Command == "test":
	case req.Type == "subsystem" && remote.Command == "sftp":
		transfer = exec.Command(fixtureSFTPServer(), "-d", transferDir)
	case req.Type == "exec" && strings.HasPrefix(remote.Command, "rsync --server "):
		args := strings.Fields(remote.Command)[1:]
		if args[len(args)-1] != filepath.Join(transferDir, "rsync-copy") {
			return errors.New("unexpected rsync target")
		}
		transfer = exec.Command("rsync", args...)
	default:
		return fmt.Errorf("unexpected SSH session %s: %s", req.Type, remote.Command)
	}
	if err := req.Reply(true, nil); err != nil {
		return err
	}
	if transfer == nil {
		if _, err := io.WriteString(channel, "managed\n"); err != nil {
			return err
		}
	} else {
		stdin, input, err := os.Pipe()
		if err != nil {
			return err
		}
		defer stdin.Close()
		defer input.Close()
		// rsync can finish while the SSH client keeps its input channel open.
		// Let the child own a native pipe so Wait only joins its output writers.
		go func() {
			_, _ = io.Copy(input, channel)
			_ = input.Close()
		}()
		transfer.Stdin, transfer.Stdout, transfer.Stderr = stdin, channel, channel.Stderr()
		transfer.Dir = transferDir
		transfer.WaitDelay = 5 * time.Second
		if err := transfer.Run(); err != nil {
			return err
		}
		status = 0
	}
	if _, err := channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status})); err != nil {
		return err
	}
	if err := channel.Close(); err != nil {
		return err
	}
	if err := conn.CloseWrite(); err != nil {
		return err
	}
	_ = sshConn.Wait()
	return nil
}

func fixtureSFTPServer() string {
	for _, path := range []string{"/usr/lib/openssh/sftp-server", "/usr/libexec/sftp-server"} {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

func TestManagedOpenSSHAliasAfterCreate(t *testing.T) {
	stockSSH, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("stock OpenSSH not installed")
	}
	const token = "managed-ssh-fixture"
	t.Setenv("SANDBOX_URL", "")
	t.Setenv("SANDBOX_TOKEN", "")
	t.Setenv("SANDBOX_CA_FILE", "")
	t.Setenv("SANDBOX_PROFILE", "")
	t.Setenv("SANDBOXCTL_MANAGED_SSH_TEST_PROCESS", "1")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	profile := filepath.Join(root, "local profile")
	sshConfig := filepath.Join(root, "my ssh", "config")
	transferDir := filepath.Join(root, "transfer")
	if err := os.Mkdir(transferDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Dir(sshConfig), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sshConfig, []byte("# existing settings\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SANDBOXCTL_CONFIG_DIR", profile)
	host := fixtureSSHSigner(t)

	var created, failList atomic.Bool
	var writes, inventoryReads atomic.Int32
	var firstPublicKey atomic.Pointer[string]
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	config := &ssh.ServerConfig{PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if linked := firstPublicKey.Load(); linked == nil || conn.User() != "pock" || *linked != strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) {
			return nil, errors.New("wrong device key")
		}
		return nil, nil
	}}
	config.AddHostKey(host)
	go func() {
		for {
			peer, err := listener.AcceptTCP()
			if err != nil {
				return
			}
			go func() { defer peer.Close(); _ = serveManagedFixtureSSHPeer(peer, config, transferDir) }()
		}
	}()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("wrong credentials at %s", r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/templates":
			fmt.Fprint(w, `{"items":[{"template_id":"system","spec":{"boot_mode":"system"}}]}`)
		case "GET /v1/runtime-profiles":
			fmt.Fprint(w, `{"items":[{"runtime_instance_id":"local","capabilities":{"boot.system":{"supported":true}}}]}`)
		case "GET /v1/control":
			_, _ = io.WriteString(w, `{"control_epoch":"epoch"}`)
		case "GET /v1/ssh-endpoints":
			if failList.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			items := `[]`
			if created.Load() {
				items = fmt.Sprintf(`[{"machine_id":"m_exact","name":"myapp","hostname":"myapp.ssh.example.test","port":%d,"host_key":%q}]`, listener.Addr().(*net.TCPAddr).Port, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(host.PublicKey()))))
			}
			fmt.Fprintf(w, `{"enabled":true,"device":true,"items":%s}`, items)
		case "GET /v1/account/ssh-key":
			if linked := firstPublicKey.Load(); linked != nil {
				fmt.Fprintf(w, `{"public_key":%q}`, *linked)
			} else {
				http.NotFound(w, r)
			}
		case "PUT /v1/account/ssh-key":
			var key struct {
				Public string `json:"public_key"`
			}
			if err := json.NewDecoder(r.Body).Decode(&key); err != nil {
				t.Error(err)
				return
			}
			firstPublicKey.Store(&key.Public)
			fmt.Fprintf(w, `{"public_key":%q}`, key.Public)
		case "GET /v1/events":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ": heartbeat\n\n")
			if err := http.NewResponseController(w).Flush(); err == nil {
				<-r.Context().Done()
			}
		case "GET /v1/machines":
			inventoryReads.Add(1)
			if failList.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `{"items":[{"machine_id":"m_exact","name":"myapp"}]}`)
		case "POST /v1/machines":
			writes.Add(1)
			created.Store(true)
			_, _ = io.WriteString(w, `{"kind":"create","operation_id":"op_create","state":"succeeded","effect":"applied"}`)
		case "GET /v1/operations/op_create/wait":
			_, _ = io.WriteString(w, `{"kind":"create","operation_id":"op_create","state":"succeeded","effect":"applied"}`)
		case "GET /v1/machines/m_exact":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"machine_id": "m_exact",
				"capabilities": map[string]any{managedSSHCapabilityName: map[string]any{
					"status": "supported", "constraints": map[string]bool{"manage_allowed": true},
				}},
				"binding": map[string]any{"guest_management_evidence": map[string]any{
					"ssh_ready": true, "ssh_host_key": string(ssh.MarshalAuthorizedKey(host.PublicKey())),
				}},
			})
		case "GET /v1/machines/m_exact/ssh-tunnel":
			if r.Header.Get("Sec-WebSocket-Protocol") == terminalProtocol {
				if r.URL.Query().Get("managed") != "1" || r.Header.Get("Authorization") != "Bearer "+token {
					t.Error("missing managed admission")
				}
				ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{terminalProtocol}})
				if err != nil {
					t.Error(err)
					return
				}
				defer ws.CloseNow()
				var request struct {
					Argv []string
					TTY  bool
				}
				if err := wsjson.Read(r.Context(), ws, &request); err != nil || len(request.Argv) != 1 || request.Argv[0] != "test" || request.TTY {
					t.Errorf("managed command: %+v, %v", request, err)
					return
				}
				_ = wsjson.Write(r.Context(), ws, terminalFrame{Type: "ready"})
				var data terminalInput
				if err := wsjson.Read(r.Context(), ws, &data); err != nil || !data.EOF {
					t.Errorf("stdin EOF: %+v, %v", data, err)
					return
				}
				_ = ws.Write(r.Context(), websocket.MessageBinary, []byte("managed\n"))
				code := 17
				_ = wsjson.Write(r.Context(), ws, terminalFrame{Type: "exit", ExitCode: &code})
				return
			}
			t.Error("unexpected non-terminal protocol")
			http.Error(w, "terminal protocol required", http.StatusBadRequest)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cli := func(stdin string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Stdin = strings.NewReader(stdin)
		return cmd.CombinedOutput()
	}
	if out, err := cli(token+"\n", "login", "--url", server.URL, "--token-stdin", "--ssh-config", sshConfig); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}
	if out, err := cli("", "--json", "machines", "create", "myapp", "--template", "system"); err != nil || !json.Valid(out) {
		t.Fatalf("create: %v\n%s", err, out)
	}
	checkData, err := os.ReadFile(sshConfig)
	if err != nil || strings.Contains(string(checkData), token) || !strings.Contains(string(checkData), "# existing settings\n") {
		t.Fatalf("invalid OpenSSH Include: %v\n%s", err, checkData)
	}
	path := filepath.Join(profile, "managed-ssh.conf")
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "\n    User pock\n") || strings.Contains(string(data), token) || strings.Contains(string(data), "CertificateFile") || strings.Contains(string(data), "Match ") {
		t.Fatalf("invalid managed SSH config: %v\n%s", err, data)
	}
	keyFiles, err := os.ReadDir(filepath.Join(profile, "profiles", "default", "ssh"))
	if err != nil || len(keyFiles) != 2 || keyFiles[0].Name() != ".credentials.lock" || keyFiles[1].Name() != "ssh-ed25519" {
		t.Fatalf("unexpected profile identity files: %v, %v", keyFiles, err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		_ = exec.CommandContext(cleanup, binary, "daemon", "stop").Run()
	})
	if out, err := cli("", "--json", "daemon", "start"); err != nil || !strings.Contains(string(out), `"running":true`) {
		t.Fatalf("daemon did not start: %v %s", err, out)
	}
	if out, err := cli("", "--json", "daemon", "stop"); err != nil || !strings.Contains(string(out), `"running":false`) {
		t.Fatalf("daemon did not stop: %v %s", err, out)
	}
	if current, err := os.ReadFile(path); err != nil || string(current) != string(data) {
		t.Fatalf("daemon stop changed the managed Include: %v", err)
	}
	reads := inventoryReads.Load()
	check := exec.CommandContext(ctx, stockSSH, "-G", "-F", sshConfig, "myapp.pock")
	if out, err := check.Output(); err != nil || !strings.Contains(string(out), "\nuser pock\n") || !strings.Contains(string(out), "hostkeyalias pock-m_exact") || inventoryReads.Load() != reads {
		t.Fatalf("ssh -G did not resolve passively: %v\n%s", err, out)
	}
	cmd := exec.CommandContext(ctx, stockSSH, "-q", "-F", sshConfig, "-o", "HostName=127.0.0.1", "myapp.pock", "test")
	cmd.Env = append(os.Environ(), "SANDBOX_URL=http://127.0.0.1:1", "SANDBOX_TOKEN=wrong")
	out, err := cmd.Output()
	var remote *exec.ExitError
	if !errors.As(err, &remote) || remote.ExitCode() != 17 || string(out) != "managed\n" {
		t.Fatalf("stock OpenSSH: %v\n%s", err, out)
	}
	direct, err := cli("", "ssh", "myapp", "--", "test")
	if !errors.As(err, &remote) || remote.ExitCode() != 17 || string(direct) != "managed\n" {
		t.Fatalf("direct managed SSH: %v\n%s", err, direct)
	}
	source := filepath.Join(root, "source")
	const content = "file transfer through a stopped daemon's SSH Include\n"
	if err := os.WriteFile(source, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	transfers := []struct {
		name, target string
		args         []string
		available    bool
	}{
		{"scp", "scp-copy", []string{"-q", "-F", sshConfig, "-o", "HostName=127.0.0.1", source, "myapp.pock:" + filepath.Join(transferDir, "scp-copy")}, fixtureSFTPServer() != ""},
		{"rsync", "rsync-copy", []string{"-e", fmt.Sprintf("%s -o HostName=127.0.0.1 -F '%s'", stockSSH, sshConfig), source, "myapp.pock:" + filepath.Join(transferDir, "rsync-copy")}, true},
	}
	for _, transfer := range transfers {
		binary, err := exec.LookPath(transfer.name)
		if err != nil || !transfer.available {
			t.Logf("%s unavailable", transfer.name)
			continue
		}
		cmd := exec.CommandContext(ctx, binary, transfer.args...)
		if out, err := cmd.Output(); err != nil || len(out) != 0 {
			var failed *exec.ExitError
			if errors.As(err, &failed) {
				t.Logf("%s stderr: %s", transfer.name, failed.Stderr)
			}
			t.Fatalf("%s via stopped daemon Include: %v %s", transfer.name, err, out)
		}
		if got, err := os.ReadFile(filepath.Join(transferDir, transfer.target)); err != nil || string(got) != content {
			t.Fatalf("%s copied incorrect bytes: %v %q", transfer.name, err, got)
		}
		t.Logf("stock %s completed through the Include after daemon stop", transfer.name)
	}
	failList.Store(true)
	cmd = exec.CommandContext(ctx, binary, "--json", "operations", "wait", "op_create")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err = cmd.Output()
	if err != nil || !json.Valid(out) || !json.Valid([]byte(stderr.String())) || !strings.Contains(stderr.String(), "warning") || writes.Load() != 1 {
		t.Fatalf("failed alias refresh altered the receipt: err=%v stdout=%q stderr=%q creates=%d", err, out, stderr.String(), writes.Load())
	}
}
func TestExplicitTokenDoesNotAdoptProfileOrigin(t *testing.T) {
	c := &client{origin: "https://127.0.0.1:8443", token: "explicit", useProfiles: true, profileName: "default", configDir: t.TempDir()}
	profile, err := c.profileDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateDirectory(profile); err != nil {
		t.Fatal(err)
	}
	if err := writePrivate(filepath.Join(profile, "profile.json"), []byte(`{"origin":"https://saved.example","token":"saved"}`)); err != nil {
		t.Fatal(err)
	}
	if err := c.setup(); err != nil {
		t.Fatal(err)
	}
	if c.base.Host != "127.0.0.1:8443" || c.token != "explicit" {
		t.Fatalf("explicit token directed to %s", c.base)
	}
}

func TestManagedSSHSelectionRequiresDefiniteEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, body       string
		status           int
		managed, failure bool
	}{
		{"supported", `{"machine_id":"m_exact","capabilities":{"access.managed_ssh":{"status":"supported","constraints":{"manage_allowed":true}}}}`, 200, true, false},
		{"unsupported", `{"machine_id":"m_exact","capabilities":{"access.managed_ssh":{"status":"unsupported","constraints":{"manage_allowed":true}}}}`, 200, false, false},
		{"older machine view", `{"machine_id":"m_exact"}`, 200, false, false},
		{"unexpected machine", `{"machine_id":"m_other"}`, 200, false, true},
		{"support unknown", `{"machine_id":"m_exact","capabilities":{"access.managed_ssh":{"status":"unknown","constraints":{"manage_allowed":true}}}}`, 200, false, true},
		{"permission unknown", `{"machine_id":"m_exact","capabilities":{"access.managed_ssh":{"status":"unsupported"}}}`, 200, false, true},
		{"permission denied", `{"machine_id":"m_exact","capabilities":{"access.managed_ssh":{"status":"unsupported","constraints":{"manage_allowed":false}}}}`, 200, false, true},
		{"unauthorized request", `{"error":{"code":"PERMISSION_DENIED","effect":"none"}}`, 403, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/machines/m_exact" || r.URL.Query().Get("view") != "ssh" || r.Header.Get("Authorization") != "Bearer fixture" {
					t.Errorf("unexpected machine read: %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			c := &client{origin: server.URL, token: "fixture"}
			details, err := c.readSSHMachine(context.Background(), "m_exact")
			var managed bool
			var pin string
			if err == nil {
				managed, pin, err = details.managedSSH()
			}
			if managed != tc.managed || pin != "" || (err != nil) != tc.failure {
				t.Fatalf("managed=%v, error=%v", managed, err)
			}
		})
	}
}

func TestSSHWakeHint(t *testing.T) {
	for _, tc := range []struct {
		state, name string
		flags       []string
		wantErr     string
	}{
		{"hibernated", "myapp", nil, "Waking machine myapp…\n"},
		{"standby", "myapp", nil, "Waking machine myapp…\n"},
		{"standby", "unsafe\nname", nil, "Waking machine m_exact…\n"},
		{"running", "myapp", nil, ""},
		{"unknown", "myapp", nil, ""},
		{"hibernated", "myapp", []string{"--json"}, ""},
	} {
		t.Run(tc.state+strings.Join(tc.flags, ""), func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/machines/m_exact" || r.URL.Query().Get("view") != "ssh" {
					t.Errorf("unexpected SSH discovery: %s", r.URL)
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"machine_id": "m_exact", "power_state": tc.state, "name": tc.name})
			})
			args := append([]string{"ssh", "m_exact"}, tc.flags...)
			out, stderr, code := runCLI(t, handler, args, nil)
			if code == 0 || out != "" || !strings.HasPrefix(stderr, tc.wantErr) || !strings.Contains(stderr, "managed SSH is not supported") {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, stderr)
			}
		})
	}
}

const managedMachineView = `{"machine_id":"m_test","name":"box","power_state":"running","capabilities":{"access.managed_ssh":{"status":"supported","constraints":{"manage_allowed":true}}},%s}`
const guestConnectionFailure = "runtime unavailable: Guest Agent streaming connection failed"

func TestConnectWaitsForGuestAndRetriesAdmission(t *testing.T) {
	for _, jsonOutput := range []bool{false, true} {
		t.Run(fmt.Sprintf("json=%v", jsonOutput), func(t *testing.T) {
			var reads, attempts atomic.Int32
			wantUser := "pock"
			if jsonOutput {
				wantUser = "root"
			}
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/machines/m_test":
					if r.URL.Query().Get("view") != "ssh" {
						t.Errorf("unexpected view %s", r.URL)
					}
					field := `"guest_management_status":"starting"`
					if reads.Add(1) == 3 {
						field = `"health":{"guest_management":"ready"}`
					}
					fmt.Fprintf(w, managedMachineView, field)
				case "/v1/machines/m_test/ssh-tunnel":
					if reads.Load() != 3 || r.URL.Query().Get("managed") != "1" {
						t.Errorf("premature or unmanaged handshake: %s after %d reads", r.URL, reads.Load())
					}
					n := attempts.Add(1)
					if n == 1 {
						w.WriteHeader(http.StatusServiceUnavailable)
						fmt.Fprintf(w, `{"error":{"code":"RUNTIME_UNAVAILABLE","message":%q}}`, guestConnectionFailure)
						return
					}
					ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{terminalProtocol}})
					if err != nil {
						t.Error(err)
						return
					}
					defer ws.CloseNow()
					var request struct {
						Argv []string
						User string
					}
					if err := wsjson.Read(r.Context(), ws, &request); err != nil || strings.Join(request.Argv, " ") != "cat" || request.User != wantUser {
						t.Errorf("request %v, %v", request, err)
						return
					}
					if n == 2 {
						frame := terminalFrame{Type: "error", Message: guestConnectionFailure}
						if jsonOutput {
							frame.Code = "RUNTIME_UNAVAILABLE"
						}
						_ = wsjson.Write(r.Context(), ws, frame)
						return
					}
					if err := wsjson.Write(r.Context(), ws, terminalFrame{Type: "ready"}); err != nil {
						t.Error(err)
						return
					}
					for {
						var input terminalInput
						if err := wsjson.Read(r.Context(), ws, &input); err != nil {
							t.Error(err)
							return
						}
						if len(input.Data) > 0 {
							_ = ws.Write(r.Context(), websocket.MessageBinary, input.Data)
						}
						if input.EOF {
							break
						}
					}
					exit := 0
					_ = wsjson.Write(r.Context(), ws, terminalFrame{Type: "exit", ExitCode: &exit})
				default:
					t.Errorf("unexpected request %s", r.URL)
					http.NotFound(w, r)
				}
			})
			args := []string{"connect", "m_test", "--", "cat"}
			wantHint := "Waiting for box to be ready…\n"
			if jsonOutput {
				args = []string{"--json", "connect", "m_test", "--user", "root", "--", "cat"}
				wantHint = ""
			}
			out, stderr, code := runCLI(t, handler, args, strings.NewReader("once\n"))
			if code != 0 || reads.Load() != 3 || attempts.Load() != 3 || out != "once\n" || stderr != wantHint {
				t.Fatalf("exit=%d reads=%d attempts=%d stdout=%q stderr=%q", code, reads.Load(), attempts.Load(), out, stderr)
			}
		})
	}
}

func TestConnectDoesNotReplay(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		ready   bool
		message string
	}{
		{"unauthorized", 401, false, "unauthorized"}, {"forbidden", 403, false, "forbidden"},
		{"missing", 404, false, "missing"}, {"conflict", 409, false, "conflict"},
		{"lost acknowledgement", 0, false, "the command may have started"},
		{"legacy ambiguous failure", 0, false, guestConnectionFailure},
		{"disconnect before ready", 0, false, ""},
		{"after ready", 0, true, guestConnectionFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts, fullReads atomic.Int32
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/machines/m_test" {
					if tc.name == "legacy ambiguous failure" && r.URL.Query().Get("view") == "ssh" {
						fmt.Fprintf(w, managedMachineView, `"health":{}`)
						return
					}
					if r.URL.Query().Get("view") == "" {
						fullReads.Add(1)
					}
					fmt.Fprintf(w, managedMachineView, `"guest_management_status":"ready"`)
					return
				}
				if attempts.Add(1) > 1 {
					http.Error(w, "unexpected replay", 400)
					return
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					fmt.Fprintf(w, `{"error":{"code":"RUNTIME_UNAVAILABLE","message":%q}}`, tc.message)
					return
				}
				ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{terminalProtocol}})
				if err != nil {
					t.Error(err)
					return
				}
				defer ws.CloseNow()
				var request map[string]any
				if err := wsjson.Read(r.Context(), ws, &request); err != nil {
					t.Error(err)
					return
				}
				if tc.ready {
					_ = wsjson.Write(r.Context(), ws, terminalFrame{Type: "ready"})
				}
				if tc.message != "" {
					_ = wsjson.Write(r.Context(), ws, terminalFrame{Type: "error", Message: tc.message})
				}
			})
			_, stderr, code := runCLI(t, handler, []string{"connect", "m_test", "--", "test"}, strings.NewReader(""))
			if code == 0 || attempts.Load() != 1 || !strings.Contains(stderr, tc.message) {
				t.Fatalf("exit=%d attempts=%d stderr=%q", code, attempts.Load(), stderr)
			}
			if (fullReads.Load() == 1) != (tc.name == "legacy ambiguous failure") {
				t.Fatalf("full machine reads=%d", fullReads.Load())
			}
		})
	}
}

func TestConnectCancellation(t *testing.T) {
	for _, status := range []string{"starting", "ready"} {
		t.Run(status, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var reads, attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/machines/m_test" {
					reads.Add(1)
					fmt.Fprintf(w, managedMachineView, fmt.Sprintf(`"guest_management_status":%q`, status))
					if status == "ready" {
						return
					}
				} else {
					attempts.Add(1)
					w.WriteHeader(http.StatusServiceUnavailable)
				}
				time.AfterFunc(50*time.Millisecond, cancel)
			}))
			defer server.Close()
			root, _ := rootCommand()
			root.SetArgs([]string{"--url", server.URL, "--token", "fixture", "connect", "m_test"})
			err := root.ExecuteContext(ctx)
			wantAttempts := int32(0)
			if status == "ready" {
				wantAttempts = 1
			}
			if !errors.Is(err, context.Canceled) || reads.Load() < 1 || attempts.Load() != wantAttempts {
				t.Fatalf("reads=%d attempts=%d err=%v", reads.Load(), attempts.Load(), err)
			}
		})
	}
}
