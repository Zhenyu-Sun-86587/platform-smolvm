package main

import (
	"net/http"
	"net/url"

	"github.com/spf13/cobra"
)

func (c *client) organizationDomains() *cobra.Command {
	const path = "organization/domains"
	group := &cobra.Command{Use: "domains", Short: "Manage the current organization's wildcard domains"}
	group.AddCommand(
		sub("list", "List wildcard claims and their DNS records", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
			return c.show(cmd, path)
		}),
		sub("claim DOMAIN", "Claim a wildcard domain and print the delegation records", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			return c.mutation(cmd, http.MethodPut, path+"/"+url.PathEscape(args[0]), struct{}{}, 0)
		}),
		sub("remove DOMAIN", "Remove the wildcard domain", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			return c.mutation(cmd, http.MethodDelete, path+"/"+url.PathEscape(args[0]), nil, 0)
		}),
	)
	return group
}

func (c *client) organizationVPN() *cobra.Command {
	const path = "organization/vpn"
	group := &cobra.Command{Use: "vpn", Short: "Manage the current organization's private ingress"}
	var input struct {
		Provider      string `json:"provider"`
		Interface     string `json:"interface"`
		Address       string `json:"address"`
		ManagementURL string `json:"management_url,omitempty"`
	}
	enable := sub("enable PROVIDER", "Restrict machine ingress to an enrolled Tailscale or NetBird interface", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		input.Provider = args[0]
		return c.mutation(cmd, http.MethodPut, path, input, 0)
	})
	enable.Flags().StringVar(&input.Interface, "interface", "", "Interface on the gateway host")
	enable.Flags().StringVar(&input.Address, "address", "", "Private address on the gateway interface")
	enable.Flags().StringVar(&input.ManagementURL, "management-url", "", "HTTPS address of the optional self-hosted NetBird controller")
	_ = enable.MarkFlagRequired("interface")
	_ = enable.MarkFlagRequired("address")
	group.AddCommand(enable,
		sub("status", "Show the private listener and split DNS records", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
			return c.show(cmd, path)
		}),
		sub("disable", "Remove the current organization's private listener policy", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
			return c.mutation(cmd, http.MethodDelete, path, nil, 0)
		}),
	)
	return group
}
