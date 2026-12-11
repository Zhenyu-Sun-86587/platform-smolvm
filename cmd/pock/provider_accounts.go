package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type providerAccountForm struct {
	Alias       string     `json:"alias"`
	CommitName  string     `json:"commit_name,omitempty"`
	CommitEmail string     `json:"commit_email,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	Token       string     `json:"token,omitempty"`
}

func (c *client) providerAccounts() *cobra.Command {
	root := &cobra.Command{Use: "accounts", Aliases: []string{"provider-accounts"}, Short: "Manage model and Git provider accounts"}
	root.AddCommand(
		sub("list <kind> <provider>", "List provider account metadata", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			return c.show(cmd, providerAccountPath("credential-accounts", args...))
		}),
		sub("capabilities <kind> <provider>", "Show the provider's supported authentication methods", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			return c.show(cmd, providerAccountPath("credential-accounts", args[0], args[1], "capabilities"))
		}),
		sub("get <kind> <provider> <account>", "Show account status and revision", cobra.ExactArgs(3), func(cmd *cobra.Command, args []string) error {
			return c.show(cmd, providerAccountPath("credential-accounts", args...))
		}),
		c.providerAccountWrite(true), c.providerAccountWrite(false),
		sub("remove <kind> <provider> <account>", "Remove an account and release its selections", cobra.ExactArgs(3), func(cmd *cobra.Command, args []string) error {
			path := providerAccountPath("credential-accounts", args...)
			rev, err := c.providerAccountRevision(cmd, path)
			if err != nil {
				return err
			}
			return c.mutation(cmd, http.MethodDelete, path, nil, rev)
		}),
		c.providerAccountSelection(false), c.providerAccountSelection(true), c.githubAccountLogin(), c.githubAppCommand(),
		sub("github-login-status <login>", "Show the status of a GitHub browser login", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			return c.show(cmd, providerAccountPath("credential-accounts", "git", "github", "oauth-logins", args[0]))
		}),
	)
	return root
}

func providerAccountPath(prefix string, parts ...string) string {
	var path strings.Builder
	path.WriteString(prefix)
	for _, part := range parts {
		path.WriteByte('/')
		path.WriteString(url.PathEscape(part))
	}
	return path.String()
}

func (c *client) providerAccountRevision(cmd *cobra.Command, path string) (int64, error) {
	if c.revision > 0 {
		return c.revision, nil
	}
	if c.epoch != "" {
		return 0, errors.New("provide the original --revision to replay this account mutation")
	}
	var account struct {
		Revision int64 `json:"revision"`
	}
	err := c.get(cmd.Context(), path, &account)
	return account.Revision, err
}

func (c *client) providerAccountWrite(create bool) *cobra.Command {
	method, use, description, operands := http.MethodPut, "update <kind> <provider> <account>", "Update metadata or rotate the credential", 3
	if create {
		method, use, description, operands = http.MethodPost, "add <kind> <provider>", "Add a provider account with a credential from stdin", 2
	}
	var flags providerAccountForm
	var tokenStdin bool
	var expiration string
	cmd := sub(use, description, cobra.ExactArgs(operands), func(cmd *cobra.Command, args []string) error {
		path := providerAccountPath("credential-accounts", args...)
		var current struct {
			providerAccountForm
			Revision int64 `json:"revision"`
		}
		if create && (!tokenStdin || flags.Alias == "") {
			return errors.New("provide --alias and --token-stdin when adding an account")
		}
		if !create {
			if c.epoch != "" {
				if !cmd.Flags().Changed("alias") || c.revision < 1 ||
					(args[0] == "git" && (!cmd.Flags().Changed("commit-name") || !cmd.Flags().Changed("commit-email"))) {
					return errors.New("provide the original revision and all account metadata flags to replay an update")
				}
			} else if err := c.get(cmd.Context(), path, &current); err != nil {
				return err
			}
		}
		input := providerAccountForm{
			Alias: current.Alias, CommitName: current.CommitName, CommitEmail: current.CommitEmail,
		}
		if cmd.Flags().Changed("alias") {
			input.Alias = flags.Alias
		}
		if cmd.Flags().Changed("commit-name") {
			input.CommitName = flags.CommitName
		}
		if cmd.Flags().Changed("commit-email") {
			input.CommitEmail = flags.CommitEmail
		}
		if cmd.Flags().Changed("expires-at") {
			if !tokenStdin {
				return errors.New("provide --token-stdin when setting a credential expiration")
			}
			if expiration != "" {
				value, err := time.Parse(time.RFC3339, expiration)
				if err != nil {
					return errors.New("provide --expires-at as an RFC 3339 timestamp or an empty value")
				}
				input.ExpiresAt = &value
			}
		}
		if tokenStdin {
			raw, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 8195))
			defer clear(raw)
			credential := bytes.TrimSuffix(bytes.TrimSuffix(raw, []byte("\n")), []byte("\r"))
			if err != nil || len(credential) == 0 || len(credential) > 8192 || bytes.ContainsAny(credential, "\r\n\x00") {
				return errors.New("provide one provider credential on stdin")
			}
			input.Token = string(credential)
		}
		return c.mutation(cmd, method, path, input, current.Revision)
	})
	cmd.Flags().StringVar(&flags.Alias, "alias", "", "Account alias")
	cmd.Flags().StringVar(&flags.CommitName, "commit-name", "", "Git author name")
	cmd.Flags().StringVar(&flags.CommitEmail, "commit-email", "", "Git author email")
	cmd.Flags().StringVar(&expiration, "expires-at", "", "Credential expiration in RFC 3339 format")
	cmd.Flags().BoolVar(&tokenStdin, "token-stdin", false, "Read the provider credential from stdin")
	return cmd
}

func (c *client) providerAccountSelection(write bool) *cobra.Command {
	use, description, operands := "selection <kind> <provider>", "Show the saved account selection", 2
	if write {
		use, description, operands = "select <kind> <provider> <account|inherit|guest>", "Set the default or machine account selection", 3
	}
	var machine, account string
	cmd := sub(use, description, cobra.ExactArgs(operands), func(cmd *cobra.Command, args []string) error {
		path := providerAccountPath("credential-account-selections", args[0], args[1])
		if machine != "" {
			id, err := c.machineID(cmd.Context(), machine)
			if err != nil {
				return err
			}
			path = providerAccountPath("machines", id, "credential-account-selections", args[0], args[1])
		}
		if !write {
			return c.show(cmd, path)
		}
		mode := args[2]
		if (mode == "account") != (account != "") || mode == "guest" && machine == "" ||
			(mode != "account" && mode != "guest" && mode != "inherit") {
			return errors.New("use account with --account, guest with --machine, or inherit")
		}
		var revision int64
		if cmd.Flags().Changed("revision") {
			revision = c.revision
		} else if c.epoch != "" {
			return errors.New("provide the original selection --revision to replay a selection")
		} else {
			var current struct {
				Revision int64 `json:"revision"`
			}
			if err := c.get(cmd.Context(), path, &current); err != nil {
				return err
			}
			revision = current.Revision
		}
		return c.mutation(cmd, http.MethodPut, path, struct {
			Mode      string `json:"mode"`
			AccountID string `json:"account_id,omitempty"`
			Revision  int64  `json:"revision"`
		}{mode, account, revision}, revision)
	})
	cmd.Flags().StringVar(&machine, "machine", "", "Machine name or ID for a machine-specific selection")
	if write {
		cmd.Flags().StringVar(&account, "account", "", "Account ID for account mode")
	}
	return cmd
}

func (c *client) githubAccountLogin() *cobra.Command {
	var input struct {
		Alias       string `json:"alias"`
		CommitName  string `json:"commit_name,omitempty"`
		CommitEmail string `json:"commit_email,omitempty"`
		AccountID   string `json:"account_id,omitempty"`
		Revision    int64  `json:"revision,omitempty"`
	}
	cmd := sub("github-login", "Get the URL for a GitHub browser login", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		if input.AccountID != "" {
			rev, err := c.providerAccountRevision(cmd, providerAccountPath("credential-accounts", "git", "github", input.AccountID))
			if err != nil {
				return err
			}
			input.Revision = rev
		}
		return c.mutation(cmd, http.MethodPost, providerAccountPath("credential-accounts", "git", "github", "oauth-logins"), input, 0)
	})
	cmd.Flags().StringVar(&input.Alias, "alias", "", "Account alias")
	cmd.Flags().StringVar(&input.CommitName, "commit-name", "", "Git author name")
	cmd.Flags().StringVar(&input.CommitEmail, "commit-email", "", "Git author email")
	cmd.Flags().StringVar(&input.AccountID, "account", "", "Existing account ID to authorize again")
	return cmd
}

func (c *client) githubAppCommand() *cobra.Command {
	const path = "integrations/github-app"
	root := &cobra.Command{Use: "github-app", Short: "Manage the current organization's GitHub App"}
	var appID, installationID int64
	install := sub("install", "Authorize an existing GitHub App installation using a PEM key from stdin", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		key, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 16<<10+1))
		if err != nil {
			return err
		}
		defer clear(key)
		if appID < 1 || installationID < 1 || len(key) == 0 || len(key) > 16<<10 {
			return errors.New("provide --app-id, --installation-id, and the GitHub App PEM private key on stdin")
		}
		input := struct {
			AppID          int64  `json:"app_id"`
			InstallationID int64  `json:"installation_id"`
			PrivateKey     string `json:"private_key"`
		}{appID, installationID, string(key)}
		return c.mutation(cmd, http.MethodPut, path, input, 0)
	})
	install.Flags().Int64Var(&appID, "app-id", 0, "GitHub App ID")
	install.Flags().Int64Var(&installationID, "installation-id", 0, "GitHub App installation ID")
	root.AddCommand(install,
		sub("show", "Show the organization's installation metadata", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
			return c.show(cmd, path)
		}),
		sub("disconnect", "Disconnect the organization's GitHub App", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
			return c.mutation(cmd, http.MethodDelete, path, nil, 0)
		}),
	)
	return root
}
