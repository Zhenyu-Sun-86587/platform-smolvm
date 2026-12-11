package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPlanCLIConfigSettingsAndProfileBinding(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, key := range []string{"XDG_CONFIG_HOME", "POCK_CONFIG_DIR", "SANDBOX_URL", "SANDBOX_TOKEN", "SANDBOX_PROFILE", "SANDBOX_CA_FILE"} {
		t.Setenv(key, "")
	}
	_, defaultCLI := rootCommand()
	if gotDir, err := defaultCLI.localDirectory(); err != nil || gotDir != home+"/.pock" {
		t.Fatalf("default localDirectory() = %q, %v; want %q", gotDir, err, home+"/.pock")
	}
	const token = "profile-fixture-token"
	var seen atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("missing token on its bound origin")
		}
		seen.Add(1)
		fmt.Fprint(w, `{"items":[],"control_epoch":"fixture","principal":{"access":"manage"}}`)
	}))
	defer origin.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request to the other origin: %s", r.URL.Path)
		http.NotFound(w, r)
	}))
	defer other.Close()
	run := func(want string, args ...string) string {
		t.Helper()
		root, _ := rootCommand()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetIn(strings.NewReader(token + "\n"))
		root.SetArgs(args)
		err := root.Execute()
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("%v returned %v, want %q", args, err, want)
		}
		if strings.Contains(out.String(), token) {
			t.Fatalf("%v exposed the token", args)
		}
		return out.String()
	}
	run("", "config", "set", "device.name", "review laptop")
	run("", "config", "set", "daemon.ssh-sync", "false")
	run("", "config", "set", "api.url", origin.URL+"/")
	if got := run("", "config", "get", "api.url"); strings.TrimSpace(got) != origin.URL {
		t.Fatal(got)
	}
	if got := run("", "config", "get", "device.name"); got != "review laptop\n" {
		t.Fatal(got)
	}
	if got := run("", "--json", "config", "list"); !strings.Contains(got, `"daemon.ssh-sync":false`) || !strings.Contains(got, `"device.name":"review laptop"`) {
		t.Fatal(got)
	}
	_, cli := rootCommand()
	if label, err := cli.registrationDeviceLabel(); err != nil || label != "review laptop" {
		t.Fatalf("device registration label %q: %v", label, err)
	}
	if got := run("", "--json", "config", "daemon", "status"); !strings.Contains(got, `"ssh_sync_enabled":false`) {
		t.Fatal(got)
	}
	run("", "login", "--token-stdin", "--no-ssh-config")
	run("profile is bound to a different origin", "config", "set", "api.url", other.URL)
	run("provide a platform token", "--url", other.URL, "list")
	run("", "list")
	if requests := seen.Load(); requests != 2 {
		t.Fatalf("expected login and list on bound origin, got %d requests", requests)
	}
	run("", "--profile", "other", "config", "set", "api.url", other.URL)
	if got := run("", "--profile", "other", "config", "get", "api.url"); strings.TrimSpace(got) != other.URL {
		t.Fatal(got)
	}
}
