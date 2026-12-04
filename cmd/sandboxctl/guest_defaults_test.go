package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestGuestShortcutArgs(t *testing.T) {
	root, _ := rootCommand()
	for input, expected := range map[string]string{
		"--json new child": "--json guest create child",
		"--wait-timeout 30s agent runs --machine child": "--wait-timeout 30s guest agent runs --machine child",
		"exec child -- env --profile":                   "guest exec child -- env --profile",
		"cp -r ./reports child:/tmp/":                   "guest cp -r ./reports child:/tmp/",
		"cp --profile personal ./report child:/tmp/":    "cp --profile personal ./report child:/tmp/",
		"guest agents runs":                             "guest agents runs",
		"new child --profile home":                      "new child --profile home",
		"--url=https://example.test ls":                 "--url=https://example.test ls",
		"login":                                         "login",
	} {
		if got := guestShortcutArgs(root, strings.Fields(input)); !slices.Equal(got, strings.Fields(expected)) {
			t.Errorf("%q became %v, want %q", input, got, expected)
		}
	}
}

func TestGuestDefaultInNativeExecWithoutHome(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("guest CLI runs on Linux")
	}
	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	release := filepath.Join(t.TempDir(), "release-sha256")
	c := client{profileName: "default"}
	if c.useGuestDefaults(release) {
		t.Fatal("selected guest transport without a guest installation")
	}
	if err := os.WriteFile(release, []byte("installed"), 0644); err != nil {
		t.Fatal(err)
	}
	if !c.useGuestDefaults(release) {
		t.Fatal("missing HOME prevented attested guest access")
	}
	c.token = "configured"
	if c.useGuestDefaults(release) {
		t.Fatal("explicit management identity did not take precedence")
	}
}
