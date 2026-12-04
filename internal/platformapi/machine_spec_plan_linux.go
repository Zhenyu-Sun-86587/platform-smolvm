package platformapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/machinespec"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

type machineSpecObserved struct {
	Power                 string                        `json:"power"`
	Resources             json.RawMessage               `json:"resources,omitempty"`
	ResourceSource        string                        `json:"resource_source"`
	ResourceError         string                        `json:"resource_error,omitempty"`
	Networks              registry.MachineNetworkPolicy `json:"networks"`
	Lifecycle             *registry.LifecycleSettings   `json:"lifecycle,omitempty"`
	Environment           *environment.Revision         `json:"environment_revision,omitempty"`
	OperationSpecRevision int64                         `json:"operation_spec_revision,omitempty"`
	Operation             *registry.Operation           `json:"operation,omitempty"`
}

func (s *Server) observeMachineSpec(ctx context.Context, id string) (machineSpecObserved, error) {
	m, err := s.DB.GetMachine(ctx, id)
	if err != nil {
		return machineSpecObserved{}, err
	}
	out := machineSpecObserved{Power: m.ObservedState, ResourceSource: "unavailable"}
	out.Networks, err = s.DB.MachineNetworkPolicy(ctx, id)
	if err != nil {
		return out, err
	}
	if policy, err := s.DB.LifecyclePolicy(ctx, id); err == nil {
		out.Lifecycle = &policy
	}
	if env, err := s.environmentStore().Machine(ctx, id); err == nil {
		out.Environment = &env.Revision
	}
	work, err := s.DB.MachineSpecWork(ctx, id)
	if err != nil {
		return out, err
	}
	if work.OperationID != "" {
		if op, err := s.DB.GetOperation(ctx, work.OperationID); err == nil {
			out.Operation, out.OperationSpecRevision = &op, work.Revision
		}
	}
	if m.CurrentBinding == nil {
		return out, nil
	}
	b := *m.CurrentBinding
	if b.PowerState != "" && b.PowerState != registry.PowerUnknown {
		out.Power = string(b.PowerState)
	}
	adapter, err := s.ForBinding(b)
	if err != nil || adapter == nil {
		out.ResourceError = "the assigned Runtime is unavailable"
		return out, nil
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if worker := workerclient.ForAdapter(adapter, b.RuntimeBundleID); worker != nil && b.RuntimeInstanceObjectID != "" {
		if b.IncarnationID == "" || b.PowerState == registry.PowerStopped {
			out.ResourceError = "the System machine has no live execution"
			return out, nil
		}
		compute, err := worker.ComputeResources(probe, lifecycle.WorkerExecution(b))
		if err == nil && len(compute.Observed) != 0 {
			out.Resources, out.ResourceSource = compute.Observed, "worker"
		} else {
			out.ResourceError = "the Worker has no current resource observation"
		}
		return out, nil
	}
	seen, err := adapter.Observe(probe, b.RuntimeName)
	if err == nil && seen.Labels["platform.binding"] == b.ID {
		out.Resources = lifecycle.JSON(machinespec.Size{CPUs: seen.CPUs, Memory: seen.MemoryMB, Storage: seen.StorageGB, Overlay: seen.OverlayGB})
		out.ResourceSource = "runtime"
	} else {
		out.ResourceError = "the Runtime has no matching machine observation"
	}
	return out, nil
}

func specPaths(value machinespec.Spec) map[string]json.RawMessage {
	var result map[string]json.RawMessage
	_ = json.Unmarshal(lifecycle.JSON(value), &result)
	var size map[string]json.RawMessage
	_ = json.Unmarshal(result["size"], &size)
	delete(result, "size")
	for key, raw := range size {
		result["size."+key] = raw
	}
	return result
}

func (plan *machineSpecPlan) refuse(path, reason string) {
	for i := range plan.Changes {
		if plan.Changes[i].Path == path {
			plan.Changes[i].Effect, plan.Changes[i].Reason = "refused", reason
			plan.Applicable = false
		}
	}
}

func (s *Server) buildMachineSpecPlan(ctx context.Context, p auth.Principal, m registry.Machine,
	current registry.MachineSpec, next machinespec.Spec, patch json.RawMessage) (machineSpecPlan, error) {
	plan := machineSpecPlan{MachineID: m.ID, Revision: current.Revision, Hash: current.Hash, Next: next,
		Applicable: true, Changes: []machineSpecChange{}}
	var request map[string]json.RawMessage
	_ = json.Unmarshal(patch, &request)
	plan.explicitExpiry = request["delete_after"] != nil
	before, after := specPaths(current.Current), specPaths(next)
	paths := make(map[string]bool, len(before)+len(after))
	for key := range before {
		paths[key] = true
	}
	for key := range after {
		paths[key] = true
	}
	if plan.explicitExpiry && (current.Current.DeleteAfter != nil || next.DeleteAfter != nil) {
		paths["delete_after"] = true
	}
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		if bytes.Equal(before[path], after[path]) && (path != "delete_after" || !plan.explicitExpiry) {
			continue
		}
		change := machineSpecChange{Path: path, Before: before[path], After: after[path], Effect: "live"}
		switch path {
		case "base", "memory_fork_profile", "live_compute_growth", "isolated", "connections", "agents":
			change.Effect, change.Reason = "refused", "this setting is fixed at machine creation"
		case "env", "secrets":
			change.Effect, change.Reason = "reboot_recommended", "new Exec, Task, and managed SSH processes receive the updated environment; existing processes retain their environment"
		case "auto_suspend", "auto_hibernate", "idle_ignore_outbound":
			change.Reason = "applies through the existing machine lifecycle policy"
		case "labels":
			change.Reason = "updates machine metadata immediately"
		case "networks":
			change.Reason = "updates the full network policy; activation requires a receipt from the assigned Worker"
		case "delete_after":
			change.Reason = "changes the platform expiration deadline"
		case "packages":
			change.Reason = "new commands run in order through the Guest Task Manager"
		default:
			change.Reason = "uses the measured live Runtime resource capability"
		}
		if change.Effect == "refused" {
			plan.Applicable = false
		}
		plan.Changes = append(plan.Changes, change)
	}
	var adapter rt.Adapter
	var binding registry.Binding
	if m.CurrentBinding != nil {
		binding = *m.CurrentBinding
		adapter, _ = s.ForBinding(binding)
	}
	if !bytes.Equal(before["env"], after["env"]) || !bytes.Equal(before["secrets"], after["secrets"]) {
		if err := p.Authorize(auth.ActionAdmin, ""); err != nil {
			return plan, err
		}
		existing, err := s.environmentStore().Machine(ctx, m.ID)
		if err != nil {
			return plan, err
		}
		config, err := s.specEnvironment(ctx, p, existing.Configuration, current.Current, next)
		if err != nil {
			plan.refuse("env", err.Error())
			plan.refuse("secrets", err.Error())
		} else {
			plan.environment = &config
		}
	}
	if !slices.Equal(current.Current.Networks, next.Networks) {
		if err := p.Authorize(auth.ActionAdmin, ""); err != nil {
			return plan, err
		}
		if binding.RuntimeInstanceObjectID == "" || adapter == nil || workerclient.MembershipForAdapter(adapter, binding.RuntimeBundleID) == nil {
			plan.refuse("networks", "network memberships require a managed Worker binding")
		}
	}
	if !slices.Equal(current.Current.Packages, next.Packages) {
		packages, err := s.DB.MachineSpecPackages(ctx, m.ID)
		if err != nil {
			return plan, err
		}
		for _, pkg := range packages {
			if pkg.State == "running" && !slices.Contains(next.Packages, pkg.Command) {
				plan.refuse("packages", "a running package cannot be removed")
			}
		}
		if len(next.Packages) > 0 {
			template, err := s.DB.GetTemplate(ctx, m.TemplateID)
			if err != nil {
				return plan, err
			}
			if template.GuestRelease == "" {
				plan.refuse("packages", "the selected template does not advertise the Guest Task Manager")
			}
		}
	}
	policyKeys := []string{"auto_suspend", "auto_hibernate", "idle_ignore_outbound"}
	if slices.ContainsFunc(policyKeys, func(path string) bool { return !bytes.Equal(before[path], after[path]) }) {
		if _, ok := lifecycle.PolicyClient(adapter, binding); !ok {
			for _, path := range policyKeys {
				plan.refuse(path, "the binding has no Worker lifecycle controller")
			}
		} else {
			policy, err := s.DB.LifecyclePolicy(ctx, m.ID)
			if err != nil {
				return plan, err
			}
			defaults, err := s.machineSpecLifecycleDefaults(ctx)
			if err != nil {
				return plan, err
			}
			override := machineSpecLifecyclePatch(current.Current, next, &defaults)
			if _, err := policy.Desired.WithPatch(override); err != nil {
				for _, path := range policyKeys {
					plan.refuse(path, err.Error())
				}
			} else {
				plan.configure.Policy, plan.configure.ExpectedPolicyRevision = override, policy.DesiredRevision
			}
		}
	}
	s.machineSpecSizePlan(ctx, m, binding, adapter, &plan)
	return plan, nil
}

func (s *Server) machineSpecSizePlan(ctx context.Context, m registry.Machine, binding registry.Binding, adapter rt.Adapter, plan *machineSpecPlan) {
	var size machineResourcePatch
	var indexes []int
	for i := range plan.Changes {
		change := &plan.Changes[i]
		if !strings.HasPrefix(change.Path, "size.") {
			continue
		}
		indexes = append(indexes, i)
		if len(change.After) == 0 {
			plan.refuse(change.Path, "the current resource allocation requires an explicit target")
			continue
		}
		field := strings.TrimPrefix(change.Path, "size.")
		switch field {
		case "cpu_count":
			_ = json.Unmarshal(change.After, &size.CPU)
		case "memory_mib":
			_ = json.Unmarshal(change.After, &size.Memory)
		case "storage_gib":
			_ = json.Unmarshal(change.After, &size.Storage)
		case "overlay_gib":
			_ = json.Unmarshal(change.After, &size.Overlay)
		}
	}
	if len(indexes) == 0 {
		return
	}
	worker := workerclient.ForAdapter(adapter, binding.RuntimeBundleID)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	switch {
	case adapter == nil:
		for _, i := range indexes {
			plan.refuse(plan.Changes[i].Path, "the assigned Runtime is unavailable")
		}
	case worker != nil && binding.RuntimeInstanceObjectID != "":
		plan.refuse("size.storage_gib", "managed System disk capacity changes use the volume API")
		plan.refuse("size.overlay_gib", "managed System disk capacity changes use the volume API")
		if size.CPU == 0 && size.Memory == 0 {
			return
		}
		if binding.PowerState != registry.PowerRunning || binding.IncarnationID == "" {
			for _, path := range []string{"size.cpu_count", "size.memory_mib"} {
				plan.refuse(path, "live compute growth requires a running System execution")
			}
			return
		}
		compute, err := worker.ComputeResources(ctx, lifecycle.WorkerExecution(binding))
		if err == nil {
			_, err = (machineResourcePatch{CPU: size.CPU, Memory: size.Memory}).steps(compute, nil)
		}
		if err != nil {
			for _, path := range []string{"size.cpu_count", "size.memory_mib"} {
				plan.refuse(path, err.Error())
			}
			return
		}
		plan.configure.Resources = &size
	default:
		seen, err := adapter.Observe(ctx, binding.RuntimeName)
		if err != nil || seen.Labels["platform.binding"] != binding.ID {
			for _, i := range indexes {
				plan.refuse(plan.Changes[i].Path, "the Runtime has no matching resource observation")
			}
			return
		}
		if size.Storage != 0 && size.Storage < seen.StorageGB {
			plan.refuse("size.storage_gib", "disk shrink is unsupported")
		}
		if size.Overlay != 0 && size.Overlay < seen.OverlayGB {
			plan.refuse("size.overlay_gib", "disk shrink is unsupported")
		}
		if seen.State != "running" || !seen.Identity.Complete() {
			plan.waitForRunning, plan.configure.Resources = true, &size
			for _, i := range indexes {
				if plan.Changes[i].Effect != "refused" {
					plan.Changes[i].Effect, plan.Changes[i].Reason = "reboot", "the existing Runtime requires a new running execution to attempt this resize"
				}
			}
			return
		}
		plan.configure.Resources = &size
	}
}

func (s *Server) specEnvironment(ctx context.Context, p auth.Principal, config environment.Configuration, current, next machinespec.Spec) (environment.Configuration, error) {
	env := make(map[string]string)
	maps.Copy(env, config.Env)
	bindings := make(map[string]environment.Reference)
	maps.Copy(bindings, config.Bindings)
	for key := range current.Env {
		delete(env, key)
	}
	for key := range current.Secrets {
		delete(bindings, key)
	}
	for key, value := range next.Env {
		env[key] = value
		delete(bindings, key)
	}
	var catalog environment.Catalog
	if len(next.Secrets) != 0 {
		var err error
		catalog, err = s.organizationEnvironmentStore(p).Catalog(ctx)
		if err != nil {
			return config, err
		}
	}
	for key, name := range next.Secrets {
		ref := environment.Reference{Kind: environment.Secret, Scope: environment.Unattached, Name: name}
		if existing, ok := config.Bindings[key]; ok && existing.Name == name && current.Secrets[key] == name {
			ref = existing
		} else if !catalogHasReference(catalog, ref) {
			ref.Scope = environment.Global
		}
		if !catalogHasReference(catalog, ref) {
			return config, fmt.Errorf("%w: %s references %s", environment.ErrMissing, key, name)
		}
		delete(env, key)
		bindings[key] = ref
	}
	config.Env, config.Bindings = env, bindings
	return config, config.Validate()
}

func catalogHasReference(catalog environment.Catalog, ref environment.Reference) bool {
	return slices.ContainsFunc(catalog.Items, func(entry environment.Entry) bool {
		return entry.Kind == ref.Kind && entry.Scope == ref.Scope && entry.Name == ref.Name && entry.Status == "active"
	})
}

func (s *Server) validateCapturedSpecEnvironment(ctx context.Context, p auth.Principal, config *environment.Configuration) error {
	if config == nil || len(config.Bindings) == 0 {
		return nil
	}
	catalog, err := s.organizationEnvironmentStore(p).Catalog(ctx)
	if err != nil {
		return err
	}
	for key, ref := range config.Bindings {
		if !catalogHasReference(catalog, ref) {
			return machineSpecError(fmt.Errorf("%w: %s (%s %s/%s)", environment.ErrMissing, key, ref.Kind, ref.Scope, ref.Name))
		}
	}
	return nil
}

func (s *Server) machineSpecLifecycleDefaults(ctx context.Context) (rt.LifecyclePolicy, error) {
	settings, err := s.readSettings(ctx, s.DB.ReadDB())
	if err != nil {
		return rt.LifecyclePolicy{}, err
	}
	return rt.DefaultLifecyclePolicy().WithPatch(settings.Lifecycle)
}

func machineSpecLifecyclePatch(old, next machinespec.Spec, defaults *rt.LifecyclePolicy) json.RawMessage {
	result := map[string]any{}
	set := func(key string, before, after *bool, fallback bool) {
		if after != nil {
			if before == nil || *before != *after {
				result[key] = *after
			}
		} else if defaults != nil && before != nil {
			result[key] = fallback
		}
	}
	var def rt.LifecyclePolicy
	if defaults != nil {
		def = *defaults
	}
	set("auto_standby", old.AutoSuspend, next.AutoSuspend, def.AutoStandby)
	set("auto_hibernate", old.AutoHibernate, next.AutoHibernate, def.AutoHibernate)
	set("ignore_outbound", old.IdleIgnoreOutbound, next.IdleIgnoreOutbound, !def.Activity.Outbound)
	if ignore, ok := result["ignore_outbound"].(bool); ok {
		delete(result, "ignore_outbound")
		result["activity"] = map[string]bool{"protect_outbound_connections": !ignore}
	}
	if len(result) == 0 {
		return nil
	}
	return lifecycle.JSON(result)
}
