package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"sandbox-platform/internal/brand"
	"sandbox-platform/internal/buildinfo"
)

//go:embed client_skill.md
var clientSkill string

type clientInstallChoices struct {
	Version     int    `json:"version"`
	Binary      string `json:"binary"`
	Shell       string `json:"shell,omitempty"`
	Path        bool   `json:"path"`
	Completions bool   `json:"completions"`
	Daemon      bool   `json:"daemon"`
	Bridge      bool   `json:"bridge"`
	MenuBar     bool   `json:"menubar"`
	MenuApp     string `json:"menubar_app,omitempty"`
	Skills      bool   `json:"skills"`
}

func (c *client) clientInstallCommand() *cobra.Command {
	client := &cobra.Command{Use: "client", Short: "Manage client components from local release artifacts"}
	client.AddCommand(sub("skill", "Print this release's CLI Skill", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		_, err := io.WriteString(cmd.OutOrStdout(), strings.ReplaceAll(clientSkill, "CLIENT_RELEASE_VERSION", buildinfo.Version))
		return err
	}))
	for _, verb := range []string{"install", "update"} {
		var source, binaryDir, menuSource, checksum string
		var path, completions, daemon, bridge, menu, skills, yes bool
		command := sub(verb, strings.ToUpper(verb[:1])+verb[1:]+" the client from local release artifacts", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			config, err := c.localDirectory()
			if err != nil {
				return err
			}
			if err := ensurePrivateDirectory(config); err != nil {
				return err
			}
			lock, err := sshFileLock(cmd.Context(), filepath.Join(config, ".client-install.lock"))
			if err != nil {
				return err
			}
			defer lock.Close()
			manifest := filepath.Join(config, "client-install.json")
			choices := clientInstallChoices{Version: 1, Binary: filepath.Join(home, ".local", "bin", brand.Command), Shell: filepath.Base(os.Getenv("SHELL"))}
			existing, err := readPrivate(manifest, 32<<10)
			if err == nil {
				if json.Unmarshal(existing, &choices) != nil || choices.Version != 1 || !filepath.IsAbs(choices.Binary) {
					return errors.New("invalid saved client installation")
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			} else if verb == "update" {
				return errors.New("run pock client install before updating")
			} else if yes {
				switch choices.Shell {
				case "bash", "zsh", "fish":
					choices.Path, choices.Completions = true, true
				}
			}
			prior := choices
			choices.Binary = filepath.Join(filepath.Dir(choices.Binary), brand.Command)
			if cmd.Flags().Changed("bin-dir") {
				if !filepath.IsAbs(binaryDir) {
					return errors.New("--bin-dir requires an absolute path")
				}
				choices.Binary = filepath.Join(binaryDir, brand.Command)
			}
			if cmd.Flags().Changed("path") {
				choices.Path = path
			}
			if cmd.Flags().Changed("completions") {
				choices.Completions = completions
			}
			if cmd.Flags().Changed("daemon") {
				choices.Daemon = daemon
			}
			if cmd.Flags().Changed("bridge") {
				choices.Bridge = bridge
			}
			if menuSource != "" {
				choices.MenuBar = true
			}
			if cmd.Flags().Changed("menubar") {
				choices.MenuBar = menu
			}
			if cmd.Flags().Changed("skills") {
				choices.Skills = skills
			}
			if menuSource != "" && !choices.MenuBar {
				return errors.New("--menubar-app requires an enabled menu bar installation")
			}
			if choices.MenuBar && runtime.GOOS != "darwin" {
				return errors.New("the menu bar app can only be installed on macOS")
			}
			if choices.MenuBar && menuSource == "" && choices.MenuApp == "" {
				return errors.New("provide the local app bundle with --menubar-app")
			}
			if (choices.Path || choices.Completions) && choices.Shell != "bash" && choices.Shell != "zsh" && choices.Shell != "fish" {
				return errors.New("PATH and completions require a bash, zsh or fish SHELL")
			}
			if source == "" {
				if verb == "update" {
					return errors.New("provide the new release's pock with --binary")
				}
				source, err = os.Executable()
				if err != nil {
					return err
				}
			}
			if err := installClientBinary(source, choices.Binary, checksum); err != nil {
				return err
			}
			if choices.Path || choices.Completions || prior.Path || prior.Completions {
				if err := installClientShell(cmd.Context(), home, config, choices); err != nil {
					return err
				}
			}
			if choices.Skills || prior.Skills {
				if err := installClientSkill(cmd.Context(), config, choices); err != nil {
					return err
				}
			}
			if choices.MenuBar && menuSource != "" {
				choices.MenuApp, err = installClientMenu(cmd.Context(), menuSource, home)
				if err != nil {
					return err
				}
			}
			// Commit the user's choices before invoking an installed component.
			// A subsequent update can retry services after an unavailable OS manager.
			raw, err := json.Marshal(choices)
			if err != nil {
				return err
			}
			if err := writePrivate(manifest, raw); err != nil {
				return err
			}
			if choices.Daemon || cmd.Flags().Changed("daemon") || cmd.Flags().Changed("bridge") {
				if err := c.applyClientDaemon(cmd.Context(), home, config, choices, choices.Daemon || cmd.Flags().Changed("daemon"), cmd.Flags().Changed("bridge")); err != nil {
					return fmt.Errorf("client installed at %s; daemon setup failed: %w", choices.Binary, err)
				}
			}
			return c.print(cmd, choices)
		})
		command.Flags().StringVar(&source, "binary", "", "Local pock release binary")
		command.Flags().StringVar(&source, "source", "", "Local pock release binary (alias for --binary)")
		command.MarkFlagsMutuallyExclusive("binary", "source")
		command.Flags().StringVar(&binaryDir, "bin-dir", "", "Install the CLI into this absolute directory")
		command.Flags().StringVar(&checksum, "sha256", "", "Verify the local CLI against this SHA-256 digest")
		command.Flags().BoolVar(&path, "path", false, "Add the installed CLI directory to PATH")
		command.Flags().BoolVar(&completions, "completions", false, "Install completions from the pock command tree")
		command.Flags().BoolVar(&daemon, "daemon", false, "Enable the per-user daemon at login")
		command.Flags().BoolVar(&bridge, "bridge", false, "Enable owner-device file and clipboard sharing")
		command.Flags().BoolVar(&menu, "menubar", false, "Keep the menu bar app among selected components")
		command.Flags().StringVar(&menuSource, "menubar-app", "", "Local macOS Pocket Menu bundle")
		command.Flags().BoolVar(&skills, "skills", false, "Install the current CLI Skill in the local client directory")
		command.Flags().BoolVar(&yes, "yes", false, "Enable PATH and completions for a first install on a supported shell")
		client.AddCommand(command)
	}
	return client
}

func installClientBinary(source, destination, checksum string) error {
	fd, err := unix.Open(source, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: source, Err: err}
	}
	binary := os.NewFile(uintptr(fd), source)
	defer binary.Close()
	info, err := binary.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 256<<20 || info.Mode().Perm()&0o111 == 0 {
		return errors.New("client artifact must be a regular executable no larger than 256 MiB")
	}
	if checksum != "" {
		decoded, err := hex.DecodeString(checksum)
		if err != nil || len(decoded) != sha256.Size {
			return errors.New("invalid --sha256 digest")
		}
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	if existing, err := os.Lstat(destination); err == nil {
		if !existing.Mode().IsRegular() || !ownsSSHConfig(existing) {
			return errors.New("client destination must be a regular file owned by the current user")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	out, err := os.CreateTemp(filepath.Dir(destination), ".sandboxctl-install-")
	if err != nil {
		return err
	}
	defer out.Close()
	defer os.Remove(out.Name())
	digest := sha256.New()
	written, err := io.Copy(io.MultiWriter(out, digest), io.LimitReader(binary, 256<<20+1))
	if err != nil {
		return err
	}
	if written != info.Size() {
		return errors.New("client artifact changed while being read")
	}
	if checksum != "" && !strings.EqualFold(hex.EncodeToString(digest.Sum(nil)), checksum) {
		return errors.New("client artifact SHA-256 digest does not match")
	}
	if err := out.Chmod(0o755); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(out.Name(), destination)
}

func installClientShell(ctx context.Context, home, config string, options clientInstallChoices) error {
	location := filepath.Join(config, "client-shell")
	if !options.Path && !options.Completions {
		if err := os.Remove(location); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	dir := filepath.Dir(options.Binary)
	if strings.ContainsAny(dir+location, "\r\n\x00") {
		return errors.New("client shell files require paths without control characters")
	}
	var startup, shellScript string
	var completion []byte
	if options.Completions {
		var err error
		completion, err = clientReleaseAsset(ctx, options.Binary, "completion", options.Shell)
		if err != nil {
			return fmt.Errorf("generate %s completions from installed CLI: %w", options.Shell, err)
		}
	}
	switch options.Shell {
	case "bash":
		startup = filepath.Join(home, ".bashrc")
		if options.Path {
			// On macOS a login profile can also source .bashrc.
			shellScript = "if [ \"${PATH%%:*}\" != " + shellWord(dir) + " ]; then export PATH=" + shellWord(dir) + ":\"$PATH\"; fi\n"
		}
	case "zsh":
		startup = filepath.Join(home, ".zshrc")
		if options.Path {
			shellScript = "export PATH=" + shellWord(dir) + ":\"$PATH\"\n"
		}
		if options.Completions {
			shellScript += "if ! whence compdef >/dev/null; then autoload -Uz compinit && compinit; fi\n"
		}
	case "fish":
		dirWord := "'" + strings.NewReplacer("\\", "\\\\", "'", "\\'").Replace(dir) + "'"
		startup = filepath.Join(home, ".config", "fish", "conf.d", "sandboxctl.fish")
		if options.Path {
			shellScript = "fish_add_path -- " + dirWord + "\n"
		}

	}
	if err := writePrivate(location, append([]byte(shellScript), completion...)); err != nil {
		return err
	}
	locWord := shellWord(location)
	if options.Shell == "fish" {
		locWord = "'" + strings.NewReplacer("\\", "\\\\", "'", "\\'").Replace(location) + "'"
	}
	// A guarded startup reference allows an opt-out to remove the owned
	// generated file without removing or overwriting unrelated shell setup.
	statement := "if [ -r " + locWord + " ]; then . " + locWord + "; fi"
	if options.Shell == "fish" {
		statement = "if test -r " + locWord + "; source " + locWord + "; end"
	}
	if err := os.MkdirAll(filepath.Dir(startup), 0o700); err != nil {
		return err
	}
	line := "# sandboxctl client integration\n" + statement + "\n"
	if err := installConfigLines(startup, line, false); err != nil {
		return err
	}
	if options.Shell == "bash" && runtime.GOOS == "darwin" {
		// Terminal starts a login shell. Bash reads the first existing login
		// profile, which may already source .bashrc or contain unrelated setup.
		login := filepath.Join(home, ".bash_profile")
		for _, name := range []string{".bash_profile", ".bash_login", ".profile"} {
			candidate := filepath.Join(home, name)
			if _, err := os.Lstat(candidate); err == nil {
				login = candidate
				break
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		// A shared .profile may also be read by sh.
		return installConfigLines(login, "# sandboxctl client integration\nif [ -n \"${BASH_VERSION:-}\" ]; then "+statement+"; fi\n", false)
	}
	return nil
}

func installClientSkill(ctx context.Context, config string, options clientInstallChoices) error {
	skill := filepath.Join(config, "skills", "sandboxctl", "SKILL.md")
	if !options.Skills {
		if err := os.Remove(skill); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := ensurePrivateDirectory(filepath.Dir(skill)); err != nil {
		return err
	}
	content, err := clientReleaseAsset(ctx, options.Binary, "client", "skill")
	if err != nil {
		return fmt.Errorf("read the installed release's CLI Skill: %w", err)
	}
	return writePrivate(skill, content)
}

func clientReleaseAsset(ctx context.Context, binary string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, binary, args...)
	child.Env = localClientProcessEnv()
	out, err := child.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := child.Start(); err != nil {
		return nil, err
	}
	const maximum = 2 << 20
	data, readErr := io.ReadAll(io.LimitReader(out, maximum+1))
	if len(data) > maximum || readErr != nil {
		_ = child.Process.Kill()
	}
	waitErr := child.Wait()
	if readErr != nil {
		return nil, readErr
	}
	if len(data) > maximum {
		return nil, errors.New("client release asset exceeds its size limit")
	}
	if waitErr != nil {
		return nil, waitErr
	}
	if len(data) == 0 {
		return nil, errors.New("client release asset is empty")
	}
	return data, nil
}

func installClientMenu(ctx context.Context, source, home string) (string, error) {
	if runtime.GOOS != "darwin" {
		return "", errors.New("menu bar installation requires macOS")
	}
	appID, err := exec.CommandContext(ctx, "/usr/bin/plutil", "-extract", "CFBundleIdentifier", "raw", "-o", "-", filepath.Join(source, "Contents", "Info.plist")).Output()
	if err != nil || strings.TrimSpace(string(appID)) != menuBarBundleID {
		return "", errors.New("choose a Pocket Menu release bundle")
	}
	target := filepath.Join(home, "Applications", "Sandbox Menu.app")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", err
	}
	directory, err := os.MkdirTemp(filepath.Dir(target), ".sandbox-menu-install-")
	if err != nil {
		return "", err
	}
	preservePrior := false
	defer func() {
		if !preservePrior {
			_ = os.RemoveAll(directory)
		}
	}()
	stage := filepath.Join(directory, "Sandbox Menu.app")
	if err := exec.CommandContext(ctx, "/usr/bin/ditto", source, stage).Run(); err != nil {
		return "", err
	}
	previous := filepath.Join(directory, "previous.app")
	hadPrevious := false
	if info, err := os.Lstat(target); err == nil {
		if !info.IsDir() || !ownsSSHConfig(info) {
			return "", errors.New("existing menu bar app must be owned by the current user")
		}
		if err := os.Rename(target, previous); err != nil {
			return "", err
		}
		hadPrevious = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.Rename(stage, target); err != nil {
		if hadPrevious {
			if restoreErr := os.Rename(previous, target); restoreErr != nil {
				preservePrior = true
				return "", fmt.Errorf("install failed: %v; restore the prior app from %s: %w", err, previous, restoreErr)
			}
		}
		return "", err
	}
	return target, nil
}

func (c *client) applyClientDaemon(ctx context.Context, home, config string, options clientInstallChoices, manageDaemon, changeBridge bool) error {
	if changeBridge {
		if err := c.editDaemonSettings(ctx, func(settings *daemonSettings) error {
			return c.setLocalBridge(settings, options.Bridge)
		}); err != nil {
			return err
		}
	}
	if !manageDaemon {
		return nil
	}
	arguments := []string{options.Binary, "--config-dir", config, "--profile", c.profileName, "daemon", "run"}
	for _, arg := range arguments {
		if strings.ContainsAny(arg, "\r\n\x00") {
			return errors.New("daemon arguments require paths without control characters")
		}
	}
	digest := sha256.Sum256([]byte(config + "\x00" + c.profileName))
	label := fmt.Sprintf("org.smolvm.sandboxctl.%x", digest[:8])
	manager, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		directory := filepath.Join(home, "Library", "LaunchAgents")
		if err := os.MkdirAll(directory, 0o755); err != nil {
			return err
		}
		plist := filepath.Join(directory, label+".plist")
		domain := fmt.Sprintf("gui/%d", os.Geteuid())
		if !options.Daemon {
			if err := removeClientService(plist); err != nil {
				return err
			}
			_ = exec.CommandContext(manager, "/bin/launchctl", "bootout", domain+"/"+label).Run()
			_, err := c.daemonStop(ctx)
			return err
		}
		if err := exec.CommandContext(manager, "/bin/launchctl", "print", domain).Run(); err != nil {
			return fmt.Errorf("user LaunchAgent manager is unavailable: %w", err)
		}
		if _, err := c.daemonStop(ctx); err != nil {
			return err
		}
		var contents bytes.Buffer
		contents.WriteString(xml.Header + `<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd"><plist version="1.0"><dict><key>Label</key><string>` + label + `</string><key>RunAtLoad</key><true/><key>ProgramArguments</key><array>`)
		for _, arg := range arguments {
			contents.WriteString("<string>")
			_ = xml.EscapeText(&contents, []byte(arg))
			contents.WriteString("</string>")
		}
		contents.WriteString("</array></dict></plist>")
		if err := writePrivate(plist, contents.Bytes()); err != nil {
			return err
		}
		_ = exec.CommandContext(manager, "/bin/launchctl", "bootout", domain+"/"+label).Run()
		return exec.CommandContext(manager, "/bin/launchctl", "bootstrap", domain, plist).Run()
	case "linux":
		directory := filepath.Join(home, ".config", "systemd", "user")
		if err := os.MkdirAll(directory, 0o755); err != nil {
			return err
		}
		name := label + ".service"
		unit := filepath.Join(directory, name)
		if !options.Daemon {
			if _, err := os.Lstat(unit); err == nil {
				if err := exec.CommandContext(manager, "systemctl", "--user", "disable", "--now", name).Run(); err != nil {
					return err
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err := removeClientService(unit); err != nil {
				return err
			}
			_, err := c.daemonStop(ctx)
			return err
		}
		if err := exec.CommandContext(manager, "systemctl", "--user", "show-environment").Run(); err != nil {
			return fmt.Errorf("user systemd manager is unavailable: %w", err)
		}
		if _, err := c.daemonStop(ctx); err != nil {
			return err
		}
		for i, arg := range arguments {
			arguments[i] = "\"" + strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "%", "%%", "$", "$$").Replace(arg) + "\""
		}
		contents := "[Unit]\nDescription=Sandbox Platform desktop daemon\n\n[Service]\nType=simple\nExecStart=" +
			strings.Join(arguments, " ") + "\nRestart=on-failure\n\n[Install]\nWantedBy=default.target\n"
		if err := writePrivate(unit, []byte(contents)); err != nil {
			return err
		}
		if err := exec.CommandContext(manager, "systemctl", "--user", "daemon-reload").Run(); err != nil {
			return err
		}
		return exec.CommandContext(manager, "systemctl", "--user", "enable", "--now", name).Run()
	default:
		return errors.New("persistent daemon installation requires macOS or Linux")
	}
}

func removeClientService(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
