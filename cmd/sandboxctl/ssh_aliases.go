package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/crypto/ssh"

	"sandbox-platform/internal/brand"
)

var sshAliasLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
var errNativeSSHDevice = errors.New("native SSH aliases require a device login; run pock login --browser")

func (c *client) sshConfig() *cobra.Command {
	cmd := &cobra.Command{Use: "ssh-config", Short: "Manage native OpenSSH aliases"}
	cmd.AddCommand(c.sshAliasSyncCommand(false))
	return cmd
}

func (c *client) installSSHAliasesCommand() *cobra.Command {
	cmd := c.sshAliasSyncCommand(true)
	cmd.Use, cmd.Short = "install-ssh-aliases", "Install managed machine aliases in OpenSSH"
	return cmd
}
func (c *client) sshAliasSyncCommand(install bool) *cobra.Command {
	var target string
	cmd := sub("sync", "Refresh managed NAME.pock aliases from the selected profile", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		ctx, cancel := context.WithTimeout(cmd.Context(), 25*time.Second)
		defer cancel()
		if target != "" && !install {
			return errors.New("--ssh-config requires --install")
		}
		path, result, err := c.syncSSHAliases(ctx, install, target)
		if err != nil {
			return err
		}
		output := map[string]any{"profile": c.profileName, "ssh_config": path, "ssh_aliases": result.Count}
		if len(result.Conflicts) != 0 {
			output["ssh_alias_conflicts"] = result.Conflicts
		}
		return c.print(cmd, output)
	})
	cmd.Flags().BoolVar(&install, "install", install, "Install the generated Include in the user's OpenSSH config")
	cmd.Flags().StringVar(&target, "ssh-config", "", "Override the OpenSSH config file used by --install")
	return cmd
}

func (c *client) uninstallSSHAliasesCommand() *cobra.Command {
	return sub("uninstall-ssh-aliases", "Remove this profile's managed OpenSSH aliases", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		dir, err := c.localDirectory()
		if err != nil {
			return err
		}
		lock, err := lockPrivateDirectory(cmd.Context(), dir, ".ssh-config.lock")
		if err != nil {
			return err
		}
		defer lock.Close()
		marker := filepath.Join(dir, "installed-ssh.json")
		state, err := readInstalledSSH(marker)
		if err != nil || state.Profile == "" {
			return err
		}
		if state.Profile != c.profileName {
			return fmt.Errorf("OpenSSH Include belongs to profile %q", state.Profile)
		}
		generated := filepath.Join(dir, "managed-ssh.conf")
		if err := removeSSHInclude(cmd.Context(), state.Target, generated); err != nil {
			return err
		}
		for _, path := range []string{generated, filepath.Join(dir, "managed-known-hosts")} {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return os.Remove(marker)
	})
}

func removeSSHInclude(ctx context.Context, target, generated string) error {
	if err := protectedLocalPath(filepath.Dir(target), os.ModeDir, 0022); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	lock, err := sshFileLock(ctx, target+".sandboxctl.lock")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	raw, err := readSSHConfig(target)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	updated := bytes.Replace(raw, []byte(sshInclude(generated)), nil, 1)
	if bytes.Equal(raw, updated) {
		return nil
	}
	return writePrivateChecked(target, updated, func() error {
		current, err := readSSHConfig(target)
		if err != nil {
			return err
		}
		if !bytes.Equal(raw, current) {
			return fmt.Errorf("%s changed during removal", target)
		}
		return nil
	})
}

type sshSyncResult struct {
	Count     int
	Conflicts []string
}

func (c *client) syncSSHAliases(ctx context.Context, install bool, target string) (string, *sshSyncResult, error) {
	return c.updateSSHAliases(ctx, install, target, nil)
}

func (c *client) refreshInstalledSSHState(ctx context.Context, origin, token string) (*sshSyncResult, error) {
	dir, err := c.localDirectory()
	if err != nil {
		return nil, nil
	}
	// A CLI using an explicit URL and token may never have installed an
	// OpenSSH Include. Background refresh must not create local state then.
	if _, err := os.Lstat(filepath.Join(dir, "installed-ssh.json")); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	settings, err := c.readDaemonSettings()
	if err != nil || !settings.SSHSync {
		return nil, err
	}
	_, result, err := c.updateSSHAliases(ctx, false, "", &localProfile{Origin: origin, Token: token})
	return result, err
}

// An explicit installation may change the owning profile. Background refresh
// follows only an existing Include and the credential that started the watcher.
func (c *client) updateSSHAliases(ctx context.Context, install bool, target string, active *localProfile) (string, *sshSyncResult, error) {
	dir, err := c.localDirectory()
	if err != nil {
		return "", nil, err
	}
	lock, err := lockPrivateDirectory(ctx, dir, ".ssh-config.lock")
	if err != nil {
		return "", nil, err
	}
	defer lock.Close()
	marker := filepath.Join(dir, "installed-ssh.json")
	generated := filepath.Join(dir, "managed-ssh.conf")
	pinned, err := c.pinnedClient()
	if active != nil && errors.Is(err, os.ErrNotExist) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if active != nil && (active.Origin != pinned.origin || active.Token != "" && active.Token != pinned.token) {
		return "", nil, nil
	}
	var state installedSSH
	if install {
		if target == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", nil, err
			}
			target = filepath.Join(home, ".ssh", "config")
		}
	} else {
		state, err = readInstalledSSH(marker)
		if err != nil {
			return "", nil, err
		}
		if active != nil {
			if state.Profile != c.profileName {
				return "", nil, nil
			}
			body, err := readSSHConfig(state.Target)
			if errors.Is(err, os.ErrNotExist) {
				return "", nil, nil
			}
			if err != nil || !bytes.Contains(body, []byte(sshInclude(generated))) {
				return "", nil, err
			}
		}
		if state.Profile != "" && state.Profile != c.profileName {
			return "", nil, fmt.Errorf("OpenSSH Include belongs to profile %q; use ssh-config sync --install to switch profiles", state.Profile)
		}
		if !state.matchesOrigin(pinned.origin) {
			return "", nil, errManagedSSHOrigin
		}
		target = state.Target
	}
	result, err := c.writeSSHAliases(ctx, pinned, dir, generated)
	if err == nil && install {
		err = installSSHInclude(ctx, target, generated)
	}
	if err == nil && target != "" && (install || state.OriginPin == "") {
		err = writePrivateJSON(marker, installedSSH{Profile: c.profileName, Target: target, OriginPin: managedSSHOriginPin(pinned.origin)})
	}
	return generated, result, err
}

type installedSSH struct {
	Profile   string `json:"profile"`
	Target    string `json:"target"`
	OriginPin string `json:"origin_sha256,omitempty"`
}

func readInstalledSSH(marker string) (installedSSH, error) {
	var state installedSSH
	err := readPrivateJSON(marker, 16<<10, &state)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if !profileNamePattern.MatchString(state.Profile) || !filepath.IsAbs(state.Target) {
		return installedSSH{}, errors.New("invalid installed SSH configuration record")
	}
	return state, nil
}

func (c *client) writeSSHAliases(ctx context.Context, pinned *client, dir, generated string) (*sshSyncResult, error) {
	var discovered nativeSSHDiscovery
	if err := pinned.get(ctx, "ssh-endpoints", &discovered); err != nil && !sshEndpointNotFound(err) {
		return nil, err
	}
	if !discovered.Enabled {
		check := func() error { return c.checkSSHProfile(pinned) }
		if err := writePrivateChecked(filepath.Join(dir, "managed-known-hosts"), nil, check); err != nil {
			return nil, err
		}
		return &sshSyncResult{}, writePrivateChecked(generated, []byte("# Native SSH is unavailable on this platform.\n"), check)
	}
	return c.writeNativeSSHAliases(ctx, pinned, dir, generated, discovered)
}

func (c *client) checkSSHProfile(pinned *client) error {
	current, err := c.connectionProfile()
	if err != nil {
		return err
	}
	if pinned.origin != current.Origin || pinned.token != current.Token || pinned.certSHA256 != current.CertSHA256 {
		return errors.New("SSH profile changed during synchronization")
	}
	return nil
}

type nativeSSHDiscovery struct {
	Enabled bool `json:"enabled"`
	Device  bool `json:"device"`
	Items   []struct {
		Machine string `json:"machine_id"`
		Name    string `json:"name"`
		Host    string `json:"hostname"`
		Port    int    `json:"port"`
		HostKey string `json:"host_key"`
	} `json:"items"`
}

func sshEndpointNotFound(err error) bool {
	var api *apiError
	return errors.As(err, &api) && api.Status == http.StatusNotFound
}

func (c *client) writeNativeSSHAliases(ctx context.Context, pinned *client, dir, generated string, discovered nativeSSHDiscovery) (*sshSyncResult, error) {
	var identities string
	knownHosts := filepath.Join(dir, "managed-known-hosts")
	configs := "# Generated by " + brand.Command + " ssh-config sync.\n"
	var hostKeys strings.Builder
	result := &sshSyncResult{}
	if !discovered.Device {
		return nil, errNativeSSHDevice
	}
	profile, err := c.profileDirectory()
	if err != nil {
		return nil, err
	}
	identities, err = ensureManagedSSHIdentity(ctx, filepath.Join(profile, "ssh"))
	if err != nil {
		return nil, err
	}
	for _, path := range []string{identities, knownHosts} {
		if !filepath.IsAbs(path) || strings.ContainsAny(path, "\r\n\x00") || strings.Contains(path, "${") {
			return nil, errors.New("OpenSSH integration requires absolute paths without newlines or environment substitutions")
		}
	}
	counts := make(map[string]int, len(discovered.Items))
	for _, item := range discovered.Items {
		counts[strings.ToLower(item.Name)]++
	}
	var entries strings.Builder
	for _, item := range discovered.Items {
		label := strings.ToLower(item.Name)
		if !sshAliasLabel.MatchString(label) {
			continue
		}
		alias := label + ".pock"
		if counts[label] > 1 {
			if !slices.Contains(result.Conflicts, alias) {
				result.Conflicts = append(result.Conflicts, alias)
			}
			continue
		}
		domain := strings.Split(item.Host, ".")
		validHost := len(item.Host) <= 253 && len(domain) >= 2 && net.ParseIP(item.Host) == nil &&
			!slices.ContainsFunc(domain, func(label string) bool { return !sshAliasLabel.MatchString(label) })
		key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(item.HostKey))
		if err != nil || key.Type() != ssh.KeyAlgoED25519 || strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) != item.HostKey ||
			!safeMachineID.MatchString(item.Machine) || !validHost || item.Port < 1024 || item.Port > 65535 {
			return nil, errors.New("platform returned an invalid native SSH endpoint")
		}
		result.Count++
		pin := "pock-" + item.Machine
		fmt.Fprintf(&hostKeys, "%s %s\n", pin, item.HostKey)
		fmt.Fprintf(&entries, `Host %s
    HostName %s
    Port %d
    User %s
    HostKeyAlias %s
    ConnectTimeout 120
    BatchMode yes
    IdentitiesOnly yes
    IdentityAgent none
    IdentityFile %s
    PreferredAuthentications publickey
    StrictHostKeyChecking yes
    CheckHostIP no
    UpdateHostKeys no
    UserKnownHostsFile %s
    GlobalKnownHostsFile none
    ProxyCommand none
    ProxyJump none
    KnownHostsCommand none
    CanonicalizeHostname no
    ControlPath none

`, alias, item.Host, item.Port, defaultSSHUser, pin, sshConfigArg(strings.ReplaceAll(identities, "%", "%%")),
			sshConfigArg(strings.ReplaceAll(knownHosts, "%", "%%")))
	}
	if err := pinned.ensureNativeSSHKey(ctx, identities); err != nil {
		return nil, err
	}
	sort.Strings(result.Conflicts)
	if len(result.Conflicts) != 0 {
		configs += "# Skipped ambiguous aliases: " + strings.Join(result.Conflicts, ", ") + "\n"
	}
	configs += entries.String() + "Host *\n"
	check := func() error { return c.checkSSHProfile(pinned) }
	// Install pins first. If a write is interrupted, stale aliases fail
	// closed instead of trusting a replacement machine at a reused port.
	if err := writePrivateChecked(knownHosts, []byte(hostKeys.String()), check); err != nil {
		return nil, err
	}
	return result, writePrivateChecked(generated, []byte(configs), check)
}

func (c *client) ensureNativeSSHKey(ctx context.Context, identity string) error {
	key, err := managedSSHPublicKey(identity)
	if err != nil {
		return err
	}
	const path = "account/ssh-key?purpose=aliases"
	var linked struct {
		Key string `json:"public_key"`
	}
	if err := c.get(ctx, path, &linked); err == nil {
		if linked.Key == key {
			return nil
		}
	} else if !sshEndpointNotFound(err) {
		return err
	}
	h, err := c.intent(ctx, 0)
	if err != nil {
		return err
	}
	h.Set("Content-Type", "application/json")
	body, err := json.Marshal(map[string]string{"public_key": key})
	if err != nil {
		return err
	}
	resp, err := c.request(ctx, http.MethodPut, path, bytes.NewReader(body), h)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&linked); err != nil {
		return err
	}
	if linked.Key != key {
		return errors.New("platform did not confirm the alias SSH key")
	}
	return nil
}

func (c *client) refreshSSHAliases(cmd *cobra.Command) {
	if !c.useProfiles {
		return
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
	defer cancel()
	if _, err := c.refreshInstalledSSHState(ctx, c.origin, ""); err != nil {
		warning := "could not refresh managed SSH aliases; run pock ssh-config sync: " + err.Error()
		if c.jsonOutput {
			_ = json.NewEncoder(cmd.ErrOrStderr()).Encode(map[string]string{"warning": warning})
		} else {
			fmt.Fprintln(cmd.ErrOrStderr(), warning)
		}
	}
}

// Report only a locally installed Host entry pinned to this particular machine.
// A valid display name alone doesn't establish an alias (names can collide).
func (c *client) installedMachineAlias(name, id string) string {
	label := strings.ToLower(name)
	if !sshAliasLabel.MatchString(label) || !safeMachineID.MatchString(id) {
		return ""
	}
	dir, err := c.localDirectory()
	if err != nil {
		return ""
	}
	state, err := readInstalledSSH(filepath.Join(dir, "installed-ssh.json"))
	if err != nil || state.Profile != c.profileName || !state.matchesOrigin(c.origin) {
		return ""
	}
	generated := filepath.Join(dir, "managed-ssh.conf")
	config, err := readSSHConfig(state.Target)
	if err != nil || !bytes.Contains(config, []byte(sshInclude(generated))) {
		return ""
	}
	config, err = readSSHConfig(generated)
	if err != nil {
		return ""
	}
	native := label + ".pock"
	if _, entry, ok := strings.Cut("\n"+string(config), "\nHost "+native+"\n"); ok {
		entry, _, _ = strings.Cut(entry, "\nHost ")
		if strings.Contains(entry, "\n    HostKeyAlias pock-"+id+"\n") {
			return native
		}
	}
	return ""
}

func sshConfigArg(value string) string {
	return "\"" + strings.NewReplacer("\\", "\\\\", "\"", "\\\"").Replace(value) + "\""
}

func installSSHInclude(ctx context.Context, target, include string) error {
	if !filepath.IsAbs(target) {
		return errors.New("OpenSSH config path must be absolute")
	}
	if strings.ContainsAny(include, "*?[]%") {
		return errors.New("OpenSSH Include path must be a literal filename")
	}
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	if err := protectedLocalPath(parent, os.ModeDir, 0022); err != nil {
		return err
	}
	lock, err := sshFileLock(ctx, target+".sandboxctl.lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	return installConfigLines(target, sshInclude(include), true)
}

// An SSH Include must precede the user's Host entries. Shell startup hooks
// follow the user's existing initialization.
func installConfigLines(path, lines string, prepend bool) error {
	raw, err := readSSHConfig(path)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if bytes.Contains(raw, []byte(lines)) {
		return nil
	}
	var updated []byte
	if prepend {
		updated = append([]byte(lines), raw...)
	} else {
		updated = append(append(raw, '\n'), lines...)
	}
	return writePrivateChecked(path, updated, func() error {
		current, err := readSSHConfig(path)
		if !exists && errors.Is(err, os.ErrNotExist) || exists && err == nil && bytes.Equal(current, raw) {
			return nil
		}
		return fmt.Errorf("%s changed during installation; rerun the configuration command", path)
	})
}

func sshInclude(path string) string {
	return "# sandboxctl managed aliases\nInclude " + sshConfigArg(path) + "\n"
}

func ownsSSHConfig(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}

func readSSHConfig(path string) ([]byte, error) {
	return readProtected(path, 1<<20, 0o022, true)
}
