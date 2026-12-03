package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

var profileNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

type localProfile struct {
	deviceProfile
	Origin string `json:"origin"`
	Token  string `json:"token"`
	CAFile string `json:"ca_file,omitempty"`
}

func platformOrigin(origin string) (*url.URL, error) {
	base, err := url.Parse(origin)
	if err != nil || base.Hostname() == "" || base.User != nil || base.ForceQuery || base.RawQuery != "" ||
		base.Fragment != "" || (base.Path != "" && base.Path != "/") || base.Opaque != "" {
		return nil, errors.New("platform URL must be an HTTP or HTTPS origin")
	}
	ip := net.ParseIP(base.Hostname())
	if base.Scheme != "https" && !(base.Scheme == "http" && (strings.EqualFold(base.Hostname(), "localhost") || ip.IsLoopback())) {
		return nil, errors.New("HTTPS is required for a non-loopback platform URL")
	}
	base.Host = strings.ToLower(base.Host)
	base.Path, base.RawPath = "", ""
	return base, nil
}

func (c *client) localDirectory() (string, error) {
	if c.configDir != "" {
		if !filepath.IsAbs(c.configDir) {
			return "", errors.New("configuration directory must be absolute")
		}
		return filepath.Clean(c.configDir), nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "sandboxctl"), nil
}

func (c *client) profileDirectory() (string, error) {
	if !profileNamePattern.MatchString(c.profileName) {
		return "", errors.New("invalid profile name")
	}
	dir, err := c.localDirectory()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "profiles", c.profileName), nil
}

func (c *client) readProfile() (localProfile, error) {
	dir, err := c.profileDirectory()
	if err != nil {
		return localProfile{}, err
	}
	var profile localProfile
	if err := readPrivateJSON(filepath.Join(dir, "profile.json"), 64<<10, &profile); err != nil {
		return localProfile{}, err
	}
	base, err := platformOrigin(profile.Origin)
	if err != nil || !validPlatformToken(profile.Token) {
		return localProfile{}, errors.New("invalid saved Platform profile")
	}
	profile.Origin = base.String()
	return profile, nil
}

func (c *client) applyProfile() error {
	if c.token != "" {
		return nil
	}
	profile, err := c.readProfile()
	if errors.Is(err, os.ErrNotExist) && !c.explicitProfile {
		return nil
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("profile %q does not exist; run sandboxctl login", c.profileName)
		}
		return err
	}
	if !c.explicitOrigin {
		c.origin = profile.Origin
	}
	base, err := platformOrigin(c.origin)
	if err != nil {
		return err
	}
	if base.String() == profile.Origin {
		c.token = profile.Token
		if c.caFile == "" {
			c.caFile = profile.CAFile
		}
	}
	return nil
}

// Configured OpenSSH callbacks stay pinned to their saved origin and token
// even when another shell uses SANDBOX_URL or SANDBOX_TOKEN.
func (c *client) pinnedClient() (*client, error) {
	profile, err := c.readProfile()
	if err != nil {
		return nil, err
	}
	return &client{origin: profile.Origin, token: profile.Token, caFile: profile.CAFile, configDir: c.configDir, profileName: c.profileName}, nil
}

func validPlatformToken(value string) bool {
	return value != "" && len(value) <= 8192 && strings.IndexFunc(value, func(r rune) bool {
		return r <= 0x20 || r >= 0x7f
	}) == -1
}

func (c *client) login() *cobra.Command {
	var stdin, noSSH, installSSH, browser, noOpen bool
	var sshConfig string
	cmd := sub("login [URL]", "Authorize this device and save its Platform profile", cobra.MaximumNArgs(1), func(cmd *cobra.Command, args []string) error {
		if len(args) == 1 {
			if cmd.Flags().Changed("url") {
				return errors.New("choose either the login URL argument or --url")
			}
			c.origin, c.explicitOrigin = args[0], true
		}
		if noSSH && cmd.Flags().Changed("install-ssh-config") && installSSH {
			return errors.New("--no-ssh-config and --install-ssh-config are mutually exclusive")
		}
		if sshConfig != "" && (noSSH || !installSSH) {
			return errors.New("--ssh-config requires alias installation")
		}
		if cmd.Flags().Changed("token") {
			return errors.New("read the token with --token-stdin or SANDBOX_TOKEN")
		}
		if browser && (stdin || c.token != "") {
			return errors.New("--browser requires signing in without an API token")
		}
		if stdin {
			raw, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 8194))
			if err != nil {
				return err
			}
			c.token = strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
		}
		_, _, interactive := commandTerminal(cmd)
		useBrowser := !stdin && c.token == "" && (browser || interactive && !c.jsonOutput)
		if !useBrowser && !validPlatformToken(c.token) {
			return errors.New("use --browser for device authorization or provide one Platform API token via --token-stdin or SANDBOX_TOKEN")
		}
		dir, err := c.profileDirectory()
		if err != nil {
			return err
		}
		existing, err := c.readProfile()
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if useBrowser {
			if existing.Origin != "" && !c.explicitOrigin {
				c.origin = existing.Origin
			}
			if err := c.promptDeviceLoginOrigin(cmd); err != nil {
				return err
			}
		}
		base, err := platformOrigin(c.origin)
		if err != nil {
			return err
		}
		c.origin = base.String()
		if existing.Origin != "" && c.origin != existing.Origin {
			return errors.New("this profile is bound to a different origin; choose a new profile name")
		}
		if existing.Origin == "" {
			if err := c.protectLegacySSHInstall(cmd.Context()); err != nil {
				return err
			}
		}
		if c.caFile == "" {
			c.caFile = existing.CAFile
		}
		if c.caFile != "" {
			c.caFile, err = filepath.Abs(c.caFile)
			if err != nil {
				return err
			}
		}
		c.useProfiles = false
		var device deviceProfile
		if useBrowser {
			if err := ensurePrivateDirectory(dir); err != nil {
				return err
			}
			var previous string
			if existing.DeviceID != "" {
				previous = existing.Token
			}
			device, err = c.browserLogin(cmd, interactive && !noOpen, previous)
			if err != nil {
				return err
			}
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
		defer cancel()
		if !useBrowser {
			var control struct {
				Epoch string `json:"control_epoch"`
			}
			if err := c.get(ctx, "control", &control); err != nil {
				return err
			}
			if control.Epoch == "" {
				return errors.New("Platform login response did not contain a control epoch")
			}
			if err := ensurePrivateDirectory(dir); err != nil {
				return err
			}
		}
		profile := localProfile{deviceProfile: device, Origin: c.origin, Token: c.token, CAFile: c.caFile}
		if err := writePrivateJSON(filepath.Join(dir, "profile.json"), profile); err != nil {
			return err
		}
		result := map[string]any{"profile": c.profileName, "origin": c.origin}
		if device.DeviceID != "" {
			result["device_id"] = device.DeviceID
			result["credential_id"] = device.CredentialID
			result["credential_expires_at"] = device.CredentialExpiresAt
		}
		if installSSH && !noSSH {
			settings, err := c.readDaemonSettings()
			if err != nil {
				return err
			}
			if !settings.SSHSync && !cmd.Flags().Changed("install-ssh-config") && sshConfig == "" {
				return c.print(cmd, result)
			}
			path, sync, err := c.syncSSHAliases(ctx, true, sshConfig)
			if err != nil {
				return fmt.Errorf("profile saved; could not configure SSH aliases: %w", err)
			}
			result["ssh_config"], result["ssh_aliases"] = path, sync.Count
			if len(sync.Conflicts) != 0 {
				result["ssh_alias_conflicts"] = sync.Conflicts
			}
		}
		return c.print(cmd, result)
	})
	cmd.Flags().BoolVar(&stdin, "token-stdin", false, "Read one Platform API token from stdin")
	cmd.Flags().BoolVar(&browser, "browser", false, "Wait for device approval even without an interactive terminal")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "Print the approval URL without opening a browser")
	cmd.Flags().BoolVar(&noSSH, "no-ssh-config", false, "Save the profile without installing OpenSSH aliases")
	cmd.Flags().BoolVar(&installSSH, "install-ssh-config", true, "Install NAME.sandbox aliases in your OpenSSH configuration")
	cmd.Flags().StringVar(&sshConfig, "ssh-config", "", "Override the OpenSSH configuration file")
	return cmd
}

func ensurePrivateDirectory(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	return protectedLocalPath(path, os.ModeDir, 0077)
}

func protectedLocalPath(path string, kind, forbidden os.FileMode) error {
	info, err := os.Lstat(path)
	if err == nil && (info.Mode().Type() != kind || info.Mode().Perm()&forbidden != 0 || !ownsSSHConfig(info)) {
		return fmt.Errorf("%s has an unexpected file type, owner or permissions", path)
	}
	return err
}

func readPrivate(path string, limit int64) ([]byte, error) {
	return readProtected(path, limit, 0o077, false)
}

func readProtected(path string, limit int64, forbidden os.FileMode, requireOwner bool) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&forbidden != 0 || info.Size() > limit || requireOwner && !ownsSSHConfig(info) {
		return nil, fmt.Errorf("%s must be a bounded regular file with protected permissions", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s exceeds its size limit", path)
	}
	return data, nil
}

func readPrivateJSON(path string, limit int64, value any) error {
	raw, err := readPrivate(path, limit)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, value); err != nil {
		return fmt.Errorf("invalid saved %s: %w", filepath.Base(path), err)
	}
	return nil
}

func writePrivateJSON(path string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writePrivate(path, raw)
}

func writePrivate(path string, data []byte) error {
	return writePrivateChecked(path, data, nil)
}

func writePrivateChecked(path string, data []byte, beforeRename func() error) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".sandboxctl-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if beforeRename != nil {
		if err := beforeRename(); err != nil {
			return err
		}
	}
	return os.Rename(name, path)
}
