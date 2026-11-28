package main

import (
	"encoding/json"
	"errors"

	"sandbox-platform/internal/deploy"

	"github.com/spf13/cobra"
)

type deployObserverFactory func(observationsPath, localTarget string) (deploy.Observer, error)

func deployCommand(newObserver deployObserverFactory) *cobra.Command {
	var configPath, observationsPath, localTarget string
	var targets, roles []string
	root := &cobra.Command{Use: "deploy", Short: "Inspect and manage deployment releases"}
	root.PersistentFlags().StringVar(&configPath, "config", "", "Managed deployment YAML file (required)")
	root.PersistentFlags().StringSliceVar(&targets, "target", nil, "Select target IDs")
	root.PersistentFlags().StringSliceVar(&roles, "role", nil, "Select roles: control, worker, proxy")
	root.PersistentFlags().StringVar(&observationsPath, "observations", "", "Read a recorded inventory observations JSON file")
	root.PersistentFlags().StringVar(&localTarget, "local-target", "", "Inspect only the named VM using this machine's local files")
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return deployInputError(err) })

	for _, entry := range []struct {
		command, description string
	}{
		{"inventory", "Read selected role and installation evidence"},
		{"plan", "Build a read-only deployment plan for selected roles"},
		{"status", "Read the current installation and unit state"},
	} {
		root.AddCommand(&cobra.Command{
			Use:   entry.command,
			Short: entry.description,
			Args: func(cmd *cobra.Command, args []string) error {
				if err := cobra.NoArgs(cmd, args); err != nil {
					return deployInputError(err)
				}
				return nil
			},
			RunE: func(cmd *cobra.Command, _ []string) error {
				if configPath == "" {
					return deployInputError(errors.New("--config is required"))
				}
				if cmd.Flags().Changed("observations") && cmd.Flags().Changed("local-target") {
					return deployInputError(errors.New("--observations and --local-target are mutually exclusive"))
				}
				config, err := deploy.Load(configPath)
				if err != nil {
					return deployInputError(err)
				}
				var observer deploy.Observer
				if cmd.Flags().Changed("observations") || cmd.Flags().Changed("local-target") {
					if observationsPath == "" && localTarget == "" {
						return deployInputError(errors.New("the observation source must not be empty"))
					}
					if localTarget != "" {
						if err := validateDeploymentLocalTarget(config, localTarget); err != nil {
							return deployInputError(err)
						}
					}
					if newObserver == nil {
						return errors.New("deployment observation source is unavailable")
					}
					observer, err = newObserver(observationsPath, localTarget)
					if err != nil {
						return deployInputError(err)
					}
				}
				selection := deploy.Selection{TargetIDs: targets, Roles: make([]deploy.Role, 0, len(roles))}
				for _, role := range roles {
					selection.Roles = append(selection.Roles, deploy.Role(role))
				}
				return runDeployRead(cmd, entry.command, config, selection, observer)
			},
		})
	}
	registerDeployApply(root, &configPath, &observationsPath, &localTarget)
	return root
}

func validateDeploymentLocalTarget(config deploy.Config, id string) error {
	for _, target := range config.Targets {
		if id == target.ID {
			return nil
		}
	}
	return errors.New("--local-target must identify a configured target")
}

func runDeployRead(cmd *cobra.Command, command string, config deploy.Config, selection deploy.Selection, observer deploy.Observer) error {
	out := json.NewEncoder(cmd.OutOrStdout())
	if compact, _ := cmd.Flags().GetBool("json"); !compact {
		out.SetIndent("", "  ")
	}
	if command == "inventory" {
		inventory, err := deploy.BuildInventory(cmd.Context(), config, selection, observer)
		if err != nil {
			return deployError(err)
		}
		if err := out.Encode(inventory); err != nil {
			return err
		}
		if !inventory.Complete {
			return exitStatus(3)
		}
		return nil
	}
	if command == "status" {
		status, err := deploy.BuildStatus(cmd.Context(), config, selection, observer)
		if err != nil {
			return deployError(err)
		}
		if err := out.Encode(status); err != nil {
			return err
		}
		if !status.Ready {
			return exitStatus(3)
		}
		return nil
	}
	plan, err := deploy.BuildPlan(cmd.Context(), config, selection, observer)
	if err != nil {
		return deployError(err)
	}
	if err := out.Encode(plan); err != nil {
		return err
	}
	if !plan.Executable {
		return exitStatus(4)
	}
	return nil
}

func deployError(err error) error {
	var input deploy.InputError
	if errors.As(err, &input) {
		return deployInputError(err)
	}
	return err
}

func deployInputError(err error) error {
	return &apiError{ExitCode: 2, Detail: apiErrorDetail{Code: "DEPLOY_INPUT", Message: err.Error()}}
}
