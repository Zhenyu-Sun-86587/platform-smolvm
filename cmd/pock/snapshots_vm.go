package main

import (
	"errors"
	"net/http"

	"github.com/spf13/cobra"
)

func (c *client) vmSnapshotCommands() []*cobra.Command {
	var label, purpose string
	var captureAutomations, requireAutomations bool
	capture := sub("capture-vm MACHINE", "Capture a verified full VM state point", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if purpose != "recovery" && purpose != "clone" {
			return errors.New("--purpose must be recovery or clone")
		}
		m, err := c.machine(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		body := map[string]any{
			"expected_generation": m.Generation, "capture_mode": "vm", "purpose": purpose, "label": label,
		}
		if cmd.Flags().Changed("managed-automations") {
			body["managed_automations"] = captureAutomations
		}
		return c.mutation(cmd, http.MethodPost, res("machines", m.ID)+"/snapshots", body, m.Revision)
	})
	capture.Flags().StringVar(&label, "label", "", "Snapshot label")
	capture.Flags().StringVar(&purpose, "purpose", "recovery", "Snapshot purpose (recovery or clone)")
	capture.Flags().BoolVar(&captureAutomations, "managed-automations", true, "Save managed Automations for paused restore")

	var restorePolicy, rollbackPolicy string
	restore := sub("restore-vm SNAPSHOT NAME", "Create a machine from a verified full VM state point", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		if err := validateVMRestore(args[0], restorePolicy); err != nil {
			return err
		}
		body := map[string]any{
			"snapshot_id": args[0], "name": args[1], "require_capture_mode": "vm", "volume_restore_policy": restorePolicy,
		}
		if requireAutomations {
			body["managed_automations"] = true
		}
		return c.mutation(cmd, http.MethodPost, "restores", body, 0)
	})
	restore.Flags().StringVar(&restorePolicy, "volume-restore-policy", "clone_conflicts", "VM volume policy (exact or clone_conflicts)")
	restore.Flags().BoolVar(&requireAutomations, "managed-automations", false, "Require a Snapshot saved with managed Automations")
	rollback := sub("rollback-vm MACHINE SNAPSHOT", "Replace a machine execution from a verified full VM state point", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		if err := validateVMRestore(args[1], rollbackPolicy); err != nil {
			return err
		}
		m, err := c.machine(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		return c.mutation(cmd, http.MethodPost, res("machines", m.ID)+"/rollback", map[string]any{
			"snapshot_id": args[1], "expected_generation": m.Generation, "require_capture_mode": "vm", "volume_restore_policy": rollbackPolicy,
		}, m.Revision)
	})
	rollback.Flags().StringVar(&rollbackPolicy, "volume-restore-policy", "clone_conflicts", "VM volume policy (exact or clone_conflicts)")
	return []*cobra.Command{capture, restore, rollback}
}

func validateVMRestore(snapshot, policy string) error {
	if !validResourceID(snapshot) {
		return errors.New("invalid snapshot ID")
	}
	if policy != "exact" && policy != "clone_conflicts" {
		return errors.New("--volume-restore-policy must be exact or clone_conflicts")
	}
	return nil
}
