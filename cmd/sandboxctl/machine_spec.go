package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"sandbox-platform/internal/machinespec"
)

type machineSpecExpectation struct {
	Revision *int64 `json:"expected_revision,omitempty"`
	Hash     string `json:"expected_hash,omitempty"`
}

func (c *client) machineSpecExpectation(cmd *cobra.Command, hash string, required bool) (machineSpecExpectation, error) {
	guard := machineSpecExpectation{Hash: hash}
	if cmd.Flags().Changed("revision") {
		if c.revision < 0 {
			return guard, errors.New("--revision must be nonnegative")
		}
		guard.Revision = &c.revision
	}
	if required && guard.Revision == nil && guard.Hash == "" {
		return guard, errors.New("supply --revision or --expected-hash from the Spec you reviewed")
	}
	return guard, nil
}

func readMachineSpecYAML(cmd *cobra.Command, name string, patch bool) (json.RawMessage, error) {
	source := cmd.InOrStdin()
	if name != "-" {
		file, err := os.Open(name)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		source = file
	}
	raw, err := machinespec.DecodeYAML(source)
	if err != nil {
		return nil, err
	}
	if patch {
		err = machinespec.ValidatePatch(raw)
	} else {
		_, err = machinespec.Decode(raw)
	}
	return raw, err
}

func (c *client) machineSpecCommand() *cobra.Command {
	group := &cobra.Command{Use: "spec", Short: "Validate, create, plan, and apply machine Specs"}
	var validatePatch bool
	validate := sub("validate FILE", "Validate a Spec YAML file locally", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if _, err := readMachineSpecYAML(cmd, args[0], validatePatch); err != nil {
			return err
		}
		if c.jsonOutput {
			return c.print(cmd, map[string]bool{"valid": true})
		}
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "Spec YAML is valid")
		return err
	})
	validate.Flags().BoolVar(&validatePatch, "patch", false, "Validate a merge patch")
	validate.Long = "Validate a Spec YAML file locally. Use - to read standard input."

	var start, coldStart, autoPlacement bool
	var worker, bootMode, runtimeInstance, networkID, networkMode string
	var ownerPrincipal, visibility string
	create := sub("create NAME FILE", "Create a machine from a full Spec YAML file", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		raw, err := readMachineSpecYAML(cmd, args[1], false)
		if err != nil {
			return err
		}
		machine := map[string]any{"name": args[0], "spec": raw, "start": start}
		if ownerPrincipal != "" {
			machine["owner_principal_id"] = ownerPrincipal
		}
		if visibility != "" {
			machine["visibility"] = visibility
		}
		if coldStart {
			machine["cold_start"] = true
		}
		if worker != "" {
			machine["placement"] = map[string]string{"mode": "pinned", "worker_id": worker}
		} else if autoPlacement {
			machine["placement"] = map[string]string{"mode": "auto"}
		}
		if bootMode != "" {
			machine["boot_mode"] = bootMode
		}
		if runtimeInstance != "" {
			machine["runtime_instance_id"] = runtimeInstance
		}
		if networkID != "" || networkMode != "" {
			machine["network"] = struct {
				ID   string `json:"network_id,omitempty"`
				Mode string `json:"mode,omitempty"`
			}{networkID, networkMode}
		}
		return c.mutation(cmd, http.MethodPost, "machines", machine, 0)
	})
	create.Flags().StringVar(&ownerPrincipal, "owner", "", "Organization member principal ID for a delegated create")
	create.Flags().StringVar(&visibility, "visibility", "", "Machine visibility (private or shared)")
	create.Flags().BoolVar(&start, "start", true, "Start the machine after creation")
	create.Flags().BoolVar(&coldStart, "cold-start", false, "Boot a fresh System guest even if a template pool is ready")
	create.Flags().StringVar(&bootMode, "boot-mode", "", "Template boot mode (oci or system)")
	create.Flags().StringVar(&worker, "worker", "", "Pin a System machine to an enrolled Worker")
	create.Flags().BoolVar(&autoPlacement, "auto-placement", false, "Select an eligible Worker for a System machine")
	create.Flags().StringVar(&runtimeInstance, "runtime-instance", "", "Registered Serve instance")
	create.Flags().StringVar(&networkID, "network", "", "Registered Worker private network for System templates")
	create.Flags().StringVar(&networkMode, "network-mode", "", "System network mode (native or fixed_internal)")
	create.MarkFlagsMutuallyExclusive("worker", "auto-placement")
	create.Long = "Create a machine from a full Spec YAML file. Use - to read standard input."

	show := sub("show MACHINE", "Show creation, current, and observed Spec state", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		return c.showMachine(cmd, args[0], "/spec")
	})
	var view string
	export := sub("export MACHINE", "Write redacted Spec YAML to standard output", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		if view != "current" && view != "created" {
			return errors.New("--view must be current or created")
		}
		path, err := c.machinePath(cmd.Context(), args[0], "/spec/yaml")
		if err != nil {
			return err
		}
		response, err := c.request(cmd.Context(), http.MethodGet, path+"?"+url.Values{"view": {view}}.Encode(), nil, nil)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		_, err = io.Copy(cmd.OutOrStdout(), response.Body)
		return err
	})
	export.Flags().StringVar(&view, "view", "current", "Spec view (current or created)")

	change := func(use, short string, dryRun bool) *cobra.Command {
		var hash string
		cmd := sub(use, short, cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			raw, err := readMachineSpecYAML(cmd, args[1], true)
			if err != nil {
				return err
			}
			guard, err := c.machineSpecExpectation(cmd, hash, !dryRun)
			if err != nil {
				return err
			}
			id, err := c.resolveMachineID(cmd.Context(), args[0], guard.Revision != nil || guard.Hash != "")
			if err != nil {
				return err
			}
			path := res("machines", id) + "/spec"
			request := struct {
				machineSpecExpectation
				Patch json.RawMessage `json:"patch"`
			}{guard, raw}
			if dryRun {
				return c.postMachineSpecPlan(cmd, path+"/plan", request)
			}
			return c.mutation(cmd, http.MethodPatch, path, request, 0)
		})
		cmd.Long = short + ". Use - to read standard input."
		cmd.Flags().StringVar(&hash, "expected-hash", "", "Hash of the Spec you reviewed")
		return cmd
	}
	plan := change("plan MACHINE FILE", "Preview changes without applying the YAML merge patch", true)
	apply := change("apply MACHINE FILE", "Apply a YAML merge patch with a revision or hash guard", false)
	apply.Aliases = []string{"import"}
	retry := sub("retry-package MACHINE INDEX", "Retry a failed bootstrap package command by index", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
		index, err := strconv.Atoi(args[1])
		if err != nil || index < 0 {
			return errors.New("package index must be a nonnegative integer")
		}
		path, err := c.machinePath(cmd.Context(), args[0], "/spec/packages/retry")
		if err != nil {
			return err
		}
		return c.mutation(cmd, http.MethodPost, path, map[string]int{"index": index}, 0)
	})
	group.AddCommand(validate, create, show, export, plan, apply, retry)
	return group
}

func (c *client) postMachineSpecPlan(cmd *cobra.Command, path string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	response, err := c.request(cmd.Context(), http.MethodPost, path, bytes.NewReader(raw), http.Header{"Content-Type": {"application/json"}})
	if err != nil {
		return err
	}
	defer response.Body.Close()
	var plan json.RawMessage
	if err := json.NewDecoder(response.Body).Decode(&plan); err != nil {
		return err
	}
	return c.print(cmd, plan)
}

func (c *client) machineLabelsCommand() *cobra.Command {
	group := &cobra.Command{Use: "labels", Short: "Read, update, and search machine labels"}
	show := sub("show MACHINE", "Show machine labels and their current Spec revision", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		return c.showMachine(cmd, args[0], "/labels")
	})

	var cursor string
	var limit int
	list := sub("list [KEY[=VALUE]...]", "List machines matching every label selector", cobra.ArbitraryArgs, func(cmd *cobra.Command, args []string) error {
		if _, err := machinespec.ParseLabelSelectors(args); err != nil {
			return err
		}
		return c.show(cmd, machineLabelListPath(args, limit, cursor))
	})
	list.ValidArgsFunction = c.completeMachineLabelSelector
	list.Flags().StringVar(&cursor, "cursor", "", "Cursor from the preceding page")
	list.Flags().IntVar(&limit, "limit", 100, "Maximum items in this page")

	change := func(use, short, field string, args cobra.PositionalArgs) *cobra.Command {
		var hash string
		cmd := sub(use, short, args, func(cmd *cobra.Command, args []string) error {
			guard, err := c.machineSpecExpectation(cmd, hash, true)
			if err != nil {
				return err
			}
			var values any = args[1:]
			if field != "remove" {
				values, err = machineLabelPairs(args[1:])
				if err != nil {
					return err
				}
			}
			id, err := c.resolveMachineID(cmd.Context(), args[0], true)
			if err != nil {
				return err
			}
			request := map[string]any{field: values}
			if guard.Revision != nil {
				request["expected_revision"] = *guard.Revision
			}
			if guard.Hash != "" {
				request["expected_hash"] = guard.Hash
			}
			return c.mutation(cmd, http.MethodPatch, res("machines", id)+"/labels", request, 0)
		})
		cmd.Flags().StringVar(&hash, "expected-hash", "", "Hash of the Spec you reviewed")
		return cmd
	}
	group.AddCommand(show, list,
		change("set MACHINE KEY=VALUE...", "Add or update machine labels", "set", cobra.MinimumNArgs(2)),
		change("remove MACHINE KEY...", "Remove machine labels", "remove", cobra.MinimumNArgs(2)),
		change("replace MACHINE [KEY=VALUE...]", "Replace all machine labels", "replace_all", cobra.MinimumNArgs(1)))
	return group
}

func machineLabelPairs(args []string) (map[string]string, error) {
	values := make(map[string]string, len(args))
	for _, arg := range args {
		key, value, ok := strings.Cut(arg, "=")
		if !ok || key == "" {
			return nil, errors.New("labels must use KEY=VALUE")
		}
		if _, exists := values[key]; exists {
			return nil, fmt.Errorf("label %q occurs more than once", key)
		}
		values[key] = value
	}
	return values, nil
}

func machineLabelListPath(selectors []string, limit int, cursor string) string {
	query := url.Values{"label": selectors, "limit": {strconv.Itoa(limit)}, "cursor": {cursor}}
	return "machines?" + query.Encode()
}

func (c *client) completeMachineLabelSelector(cmd *cobra.Command, previous []string, prefix string) ([]string, cobra.ShellCompDirective) {
	directive := cobra.ShellCompDirectiveNoFileComp
	if len(previous) >= 64 {
		return nil, directive
	}
	if _, err := machinespec.ParseLabelSelectors(previous); err != nil {
		return nil, directive
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 350*time.Millisecond)
	defer cancel()

	var page struct {
		Items []struct {
			Labels map[string]string `json:"labels"`
		} `json:"items"`
	}
	if err := c.get(ctx, machineLabelListPath(previous, 100, ""), &page); err != nil {
		return nil, directive
	}
	_, _, valuePrefix := strings.Cut(prefix, "=")
	unique := map[string]struct{}{}
	for _, row := range page.Items {
		for key, value := range row.Labels {
			candidate := key
			if valuePrefix {
				candidate += "=" + value
			}
			if strings.ContainsAny(candidate, "\x00\t\r\n") || !strings.HasPrefix(candidate, prefix) || slices.Contains(previous, candidate) {
				continue
			}
			unique[candidate] = struct{}{}
		}
	}
	matches := make([]string, 0, len(unique))
	for candidate := range unique {
		matches = append(matches, candidate)
	}
	slices.Sort(matches)
	return matches, directive
}
