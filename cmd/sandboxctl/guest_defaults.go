package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
)

// The receipt is published only after the guest installation is complete. A
// shortcut still goes through the attested relay and uses the same grants.
const guestReleaseReceipt = "/usr/local/share/sandbox-platform/skills/sandboxctl-guest/release-sha256"

func (c *client) useGuestDefaults(receipt string) bool {
	if runtime.GOOS != "linux" || c.token != "" || c.explicitOrigin || c.explicitProfile || c.configDir != "" {
		return false
	}
	if info, err := os.Stat(receipt); err != nil || !info.Mode().IsRegular() {
		return false
	}
	dir, err := c.profileDirectory()
	if err != nil {
		// An environment without a home or XDG config directory cannot have
		// an implicit profile. Native guest exec commonly starts this way.
		return os.Getenv("HOME") == "" && os.Getenv("XDG_CONFIG_HOME") == ""
	}
	_, err = os.Stat(filepath.Join(dir, "profile.json"))
	return errors.Is(err, os.ErrNotExist)
}

func guestShortcutArgs(root *cobra.Command, args []string) []string {
	// An explicit connection always wins, including flags placed after a verb.
	for _, arg := range args {
		if arg == "--" {
			break
		}
		name, _, _ := strings.Cut(arg, "=")
		switch name {
		case "--profile", "--url", "--token", "--config-dir", "--cert-sha256", "--ca-file":
			return args
		}
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "-") {
			name, _, assigned := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
			f := root.PersistentFlags().Lookup(name)
			if f == nil {
				return args
			}
			if !assigned && f.NoOptDefVal == "" {
				i++
			}
			continue
		}
		var verb string
		switch arg {
		case "new", "create":
			verb = "create"
		case "ls", "list":
			verb = "machines"
		case "agent", "agents":
			verb = "agent"
		case "exec", "files", "cp", "stop", "delete", "identity":
			verb = arg
		default:
			return args
		}
		out := append([]string{}, args[:i]...)
		out = append(out, "guest", verb)
		return append(out, args[i+1:]...)
	}
	return args
}
