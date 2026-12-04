package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
)

func (c *client) organizations() *cobra.Command {
	group := &cobra.Command{Use: "organization", Aliases: []string{"org", "organizations"}, Short: "Manage organizations, members, teams and keys"}
	group.AddCommand(c.list("list", "organizations", false))
	group.AddCommand(sub("current", "Show the current organization", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		var control struct {
			Principal struct {
				ID   string `json:"organization_id"`
				Role string `json:"organization_role"`
			} `json:"principal"`
		}
		if err := c.get(cmd.Context(), "control", &control); err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(control.Principal)
	}))
	group.AddCommand(sub("use ORGANIZATION", "Switch this device's current organization", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		return c.mutation(cmd, http.MethodPut, "organizations/current", map[string]string{"organization_id": args[0]}, 0)
	}))
	group.AddCommand(sub("create NAME", "Create an organization", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		return c.mutation(cmd, http.MethodPost, "organizations", map[string]string{"name": args[0]}, 0)
	}))
	group.AddCommand(sub("rename ORGANIZATION NAME", "Rename an organization", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		return c.mutation(cmd, http.MethodPatch, res("organizations", args[0]), map[string]string{"name": args[1]}, 0)
	}))
	for _, resource := range []string{"members", "invitations", "teams", "keys"} {
		group.AddCommand(sub(resource+" ORGANIZATION", "List organization "+resource, cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			return c.show(cmd, res("organizations", args[0])+"/"+resource)
		}))
	}
	var role string
	invite := sub("invite ORGANIZATION USERNAME", "Create a single-use invitation", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		return c.mutation(cmd, http.MethodPost, res("organizations", args[0])+"/invitations",
			map[string]string{"username": args[1], "role": role}, 0)
	})
	invite.Flags().StringVar(&role, "role", "member", "Role for the new member")
	group.AddCommand(invite, sub("accept TOKEN", "Accept an invitation using a password from standard input", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		password, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 1027))
		if err != nil {
			return err
		}
		defer clear(password)
		base, err := platformOrigin(c.origin)
		if err != nil {
			return err
		}
		client, err := platformHTTPClient(base, c.caFile, c.certSHA256)
		if err != nil {
			return err
		}
		defer client.CloseIdleConnections()
		transport := deviceLoginTransport{base: base, http: client}
		var result map[string]string
		err = transport.post(cmd.Context(), "/v1/auth/organization-invitations/accept", "",
			map[string]string{"token": args[0], "password": strings.TrimSuffix(strings.TrimSuffix(string(password), "\n"), "\r")}, &result)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}))
	for _, action := range []struct {
		command, resource string
	}{
		{"remove-member ORGANIZATION MEMBER", "members"},
		{"revoke-invitation ORGANIZATION INVITATION", "invitations"},
		{"delete-team ORGANIZATION TEAM", "teams"},
		{"revoke-key ORGANIZATION KEY", "keys"},
	} {
		group.AddCommand(sub(action.command, "Remove an organization entry", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			return c.mutation(cmd, http.MethodDelete, res(res("organizations", args[0])+"/"+action.resource, args[1]), nil, 0)
		}))
	}
	group.AddCommand(sub("member-role ORGANIZATION MEMBER ROLE", "Change a member's organization role", cobra.ExactArgs(3), func(cmd *cobra.Command, args []string) error {
		return c.mutation(cmd, http.MethodPatch, res(res("organizations", args[0])+"/members", args[1]), map[string]string{"role": args[2]}, 0)
	}), sub("create-team ORGANIZATION NAME", "Create a team", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		return c.mutation(cmd, http.MethodPost, res("organizations", args[0])+"/teams", map[string]string{"name": args[1]}, 0)
	}), sub("rename-team ORGANIZATION TEAM NAME", "Rename a team", cobra.ExactArgs(3), func(cmd *cobra.Command, args []string) error {
		return c.mutation(cmd, http.MethodPatch, res(res("organizations", args[0])+"/teams", args[1]), map[string]string{"name": args[2]}, 0)
	}), sub("team-members ORGANIZATION TEAM", "List team members", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		return c.show(cmd, res(res("organizations", args[0])+"/teams", args[1])+"/members")
	}), sub("team-role ORGANIZATION TEAM MEMBER ROLE", "Add a member or update their team role", cobra.ExactArgs(4), func(cmd *cobra.Command, args []string) error {
		path := res(res(res("organizations", args[0])+"/teams", args[1])+"/members", args[2])
		return c.mutation(cmd, http.MethodPut, path, map[string]string{"role": args[3]}, 0)
	}), sub("remove-team-member ORGANIZATION TEAM MEMBER", "Remove a team member", cobra.ExactArgs(3), func(cmd *cobra.Command, args []string) error {
		path := res(res(res("organizations", args[0])+"/teams", args[1])+"/members", args[2])
		return c.mutation(cmd, http.MethodDelete, path, nil, 0)
	}), sub("create-key ORGANIZATION LABEL ACCESS", "Create a shared-resource key with read or manage access", cobra.ExactArgs(3), func(cmd *cobra.Command, args []string) error {
		return c.mutation(cmd, http.MethodPost, res("organizations", args[0])+"/keys",
			map[string]string{"label": args[1], "access": args[2]}, 0)
	}))
	return group
}

func (c *client) changeMachineVisibility() *cobra.Command {
	return sub("visibility MACHINE private|shared", "Change who can access a machine", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		m, err := c.machine(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		return c.mutation(cmd, http.MethodPatch, res("machines", m.ID)+"/visibility", map[string]string{"visibility": args[1]}, 0)
	})
}
