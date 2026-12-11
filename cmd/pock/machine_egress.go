package main

import (
	"net/http"

	"github.com/spf13/cobra"
)

func (c *client) machineEgressCommand() *cobra.Command {
	group := &cobra.Command{Use: "egress", Short: "Read or replace one machine's public egress allowlist"}
	group.AddCommand(sub("show MACHINE", "Show the machine's public egress allowlist", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		path, err := c.machinePath(cmd.Context(), args[0], "/egress-allowlist")
		if err != nil {
			return err
		}
		return c.show(cmd, path)
	}))
	group.AddCommand(sub("set MACHINE [ENTRY...]", "Replace the allowlist, use none to deny public egress, or omit entries to clear it", cobra.MinimumNArgs(1), func(cmd *cobra.Command, args []string) error {
		machine, err := c.machine(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		return c.mutation(cmd, http.MethodPut, res("machines", machine.ID)+"/egress-allowlist",
			map[string][]string{"entries": append([]string{}, args[1:]...)}, machine.Revision)
	}))
	return group
}
