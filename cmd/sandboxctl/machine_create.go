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
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"sandbox-platform/internal/machinename"
	rt "sandbox-platform/internal/runtime"
)

const sizeChoices = "1c0.5g, 1c1g, 2c2g, 2c4g, 4c4g, 4c8g, 8c16g"

var machineSizes = map[string]struct{ cpu, memory int }{
	"1c0.5g": {1, 512}, "1c1g": {1, 1024}, "2c2g": {2, 2048}, "2c4g": {2, 4096}, "4c4g": {4, 4096}, "4c8g": {4, 8192}, "8c16g": {8, 16384},
}

func machineNamePair(seed [32]byte, offset int) string {
	return machinename.Pair(seed, offset)
}

func suggestedMachineName(key string) string {
	seed := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%s-%x", machineNamePair(seed, 0), seed[2:5])
}

type machineTemplate struct {
	ID       string `json:"template_id"`
	LegacyID string `json:"id"`
	Name     string `json:"name"`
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

type createResult struct {
	name, id, size, state, source string
	elapsed                       time.Duration
}

func (c *client) createNamedMachine(cmd *cobra.Command, path string, args []string, body map[string]any, result createResult, connect, noConnect bool) error {
	input, output, tty := commandTerminal(cmd)
	var editor *lineEditor
	if tty && !c.jsonOutput {
		editor = newLineEditor(cmd.Context(), input, output)
	}
	if len(args) > 0 {
		result.name = args[0]
	} else {
		headers, err := c.intent(cmd.Context(), 0)
		if err != nil {
			return err
		}
		replay := *c
		replay.epoch, replay.key = headers.Get("If-Control-Epoch"), headers.Get("Idempotency-Key")
		c = &replay
		if editor != nil {
			result.name, err = c.promptMachineName(cmd.Context(), editor)
			if err != nil {
				return err
			}
		} else {
			// A replay without a terminal can reproduce the original request from its key alone.
			result.name = suggestedMachineName(c.key)
		}
	}
	body["name"] = result.name
	if editor == nil && !c.jsonOutput && !c.noWait {
		fmt.Fprintf(cmd.ErrOrStderr(), "Creating %s…\n", display(result.name))
	}

	startedAt := time.Now()
	confirmed := false
	summary := &operationSummary{action: "Create " + display(result.name), success: func(op machineReceipt) error {
		confirmed = true
		result.elapsed = time.Since(startedAt)
		result.id = cmp.Or(op.MachineID, op.Result.MachineID)
		result.state = cmp.Or(op.Result.PowerState, result.state)
		if result.size == "" && validResourceID(result.id) {
			var machine machineDetails
			if err := c.get(cmd.Context(), res("machines", result.id), &machine); err == nil && machine.ID == result.id {
				result.size, result.state = machine.size(), cmp.Or(result.state, machine.Power)
			}
		}
		if editor != nil {
			return nil // Show the connection options once installed SSH aliases have refreshed.
		}
		return printNewMachine(cmd, "Created "+display(result.name), display(result.size)+" · "+display(result.state), result.id, result.name)
	}}
	err := c.mutationUntil(cmd, http.MethodPost, path, body, 0, "terminal", summary)
	if err != nil {
		var failure *apiError
		if editor != nil && len(args) == 0 && errors.As(err, &failure) && failure.Detail.Intent != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "Original machine name: %s\n", shellWord(terminalText(result.name)))
		}
		return err
	}
	if editor != nil && confirmed {
		if err := c.printInteractiveCreate(output, result); err != nil {
			return err
		}
		if !connect && !noConnect && !c.noWait && result.state == "running" && safeMachineID.MatchString(result.id) {
			connect, err = promptConnect(editor, result.name)
			if err != nil {
				return err
			}
		}
	}
	if !connect {
		return nil
	}
	if !safeMachineID.MatchString(result.id) {
		return errors.New("cannot connect without a confirmed new machine ID")
	}
	return c.connect(cmd, []string{result.id}, sshOptions{user: defaultSSHUser})
}

func (c *client) defaultSnapshotTeam(ctx context.Context) (string, error) {
	var control struct {
		Principal struct {
			OrganizationID string `json:"organization_id"`
		} `json:"principal"`
	}
	if err := c.get(ctx, "control", &control); err != nil {
		return "", err
	}
	if control.Principal.OrganizationID == "" {
		return "", nil
	}
	teams, err := listAll[struct {
		ID       string `json:"team_id"`
		Snapshot string `json:"snapshot_name"`
	}](ctx, c, res("organizations", control.Principal.OrganizationID)+"/team-default-snapshots")
	if err != nil || len(teams) == 0 {
		return "", err
	}
	for _, team := range teams[1:] {
		if team.Snapshot != teams[0].Snapshot {
			return "", errors.New("choose a source with --team, --template or --from-snapshot")
		}
	}
	return teams[0].ID, nil
}

func (c *client) createMachine() *cobra.Command {
	var deleteAfter string
	var fromSnapshot, template, bootMode, runtimeInstance, networkID, networkMode, workerID, lifecycleJSON, memoryProfile string
	var size, restoreSpec, team, ownerPrincipal, visibility string
	var volumeArgs []string
	var autoPlacement bool
	var start, coldStart, idle, liveGrowth, connect, noConnect, noGuestAccess, isolated bool
	var cpu, memory, storage, overlay, idleSeconds int
	create := sub("new [NAME]", "Create a machine from a template or snapshot", cobra.MaximumNArgs(1), func(cmd *cobra.Command, args []string) error {
		if connect && noConnect {
			return errors.New("--connect and --no-connect are mutually exclusive")
		}
		if connect && (c.jsonOutput || c.noWait || !start) {
			return errors.New("--connect cannot be combined with --json, --no-wait or --start=false")
		}
		if cmd.Flags().Changed("from-snapshot") && (ownerPrincipal != "" || visibility != "") {
			return errors.New("--owner and --visibility require creation from a template")
		}
		templateFlags := []string{"template", "from-snapshot", "boot-mode", "runtime-instance", "size", "cpu", "memory-mib",
			"volume", "network", "network-mode", "worker", "auto-placement", "storage-gib", "overlay-gib", "idle", "idle-seconds",
			"lifecycle-policy", "memory-fork-profile", "cold-start", "live-compute-growth", "no-guest-access", "delete-after", "owner", "visibility"}
		var templateFlag string
		for _, flag := range templateFlags {
			if cmd.Flags().Changed(flag) {
				templateFlag = flag
				break
			}
		}
		useTeam := cmd.Flags().Changed("team")
		if useTeam && (team == "" || !start || templateFlag != "") {
			return errors.New("--team requires a team ID and cannot be combined with template options or --start=false")
		}
		if !useTeam && start && templateFlag == "" && !cmd.Flags().Changed("spec") {
			defaultTeam, err := c.defaultSnapshotTeam(cmd.Context())
			if err != nil {
				return err
			}
			team, useTeam = defaultTeam, defaultTeam != ""
		}
		if useTeam {
			body := map[string]any{"team_id": team}
			if cmd.Flags().Changed("isolated") {
				body["isolated"] = isolated
			}
			if cmd.Flags().Changed("spec") {
				spec, err := readMachineSpecYAML(cmd, restoreSpec, false)
				if err != nil {
					return err
				}
				body["spec"] = spec
			}
			return c.createNamedMachine(cmd, "machines", args, body, createResult{source: "team snapshot"}, connect, noConnect)
		}
		if cmd.Flags().Changed("from-snapshot") {
			if cmd.Flags().Changed("delete-after") {
				return errors.New("set --delete-after after restoring the snapshot")
			}
			if len(volumeArgs) != 0 {
				return errors.New("--volume requires creation from a System template")
			}
			key, ref, err := snapshotSelector(fromSnapshot)
			if err != nil {
				return err
			}
			body := map[string]any{key: ref}
			if cmd.Flags().Changed("isolated") {
				body["isolated"] = isolated
			}
			if cmd.Flags().Changed("spec") {
				body["spec"], err = readMachineSpecYAML(cmd, restoreSpec, false)
				if err != nil {
					return err
				}
			}
			return c.createNamedMachine(cmd, "restores", args, body, createResult{source: "snapshot " + ref}, connect, noConnect)
		}
		if cmd.Flags().Changed("spec") {
			return errors.New("--spec requires --from-snapshot; use machines spec create to build from a full Spec")
		}
		if workerID != "" && autoPlacement {
			return errors.New("--worker and --auto-placement are mutually exclusive")
		}
		var preset struct{ cpu, memory int }
		explicitSize := cmd.Flags().Changed("size")
		if explicitSize {
			var ok bool
			preset, ok = machineSizes[size]
			if !ok {
				return fmt.Errorf("unknown --size %q (choose %s)", size, sizeChoices)
			}
		}
		if cmd.Flags().Changed("cpu") {
			preset.cpu = cpu
		}
		if cmd.Flags().Changed("memory-mib") {
			preset.memory = memory
		}
		resources := map[string]int{}
		if explicitSize || cmd.Flags().Changed("cpu") {
			resources["cpu_count"] = preset.cpu
		}
		if explicitSize || cmd.Flags().Changed("memory-mib") {
			resources["memory_mib"] = preset.memory
		}
		mode := bootMode
		var attachments []rt.CreateVolumeAttachment
		for _, arg := range volumeArgs {
			id, mount, ok := strings.Cut(arg, ":")
			if !ok || id == "" || !strings.HasPrefix(mount, "/") {
				return errors.New("--volume expects VOLUME_ID:/guest/path[:ro|rw]")
			}
			access := "rw"
			if path, readonly := strings.CutSuffix(mount, ":ro"); readonly {
				mount, access = path, "ro"
			} else {
				mount, _ = strings.CutSuffix(mount, ":rw")
			}
			attachments = append(attachments, rt.CreateVolumeAttachment{VolumeID: id, MountPath: mount, Mode: access})
		}
		if len(attachments) != 0 {
			if mode != "" && mode != "system" {
				return errors.New("--volume requires a System template")
			}
			mode = "system"
		}
		discoverPlacement := len(attachments) == 0 && !cmd.Flags().Changed("runtime-instance") && !cmd.Flags().Changed("worker") && !cmd.Flags().Changed("auto-placement")
		selected, route, err := c.selectMachineTemplate(cmd.Context(), template, mode, discoverPlacement)
		if err != nil {
			return err
		}
		bootMode := selected.Spec.BootMode
		body := map[string]any{
			"template_id": selected.ID, "boot_mode": bootMode, "start": start,
			"resources": resources,
		}
		if ownerPrincipal != "" {
			body["owner_principal_id"] = ownerPrincipal
		}
		if visibility != "" {
			body["visibility"] = visibility
		}
		if cmd.Flags().Changed("delete-after") {
			rule, err := parseDeleteAfter(deleteAfter)
			if err != nil {
				return err
			}
			body["spec"] = map[string]any{"version": 1, "delete_after": rule}
		}
		if len(attachments) != 0 {
			body["volume_attachments"] = attachments
		}
		if cmd.Flags().Changed("isolated") {
			body["isolated"] = isolated
		}
		if coldStart {
			body["cold_start"] = true
		}
		if noGuestAccess {
			body["guest_access"] = false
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
		var displayedSize string
		if resources["cpu_count"] != 0 && resources["memory_mib"] != 0 {
			displayedSize = computeSize(preset.cpu, preset.memory)
		}
		return c.createNamedMachine(cmd, "machines", args, body, createResult{
			size: displayedSize, state: state, source: selected.sourceLabel(),
		}, connect, noConnect)
	})
	create.Aliases = []string{"create"}
	create.Flags().StringVar(&ownerPrincipal, "owner", "", "Organization member principal ID for a delegated create")
	create.Flags().StringVar(&visibility, "visibility", "", "Machine visibility (private or shared)")
	create.Flags().StringVar(&deleteAfter, "delete-after", "", deleteAfterHelp)
	create.Flags().StringVar(&template, "template", "", "Template ID (defaults to the latest usable template in the preferred boot mode)")
	create.Flags().StringArrayVar(&volumeArgs, "volume", nil, "Mount a persistent volume as VOLUME_ID:/guest/path[:ro|rw] (repeatable)")
	create.Flags().StringVar(&fromSnapshot, "from-snapshot", "", "Restore a snapshot ID, name or NAME@VERSION to a new machine")
	create.Flags().StringVar(&team, "team", "", "Create from this team’s default shared snapshot")
	create.Flags().StringVar(&restoreSpec, "spec", "", "Versioned Spec file for a snapshot restore (YAML, or - for standard input)")
	create.Flags().BoolVar(&isolated, "isolated", false, "Enable machine isolation")
	create.Flags().StringVar(&bootMode, "boot-mode", "", "Template boot mode (oci or system)")
	create.Flags().StringVar(&memoryProfile, "memory-fork-profile", "", "System RAM profile (native or kernel_cow_anon_v1, automatically selected by default)")
	create.Flags().BoolVar(&liveGrowth, "live-compute-growth", false, "Enable live CPU and RAM growth on a compatible System runtime and disable full VM state capture")
	create.Flags().StringVar(&workerID, "worker", "", "Pin a System machine to an enrolled Worker")
	create.Flags().BoolVar(&autoPlacement, "auto-placement", false, "Select an eligible Worker for a System machine")
	create.Flags().StringVar(&runtimeInstance, "runtime-instance", "", "Registered Serve instance")
	create.Flags().StringVar(&networkID, "network", "", "Registered Worker private network for System templates")
	create.Flags().StringVar(&networkMode, "network-mode", "", "System network mode (native or fixed_internal), using the platform default when omitted")
	create.Flags().StringVar(&size, "size", "", "CPU and memory preset ("+sizeChoices+"); omit sizing flags to use server defaults")
	create.Flags().IntVar(&cpu, "cpu", 0, "Specify the vCPU count explicitly")
	create.Flags().IntVar(&memory, "memory-mib", 0, "Specify the memory in MiB explicitly")
	create.Flags().IntVar(&storage, "storage-gib", 20, "Guest disk space in GiB")
	create.Flags().IntVar(&overlay, "overlay-gib", 10, "Overlay size in GiB")
	create.Flags().BoolVarP(&connect, "connect", "c", false, "Open an interactive shell after the machine starts")
	create.Flags().BoolVar(&noConnect, "no-connect", false, "Skip the interactive connection prompt")
	create.Flags().BoolVar(&noGuestAccess, "no-guest-access", false, "Disable the guest's automatic machine permissions")
	create.Flags().BoolVar(&start, "start", true, "Start the workspace after creating it")
	create.Flags().BoolVar(&coldStart, "cold-boot", false, "Bypass the System template warm pool (automatic by default)")
	create.Flags().BoolVar(&coldStart, "cold-start", false, "Boot a fresh System guest even if a template pool is ready")
	create.Flags().BoolVar(&idle, "idle", true, "Automatically pause on idle")
	create.Flags().IntVar(&idleSeconds, "idle-seconds", 1800, "Automatic pause timeout")
	create.Flags().StringVar(&lifecycleJSON, "lifecycle-policy", "", "Worker lifecycle policy JSON override")
	// Restore takes its configuration from the captured machine.
	create.LocalNonPersistentFlags().VisitAll(func(flag *pflag.Flag) {
		switch flag.Name {
		case "from-snapshot", "spec", "isolated", "connect", "no-connect":
		default:
			create.MarkFlagsMutuallyExclusive("from-snapshot", flag.Name)
		}
	})
	c.registerSnapshotFlagCompletion(create)
	return create
}
