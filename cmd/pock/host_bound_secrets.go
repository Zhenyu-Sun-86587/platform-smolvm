package main

import (
	"errors"
	"net/http"

	"github.com/spf13/cobra"
)

type secretSetInput struct {
	Value             string    `json:"value"`
	Domains           *[]string `json:"domains,omitempty"`
	ReplaceIn         *[]string `json:"replace_in,omitempty"`
	PreserveHostBound bool      `json:"preserve_host_bound,omitempty"`
}

func (c *client) hostBoundTrustCommands() *cobra.Command {
	root := &cobra.Command{Use: "host-bound-trust", Short: "Show or enable destination-scoped TLS trust"}
	path := func(cmd *cobra.Command, ref string) (string, error) {
		id, err := c.machineID(cmd.Context(), ref)
		return res("machines", id) + "/environment/host-bound-trust", err
	}
	root.AddCommand(sub("show MACHINE", "Show trust for the current Guest execution", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		endpoint, err := path(cmd, args[0])
		if err != nil {
			return err
		}
		return c.show(cmd, endpoint)
	}))
	var execution int64
	install := sub("install MACHINE", "Install the destination-scoped CA in the current running Guest", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		endpoint, err := path(cmd, args[0])
		if err != nil {
			return err
		}
		revision, expectedExecution := c.revision, execution
		if c.epoch != "" && (revision < 1 || expectedExecution < 1) {
			return errors.New("provide the original --revision and --execution-epoch to replay trust installation")
		}
		if revision < 1 || expectedExecution < 1 {
			var current struct {
				Status          string `json:"status"`
				ReasonCode      string `json:"reason_code"`
				MachineRevision int64  `json:"machine_revision"`
				ExecutionEpoch  int64  `json:"execution_epoch"`
			}
			if err := c.get(cmd.Context(), endpoint, &current); err != nil {
				return err
			}
			if current.Status != "trust_required" && current.Status != "installed" {
				if current.ReasonCode != "" {
					return errors.New(current.ReasonCode)
				}
				return errors.New("host-bound trust installation requires a configured secret and a running Guest")
			}
			if revision < 1 {
				revision = current.MachineRevision
			}
			if expectedExecution < 1 {
				expectedExecution = current.ExecutionEpoch
			}
		}
		return c.mutation(cmd, http.MethodPost, endpoint, struct {
			InstallCA      bool  `json:"install_ca"`
			ExecutionEpoch int64 `json:"expected_execution_epoch"`
		}{true, expectedExecution}, revision)
	})
	install.Flags().Int64Var(&execution, "execution-epoch", 0, "Expected Guest execution epoch")
	root.AddCommand(install)
	return root
}
