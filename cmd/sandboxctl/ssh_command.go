package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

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
		if identity == "" && !legacy && user == "root" {
			managed, pin, err := c.machineManagedSSH(cmd.Context(), id)
			if err != nil {
				return err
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
		}
		binary, err := os.Executable()
		if err != nil {
			return err
		}
		base := openSSHCommandWord(binary) + " --url " + openSSHCommandWord(c.origin)
		if c.caFile != "" {
			base += " --ca-file " + openSSHCommandWord(c.caFile)
		}
		proxy := base + " ssh-proxy --machine " + id
		options := []string{
			"-F", os.DevNull,
			"-o", "StrictHostKeyChecking=yes",
			"-o", "CheckHostIP=no",
			"-o", "UpdateHostKeys=no",
			"-o", "GlobalKnownHostsFile=" + os.DevNull,
			"-o", "UserKnownHostsFile=" + os.DevNull,
			"-o", "HostKeyAlias=sandbox-" + id,
			"-o", "ProxyCommand=" + proxy,
			"-l", user,
		}
		options = append(options, "-o", "KnownHostsCommand="+base+" ssh-host-key --if-ready "+id)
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
		if err := process.Run(); err != nil {
			var status *exec.ExitError
			if errors.As(err, &status) && status.ExitCode() > 0 {
				return exitStatus(status.ExitCode())
			}
			return err
		}
		return nil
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

func (c *client) machineManagedSSH(ctx context.Context, id string) (bool, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	current, err := c.readSSHMachine(ctx, id)
	if err != nil {
		return false, "", err
	}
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
			if _, _, err := sshKnownHost(id, pin); err != nil {
				return false, "", err
			}
		}
		return true, strings.TrimSpace(pin), nil
	case "unsupported":
		return false, "", nil
	default:
		return false, "", fmt.Errorf("managed SSH support is unverified for %s; use --legacy to select a published SSH service", id)
	}
}

func openSSHCommandWord(value string) string {
	return shellWord(strings.ReplaceAll(value, "%", "%%"))
}
