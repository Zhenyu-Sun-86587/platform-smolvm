package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestRootHelpListsOnlyPublicCommands(t *testing.T) {
	out, stderr, code := runCLI(t, nil, []string{"--help"}, nil)
	if code != 0 {
		t.Fatal(stderr)
	}
	var commands []string
	for _, match := range regexp.MustCompile(`(?m)^  ([a-z][a-z-]*) {2,}\S`).FindAllStringSubmatch(out, -1) {
		commands = append(commands, match[1])
	}
	slices.Sort(commands)
	want := strings.Fields("agent auth client completions config connect cp desktop disks env fork handback handoff list local machine menubar new reboot snapshots start stop update version")
	if !slices.Equal(commands, want) {
		t.Fatalf("commands %v\n%s", commands, out)
	}
	for _, flag := range strings.Fields("control-epoch idempotency-key revision generation strict-result wait-timeout no-wait config-dir") {
		if strings.Contains(out, "--"+flag) {
			t.Errorf("help exposes --%s", flag)
		}
	}
}

func TestPublicAndCompatibilityCommands(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("POCK_CONFIG_DIR", dir)
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/machines", "GET /v1/volumes", "GET /v1/templates", "GET /v1/runtime-profiles":
			fmt.Fprintf(w, `{"items":[],"path":%q}`, r.URL.Path)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})
	for _, tc := range []struct{ command, want string }{
		{"list", "/v1/machines"}, {"ls", "/v1/machines"}, {"machines list", "/v1/machines"}, {"m ls", "/v1/machines"},
		{"disks list", "/v1/volumes"}, {"volumes list", "/v1/volumes"}, {"templates list", "/v1/templates"},
		{"runtime-profiles", "/v1/runtime-profiles"},
		{"client skill", "name: pock"}, {"daemon status", `"running":false`}, {"config daemon status", `"running":false`},
		{"upgrade --print", "install-client.sh"}, {"update --print", "--tag latest"}, {"version", "pock version "},
		{"completions bash", "complete"}, {"completion zsh", "compdef"}, {"snap list --help", "snapshots list"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			out, stderr, code := runCLI(t, handler, append([]string{"--json"}, strings.Fields(tc.command)...), nil)
			if code != 0 || !strings.Contains(out, tc.want) {
				t.Fatalf("exit %d: %s %s", code, out, stderr)
			}
		})
	}
	root, _ := rootCommand()
	for _, name := range strings.Fields("workers tasks operations services files leases credentials templates settings lifecycle-policy events exec execs ssh-config port-forward install-ssh-aliases uninstall-ssh-aliases runtime-profiles networks metrics mcp backups guest ingress provider-accounts account automation deploy profile status daemon login pair logout rollback") {
		cmd, rest, err := root.Find([]string{name})
		if err != nil || cmd == root || len(rest) > 0 || !cmd.Hidden {
			t.Errorf("missing hidden command %s", name)
		}
	}
	for _, command := range []string{"ssh-proxy", "ssh-host-key", "managed-ssh-proxy", "managed-ssh-host-key", "connect m_test --legacy", "connect m_test --identity old-key"} {
		if out, stderr, code := runCLI(t, handler, strings.Fields(command), nil); code == 0 {
			t.Errorf("removed SSH entry point %q was accepted: %s %s", command, out, stderr)
		}
	}
}

func TestHiddenSSHAliasInstallationAndRemoval(t *testing.T) {
	hostKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(fixtureSSHSigner(t).PublicKey())))
	var deleted, disabled atomic.Bool
	var linked atomic.Pointer[string]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET /v1/ssh-endpoints":
			if disabled.Load() {
				fmt.Fprint(w, `{"enabled":false,"items":[]}`)
				return
			}
			items := "[]"
			if !deleted.Load() {
				items = fmt.Sprintf(`[{"machine_id":"m_a","name":"quiet-summit","hostname":"quiet-summit.ssh.example","port":14217,"host_key":%q}]`, hostKey)
			}
			fmt.Fprintf(w, `{"enabled":true,"device":true,"items":%s}`, items)
		case "GET /v1/control":
			fmt.Fprint(w, `{"control_epoch":"epoch"}`)
		case "GET /v1/account/ssh-key?purpose=aliases":
			if key := linked.Load(); key != nil {
				fmt.Fprintf(w, `{"public_key":%q}`, *key)
			} else {
				http.NotFound(w, r)
			}
		case "PUT /v1/account/ssh-key?purpose=aliases":
			var key struct {
				PublicKey string `json:"public_key"`
			}
			if err := json.NewDecoder(r.Body).Decode(&key); err != nil || !strings.HasPrefix(key.PublicKey, "ssh-ed25519 ") {
				t.Errorf("bad public key registration: %v", err)
			}
			linked.Store(&key.PublicKey)
			_ = json.NewEncoder(w).Encode(key)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c := m02Profile(t, server.URL)
	parent := t.TempDir()
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(parent, "config")
	const existing = "Host custom\n    HostName example.invalid\n"
	if err := os.WriteFile(target, []byte(existing), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m02Command(t, c, "install-ssh-aliases", "--ssh-config", target); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(target); err != nil || !strings.HasSuffix(string(raw), existing) || !strings.Contains(string(raw), "# pock managed aliases") {
		t.Fatalf("after installation: %s, %v", raw, err)
	}
	dir, err := c.localDirectory()
	if err != nil {
		t.Fatal(err)
	}
	known := filepath.Join(dir, "managed-known-hosts")
	if raw, err := os.ReadFile(known); err != nil || string(raw) != "pock-m_a "+hostKey+"\n" {
		t.Fatalf("machine not pinned: %s, %v", raw, err)
	}
	if stock, err := exec.LookPath("ssh"); err == nil {
		out, err := exec.CommandContext(t.Context(), stock, "-G", "-F", target, "quiet-summit.pock").Output()
		if err != nil || !strings.Contains(string(out), "\nhostname quiet-summit.ssh.example\n") ||
			!strings.Contains(string(out), "\nport 14217\n") || !strings.Contains(string(out), "\nuser pock\n") ||
			strings.Contains(string(out), "managed-ssh-proxy") || strings.Contains(string(out), "managed-ssh-host-key") {
			t.Fatalf("OpenSSH did not load the raw endpoint: %v\n%s", err, out)
		}
	}
	deleted.Store(true)
	if _, _, err := m02Command(t, c, "ssh-config", "sync"); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{known, filepath.Join(dir, "managed-ssh.conf")} {
		if raw, err := os.ReadFile(file); err != nil || strings.Contains(string(raw), "quiet-summit") || strings.Contains(string(raw), "pock-m_a") {
			t.Fatalf("deleted machine remains in %s: %s, %v", file, raw, err)
		}
	}
	disabled.Store(true)
	generated := filepath.Join(dir, "managed-ssh.conf")
	if err := os.WriteFile(generated, []byte("Host quiet-summit.sandbox\n    ProxyCommand removed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m02Command(t, c, "ssh-config", "sync"); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(generated); err != nil || strings.Contains(string(raw), "Host ") || strings.Contains(string(raw), "ProxyCommand") {
		t.Fatalf("disabled native SSH left an old route: %s, %v", raw, err)
	}
	for range 2 {
		if _, _, err := m02Command(t, c, "uninstall-ssh-aliases"); err != nil {
			t.Fatal(err)
		}
	}
	if raw, err := os.ReadFile(target); err != nil || string(raw) != existing {
		t.Fatalf("after removal: %s, %v", raw, err)
	}
}
