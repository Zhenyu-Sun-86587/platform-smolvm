package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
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
	want := strings.Fields("agent auth client completions config connect cp desktop disks env fork list local machine menubar new reboot snapshots start stop update version")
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
	t.Setenv("SANDBOXCTL_CONFIG_DIR", dir)
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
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
		{"runtime-profiles", "/v1/runtime-profiles"}, {"connect --legacy m_test", "ssh-proxy --machine m_test"},
		{"machine ssh --legacy m_test", "ssh-proxy --machine m_test"}, {"ssh-proxy --help", "--machine"},
		{"client skill", "sandboxctl"}, {"daemon status", `"running":false`}, {"config daemon status", `"running":false`},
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
	for _, name := range strings.Fields("workers tasks operations services files leases credentials templates settings lifecycle-policy events exec execs ssh-config ssh-host-key ssh-proxy port-forward install-ssh-aliases uninstall-ssh-aliases runtime-profiles networks metrics mcp backups guest ingress provider-accounts account automation deploy profile status daemon login pair logout rollback") {
		cmd, rest, err := root.Find([]string{name})
		if err != nil || cmd == root || len(rest) > 0 || !cmd.Hidden {
			t.Errorf("missing hidden command %s", name)
		}
	}
}

func TestHiddenSSHAliasInstallationAndRemoval(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/machines" {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		fmt.Fprint(w, `{"items":[]}`)
	}))
	defer server.Close()
	c := m02Profile(t, server.URL)
	target := filepath.Join(t.TempDir(), "config")
	const existing = "Host custom\n    HostName example.invalid\n"
	if err := os.WriteFile(target, []byte(existing), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m02Command(t, c, "install-ssh-aliases", "--ssh-config", target); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(target); err != nil || !strings.HasSuffix(string(raw), existing) || !strings.Contains(string(raw), "# sandboxctl managed aliases") {
		t.Fatalf("after installation: %s, %v", raw, err)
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
