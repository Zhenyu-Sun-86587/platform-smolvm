package main

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/spf13/cobra"
)

func (c *client) organizationDefaultCommands() []*cobra.Command {
	path := func(org, setting string) string {
		return res("organizations", org) + "/" + setting
	}
	var reason string
	request := sub("machine-quota-request ORGANIZATION LIMIT", "Request a higher machine quota as the organization owner", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		limit, err := strconv.Atoi(args[1])
		if err != nil || limit <= 0 {
			return errors.New("LIMIT must be a positive integer")
		}
		return c.mutation(cmd, http.MethodPost, path(args[0], "machine-quota/requests"), map[string]any{
			"requested_limit": limit, "reason": reason,
		}, 0)
	})
	request.Flags().StringVar(&reason, "reason", "", "Reason for the deployment operator")
	return []*cobra.Command{
		sub("defaults ORGANIZATION", "Read the organization's machine defaults", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			return c.show(cmd, path(args[0], "defaults"))
		}),
		sub("defaults-set ORGANIZATION JSON", "Patch machine defaults. Use null to clear a field", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			body, err := jsonBody(args[1])
			if err != nil {
				return err
			}
			return c.mutation(cmd, http.MethodPatch, path(args[0], "defaults"), body, 0)
		}),
		sub("team-snapshot ORGANIZATION TEAM", "Read the team's default shared snapshot", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			return c.show(cmd, res(path(args[0], "teams"), args[1])+"/default-snapshot")
		}),
		sub("team-snapshot-set ORGANIZATION TEAM SNAPSHOT", "Choose a shared snapshot for a team. Use an empty name to clear it", cobra.ExactArgs(3), func(cmd *cobra.Command, args []string) error {
			return c.mutation(cmd, http.MethodPut, res(path(args[0], "teams"), args[1])+"/default-snapshot", map[string]string{
				"snapshot_name": args[2],
			}, 0)
		}),
		sub("machine-quota ORGANIZATION", "Read the machine count, quota and latest request", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			return c.show(cmd, path(args[0], "machine-quota"))
		}),
		request,
		sub("machine-quota-decide ORGANIZATION REQUEST approve|deny", "Decide an organization's request as the deployment operator", cobra.ExactArgs(3), func(cmd *cobra.Command, args []string) error {
			if args[2] != "approve" && args[2] != "deny" {
				return errors.New("choose approve or deny")
			}
			decision := "operator/" + res(path(args[0], "machine-quota/requests"), args[1]) + "/decision"
			return c.mutation(cmd, http.MethodPost, decision, map[string]bool{"approve": args[2] == "approve"}, 0)
		}),
	}
}
