package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"sandbox-platform/guest/templates/system-debian"
)

const defaultSSHUser = systemdebian.WorkspaceUser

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
	command.Flags().StringVar(&opts.user, "user", defaultSSHUser, "Guest SSH user")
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
	discoverManaged := opts.identity == "" && !opts.legacy && (opts.user == defaultSSHUser || opts.user == "dev" || opts.user == "root")
	if discoverManaged || !c.jsonOutput {
		current, readErr := c.readSSHMachine(cmd.Context(), id)
		// Legacy SSH can still connect when the optional status read fails.
		if !c.jsonOutput && readErr == nil && (current.PowerState == "hibernated" || current.PowerState == "standby") {
			fmt.Fprintf(cmd.ErrOrStderr(), "Waking machine %s…\n", current.displayName())
		}
		if discoverManaged {
			if readErr != nil {
				return readErr
			}
			managed, pin, err := current.managedSSH()
			if err != nil {
				return err
			}
			if managed {
				return c.connectManaged(cmd, current, pin, opts.user, args[1:])
			}
		}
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

func (current sshMachineDetails) displayName() string {
	if current.Name == "" || strings.IndexFunc(current.Name, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return current.ID
	}
	return current.Name
}

func (current sshMachineDetails) awaitingGuest() bool {
	status := current.guestStatus()
	switch current.PowerState {
	case "starting", "waking":
		return status != "ready"
	case "running":
		return status != "" && status != "ready"
	case "", "unknown":
		return status == "starting" || status == "waking"
	}
	return false
}

func (current sshMachineDetails) guestStatus() string {
	return cmp.Or(current.GuestManagementStatus, current.Health.GuestManagement)
}

func (c *client) waitForGuest(parent context.Context, current sshMachineDetails, pin string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	view := "?view=ssh"
	if current.guestStatus() == "" && current.PowerState == "running" {
		// Older control planes expose readiness only in the full machine view.
		view = ""
		next, err := c.readSSHMachineView(ctx, current.ID, view)
		if err != nil {
			return "", err
		}
		current = next
	}
	// A warm claim can finish identity setup between discovery and admission.
	// Keep the existing polling rate for longer cold boots.
	delay := 25 * time.Millisecond
	for current.awaitingGuest() {
		select {
		case <-ctx.Done():
			// Registry observations can lag a live agent. Try admission once the
			// polling budget expires, unless the caller cancelled.
			return pin, parent.Err()
		case <-time.After(delay):
			delay = min(2*delay, 400*time.Millisecond)
		}
		next, err := c.readSSHMachineView(ctx, current.ID, view)
		if err != nil {
			if ctx.Err() != nil {
				return pin, parent.Err()
			}
			return "", err
		}
		if view != "" {
			managed, nextPin, err := next.managedSSH()
			if err != nil {
				return "", err
			}
			if !managed {
				return "", errors.New("machine no longer supports managed SSH")
			}
			pin = cmp.Or(pin, nextPin)
		}
		current = next
	}
	return pin, nil
}

func (c *client) connectManaged(cmd *cobra.Command, current sshMachineDetails, pin, user string, args []string) error {
	input, ok := cmd.InOrStdin().(*os.File)
	tty := len(args) == 0 && ok && term.IsTerminal(int(input.Fd()))
	cols, rows := terminalSize(cmd.InOrStdin())
	request := commandArgs(args, "", user)
	request["tty"], request["cols"], request["rows"] = tty, cols, rows
	ws, seq, err := c.dialManagedTerminal(cmd, current, pin, request)
	if err != nil {
		return err
	}
	return c.runTerminal(cmd, ws, seq, execOutput{ID: current.ID}, tty)
}

func (c *client) dialManagedTerminal(cmd *cobra.Command, current sshMachineDetails, pin string, request map[string]any) (*websocket.Conn, uint64, error) {
	ctx := cmd.Context()
	if !c.jsonOutput && current.PowerState != "standby" && current.PowerState != "hibernated" {
		done := make(chan struct{})
		notice := time.AfterFunc(600*time.Millisecond, func() {
			fmt.Fprintf(cmd.ErrOrStderr(), "Waiting for %s to be ready…\n", current.displayName())
			close(done)
		})
		defer func() {
			if !notice.Stop() {
				<-done
			}
		}()
	}
	pin, err := c.waitForGuest(ctx, current, pin)
	if err != nil {
		return nil, 0, err
	}
	request["ssh_host_key"] = pin
	path := res("machines", current.ID) + "/ssh-tunnel?managed=1"
	retries, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// The initial admission can wake a sleeping machine. Bound subsequent
	// attempts without imposing the retry deadline on the interactive session.
	attempt := ctx
	for {
		ws, seq, err := c.dialTerminal(attempt, path, current.ID, request, 75*time.Second)
		if err == nil {
			return ws, seq, nil
		}
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		if !transientGuestHandshake(err, current.guestStatus() != "") {
			return nil, 0, err
		}
		select {
		case <-retries.Done():
			return nil, 0, cmp.Or(ctx.Err(), err)
		case <-time.After(500 * time.Millisecond):
			attempt = retries
		}
	}
}

func transientGuestHandshake(err error, reportsReadiness bool) bool {
	var api *apiError
	if !errors.As(err, &api) || api.Status > 0 && api.Status < 500 {
		return false
	}
	switch api.Detail.Code {
	case "UNAUTHENTICATED", "PERMISSION_DENIED", "NOT_FOUND", "STATE_CONFLICT", "GENERATION_CONFLICT", "REVISION_CONFLICT":
		return false
	}
	if api.Status == http.StatusServiceUnavailable || api.Detail.Code == "RUNTIME_UNAVAILABLE" {
		return true
	}
	// Older SSH views predate the distinction between an agent connection
	// failure and a lost command acknowledgement. Their untyped WebSocket
	// errors cannot authorize replay. HTTP rejections precede any command.
	if api.Status == 0 && !reportsReadiness {
		return false
	}
	switch strings.ToLower(api.Detail.Message) {
	case "runtime unavailable: guest agent streaming connection failed", "guest agent streaming connection failed", "runtime_unavailable":
		return true
	}
	return false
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
