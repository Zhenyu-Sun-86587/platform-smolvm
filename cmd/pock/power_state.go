package main

import (
	"fmt"
	"net/http"

	"github.com/spf13/cobra"
)

func (c *client) machinePower(action string) *cobra.Command {
	description := "Change machine power or lifetime"
	switch action {
	case "start":
		description = "Start a machine"
	case "stop":
		description = "Stop a machine"
	}
	var reason string
	var cancel, allow bool
	cmd := sub(action+" MACHINE", description, cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		m, err := c.machine(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		body := map[string]any{"expected_generation": m.Generation}
		if reason != "" {
			body["reason"] = reason
		}
		if cancel {
			body["cancel_tasks"] = true
		}
		if allow {
			body["allow_active_tasks"] = true
		}
		return c.mutationUntil(cmd, http.MethodPost, res("machines", m.ID)+"/"+action, body, m.Revision, "terminal", powerSummary(cmd, action, m.displayName(args[0])))
	})
	cmd.Flags().StringVar(&reason, "reason", "", "Reason recorded with the operation")
	if action == "stop" || action == "pause" {
		cmd.Flags().BoolVar(&cancel, "cancel-tasks", false, "Cancel active tasks")
		cmd.Flags().BoolVar(&allow, "allow-active-tasks", false, "Permit the action with active tasks")
	}
	return cmd
}

func (c *client) guardedPower() []*cobra.Command {
	var from string
	wake := sub("wake-full MACHINE", "Wake the specified preserved native execution", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		switch from {
		case "standby":
			return c.guardedPowerChange(cmd, args[0], "wake", from)
		case "hibernated":
			return c.guardedPowerChange(cmd, args[0], "start", from)
		default:
			return fmt.Errorf("--from must be standby or hibernated")
		}
	})
	wake.Flags().StringVar(&from, "from", "", "Confirmed source power state (standby or hibernated)")
	_ = wake.MarkFlagRequired("from")
	start := sub("cold-start MACHINE", "Boot a stopped machine from persistent disks", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		return c.guardedPowerChange(cmd, args[0], "start", "stopped")
	})
	return []*cobra.Command{wake, start}
}

func (c *client) rebootMachine() *cobra.Command {
	return sub("reboot MACHINE", "Stop and restart a running machine in one operation", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		m, err := c.machine(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		body := map[string]any{"expected_generation": m.Generation}
		return c.mutationUntil(cmd, http.MethodPost, res("machines", m.ID)+"/reboot", body, m.Revision, "terminal", powerSummary(cmd, "reboot", m.displayName(args[0])))
	})
}

func (c *client) guardedPowerChange(cmd *cobra.Command, ref, action, state string) error {
	m, err := c.machine(cmd.Context(), ref)
	if err != nil {
		return err
	}
	return c.mutation(cmd, http.MethodPost, res("machines", m.ID)+"/"+action, map[string]any{
		"expected_generation": m.Generation, "expected_power_state": state,
	}, m.Revision)
}
