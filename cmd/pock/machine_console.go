package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/spf13/cobra"

	rt "sandbox-platform/internal/runtime"
)

func (c *client) machineConsole() *cobra.Command {
	var follow bool
	command := sub("console MACHINE", "Read or follow the machine boot console", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		id, err := c.resolveMachineID(cmd.Context(), args[0], false)
		if err != nil {
			return err
		}
		path := res("machines", id) + "/console"
		output := func(page rt.ConsolePage) error {
			if c.jsonOutput {
				return c.print(cmd, page)
			}
			_, err := cmd.OutOrStdout().Write(page.Data)
			return err
		}
		if follow {
			res, err := c.request(cmd.Context(), http.MethodGet, path+"?follow=true", nil, nil)
			if err != nil {
				return err
			}
			defer res.Body.Close()
			stream := json.NewDecoder(res.Body)
			for {
				var page rt.ConsolePage
				if err := stream.Decode(&page); err != nil {
					if err == io.EOF {
						return nil
					}
					return err
				}
				if err := output(page); err != nil {
					return err
				}
			}
		}
		q := make(url.Values)
		for {
			var page rt.ConsolePage
			if err := c.get(cmd.Context(), path+"?"+q.Encode(), &page); err != nil {
				return err
			}
			if err := output(page); err != nil || !page.More {
				return err
			}
			q.Set("incarnation", page.Incarnation)
			q.Set("after", strconv.FormatUint(page.Next, 10))
		}
	})
	command.Flags().BoolVarP(&follow, "follow", "f", false, "Follow new console output")
	return command
}
