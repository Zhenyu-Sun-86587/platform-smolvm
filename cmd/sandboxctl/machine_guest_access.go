package main

import (
	"fmt"
	"time"

	"github.com/spf13/cobra"
)

func (c *client) machineGuestAccessCommand() *cobra.Command {
	var enable, disable bool
	command := sub("guest-access MACHINE", "View or change the guest's automatic machine permissions", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		machine, err := c.machine(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		path := res("machines", machine.ID) + "/guest-access"
		var status struct {
			Enabled          bool       `json:"enabled"`
			ExpiresAt        *time.Time `json:"expires_at,omitempty"`
			MaximumChildren  int64      `json:"max_children,omitempty"`
			RemainingCreates *int64     `json:"remaining_creates,omitempty"`
		}
		if enable || disable {
			err = c.postReceipt(cmd, path, map[string]bool{"enabled": enable}, 0, 0, &status)
		} else {
			err = c.get(cmd.Context(), path, &status)
		}
		if err != nil {
			return err
		}
		if c.jsonOutput {
			return c.print(cmd, status)
		}
		name := machine.displayName(args[0])
		if !status.Enabled {
			fmt.Fprintf(cmd.OutOrStdout(), "Guest access for %s is off.\n", name)
			return nil
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Guest access for %s is on. It can keep up to %d created or forked child machines.\n", name, status.MaximumChildren)
		if status.ExpiresAt != nil && status.RemainingCreates != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "%d creates left through %s.\n", *status.RemainingCreates, status.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC"))
		}
		return nil
	})
	command.Flags().BoolVar(&enable, "enable", false, "Grant automatic access to the owner's machines or the organization's shared machines")
	command.Flags().BoolVar(&disable, "disable", false, "Revoke the bundled guest permissions")
	command.MarkFlagsMutuallyExclusive("enable", "disable")
	return command
}
