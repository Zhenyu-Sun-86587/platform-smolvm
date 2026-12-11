package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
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

func agentAccountSubPath(provider, accountID string, action ...string) string {
	base := providerAccountPath(agentAccountsPath, agentLoginProvider(provider))
	if accountID != "" {
		base += "/" + url.PathEscape(accountID)
	}
	for _, seg := range action {
		if seg != "" {
			base += "/" + seg
		}
	}
	return base
}

func (c *client) agentLogin() *cobra.Command {
	group := &cobra.Command{Use: "login", Short: "Manage multi-account Agent subscriptions and machine assignments"}

	var startMethod, startLabel, startAccount string
	start := sub("start PROVIDER", "Start authorization for codex, claude or antigravity", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		selected := startMethod
		if selected == "" {
			selected = "oauth_pkce"
			if args[0] == "codex" {
				selected = "device_code"
			}
		}
		body := map[string]any{"method": selected}
		if strings.TrimSpace(startLabel) != "" {
			body["label"] = strings.TrimSpace(startLabel)
		}
		if strings.TrimSpace(startAccount) != "" {
			body["account_id"] = strings.TrimSpace(startAccount)
		}
		return c.printAgentLoginReceipt(cmd, providerAccountPath(agentAccountsPath, agentLoginProvider(args[0]), "start"), body)
	})
	start.Flags().StringVar(&startMethod, "method", "", "Authorization method (default: device_code for Codex, oauth_pkce otherwise)")
	start.Flags().StringVar(&startLabel, "label", "", "Optional display label for this account")
	start.Flags().StringVar(&startAccount, "account", "", "Existing account ID to replace credentials in place")

	listCmd := sub("list [PROVIDER]", "List connected Agent subscription accounts", cobra.MaximumNArgs(1), func(cmd *cobra.Command, args []string) error {
		var accounts struct {
			Items []json.RawMessage `json:"items"`
		}
		if err := c.get(cmd.Context(), agentAccountsPath, &accounts); err != nil {
			return err
		}
		if len(args) == 0 {
			return c.print(cmd, accounts)
		}
		want := agentLoginProvider(args[0])
		for _, item := range accounts.Items {
			var account struct{ Provider string }
			if json.Unmarshal(item, &account) == nil && account.Provider == want {
				return c.print(cmd, item)
			}
		}
		return errors.New("unknown Agent subscription provider")
	})

	status := sub("status PROVIDER", "Show this provider's accounts and supported authorization methods", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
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

	var completeLabel, completeAccount string
	var completeDefault bool
	complete := sub("complete PROVIDER FLOW", "Submit an authorization code or callback URL from stdin", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		reader := bufio.NewScanner(cmd.InOrStdin())
		reader.Buffer(make([]byte, 512), 16<<10)
		if !reader.Scan() || strings.TrimSpace(reader.Text()) == "" {
			return errors.New("provide one authorization code or callback URL on stdin")
		}
		body := map[string]any{
			"flow_id": args[1],
			"code":    strings.TrimSpace(reader.Text()),
		}
		if strings.TrimSpace(completeLabel) != "" {
			body["label"] = strings.TrimSpace(completeLabel)
		}
		if strings.TrimSpace(completeAccount) != "" {
			body["account_id"] = strings.TrimSpace(completeAccount)
		}
		if completeDefault {
			body["set_default"] = true
		}
		return c.printAgentLoginReceipt(cmd, providerAccountPath(agentAccountsPath, agentLoginProvider(args[0]), "complete"), body)
	})
	complete.Flags().StringVar(&completeLabel, "label", "", "Optional display label for this account")
	complete.Flags().StringVar(&completeAccount, "account", "", "Existing account ID to replace credentials in place")
	complete.Flags().BoolVar(&completeDefault, "default", false, "Set this account as the provider default")

	var importLabel, importAccount, importEmail, importSetupToken string
	var importDefault bool
	importCmd := sub("import PROVIDER", "Import credential JSON from stdin (or --setup-token for Claude)", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		body := map[string]any{}
		if strings.TrimSpace(importSetupToken) != "" {
			body["method"] = "setup_token"
			body["setup_token"] = strings.TrimSpace(importSetupToken)
			if strings.TrimSpace(importEmail) != "" {
				body["account_email"] = strings.TrimSpace(importEmail)
			}
		} else {
			raw, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 96<<10))
			if err != nil {
				return err
			}
			trimmed := strings.TrimSpace(string(raw))
			if trimmed == "" {
				return errors.New("provide credential JSON on stdin or pass --setup-token")
			}
			var parsed json.RawMessage
			if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
				return errors.New("stdin must contain valid JSON")
			}
			body["method"] = "import"
			body["credentials_json"] = parsed
		}
		if strings.TrimSpace(importLabel) != "" {
			body["label"] = strings.TrimSpace(importLabel)
		}
		if strings.TrimSpace(importAccount) != "" {
			body["account_id"] = strings.TrimSpace(importAccount)
		}
		if importDefault {
			body["set_default"] = true
		}
		return c.printAgentLoginReceipt(cmd, providerAccountPath(agentAccountsPath, agentLoginProvider(args[0]), "complete"), body)
	})
	importCmd.Flags().StringVar(&importLabel, "label", "", "Optional display label for this account")
	importCmd.Flags().StringVar(&importAccount, "account", "", "Existing account ID to replace credentials in place")
	importCmd.Flags().StringVar(&importEmail, "email", "", "Optional account email (for setup-token)")
	importCmd.Flags().StringVar(&importSetupToken, "setup-token", "", "Claude setup token (sk-ant-oat01-...)")
	importCmd.Flags().BoolVar(&importDefault, "default", false, "Set this account as the provider default")

	var waitLabel, waitAccount string
	var waitDefault bool
	wait := sub("wait PROVIDER FLOW", "Wait for Codex device authorization", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		if args[0] != "codex" {
			return errors.New("device authorization wait is only available for Codex")
		}
		return c.waitAgentLogin(cmd, args[1], waitLabel, waitAccount, waitDefault)
	})
	wait.Flags().StringVar(&waitLabel, "label", "", "Optional display label for this account")
	wait.Flags().StringVar(&waitAccount, "account", "", "Existing account ID to replace credentials in place")
	wait.Flags().BoolVar(&waitDefault, "default", false, "Set this account as the provider default")

	setDefault := sub("set-default PROVIDER ACCOUNT_ID", "Set the default account for a provider", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		return c.mutation(cmd, http.MethodPatch, agentAccountSubPath(args[0], args[1]), map[string]any{"is_default": true}, 0)
	})

	rename := sub("rename PROVIDER ACCOUNT_ID LABEL", "Update an account's display label", cobra.ExactArgs(3), func(cmd *cobra.Command, args []string) error {
		return c.mutation(cmd, http.MethodPatch, agentAccountSubPath(args[0], args[1]), map[string]any{"label": args[2]}, 0)
	})

	var deployMachines []string
	var deployAll bool
	deploy := sub("deploy PROVIDER ACCOUNT_ID", "Assign and deploy an account to target private machines (replacing existing credentials)", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		body := map[string]any{}
		if len(deployMachines) > 0 {
			body["machine_ids"] = deployMachines
			body["assign"] = true
		} else if deployAll {
			body["all_machines"] = true
			body["assign"] = true
		}
		return c.printAgentLoginReceipt(cmd, agentAccountSubPath(args[0], args[1], "sync"), body)
	})
	deploy.Flags().StringSliceVar(&deployMachines, "machine", nil, "Target machine ID(s) to bind and deploy this account to")
	deploy.Flags().BoolVar(&deployAll, "all", false, "Bind and deploy this account to all running private machines")

	var revokeAccount string
	revoke := sub("revoke PROVIDER", "Revoke one account (--account) or all stored accounts for a provider", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		return c.mutation(cmd, http.MethodDelete, agentAccountSubPath(args[0], strings.TrimSpace(revokeAccount)), struct{}{}, 0)
	})
	revoke.Aliases = []string{"logout"}
	revoke.Flags().StringVar(&revokeAccount, "account", "", "Specific account ID to revoke (omit to revoke all accounts for this provider)")

	machineStatus := sub("machine-status MACHINE", "Show coding agent subscription assignments and sync status for a machine", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		var out json.RawMessage
		if err := c.get(cmd.Context(), "machines/"+url.PathEscape(args[0])+"/agent-auth", &out); err != nil {
			return err
		}
		return c.print(cmd, out)
	})

	var assignAccount string
	var assignDefault, assignDisable, assignNoSync bool
	assign := sub("assign MACHINE PROVIDER", "Select, replace, reset, or disable a provider's account on a machine", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		chosen := 0
		if strings.TrimSpace(assignAccount) != "" {
			chosen++
		}
		if assignDefault {
			chosen++
		}
		if assignDisable {
			chosen++
		}
		if chosen != 1 {
			return errors.New("specify exactly one of --account, --default, or --disable")
		}
		body := map[string]any{"sync": !assignNoSync}
		switch {
		case assignDefault:
			body["mode"] = "default"
		case assignDisable:
			body["mode"] = "disabled"
		default:
			body["mode"] = "account"
			body["account_id"] = strings.TrimSpace(assignAccount)
		}
		endpoint := "machines/" + url.PathEscape(args[0]) + "/agent-auth/" + url.PathEscape(agentLoginProvider(args[1]))
		return c.mutation(cmd, http.MethodPut, endpoint, body, 0)
	})
	assign.Flags().StringVar(&assignAccount, "account", "", "Account ID to assign and deploy to this machine")
	assign.Flags().BoolVar(&assignDefault, "default", false, "Reset machine to inherit the provider default account")
	assign.Flags().BoolVar(&assignDisable, "disable", false, "Disable this provider on the machine and clear its credentials")
	assign.Flags().BoolVar(&assignNoSync, "no-sync", false, "Save binding without immediately writing to the running guest")

	var syncProvider, syncAccount string
	syncCmd := sub("sync MACHINE", "Sync coding agent credentials to a machine (optionally replacing with --account)", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		body := map[string]any{}
		if strings.TrimSpace(syncProvider) != "" {
			body["provider"] = agentLoginProvider(strings.TrimSpace(syncProvider))
		}
		if strings.TrimSpace(syncAccount) != "" {
			body["account_id"] = strings.TrimSpace(syncAccount)
		}
		endpoint := "machines/" + url.PathEscape(args[0]) + "/agent-auth/sync"
		return c.printAgentLoginReceipt(cmd, endpoint, body)
	})
	syncCmd.Flags().StringVar(&syncProvider, "provider", "", "Optional provider (codex, claude, antigravity)")
	syncCmd.Flags().StringVar(&syncAccount, "account", "", "Optional account ID to bind and deploy (requires --provider)")

	group.AddCommand(start, listCmd, status, complete, importCmd, wait, setDefault, rename, deploy, revoke, machineStatus, assign, syncCmd)
	return group
}

func (c *client) printAgentLoginReceipt(cmd *cobra.Command, endpoint string, input any) error {
	var result json.RawMessage
	if err := c.postReceipt(cmd, endpoint, input, 0, 0, &result); err != nil {
		return err
	}
	return c.print(cmd, result)
}

func (c *client) waitAgentLogin(cmd *cobra.Command, flow, label, accountID string, setDefault bool) error {
	parent := cmd.Context()
	ctx, cancel := context.WithTimeout(parent, c.waitTimeout)
	defer cancel()
	cmd.SetContext(ctx)
	defer cmd.SetContext(parent)
	path := providerAccountPath(agentAccountsPath, "codex", "poll")
	payload := map[string]any{"flow_id": flow}
	if strings.TrimSpace(label) != "" {
		payload["label"] = strings.TrimSpace(label)
	}
	if strings.TrimSpace(accountID) != "" {
		payload["account_id"] = strings.TrimSpace(accountID)
	}
	if setDefault {
		payload["set_default"] = true
	}
	for {
		var result json.RawMessage
		if err := c.postReceipt(cmd, path, payload, 0, 0, &result); err != nil {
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
