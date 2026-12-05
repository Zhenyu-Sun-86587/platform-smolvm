package platformapi

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
)

type managedSSHTunnelRuntime struct {
	rt.Adapter
	rt.NativeGuestControl
}

func (managedSSHTunnelRuntime) LifecycleWorkerSocket() string { return "/unused-managed-ssh-test.sock" }

func managedSSHTunnelFixture(t *testing.T) (*Server, auth.Principal) {
	return managedSSHTunnelFixtureWithRuntime(t, managedSSHTunnelRuntime{})
}

func managedSSHTunnelFixtureWithRuntime(t *testing.T, adapter rt.Adapter) (*Server, auth.Principal) {
	t.Helper()
	ctx := context.Background()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	conf := config.Defaults()
	conf.StateDir = t.TempDir()
	conf.API.PublicOrigin = "https://sandbox.test"
	route := rt.BundleRoute{InstanceID: "serve", BundleID: "bundle"}
	runtimes := rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{route: adapter})
	s := New(lifecycle.New(db, runtimes, conf), &snapshots.Catalog{DB: db}, nil)
	owner, err := s.Auth.Bootstrap(ctx, "owner", "fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	if err = db.EnsureTemplate(ctx, registry.Template{ID: "system", Name: "System", Version: 1,
		ImageDigest: "sha256:" + strings.Repeat("1", 64), Spec: json.RawMessage(`{"boot_mode":"system","root_generation_id":"root","managed_ssh":true}`)}); err != nil {
		t.Fatal(err)
	}
	if err = db.RegisterRuntime(ctx, route, "test-socket", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err = db.DB().ExecContext(ctx, `INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES ('m_managed_ssh','Machine','system',1,1,'running','{}','{}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,
			runtime_instance_id,runtime_bundle_id,runtime_instance_object_id,execution_epoch,incarnation_id,power_state)
		VALUES ('binding','m_managed_ssh',1,'vm','current','task-ns','digest','serve','bundle','native-vm',4,'vmm-4','hibernated');
		UPDATE machines SET current_binding_id='binding' WHERE id='m_managed_ssh'`); err != nil {
		t.Fatal(err)
	}
	fixtureOwnsMachines(t, db, "m_managed_ssh")
	return s, owner
}

func managedSSHTunnelToken(t *testing.T, s *Server, owner auth.Principal, label, scope string) string {
	t.Helper()
	ctx := context.Background()
	tx, err := s.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, token, err := s.Auth.IssueTokenTx(ctx, tx, owner, label, auth.Scope{Access: scope, MachineID: "m_managed_ssh"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return token
}

func TestManagedSSHTunnelRejectsInvalidAdmissionsBeforeAccess(t *testing.T) {
	s, owner := managedSSHTunnelFixture(t)
	manage := managedSSHTunnelToken(t, s, owner, "manage", auth.AccessManage)
	tunnel := managedSSHTunnelToken(t, s, owner, "tunnel", auth.AccessTunnel)
	const path = "/v1/machines/m_managed_ssh/ssh-tunnel"
	call := func(query, bearer string, upgrade bool, status int, reason string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path+query, nil)
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		if reason == "MANAGED_SSH_PROFILE_REQUIRED" {
			r.Header.Set(managedSSHKeyHeader, testManagedPublicKey)
		}
		if upgrade {
			r.Header.Set("Upgrade", "websocket")
			r.Header.Set("Sec-WebSocket-Protocol", managedSSHProtocol)
		}
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, r)
		if w.Code != status || reason != "" && !strings.Contains(w.Body.String(), reason) {
			t.Fatalf("%s gave %d %s, want %d %s", query, w.Code, w.Body.String(), status, reason)
		}
	}
	call("?managed=1", "", true, http.StatusUnauthorized, "UNAUTHENTICATED")
	call("?managed=1", tunnel, true, http.StatusForbidden, "PERMISSION_DENIED")
	call("?managed=1&managed=0", manage, true, http.StatusBadRequest, "INVALID_ARGUMENT")
	call("?managed=1", manage, true, http.StatusBadRequest, "INVALID_ARGUMENT")
	call("", tunnel, false, http.StatusNotFound, "NOT_FOUND")

	ctx := context.Background()
	if _, err := s.DB.DB().ExecContext(ctx, `INSERT INTO services(id,machine_id,name,revision,kind,guest_port,readiness_json,access_json,enabled)
		VALUES ('published','m_managed_ssh','Published SSH',1,'ssh',2201,'{}','{"private":true}',1)`); err != nil {
		t.Fatal(err)
	}
	call("", tunnel, false, http.StatusBadRequest, "INVALID_ARGUMENT")
	call("?managed=1", tunnel, true, http.StatusForbidden, "PERMISSION_DENIED")
	call("?managed=1", manage, true, http.StatusBadRequest, "INVALID_ARGUMENT")
	if _, err := s.DB.DB().ExecContext(ctx, "UPDATE services SET enabled=0,revision=2 WHERE id='published'"); err != nil {
		t.Fatal(err)
	}
	call("", tunnel, false, http.StatusNotFound, "NOT_FOUND")
	call("?managed=1", manage, true, http.StatusBadRequest, "INVALID_ARGUMENT")

	// A non-managed profile fails even if an SSH service happens to be present.
	if _, err := s.DB.DB().ExecContext(ctx, `UPDATE templates SET spec_json=json_remove(spec_json,'$.managed_ssh') WHERE id='system'`); err != nil {
		t.Fatal(err)
	}
	call("?managed=1", manage, true, http.StatusConflict, "MANAGED_SSH_PROFILE_REQUIRED")
	var count int
	if err := s.DB.ReadDB().QueryRowContext(ctx, "SELECT count(*) FROM operations").Scan(&count); err != nil || count != 0 {
		t.Fatalf("ineligible or unauthorized access dispatched an operation: %d, %v", count, err)
	}
}

func TestManagedSSHStreamRejectsChangedExecutionAndRevokedCredential(t *testing.T) {
	s, owner := managedSSHTunnelFixture(t)
	ctx := context.Background()
	bearer := managedSSHTunnelToken(t, s, owner, "stream", auth.AccessManage)
	p, err := s.Auth.Authenticate(ctx, bearer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB.DB().ExecContext(ctx, "UPDATE runtime_bindings SET power_state='running' WHERE id='binding'"); err != nil {
		t.Fatal(err)
	}
	before, _, err := s.managedSSHBinding(ctx, "m_managed_ssh")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.checkManagedSSHExecution(ctx, p, before, "unverified host key"); !errors.Is(err, registry.ErrGeneration) {
		t.Fatalf("unverified SSH evidence admitted: %v", err)
	}
	private, public, err := s.SSHHostKey(before.MachineID)
	clear(private)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.checkManagedSSHExecution(ctx, p, before, strings.TrimSpace(string(public))); err != nil {
		t.Fatalf("managed pin required published listener evidence: %v", err)
	}
	if _, err = s.DB.DB().ExecContext(ctx, "UPDATE runtime_bindings SET execution_epoch=5,incarnation_id='vmm-5' WHERE id='binding'"); err != nil {
		t.Fatal(err)
	}
	newBinding, err := s.currentManagedSSHBinding(ctx, before)
	if err != nil || newBinding.ExecutionEpoch != 5 {
		t.Fatalf("binding-scope check never observed the next epoch: %+v, %v", newBinding.ExecutionRef(), err)
	}
	if err = s.checkManagedSSHExecution(ctx, p, before, "old host key"); !errors.Is(err, registry.ErrGeneration) {
		t.Fatalf("changed incarnation admitted into original tunnel: %v", err)
	}
	if _, err = s.DB.DB().ExecContext(ctx, "UPDATE credentials SET revoked_at=? WHERE id=?", time.Now().UnixMilli(), p.CredentialID); err != nil {
		t.Fatal(err)
	}
	if err = s.checkManagedSSHExecution(ctx, p, newBinding, "key"); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("revoked credential survived tunnel reauthorization: %v", err)
	}
}

const testManagedPublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

func TestManagedSSHWaitsForClaimedIdentity(t *testing.T) {
	s, _ := managedSSHTunnelFixture(t)
	ctx := t.Context()
	if _, err := s.DB.DB().ExecContext(ctx, "UPDATE runtime_bindings SET power_state='running' WHERE id='binding'"); err != nil {
		t.Fatal(err)
	}
	b, err := s.DB.GetBinding(ctx, "binding")
	if err != nil {
		t.Fatal(err)
	}
	observe := func(ref rt.ExecutionRef, hostname string) {
		t.Helper()
		err := s.DB.ObserveMachine(ctx, b.ID, registry.Observation{
			GuestManagementStatus: "ready",
			GuestManagementEvidence: lifecycle.JSON(map[string]any{
				"ssh_execution": ref, "hostname": hostname,
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	stale := b.ExecutionRef()
	stale.ExecutionEpoch--
	observe(stale, "machine")
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.awaitManagedSSHIdentity(wait, b) }()
	for _, hostname := range []string{"", "pool-child"} {
		if hostname != "" {
			observe(b.ExecutionRef(), hostname)
		}
		select {
		case err := <-done:
			t.Fatalf("admitted stale or incomplete identity: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	observe(b.ExecutionRef(), "machine")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestManagedSSHAcceptsExactlyOnePlainCanonicalPublicKey(t *testing.T) {
	for _, candidates := range [][]string{
		nil,
		{testManagedPublicKey, testManagedPublicKey},
		{testManagedPublicKey + " comment"},
		{"restrict " + testManagedPublicKey},
		{testManagedPublicKey + "\n"},
		{strings.Replace(testManagedPublicKey, "AAAA", "AA%!", 1)},
		{testManagedPublicKey},
	} {
		_, err := managedSSHUserKey(http.Header{http.CanonicalHeaderKey(managedSSHKeyHeader): candidates})
		want := len(candidates) == 1 && candidates[0] == testManagedPublicKey
		if (err == nil) != want {
			t.Fatalf("%q: %v", candidates, err)
		}
	}
}

func TestManagedSSHTerminalAgentStream(t *testing.T) {
	for _, mode := range []string{"pipe", "pty", "dev-pipe", "default-login", "root-login", "invalid-user", "revoke", "disconnect", "stale-pin", "revoke-during-handshake", "agent-starting", "lost-start-ack"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			agent, peer := net.Pipe()
			defer peer.Close()
			var revoked atomic.Bool
			finished := make(chan error, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer agent.Close()
				conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{terminalProtocol}})
				if err != nil {
					finished <- err
					return
				}
				defer conn.CloseNow()
				finished <- serveSSHTerminal(r.Context(), conn, agent, map[string]string{bridgeSourceEnv: "opaque-device-proof"}, "pin", func(context.Context) error {
					if revoked.Load() {
						return auth.ErrUnauthenticated
					}
					return nil
				})
			}))
			defer srv.Close()
			ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), &websocket.DialOptions{Subprotocols: []string{terminalProtocol}})
			if err != nil {
				t.Fatal(err)
			}
			defer ws.CloseNow()
			pin := "pin"
			if mode == "stale-pin" {
				pin = "old-key"
			}
			isTTY := mode == "pty" || mode == "default-login" || mode == "root-login"
			user := "root"
			argv := []string{"echo", "$HOME"}
			if mode == "dev-pipe" {
				user = "dev"
			}
			if mode == "default-login" {
				user = ""
			}
			if mode == "invalid-user" {
				user = "nobody"
			}
			if mode == "default-login" || mode == "root-login" {
				argv = nil
			}
			if err := wsjson.Write(ctx, ws, map[string]any{"user": user, "argv": argv, "tty": isTTY, "cols": 101, "rows": 50, "ssh_host_key": pin}); err != nil {
				t.Fatal(err)
			}
			if mode == "invalid-user" {
				if err := <-finished; !errors.Is(err, registry.ErrInvalid) {
					t.Fatal(err)
				}
				return
			}
			if mode == "stale-pin" {
				if err := <-finished; !errors.Is(err, registry.ErrGeneration) {
					t.Fatal(err)
				}
				return
			}
			read := func() map[string]any {
				t.Helper()
				var size uint32
				if err := binary.Read(peer, binary.BigEndian, &size); err != nil || size > 1<<20 {
					t.Fatalf("Agent size %d %v", size, err)
				}
				data := make([]byte, size)
				if _, err := io.ReadFull(peer, data); err != nil {
					t.Fatal(err)
				}
				var frame map[string]any
				if err := json.Unmarshal(data, &frame); err != nil {
					t.Fatal(err)
				}
				return frame
			}
			reply := func(v any) {
				t.Helper()
				data, err := json.Marshal(v)
				if err != nil {
					t.Fatal(err)
				}
				buf := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
				if _, err := peer.Write(append(buf, data...)); err != nil {
					t.Fatal(err)
				}
			}
			if read()["method"] != "ping" {
				t.Fatal("expected scoped Agent ping")
			}
			if mode == "revoke-during-handshake" {
				revoked.Store(true)
			}
			if mode == "agent-starting" {
				peer.Close()
				if err := <-finished; !errors.Is(err, rt.ErrUnavailable) {
					t.Fatalf("expected a transient pre-command error, got %v", err)
				}
				return
			}
			reply(map[string]any{"status": "pong", "version": 1, "capabilities": []string{rt.SystemExecStreamCapability}})
			if mode == "revoke-during-handshake" {
				if err := <-finished; !errors.Is(err, auth.ErrUnauthenticated) {
					t.Fatal(err)
				}
				var b [1]byte
				if _, err := peer.Read(b[:]); err != io.EOF {
					t.Fatalf("command after revocation: %v", err)
				}
				return
			}
			admit := read()
			session := admit["session"].(map[string]any)
			command := session["command"].([]any)
			last := "echo $HOME"
			if argv == nil {
				last = "-l"
			}
			switch script := command[2].(string); user {
			case "root":
				if script != rootSSHLogin {
					t.Fatal("unexpected root login", script)
				}
			case "dev":
				if !strings.HasSuffix(script, workspaceSSHLogin) || script == workspaceSSHLogin || command[4] != "dev" {
					t.Fatal("unexpected explicit dev login")
				}
			default:
				if script != workspaceSSHLogin || command[4] != "pock" {
					t.Fatal("unexpected default workspace login")
				}
			}
			if admit["method"] != "vm_exec_controlled" || command[len(command)-1] != last || (session["terminal"] != nil) != isTTY {
				t.Fatal(admit)
			}
			if !strings.Contains(string(lifecycle.JSON(session["env"])), "opaque-device-proof") {
				t.Fatal("missing device delegation")
			}
			if mode == "lost-start-ack" {
				peer.Close()
				if err := <-finished; err == nil || !strings.Contains(err.Error(), "command may have started") {
					t.Fatalf("ambiguous command start: %v", err)
				}
				return
			}
			reply(map[string]any{"status": "started"})
			var control map[string]any
			if err := wsjson.Read(ctx, ws, &control); err != nil || control["type"] != "ready" {
				t.Fatalf("ready %+v %v", control, err)
			}
			if mode == "revoke" || mode == "disconnect" {
				if mode == "disconnect" {
					ws.CloseNow()
				} else {
					revoked.Store(true)
				}
				peer.SetReadDeadline(time.Now().Add(3 * time.Second))
				var one [1]byte
				if _, err := peer.Read(one[:]); err != io.EOF {
					t.Fatalf("owned Agent connection: %v", err)
				}
				if err := <-finished; err == nil {
					t.Fatal("missing disconnect error")
				}
				return
			}
			if isTTY {
				if err := wsjson.Write(ctx, ws, terminalInput{Type: "resize", Rows: 35, Cols: 119}); err != nil {
					t.Fatal(err)
				}
				if f := read(); f["method"] != "resize" || f["cols"] != float64(119) {
					t.Fatal(f)
				}
			}
			data := []byte("pipe input")
			if isTTY {
				data = []byte{3}
			} // The Guest PTY line discipline handles VINTR.
			if err := wsjson.Write(ctx, ws, terminalInput{Type: "stdin", Seq: 1, Data: data, EOF: true}); err != nil {
				t.Fatal(err)
			}
			if f := read(); f["method"] != "stdin" || f["data"] == "" {
				t.Fatal(f)
			}
			if f := read(); f["method"] != "stdin" || f["data"] != "" {
				t.Fatal(f)
			}
			reply(map[string]any{"status": "stdout", "data": []byte("1")})
			if kind, raw, err := ws.Read(ctx); kind != websocket.MessageBinary || string(raw) != "1" || err != nil {
				t.Fatalf("stdout %q %v", raw, err)
			}
			reply(map[string]any{"status": "stderr", "data": []byte("2")})
			if err := wsjson.Read(ctx, ws, &control); err != nil || control["type"] != "stderr" || control["data_base64"] != "Mg==" {
				t.Fatalf("stderr %v %v", control, err)
			}
			reply(map[string]any{"status": "exited", "exit_code": 17})
			if err := wsjson.Read(ctx, ws, &control); err != nil || control["type"] != "exit" || control["exit_code"] != float64(17) {
				t.Fatalf("exit %v %v", control, err)
			}
			if err := <-finished; err != nil {
				t.Fatal(err)
			}
		})
	}
}
