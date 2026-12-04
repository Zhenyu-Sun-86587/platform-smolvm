package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/spf13/cobra"
)

type guestAutomationIdentity struct {
	MachineID  string `json:"machine_id"`
	Generation int64  `json:"binding_generation"`
}

func (c *client) guestAutomationIdentity(ctx context.Context) (guestAutomationIdentity, error) {
	var identity guestAutomationIdentity
	err := c.get(ctx, "guest/identity", &identity)
	return identity, err
}

func (c *client) guestAutomationCommand() *cobra.Command {
	group := sub("run ENTRY.run.ts [-- ARGS...]", "Run a TypeScript automation on this machine", cobra.MinimumNArgs(1), func(cmd *cobra.Command, args []string) error {
		if name := args[0]; !path.IsAbs(name) || path.Clean(name) != name || !strings.HasSuffix(name, ".run.ts") {
			return errors.New("provide an absolute, normalized Guest .run.ts entry path")
		}
		identity, err := c.guestAutomationIdentity(cmd.Context())
		if err != nil {
			return err
		}
		return c.runMachineAutomation(cmd, identity.MachineID, identity.Generation, 0, args[0], args[1:], true)
	})
	var request bool
	receipt := sub("receipt RUN_OR_REQUEST", "Read an Automation run receipt", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if !request {
			return c.show(cmd, res(automationRunsPath, args[0]))
		}
		identity, err := c.guestAutomationIdentity(cmd.Context())
		if err != nil {
			return err
		}
		return c.show(cmd, res("machines", identity.MachineID)+"/automation-runs/by-request/"+url.PathEscape(args[0]))
	})
	receipt.Flags().BoolVar(&request, "request", false, "Look up the original submission request ID")
	group.AddCommand(receipt, c.automationLogs(), c.guestToolsCommand(),
		sub("status JOB", "Read local Automation Job status", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			return c.show(cmd, res(automationJobsPath, args[0]))
		}))
	for _, action := range []struct{ name, method, suffix string }{
		{"stop", http.MethodPost, "/stop"}, {"remove", http.MethodDelete, ""},
	} {
		group.AddCommand(sub(action.name+" JOB", action.name+" a local Automation Job", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			raw, _, err := c.automationMutation(cmd, action.method, res(automationJobsPath, args[0])+action.suffix, struct{}{}, 0)
			if err != nil {
				return err
			}
			return c.print(cmd, raw)
		}))
	}
	return group
}
