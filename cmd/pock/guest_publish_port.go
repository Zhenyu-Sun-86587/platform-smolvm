package main

import (
	"net/http"
	"strconv"

	"github.com/spf13/cobra"
)

func (c *client) guestPublishPortCommand() *cobra.Command {
	var protocols []string
	cmd := sub("publish-port PORT", "Publish a program port on this Guest", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		port, err := parseIngressPort(args[0])
		if err != nil {
			return err
		}
		path := "guest/ingress/raw/" + strconv.Itoa(int(port))
		return c.mutation(cmd, http.MethodPut, path, map[string][]string{"protocols": protocols}, 0)
	})
	cmd.Flags().StringSliceVar(&protocols, "protocol", []string{"tcp"}, "Protocols to publish (tcp, udp, or tcp,udp)")
	return cmd
}
