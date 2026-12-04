package main

import (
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
