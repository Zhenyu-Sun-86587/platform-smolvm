package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const menuBarBundleID = "org.smolvm.sandbox-menu"

// All process operations target the menu app in the current user's session.
type menuBarTools struct{ dir string }

func (m menuBarTools) run(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, filepath.Join(m.dir, name), args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

func (m menuBarTools) running(ctx context.Context) (bool, error) {
	_, err := m.run(ctx, "pgrep", "-x", "-u", strconv.Itoa(os.Getuid()), "SandboxMenu")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

func installedMenuBar() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	for _, dir := range []string{filepath.Join(home, "Applications"), "/Applications"} {
		path := filepath.Join(dir, "Sandbox Menu.app")
		info, err := os.Stat(path)
		if err == nil && info.IsDir() {
			return path, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return "", nil
}

func (m menuBarTools) waitStopped(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		running, err := m.running(ctx)
		if err != nil || !running {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (m menuBarTools) stop(ctx context.Context) error {
	running, err := m.running(ctx)
	if err != nil || !running {
		return err
	}
	quit, cancel := context.WithTimeout(ctx, 3*time.Second)
	_, err = m.run(quit, "osascript", "-e", `tell application id "`+menuBarBundleID+`" to quit`)
	cancel()
	if err == nil && m.waitStopped(ctx) == nil {
		return nil
	}
	if _, err := m.run(ctx, "pkill", "-x", "-u", strconv.Itoa(os.Getuid()), "SandboxMenu"); err != nil {
		// The app may have finished quitting just before pkill ran.
		if running, probeErr := m.running(ctx); probeErr != nil || running {
			return err
		}
	}
	return m.waitStopped(ctx)
}

func (m menuBarTools) start(ctx context.Context, c *client) error {
	if !profileNamePattern.MatchString(c.profileName) {
		return errors.New("invalid profile name")
	}
	dir, err := c.localDirectory()
	if err != nil {
		return err
	}
	args := []string{"--args", "--profile", c.profileName, "--config-dir", dir}
	if brand := os.Getenv("SANDBOXCTL_BRAND_DIR"); brand != "" {
		path, err := filepath.Abs(brand)
		if err != nil {
			return err
		}
		args = append(args, "--brand-dir", path)
	}
	hidden, _ := m.run(ctx, "defaults", "read", menuBarBundleID, "hideMenuBarIcon")
	if _, err = m.run(ctx, "defaults", "write", menuBarBundleID, "hideMenuBarIcon", "-bool", "false"); err != nil {
		return err
	}
	// A running hidden app may only read the preference at launch.
	if hidden == "1" || strings.EqualFold(hidden, "true") {
		if err := m.stop(ctx); err != nil {
			return err
		}
	}
	if _, err = m.run(ctx, "open", append([]string{"-b", menuBarBundleID}, args...)...); err != nil {
		// An installed bundle may not yet be registered with Launch Services.
		if path, statErr := installedMenuBar(); statErr == nil && path != "" {
			_, err = m.run(ctx, "open", append([]string{path}, args...)...)
		}
	}
	return err
}

func (c *client) menuBarCommand() *cobra.Command {
	return c.menuBarCommands(runtime.GOOS, menuBarTools{"/usr/bin"})
}

func (c *client) menuBarCommands(platform string, m menuBarTools) *cobra.Command {
	run := func(cmd *cobra.Command, _ []string) error {
		if platform != "darwin" {
			return errors.New("the Sandbox Platform menu bar app requires macOS")
		}
		ctx := cmd.Context()
		switch cmd.Name() {
		case "status":
			path, err := installedMenuBar()
			if err != nil {
				return err
			}
			running, err := m.running(ctx)
			if err != nil {
				return err
			}
			if c.jsonOutput {
				return c.print(cmd, map[string]any{"installed": path != "", "path": path, "running": running})
			}
			location := path
			if path == "" {
				location = "not installed"
			}
			state := "stopped"
			if running {
				state = "running"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Sandbox Menu.app: %s (%s)\n", state, location)
			return err
		case "hide":
			if _, err := m.run(ctx, "defaults", "write", menuBarBundleID, "hideMenuBarIcon", "-bool", "true"); err != nil {
				return err
			}
			return m.stop(ctx)
		case "stop":
			if err := m.stop(ctx); err != nil {
				return err
			}
			if c.jsonOutput {
				return c.print(cmd, map[string]bool{"running": false})
			}
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "Sandbox Menu.app is stopped.")
			return err
		case "restart":
			if err := m.stop(ctx); err != nil {
				return err
			}
		}
		return m.start(ctx, c)
	}
	group := sub("menubar", "Control the macOS menu bar app", cobra.NoArgs, run)
	for _, action := range []struct{ name, short string }{
		{"start", "Launch the menu bar app"}, {"show", "Show the menu bar icon"}, {"hide", "Hide the menu bar icon"},
		{"stop", "Quit the menu bar app"}, {"restart", "Restart the menu bar app"}, {"status", "Check installation and process status"},
	} {
		group.AddCommand(sub(action.name, action.short, cobra.NoArgs, run))
	}
	return group
}

func (c *client) profileStatus() *cobra.Command {
	profiles := &cobra.Command{Use: "profile", Short: "Inspect the local Platform profile"}
	show := c.statusCommand()
	show.Aliases = []string{"show"}
	profiles.Args, profiles.RunE = cobra.NoArgs, show.RunE
	profiles.AddCommand(show)
	return profiles
}

func (c *client) statusCommand() *cobra.Command {
	return sub("status", "Show whether the selected profile is saved", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		profile, err := c.readProfile()
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if !c.jsonOutput {
			tls, username := "system", display(profile.Username)
			switch {
			case errors.Is(err, os.ErrNotExist):
				tls, username = "—", "not signed in"
			case profile.CertSHA256 != "":
				tls = "pinned"
			case strings.HasPrefix(profile.Origin, "http://"):
				tls = "off"
			case profile.CAFile != "":
				tls = "custom CA"
			}
			w := columns(cmd.OutOrStdout())
			fmt.Fprintf(w, "Profile:\t%s\nServer:\t%s (TLS: %s)\nSigned in as:\t%s\n",
				display(c.profileName), display(profile.Origin), tls, username)
			return w.Flush()
		}
		return c.print(cmd, struct {
			deviceProfile
			Name       string `json:"profile"`
			Saved      bool   `json:"saved"`
			Origin     string `json:"origin,omitempty"`
			Username   string `json:"username,omitempty"`
			CertPinned bool   `json:"cert_pinned"`
		}{profile.deviceProfile, c.profileName, err == nil, profile.Origin, profile.Username, profile.CertSHA256 != ""})
	})
}
