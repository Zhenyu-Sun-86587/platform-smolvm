package main

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	composioapi "sandbox-platform/internal/composio/api"
)

const guestToolsAPI = "guest/tools"

func (c *client) guestToolkits(ctx context.Context) ([]string, error) {
	var bindings struct {
		Toolkits []string `json:"toolkits"`
	}
	err := c.get(ctx, guestToolsAPI+"/bindings", &bindings)
	return bindings.Toolkits, err
}

func (c *client) guestToolsCommand() *cobra.Command {
	group := &cobra.Command{Use: "tools", Short: "Find and use this machine's authorized app tools"}
	group.PersistentFlags().String("connection", "", "Select a named organization connection on a shared machine")
	group.AddCommand(
		c.guestToolSearch(false), c.guestToolSearch(true), c.automationTool(true), c.guestToolTypes(),
		sub("receipt ID", "Read a local tool execution receipt", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			return c.show(cmd, providerAccountPath(guestToolsAPI+"/executions", args[0]))
		}),
	)
	return group
}

func (c *client) guestToolSearch(search bool) *cobra.Command {
	var toolkit string
	use, count := "list", 0
	if search {
		use, count = "search QUERY", 1
	}
	command := sub(use, "Discover authorized tools by app, name, or slug", cobra.ExactArgs(count), func(cmd *cobra.Command, args []string) error {
		query := ""
		if search {
			query = strings.ToLower(args[0])
		}
		names := []string{toolkit}
		if toolkit == "" {
			var err error
			names, err = c.guestToolkits(cmd.Context())
			if err != nil {
				return err
			}
			if len(names) == 0 && !c.jsonOutput {
				fmt.Fprintln(cmd.ErrOrStderr(), "No apps are bound to this machine. To see how to authorize an app, add --toolkit TOOLKIT.")
			}
		}
		items := []composioapi.ToolSchema{}
		for _, name := range names {
			var catalogue automationToolCatalogue
			params := url.Values{"toolkit": {name}}
			if connection, _ := cmd.Flags().GetString("connection"); connection != "" {
				params.Set("connection", connection)
			}
			if err := c.get(cmd.Context(), guestToolsAPI+"/catalogue?"+params.Encode(), &catalogue); err != nil {
				return err
			}
			for _, item := range catalogue.Tools {
				if strings.Contains(strings.ToLower(item.Toolkit+" "+item.Name+" "+item.Slug), query) {
					items = append(items, item)
				}
			}
		}
		if c.jsonOutput {
			return c.print(cmd, map[string]any{"items": items})
		}
		for _, item := range items {
			fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\n", item.Toolkit, item.Slug, item.Name)
		}
		return nil
	})
	command.Flags().StringVar(&toolkit, "toolkit", "", "Filter to a specific app")
	return command
}
