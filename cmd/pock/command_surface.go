package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	platform "sandbox-platform"
	"sandbox-platform/internal/buildinfo"
)

func organizeHelp(root *cobra.Command) {
	root.AddGroup(&cobra.Group{ID: "machines", Title: "Machines:"}, &cobra.Group{ID: "client", Title: "Client:"},
		&cobra.Group{ID: "advanced", Title: "Advanced installation:"})
	for _, cmd := range root.Commands() {
		switch cmd.Name() {
		case "machine", "new", "connect", "list", "fork", "start", "stop", "reboot", "snapshots", "disks", "agent", "env", "cp", "handoff", "handback", "desktop":
			cmd.GroupID = "machines"
		case "auth", "menubar", "local", "config", "completions", "update", "version":
			cmd.GroupID = "client"
		case "client":
			cmd.GroupID = "advanced"
		default:
			cmd.Hidden = true
		}
	}
	// Cobra otherwise prints its built-in help command even when hidden.
	root.SetHelpCommandGroupID("client")
	root.SetUsageTemplate(strings.ReplaceAll(root.UsageTemplate(), `(or .IsAvailableCommand (eq .Name "help"))`, ".IsAvailableCommand"))
	for _, flag := range []string{"control-epoch", "idempotency-key", "revision", "generation", "strict-result", "wait-timeout", "no-wait", "config-dir"} {
		_ = root.PersistentFlags().MarkHidden(flag)
	}
}

func (c *client) configCommand() *cobra.Command {
	group := &cobra.Command{Use: "config", Short: "Read and change local CLI settings"}
	group.AddCommand(c.profileStatus(), c.daemonCommand(), c.sshConfig())
	c.addConfigSettings(group)
	return group
}

func (c *client) clientUpgradeCommand() *cobra.Command {
	var printOnly bool
	cmd := sub("update", "Update the local Pocket client to the latest release", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		if printOnly {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "curl -fsSL https://raw.githubusercontent.com/Zhenyu-Sun-86587/platform-smolvm/main/install-client.sh | sh -s -- --tag latest")
			return err
		}
		config, err := c.localDirectory()
		if err != nil {
			return err
		}
		var choices clientInstallChoices
		if err := readPrivateJSON(filepath.Join(config, "client-install.json"), 32<<10, &choices); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return errors.New("no managed Pocket installation found; run the installer shown by pock update --print first")
			}
			return err
		}
		if choices.Version != 1 || !filepath.IsAbs(choices.Binary) {
			return errors.New("invalid saved client installation")
		}
		args := []string{"-s", "--", "--tag", "latest", "--update-from", buildinfo.Version, "--bin-dir", filepath.Dir(choices.Binary)}
		if !choices.MenuBar {
			args = append(args, "--cli-only")
		}
		installer := exec.CommandContext(cmd.Context(), "sh", args...)
		installer.Env = append(os.Environ(), "POCK_CONFIG_DIR="+config, "DEEPFORK_REPO=Zhenyu-Sun-86587/platform-smolvm")
		installer.Stdin = strings.NewReader(platform.ClientInstaller)
		installer.Stdout, installer.Stderr = cmd.OutOrStdout(), cmd.ErrOrStderr()
		if err := installer.Run(); err != nil {
			return fmt.Errorf("Pocket update failed: %w", err)
		}
		return nil
	})
	cmd.Aliases = []string{"upgrade"}
	cmd.Flags().BoolVar(&printOnly, "print", false, "Print the manual installer command without running it")
	return cmd
}

func versionCommand() *cobra.Command {
	return sub("version", "Show the CLI version", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), cmd.Root().Name(), "version", buildinfo.Version)
		return err
	})
}

func completionsCommand() *cobra.Command {
	group := &cobra.Command{Use: "completions", Aliases: []string{"completion"}, Short: "Generate shell tab-completion scripts"}
	for _, shell := range []string{"bash", "zsh", "fish", "powershell"} {
		var noDesc bool
		cmd := sub(shell, "Generate completions for "+shell, cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
			root, out := cmd.Root(), cmd.OutOrStdout()
			switch shell {
			case "bash":
				return root.GenBashCompletionV2(out, !noDesc)
			case "fish":
				return root.GenFishCompletion(out, !noDesc)
			case "zsh":
				if noDesc {
					return root.GenZshCompletionNoDesc(out)
				}
				return root.GenZshCompletion(out)
			default:
				if noDesc {
					return root.GenPowerShellCompletion(out)
				}
				return root.GenPowerShellCompletionWithDesc(out)
			}
		})
		cmd.Flags().BoolVar(&noDesc, "no-descriptions", false, "Omit completion descriptions")
		group.AddCommand(cmd)
	}
	return group
}
