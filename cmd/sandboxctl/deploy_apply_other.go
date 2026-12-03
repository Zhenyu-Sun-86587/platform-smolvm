//go:build !linux || !cgo

package main

import (
	"errors"

	"github.com/spf13/cobra"
)

func registerDeployApply(root *cobra.Command, _, _, _ *string) {
	apply := &cobra.Command{
		Use:   "apply",
		Short: "Apply a reviewed release plan to the declared roles",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return errors.New("managed deployment apply requires the Linux server build of sandboxctl (CGO enabled)")
		},
	}
	apply.Flags().String("plan", "", "Reviewed deployment plan JSON file")
	apply.Flags().String("plan-digest", "", "Exact reviewed plan SHA-256")
	apply.Flags().Bool("resume", false, "Continue an interrupted transaction for the same plan")
	root.AddCommand(apply)
}
