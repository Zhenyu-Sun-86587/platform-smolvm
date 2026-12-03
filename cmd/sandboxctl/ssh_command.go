package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

type sshOptions struct {
	user, identity string
	batch, legacy  bool
}

func (c *client) ssh() *cobra.Command {
	var opts sshOptions
	command := sub("connect MACHINE [-- COMMAND [ARG...]]", "Open an interactive shell in a machine", cobra.MinimumNArgs(1), func(cmd *cobra.Command, args []string) error {
		if len(args) > 1 && cmd.ArgsLenAtDash() != 1 {
			return errors.New("put the remote SSH command after --")
		}
		return c.connect(cmd, args, opts)
	})
	command.Aliases = []string{"ssh"}
	command.Flags().StringVar(&opts.user, "user", "root", "Guest SSH user")
	command.Flags().StringVar(&opts.identity, "identity", "", "Use an enrolled OpenSSH private key on the legacy tunnel")
	command.Flags().BoolVar(&opts.legacy, "legacy", false, "Use enrolled keys or an SSH agent on the published SSH service")
	command.Flags().BoolVar(&opts.batch, "batch-mode", false, "Disable OpenSSH password and confirmation prompts")
	return command
}

func (c *client) connect(cmd *cobra.Command, args []string, opts sshOptions) error {
	id, err := c.machineID(cmd.Context(), args[0])
	if err != nil {
		return err
	}
	if !safeMachineID.MatchString(id) || !safeSSHUser.MatchString(opts.user) {
		return errors.New("invalid machine ID or SSH user")
	}
	if err := c.setup(); err != nil {
		return err
	}
	discoverManaged := opts.identity == "" && !opts.legacy && opts.user == "root"
	var managed bool
	var pin string
	if discoverManaged || !c.jsonOutput {
		current, readErr := c.readSSHMachine(cmd.Context(), id)
		if discoverManaged {
			if readErr != nil {
				return readErr
			}
			managed, pin, err = current.managedSSH()
			if err != nil {
				return err
			}
		}
		// Legacy SSH can still connect when the optional status read fails.
		if !c.jsonOutput && readErr == nil && (current.PowerState == "hibernated" || current.PowerState == "standby") {
			name := current.Name
			if name == "" || strings.IndexFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
				name = id
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Waking machine %s…\n", name)
		}
	}
	if managed {
		input, ok := cmd.InOrStdin().(*os.File)
		tty := len(args) == 1 && ok && term.IsTerminal(int(input.Fd()))
		cols, rows := terminalSize(cmd.InOrStdin())
		request := commandArgs(args[1:], "", "root")
		request["tty"], request["cols"], request["rows"] = tty, cols, rows
		request["ssh_host_key"] = pin
		return c.openTerminal(cmd, res("machines", id)+"/ssh-tunnel?managed=1", execOutput{ID: id}, request, tty)
	}
	base, err := c.sshHelperCommand()
	if err != nil {
		return err
	}
	options := []string{
		"-F", os.DevNull,
		"-o", "StrictHostKeyChecking=yes",
		"-o", "CheckHostIP=no",
		"-o", "UpdateHostKeys=no",
		"-o", "GlobalKnownHostsFile=" + os.DevNull,
		"-o", "UserKnownHostsFile=" + os.DevNull,
		"-o", "HostKeyAlias=sandbox-" + id,
		"-o", "ProxyCommand=" + base + " ssh-proxy --machine " + id,
		"-o", "KnownHostsCommand=" + base + " ssh-host-key --if-ready " + id,
		"-l", opts.user,
	}
	if opts.identity != "" {
		options = append(options, "-i", opts.identity, "-o", "IdentitiesOnly=yes")
	}
	if opts.batch {
		options = append(options, "-o", "BatchMode=yes")
	}
	options = append(options, "--", id)
	options = append(options, args[1:]...)
	process := exec.CommandContext(cmd.Context(), "ssh", options...)
	process.Env = append(os.Environ(), "SANDBOX_TOKEN="+c.token)
	process.Stdin, process.Stdout, process.Stderr = cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()
	err = process.Run()
	var status *exec.ExitError
	if errors.As(err, &status) && status.ExitCode() > 0 {
		return exitStatus(status.ExitCode())
	}
	return err
}

const managedSSHCapabilityName = "access.managed_ssh"

type sshCapabilities struct {
	ManagedSSH *managedSSHCapability `json:"access.managed_ssh"`
}

type managedSSHCapability struct {
	Status      string `json:"status"`
	Constraints struct {
		ManageAllowed *bool `json:"manage_allowed"`
	} `json:"constraints"`
}

func (current sshMachineDetails) managedSSH() (bool, string, error) {
	capability := current.Capabilities.ManagedSSH
	if capability == nil {
		return false, "", nil
	}
	if allowed := capability.Constraints.ManageAllowed; allowed == nil || !*allowed {
		return false, "", errors.New("platform did not confirm manage permission for SSH")
	}
	switch capability.Status {
	case "supported":
		pin := current.Binding.Identity.Key
		if current.Binding.ManagedPin != nil {
			pin = current.Binding.ManagedPin.Key
		} else if !current.Binding.Identity.Ready {
			pin = ""
		}
		if pin != "" {
			if _, err := parseSSHHostKey(pin); err != nil {
				return false, "", err
			}
		}
		return true, strings.TrimSpace(pin), nil
	case "unsupported":
		return false, "", nil
	default:
		return false, "", fmt.Errorf("managed SSH support is unverified for %s; use --legacy to select a published SSH service", current.ID)
	}
}

func openSSHCommandWord(value string) string {
	return shellWord(strings.ReplaceAll(value, "%", "%%"))
}
