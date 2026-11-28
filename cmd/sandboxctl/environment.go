package main

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"sandbox-platform/internal/environment"
)

// environmentCommands is called from the root command registry.
func (c *client) environmentCommands() []*cobra.Command {
	return []*cobra.Command{
		c.environmentCommand("env", environment.Env, "Manage environment variables and machine bindings"),
		c.environmentCommand("secrets", environment.Secret, "Manage sealed environment secrets and machine bindings"),
	}
}

func (c *client) environmentCommand(use, kind, summary string) *cobra.Command {
	root := &cobra.Command{Use: use, Short: summary}
	var scope string
	root.PersistentFlags().StringVar(&scope, "scope", environment.Global, "Catalog scope (global or unattached)")
	revision := func(cmd *cobra.Command) (int64, error) {
		if c.revision > 0 {
			return c.revision, nil
		}
		var current environment.Catalog
		err := c.get(cmd.Context(), "environment", &current)
		return current.Revision, err
	}
	entryPath := func(name string) string {
		return "environment/" + kind + "/" + url.PathEscape(scope) + "/" + url.PathEscape(name)
	}
	root.AddCommand(sub("list", "List entries and the catalog revision", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
		var current environment.Catalog
		if err := c.get(cmd.Context(), "environment", &current); err != nil {
			return err
		}
		items := make([]environment.Entry, 0, len(current.Items))
		for _, entry := range current.Items {
			if entry.Kind == kind && (!cmd.Flags().Changed("scope") || entry.Scope == scope) {
				items = append(items, entry)
			}
		}
		current.Items = items
		return c.print(cmd, current)
	}))
	setArgs := cobra.ExactArgs(2)
	setUsage := "set NAME VALUE"
	if kind == environment.Secret {
		setArgs = cobra.ExactArgs(1)
		setUsage = "set NAME"
	}
	set := sub(setUsage, "Set or rotate an entry", setArgs, func(cmd *cobra.Command, args []string) error {
		rev, err := revision(cmd)
		if err != nil {
			return err
		}
		var value string
		if kind == environment.Secret {
			value, err = readEnvironmentSecret(cmd)
			if err != nil {
				return err
			}
		} else {
			value = args[1]
		}
		return c.mutation(cmd, http.MethodPut, entryPath(args[0]), map[string]string{"value": value}, rev)
	})
	if kind == environment.Secret {
		set.Long = "Set or rotate a secret using hidden terminal input or UTF-8 text from standard input."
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
			return c.changeMachineEnvironment(cmd, args[0], args[1], &environment.Reference{Kind: kind, Name: args[2], Scope: scope})
		}),
		sub("unbind MACHINE VARIABLE", "Remove an explicit machine binding", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			return c.changeMachineEnvironment(cmd, args[0], args[1], nil)
		}),
	)
	return root
}

func (c *client) changeMachineEnvironment(cmd *cobra.Command, name, key string, ref *environment.Reference) error {
	m, err := c.machine(cmd.Context(), name)
	if err != nil {
		return err
	}
	path := "machines/" + url.PathEscape(m.ID) + "/environment"
	var current environment.MachineView
	if err := c.get(cmd.Context(), path, &current); err != nil {
		return err
	}
	input := struct {
		Env      map[string]string                `json:"env,omitempty"`
		Bindings map[string]environment.Reference `json:"bindings,omitempty"`
	}{current.Configuration.Env, current.Configuration.Bindings}
	if ref == nil {
		delete(input.Bindings, key)
	} else {
		if input.Bindings == nil {
			input.Bindings = map[string]environment.Reference{}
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
		raw, err = io.ReadAll(io.LimitReader(in, environment.MaxValue+1))
	}
	defer clear(raw)
	if err != nil {
		return "", err
	}
	if len(raw) > environment.MaxValue {
		return "", fmt.Errorf("secret values may contain at most %d bytes", environment.MaxValue)
	}
	if !utf8.Valid(raw) {
		return "", fmt.Errorf("secret value must be valid UTF-8")
	}
	return string(raw), nil
}
