package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
)

func (c *client) machineMigrationCommands() []*cobra.Command {
	var to string
	var live, waitForTarget bool
	migrate := sub("migrate MACHINE", "Move a machine to another Worker", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(to) == "" || strings.TrimSpace(to) != to {
			return errors.New("--to must name the target Worker")
		}
		machine, err := c.machine(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		mode := "cold"
		if live {
			mode = "live"
		}
		request := struct {
			TargetWorkerID string `json:"target_worker_id"`
			Mode           string `json:"mode"`
		}{TargetWorkerID: to, Mode: mode}
		path := res("machines", machine.ID) + "/migrations"
		if waitForTarget {
			return c.mutationUntil(cmd, http.MethodPost, path, request, machine.Revision, migrationTargetAvailable)
		}
		return c.mutation(cmd, http.MethodPost, path, request, machine.Revision)
	})
	migrate.Flags().StringVar(&to, "to", "", "Target Worker ID")
	migrate.Flags().BoolVar(&live, "live", false, "Preserve running state when both Workers support held migration")
	migrate.Flags().BoolVar(&waitForTarget, "wait-for-target", false, "Return when the target is available while source cleanup continues")
	_ = migrate.MarkFlagRequired("to")

	show := sub("migration MACHINE MIGRATION", "Read the recorded migration decision and progress", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		return c.showMachine(cmd, args[0], "/"+res("migrations", args[1]))
	})
	return []*cobra.Command{migrate, show}
}

func migrationTargetAvailable(op operation) bool {
	var result struct {
		TargetAvailable bool `json:"target_available"`
	}
	return json.Unmarshal(op.Result, &result) == nil && result.TargetAvailable
}
