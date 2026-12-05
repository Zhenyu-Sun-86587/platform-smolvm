package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"sandbox-platform/internal/brand"
)

const composioAPI = "integrations/composio"

type appAuthorization struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	RedirectURL string `json:"redirect_url"`
}

func (c *client) composioCommand() *cobra.Command {
	group := &cobra.Command{Use: "composio", Short: "Manage application connections and tools"}
	group.PersistentFlags().Bool("shared", false, "Manage shared connections in the current organization")
	group.AddCommand(c.composioConnect(), c.composioCatalogue(), c.composioExecute(),
		sub("list", "List your app connections", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
			return c.show(cmd, composioConnectionPath(cmd, composioAPI+"/connections"))
		}),
		sub("status CONNECTION", "Refresh and show a connection's authorization status", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			return c.show(cmd, composioConnectionPath(cmd, providerAccountPath(composioAPI+"/connections", args[0])))
		}),
		sub("cancel CONNECTION", "Cancel pending app authorization", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			return c.mutation(cmd, http.MethodPost, composioConnectionPath(cmd, providerAccountPath(composioAPI+"/connections", args[0], "cancel")), struct{}{}, 0)
		}),
		sub("bindings MACHINE", "Show the machine's selected app connections", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			return c.show(cmd, providerAccountPath(composioAPI+"/machines", args[0], "bindings"))
		}),
		sub("bind MACHINE TOOLKIT CONNECTION", "Select the exact app connection for a machine", cobra.ExactArgs(3), func(cmd *cobra.Command, args []string) error {
			return c.mutation(cmd, http.MethodPut, providerAccountPath(composioAPI+"/machines", args[0], "bindings", args[1]), map[string]string{"connection": args[2]}, 0)
		}),
		sub("execution ID", "Recover a tool execution receipt by its original idempotency key", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			return c.show(cmd, providerAccountPath(composioAPI+"/executions", args[0]))
		}),
		sub("provider-log ID", "Show the provider log status for your execution", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			return c.show(cmd, providerAccountPath(composioAPI+"/executions", args[0], "provider-log"))
		}),
	)
	return group
}

func composioConnectionPath(cmd *cobra.Command, path string) string {
	if shared, _ := cmd.Flags().GetBool("shared"); shared {
		return path + "?scope=shared"
	}
	return path
}

func (c *client) composioConnect() *cobra.Command {
	var alias string
	var wait time.Duration
	var open bool
	cmd := sub("connect TOOLKIT", "Begin app authorization and optionally wait for completion", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if wait < 0 {
			return errors.New("provide a positive --wait duration")
		}
		payload := map[string]string{"toolkit": args[0], "alias": alias}
		var current appAuthorization
		raw, err := c.composioMutation(cmd, composioConnectionPath(cmd, composioAPI+"/connections"), payload, &current, "")
		if err != nil {
			return err
		}
		if current.Status != "pending" || (wait == 0 && !open) || c.noWait {
			return c.print(cmd, raw)
		}
		target, err := url.Parse(current.RedirectURL)
		if err != nil || target.Scheme != "https" || target.Host == "" || target.User != nil {
			return errors.New("pending authorization did not supply a valid HTTPS URL")
		}
		fmt.Fprintln(cmd.ErrOrStderr(), "Authorization URL", target.String())
		fmt.Fprintln(cmd.ErrOrStderr(), "Connection", current.ID)
		if open {
			openLoginBrowser(cmd.Context(), target.String())
		}
		if wait == 0 {
			return c.print(cmd, raw)
		}
		path := composioConnectionPath(cmd, providerAccountPath(composioAPI+"/connections", current.ID))
		timer := time.NewTimer(wait)
		defer timer.Stop()
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-cmd.Context().Done():
				return cmd.Context().Err()
			case <-timer.C:
				if err := c.print(cmd, raw); err != nil {
					return err
				}
				return fmt.Errorf("authorization is pending for %s", current.ID)
			case <-tick.C:
				if err := c.get(cmd.Context(), path, &raw); err != nil {
					return err
				}
				current = appAuthorization{}
				if err := json.Unmarshal(raw, &current); err != nil {
					return err
				}
				if current.Status != "pending" {
					if err := c.print(cmd, raw); err != nil {
						return err
					}
					if current.Status != "active" {
						return fmt.Errorf("authorization is %s", current.Status)
					}
					return nil
				}
			}
		}
	})
	cmd.Flags().StringVar(&alias, "alias", "", "Required account alias")
	cmd.Flags().DurationVar(&wait, "wait", 0, "How long to observe authorization after printing its URL")
	cmd.Flags().BoolVar(&open, "open", false, "Open the authorization URL in your browser")
	_ = cmd.MarkFlagRequired("alias")
	return cmd
}

func (c *client) composioCatalogue() *cobra.Command {
	var typescript bool
	cmd := sub("catalogue TOOLKIT CONNECTION", "Discover tool and trigger schemas for your connection", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		q := url.Values{"toolkit": {args[0]}, "connection": {args[1]}}
		if !typescript {
			return c.show(cmd, composioAPI+"/catalogue?"+q.Encode())
		}
		q.Set("format", "typescript")
		resp, err := c.request(cmd.Context(), http.MethodGet, composioAPI+"/catalogue?"+q.Encode(), nil, nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, err = io.Copy(cmd.OutOrStdout(), resp.Body)
		return err
	})
	cmd.Flags().BoolVar(&typescript, "typescript", false, "Emit a versioned TypeScript toolkit module")
	return cmd
}

func (c *client) composioExecute() *cobra.Command {
	var input, schemaHash string
	var fields []string
	cmd := sub("execute TOOLKIT CONNECTION TOOL", "Invoke a tool once with an explicit app account", cobra.ExactArgs(3), func(cmd *cobra.Command, args []string) error {
		values := map[string]json.RawMessage{}
		if err := json.Unmarshal([]byte(input), &values); err != nil || values == nil {
			return errors.New("provide a JSON object as --arguments")
		}
		for _, field := range fields {
			name, raw, ok := strings.Cut(field, "=")
			if !ok || name == "" || !json.Valid([]byte(raw)) {
				return errors.New("provide --arg name=JSON")
			}
			if _, exists := values[name]; exists {
				return fmt.Errorf("argument %q was provided twice", name)
			}
			values[name] = json.RawMessage(raw)
		}
		payload := struct {
			Toolkit    string                     `json:"toolkit"`
			Connection string                     `json:"connection"`
			SchemaHash string                     `json:"schema_hash,omitempty"`
			Arguments  map[string]json.RawMessage `json:"arguments"`
		}{args[0], args[1], schemaHash, values}
		var execution struct {
			ID    string          `json:"id"`
			State string          `json:"state"`
			Code  string          `json:"code"`
			Data  json.RawMessage `json:"data"`
		}
		path := providerAccountPath(composioAPI+"/tools", args[2], "execute")
		raw, err := c.composioMutation(cmd, path, payload, &execution, "execution")
		if err != nil {
			return err
		}
		if err := c.print(cmd, raw); err != nil {
			return err
		}
		if execution.State != "completed" || execution.Code != "" || len(execution.Data) == 0 {
			return fmt.Errorf("tool execution %s is %s (%s). Query it with pock auth composio execution %s",
				execution.ID, execution.State, execution.Code, execution.ID)
		}
		return nil
	})
	cmd.Flags().StringVar(&input, "arguments", "{}", "Arguments as a JSON object")
	cmd.Flags().StringArrayVar(&fields, "arg", nil, "Set a catalogue argument as name=JSON (repeatable)")
	cmd.Flags().StringVar(&schemaHash, "schema-hash", "", "Expected schema hash from catalogue discovery")
	return cmd
}

func composioReceiptCommand(mode string) string {
	if mode == "guest-execution" {
		return brand.Command + " guest run tools receipt"
	}
	return brand.Command + " auth composio execution"
}

func (c *client) composioMutation(cmd *cobra.Command, path string, payload, dest any, recovery string) (json.RawMessage, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	headers, err := c.intent(cmd.Context(), 0)
	if err != nil {
		return nil, err
	}
	headers.Set("Content-Type", "application/json")
	resp, err := c.request(cmd.Context(), http.MethodPost, path, bytes.NewReader(body), headers)
	if err != nil {
		if recovery != "" {
			var upstream *apiError
			if !errors.As(err, &upstream) || upstream.Status >= 500 || upstream.Detail.Effect == "unknown" {
				return nil, fmt.Errorf("tool execution outcome is unknown. Query it with %s %s: %w",
					composioReceiptCommand(recovery), headers.Get("Idempotency-Key"), err)
			}
			return nil, err
		}
		return nil, c.mutationError(cmd, http.MethodPost, path, headers, 0, err)
	}
	defer resp.Body.Close()
	var raw json.RawMessage
	err = json.NewDecoder(resp.Body).Decode(&raw)
	if err == nil {
		err = json.Unmarshal(raw, dest)
	}
	if err != nil && recovery != "" {
		return nil, fmt.Errorf("tool execution receipt is unavailable. Query it with %s %s: %w",
			composioReceiptCommand(recovery), headers.Get("Idempotency-Key"), err)
	}
	return raw, err
}
