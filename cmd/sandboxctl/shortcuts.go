package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
)

func (c *client) rollbackCommand(shortcut bool) *cobra.Command {
	var taskDisposition, oldState, rollbackVolumes string
	rollback := sub("rollback MACHINE SNAPSHOT", "Replace the current runtime binding from a snapshot", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		ref, id := args[0], args[1]
		if shortcut {
			ref = quickMachineRef(ref)
		}
		m, err := c.machine(cmd.Context(), ref)
		if err != nil {
			return err
		}
		if shortcut {
			id, err = c.rollbackSnapshotID(cmd, id)
			if err != nil {
				return err
			}
		}
		var snapshot struct {
			CaptureMode string `json:"capture_mode"`
		}
		if err := c.get(cmd.Context(), res("snapshots", id), &snapshot); err != nil {
			return err
		}
		body := map[string]any{"snapshot_id": id, "expected_generation": m.Generation}
		if c.generation > 0 {
			body["expected_generation"] = c.generation
		}
		if rollbackVolumes != "" {
			body["volume_restore_policy"] = rollbackVolumes
		}
		if snapshot.CaptureMode != "vm" {
			body["task_disposition"], body["old_state_policy"] = taskDisposition, oldState
		}
		if shortcut && snapshot.CaptureMode == "vm" && !c.jsonOutput {
			fmt.Fprintln(cmd.ErrOrStderr(), "During VM rollback the Worker automatically saves a rescue StatePoint of the current execution.")
		}
		return c.mutation(cmd, "POST", res("machines", m.ID)+"/rollback", body, m.Revision)
	})
	rollback.Long = "Replace the current runtime binding and retain a rescue capture of the previous execution."
	rollback.Flags().StringVar(&taskDisposition, "task-disposition", "cancel_captured", "cancel_captured or resume_captured")
	rollback.Flags().StringVar(&oldState, "old-state-policy", "export_then_delete_on_paused", "Old state policy")
	rollback.Flags().StringVar(&rollbackVolumes, "volume-restore-policy", "", "VM volume policy: exact or clone_conflicts")
	if shortcut {
		rollback.ValidArgsFunction = func(cmd *cobra.Command, args []string, prefix string) ([]string, cobra.ShellCompDirective) {
			switch len(args) {
			case 0:
				return c.completeClientResource(cmd, completionResources["MACHINE"], prefix), cobra.ShellCompDirectiveNoFileComp
			case 1:
				return c.completeClientResource(cmd, snapshotCompletion, prefix), cobra.ShellCompDirectiveNoFileComp
			}
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
	}
	return rollback
}

// Platform-generated machine IDs start with m_. name: also addresses a
// display name that happens to look like an ID.
func quickMachineRef(ref string) string {
	if strings.HasPrefix(ref, "m_") || strings.HasPrefix(ref, "name:") {
		return ref
	}
	return "name:" + ref
}

func (c *client) observeQuickMachine(ctx context.Context, ref string) (machine, error) {
	id, err := c.machineID(ctx, quickMachineRef(ref))
	if err != nil {
		return machine{}, err
	}
	return c.readMachine(ctx, id)
}

func (c *client) quickFork() *cobra.Command {
	var backend string
	var count int
	cmd := sub("fork MACHINE TARGET", "Create independent children using the best available RAM backend", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		if count < 1 || count > 20 {
			return errors.New("--count must be between 1 and 20")
		}
		body := map[string]any{"require_independent": true}
		if backend == "" {
			return errors.New("--memory-fork-backend must be native, kernel_cow or auto")
		}
		if err := setMemoryForkBackend(body, backend); err != nil {
			return err
		}
		m, err := c.observeQuickMachine(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		if m.PowerState == "stopped" {
			return fmt.Errorf("machine %s is stopped; use sandboxctl machines clone %s CHILD_NAME or start the source first", m.ID, m.ID)
		}
		body["expected_generation"] = m.Generation
		path := res("machines", m.ID)
		if count == 1 {
			body["child_name"] = args[1]
			return c.mutation(cmd, "POST", path+"/forks", body, m.Revision)
		}
		children := make([]map[string]string, count)
		for i := range children {
			children[i] = map[string]string{"name": fmt.Sprintf("%s-%d", args[1], i+1)}
		}
		body["children"] = children
		return c.mutation(cmd, "POST", path+"/fork-batches", body, m.Revision)
	})
	cmd.Flags().StringVar(&backend, "memory-fork-backend", "auto", "RAM provider (auto, native or kernel_cow)")
	_ = cmd.RegisterFlagCompletionFunc("memory-fork-backend", cobra.FixedCompletions([]string{"auto", "native", "kernel_cow"}, cobra.ShellCompDirectiveNoFileComp))
	cmd.Flags().IntVar(&count, "count", 1, "Number of children (1 to 20)")
	return cmd
}

var snapshotNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

func (c *client) quickSnap() *cobra.Command {
	group := &cobra.Command{Use: "snap", Aliases: []string{"snapshot"}, Short: "Save named snapshots"}
	var clean, recovery bool
	save := sub("save MACHINE NAME", "Save a named checkpoint (full VM state on System machines)", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		if !snapshotNamePattern.MatchString(args[1]) {
			return errors.New("provide a snapshot name of 1 to 128 letters, digits, dots, underscores or hyphens starting with a letter or digit")
		}
		m, err := c.observeQuickMachine(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		mode, purpose := "managed_tasks", "clone"
		if m.BootMode == "system" && !clean && !recovery {
			mode = "vm"
		}
		if recovery {
			purpose = "recovery"
		}
		return c.mutation(cmd, "POST", res("machines", m.ID)+"/snapshots", map[string]any{
			"name": args[1], "capture_mode": mode, "purpose": purpose, "expected_generation": m.Generation,
		}, m.Revision)
	})
	save.Flags().BoolVar(&clean, "clean", false, "Require a clean managed-task capture for cloning")
	save.Flags().BoolVar(&recovery, "recovery", false, "Capture managed tasks for recovery")
	save.MarkFlagsMutuallyExclusive("clean", "recovery")
	group.AddCommand(save)
	return group
}

func snapshotSelector(ref string) (key, value string, err error) {
	value, named := strings.CutPrefix(ref, "name:")
	name, version, fixed := strings.Cut(value, "@")
	if !snapshotNamePattern.MatchString(name) || (fixed && !snapshotNamePattern.MatchString(version)) {
		return "", "", errors.New("provide a snapshot ID, name or NAME@VERSION")
	}
	if !named && strings.HasPrefix(value, "snap_") && !fixed {
		return "snapshot_id", value, nil
	}
	return "from_snapshot", value, nil
}

func (c *client) rollbackSnapshotID(cmd *cobra.Command, ref string) (string, error) {
	key, value, err := snapshotSelector(ref)
	if err != nil || key == "snapshot_id" {
		return value, err
	}
	name, version, fixed := strings.Cut(value, "@")
	var list struct {
		CurrentID string `json:"current_snapshot_id"`
		Items     []struct {
			ID string `json:"snapshot_id"`
		} `json:"items"`
	}
	if err := c.get(cmd.Context(), res("snapshot-names", name)+"/versions", &list); err != nil {
		return "", err
	}
	if fixed {
		for _, item := range list.Items {
			if item.ID == version {
				return version, nil
			}
		}
		return "", fmt.Errorf("snapshot %q has no version %q", name, version)
	}
	if !validResourceID(list.CurrentID) {
		return "", fmt.Errorf("snapshot %q has no current version", name)
	}
	return list.CurrentID, nil
}
