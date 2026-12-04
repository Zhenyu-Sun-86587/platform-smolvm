package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
)

const guestSelfDeletePath = "guest/self-delete"

func (c *client) guestDeleteSelfCommand() *cobra.Command {
	var confirm bool
	cmd := sub("delete-self MACHINE_NAME", "Delete this running Guest and return the accepted operation", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if !confirm {
			return errors.New("guest delete-self requires --yes")
		}
		var identity struct {
			MachineID string `json:"machine_id"`
		}
		if err := c.get(cmd.Context(), "guest/identity", &identity); err != nil {
			return err
		}
		if !validResourceID(identity.MachineID) {
			return errors.New("Guest relay did not return a valid attested machine ID")
		}
		headers, err := c.intent(cmd.Context(), 0)
		if err != nil {
			return err
		}
		headers.Del("If-Match")
		if err := c.printSelfDeleteIntent(cmd, identity.MachineID, headers); err != nil {
			return err
		}
		headers.Set("Content-Type", "application/json")
		headers.Set("X-Guest-Target-Machine", identity.MachineID)
		request, err := json.Marshal(struct {
			Confirm string `json:"confirm"`
		}{args[0]})
		if err != nil {
			return err
		}
		response, err := c.request(cmd.Context(), http.MethodPost, guestSelfDeletePath, bytes.NewReader(request), headers)
		if err != nil {
			return c.mutationError(cmd, http.MethodPost, guestSelfDeletePath, headers, 0, err)
		}
		defer response.Body.Close()
		var raw json.RawMessage
		var accepted operation
		decodeErr := json.NewDecoder(response.Body).Decode(&raw)
		if decodeErr == nil {
			decodeErr = json.Unmarshal(raw, &accepted)
		}
		locationID, hasLocation := strings.CutPrefix(response.Header.Get("Location"), "/v1/operations/")
		if decodeErr != nil || response.StatusCode != http.StatusAccepted || accepted.MachineID != identity.MachineID ||
			!validResourceID(accepted.ID) || accepted.Kind != "delete" || accepted.State == "" ||
			!hasLocation || locationID != accepted.ID {
			if decodeErr == nil {
				decodeErr = errors.New("Guest relay returned an invalid self-delete receipt")
			}
			failure := c.mutationError(cmd, http.MethodPost, guestSelfDeletePath, headers, 0, decodeErr)
			var apiFailure *apiError
			if hasLocation && validResourceID(locationID) && errors.As(failure, &apiFailure) {
				apiFailure.Detail.OperationID = locationID
				apiFailure.Detail.Retry = "poll_operation"
			}
			return failure
		}
		return c.printOperation(cmd, cmd.OutOrStdout(), raw, accepted, nil)
	})
	cmd.Flags().BoolVar(&confirm, "yes", false, "Confirm deletion of the currently attested Guest")
	return cmd
}

func (c *client) printSelfDeleteIntent(cmd *cobra.Command, machineID string, headers http.Header) error {
	if c.jsonOutput {
		return json.NewEncoder(cmd.ErrOrStderr()).Encode(struct {
			MachineID      string `json:"machine_id"`
			ControlEpoch   string `json:"control_epoch"`
			IdempotencyKey string `json:"idempotency_key"`
		}{machineID, headers.Get("If-Control-Epoch"), headers.Get("Idempotency-Key")})
	}
	_, err := fmt.Fprintf(cmd.ErrOrStderr(), "Recover from management with sandboxctl operations guest-self-delete using machine %q, --control-epoch %q and --idempotency-key %q\n",
		machineID, headers.Get("If-Control-Epoch"), headers.Get("Idempotency-Key"))
	return err
}

func (c *client) guestSelfDeleteOperationCommand() *cobra.Command {
	var resume bool
	command := sub("guest-self-delete MACHINE", "Find the original Guest self-delete operation from management", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if c.epoch == "" || c.key == "" {
			return errors.New("provide the original --control-epoch and --idempotency-key")
		}
		if !validResourceID(args[0]) {
			return errors.New("invalid machine ID")
		}
		headers := make(http.Header)
		headers.Set("If-Control-Epoch", c.epoch)
		headers.Set("Idempotency-Key", c.key)
		path := res("machines", args[0]) + "/guest-self-delete-operation"
		method := http.MethodGet
		if resume {
			method = http.MethodPost
		}
		response, err := c.request(cmd.Context(), method, path, nil, headers)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		var raw json.RawMessage
		if err := json.NewDecoder(response.Body).Decode(&raw); err != nil {
			return err
		}
		return c.printOperationReceipt(cmd, raw, nil)
	})
	command.Flags().BoolVar(&resume, "resume", false, "Recover the receipt and allow the original deletion to proceed")
	return command
}
