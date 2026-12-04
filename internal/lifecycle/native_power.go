package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/tasks"
)

func sha256JSON(v any) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(JSON(v))) }

func receiptMatches(r rt.OperationReceipt, opID, kind, digest, bundle, instance string, epoch int64, incarnation *string) bool {
	sameInc := (r.ExpectedIncarnationID == nil && incarnation == nil) ||
		(r.ExpectedIncarnationID != nil && incarnation != nil && *r.ExpectedIncarnationID == *incarnation)
	return r.OperationID == opID && r.Kind == kind && r.RequestDigest == digest && r.RouteID == "deep" &&
		r.BundleDigest == bundle && r.InstanceID == instance && r.ExpectedExecutionEpoch == epoch && sameInc
}

func validRunningInventory(inv rt.NativeInventory, ref rt.ExecutionRef, bundle string) bool {
	vm := inv.Execution
	return vm.ExecutionRef == ref && vm.BundleDigest == bundle && vm.Phase == "registered" &&
		vm.PID > 0 && vm.PIDStartTime > 0 && vm.HostBootID != "" && inv.Inventory.SourceDisposition == "RUNNING"
}

func runningNativeObservation(b registry.Binding, ref rt.ExecutionRef, inv rt.NativeInventory) registry.Observation {
	evidence := inv.ForkEvidence()
	if evidence.Storage == nil {
		evidence.Capabilities = nil
	}
	return runningForkObservation(b, ref, inv, evidence)
}

func runningForkObservation(b registry.Binding, ref rt.ExecutionRef, inv rt.NativeInventory, evidence rt.ForkInventory) registry.Observation {
	profile := ""
	if inv.ManagedStandby() {
		profile = b.RuntimeBundleID + "/" + inv.Inventory.Protocol
	}
	vm := inv.Execution
	obs := nativeObservation(b, ref, registry.PowerRunning, profile)
	obs.RuntimeIdentity = JSON(rt.Identity{BootID: JSON(vm.HostBootID), PID: JSON(vm.PID), StartTime: JSON(vm.PIDStartTime)})
	obs.Native.StopBarrier = &inv.Inventory.StopBarrier
	obs.Native.ForkCapabilities, obs.Native.ForkStorage = evidence.Capabilities, evidence.Storage
	rootBytes := inv.RootDiskBytes()
	obs.Native.RootDiskBytes = &rootBytes
	return obs
}

func stoppedNativeObservation(b registry.Binding, ref rt.ExecutionRef) registry.Observation {
	obs := nativeObservation(b, ref, registry.PowerStopped, "")
	obs.RuntimeIdentity = nil
	obs.Ports = JSON([]rt.Port{})
	obs.GuestManagementEvidence = JSON(map[string]any{})
	return obs
}

func (j *Job) failRouteError(ctx context.Context, written bool, err error) error {
	j.Written = written
	return j.failBeforeDispatch(ctx, err)
}

// A disconnected Worker can still own its accepted operation. Leave it
// resumable until the same route can return a definitive receipt.
func (j *Job) workerFailure(ctx context.Context, err error) error {
	if errors.Is(err, rt.ErrUnavailable) {
		return err
	}
	return j.fail(ctx, err)
}

func (j *Job) awaitStage(ctx context.Context, stage string, disposition registry.SourceDisposition) error {
	if j.Op.State == registry.Observing && j.Op.Stage == stage && j.Op.SourceDisposition == disposition && j.Op.Effect == registry.EffectUnknown {
		return nil
	}
	return j.transition(ctx, registry.TransitionRequest{State: registry.Observing, Stage: stage, Effect: registry.EffectUnknown, SourceDisposition: disposition})
}

func (e *Engine) NativePowerCapability(binding registry.Binding, kind string) rt.Capability {
	capability := rt.FullStateCapabilities(false)[rt.NativePowerCapability(kind)]
	if binding.ExecutionEpoch == 0 || binding.RuntimeInstanceObjectID == "" || binding.IncarnationID == "" ||
		e.AdmitRuntime(bindingRuntime(binding).BundleRoute, kind) != nil {
		return capability
	}
	fresh := binding.ObservedAt != nil && time.Since(*binding.ObservedAt) <= time.Duration(e.Config.Lifecycle.StatusStale)*time.Second
	if kind == "stop" {
		// The installed stop contract is independent of parking support. An
		// older binding may predate barrier publication, or its observation
		// may have expired. Dispatch verifies the current execution's barrier.
		var evidence struct {
			StopBarrier *bool `json:"native_stop_barrier"`
		}
		if fresh && json.Unmarshal(binding.Health, &evidence) == nil && evidence.StopBarrier != nil && !*evidence.StopBarrier {
			return rt.Capability{Status: "unsupported", ReasonCode: "STOP_BARRIER_UNAVAILABLE"}
		}
		return rt.Capability{Status: "supported", Supported: true, ContractVersion: 1, VerifiedProfile: rt.SystemBootProfile}
	}
	if binding.CapabilityProfileID == "" || !fresh && !(kind == rt.Wake && binding.PowerState == registry.PowerStandby) {
		return capability
	}
	return rt.Capability{Status: "supported", Supported: true, ContractVersion: 1, VerifiedProfile: binding.CapabilityProfileID}
}

func (e *Engine) AdmitNativePower(binding registry.Binding, kind string) error {
	if kind == "reboot" {
		kind = "stop"
	}
	if kind == "stop" && binding.PowerState != registry.PowerRunning {
		return &Failure{"STATE_CONFLICT", "cold stop requires a running System execution"}
	}
	capability := e.NativePowerCapability(binding, kind)
	if !capability.Supported {
		return &rt.CapabilityError{Capability: rt.NativePowerCapability(kind), Status: capability}
	}
	if (kind == rt.Standby && binding.PowerState != registry.PowerRunning) ||
		(kind == rt.Wake && binding.PowerState != registry.PowerStandby) {
		return &Failure{"STATE_CONFLICT", "native operation requires its confirmed source power state"}
	}
	return nil
}

func nativeObservation(binding registry.Binding, ref rt.ExecutionRef, power registry.PowerState, profile string) registry.Observation {
	state := string(power)
	if power == registry.PowerStandby {
		state = "paused"
	}
	observation := registry.Observation{
		ObservedState: state, NativeState: string(power), Availability: "blocked",
		RuntimeIdentity: binding.RuntimeIdentity, ExpectedExecutionEpoch: &binding.ExecutionEpoch,
		GuestManagementStatus: "unknown", StateReason: json.RawMessage(`""`),
		Native: &registry.NativeObservation{Execution: ref, PowerState: power, VerifiedStandbyProfile: profile},
	}
	if binding.ExecutionRef() == ref {
		observation.GuestManagementEvidence = binding.GuestManagementEvidence
	}
	return observation
}

// Refresh a detail or wait request whose persisted power observation has expired.
// Cold and saved executions have no live VMM inventory.
func (e *Engine) RefreshNativePower(ctx context.Context, b registry.Binding) bool {
	a, err := e.ForBinding(b)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if b.PowerState != registry.PowerStopped && b.PowerState != registry.PowerHibernated {
		return e.sampleNativePower(ctx, b, a, false)
	}
	client, ok := PolicyClient(a, b)
	if !ok {
		return false
	}
	var status WorkerLifecycleStatus
	if err := client.Lifecycle(ctx, "GetLifecycleStatus", "", WorkerExecution(b), map[string]any{}, &status); err != nil || !status.confirmsInactive(b) {
		return false
	}
	return e.DB.ObserveMachine(ctx, b.ID, registry.Observation{ExpectedExecutionEpoch: &b.ExecutionEpoch, ExpectedPowerState: b.PowerState, ExpectedCaptureID: b.LastCaptureID, FreshFor: time.Duration(e.Config.Lifecycle.StatusStale) * time.Second}) == nil
}

func (status WorkerLifecycleStatus) confirmsInactive(b registry.Binding) bool {
	return status.Power == "STOPPED" && b.PowerState == registry.PowerStopped && status.Execution() == WorkerExecution(b) ||
		status.Power == "HIBERNATED" && b.PowerState == registry.PowerHibernated && status.Instance == b.RuntimeInstanceObjectID && status.Epoch == b.ExecutionEpoch &&
			status.Incarnation == "" && b.LastCaptureID != "" && status.StatePoint == b.LastCaptureID
}

func (e *Engine) observeNativePower(ctx context.Context, binding registry.Binding, adapter rt.Adapter) bool {
	return e.sampleNativePower(ctx, binding, adapter, true)
}

func (e *Engine) sampleNativePower(ctx context.Context, binding registry.Binding, adapter rt.Adapter, inspectGuest bool) bool {
	control, ok := adapter.(rt.NativeControl)
	if !ok {
		return false
	}
	ref := binding.ExecutionRef()
	if ref.ExecutionEpoch == 0 {
		var err error
		ref, err = control.DiscoverExecution(ctx, binding.RuntimeName)
		if err != nil {
			return false
		}
	}
	inventory, err := control.NativeInventory(ctx, ref)
	if err != nil {
		return e.observeVacantExecution(ctx, binding, adapter)
	}
	var power registry.PowerState
	switch inventory.Inventory.SourceDisposition {
	case "RUNNING":
		power = registry.PowerRunning
	case "STANDBY":
		power = registry.PowerStandby
	case "EXITED":
		return e.observeVacantExecution(ctx, binding, adapter)
	default:
		return false
	}
	profile := ""
	if inventory.ManagedStandby() {
		profile = binding.RuntimeBundleID + "/" + inventory.Inventory.Protocol
	}
	observation := nativeObservation(binding, ref, power, profile)
	observation.Native.StopBarrier = &inventory.Inventory.StopBarrier
	evidence := inventory.ForkEvidence()
	observation.Native.ForkCapabilities, observation.Native.ForkStorage = evidence.Capabilities, evidence.Storage
	rootBytes := inventory.RootDiskBytes()
	observation.Native.RootDiskBytes = &rootBytes
	at := time.Now()
	observation.ObservedAt = &at
	observation.FreshFor = time.Duration(e.Config.Lifecycle.StatusStale) * time.Second
	var digest string
	if inspectGuest {
		observation.Native.NetworkIdentity = observedPrivateNetwork(ctx, adapter, binding, inventory)
		digest = e.observeSystemGuest(ctx, binding, adapter, &observation, 5*time.Second)
	} else {
		observation.Native.NetworkIdentity = "unknown"
	}
	if err := e.DB.ObserveMachine(ctx, binding.ID, observation); err != nil {
		return false
	}
	if digest != "" {
		e.queueNativeSSH(ctx, binding, digest)
	}
	return true
}

// Inventory can disappear during a disconnect, an automatic Hibernate, or a
// fenced exit. Only the last of these permits a cold start at the next epoch.
func (e *Engine) observeVacantExecution(ctx context.Context, b registry.Binding, adapter rt.Adapter) bool {
	if b.ExecutionEpoch < 1 || b.IncarnationID == "" || b.RuntimeInstanceObjectID == "" ||
		(b.PowerState != registry.PowerRunning && b.PowerState != registry.PowerStandby) {
		return false
	}
	control, ok := adapter.(rt.NativeStopControl)
	if !ok {
		return false
	}
	vacant := rt.LaunchBinding{InstanceID: b.RuntimeInstanceObjectID, ExecutionEpoch: b.ExecutionEpoch}
	if verifyStoppedBinding(ctx, control.DiscoverLaunchBinding, b.RuntimeName, vacant) != nil {
		return false
	}
	client, ok := PolicyClient(adapter, b)
	if !ok {
		return false
	}
	scope := workerclient.Execution{InstanceID: vacant.InstanceID, Epoch: vacant.ExecutionEpoch}
	var st WorkerLifecycleStatus
	if err := client.Lifecycle(ctx, "GetLifecycleStatus", "", scope, map[string]any{}, &st); err != nil ||
		st.Execution() != scope || st.Power != "STOPPED" || st.StatePoint != "" || slices.Contains(st.Blockers, "operation_in_progress") {
		return false
	}
	if st.StopReason == registry.ReasonOOMPressureEvicted {
		return st.Decision != nil && e.projectPressureStop(ctx, b, adapter, st, st.Decision.ID, "") == nil
	}
	currentBoot := st.HostBootID
	if currentBoot == "" && b.BundleRoute().Owner() == registry.LocalWorkerID {
		currentBoot = hostBootID()
	}
	reason := registry.ReasonNativeExecutionEnded
	if bindingBootChanged(currentBoot, b) {
		reason = registry.ReasonHostBootChanged
	}
	o := stoppedNativeObservation(b, b.ExecutionRef())
	o.ExpectedPowerState, o.ExpectedRuntimeIdentity = b.PowerState, b.RuntimeIdentity
	o.Native.VerifiedStop, o.Native.ExecutionExitReason = true, reason
	o.StateReason = JSON(reason)
	return e.DB.ObserveMachine(ctx, b.ID, o) == nil
}

func observedPrivateNetwork(ctx context.Context, adapter rt.Adapter, b registry.Binding, inventory rt.NativeInventory) string {
	if inventory.Inventory.Devices == nil || inventory.Execution.ExecutionRef != b.ExecutionRef() {
		return "unknown"
	}
	if !slices.ContainsFunc(inventory.Inventory.Devices, func(d rt.NativeDevice) bool { return d.VirtioType == 1 }) {
		return "no_private_network"
	}
	worker := workerclient.ForAdapter(adapter, b.RuntimeBundleID)
	if worker == nil {
		return "unknown"
	}
	probe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	attachment, err := worker.LookupAttachment(probe, WorkerExecution(b))
	if err == nil && attachment.Lease.State == "attached" && attachment.Lease.Gate == "open" {
		return "published"
	}
	return "unknown"
}

func (j *Job) nativePower(ctx context.Context, control rt.NativeControl) error {
	request, err := j.nativePowerRequest(ctx, control, j.Op.Kind, j.Op.ID)
	if err != nil {
		return err
	}
	j.Intent.Native = &request
	if err := j.Stage(ctx, "worker_submission", ""); err != nil {
		return err
	}
	return j.submitNative(ctx, control, j.Op.ID)
}

func (j *Job) nativePowerRequest(ctx context.Context, control rt.NativeControl, kind, id string) (rt.NativeSubmission, error) {
	ref := j.Binding.ExecutionRef()
	inventory, err := control.NativeInventory(ctx, ref)
	if err != nil {
		return rt.NativeSubmission{}, err
	}
	if kind != "stop" && !inventory.ManagedStandby() {
		return rt.NativeSubmission{}, rt.NativePowerUnavailable(kind)
	}
	parameters := rt.NativeParameters{}
	if kind == "stop" {
		if !inventory.Inventory.StopBarrier {
			return rt.NativeSubmission{}, rt.NativePowerUnavailable(kind)
		}
		if inventory.Inventory.SourceDisposition != "RUNNING" {
			return rt.NativeSubmission{}, &Failure{"STATE_CONFLICT", "cold stop requires a running System execution"}
		}
	} else if kind == rt.Standby {
		if inventory.Inventory.SourceDisposition != "RUNNING" {
			return rt.NativeSubmission{}, &Failure{"STATE_CONFLICT", "native execution is not running"}
		}
		if err := j.checkNativeStandbyActivity(ctx); err != nil {
			return rt.NativeSubmission{}, err
		}
		parameters.Mode = "managed"
	} else if inventory.Inventory.SourceDisposition != "STANDBY" {
		return rt.NativeSubmission{}, &Failure{"STATE_CONFLICT", "native execution is not in standby"}
	}
	request := rt.NativeSubmission{OperationID: id, Expected: ref, Kind: kind, Parameters: parameters}
	request.RequestDigest = sha256JSON(request)
	return request, nil
}

// A Worker refusal settles a submission only when its exact journal entry is
// absent. If the reply was lost, the journal owns the result.
func submittedReceipt(ctx context.Context, control rt.NativeControl, id string, receipt rt.OperationReceipt, sendErr, refusal error) (rt.OperationReceipt, bool, error) {
	if sendErr == nil || refusal == nil {
		return receipt, false, sendErr
	}
	known, err := control.QueryOperation(ctx, id)
	if launchReceiptMissing(err) {
		return receipt, true, refusal
	}
	return known, false, err
}

func capabilityRefusal(err, refusal error) error {
	var capability *rt.CapabilityError
	if refusal == nil && errors.As(err, &capability) {
		return capability
	}
	return refusal
}

func (j *Job) submitNative(ctx context.Context, control rt.NativeControl, workerOperation string) error {
	request := *j.Intent.Native
	receipt, err := control.SubmitNative(ctx, request)
	refusal := nativeRefusal(err)
	if request.Kind != "stop" && refusal != nil {
		return refusal
	}
	receipt, refused, err := submittedReceipt(ctx, control, request.OperationID, receipt, err, refusal)
	if refused {
		j.Written = false
		return err
	}
	if err != nil {
		return j.transition(ctx, registry.TransitionRequest{State: registry.Observing, Stage: j.Intent.Stage, Effect: registry.EffectUnknown})
	}
	j.Written = true
	return j.recordNativeReceipt(ctx, receipt, workerOperation)
}

func (j *Job) checkNativeStandbyActivity(ctx context.Context) error {
	var request struct {
		ActivityPolicy struct {
			AllowActiveTasks bool `json:"allow_active_tasks"`
		} `json:"activity_policy"`
	}
	if err := json.Unmarshal(j.Op.Request, &request); err != nil {
		return err
	}
	j.mu.Lock()
	active := j.holds[j.Op.MachineID] > 0
	j.mu.Unlock()
	if active {
		return &Failure{"ACTIVE_ACTIVITY", "machine has active connections"}
	}
	var held, activeTasks bool
	err := j.DB.ReadDB().QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM leases WHERE machine_id=? AND binding_generation=? AND state!='released') OR
		EXISTS(SELECT 1 FROM exec_sessions WHERE binding_id=? AND state NOT IN ('done','exited','lost','failed')),
		(?=0 AND EXISTS(SELECT 1 FROM tasks WHERE task_namespace=? AND state NOT IN ('succeeded','failed','cancelled','interrupted')))`,
		j.Op.MachineID, j.Binding.Generation, j.Binding.ID, request.ActivityPolicy.AllowActiveTasks, j.Binding.TaskNamespace).Scan(&held, &activeTasks)
	if err != nil {
		return err
	}
	if !held && activeTasks {
		status, callErr := j.Call(ctx, j.Binding, tasks.Request{Method: "hello"})
		if callErr == nil && status.Binding != nil && *status.Binding == *GuestBinding(j.Binding) {
			idle := idleManagedTaskIDs(status.Hello)
			if idle != "[]" {
				err := j.DB.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE task_namespace=?
					AND state NOT IN ('succeeded','failed','cancelled','interrupted')
					AND NOT EXISTS(SELECT 1 FROM json_each(?) WHERE value=tasks.id))`, j.Binding.TaskNamespace, idle).Scan(&activeTasks)
				if err != nil {
					return err
				}
			}
		}
	}
	if held || activeTasks {
		return &Failure{"ACTIVE_ACTIVITY", "machine has active tasks, sessions or leases"}
	}
	return nil
}

var nativeRefusalCodes = map[string]string{
	"E_CAPABILITY_UNSUPPORTED": "CAPABILITY_UNSUPPORTED",
	"E_NATIVE_UNBOUND":         "CAPABILITY_UNSUPPORTED",
	"E_STALE_EXECUTION":        "EXECUTION_EPOCH_CHANGED",
	"E_STATE_CONFLICT":         "STATE_CONFLICT",
	"E_VOLUME_CONFLICT":        "VOLUME_CONFLICT",
	"E_OPERATION_IN_PROGRESS":  "OPERATION_IN_PROGRESS",
	"E_RESOURCE_LIMIT":         "RESOURCE_LIMIT",
	"E_PERMISSION_DENIED":      "PERMISSION_DENIED",
	"E_INVALID_REQUEST":        "INVALID_ARGUMENT",
}

func nativeRefusal(err error) error {
	var fault *rt.Error
	if !errors.As(err, &fault) {
		return nil
	}
	if fault.NativeCode == "E_RESOURCE_PRESSURE" {
		return rt.ErrResourcePressure
	}
	if code, ok := nativeRefusalCodes[fault.NativeCode]; ok {
		return &Failure{code, fault.Message}
	}
	return nil
}

func statePointRefusal(err error) error {
	var fault *rt.Error
	if errors.As(err, &fault) {
		switch fault.NativeCode {
		case "E_VOLUME_GENERATION_MISMATCH", "E_STATEPOINT_CORRUPT", "E_BUNDLE_UNAVAILABLE", "E_FENCE_UNPROVEN", "E_RESOURCE_UNAVAILABLE":
			return &Failure{strings.TrimPrefix(fault.NativeCode, "E_"), fault.Message}
		}
	}
	return nativeRefusal(err)
}

func (j *Job) reconcileNative(ctx context.Context, control rt.NativeControl) error {
	j.Written = true
	id := j.Op.ID
	selfDelete := j.Op.Kind == "delete"
	deleteWake := selfDelete && j.Intent.Native != nil && j.Intent.Native.Kind == rt.Wake
	reboot := j.Op.Kind == "reboot"
	if deleteWake {
		id += "-wake"
	} else if selfDelete || reboot {
		id += "-stop"
	}
	stop := selfDelete && !deleteWake || reboot || j.Op.Kind == "stop"
	receipt, err := control.QueryOperation(ctx, id)
	if (stop || deleteWake) && launchReceiptMissing(err) {
		if j.Intent.Native == nil || j.Intent.Native.Expected != j.Binding.ExecutionRef() {
			return j.fail(ctx, registry.ErrStaleObservation)
		}
		// A Guest can revoke its delete grant while its original Stop reply is in flight.
		var prior *rt.OperationReceipt
		if selfDelete {
			prior, err = j.checkGuestSubmissionFor(ctx, id, control.QueryOperation)
			if err != nil || j.Op.Terminal() {
				return err
			}
		}
		if prior == nil {
			if deleteWake {
				j.Written = false
			}
			err = j.submitNative(ctx, control, id)
		} else {
			err = j.recordNativeReceipt(ctx, *prior, id)
		}
	} else if err == nil {
		err = j.recordNativeReceipt(ctx, receipt, id)
	} else if errors.Is(err, rt.ErrUnavailable) {
		return err
	}
	if err == nil || errors.Is(err, registry.ErrOperationState) || stop && errors.Is(err, rt.ErrUnavailable) || selfDelete && ctx.Err() != nil {
		return err
	}
	return j.fail(ctx, err)
}

func checkedPowerReceipt(r rt.OperationReceipt, request rt.NativeSubmission, bundle string) error {
	ref, progress := request.Expected, r.Native
	if progress == nil || !receiptMatches(r, request.OperationID, request.Kind, request.RequestDigest, bundle, ref.InstanceID, ref.ExecutionEpoch, &ref.IncarnationID) {
		return &Failure{"RECOVERY_REQUIRED", "Worker receipt is outside the accepted execution or intent"}
	}
	from, to := "RUNNING", "STANDBY"
	switch request.Kind {
	case rt.Wake:
		from, to = to, from
	case "stop":
		to = "EXITED"
	}
	switch r.Phase {
	case "NEW":
		return nil
	case "COMPLETED":
		mode := progress.Mode == "managed" || (request.Kind == rt.Wake && progress.Mode == "raw")
		if mode && progress.Stage == "complete" && progress.SourceDisposition == to && r.Decision == "NONE" && (request.Kind != "stop" || r.Execution == nil) {
			return nil
		}
	case "ABORTED":
		if progress.Stage == "aborted" && progress.SourceDisposition == from && r.Decision == "ABORT" {
			return nil
		}
	}
	return &Failure{"RECOVERY_REQUIRED", "Worker did not prove the expected power disposition"}
}

func (j *Job) recordNativeReceipt(ctx context.Context, receipt rt.OperationReceipt, workerOperation string) error {
	request := j.Intent.Native
	if request == nil || request.Expected != j.Binding.ExecutionRef() || request.OperationID != workerOperation {
		return &Failure{"RECOVERY_REQUIRED", "Worker receipt is outside the accepted execution or intent"}
	}
	if err := checkedPowerReceipt(receipt, *request, j.Binding.RuntimeBundleID); err != nil {
		return err
	}
	progress := receipt.Native
	disposition := registry.SourceDisposition(progress.SourceDisposition)
	if receipt.Phase == "NEW" && progress.SourceDisposition == "GUEST_HELD" {
		disposition = registry.SourceHeld
	}
	result := registry.TransitionRequest{SourceDisposition: disposition}
	switch receipt.Phase {
	case "NEW":
		if j.Op.State == registry.Observing && j.Op.Stage == progress.Stage && j.Op.SourceDisposition == disposition {
			return j.awaitNativeRevision(ctx, receipt, nil)
		}
		result.State, result.Stage = registry.Observing, progress.Stage
		return j.awaitNativeRevision(ctx, receipt, j.transition(ctx, result))
	case "COMPLETED":
		if request.Kind == "stop" {
			return j.confirmNativeStop(ctx, receipt)
		}
		power := registry.PowerState(strings.ToLower(progress.SourceDisposition))
		observation := nativeObservation(j.Binding, request.Expected, power, j.Binding.CapabilityProfileID)
		result.Effect, result.Observation = registry.EffectApplied, &observation
		if j.Op.Kind == "delete" && request.Kind == rt.Wake {
			j.Intent.Native = nil
			j.Intent.DeleteWoke = true
			j.Intent.Stage = "delete_woke"
			result.State, result.Stage = registry.Observing, j.Intent.Stage
			result.Effect, result.Dispatch = registry.EffectPartial, JSON(j.Intent)
			return j.transition(ctx, result)
		}
		result.Result = JSON(map[string]any{
			"machine_id": j.Op.MachineID, "mode": progress.Mode, "execution_epoch": request.Expected.ExecutionEpoch,
		})
		return j.Done(ctx, result)
	default: // checkedPowerReceipt verified the abort and original disposition.
		result.Effect = registry.EffectNone
		result.Error = JSON(map[string]string{"code": "NATIVE_OPERATION_ABORTED", "message": "Worker aborted the transition"})
		return j.finish(ctx, registry.Failed, result)
	}
}
