package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"sandbox-platform/internal/buildinfo"
)

func organizeHelp(root *cobra.Command) {
	root.AddGroup(&cobra.Group{ID: "machines", Title: "Machines:"}, &cobra.Group{ID: "client", Title: "Client:"})
	for _, cmd := range root.Commands() {
		switch cmd.Name() {
		case "machine", "new", "connect", "list", "fork", "reboot", "snapshots", "disks", "agent", "env", "cp", "desktop":
			cmd.GroupID = "machines"
		case "auth", "menubar", "config", "completions", "upgrade", "version":
			cmd.GroupID = "client"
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

func clientUpgradeCommand() *cobra.Command {
	cmd := sub("upgrade", "Print the installer command for the latest CLI and menu bar app", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "curl -fsSL https://raw.githubusercontent.com/Zhenyu-Sun-86587/platform-smolvm/main/install-client.sh | sh -s -- --tag latest")
		return err
	})
	cmd.Aliases = []string{"update"}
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
