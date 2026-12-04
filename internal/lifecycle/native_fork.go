package lifecycle

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/volumes"
)

type nativeForkIntent struct {
	PausedJobs             json.RawMessage            `json:"paused_jobs,omitempty"`
	PausedJobCount         int                        `json:"paused_job_count,omitempty"`
	AgentGate              *managedAgentFork          `json:"managed_agent_gate,omitempty"`
	RequestedMemoryBackend string                     `json:"requested_memory_fork_backend,omitempty"`
	SelectedMemoryBackend  string                     `json:"selected_memory_fork_backend,omitempty"`
	MemoryProfile          string                     `json:"memory_fork_profile,omitempty"`
	Submission             rt.ForkSubmission          `json:"submission"`
	SourceDisks            []rt.ForkDiskEvidence      `json:"source_disks"`
	SourceDisposition      registry.SourceDisposition `json:"source_disposition"`
	Receipt                *rt.OperationReceipt       `json:"receipt,omitempty"`
	RetryRequested         bool                       `json:"retry_requested,omitempty"`
	CancelRequested        bool                       `json:"cancel_requested,omitempty"`
	RetryFrom              *rt.OperationReceipt       `json:"retry_from,omitempty"`
	UnpublishedActivation  bool                       `json:"unpublished_activation,omitempty"`
}

func (intent *nativeForkIntent) rememberAbortedActivation(receipt rt.OperationReceipt) {
	for _, child := range receipt.Fork.Children {
		if child.Phase == "ABORTED" && child.ActivationDecision == "commit" {
			intent.UnpublishedActivation = true
			return
		}
	}
}

func (intent *nativeForkIntent) setUnpublishedEffect(step *registry.TransitionRequest) {
	step.Effect = registry.EffectNone
	if intent.UnpublishedActivation {
		step.Effect = registry.EffectUnknown
		step.FencedActivationFailure = true
	}
}

func (e *Engine) NativeForkCapability(b registry.Binding, kind string) rt.Capability {
	name := rt.FullStateOperationCapability(kind)
	unknown := rt.FullStateCapabilities(false)[name]
	if b.ExecutionEpoch == 0 || b.RuntimeInstanceObjectID == "" || b.IncarnationID == "" || b.ObservedAt == nil ||
		time.Since(*b.ObservedAt) > time.Duration(e.Config.Lifecycle.StatusStale)*time.Second ||
		e.AdmitRuntime(bindingRuntime(b).BundleRoute, kind) != nil {
		return unknown
	}
	var evidence struct {
		Capabilities map[string]rt.Capability `json:"native_fork_capabilities"`
	}
	if json.Unmarshal(b.Health, &evidence) == nil && rt.VerifiedForkProfile(evidence.Capabilities[name]) {
		return evidence.Capabilities[name]
	}
	return unknown
}

func (e *Engine) AdmitNativeForkMemory(b registry.Binding, kind, requested string) error {
	if b.PowerState == registry.PowerHibernated || b.PowerState == registry.PowerStopped {
		if kind != rt.IndependentFork {
			return &Failure{"STATE_CONFLICT", "batch Fork requires a running or standby source. Fork one child at a time from a hibernated or stopped System machine"}
		}
		if rt.MemoryForkBackend(requested) != "auto" {
			return &Failure{"MEMORY_FORK_UNAVAILABLE", "select automatic memory handling for a hibernated or stopped source"}
		}
		if b.PowerState == registry.PowerHibernated && b.LastCaptureID == "" {
			return &Failure{"MEMORY_FORK_UNAVAILABLE", "the hibernated source has no retained memory point"}
		}
		return nil
	}
	capability := e.NativeForkCapability(b, kind)
	if !capability.Supported {
		return &rt.CapabilityError{Capability: rt.FullStateOperationCapability(kind), Status: capability}
	}
	if b.PowerState != registry.PowerRunning && b.PowerState != registry.PowerStandby {
		return &Failure{"STATE_CONFLICT", "native fork requires a running or managed standby source"}
	}
	_, err := capability.MemoryFork.Select(requested)
	return err
}

func (j *Job) driveNativeFork(ctx context.Context, routeError error) error {
	if j.Intent.DormantFork != nil || j.Intent.Fork == nil && (j.Binding.PowerState == registry.PowerHibernated || j.Binding.PowerState == registry.PowerStopped) {
		return j.driveDormantFork(ctx, routeError)
	}
	control, ok := j.Runtime.(rt.NativeForkControl)
	if routeError != nil || !ok || bindingRuntime(j.Binding).Legacy() {
		return j.failRouteError(ctx, j.Intent.Fork != nil, rt.FullStateUnavailable(j.Op.Kind, bindingRuntime(j.Binding).Legacy()))
	}
	op, err := j.DB.GetOperation(ctx, j.Op.ID)
	if err != nil {
		return err
	}
	if op.Version != j.Op.Version {
		return registry.ErrOperationState
	}
	j.Op = op
	if j.Intent.Fork != nil {
		return j.reconcileNativeFork(ctx, control)
	}
	if j.Op.State != registry.Queued && j.Intent.Stage != "preflight" {
		j.Written = true
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "dispatched fork has no durable Worker intent"})
	}
	if err := readyRuntime(ctx, j.Runtime); err != nil {
		return err
	}
	if err := j.prepareDispatch(ctx); err != nil || j.Op.Terminal() {
		return err
	}
	ref := j.Binding.ExecutionRef()
	inventory, err := control.NativeInventory(ctx, ref)
	if err != nil {
		return j.workerFailure(ctx, err)
	}
	evidence := inventory.ForkEvidence()
	if inventory.Execution.ExecutionRef != ref || !evidence.Capabilities[rt.FullStateOperationCapability(j.Op.Kind)].Supported {
		return j.fail(ctx, rt.FullStateUnavailable(j.Op.Kind, false))
	}
	if err := j.DB.VerifyForkPlacementStorage(ctx, j.Op.ID, len(j.Op.Children), evidence.Storage); err != nil {
		return j.fail(ctx, err)
	}
	request := rt.ForkSubmission{OperationID: j.Op.ID, Expected: ref, Kind: j.Op.Kind}
	var input struct {
		Admission            string `json:"admission"`
		MemoryForkBackend    string `json:"memory_fork_backend"`
		ManagedAgentSessions bool   `json:"managed_agent_sessions"`
		ManagedAutomations   *bool  `json:"managed_automations"`
	}
	if len(j.Op.Request) != 0 {
		if err := json.Unmarshal(j.Op.Request, &input); err != nil {
			return j.fail(ctx, registry.ErrInvalid)
		}
		request.Parameters.Admission = input.Admission
	}
	if inventory.MemoryFork == nil {
		return j.fail(ctx, rt.FullStateUnavailable(j.Op.Kind, inventory.ManagedStandby()))
	}
	requested := rt.MemoryForkBackend(input.MemoryForkBackend)
	selected, err := inventory.MemoryFork.Select(requested)
	if err != nil {
		return j.fail(ctx, err)
	}
	request.Parameters.MemoryForkBackend = requested
	bindings, err := j.DB.ForkBindings(ctx, j.Op.ID)
	if err != nil {
		return j.fail(ctx, err)
	}
	policies := make([]*rt.NetworkPolicy, len(j.Op.Children))
	hasPolicy := false
	for i, child := range j.Op.Children {
		binding := bindings[child.BindingID]
		if binding.ID == "" {
			return j.fail(ctx, registry.ErrStaleObservation)
		}
		request.Parameters.Children = append(request.Parameters.Children, binding.RuntimeName)
		request.Parameters.ChildHostnames = append(request.Parameters.ChildHostnames, SanitizeGuestHostname(child.MachineName))
		policy, err := j.DB.MachineNetworkPolicy(ctx, child.MachineID)
		if err != nil {
			return j.failBeforeDispatch(ctx, err)
		}
		policies[i] = policy.RuntimePolicy()
		hasPolicy = hasPolicy || policies[i] != nil
	}
	if hasPolicy {
		request.Parameters.ChildNetworkPolicies = policies
	}
	request.RequestDigest = nativeForkDigest(request)
	j.Intent.Fork = &nativeForkIntent{
		RequestedMemoryBackend: requested, SelectedMemoryBackend: selected, MemoryProfile: inventory.MemoryFork.Profile,
		Submission: request, SourceDisks: evidence.Disks, SourceDisposition: registry.SourceDisposition(inventory.Inventory.SourceDisposition),
	}
	j.Intent.SourceTaskBinding = GuestBinding(j.Binding)
	hasJobs, err := j.hasCopyableAutomations(ctx)
	if err != nil {
		return err
	}
	// Fork batch admission has one isolation setting for all children.
	isolated, err := j.IsolatedMachine(ctx, j.Op.Children[0].MachineID)
	if err != nil {
		return err
	}
	copyJobs := !isolated && (input.ManagedAutomations == nil || *input.ManagedAutomations)
	if j.Binding.PowerState == registry.PowerRunning && (input.ManagedAgentSessions || hasJobs || input.ManagedAutomations != nil && *input.ManagedAutomations) {
		j.Intent.Fork.AgentGate = &managedAgentFork{
			CaptureAutomation: hasJobs || input.ManagedAutomations != nil && *input.ManagedAutomations,
			AutomationOnly:    !input.ManagedAgentSessions, OmitAutomations: !copyJobs,
		}
		if err := j.Stage(ctx, "managed_agent_prepare", ""); err != nil {
			return err
		}
		return j.advanceAgentFork(ctx, control)
	}
	if input.ManagedAgentSessions {
		return j.fail(ctx, &Failure{"STATE_CONFLICT", "managed Agent fork requires a running source"})
	}
	if hasJobs && copyJobs {
		j.Intent.Fork.PausedJobs, j.Intent.Fork.PausedJobCount, err = j.CapturePausedJobDefinitions(ctx, j.Binding.MachineID)
		if err != nil {
			return err
		}
	}
	if err := j.Stage(ctx, "worker_fork", ""); err != nil {
		return err
	}
	return j.submitNativeFork(ctx, control)
}

func nativeForkDigest(request rt.ForkSubmission) string {
	request.RequestDigest = ""
	return sha256JSON(request)
}

func (j *Job) submitNativeFork(ctx context.Context, control rt.NativeForkControl) error {
	prior, err := j.checkForkSubmission(ctx, control)
	if err != nil || j.Op.Terminal() {
		return err
	}
	if prior != nil {
		return j.confirmNativeFork(ctx, control, *prior)
	}
	receipt, err := control.SubmitFork(ctx, j.Intent.Fork.Submission)
	receipt, refused, reconciled := submittedReceipt(ctx, control, j.Op.ID, receipt, err, capabilityRefusal(err, nativeRefusal(err)))
	if refused {
		if cleanup := j.finishAgentForkSource(ctx); cleanup != nil {
			return cleanup
		}
		j.Written = false
		return j.fail(ctx, reconciled)
	}
	if reconciled != nil {
		return j.awaitSubmission(ctx, "worker_fork", err)
	}
	return j.confirmNativeFork(ctx, control, receipt)
}

func (j *Job) reconcileNativeFork(ctx context.Context, control rt.NativeForkControl) error {
	j.Written = true
	intent := j.Intent.Fork
	if intent.AgentGate != nil && !intent.AgentGate.Ready {
		if j.Intent.Stage != "managed_agent_prepare" {
			return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "managed Agent gate has no durable preparation stage"})
		}
		return j.advanceAgentFork(ctx, control)
	}
	request := intent.Submission
	if request.OperationID != j.Op.ID || request.Kind != j.Op.Kind || request.RequestDigest != nativeForkDigest(request) ||
		len(request.Parameters.Children) != len(j.Op.Children) || (!j.Op.SourceLockReleased && request.Expected != j.Binding.ExecutionRef()) {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "native fork intent differs from the durable source or child set"})
	}
	receipt, err := control.QueryOperation(ctx, j.Op.ID)
	if launchReceiptMissing(err) && !j.Op.SourceLockReleased {
		if intent.AgentGate != nil && intent.CancelRequested {
			return j.cancelUnsubmittedAgentFork(ctx)
		}
		return j.submitNativeFork(ctx, control)
	}
	if err != nil {
		return j.workerFailure(ctx, err)
	}
	if intent.RetryRequested {
		return j.reconcileForkRetry(ctx, control, receipt)
	}
	if intent.CancelRequested {
		return j.reconcileForkCancellation(ctx, control, receipt)
	}
	return j.confirmNativeFork(ctx, control, receipt)
}

func (j *Job) checkForkReceipt(receipt rt.OperationReceipt) error {
	intent := j.Intent.Fork
	request := intent.Submission
	progress := receipt.Fork
	if progress == nil || !receiptMatches(receipt, j.Op.ID, request.Kind, request.RequestDigest, j.Binding.RuntimeBundleID,
		request.Expected.InstanceID, request.Expected.ExecutionEpoch, &request.Expected.IncarnationID) ||
		progress.CaptureID == "" || progress.Stage == "" ||
		len(progress.Children) != len(j.Op.Children) || rt.ForkAdmission(progress.Admission) != rt.ForkAdmission(request.Parameters.Admission) ||
		progress.OriginalSourceDisposition != string(intent.SourceDisposition) ||
		(j.Op.SourceLockReleased && !progress.SourceReleased) {
		return &Failure{"RECOVERY_REQUIRED", "Worker fork receipt is outside the accepted source or cut"}
	}
	if !intent.memoryReceiptMatches(progress) {
		return &Failure{"RECOVERY_REQUIRED", "Worker fork memory provider differs from the accepted source or cut"}
	}
	var old struct {
		CaptureID string `json:"capture_id"`
	}
	if len(j.Op.Result) != 0 && (json.Unmarshal(j.Op.Result, &old) != nil || old.CaptureID != progress.CaptureID) {
		return &Failure{"RECOVERY_REQUIRED", "Worker fork capture changed after admission"}
	}
	return verifyForkReceiptChildren(request, progress)
}

func (i *nativeForkIntent) memoryReceiptMatches(p *rt.ForkProgress) bool {
	return i.RequestedMemoryBackend == p.RequestedMemoryForkBackend &&
		i.SelectedMemoryBackend == p.SelectedMemoryForkBackend && p.MemoryForkProfile == i.MemoryProfile
}

func (j *Job) checkForkAttempts(receipt rt.OperationReceipt) error {
	intent, progress := j.Intent.Fork, receipt.Fork
	if previous := intent.Receipt; previous != nil && (previous.Fork == nil || len(previous.Fork.Children) != len(progress.Children) || receipt.Revision < previous.Revision) {
		return &Failure{"RECOVERY_REQUIRED", "Worker fork receipt revision regressed"}
	}
	for ordinal, child := range progress.Children {
		if j.Op.Children[ordinal].State == "ready" {
			// The receipt in the dispatch journal committed with publication.
			// A published child's current binding may have since stopped or changed.
			if child.Phase != "COMPLETED" || child.Cancelled || intent.Receipt == nil ||
				intent.Receipt.Fork.Children[ordinal].IncarnationID == nil || child.IncarnationID == nil {
				return &Failure{"RECOVERY_REQUIRED", "Worker fork changed a previously published child"}
			}
		}
		if child.Attempt != j.Op.Children[ordinal].Attempt || (intent.Receipt == nil && child.ExecutionEpoch != 1) ||
			(intent.Receipt != nil && !sameForkAttempt(child, intent.Receipt.Fork.Children[ordinal])) {
			return &Failure{"RECOVERY_REQUIRED", "Worker fork changed a child outside a recorded retry"}
		}
		if intent.Receipt != nil && forkActivationRegressed(child, intent.Receipt.Fork.Children[ordinal]) {
			return &Failure{"RECOVERY_REQUIRED", "Worker fork no longer proves a recorded activation commit"}
		}
	}
	return nil
}

func (j *Job) confirmNativeFork(ctx context.Context, control rt.NativeForkControl, receipt rt.OperationReceipt) error {
	j.Written = true
	if err := j.checkForkReceipt(receipt); err != nil {
		return j.fail(ctx, err)
	}
	if err := j.checkForkAttempts(receipt); err != nil {
		return j.fail(ctx, err)
	}
	intent, progress := j.Intent.Fork, receipt.Fork
	admitted := make([]string, 0, len(progress.Children))
	for ordinal, child := range progress.Children {
		if forkAdmissionFailure(child.AdmissionError) == "" {
			admitted = append(admitted, j.Op.Children[ordinal].MachineID)
		}
	}
	result := map[string]any{"machine_id": j.Op.MachineID, "capture_id": progress.CaptureID,
		"admission": rt.ForkAdmission(intent.Submission.Parameters.Admission), "admitted_child_ids": admitted}
	if intent.SelectedMemoryBackend != "" {
		result["requested_memory_fork_backend"] = intent.RequestedMemoryBackend
		result["selected_memory_fork_backend"] = intent.SelectedMemoryBackend
		if intent.MemoryProfile != "" {
			result["memory_fork_profile"] = intent.MemoryProfile
		}
	}
	if gate := intent.AgentGate; gate != nil {
		if progress.SourceReleased && progress.CaptureID != "" && gate.CaptureObservedAt == nil {
			observed := time.Now().UTC()
			gate.CaptureObservedAt = &observed
		}
		if !gate.AutomationOnly {
			result["managed_agent_sessions"] = gate.Sessions
		}
		if gate.CaptureObservedAt != nil {
			result["vm_capture"] = map[string]any{"capture_id": progress.CaptureID, "observed_at": gate.CaptureObservedAt}
		}
		if progress.SourceReleased && !j.Op.SourceLockReleased {
			if err := j.finishAgentForkSource(ctx); err != nil {
				return err
			}
		}
	}
	durable := receipt
	durable.ChildReady = nil
	intent.Receipt = &durable
	intent.rememberAbortedActivation(receipt)
	step := registry.TransitionRequest{State: registry.Observing, Stage: progress.Stage, Effect: registry.EffectUnknown, Result: JSON(result), Dispatch: JSON(j.Intent)}
	if receipt.Phase == "ABORTED" && receipt.Decision == "ABORT" && !j.Op.SourceLockReleased {
		return j.confirmForkAbort(ctx, control, receipt, step)
	}
	if (receipt.Phase != "NEW" && receipt.Phase != "COMPLETED") || receipt.Decision != "NONE" ||
		(receipt.Phase == "COMPLETED" && (!progress.SourceReleased || progress.Stage != "complete")) {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "Worker fork phase has an unrecognized disposition"})
	}
	if !progress.SourceReleased {
		return j.awaitNativeRevision(ctx, receipt, j.recordForkProgress(ctx, step))
	}
	step.SourceDisposition = intent.SourceDisposition
	if !j.Op.SourceLockReleased {
		step.ReleaseSourceLock = true
		return j.recordForkProgress(ctx, step)
	}
	return j.confirmForkChildren(ctx, receipt, step, result)
}

func (j *Job) confirmForkAbort(ctx context.Context, control rt.NativeForkControl, receipt rt.OperationReceipt, step registry.TransitionRequest) error {
	progress := receipt.Fork
	j.Intent.Fork.setUnpublishedEffect(&step)
	if step.FencedActivationFailure && (!progress.SourceReleased || progress.Stage != "aborted") {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "Worker has no fenced disposition for the committed fork target"})
	}
	state := registry.Failed
	code := "NATIVE_FORK_ABORTED"
	if progress.SourceReleased && progress.Stage == "aborted" {
		cancelled := step.Effect == registry.EffectNone && progress.Outcome == "cancelled" &&
			progress.Error == nil && allAdmittedTargetsCancelled(progress.Children)
		for ordinal, child := range progress.Children {
			if child.Phase != "ABORTED" && child.Phase != "RESERVED" {
				return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "aborted fork still has a dispatched child"})
			}
			childCode := code
			if refusal := forkAdmissionFailure(child.AdmissionError); refusal != "" {
				childCode = refusal
			}
			step.ForkChildren = append(step.ForkChildren, registry.ForkChildTransition{Ordinal: ordinal, State: "quarantined", ErrorCode: childCode})
		}
		inventory, err := control.NativeInventory(ctx, j.Intent.Fork.Submission.Expected)
		if errors.Is(err, rt.ErrUnavailable) {
			return err
		}
		if err == nil && inventory.Execution.ExecutionRef == j.Intent.Fork.Submission.Expected &&
			inventory.Inventory.SourceDisposition == string(j.Intent.Fork.SourceDisposition) {
			step.SourceDisposition = j.Intent.Fork.SourceDisposition
			step.ReleaseSourceLock = true
		} else {
			step.SourceDisposition = registry.SourceUnknown
		}
		if cancelled {
			state, code = registry.Cancelled, "FORK_CANCELLED"
			for i := range step.ForkChildren {
				if step.ForkChildren[i].ErrorCode != "RESOURCE_LIMIT" && step.ForkChildren[i].ErrorCode != "RESOURCE_PRESSURE" {
					step.ForkChildren[i].ErrorCode = code
				}
			}
		}
	}
	step.Error = JSON(map[string]string{"code": code, "message": "Worker ended the fork before a child was published"})
	return j.finish(ctx, state, step)
}

func verifyForkReceiptChildren(request rt.ForkSubmission, progress *rt.ForkProgress) error {
	instances, operations := map[string]bool{}, map[string]bool{}
	for ordinal, child := range progress.Children {
		if child.Name != request.Parameters.Children[ordinal] || child.OperationID == "" || child.InstanceID == "" ||
			child.OperationID == request.OperationID || child.InstanceID == request.Expected.InstanceID ||
			instances[child.InstanceID] || operations[child.OperationID] || child.ExecutionEpoch < 1 || child.Attempt < 0 {
			return &Failure{"RECOVERY_REQUIRED", "Worker fork child differs from the accepted ordered child set"}
		}
		if child.AdmissionError != "" {
			unlaunched := child.Phase == "ABORTED" && child.IncarnationID == nil && !child.Cancelled && !child.HasProductVolumes
			budgetRefusal := forkAdmissionFailure(child.AdmissionError) != "" && request.Parameters.Admission == rt.ForkBestEffort &&
				child.ExecutionEpoch == 1 && child.Attempt == 0
			lostCapture := child.AdmissionError == "E_CAPTURE_LOST" && progress.SelectedMemoryForkBackend == "kernel_cow" &&
				progress.SourceReleased && (progress.Stage == "children" || progress.Stage == "complete")
			if !unlaunched || (!budgetRefusal && !lostCapture) {
				return &Failure{"RECOVERY_REQUIRED", "Worker fork child reports an inconsistent unlaunched failure"}
			}
		}
		if child.ActivationDecision != "" && (!knownActivationDecision(child.ActivationDecision) ||
			child.IncarnationID == nil || *child.IncarnationID == "" || *child.IncarnationID == request.Expected.IncarnationID ||
			child.Phase == "RESERVED" || (child.Cancelled && child.ActivationDecision == "commit")) {
			return &Failure{"RECOVERY_REQUIRED", "Worker fork activation decision has no matching child execution"}
		}
		instances[child.InstanceID], operations[child.OperationID] = true, true
	}
	return nil
}

func sameForkAttempt(a, b rt.ForkChildReceipt) bool {
	captureLostBeforeLaunch := b.Phase == "RESERVED" && b.AdmissionError == "" && a.AdmissionError == "E_CAPTURE_LOST"
	return a.Name == b.Name && a.InstanceID == b.InstanceID && a.OperationID == b.OperationID &&
		a.ExecutionEpoch == b.ExecutionEpoch && a.Attempt == b.Attempt && (a.AdmissionError == b.AdmissionError || captureLostBeforeLaunch) &&
		(b.IncarnationID == nil || (a.IncarnationID != nil && *a.IncarnationID == *b.IncarnationID)) && (!b.Cancelled || a.Cancelled)
}

func forkActivationRegressed(current, prior rt.ForkChildReceipt) bool {
	return prior.ActivationDecision == "commit" && current.ActivationDecision != "commit"
}

func forkAdmissionFailure(code string) string {
	return map[string]string{"E_RESOURCE_LIMIT": "RESOURCE_LIMIT", "E_RESOURCE_PRESSURE": "RESOURCE_PRESSURE"}[code]
}

func allAdmittedTargetsCancelled(children []rt.ForkChildReceipt) bool {
	cancelled := false
	for _, child := range children {
		if child.Cancelled {
			cancelled = true
		} else if forkAdmissionFailure(child.AdmissionError) == "" {
			return false
		}
	}
	return cancelled
}

func (j *Job) recordForkProgress(ctx context.Context, step registry.TransitionRequest) error {
	if !step.ReleaseSourceLock && len(step.ForkChildren) == 0 && len(step.ForkRetryOrdinals) == 0 &&
		j.Op.State == step.State && j.Op.Stage == step.Stage && j.Op.Effect == step.Effect && j.Op.SourceDisposition == step.SourceDisposition &&
		bytes.Equal(j.Op.Result, step.Result) && (len(step.Dispatch) == 0 || bytes.Equal(j.Op.Dispatch, step.Dispatch)) {
		return nil
	}
	return j.transition(ctx, step)
}

func (j *Job) confirmForkChildren(ctx context.Context, receipt rt.OperationReceipt, step registry.TransitionRequest, result map[string]any) error {
	proofs, err := forkChildWitnesses(receipt)
	if err != nil {
		return err
	}
	bindings, err := j.DB.ForkBindings(ctx, j.Op.ID)
	if err != nil {
		return err
	}
	evidence := make([]forkChildEvidence, len(j.Op.Children))
	for ordinal, child := range j.Op.Children {
		if child.State == "pending" && receipt.Fork.Children[ordinal].Phase == "COMPLETED" {
			evidence[ordinal] = j.readForkChild(ctx, bindings[child.BindingID], child, receipt.Fork.Children[ordinal], proofs[ordinal])
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	allWritersObserved := j.verifyForkSiblingEvidence(receipt.Fork.Children, evidence)
	var projections []forkVolumeProjection
	var pausedChildren []registry.OperationChild
	gate := j.Intent.Fork.AgentGate
	ready, failed := 0, 0
	for _, child := range j.Op.Children {
		if child.State == "ready" {
			ready++
		} else if child.State == "quarantined" {
			failed++
		}
	}
	var conflict, proofUnavailable error
	managedRevisionChecked := false
	for ordinal, child := range j.Op.Children {
		if child.State != "pending" {
			continue
		}
		workerChild := receipt.Fork.Children[ordinal]
		switch workerChild.Phase {
		case "RESERVED", "NEW":
			if receipt.Phase == "COMPLETED" {
				conflict = &Failure{"RECOVERY_REQUIRED", "Worker completed the fork with a pending child"}
			}
		case "ABORTED":
			code := "NATIVE_CHILD_ABORTED"
			if workerChild.AdmissionError == "E_CAPTURE_LOST" {
				code = "CAPTURE_LOST"
			} else if refusal := forkAdmissionFailure(workerChild.AdmissionError); refusal != "" {
				code = refusal
			} else if workerChild.Cancelled {
				code = "FORK_CHILD_CANCELLED"
			}
			step.ForkChildren = append(step.ForkChildren, registry.ForkChildTransition{Ordinal: ordinal, State: "quarantined", ErrorCode: code})
			failed++
		case "COMPLETED":
			verified := evidence[ordinal]
			if errors.Is(verified.err, rt.ErrUnavailable) {
				proofUnavailable = verified.err
				continue
			}
			if verified.err != nil {
				conflict = verified.err
				continue
			}
			if !allWritersObserved {
				continue
			}
			ref := verified.change.Observation.Native.Execution
			if gate != nil {
				if !managedRevisionChecked {
					current, err := j.DB.GetOperation(ctx, j.Op.ID)
					if err != nil {
						return err
					}
					if current.Version != j.Op.Version {
						return registry.ErrRevision
					}
					managedRevisionChecked = true
				}
				if err := j.completeAgentForkChild(ctx, verified.binding, ref); err != nil {
					if errors.Is(err, rt.ErrUnavailable) {
						proofUnavailable = err
					} else {
						conflict = err
					}
					continue
				}
			}
			if prepare := j.Engine.PrepareForkCredentials; prepare != nil {
				if err := prepare(ctx, j.Op.MachineID, verified.binding, ref); err != nil {
					if errors.Is(err, rt.ErrUnavailable) {
						proofUnavailable = err
					} else {
						conflict = err
					}
					continue
				}
			}
			step.ForkChildren = append(step.ForkChildren, verified.change)
			if gate != nil && gate.CaptureAutomation && !gate.OmitAutomations || len(j.Intent.Fork.PausedJobs) != 0 {
				pausedChildren = append(pausedChildren, child)
			}
			if verified.projection != nil {
				projections = append(projections, *verified.projection)
			}
			ready++
		default:
			conflict = &Failure{"RECOVERY_REQUIRED", "Worker returned an unrecognized child phase"}
		}
	}
	if len(projections) != 0 || len(pausedChildren) != 0 {
		step.Apply = func(ctx context.Context, tx *sql.Tx) error {
			for _, child := range pausedChildren {
				if gate != nil {
					if err := j.savePausedForkAutomations(ctx, tx, child.MachineID, gate.Automations); err != nil {
						return err
					}
				} else if err := j.RestorePausedJobDefinitions(ctx, tx, child.MachineID, j.Intent.Fork.PausedJobs); err != nil {
					return err
				}
			}
			for _, projection := range projections {
				for _, product := range projection.volumes {
					child := projection.child
					if err := volumes.Apply(ctx, tx, product.VolumeRoute, product.Name, child.MachineID,
						child.BindingID, projection.attachments[product.ID], "attach", product.VolumeObservation); err != nil {
						return err
					}
				}
			}
			return nil
		}
	}
	count := j.Intent.Fork.PausedJobCount
	if gate != nil && gate.CaptureAutomation {
		count = len(gate.Automations)
	}
	if count > 0 {
		result["paused_automations"] = ready * count
		result["automation_restore_command"] = "sandboxctl run restart JOB"
		step.Result = JSON(result)
	}

	if ready > 0 {
		step.Effect = registry.EffectPartial
		if j.Op.Kind == rt.IndependentFork {
			result["child_machine_id"] = j.Op.Children[0].MachineID
			step.Result = JSON(result)
		}
	}
	if conflict != nil {
		if err := j.recordForkProgress(ctx, step); err != nil {
			return err
		}
		return j.fail(ctx, conflict)
	}
	if receipt.Phase != "COMPLETED" || ready+failed != len(j.Op.Children) {
		if err := j.recordForkProgress(ctx, step); err != nil {
			return err
		}
		if receipt.Phase == "NEW" {
			return j.awaitNativeRevision(ctx, receipt, nil)
		}
		// A completed receipt has no later revision to wake a missing child proof.
		return proofUnavailable
	}
	if ready == 0 {
		j.Intent.Fork.setUnpublishedEffect(&step)
		if step.Effect == registry.EffectNone && allAdmittedTargetsCancelled(receipt.Fork.Children) {
			step.Error = JSON(map[string]string{"code": "FORK_CANCELLED", "message": "Worker confirmed cancellation of every admitted target"})
			return j.finish(ctx, registry.Cancelled, step)
		}
		step.Error = JSON(map[string]string{"code": "NATIVE_FORK_NO_CHILDREN", "message": "Worker completed the fork without a ready child"})
		return j.finish(ctx, registry.Failed, step)
	}
	if failed == 0 {
		step.Effect = registry.EffectApplied
	}
	return j.Done(ctx, step)
}

type forkVolumeProjection struct {
	child       registry.OperationChild
	attachments map[string]string
	volumes     []volumes.Volume
}

type forkChildEvidence struct {
	binding    registry.Binding
	change     registry.ForkChildTransition
	projection *forkVolumeProjection
	err        error
}

func forkChildWitnesses(receipt rt.OperationReceipt) ([]*rt.LaunchObservation, error) {
	children := receipt.Fork.Children
	proofs := make([]*rt.LaunchObservation, len(children))
	for i := range receipt.ChildReady {
		proof := &receipt.ChildReady[i]
		ordinal := proof.Ordinal
		if ordinal < 0 || ordinal >= len(children) || proofs[ordinal] != nil {
			return nil, rt.ErrUncertain
		}
		child := children[ordinal]
		if child.Phase != "COMPLETED" || proof.OperationID != child.OperationID || child.IncarnationID == nil ||
			proof.Observation.Execution.ExecutionRef != (rt.ExecutionRef{InstanceID: child.InstanceID,
				IncarnationID: *child.IncarnationID, ExecutionEpoch: child.ExecutionEpoch}) {
			return nil, rt.ErrUncertain
		}
		proofs[ordinal] = &proof.Observation
	}
	return proofs, nil
}

func (j *Job) readForkChild(ctx context.Context, binding registry.Binding, child registry.OperationChild, receipt rt.ForkChildReceipt, proof *rt.LaunchObservation) forkChildEvidence {
	if binding.ID == "" || binding.BundleRoute().Key() != j.Op.BundleRoute().Key() {
		return forkChildEvidence{err: registry.ErrStaleObservation}
	}
	x, disks, err := forkChildObservation(binding, j.Intent.Fork.Submission.Expected, receipt, proof)
	if err != nil {
		return forkChildEvidence{err: err}
	}
	if policies := j.Intent.Fork.Submission.Parameters.ChildNetworkPolicies; len(policies) != 0 {
		if child.Ordinal < 0 || child.Ordinal >= len(policies) {
			return forkChildEvidence{err: registry.ErrStaleObservation}
		}
		x.Native.InitialNetworkPolicy = policies[child.Ordinal]
	}
	result := forkChildEvidence{
		binding: binding,
		change:  registry.ForkChildTransition{Ordinal: child.Ordinal, State: "ready", Observation: &x, ResourceProof: disks},
	}
	if !receipt.HasProductVolumes {
		return result
	}
	if len(proof.ProductAttachments) == 0 {
		result.err = &Failure{"RECOVERY_REQUIRED", "child product volumes have no matching Worker receipt"}
		return result
	}
	products, err := j.observeRestoredVolumes(ctx, proof.VerifiedInventory(), proof.VolumeMap, proof.ProductAttachments)
	result.err = err
	if err == nil {
		result.projection = &forkVolumeProjection{child: child, attachments: proof.ProductAttachments, volumes: products}
	}
	return result
}

// Only the Worker can attest a live child. All publication paths consume the
// same incarnation, block writers, native capabilities and process identity.
func forkChildObservation(binding registry.Binding, source rt.ExecutionRef, child rt.ForkChildReceipt, proof *rt.LaunchObservation) (registry.Observation, []rt.ForkDiskEvidence, error) {
	var none registry.Observation
	if child.Name != binding.RuntimeName || child.IncarnationID == nil || *child.IncarnationID == "" || *child.IncarnationID == source.IncarnationID {
		return none, nil, &Failure{"RECOVERY_REQUIRED", "Worker child differs from the independent execution intent"}
	}
	if proof == nil {
		return none, nil, rt.ErrUnavailable
	}
	ref := rt.ExecutionRef{InstanceID: child.InstanceID, IncarnationID: *child.IncarnationID, ExecutionEpoch: child.ExecutionEpoch}
	inv := proof.VerifiedInventory()
	evidence := inv.ForkEvidence()
	disks := evidence.Disks
	if inv.Execution.RouteID != "deep" || !validRunningInventory(inv, ref, binding.RuntimeBundleID) || disks == nil {
		return none, nil, &Failure{"RECOVERY_REQUIRED", "child has no verified live inventory with independent block writers"}
	}
	x := runningForkObservation(binding, ref, inv, evidence)
	return x, disks, nil
}

// Verify all available evidence before any managed child disposition or
// publication. A collision between unpublished children disqualifies both;
// a published child's durable proof remains in force for future attempts.
func (j *Job) verifyForkSiblingEvidence(receipts []rt.ForkChildReceipt, evidence []forkChildEvidence) bool {
	const established = -1
	incarnations := map[string]int{j.Intent.Fork.Submission.Expected.IncarnationID: established}
	volumes, heads := map[string]int{}, map[string]int{}
	conflicts := make(map[int]bool)
	claim := func(owners map[string]int, id string, owner int) {
		if prior, exists := owners[id]; exists {
			conflicts[owner] = true
			conflicts[prior] = true
		} else {
			owners[id] = owner
		}
	}
	claimWriters := func(disks []rt.ForkDiskEvidence, owner int) {
		for _, disk := range disks {
			if !disk.ReadOnly {
				claim(volumes, disk.VolumeID, owner)
				claim(heads, disk.WritableHeadID, owner)
			}
		}
	}
	source := j.Intent.Fork.SourceDisks
	claimWriters(source, established)
	for ordinal, child := range j.Op.Children {
		if child.State == "ready" {
			if id := receipts[ordinal].IncarnationID; id != nil {
				claim(incarnations, *id, established)
			}
			claimWriters(child.ResourceProof, established)
		}
	}

	devices := make(map[string]rt.ForkDiskEvidence, len(source))
	for _, disk := range source {
		devices[disk.DeviceID] = disk
	}
	allWritersObserved := true
	for ordinal, child := range j.Op.Children {
		if child.State != "pending" || receipts[ordinal].Phase != "COMPLETED" {
			continue
		}
		verified := evidence[ordinal]
		if verified.change.Observation == nil {
			allWritersObserved = false
			continue
		}
		claim(incarnations, verified.change.Observation.Native.Execution.IncarnationID, ordinal)
		disks := verified.change.ResourceProof
		claimWriters(disks, ordinal)
		if len(devices) == 0 || len(disks) != len(devices) {
			conflicts[ordinal] = true
		}
		for _, disk := range disks {
			original, ok := devices[disk.DeviceID]
			if !ok || original.ReadOnly != disk.ReadOnly || original.Role != disk.Role {
				conflicts[ordinal] = true
			}
		}
	}
	for ordinal := range conflicts {
		if ordinal != established {
			evidence[ordinal].err = &Failure{"RECOVERY_REQUIRED", "child has no verified live inventory with independent incarnation and block writers"}
		}
	}
	return allWritersObserved
}
