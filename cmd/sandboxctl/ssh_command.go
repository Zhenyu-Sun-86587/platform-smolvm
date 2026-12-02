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

func (c *client) ssh() *cobra.Command {
	var user, identity string
	var batch, legacy bool
	command := sub("ssh MACHINE [-- COMMAND [ARG...]]", "Open SSH through the platform using the verified Guest host key", cobra.MinimumNArgs(1), func(cmd *cobra.Command, args []string) error {
		if len(args) > 1 && cmd.ArgsLenAtDash() != 1 {
			return errors.New("put the remote SSH command after --")
		}
		ref := args[0]
		if !safeMachineID.MatchString(ref) && !strings.HasPrefix(ref, "name:") {
			ref = "name:" + ref
		}
		id, err := c.machineID(cmd.Context(), ref)
		if err != nil {
			return err
		}
		if !safeMachineID.MatchString(id) || !safeSSHUser.MatchString(user) {
			return errors.New("invalid machine ID or SSH user")
		}
		if err := c.setup(); err != nil {
			return err
		}
		discoverManaged := identity == "" && !legacy && user == "root"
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
			"-l", user,
		}
		if identity != "" {
			options = append(options, "-i", identity, "-o", "IdentitiesOnly=yes")
		}
		if batch {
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
	})
	command.Flags().StringVar(&user, "user", "root", "Guest SSH user")
	command.Flags().StringVar(&identity, "identity", "", "Use an enrolled OpenSSH private key on the legacy tunnel")
	command.Flags().BoolVar(&legacy, "legacy", false, "Use enrolled keys or an SSH agent on the published SSH service")
	command.Flags().BoolVar(&batch, "batch-mode", false, "Disable OpenSSH password and confirmation prompts")
	return command
}

const managedSSHCapabilityName = "access.managed_ssh"

type managedSSHCapability struct {
	Status      string `json:"status"`
	Constraints struct {
		ManageAllowed *bool `json:"manage_allowed"`
	} `json:"constraints"`
}

func (current sshMachineDetails) managedSSH() (bool, string, error) {
	capability, present := current.Capabilities[managedSSHCapabilityName]
	if !present {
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
