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

	"sandbox-platform/internal/clientpair"
)

var profileNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

type localProfile struct {
	deviceProfile
	Origin     string `json:"origin"`
	Token      string `json:"token"`
	CAFile     string `json:"ca_file,omitempty"`
	CertSHA256 string `json:"cert_sha256,omitempty"`
	Username   string `json:"username,omitempty"`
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
	if profile.CertSHA256 != "" {
		if _, err := decodeCertPin(profile.CertSHA256); err != nil {
			return localProfile{}, err
		}
		if base.Scheme != "https" {
			return localProfile{}, errors.New("pinned profile requires HTTPS")
		}
	}
	profile.Origin = base.String()
	return profile, nil
}

func (c *client) applyProfile() error {
	profile, err := c.readProfile()
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if c.explicitProfile && c.token == "" {
			return fmt.Errorf("profile %q does not exist; run pock login", c.profileName)
		}
	}
	if !c.explicitOrigin && c.token == "" && profile.Origin != "" {
		c.origin = profile.Origin
	} else if err := c.applyConfiguredOrigin(); err != nil {
		return err
	}
	base, err := platformOrigin(c.origin)
	if err != nil {
		return err
	}
	if base.String() == profile.Origin {
		if c.token == "" {
			c.token = profile.Token
		}
		if c.certSHA256 == "" {
			c.certSHA256 = profile.CertSHA256
		}
		if c.caFile == "" {
			c.caFile = profile.CAFile
		}
	}
	return nil
}

// Background workers and SSH callbacks use the credential bound to the saved origin.
func (c *client) connectionProfile() (localProfile, error) {
	profile, err := c.readProfile()
	if err != nil {
		return localProfile{}, err
	}
	if c.certSHA256 != "" {
		if profile.CertSHA256 != "" && c.certSHA256 != profile.CertSHA256 {
			return localProfile{}, errors.New("--cert-sha256 conflicts with the saved profile fingerprint")
		}
		profile.CertSHA256 = c.certSHA256
	}
	return profile, nil
}

func (p localProfile) platformClient() *client {
	return &client{origin: p.Origin, token: p.Token, caFile: p.CAFile, certSHA256: p.CertSHA256}
}

// OpenSSH sync uses the saved origin and token even when another shell
// uses SANDBOX_URL or SANDBOX_TOKEN.
func (c *client) pinnedClient() (*client, error) {
	profile, err := c.connectionProfile()
	if err != nil {
		return nil, err
	}
	api := profile.platformClient()
	api.configDir, api.profileName = c.configDir, c.profileName
	return api, nil
}

func validPlatformToken(value string) bool {
	return value != "" && len(value) <= 8192 && strings.IndexFunc(value, func(r rune) bool {
		return r <= 0x20 || r >= 0x7f
	}) == -1
}

func (c *client) login(pair bool) *cobra.Command {
	var stdin, noSSH, installSSH, browser, noOpen bool
	var sshConfig, pairCode string
	use, short, nargs := "login [URL]", "Authorize this device and save its Platform profile", cobra.MaximumNArgs(1)
	if pair {
		use, short, nargs = "pair <pair-code>", "Sign in with a pair code from the Web Console", cobra.ExactArgs(1)
	}
	cmd := sub(use, short, nargs, func(cmd *cobra.Command, args []string) error {
		var pairToken string
		pairing := pair || cmd.Flags().Changed("pair")
		if pairing {
			if stdin || cmd.Flags().Changed("url") || (!pair && len(args) != 0) {
				return errors.New("the pair code supplies the platform URL and authorization")
			}
			if pair {
				pairCode = args[0]
			}
			var err error
			pairToken, err = c.configurePairCode(pairCode)
			if err != nil {
				return err
			}
		} else if len(args) == 1 {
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
		useBrowser := pairToken == "" && !stdin && c.token == "" && (pairing || browser || interactive && !c.jsonOutput)
		if pairToken == "" && !useBrowser && !validPlatformToken(c.token) {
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
		if err := c.applyConfiguredOrigin(); err != nil {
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
		if !pairing && c.certSHA256 == "" && !cmd.Flags().Changed("cert-sha256") {
			c.certSHA256 = existing.CertSHA256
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
		if err := ensurePrivateDirectory(dir); err != nil {
			return err
		}
		var device deviceProfile
		switch {
		case pairToken != "":
			c.loginBanner(cmd)
			device, err = c.redeemPair(cmd.Context(), base, pairToken)
		case useBrowser:
			var previous string
			if existing.DeviceID != "" && c.certSHA256 == existing.CertSHA256 {
				previous = existing.Token
			}
			device, err = c.browserLogin(cmd, interactive && !noOpen && !c.jsonOutput, previous)
			var start *deviceStartError
			if !pairing && errors.As(err, &start) {
				if err = c.confirmLoginCertificate(cmd, base, err); err == nil {
					device, err = c.browserLogin(cmd, interactive && !noOpen, "")
				}
			}
		default:
			c.loginBanner(cmd)
			err = c.verifyLoginToken(cmd.Context())
			if err != nil {
				if err = c.confirmLoginCertificate(cmd, base, err); err == nil {
					err = c.verifyLoginToken(cmd.Context())
				}
			}
		}
		if err != nil {
			return err
		}
		profile := localProfile{deviceProfile: device, Origin: c.origin, Token: c.token, CAFile: c.caFile, CertSHA256: c.certSHA256, Username: c.username}
		if err := writePrivateJSON(filepath.Join(dir, "profile.json"), profile); err != nil {
			return err
		}
		result := map[string]any{"profile": c.profileName, "origin": c.origin}
		if c.username != "" {
			result["username"] = c.username
		}
		result["cert_pinned"] = c.certSHA256 != ""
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
				return c.printLogin(cmd, result)
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
			defer cancel()
			path, sync, err := c.syncSSHAliases(ctx, true, sshConfig)
			if errors.Is(err, errNativeSSHDevice) {
				result["ssh_warning"] = err.Error()
				if !c.jsonOutput {
					fmt.Fprintln(cmd.ErrOrStderr(), err)
				}
				return c.printLogin(cmd, result)
			}
			if err != nil {
				return fmt.Errorf("profile saved; could not configure SSH aliases: %w", err)
			}
			result["ssh_config"], result["ssh_aliases"] = path, sync.Count
			if len(sync.Conflicts) != 0 {
				result["ssh_alias_conflicts"] = sync.Conflicts
			}
		}
		return c.printLogin(cmd, result)
	})
	if !pair {
		cmd.Flags().StringVar(&pairCode, "pair", "", "Sign in with a pair code from the Web Console")
		cmd.Flags().BoolVar(&stdin, "token-stdin", false, "Read one Platform API token from stdin")
		cmd.Flags().BoolVar(&browser, "browser", false, "Wait for device approval even without an interactive terminal")
	}
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "Print the approval URL without opening a browser")
	cmd.Flags().BoolVar(&noSSH, "no-ssh-config", false, "Save the profile without installing OpenSSH aliases")
	cmd.Flags().BoolVar(&installSSH, "install-ssh-config", true, "Install NAME.pock aliases in your OpenSSH configuration")
	cmd.Flags().StringVar(&sshConfig, "ssh-config", "", "Override the OpenSSH configuration file")
	return cmd
}

func (c *client) configurePairCode(value string) (string, error) {
	code, err := clientpair.Decode(value)
	if err != nil {
		return "", err
	}
	if c.certSHA256 != "" && code.CertSHA256 != "" && c.certSHA256 != code.CertSHA256 {
		return "", errors.New("pair code conflicts with --cert-sha256")
	}
	if code.CertSHA256 != "" {
		if _, err := decodeCertPin(code.CertSHA256); err != nil {
			return "", err
		}
		c.certSHA256 = code.CertSHA256
	}
	if code.Token != "" && !validPlatformToken(code.Token) {
		return "", errors.New("invalid token in pair code")
	}
	c.origin, c.explicitOrigin, c.token = code.Origin, true, ""
	return code.Token, nil
}

func (c *client) verifyLoginToken(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var control struct {
		Epoch     string `json:"control_epoch"`
		Principal struct {
			Username string `json:"username"`
		} `json:"principal"`
	}
	if err := c.get(ctx, "control", &control); err != nil {
		return err
	}
	if control.Epoch == "" {
		return errors.New("Platform login response did not contain a control epoch")
	}
	c.username = control.Principal.Username
	return nil
}

func (c *client) printLogin(cmd *cobra.Command, result map[string]any) error {
	if c.jsonOutput {
		return c.print(cmd, result)
	}
	user := ""
	if c.username != "" {
		user = " as " + terminalText(c.username)
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "✓ Signed in to %s%s\n", c.origin, user)
	if path, ok := result["ssh_config"]; ok {
		fmt.Fprintf(cmd.OutOrStdout(), "SSH aliases: %v in %v\n", result["ssh_aliases"], path)
		if conflicts, ok := result["ssh_alias_conflicts"]; ok {
			fmt.Fprintln(cmd.OutOrStdout(), "SSH alias conflicts:", conflicts)
		}
	}
	return err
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
