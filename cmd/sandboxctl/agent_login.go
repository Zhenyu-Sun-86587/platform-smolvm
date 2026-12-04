package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const agentAccountsPath = "agent-accounts"

func agentLoginProvider(name string) string {
	if name == "claude" {
		return "claude-code"
	}
	return name
}

func (c *client) agentLogin() *cobra.Command {
	group := &cobra.Command{Use: "login", Short: "Connect or revoke an Agent subscription"}
	var method string
	start := sub("start PROVIDER", "Start authorization for codex, claude or antigravity", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		selected := method
		if selected == "" {
			selected = "oauth_pkce"
			if args[0] == "codex" {
				selected = "device_code"
			}
		}
		return c.printAgentLoginReceipt(cmd, providerAccountPath(agentAccountsPath, agentLoginProvider(args[0]), "start"), map[string]string{"method": selected})
	})
	start.Flags().StringVar(&method, "method", "", "Authorization method (default: device_code for Codex, oauth_pkce otherwise)")
	status := sub("status PROVIDER", "Show this subscription and its supported authorization methods", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		var accounts struct{ Items []json.RawMessage }
		if err := c.get(cmd.Context(), agentAccountsPath, &accounts); err != nil {
			return err
		}
		for _, item := range accounts.Items {
			var account struct{ Provider string }
			if json.Unmarshal(item, &account) == nil && account.Provider == agentLoginProvider(args[0]) {
				return c.print(cmd, item)
			}
		}
		return errors.New("unknown Agent subscription provider")
	})
	complete := sub("complete PROVIDER FLOW", "Submit an authorization code or callback URL from stdin", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		reader := bufio.NewScanner(cmd.InOrStdin())
		reader.Buffer(make([]byte, 512), 16<<10)
		if !reader.Scan() || strings.TrimSpace(reader.Text()) == "" {
			return errors.New("provide one authorization code or callback URL on stdin")
		}
		return c.printAgentLoginReceipt(cmd, providerAccountPath(agentAccountsPath, agentLoginProvider(args[0]), "complete"), map[string]string{
			"flow_id": args[1], "code": strings.TrimSpace(reader.Text()),
		})
	})
	wait := sub("wait PROVIDER FLOW", "Wait for Codex device authorization", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		if args[0] != "codex" {
			return errors.New("device authorization wait is only available for Codex")
		}
		return c.waitAgentLogin(cmd, args[1])
	})
	revoke := sub("revoke PROVIDER", "Revoke the stored Agent subscription", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		return c.mutation(cmd, http.MethodDelete, providerAccountPath(agentAccountsPath, agentLoginProvider(args[0])), struct{}{}, 0)
	})
	revoke.Aliases = []string{"logout"}
	group.AddCommand(start, status, complete, wait, revoke)
	return group
}

func (c *client) printAgentLoginReceipt(cmd *cobra.Command, endpoint string, input any) error {
	var result json.RawMessage
	if err := c.postReceipt(cmd, endpoint, input, 0, 0, &result); err != nil {
		return err
	}
	return c.print(cmd, result)
}

func (c *client) waitAgentLogin(cmd *cobra.Command, flow string) error {
	parent := cmd.Context()
	ctx, cancel := context.WithTimeout(parent, c.waitTimeout)
	defer cancel()
	cmd.SetContext(ctx)
	defer cmd.SetContext(parent)
	path := providerAccountPath(agentAccountsPath, "codex", "poll")
	for {
		var result json.RawMessage
		if err := c.postReceipt(cmd, path, map[string]string{"flow_id": flow}, 0, 0, &result); err != nil {
			return err
		}
		var state struct {
			Status   string
			Interval int
		}
		if err := json.Unmarshal(result, &state); err != nil {
			return err
		}
		if state.Status != "pending" {
			return c.print(cmd, result)
		}
		timer := time.NewTimer(time.Duration(max(1, state.Interval)) * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
