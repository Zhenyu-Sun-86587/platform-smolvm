package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// Environment commands use only the remote API contract. The Platform
// implementation carries server-only runtime and database dependencies.
const (
	environmentKindVariable = "env"
	environmentKindSecret   = "secret"
	environmentScopeGlobal  = "global"
	environmentValueLimit   = 32 << 10
)

type environmentCatalog struct {
	Revision int64             `json:"revision"`
	Items    []json.RawMessage `json:"items"`
}

type environmentReference struct {
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Scope string `json:"scope"`
}

// environmentCommands is called from the root command registry.
func (c *client) environmentCommands() []*cobra.Command {
	env := c.environmentCommand("env", environmentKindVariable, "Manage environment variables and secrets for machines")
	env.AddCommand(c.environmentCommand("secrets", environmentKindSecret, "Manage sealed secrets and machine bindings"), c.envPush())
	return []*cobra.Command{env,
		c.environmentCommand("secrets", environmentKindSecret, "Manage sealed environment secrets and machine bindings"),
	}
}

func (c *client) environmentCommand(use, kind, summary string) *cobra.Command {
	root := &cobra.Command{Use: use, Short: summary}
	var scope string
	root.PersistentFlags().StringVar(&scope, "scope", environmentScopeGlobal, "Catalog scope (shared or unattached)")
	revision := func(cmd *cobra.Command) (int64, error) {
		if c.revision > 0 {
			return c.revision, nil
		}
		var current environmentCatalog
		err := c.get(cmd.Context(), "environment", &current)
		return current.Revision, err
	}
	entryPath := func(name string) string {
		return "environment/" + kind + "/" + url.PathEscape(scope) + "/" + url.PathEscape(name)
	}
	root.AddCommand(sub("list", "List entries and the catalog revision", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		var current environmentCatalog
		if err := c.get(cmd.Context(), "environment", &current); err != nil {
			return err
		}
		items := make([]json.RawMessage, 0, len(current.Items))
		for _, entry := range current.Items {
			var metadata struct {
				Kind  string `json:"kind"`
				Scope string `json:"scope"`
			}
			if err := json.Unmarshal(entry, &metadata); err != nil {
				return err
			}
			if metadata.Kind == kind && (!cmd.Flags().Changed("scope") || metadata.Scope == scope || scope == "shared" && metadata.Scope == environmentScopeGlobal) {
				items = append(items, entry)
			}
		}
		current.Items = items
		return c.print(cmd, current)
	}))
	setArgs := cobra.ExactArgs(2)
	setUsage := "set NAME VALUE"
	if kind == environmentKindSecret {
		setArgs = cobra.ExactArgs(1)
		setUsage = "set NAME"
	}
	var hosts, parts []string
	var plain bool
	set := sub(setUsage, "Set or rotate an entry", setArgs, func(cmd *cobra.Command, args []string) error {
		if plain && (cmd.Flags().Changed("host") || cmd.Flags().Changed("replace-in")) {
			return fmt.Errorf("--plain cannot be combined with --host or --replace-in")
		}
		rev, err := revision(cmd)
		if err != nil {
			return err
		}
		if kind != environmentKindSecret {
			return c.mutation(cmd, http.MethodPut, entryPath(args[0]), map[string]string{"value": args[1]}, rev)
		}
		value, err := readEnvironmentSecret(cmd)
		if err != nil {
			return err
		}
		input := secretSetInput{Value: value, PreserveHostBound: !plain}
		if cmd.Flags().Changed("host") {
			domains := append([]string{}, hosts...)
			input.Domains = &domains
		}
		if cmd.Flags().Changed("replace-in") {
			replacements := append([]string{}, parts...)
			input.ReplaceIn = &replacements
		}
		return c.mutation(cmd, http.MethodPut, entryPath(args[0]), input, rev)
	})
	if kind == environmentKindSecret {
		set.Long = "Set or rotate a secret using hidden terminal input or UTF-8 text from standard input. Rotation preserves omitted host-bound settings."
		set.Flags().StringSliceVar(&hosts, "host", nil, "HTTPS destination for host-bound delivery (repeatable)")
		set.Flags().StringSliceVar(&parts, "replace-in", nil, "Replacement parts: url, headers, body (empty selects all parts)")
		set.Flags().BoolVar(&plain, "plain", false, "Use ordinary Guest delivery and clear host-bound settings")
		root.AddCommand(c.hostBoundTrustCommands())
	}
	root.AddCommand(set,
		sub("remove NAME", "Remove an entry", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			rev, err := revision(cmd)
			if err != nil {
				return err
			}
			return c.mutation(cmd, http.MethodDelete, entryPath(args[0]), struct{}{}, rev)
		}),
		sub("move NAME TARGET_SCOPE", "Move an entry and its current machine bindings", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			rev, err := revision(cmd)
			if err != nil {
				return err
			}
			return c.mutation(cmd, http.MethodPost, entryPath(args[0])+"/move", map[string]string{"scope": args[1]}, rev)
		}),
		sub("machine MACHINE", "Show a machine's effective configuration and revisions", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			m, err := c.machine(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return c.show(cmd, "machines/"+url.PathEscape(m.ID)+"/environment")
		}),
		sub("bind MACHINE VARIABLE NAME", "Bind a catalog entry to a machine variable", cobra.ExactArgs(3), func(cmd *cobra.Command, args []string) error {
			return c.changeMachineEnvironment(cmd, args[0], args[1], &environmentReference{Kind: kind, Name: args[2], Scope: scope})
		}),
		sub("unbind MACHINE VARIABLE", "Remove an explicit machine binding", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			return c.changeMachineEnvironment(cmd, args[0], args[1], nil)
		}),
	)
	return root
}

func (c *client) changeMachineEnvironment(cmd *cobra.Command, name, key string, ref *environmentReference) error {
	m, err := c.machine(cmd.Context(), name)
	if err != nil {
		return err
	}
	path := "machines/" + url.PathEscape(m.ID) + "/environment"
	var current struct {
		Revision struct {
			Machine int64 `json:"machine"`
		} `json:"revision"`
		Configuration struct {
			Env      map[string]string               `json:"env"`
			Bindings map[string]environmentReference `json:"bindings"`
		} `json:"configuration"`
	}
	if err := c.get(cmd.Context(), path, &current); err != nil {
		return err
	}
	input := struct {
		Env      map[string]string               `json:"env,omitempty"`
		Bindings map[string]environmentReference `json:"bindings,omitempty"`
	}{current.Configuration.Env, current.Configuration.Bindings}
	if ref == nil {
		delete(input.Bindings, key)
	} else {
		if input.Bindings == nil {
			input.Bindings = map[string]environmentReference{}
		}
		input.Bindings[key] = *ref
	}
	return c.mutation(cmd, http.MethodPut, path, input, current.Revision.Machine)
}

func readEnvironmentSecret(cmd *cobra.Command) (string, error) {
	in := cmd.InOrStdin()
	var raw []byte
	var err error
	if terminal, ok := in.(*os.File); ok && term.IsTerminal(int(terminal.Fd())) {
		_, _ = fmt.Fprint(cmd.ErrOrStderr(), "Secret value: ")
		raw, err = term.ReadPassword(int(terminal.Fd()))
		_, _ = fmt.Fprintln(cmd.ErrOrStderr())
	} else {
		raw, err = io.ReadAll(io.LimitReader(in, environmentValueLimit+1))
	}
	defer clear(raw)
	if err != nil {
		return "", err
	}
	if len(raw) > environmentValueLimit {
		return "", fmt.Errorf("secret values may contain at most %d bytes", environmentValueLimit)
	}
	if !utf8.Valid(raw) {
		return "", fmt.Errorf("secret value must be valid UTF-8")
	}
	return string(raw), nil
}
