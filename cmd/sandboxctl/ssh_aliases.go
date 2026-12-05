package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"sandbox-platform/internal/brand"
)

const aliasSuffix = ".sandbox"

var sshAliasLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type sshAlias struct {
	name, machine string
}

func (c *client) visibleSSHAliases(ctx context.Context) ([]sshAlias, []string, error) {
	aliases := map[string]string{}
	machines := map[string]string{}
	ambiguous := map[string]bool{}
	for item, err := range c.machineInventory(ctx, "") {
		if err != nil {
			return nil, nil, err
		}
		label := strings.ToLower(item.Name)
		if !sshAliasLabel.MatchString(label) || !safeMachineID.MatchString(item.ID) {
			continue
		}
		host := label + aliasSuffix
		// Reserve collisions even if one entry is not a System machine.
		if previous, exists := machines[host]; exists && previous != item.ID {
			ambiguous[host] = true
		}
		machines[host] = item.ID
		managed := item.Capabilities.ManagedSSH
		if item.BootMode == "system" && managed != nil && managed.Status == "supported" && managed.Constraints.ManageAllowed != nil && *managed.Constraints.ManageAllowed {
			aliases[host] = item.ID
		}
	}

	result := make([]sshAlias, 0, len(aliases))
	var conflicts []string
	for host, machine := range aliases {
		if ambiguous[host] {
			conflicts = append(conflicts, host)
		} else {
			result = append(result, sshAlias{host, machine})
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].name < result[j].name })
	sort.Strings(conflicts)
	return result, conflicts, nil
}

func (c *client) requireSSHAlias(ctx context.Context, alias, machine string) error {
	label, allowed := strings.CutSuffix(alias, aliasSuffix)
	if !allowed || !sshAliasLabel.MatchString(label) || !safeMachineID.MatchString(machine) {
		return errors.New("invalid managed SSH alias")
	}
	aliases, conflicts, err := c.visibleSSHAliases(ctx)
	if err != nil {
		return err
	}
	if slices.Contains(aliases, sshAlias{alias, machine}) {
		return nil
	}
	if slices.Contains(conflicts, alias) {
		return fmt.Errorf("SSH alias %s is ambiguous; use a machine ID with pock ssh", alias)
	}
	return fmt.Errorf("SSH alias %s no longer identifies its configured machine; run pock ssh-config sync", alias)
}

func (c *client) installSSHAliasesCommand() *cobra.Command {
	cmd := c.sshAliasSyncCommand(true)
	cmd.Use, cmd.Short = "install-ssh-aliases", "Install managed machine aliases in OpenSSH"
	return cmd
}

func (c *client) sshConfigSync() *cobra.Command {
	return c.sshAliasSyncCommand(false)
}

func (c *client) sshAliasSyncCommand(install bool) *cobra.Command {
	var target string
	cmd := sub("sync", "Refresh managed NAME.sandbox aliases from the selected profile", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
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
		if err := os.Remove(generated); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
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
	aliases, conflicts, err := pinned.visibleSSHAliases(ctx)
	if err != nil {
		return nil, err
	}
	profile, err := c.profileDirectory()
	if err != nil {
		return nil, err
	}
	binary, err := os.Executable()
	if err != nil {
		return nil, err
	}
	identity, err := ensureManagedSSHIdentity(ctx, filepath.Join(profile, "ssh"))
	if err != nil {
		return nil, err
	}
	config, err := managedSSHConfig(binary, dir, c.profileName, pinned.origin, identity, aliases)
	if err != nil {
		return nil, err
	}
	if len(conflicts) != 0 {
		config = "# Skipped ambiguous aliases: " + strings.Join(conflicts, ", ") + "\n" + config
	}
	err = writePrivateChecked(generated, []byte(config), func() error {
		current, err := c.connectionProfile()
		if err != nil {
			return err
		}
		if pinned.origin != current.Origin || pinned.token != current.Token || pinned.certSHA256 != current.CertSHA256 {
			return errors.New("SSH profile changed during synchronization")
		}
		return nil
	})
	return &sshSyncResult{Count: len(aliases), Conflicts: conflicts}, err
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
	alias := label + aliasSuffix
	_, host, found := strings.Cut("\n"+string(config), "\nHost "+alias+"\n")
	if err != nil || !found {
		return ""
	}
	host, _, _ = strings.Cut(host, "\nHost ")
	proxy := " managed-ssh-proxy --origin-sha256 " + managedSSHOriginPin(c.origin) + " " + id + " " + alias + "\n"
	if !strings.Contains(host, proxy) {
		return ""
	}
	return alias
}

func managedSSHConfig(binary, dir, profile, origin, identity string, aliases []sshAlias) (string, error) {
	for _, value := range []string{binary, dir, identity} {
		if !filepath.IsAbs(value) || strings.ContainsAny(value, "\r\n\x00") || strings.Contains(value, "${") {
			return "", errors.New("OpenSSH integration requires absolute paths without newlines or environment substitutions")
		}
	}
	exec := openSSHCommandWord(binary) + " --config-dir " + openSSHCommandWord(dir) + " --profile " + profile
	originFlag := " --origin-sha256 " + managedSSHOriginPin(origin)
	var config strings.Builder
	config.WriteString("# Generated by " + brand.Command + " ssh-config sync.\n")
	for _, alias := range aliases {
		label, ok := strings.CutSuffix(alias.name, aliasSuffix)
		if !ok || !sshAliasLabel.MatchString(label) || !safeMachineID.MatchString(alias.machine) {
			return "", errors.New("unsafe OpenSSH alias")
		}
		proxy := exec + " managed-ssh-proxy" + originFlag + " " + alias.machine + " " + alias.name
		hostKey := exec + " managed-ssh-host-key" + originFlag + " " + alias.machine
		fmt.Fprintf(&config, `Host %s
    HostName %s
    User %s
    ConnectTimeout 90
    BatchMode yes
    CanonicalizeHostname no
    ControlMaster no
    ControlPath none
    ControlPersist no
    IdentityAgent none
    IdentitiesOnly yes
    IdentityFile %s
    PreferredAuthentications publickey
    StrictHostKeyChecking yes
    CheckHostIP no
    UpdateHostKeys no
    UserKnownHostsFile /dev/null
    GlobalKnownHostsFile /dev/null
    HostKeyAlias sandbox-%s
    ProxyCommand %s
    KnownHostsCommand %s

`, alias.name, alias.name, defaultSSHUser, sshConfigArg(strings.ReplaceAll(identity, "%", "%%")), alias.machine,
			proxy, hostKey)
	}
	fmt.Fprintf(&config, "Host *.sandbox\n    ProxyCommand %s managed-ssh-missing-alias\nHost *\n", exec)
	return config.String(), nil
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

func (c *client) managedAliasCommand(proxy bool) *cobra.Command {
	use, help, count := "managed-ssh-host-key MACHINE", "Read a host pin for an installed OpenSSH alias", 1
	if proxy {
		use, help, count = "managed-ssh-proxy MACHINE ALIAS", "Proxy an installed OpenSSH alias", 2
	}
	var expectedOrigin string
	cmd := sub(use, help, cobra.ExactArgs(count), func(cmd *cobra.Command, args []string) error {
		pinned, err := c.pinnedManagedSSHClient(expectedOrigin)
		if err != nil {
			return err
		}
		if !proxy {
			return pinned.printSSHHostKey(cmd, args[0], true)
		}
		verify, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
		defer cancel()
		if err := pinned.requireSSHAlias(verify, args[1], args[0]); err != nil {
			return err
		}
		return pinned.proxySSH(cmd, args[0], true, "")
	})
	cmd.Flags().StringVar(&expectedOrigin, "origin-sha256", "", "Saved Platform origin fingerprint")
	cmd.Hidden = true
	return cmd
}

func missingSSHAlias() *cobra.Command {
	cmd := sub("managed-ssh-missing-alias", "Refuse an unsynced .sandbox alias", cobra.NoArgs, func(_ *cobra.Command, _ []string) error {
		return errors.New("managed SSH alias is not configured; run pock ssh-config sync")
	})
	cmd.Hidden = true
	return cmd
}
