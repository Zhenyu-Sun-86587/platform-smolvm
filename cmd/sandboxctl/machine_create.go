package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	rt "sandbox-platform/internal/runtime"
)

const sizeChoices = "1c0.5g, 1c1g, 2c2g, 4c4g, 4c8g, 8c16g"

var machineSizes = map[string]struct{ cpu, memory int }{
	"1c0.5g": {1, 512}, "1c1g": {1, 1024}, "2c2g": {2, 2048}, "4c4g": {4, 4096}, "4c8g": {4, 8192}, "8c16g": {8, 16384},
}

func suggestedMachineName(key string) string {
	seed := sha256.Sum256([]byte(key))
	adjectives := [...]string{"amber", "brisk", "calm", "coral", "golden", "misty", "quiet", "silver"}
	nouns := [...]string{"aspen", "brook", "cedar", "fjord", "harbor", "meadow", "ridge", "willow"}
	return fmt.Sprintf("%s-%s-%x", adjectives[int(seed[0])%len(adjectives)], nouns[int(seed[1])%len(nouns)], seed[2:5])
}

type machineTemplate struct {
	ID       string `json:"template_id"`
	LegacyID string `json:"id"`
	Version  int    `json:"version"`
	Spec     struct {
		BootMode string `json:"boot_mode"`
	} `json:"spec"`
}

func listAll[T any](ctx context.Context, c *client, path string) ([]T, error) {
	var items []T
	seen := make(map[string]bool)
	for cursor := ""; ; {
		var page resourcePage[T]
		if err := c.get(ctx, path+"?limit=100&cursor="+url.QueryEscape(cursor), &page); err != nil {
			return nil, err
		}
		items = append(items, page.Items...)
		if page.Next == "" {
			return items, nil
		}
		if seen[page.Next] {
			return nil, fmt.Errorf("platform repeated a %s cursor", path)
		}
		cursor = page.Next
		seen[cursor] = true
	}
}

type systemRoute struct {
	localID string
	remote  bool
}

func (c *client) systemRoute(ctx context.Context) (systemRoute, error) {
	profiles, err := listAll[struct {
		ID           string                   `json:"runtime_instance_id"`
		Worker       string                   `json:"worker_id"`
		Capabilities map[string]rt.Capability `json:"capabilities"`
	}](ctx, c, "runtime-profiles")
	var route systemRoute
	for _, profile := range profiles {
		boot := profile.Capabilities[rt.SystemBootCapability]
		if profile.ID == "" || !(boot.Status == "supported" || boot.Supported) {
			continue
		}
		if profile.Worker != "" && profile.Worker != rt.LocalWorkerID {
			route.remote = true
			break
		}
		if route.localID == "" {
			route.localID = profile.ID
		}
	}
	return route, err
}

func (c *client) defaultBootMode(ctx context.Context) (string, error) {
	var settings struct {
		Mode string `json:"default_boot_mode"`
	}
	err := c.get(ctx, "system/settings", &settings)
	var failure *apiError
	if errors.As(err, &failure) && (failure.Status == http.StatusForbidden || failure.Status == http.StatusNotFound) {
		// Control also exposes the preference to non-admin machine creators.
		err = c.get(ctx, "control", &settings)
	}
	if settings.Mode == "" {
		settings.Mode = "oci"
	}
	return settings.Mode, err
}

// Choose the highest version within each boot mode before checking placement.
// A CLI with an explicit template, mode and route can submit directly.
func (c *client) selectMachineTemplate(ctx context.Context, id, mode string, discoverPlacement bool) (machineTemplate, systemRoute, error) {
	var route systemRoute
	var selected, oci machineTemplate
	if mode != "" && mode != "oci" && mode != "system" {
		return selected, route, errors.New("--boot-mode must be system or oci")
	}
	if id != "" && mode != "" {
		selected.ID, selected.Spec.BootMode = id, mode
	} else {
		templates, err := listAll[machineTemplate](ctx, c, "templates")
		if err != nil {
			return selected, route, err
		}
		preferred := mode
		if id == "" && preferred == "" {
			preferred, err = c.defaultBootMode(ctx)
			if err != nil {
				return selected, route, err
			}
		}
		latest := make(map[string]machineTemplate)
		for _, t := range templates {
			if t.ID == "" {
				t.ID = t.LegacyID
			}
			if t.Spec.BootMode == "" {
				t.Spec.BootMode = "oci"
			}
			if t.ID == "" || (id != "" && id != t.ID) || (mode != "" && mode != t.Spec.BootMode) {
				continue
			}
			if previous, ok := latest[t.Spec.BootMode]; !ok || t.Version > previous.Version {
				latest[t.Spec.BootMode] = t
			}
		}
		oci = latest["oci"]
		selected = oci
		if system := latest["system"]; system.ID != "" && (preferred == "system" || oci.ID == "") {
			selected = system
		}
		if selected.ID == "" {
			if id != "" {
				return selected, route, fmt.Errorf("template %q was not found or has an unsupported boot mode", id)
			}
			return selected, route, errors.New("no usable machine template is registered")
		}
	}
	if selected.Spec.BootMode == "system" && (discoverPlacement || id == "") {
		found, err := c.systemRoute(ctx)
		if err != nil {
			return selected, route, err
		}
		if !found.remote && found.localID == "" {
			if oci.ID != "" {
				return oci, route, nil
			}
			return selected, route, errors.New("no registered runtime supports boot.system")
		}
		if discoverPlacement {
			route = found
		}
	}
	return selected, route, nil
}

func (c *client) listMachines() *cobra.Command {
	cmd := c.list("list", "machines", false)
	cmd.Short = "List your machines"
	cmd.Aliases = []string{"ls"}
	return cmd
}

func (c *client) createNamedMachine(cmd *cobra.Command, path string, args []string, body map[string]any, size, state string, connect bool) error {
	var name string
	if len(args) > 0 {
		name = args[0]
	} else {
		// Derive the slug from the mutation key so replaying a lost receipt
		// with its original intent reproduces the same name.
		headers, err := c.intent(cmd.Context(), 0)
		if err != nil {
			return err
		}
		replay := *c
		replay.epoch, replay.key = headers.Get("If-Control-Epoch"), headers.Get("Idempotency-Key")
		name = suggestedMachineName(replay.key)
		c = &replay
	}
	body["name"] = name
	if !c.jsonOutput && !c.noWait {
		fmt.Fprintf(cmd.ErrOrStderr(), "Creating %s…\n", display(name))
	}
	var id string
	err := c.mutationUntil(cmd, http.MethodPost, path, body, 0, "terminal", func(op machineReceipt) error {
		id = cmp.Or(op.MachineID, op.Result.MachineID)
		state = cmp.Or(op.Result.PowerState, state)
		// A restore inherits resources from its snapshot instead of the CLI preset.
		if path == "restores" && validResourceID(id) {
			var restored machineDetails
			if err := c.get(cmd.Context(), res("machines", id), &restored); err == nil && restored.ID == id {
				size, state = restored.size(), cmp.Or(restored.Power, state)
			}
		}
		return printNewMachine(cmd, "Created "+display(name), display(size)+" · "+display(state), id, name)
	})
	if err != nil || !connect {
		return err
	}
	if !safeMachineID.MatchString(id) {
		return errors.New("cannot connect without a confirmed new machine ID")
	}
	return c.connect(cmd, []string{id}, sshOptions{user: "root"})
}

func (c *client) createMachine() *cobra.Command {
	var fromSnapshot, template, bootMode, runtimeInstance, networkID, networkMode, workerID, lifecycleJSON, memoryProfile string
	var size string
	var autoPlacement bool
	var start, coldStart, idle, liveGrowth, connect bool
	var cpu, memory, storage, overlay, idleSeconds int
	create := sub("new [NAME]", "Create a machine from a template or snapshot", cobra.MaximumNArgs(1), func(cmd *cobra.Command, args []string) error {
		if connect && (c.jsonOutput || c.noWait || !start) {
			return errors.New("--connect cannot be combined with --json, --no-wait or --start=false")
		}
		if cmd.Flags().Changed("from-snapshot") {
			key, ref, err := snapshotSelector(fromSnapshot)
			if err != nil {
				return err
			}
			return c.createNamedMachine(cmd, "restores", args, map[string]any{key: ref}, "", "", connect)
		}
		if workerID != "" && autoPlacement {
			return errors.New("--worker and --auto-placement are mutually exclusive")
		}
		preset, ok := machineSizes[size]
		if !ok {
			return fmt.Errorf("unknown --size %q (choose %s)", size, sizeChoices)
		}
		if cmd.Flags().Changed("cpu") {
			preset.cpu = cpu
		}
		if cmd.Flags().Changed("memory-mib") {
			preset.memory = memory
		}
		resources := map[string]int{"cpu_count": preset.cpu, "memory_mib": preset.memory}
		discoverPlacement := !cmd.Flags().Changed("runtime-instance") && !cmd.Flags().Changed("worker") && !cmd.Flags().Changed("auto-placement")
		selected, route, err := c.selectMachineTemplate(cmd.Context(), template, bootMode, discoverPlacement)
		if err != nil {
			return err
		}
		bootMode := selected.Spec.BootMode
		body := map[string]any{
			"template_id": selected.ID, "boot_mode": bootMode, "start": start,
			"resources": resources,
		}
		if coldStart {
			body["cold_start"] = true
		}
		if memoryProfile != "" {
			if bootMode != "system" || (memoryProfile != "native" && (memoryProfile != rt.KernelCowProfile || liveGrowth)) {
				return errors.New("--memory-fork-profile accepts native on System machines or kernel_cow_anon_v1 on fixed-size System memory")
			}
			body["memory_fork_profile"] = memoryProfile
		}
		if liveGrowth {
			body["live_compute_growth"] = true
		}

		if workerID != "" {
			body["placement"] = map[string]string{"mode": "pinned", "worker_id": workerID}
		} else if autoPlacement || route.remote {
			body["placement"] = map[string]string{"mode": "auto"}
		}
		if runtimeInstance != "" {
			body["runtime_instance_id"] = runtimeInstance
		} else if route.localID != "" && !route.remote {
			body["runtime_instance_id"] = route.localID
		}
		if networkID != "" || networkMode != "" {
			network := map[string]string{}
			if networkID != "" {
				network["network_id"] = networkID
			}
			if networkMode != "" {
				network["mode"] = networkMode
			}
			body["network"] = network
		}
		legacyDiskDefaults := bootMode != "system" && !liveGrowth && memoryProfile == "" && !autoPlacement && workerID == ""
		if legacyDiskDefaults || cmd.Flags().Changed("storage-gib") {
			resources["storage_gib"] = storage
		}
		if legacyDiskDefaults || cmd.Flags().Changed("overlay-gib") {
			resources["overlay_gib"] = overlay
		}
		legacyIdle := cmd.Flags().Changed("idle") || cmd.Flags().Changed("idle-seconds")
		if cmd.Flags().Changed("lifecycle-policy") {
			if legacyIdle {
				return errors.New("--lifecycle-policy cannot be combined with --idle or --idle-seconds")
			}
			policy, err := jsonBody(strings.TrimSpace(lifecycleJSON))
			if err != nil {
				return err
			}
			body["lifecycle_policy"] = policy
		}
		if legacyIdle {
			body["idle_policy"] = map[string]any{"enabled": idle, "timeout_seconds": idleSeconds}
		}
		state := "stopped"
		if start {
			state = "running"
		}
		return c.createNamedMachine(cmd, "machines", args, body, computeSize(preset.cpu, preset.memory), state, connect)
	})
	create.Aliases = []string{"create"}
	create.Flags().StringVar(&template, "template", "", "Template ID (defaults to the latest usable template in the preferred boot mode)")
	create.Flags().StringVar(&fromSnapshot, "from-snapshot", "", "Restore a snapshot ID, name or NAME@VERSION to a new machine")
	create.Flags().StringVar(&bootMode, "boot-mode", "", "Template boot mode (oci or system)")
	create.Flags().StringVar(&memoryProfile, "memory-fork-profile", "", "System RAM profile (native or kernel_cow_anon_v1, automatically selected by default)")
	create.Flags().BoolVar(&liveGrowth, "live-compute-growth", false, "Enable live CPU and RAM growth on a compatible System runtime and disable full VM state capture")
	create.Flags().StringVar(&workerID, "worker", "", "Pin a System machine to an enrolled Worker")
	create.Flags().BoolVar(&autoPlacement, "auto-placement", false, "Select an eligible Worker for a System machine")
	create.Flags().StringVar(&runtimeInstance, "runtime-instance", "", "Registered Serve instance")
	create.Flags().StringVar(&networkID, "network", "", "Registered Worker private network for System templates")
	create.Flags().StringVar(&networkMode, "network-mode", "", "System network mode (native or fixed_internal), using the platform default when omitted")
	create.Flags().StringVar(&size, "size", "2c2g", "CPU and memory preset ("+sizeChoices+")")
	create.Flags().IntVar(&cpu, "cpu", 2, "Override the preset vCPU count")
	create.Flags().IntVar(&memory, "memory-mib", 2048, "Override the preset memory in MiB")
	create.Flags().IntVar(&storage, "storage-gib", 20, "Guest disk space in GiB")
	create.Flags().IntVar(&overlay, "overlay-gib", 10, "Overlay size in GiB")
	create.Flags().BoolVarP(&connect, "connect", "c", false, "Open an interactive shell after the machine starts")
	create.Flags().BoolVar(&start, "start", true, "Start the workspace after creating it")
	create.Flags().BoolVar(&coldStart, "cold-boot", false, "Bypass the System template warm pool (automatic by default)")
	create.Flags().BoolVar(&coldStart, "cold-start", false, "Boot a fresh System guest even if a template pool is ready")
	create.Flags().BoolVar(&idle, "idle", true, "Automatically pause on idle")
	create.Flags().IntVar(&idleSeconds, "idle-seconds", 1800, "Automatic pause timeout")
	create.Flags().StringVar(&lifecycleJSON, "lifecycle-policy", "", "Worker lifecycle policy JSON override")
	// Restore takes its configuration from the captured machine.
	create.LocalNonPersistentFlags().VisitAll(func(flag *pflag.Flag) {
		if flag.Name != "from-snapshot" && flag.Name != "connect" {
			create.MarkFlagsMutuallyExclusive("from-snapshot", flag.Name)
		}
	})
	c.registerSnapshotFlagCompletion(create)
	return create
}
