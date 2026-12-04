package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/spf13/cobra"
)

const (
	guestBridgePath        = "guest/local-bridge"
	guestBridgeAction      = "local_bridge.read"
	guestBridgeGrantHeader = "X-Guest-Bridge-Grant"
	guestBridgeProofHeader = "X-Sandbox-Bridge-Source-Proof"
	guestBridgeProofEnv    = "SANDBOX_GUEST_BRIDGE_SOURCE_PROOF"
)

func (c *client) guestBridgeCommand() *cobra.Command {
	group := &cobra.Command{Use: "local", Short: "Read files and PNGs shared by an approved device"}
	clipboard := &cobra.Command{Use: "clipboard", Short: "Read a device's shared clipboard PNG"}
	clipboard.AddCommand(c.bridgeReadCommandAt(guestBridgePath, bridgeClipboardPNG))
	var grant string
	receipt := sub("receipt REQUEST", "Look up the original local bridge receipt", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if !bridgeRequestID.MatchString(args[0]) || grant != "" && !validResourceID(grant) {
			return errors.New("invalid bridge request or grant ID")
		}
		var result map[string]any
		path := guestBridgePath + "/requests/" + args[0] + "/receipt"
		ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
		defer cancel()
		response, err := c.request(ctx, http.MethodGet, path, nil, http.Header{guestBridgeGrantHeader: {grant}})
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if err := json.NewDecoder(io.LimitReader(response.Body, 8<<10)).Decode(&result); err != nil {
			return err
		}
		if result["request_id"] != args[0] {
			return errors.New("invalid Platform local bridge receipt")
		}
		return c.print(cmd, result)
	})
	receipt.Flags().StringVar(&grant, "grant", "", "Renew the grant recorded in the original receipt")
	group.AddCommand(c.bridgeDevicesCommand(guestBridgePath), c.bridgeReadCommandAt(guestBridgePath, bridgeFileList),
		c.bridgeReadCommandAt(guestBridgePath, bridgeFileRead), c.guestBrowserCommand(), clipboard, receipt)
	return group
}

func reportGuestBridgeReceipt(cmd *cobra.Command, request, grant string) {
	if grant == "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "Bridge request %s\n", request)
		return
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "Bridge receipt %s --grant %s\n", request, grant)
}
