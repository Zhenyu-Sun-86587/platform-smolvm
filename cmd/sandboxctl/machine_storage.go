package main

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/spf13/cobra"
)

func (c *client) machineBackupCommands() *cobra.Command {
	group := &cobra.Command{Use: "backups", Short: "Schedule, capture and restore this machine"}
	show := func(suffix string) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error { return c.showMachine(cmd, args[0], "/backups"+suffix) }
	}
	group.AddCommand(
		sub("list MACHINE", "List backups for a machine", cobra.ExactArgs(1), show("")),
		sub("schedule-get MACHINE", "Read the machine backup schedule", cobra.ExactArgs(1), show("/schedule")),
		sub("show MACHINE BACKUP", "Read backup state and contents", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			return c.showMachine(cmd, args[0], "/"+res("backups", args[1]))
		}),
		sub("schedule-clear MACHINE", "Disable the machine backup schedule", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			target, err := c.machinePath(cmd.Context(), args[0], "/backups/schedule")
			if err != nil {
				return err
			}
			return c.mutation(cmd, http.MethodDelete, target, struct{}{}, 0)
		}),
		sub("delete MACHINE BACKUP", "Delete a backup without dependent resources", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			target, err := c.machinePath(cmd.Context(), args[0], "/"+res("backups", args[1]))
			if err != nil {
				return err
			}
			var item struct {
				Revision int64 `json:"revision"`
			}
			if c.revision == 0 {
				if err := c.get(cmd.Context(), target, &item); err != nil {
					return err
				}
			}
			return c.mutation(cmd, http.MethodDelete, target, struct{}{}, item.Revision)
		}),
	)
	var interval, retention int64
	var cron string
	schedule := sub("schedule-set MACHINE", "Set the interval or five-field UTC cron and retention", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		target, err := c.machinePath(cmd.Context(), args[0], "/backups/schedule")
		if err != nil {
			return err
		}
		return c.mutation(cmd, http.MethodPut, target, map[string]any{"interval_seconds": interval, "cron": cron, "retention_seconds": retention}, 0)
	})
	schedule.Flags().Int64Var(&interval, "interval", 0, "Seconds between backups")
	schedule.Flags().StringVar(&cron, "cron", "", "Five-field UTC cron")
	schedule.Flags().Int64Var(&retention, "retention", 0, "Seconds to retain completed backups")
	schedule.MarkFlagsOneRequired("interval", "cron")
	schedule.MarkFlagsMutuallyExclusive("interval", "cron")
	_ = schedule.MarkFlagRequired("retention")
	var kind string
	trigger := sub("trigger MACHINE", "Capture a StatePoint or the stopped machine's disks", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		m, err := c.machine(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		return c.mutation(cmd, http.MethodPost, res("machines", m.ID)+"/backups", map[string]any{
			"kind": kind, "expected_generation": m.Generation,
		}, m.Revision)
	})
	trigger.Flags().StringVar(&kind, "kind", "statepoint", "Backup kind (statepoint or disk)")
	var confirm bool
	restore := sub("restore MACHINE BACKUP", "Restore a backup onto its original machine", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		if !confirm {
			return errors.New("in-place restore requires --confirm")
		}
		m, err := c.machine(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		return c.mutation(cmd, http.MethodPost, res("machines", m.ID)+"/"+res("backups", args[1])+"/restore",
			map[string]any{"confirm": true, "expected_generation": m.Generation}, m.Revision)
	})
	restore.Flags().BoolVar(&confirm, "confirm", false, "Confirm replacement of the current machine state")
	group.AddCommand(schedule, trigger, restore)
	return group
}

func (c *client) machineStorageCommands() *cobra.Command {
	group := &cobra.Command{Use: "storage", Short: "Read storage durability and manage Bucket Storage"}
	group.AddCommand(sub("status MACHINE", "Read backend and last remote commit", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		return c.showMachine(cmd, args[0], "/storage")
	}))
	group.AddCommand(sub("set MACHINE BACKEND", "Change the storage backend", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		return c.mutateMachineStorage(cmd, args[0], map[string]any{"backend": args[1]})
	}))
	group.AddCommand(sub("sync MACHINE", "Commit pending Bucket Storage changes", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		return c.mutateMachineStorage(cmd, args[0], map[string]any{"sync": true})
	}))
	return group
}

func (c *client) mutateMachineStorage(cmd *cobra.Command, reference string, body map[string]any) error {
	m, err := c.machine(cmd.Context(), reference)
	if err != nil {
		return err
	}
	body["expected_generation"] = m.Generation
	return c.mutation(cmd, http.MethodPut, res("machines", m.ID)+"/storage", body, m.Revision)
}

func (c *client) savedFileCommands() *cobra.Command {
	group := &cobra.Command{Use: "saved", Short: "Read the fixed filesystem of a saved capture"}
	for _, operation := range []string{"list", "stat", "read", "archive"} {
		var viewID, snapshotID, snapshotName, cursor, output string
		var offset, length int64
		command := sub(operation+" MACHINE PATH", "Read a saved filesystem "+operation, cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			id, err := c.machineID(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if len(args[1]) == 0 || args[1][0] != '/' {
				return errors.New("a saved view requires an absolute Guest path")
			}
			options := map[string]string{"view": "saved"}
			for key, value := range map[string]string{"view_id": viewID, "snapshot_id": snapshotID, "snapshot_name": snapshotName, "cursor": cursor} {
				if value != "" {
					options[key] = value
				}
			}
			if operation == "read" {
				if offset < 0 || length < 0 {
					return errors.New("read offset and length must be nonnegative")
				}
				options["offset"] = strconv.FormatInt(offset, 10)
				if cmd.Flags().Changed("length") {
					options["length"] = strconv.FormatInt(length, 10)
				}
			}
			url := fileV2Query(filesV2Base(id), operation, args[1], options)
			if operation == "read" || operation == "archive" {
				return c.fileV2Read(cmd, url, output, false)
			}
			return c.show(cmd, url)
		})
		command.Flags().StringVar(&viewID, "view-id", "", "Fixed view ID returned by a saved listing")
		command.Flags().StringVar(&snapshotID, "snapshot-id", "", "Select an immutable snapshot ID")
		command.Flags().StringVar(&snapshotName, "snapshot-name", "", "Select a snapshot name or name@version")
		command.MarkFlagsMutuallyExclusive("view-id", "snapshot-id", "snapshot-name")
		if operation == "list" {
			command.Flags().StringVar(&cursor, "cursor", "", "Continuation cursor from this view")
		}
		if operation == "read" || operation == "archive" {
			command.Flags().StringVarP(&output, "output", "o", "-", "Local output file or - for stdout")
		}
		if operation == "read" {
			command.Flags().Int64Var(&offset, "offset", 0, "First byte to read")
			command.Flags().Int64Var(&length, "length", 0, "Maximum number of bytes to read")
		}
		group.AddCommand(command)
	}
	return group
}
