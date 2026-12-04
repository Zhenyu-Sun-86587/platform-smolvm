package main

import (
	"errors"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
)

func (c *client) snapshotVersionCommands() []*cobra.Command {
	var staged, clean, recovery bool
	var captureMode, purpose string
	var aliasRevision int64
	var captureAutomations, requireAutomations bool
	save := sub("save MACHINE NAME", "Save a new fixed version of a named snapshot", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("capture-mode") && captureMode != "vm" && captureMode != "managed_tasks" {
			return errors.New("--capture-mode must be vm or managed_tasks")
		}
		if !snapshotNamePattern.MatchString(args[1]) {
			return errors.New("provide a valid snapshot name of up to 128 letters, digits, dots, underscores or hyphens")
		}
		if aliasRevision < 0 {
			return errors.New("--alias-revision must be a positive revision")
		}
		// A guarded replay can supply both revision and generation without
		// reading the machine. Boot-mode inference still needs its metadata.
		read := c.machine
		inferMode := !cmd.Flags().Changed("capture-mode") && !clean && !recovery && !cmd.Flags().Changed("managed-automations")
		if inferMode {
			read = c.observeQuickMachine
		}
		m, err := read(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		mode := captureMode
		if mode == "" {
			mode = "vm"
		}
		if clean || recovery || (inferMode && m.BootMode != "system") {
			mode = "managed_tasks"
		}
		if cmd.Flags().Changed("managed-automations") && captureAutomations && mode != "vm" {
			return errors.New("--managed-automations requires --capture-mode=vm")
		}
		snapshotPurpose := purpose
		if recovery {
			snapshotPurpose = "recovery"
		}
		body := map[string]any{
			"name": args[1], "purpose": snapshotPurpose, "capture_mode": mode,
			"expected_generation": m.Generation,
		}
		if cmd.Flags().Changed("staged") {
			body["staged"] = staged
		}
		if aliasRevision > 0 {
			body["expected_alias_revision"] = aliasRevision
		}
		if cmd.Flags().Changed("managed-automations") {
			body["managed_automations"] = captureAutomations
		}
		return c.mutation(cmd, http.MethodPost, res("machines", m.ID)+"/snapshots", body, m.Revision)
	})
	save.Flags().BoolVar(&clean, "clean", false, "Capture clean managed tasks for cloning")
	save.Flags().BoolVar(&recovery, "recovery", false, "Capture managed tasks for recovery")
	save.Flags().BoolVar(&staged, "staged", false, "Save without switching the current version")
	save.Flags().Int64Var(&aliasRevision, "alias-revision", 0, "Expected alias revision")
	save.Flags().StringVar(&captureMode, "capture-mode", "", "Capture mode (defaults to vm on System or managed_tasks on OCI)")
	save.Flags().StringVar(&purpose, "purpose", "clone", "Snapshot purpose (clone or recovery)")
	save.Flags().BoolVar(&captureAutomations, "managed-automations", true, "Save managed Automations for paused restore")
	save.MarkFlagsMutuallyExclusive("clean", "recovery", "capture-mode")
	save.MarkFlagsMutuallyExclusive("recovery", "purpose")
	versions := sub("versions NAME", "List a snapshot's fixed versions and current alias", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		return c.show(cmd, res("snapshot-names", args[0])+"/versions")
	})
	promote := sub("promote NAME@VERSION", "Select a ready local version as current", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		name, version, fixed := strings.Cut(args[0], "@")
		if !fixed || name == "" || version == "" {
			return errors.New("provide a snapshot as NAME@VERSION")
		}
		path := res("snapshot-names", name)
		expected := c.revision
		if expected == 0 {
			var alias struct {
				Revision int64 `json:"alias_revision"`
			}
			if err := c.get(cmd.Context(), path+"/versions", &alias); err != nil {
				return err
			}
			expected = alias.Revision
		}
		return c.mutation(cmd, http.MethodPost, path+"/current", map[string]string{"snapshot_version": version}, expected)
	})
	restore := sub("restore-version NAME[@VERSION] MACHINE", "Create a machine from a named snapshot version", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		body := map[string]any{"from_snapshot": args[0], "name": args[1]}
		if requireAutomations {
			body["managed_automations"] = true
		}
		return c.mutation(cmd, http.MethodPost, "restores", body, 0)
	})
	restore.Flags().BoolVar(&requireAutomations, "managed-automations", false, "Require a Snapshot saved with managed Automations")
	transfer := sub("transfer OPERATION", "Show a snapshot transfer attempt and its progress", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		return c.show(cmd, res("operations", args[0])+"/snapshot-transfer")
	})
	commands := []*cobra.Command{save, versions, promote, restore, transfer}
	for _, direction := range []string{"archive", "unarchive"} {
		commands = append(commands, sub(direction+" SNAPSHOT", "Transfer a verified snapshot closure", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			path := res("snapshots", args[0])
			expected := c.revision
			if expected == 0 {
				var item struct {
					Revision int64 `json:"revision"`
				}
				if err := c.get(cmd.Context(), path, &item); err != nil {
					return err
				}
				expected = item.Revision
			}
			return c.mutation(cmd, http.MethodPost, path+"/"+direction, struct{}{}, expected)
		}))
	}
	return commands
}
