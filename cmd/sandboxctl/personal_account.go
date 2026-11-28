package main

import (
	"errors"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

func (c *client) personalAccountCommand() *cobra.Command {
	group := &cobra.Command{Use: "account", Short: "Read your personal account and manage its device SSH key"}
	group.AddCommand(
		sub("get", "Show the authenticated personal account", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
			return c.show(cmd, "account")
		}),
		sub("config", "Show current template and placement configuration", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
			return c.show(cmd, "account/config")
		}),
		sub("ssh-key", "Show the public key linked to this authenticated device", cobra.NoArgs, func(cmd *cobra.Command, _ []string) error {
			return c.show(cmd, "account/ssh-key")
		}),
		sub("link-ssh-key PUBLIC_KEY_FILE", "Link a public key to this authenticated device (use - to read stdin)", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			reader := cmd.InOrStdin()
			if args[0] != "-" {
				file, err := os.Open(args[0])
				if err != nil {
					return err
				}
				defer file.Close()
				reader = file
			}
			const maxKeyBytes = 16 << 10
			key, err := io.ReadAll(io.LimitReader(reader, maxKeyBytes+1))
			if err != nil {
				return err
			}
			publicKey := strings.TrimSpace(string(key))
			if len(key) > maxKeyBytes || publicKey == "" || strings.ContainsAny(publicKey, "\r\n") || strings.Contains(publicKey, "PRIVATE KEY") {
				return errors.New("expected one OpenSSH public key")
			}
			return c.mutation(cmd, http.MethodPut, "account/ssh-key", map[string]string{"public_key": publicKey}, 0)
		}),
	)
	return group
}
