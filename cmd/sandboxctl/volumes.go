package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"

	"github.com/spf13/cobra"
)

func (c *client) volumeRevision(ctx context.Context, id string) (int64, error) {
	var volume struct {
		Revision int64 `json:"revision"`
	}
	err := c.get(ctx, res("volumes", id), &volume)
	return volume.Revision, err
}

func (c *client) volumes() *cobra.Command {
	group := &cobra.Command{Use: "disks", Aliases: []string{"volumes"}, Short: "Manage standalone persistent disks"}
	group.AddCommand(c.list("list", "volumes", false), c.showItem("volumes"),
		c.update("create", "volumes", "POST", false), c.update("delete VOLUME", "volumes", "DELETE", true))
	group.AddCommand(sub("grow VOLUME CAPACITY_BYTES", "Increase the block capacity", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		capacity, err := strconv.ParseInt(args[1], 10, 64)
		if err != nil || capacity < 512 || capacity%512 != 0 {
			return fmt.Errorf("capacity must be a positive whole number of 512-byte sectors")
		}
		revision := c.revision
		if revision == 0 {
			revision, err = c.volumeRevision(cmd.Context(), args[0])
			if err != nil {
				return err
			}
		}
		return c.mutation(cmd, "PATCH", res("volumes", args[0]), map[string]any{"capacity_bytes": capacity}, revision)
	}))
	var capacity int64
	var runtimeInstance, lifecycle string
	create := sub("new NAME", "Create an independent block volume", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if capacity < 512 || capacity%512 != 0 {
			return fmt.Errorf("capacity must be a positive whole number of 512-byte sectors")
		}
		return c.mutation(cmd, http.MethodPost, "volumes", map[string]any{
			"name": args[0], "capacity_bytes": capacity, "runtime_instance_id": runtimeInstance, "lifecycle": lifecycle,
		}, 0)
	})
	create.Flags().Int64Var(&capacity, "capacity-bytes", 0, "Volume capacity in bytes")
	create.Flags().StringVar(&runtimeInstance, "runtime-instance", "", "Registered Serve instance")
	create.Flags().StringVar(&lifecycle, "lifecycle", "persistent", "persistent, ephemeral or machine")
	_ = create.MarkFlagRequired("capacity-bytes")
	_ = create.MarkFlagRequired("runtime-instance")
	group.AddCommand(create, c.volumeSnapshots(), c.volumeAttachments())
	return group
}

func (c *client) volumeSnapshots() *cobra.Command {
	group := &cobra.Command{Use: "snapshots", Short: "Manage immutable volume snapshots"}
	group.AddCommand(c.showItem("volume-snapshots"))
	group.AddCommand(sub("list VOLUME", "List volume snapshots", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		return c.show(cmd, res("volumes", args[0])+"/snapshots")
	}))
	group.AddCommand(sub("create VOLUME", "Capture a volume", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		revision := c.revision
		if revision == 0 {
			var err error
			revision, err = c.volumeRevision(cmd.Context(), args[0])
			if err != nil {
				return err
			}
		}
		return c.mutation(cmd, "POST", res("volumes", args[0])+"/snapshots", map[string]any{}, revision)
	}))
	group.AddCommand(sub("delete SNAPSHOT", "Release a volume snapshot", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		path := res("volume-snapshots", args[0])
		revision := c.revision
		if revision == 0 {
			var snapshot struct {
				VolumeRevision int64 `json:"volume_revision"`
			}
			if err := c.get(cmd.Context(), path, &snapshot); err != nil {
				return err
			}
			revision = snapshot.VolumeRevision
		}
		return c.mutation(cmd, "DELETE", path, map[string]any{}, revision)
	}))
	group.AddCommand(sub("clone SNAPSHOT NAME", "Create an independent volume from a snapshot", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		return c.mutation(cmd, "POST", res("volume-snapshots", args[0])+"/clones", map[string]any{"name": args[1]}, 0)
	}))
	return group
}

func (c *client) volumeAttachments() *cobra.Command {
	group := &cobra.Command{Use: "attachments", Short: "Manage volume attachments (supports live hot-attach/detach on running System machines)"}
	group.AddCommand(c.list("list MACHINE", "volume-attachments", true))
	var mode, snapshot, fork, capture, mountPath string
	var attachRevision, detachRevision int64
	attach := sub("attach MACHINE VOLUME [DEVICE]", "Attach a volume to a stopped or running machine", cobra.RangeArgs(2, 3), func(cmd *cobra.Command, args []string) error {
		id, err := c.machineID(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		scope, revision, err := c.attachmentScope(cmd.Context(), id, args[1], attachRevision)
		if err != nil {
			return err
		}
		device := "auto"
		if len(args) == 3 && args[2] != "" {
			device = args[2]
		}
		scope["volume_id"], scope["device_key"], scope["mode"] = args[1], device, mode
		scope["snapshot_id"], scope["fork_policy"], scope["capture_policy"] = snapshot, fork, capture
		if mountPath != "" {
			scope["mount_path"] = mountPath
		}
		return c.mutation(cmd, "POST", res("machines", id)+"/volume-attachments", scope, revision)
	})
	attach.Flags().StringVar(&mountPath, "mount-path", "", "Auto-mount directory inside the guest (e.g. ~/data or /home/pock/data)")
	attach.Flags().StringVar(&mode, "mode", "rw", "Volume access mode")
	attach.Flags().StringVar(&snapshot, "snapshot", "", "Immutable snapshot ID for read-only access")
	attach.Flags().StringVar(&fork, "fork-policy", "", "Fork policy for the attachment")
	attach.Flags().StringVar(&capture, "capture-policy", "include", "Capture policy for the attachment")
	attach.Flags().Int64Var(&attachRevision, "volume-revision", 0, "Original volume revision for replay")
	detach := sub("detach MACHINE VOLUME ATTACHMENT", "Detach a volume from a stopped or running machine", cobra.ExactArgs(3), func(cmd *cobra.Command, args []string) error {
		scope, revision, err := c.attachmentScope(cmd.Context(), args[0], args[1], detachRevision)
		if err != nil {
			return err
		}
		return c.mutation(cmd, "DELETE", res("volume-attachments", args[2]), scope, revision)
	})
	detach.Flags().Int64Var(&detachRevision, "volume-revision", 0, "Original volume revision for replay")
	group.AddCommand(attach, detach)
	return group
}

func (c *client) attachmentScope(ctx context.Context, machineID, volumeID string, volumeRevision int64) (map[string]any, int64, error) {
	machineRevision, generation := c.revision, c.generation
	if machineRevision == 0 || generation == 0 {
		m, err := c.machine(ctx, machineID)
		if err != nil {
			return nil, 0, err
		}
		if machineRevision == 0 {
			machineRevision = m.Revision
		}
		if generation == 0 {
			generation = m.Generation
		}
	}
	if volumeRevision == 0 {
		var err error
		volumeRevision, err = c.volumeRevision(ctx, volumeID)
		if err != nil {
			return nil, 0, err
		}
	}
	return map[string]any{"expected_volume_revision": volumeRevision, "expected_generation": generation}, machineRevision, nil
}
