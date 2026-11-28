package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"sandbox-platform/internal/guesttransport"
)

func (c *client) guestCommand() *cobra.Command {
	guest := &client{}
	group := &cobra.Command{Use: "guest", Short: "Manage workspaces from an attested Guest"}
	var port uint32
	group.PersistentFlags().Uint32Var(&port, "relay-port", defaultGuestRelayPort, "Host virtio-vsock relay port")
	group.PersistentPreRunE = func(_ *cobra.Command, _ []string) error {
		if port == 0 {
			return errors.New("Guest relay port must be positive")
		}
		if (c.epoch == "") != (c.key == "") {
			return errors.New("provide --control-epoch and --idempotency-key together")
		}
		*guest = *c
		guest.useProfiles = false
		guest.token = ""
		guest.base = &url.URL{Scheme: "http", Host: guestRelayAuthority}
		guest.http = &http.Client{
			Transport: &guestRelayTransport{cache: make(map[guestCredentialSelector]guestRelayCredential),
				wire: &http.Transport{
					DisableKeepAlives:     true,
					ResponseHeaderTimeout: 130 * time.Second,
					DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
						return guesttransport.DialHost(ctx, port)
					},
				},
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		return nil
	}

	group.AddCommand(
		sub("identity", "Show the currently attested Guest identity", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
			return guest.show(cmd, "guest/identity")
		}),
		sub("machines", "List machines allowed by Guest policy", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
			return guest.show(cmd, "machines")
		}),
		sub("machine MACHINE", "Show an allowed machine", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			return guest.showMachine(cmd, args[0], "")
		}),
		sub("create NAME", "Create a machine with the owner-approved profile", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			return guest.mutation(cmd, http.MethodPost, "machines", map[string]string{"name": args[0]}, 0)
		}),
		sub("fork MACHINE NAME", "Create an independent Fork child", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			machine, err := guest.machine(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return guest.mutation(cmd, http.MethodPost, res("machines", machine.ID)+"/forks",
				map[string]any{"child_name": args[1], "expected_generation": machine.Generation}, machine.Revision)
		}),
		sub("task MACHINE -- COMMAND [ARG...]", "Start a durable Guest Task", cobra.MinimumNArgs(2), func(cmd *cobra.Command, args []string) error {
			machine, err := guest.machine(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return guest.mutation(cmd, http.MethodPost, res("machines", machine.ID)+"/tasks",
				map[string]any{"argv": args[1:], "expected_generation": machine.Generation}, machine.Revision)
		}),
		sub("operation OPERATION", "Show an authorized operation receipt", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			if !validResourceID(args[0]) {
				return errors.New("invalid operation ID")
			}
			return guest.show(cmd, res("operations", args[0]))
		}),
		sub("wait OPERATION", "Wait for an authorized operation", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			if !validResourceID(args[0]) {
				return errors.New("invalid operation ID")
			}
			return guest.wait(cmd, args[0])
		}),
		guest.files(),
	)
	group.AddCommand(sub("operation-intent METHOD PATH", "Find an accepted operation by its original mutation intent", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		if guest.epoch == "" || guest.key == "" {
			return errors.New("provide the original --control-epoch and --idempotency-key")
		}
		path := args[1]
		if !strings.HasPrefix(path, "/v1/") {
			path = "/v1/" + strings.TrimPrefix(path, "/")
		}
		query := url.Values{"method": {args[0]}, "path": {path}}
		headers := make(http.Header)
		headers.Set("If-Control-Epoch", guest.epoch)
		headers.Set("Idempotency-Key", guest.key)
		response, err := guest.request(cmd.Context(), http.MethodGet, "guest/operation?"+query.Encode(), nil, headers)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		var raw json.RawMessage
		if err := json.NewDecoder(response.Body).Decode(&raw); err != nil {
			return err
		}
		return guest.print(cmd, raw)
	}))

	var stream string
	var offset int64
	for _, name := range []string{"task-status", "task-output"} {
		command := sub(name+" MACHINE TASK", "Read a Guest Task", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			machine, err := guest.machineID(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if !validResourceID(args[1]) {
				return errors.New("invalid Task ID")
			}
			path := res("tasks", args[1])
			if name == "task-output" {
				query := url.Values{"stream": {stream}, "offset": {strconv.FormatInt(offset, 10)}}
				path += "/output?" + query.Encode()
			}
			headers := make(http.Header)
			headers.Set("X-Guest-Target-Machine", machine)
			response, err := guest.request(cmd.Context(), http.MethodGet, path, nil, headers)
			if err != nil {
				return err
			}
			defer response.Body.Close()
			var raw json.RawMessage
			if err := json.NewDecoder(response.Body).Decode(&raw); err != nil {
				return err
			}
			return guest.print(cmd, raw)
		})
		if name == "task-output" {
			command.Flags().StringVar(&stream, "stream", "stdout", "Task output stream")
			command.Flags().Int64Var(&offset, "offset", 0, "Output byte offset")
		}
		group.AddCommand(command)
	}

	var timeout uint64
	exec := sub("exec MACHINE -- COMMAND [ARG...]", "Run a bounded command in an allowed Guest", cobra.MinimumNArgs(2), func(cmd *cobra.Command, args []string) error {
		id, err := guest.machineID(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		request, err := json.Marshal(map[string]any{"command": args[1:], "timeout_seconds": timeout})
		if err != nil {
			return err
		}
		response, err := guest.request(cmd.Context(), http.MethodPost, res("machines", id)+"/exec",
			bytes.NewReader(request), http.Header{"Content-Type": {"application/json"}})
		if err != nil {
			return err
		}
		defer response.Body.Close()
		var result struct {
			ExitCode int    `json:"exit_code"`
			Stdout   []byte `json:"stdout"`
			Stderr   []byte `json:"stderr"`
		}
		if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
			return err
		}
		if guest.jsonOutput {
			if err := guest.print(cmd, result); err != nil {
				return err
			}
		} else {
			if _, err := cmd.OutOrStdout().Write(result.Stdout); err != nil {
				return err
			}
			if _, err := cmd.ErrOrStderr().Write(result.Stderr); err != nil {
				return err
			}
		}
		if result.ExitCode != 0 {
			return exitStatus(result.ExitCode)
		}
		return nil
	})
	exec.Flags().Uint64Var(&timeout, "timeout-seconds", 90, "Guest command timeout up to 120 seconds")
	group.AddCommand(exec)

	var confirm bool
	cleanup := sub("delete MACHINE", "Remove an allowed machine", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if !confirm {
			return errors.New("guest delete requires --yes")
		}
		machine, err := guest.machine(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		return guest.mutation(cmd, http.MethodDelete, res("machines", machine.ID),
			map[string]int64{"expected_generation": machine.Generation}, machine.Revision)
	})
	cleanup.Flags().BoolVar(&confirm, "yes", false, "Confirm removal")
	deleteSelf := sub("delete-self", "Remove this Guest", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		confirmed, err := cmd.Flags().GetBool("yes")
		if err != nil {
			return err
		}
		if !confirmed {
			return errors.New("guest delete-self requires --yes")
		}
		var identity struct {
			MachineID string `json:"machine_id"`
		}
		if err := guest.get(cmd.Context(), "guest/identity", &identity); err != nil {
			return err
		}
		machine, err := guest.machine(cmd.Context(), identity.MachineID)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(map[string]any{"expected_generation": machine.Generation, "confirm": true})
		if err != nil {
			return err
		}
		headers, err := guest.intent(cmd.Context(), machine.Revision)
		if err != nil {
			return err
		}
		headers.Set("Content-Type", "application/json")
		headers.Set("X-Guest-Target-Machine", machine.ID)
		guest.noWait = true // The source transport closes as the deletion takes effect.
		return guest.write(cmd, http.MethodDelete, "guest/self", bytes.NewReader(payload), headers, machine.Generation)
	})
	deleteSelf.Flags().Bool("yes", false, "Confirm removal of this Guest")
	group.AddCommand(cleanup, deleteSelf)
	return group
}
