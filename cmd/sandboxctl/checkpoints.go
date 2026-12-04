package main

import (
	"net/http"

	"github.com/spf13/cobra"
)

func (c *client) machineCheckpoints() *cobra.Command {
	group := &cobra.Command{Use: "checkpoint", Aliases: []string{"checkpoints"}, Short: "Save and rewind the same machine"}
	group.AddCommand(c.list("list MACHINE", "checkpoints", true))
	var label string
	save := sub("save MACHINE", "Save an on-machine checkpoint", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		m, err := c.machine(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		body := map[string]any{"expected_generation": m.Generation, "label": label}
		return c.mutation(cmd, http.MethodPost, res("machines", m.ID)+"/checkpoints", body, m.Revision)
	})
	save.Flags().StringVar(&label, "label", "", "Checkpoint label")
	rollback := sub("rollback MACHINE CHECKPOINT", "Rewind the original machine", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		m, err := c.machine(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		path := res("machines", m.ID) + "/" + res("checkpoints", args[1]) + "/rollback"
		return c.mutation(cmd, http.MethodPost, path, map[string]int64{"expected_generation": m.Generation}, m.Revision)
	})
	remove := sub("delete MACHINE CHECKPOINT", "Delete a checkpoint from the original machine", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		path, err := c.machinePath(cmd.Context(), args[0], "/"+res("checkpoints", args[1]))
		if err != nil {
			return err
		}
		var checkpoint struct {
			Revision int64 `json:"revision"`
		}
		if err := c.get(cmd.Context(), path, &checkpoint); err != nil {
			return err
		}
		return c.mutation(cmd, http.MethodDelete, path, struct{}{}, checkpoint.Revision)
	})
	group.AddCommand(save, rollback, remove)
	return group
}
