package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/templates"
	"sandbox-platform/internal/volumes"
)

func (e *Engine) SystemLaunchCapabilities(ctx context.Context, route rt.BundleRoute) (rt.SystemLaunchProfiles, error) {
	unknown := rt.FullStateCapabilities(false)[rt.SystemBootCapability]
	adapter, err := e.runtimes.ForBinding(rt.BindingRuntime{BundleRoute: route})
	launcher, ok := adapter.(rt.NativeLauncher)
	if err != nil || !ok {
		return rt.SystemLaunchProfiles{Boot: unknown, Growth: unknown, KernelCow: unknown}, nil
	}
	if profiles, ok := adapter.(interface {
		SystemLaunchCapabilities(context.Context) (rt.SystemLaunchProfiles, error)
	}); ok {
		return profiles.SystemLaunchCapabilities(ctx)
	}
	capability, err := launcher.SystemBoot(ctx)
	if err != nil {
		return rt.SystemLaunchProfiles{Boot: unknown, Growth: unknown, KernelCow: unknown}, err
	}
	return rt.SystemLaunchProfiles{Boot: capability, Growth: unknown, KernelCow: unknown}, nil
}

// LocalSystemNetwork resolves operator and desktop defaults against the runtime's private topology.
func (e *Engine) LocalSystemNetwork(runtimeID string, selection *rt.LaunchNetwork, defaultID, defaultMode string, desktop bool) (*rt.LaunchNetwork, error) {
	for _, route := range e.Config.Runtime.Custom {
		if route.InstanceID != runtimeID {
			continue
		}
		if defaultID != "" {
			route.DefaultNetworkID = defaultID
		} else if desktop && route.DefaultNetworkID == "" && len(route.PrivateNetworks) == 1 {
			route.DefaultNetworkID = route.PrivateNetworks[0].ID
		}
		if defaultMode != "" && (selection != nil || route.DefaultNetworkID != "") {
			resolved := rt.LaunchNetwork{Mode: defaultMode}
			if selection != nil {
				resolved.NetworkID = selection.NetworkID
				if selection.Mode != "" {
					resolved.Mode = selection.Mode
				}
			}
			selection = &resolved
		}
		return route.ResolvePrivateNetwork(selection)
	}
	if selection != nil {
		return nil, registry.ErrInvalid
	}
	return nil, nil
}

func (request Create) launchMemoryProfile() string {
	if request.MemoryForkProfile == "native" {
		return ""
	}
	return request.MemoryForkProfile
}

func (request Create) ValidateSystemCreate() error {
	if profile := request.launchMemoryProfile(); profile != "" && (profile != rt.KernelCowProfile || request.LiveComputeGrowth) {
		return fmt.Errorf("%w: kernel CoW requires fixed System memory", registry.ErrInvalid)
	}
	if request.LiveComputeGrowth && request.Resources.CPUs > 16 {
		return fmt.Errorf("%w: live compute growth supports up to 16 vCPU slots", registry.ErrInvalid)
	}
	if request.Resources.Storage != 0 || request.Resources.Overlay != 0 {
		return fmt.Errorf("%w: the System root disk capacity is determined by its template", registry.ErrInvalid)
	}
	if request.IdlePolicy != nil && request.IdlePolicy.Enabled {
		return fmt.Errorf("%w: System creation requires automatic idle to be disabled", registry.ErrInvalid)
	}
	return nil
}

func (e *Engine) systemLaunchSpec(ctx context.Context, request Create) (templates.Spec, error) {
	template, err := e.DB.GetTemplate(ctx, request.TemplateID)
	if err != nil {
		return templates.Spec{}, err
	}
	spec, err := templates.ReadSpec(template)
	if err != nil {
		return spec, err
	}
	if spec.BootMode != rt.BootSystem {
		return spec, registry.ErrInvalid
	}
	return spec, request.ValidateSystemCreate()
}

// FirstSystemLaunch derives the first launch from the accepted machine and its
// authoritative offline attachments. The Worker still authorizes the actual slot.
func (e *Engine) FirstSystemLaunch(ctx context.Context, m registry.Machine, b registry.Binding) (rt.LaunchParameters, error) {
	if m.CurrentBinding == nil || m.CurrentBinding.ID != b.ID || m.DeletedAt != nil ||
		b.PowerState != registry.PowerStopped || b.ExecutionEpoch != 0 || b.IncarnationID != "" || b.RuntimeInstanceObjectID == "" {
		return rt.LaunchParameters{}, registry.ErrStaleObservation
	}
	request, err := storedSystemLaunch(m.Spec)
	if err != nil {
		return rt.LaunchParameters{}, err
	}
	request.Name, request.TemplateID = m.Name, m.TemplateID
	spec, err := e.systemLaunchSpec(ctx, request)
	if err != nil {
		return rt.LaunchParameters{}, err
	}
	return e.systemLaunchParameters(ctx, b, b.RuntimeInstanceObjectID, request, spec.RootGenerationID)
}

func storedSystemLaunch(raw json.RawMessage) (Create, error) {
	var config struct {
		Create
		Disks []rt.LaunchDisk `json:"fork_boot_disks"`
	}
	err := json.Unmarshal(raw, &config)
	config.Create.forkBootDisks = config.Disks
	return config.Create, err
}

func (e *Engine) systemLaunchParameters(ctx context.Context, b registry.Binding, instance string, request Create, root string) (rt.LaunchParameters, error) {
	if b.WorkerID != "" && b.WorkerID != registry.LocalWorkerID {
		template, err := e.DB.GetTemplate(ctx, request.TemplateID)
		if err != nil {
			return rt.LaunchParameters{}, err
		}
		root, err = e.DB.TemplateGeneration(ctx, b, template.ImageDigest)
		if err != nil {
			return rt.LaunchParameters{}, err
		}
		adapter, err := e.ForBinding(b)
		if err != nil {
			return rt.LaunchParameters{}, err
		}
		networks, ok := adapter.(interface {
			ResolveLaunchNetwork(context.Context, *rt.LaunchNetwork) (*rt.LaunchNetwork, error)
		})
		if !ok {
			return rt.LaunchParameters{}, rt.ErrUnsupported
		}
		request.Network, err = networks.ResolveLaunchNetwork(ctx, request.Network)
		if err != nil {
			return rt.LaunchParameters{}, err
		}
	}
	route := rt.VolumeRoute{RuntimeInstanceID: b.RuntimeInstanceID, RuntimeBundleID: b.RuntimeBundleID}
	attachments, err := volumes.LaunchDisks(ctx, e.DB.ReadDB(), b.MachineID, instance, route)
	if err != nil {
		return rt.LaunchParameters{}, err
	}
	disks := []rt.LaunchDisk{{AttachmentID: b.ID + "-root", DeviceID: "root", Role: "root", GenerationID: root}}
	if len(request.forkBootDisks) != 0 {
		disks = slices.Clone(request.forkBootDisks)
	}
	policy, err := e.DB.MachineNetworkPolicy(ctx, b.MachineID)
	if err != nil {
		return rt.LaunchParameters{}, err
	}
	return rt.LaunchParameters{
		Name: b.RuntimeName, Hostname: SanitizeGuestHostname(request.Name), BootProfile: rt.SystemBootProfile, CPUs: request.Resources.CPUs,
		MemoryMiB: request.Resources.Memory, Init: "/sbin/init", Args: []string{},
		MemoryForkProfile: request.launchMemoryProfile(), Network: request.Network, NetworkPolicy: policy.RuntimePolicy(),
		LiveComputeGrowth: request.LiveComputeGrowth, Disks: append(disks, attachments...),
	}, nil
}

func (j *Job) driveSystemLaunch(ctx context.Context, request Create, routeError error) error {
	launcher, ok := j.Runtime.(rt.NativeLauncher)
	if routeError != nil || !ok || bindingRuntime(j.Binding).Legacy() {
		written := j.Intent.Launch != nil || j.Intent.CreateVolumes != nil && (j.Intent.CreateVolumes.Attached > 0 || j.Intent.CreateVolumes.Pending != nil)
		return j.failRouteError(ctx, written, rt.SystemBootUnavailable(bindingRuntime(j.Binding).Legacy()))
	}
	if plan := j.Intent.CreateVolumes; plan != nil && plan.Failure != nil {
		control, ok := j.Runtime.(rt.VolumeControl)
		if !ok {
			return j.failRouteError(ctx, true, rt.ErrUnsupported)
		}
		return j.undoCreateVolumes(ctx, control)
	}
	if j.Intent.Launch != nil {
		return j.reconcileSystemLaunch(ctx, launcher)
	}
	if j.Intent.WarmAdmission != nil {
		return j.publishOrganizationWarmCreate(ctx)
	}
	if j.Intent.WarmFork != nil {
		return j.retireUnpublishedWarmCreate(ctx, launcher)
	}
	if err := j.checkDispatchPreconditions(ctx); err != nil || j.Op.Terminal() {
		return err
	}
	spec, err := j.systemLaunchSpec(ctx, request)
	if err != nil {
		return j.failBeforeDispatch(ctx, err)
	}
	binding, err := launcher.DiscoverLaunchBinding(ctx, j.Binding.RuntimeName)
	if errors.Is(err, rt.ErrUnavailable) {
		return err
	}
	if err != nil {
		return j.failBeforeDispatch(ctx, err)
	}
	if binding.IncarnationID != nil || binding.ExecutionEpoch != j.Binding.ExecutionEpoch ||
		(j.Binding.RuntimeInstanceObjectID != "" && j.Binding.RuntimeInstanceObjectID != binding.InstanceID) ||
		j.Binding.PowerState == registry.PowerHibernated {
		return j.failBeforeDispatch(ctx, &Failure{"STATE_CONFLICT", "System cold launch requires the exact stopped Worker binding"})
	}
	if j.Op.Kind == "create" && len(request.VolumeAttachments) != 0 {
		ready, err := j.attachCreateVolumes(ctx, request.VolumeAttachments, binding)
		if err != nil || !ready {
			return err
		}
	}
	if j.Op.Kind == "create" && !request.Start {
		if err := j.Stage(ctx, "stopped_binding", "stopped"); err != nil {
			return err
		}
		ref := rt.ExecutionRef{InstanceID: binding.InstanceID}
		observation := nativeObservation(j.Binding, ref, registry.PowerStopped, "")
		observation.Native.VerifiedLaunch = true
		return j.Done(ctx, registry.TransitionRequest{Observation: &observation, Effect: registry.EffectApplied,
			PromoteBinding: true, DesiredPower: "stopped", Result: JSON(map[string]any{"machine_id": j.Op.MachineID, "boot_mode": rt.BootSystem})})
	}
	parameters, err := j.systemLaunchParameters(ctx, j.Binding, binding.InstanceID, request, spec.RootGenerationID)
	if err != nil {
		return j.rejectSystemWithVolumes(ctx, err)
	}
	intent := rt.LaunchSubmission{OperationID: j.Op.ID, Expected: binding, Kind: rt.Launch, Parameters: parameters}
	if err := j.freezeBootEnvironment(ctx, launcher, &intent); err != nil {
		return j.rejectSystemWithVolumes(ctx, err)
	}
	intent.RequestDigest = j.systemLaunchDigest(intent)
	j.Intent.Launch = &intent
	if err := j.Stage(ctx, "worker_launch", "running"); err != nil {
		j.releaseBootEnvironment()
		return err
	}
	return j.submitSystemLaunch(ctx, launcher)
}

func launchDigest(request rt.LaunchSubmission) string {
	request.RequestDigest = ""
	return sha256JSON(request)
}

func launchReceiptMissing(err error) bool {
	var fault *rt.Error
	return errors.As(err, &fault) && errors.Is(fault, rt.ErrNotFound) && fault.NativeCode == "E_NOT_FOUND"
}

func (j *Job) submitSystemLaunch(ctx context.Context, launcher rt.NativeLauncher) error {
	prior, err := j.checkGuestSubmission(ctx, launcher.QueryOperation)
	if err != nil || j.Op.Terminal() {
		return err
	}
	if prior != nil {
		return j.confirmSystemLaunch(ctx, launcher, *prior)
	}
	receipt, err := j.submitBootEnvironment(ctx, launcher)
	refusal := capabilityRefusal(err, nativeRefusal(err))
	var expired *Failure
	if errors.As(err, &expired) {
		refusal = err
	}
	receipt, refused, reconciled := submittedReceipt(ctx, launcher, j.Op.ID, receipt, err, refusal)
	if refused {
		return j.rejectSystemWithVolumes(ctx, reconciled)
	}
	if reconciled != nil {
		return j.awaitSubmission(ctx, "worker_launch", err)
	}
	return j.confirmSystemLaunch(ctx, launcher, receipt)
}

func (j *Job) reconcileSystemLaunch(ctx context.Context, launcher rt.NativeLauncher) error {
	j.Written = true
	request := j.Intent.Launch
	if request.OperationID != j.Op.ID || request.Kind != rt.Launch || request.Parameters.Name != j.Binding.RuntimeName ||
		request.Expected.ExecutionEpoch != j.Binding.ExecutionEpoch || request.Expected.IncarnationID != nil || request.RequestDigest != j.systemLaunchDigest(*request) {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "System launch intent does not match the accepted operation"})
	}
	receipt, err := launcher.QueryOperation(ctx, j.Op.ID)
	if launchReceiptMissing(err) {
		// The same ID and digest are safe even if the original submit happens
		// to finish while this retry reaches the Worker.
		return j.submitSystemLaunch(ctx, launcher)
	}
	if err != nil {
		return j.workerFailure(ctx, err)
	}
	if receipt.Phase == "NEW" && j.Intent.BootEnvironment != nil && time.Now().UnixMilli() < j.Intent.BootEnvironment.ExpiresMS {
		// The original launch may have survived a Serve restart while the
		// delivery cache did not. Refill it using exactly the original attempt.
		return j.submitSystemLaunch(ctx, launcher)
	}
	return j.confirmSystemLaunch(ctx, launcher, receipt)
}

func checkedLaunchReceipt(r rt.OperationReceipt, request rt.LaunchSubmission, bundle string) bool {
	expected := request.Expected
	if !receiptMatches(r, request.OperationID, rt.Launch, request.RequestDigest, bundle,
		expected.InstanceID, expected.ExecutionEpoch, nil) {
		return false
	}
	switch r.Phase {
	case "NEW":
		return true
	case "ABORTED":
		return r.Decision == "ABORT" && r.Execution == nil
	case "COMPLETED":
		return r.Decision == "NONE" && r.Execution != nil && r.Execution.IncarnationID != "" &&
			r.Execution.InstanceID == expected.InstanceID && r.Execution.ExecutionEpoch == expected.ExecutionEpoch+1
	}
	return false
}

func (j *Job) confirmSystemLaunch(ctx context.Context, launcher rt.NativeLauncher, receipt rt.OperationReceipt) error {
	j.Written = true
	if !checkedLaunchReceipt(receipt, *j.Intent.Launch, j.Binding.RuntimeBundleID) {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "Worker launch receipt does not match the accepted binding or intent"})
	}
	switch receipt.Phase {
	case "NEW":
		return j.awaitNativeRevision(ctx, receipt, j.awaitStage(ctx, "worker_launch", ""))
	case "ABORTED":
		code, message := "NATIVE_OPERATION_ABORTED", "Worker aborted the System launch"
		if j.Intent.BootEnvironment != nil {
			code, message = "BOOT_ENVIRONMENT_LAUNCH_ABORTED", "Worker aborted the launch before confirming a running System with its boot environment"
		}
		if j.Intent.CreateVolumes != nil {
			return j.rejectSystemWithVolumes(ctx, &Failure{code, message})
		}
		effect := registry.EffectNone
		var result json.RawMessage
		if j.Intent.RebootStopped {
			effect = registry.EffectPartial
		}
		if j.Intent.DiskBackup != nil {
			effect = registry.EffectPartial
			result = JSON(j.diskBackupRestoreResult(nil))
		}
		return j.finish(ctx, registry.Failed, registry.TransitionRequest{
			Effect: effect, Result: result, Error: JSON(map[string]string{"code": code, "message": message}),
		})
	}
	return j.promoteSystemExecution(ctx, launcher, receipt)
}

func (j *Job) promoteSystemExecution(ctx context.Context, launcher rt.NativeLauncher, receipt rt.OperationReceipt) error {
	result := map[string]any{"machine_id": j.Op.MachineID, "boot_mode": rt.BootSystem,
		"execution_epoch": receipt.Execution.ExecutionEpoch, "launch_path": "cold"}
	if attempt := j.Intent.BootEnvironment; attempt != nil {
		if proof := receipt.BootEnvironment; proof == nil || proof.Revision != attempt.Revision || proof.Execution != *receipt.Execution {
			return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "Worker launch completion has no matching boot environment proof"})
		}
		result["boot_environment_revision"] = attempt.Revision
	}
	ref := *receipt.Execution
	inventory, err := completedLaunchInventory(ctx, launcher, receipt, ref)
	if err != nil {
		return j.workerFailure(ctx, err)
	}
	if !validRunningInventory(inventory, ref, j.Binding.RuntimeBundleID) ||
		!slices.ContainsFunc(inventory.Inventory.Devices, func(device rt.NativeDevice) bool { return device.VirtioType == 2 }) {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "new execution lacks verified running block-root inventory"})
	}
	if len(j.Intent.Launch.Parameters.Disks) > 1 {
		ready, err := j.mountSystemVolumes(ctx, ref, inventory)
		if err != nil || !ready {
			return err
		}
	}
	if backup := j.Intent.DiskBackup; backup != nil {
		writers, err := verifyDiskBackupLaunch(backup, inventory)
		if err != nil {
			return j.fail(ctx, err)
		}
		result["disk_writers"] = writers
		result = j.diskBackupRestoreResult(result)
	}
	observation := runningNativeObservation(j.Binding, ref, inventory)
	observation.Native.VerifiedLaunch = true
	observation.Native.InitialNetworkPolicy = j.Intent.Launch.Parameters.NetworkPolicy
	return j.Done(ctx, registry.TransitionRequest{
		Observation: &observation, Effect: registry.EffectApplied, PromoteBinding: j.Op.Kind == "create", DesiredPower: "running",
		Result: JSON(result),
	})
}

func completedLaunchInventory(ctx context.Context, launcher rt.NativeControl, receipt rt.OperationReceipt, ref rt.ExecutionRef) (rt.NativeInventory, error) {
	if proof := receipt.LaunchObservation; proof != nil {
		if proof.Execution.LastOperationID != receipt.OperationID || proof.Execution.RouteID != "deep" {
			return rt.NativeInventory{}, &Failure{"RECOVERY_REQUIRED", "Worker launch evidence belongs to another operation"}
		}
		return proof.VerifiedInventory(), nil
	}
	return launcher.NativeInventory(ctx, ref)
}
