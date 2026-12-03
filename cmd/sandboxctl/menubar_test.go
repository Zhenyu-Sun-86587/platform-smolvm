package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the Cobra commands with stateful stand-ins for Launch Services,
// AppleScript, process lookup, and the per-user defaults database.
func TestMenuBarLifecycle(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("SANDBOXCTL_CONFIG_DIR", filepath.Join(dir, "profile dir"))
	t.Setenv("SANDBOXCTL_BRAND_DIR", filepath.Join(dir, "brand dir"))
	t.Setenv("SANDBOX_PROFILE", "work")
	app := filepath.Join(dir, "Applications", "Sandbox Menu.app")
	if err := os.MkdirAll(app, 0700); err != nil {
		t.Fatal(err)
	}
	scripts := map[string]string{
		"defaults": `test "$2" = org.smolvm.sandbox-menu && test "$3" = hideMenuBarIcon || exit 2
case "$1" in read) cat "$HOME/pref";; write) test "$4" = -bool; echo "$5" > "$HOME/pref";; esac`,
		"pgrep": `test "$*" = "-x -u $(id -u) SandboxMenu" || exit 2
test -f "$HOME/running"`,
		"pkill": `test "$*" = "-x -u $(id -u) SandboxMenu"
rm "$HOME/running"`,
		"osascript": `test "$2" = 'tell application id "org.smolvm.sandbox-menu" to quit'
test ! -f "$HOME/fail-quit"
rm "$HOME/running"`,
		"open": `test "$1" = -b && test "$2" = org.smolvm.sandbox-menu
test "$3" = --args && test "$4" = --profile && test "$5" = work
test "$6" = --config-dir && test "$7" = "$SANDBOXCTL_CONFIG_DIR"
test "$8" = --brand-dir && test "$9" = "$SANDBOXCTL_BRAND_DIR"
touch "$HOME/running"`,
	}
	for name, script := range scripts {
		data := "#!/bin/sh\nset -eu\necho " + name + " >> \"$HOME/events\"\n" + script + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) string {
		t.Helper()
		root, cli := rootCommand()
		original, _, _ := root.Find([]string{"menubar"})
		root.RemoveCommand(original)
		root.AddCommand(cli.menuBarCommands("darwin", menuBarTools{dir}))
		root.SetArgs(append([]string{"menubar"}, args...))
		var out bytes.Buffer
		root.SetOut(&out)
		if err := root.Execute(); err != nil {
			t.Fatalf("menubar %v: %v", args, err)
		}
		return out.String()
	}
	status := func(wantRunning bool) {
		t.Helper()
		var state struct {
			Installed, Running bool
			Path               string
		}
		if err := json.Unmarshal([]byte(run("status", "--json")), &state); err != nil || !state.Installed || state.Running != wantRunning || state.Path != app {
			t.Fatalf("status %+v, %v", state, err)
		}
	}
	status(false)
	run()
	status(true)
	run("hide")
	status(false)
	if pref, _ := os.ReadFile(filepath.Join(dir, "pref")); string(pref) != "true\n" {
		t.Fatal("missing hidden preference")
	}
	run("show")
	status(true)
	if pref, _ := os.ReadFile(filepath.Join(dir, "pref")); string(pref) != "false\n" {
		t.Fatal("hidden preference persisted")
	}
	if err := os.WriteFile(filepath.Join(dir, "fail-quit"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	run("restart")
	status(true)
	if out := run("stop", "--json"); !strings.Contains(out, `"running":false`) {
		t.Fatal(out)
	}
	run("stop")
	status(false)
	run("start")
	if out := run("status"); !strings.Contains(out, "running") {
		t.Fatal(out)
	}
	events, err := os.ReadFile(filepath.Join(dir, "events"))
	if err != nil || strings.Count(string(events), "pkill\n") != 2 || strings.Count(string(events), "open\n") != 4 {
		t.Fatalf("calls: %s (%v)", events, err)
	}
}
