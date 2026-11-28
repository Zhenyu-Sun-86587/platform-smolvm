package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"

	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/automationdocs"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/tasks"
)

type managedAutomationCapture struct {
	OperationID    string                       `json:"operation_id"`
	CaptureID      string                       `json:"capture_id"`
	Source         tasks.Binding                `json:"source"`
	Execution      rt.ExecutionRef              `json:"execution"`
	BarrierDigest  string                       `json:"barrier_digest,omitempty"`
	ManifestDigest string                       `json:"manifest_digest,omitempty"`
	Jobs           []capturedSnapshotAutomation `json:"jobs,omitempty"`
}

type capturedSnapshotAutomation struct {
	Definition  automation.JobRecord `json:"definition"`
	Description json.RawMessage      `json:"description,omitempty"`
}

type managedSnapshotMetadata struct {
	ManagedAutomations  bool `json:"managed_automations,omitempty"`
	CapturedAutomations *int `json:"captured_automations,omitempty"`
}

type capturedSnapshotOperation struct {
	ID                                     string
	Kind, State, Request, Dispatch, Result sql.NullString
}

func (j *Job) resolveManagedSnapshot(request statePointRequest, operation capturedSnapshotOperation, machine, captureID, manifest, manifestDigest string) error {
	var policy managedSnapshotMetadata
	if err := json.Unmarshal([]byte(manifest), &policy); err != nil {
		return err
	}
	selected := registry.IsManagedAutomationSnapshot(registry.Operation{Kind: operation.Kind.String, Request: []byte(operation.Request.String)})
	if j.Op.Kind == rt.VMRollback && (policy.ManagedAutomations || selected || request.ManagedAutomations) {
		// The native rescue fence stops the old VM, but the rollback reuses
		// its binding and Job IDs. It cannot publish an independent ownership
		// namespace or safely adopt a historical managed capture under it.
		return &Failure{"MANAGED_AUTOMATION_ROLLBACK_UNSUPPORTED", "managed Automation snapshots require restore to a new machine"}
	}
	if !policy.ManagedAutomations && !selected && !request.ManagedAutomations {
		return nil
	}

	unproven := &Failure{"MANAGED_AUTOMATION_SNAPSHOT_UNPROVEN", "selected snapshot has no matching durable managed Automation capture"}
	if !policy.ManagedAutomations || !selected || policy.CapturedAutomations == nil ||
		operation.State.String != registry.Succeeded || j.Intent.SourceTaskBinding == nil ||
		!statePointDigestValid(manifestDigest) || machine == j.Op.MachineID {
		return unproven
	}
	var saved struct {
		managedSnapshotMetadata
		StatePoint rt.StatePointProgress `json:"statepoint"`
	}
	if err := json.Unmarshal([]byte(operation.Result.String), &saved); err != nil || !saved.ManagedAutomations ||
		saved.CapturedAutomations == nil || *saved.CapturedAutomations != *policy.CapturedAutomations ||
		saved.StatePoint.CaptureID != captureID || saved.StatePoint.ManifestDigest != manifestDigest || !saved.StatePoint.SourceReleased {
		return unproven
	}
	var capture Intent
	if err := json.Unmarshal([]byte(operation.Dispatch.String), &capture); err != nil {
		return unproven
	}
	gate := capture.ManagedSnapshot
	if !validManagedCheckpointRequest(gate, capture.StatePoint) || !capture.SnapshotSendAttempted || !capture.SnapshotSourceThawed ||
		gate.OperationID != operation.ID || gate.CaptureID != captureID || gate.Source != *j.Intent.SourceTaskBinding ||
		!statePointDigestValid(gate.BarrierDigest) || len(gate.Jobs) != *policy.CapturedAutomations {
		return unproven
	}
	seen := make(map[string]bool, len(gate.Jobs))
	for _, saved := range gate.Jobs {
		job := saved.Definition
		if job.MachineID != machine || !filepath.IsAbs(job.EntryPath) || filepath.Clean(job.EntryPath) != job.EntryPath ||
			job.ID != automation.JobID(machine, job.EntryPath) || seen[job.ID] {
			return unproven
		}
		switch job.State {
		case "running", "background", "retrying", "blocked", "paused":
		default:
			return unproven
		}
		seen[job.ID] = true
	}
	gate.ManifestDigest, j.Intent.ManagedSnapshot = manifestDigest, gate
	return nil
}

func (j *Job) disposeManagedSnapshot(ctx context.Context, ref rt.ExecutionRef, gate *managedAutomationCapture) ([]tasks.Task, error) {
	child := j.Binding
	child.RuntimeInstanceObjectID, child.IncarnationID, child.ExecutionEpoch = ref.InstanceID, ref.IncarnationID, ref.ExecutionEpoch
	target := GuestBinding(child)
	reply, err := j.Call(ctx, child, tasks.Request{Method: "complete_managed_snapshot", OperationID: j.Op.ID,
		CaptureOperationID: gate.OperationID, CaptureDigest: gate.BarrierDigest, Source: &gate.Source, Binding: target})
	if err != nil {
		var refusal *tasks.RPCError
		if errors.As(err, &refusal) && refusal.Code != "TASK_TRANSITION_PENDING" {
			return nil, &Failure{"RECOVERY_REQUIRED", "restored Automation freezer disposition was refused: " + refusal.Error()}
		}
		return nil, errors.Join(rt.ErrUnavailable, err)
	}
	if reply.Binding == nil || *reply.Binding != *target {
		return nil, &Failure{"RECOVERY_REQUIRED", "restored Automation freezer did not prove its target binding"}
	}
	for _, task := range reply.Tasks {
		if task.ID == "" || task.MachineID != target.MachineID || task.Namespace != target.Namespace || task.Generation != target.Generation {
			return nil, &Failure{"RECOVERY_REQUIRED", "restored Task index contains a different binding"}
		}
	}
	return reply.Tasks, nil
}

func (j *Job) savePausedSnapshotAutomations(ctx context.Context, tx *sql.Tx, saved []capturedSnapshotAutomation) error {
	for _, item := range saved {
		// The opaque actor reference also supports verification of legacy source bindings.
		job := pausedAutomation(j.Op.MachineID, item.Definition)
		for i := range job.Bindings {
			job.Bindings[i].ConnectionID = ""
		}
		if err := automation.SaveJob(ctx, tx, job); err != nil {
			return err
		}
		if err := automationdocs.RestoreSnapshotDescription(ctx, tx, job.ID, job.SourceHash, item.Description); err != nil {
			return err
		}
	}
	return nil
}

func (j *Job) driveManagedAutomationCheckpoint(ctx context.Context, control rt.StatePointControl) error {
	if j.Intent.SnapshotCancelRequested && (!j.Intent.SnapshotSendAttempted || j.Intent.SnapshotRefusal != nil) {
		return j.cancelManagedCheckpoint(ctx)
	}
	if j.Intent.SnapshotRefusal != nil {
		return j.failUnsubmittedManagedCheckpoint(ctx, j.Intent.SnapshotRefusal)
	}
	var prepared *rt.StatePointSubmission
	if j.Intent.ManagedSnapshot == nil {
		if err := j.prepareDispatch(ctx); err != nil || j.Op.Terminal() {
			return err
		}
		if j.Binding.PowerState != registry.PowerRunning {
			return j.fail(ctx, &Failure{"STATE_CONFLICT", "managed Automation capture requires a running source"})
		}
		request, err := j.prepareStatePoint(ctx, control, rt.VMSnapshot)
		if errors.Is(err, rt.ErrUnavailable) {
			return err
		}
		if err != nil {
			return j.fail(ctx, err)
		}
		j.Intent.ManagedSnapshot = &managedAutomationCapture{OperationID: j.Op.ID, CaptureID: request.Parameters.CaptureID,
			Source: *j.Intent.SourceTaskBinding, Execution: j.Binding.ExecutionRef()}
		prepared = &request
		// This intent owns cleanup even if the prepare reply is lost.
		if err := j.Stage(ctx, "automation_snapshot_prepare", ""); err != nil {
			return err
		}
	}

	gate := j.Intent.ManagedSnapshot
	if gate.OperationID != j.Op.ID || gate.Source != *GuestBinding(j.Binding) || gate.Execution != j.Binding.ExecutionRef() {
		j.Written = true
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "managed Automation capture source changed"})
	}
	receipt, err := control.QueryOperation(ctx, j.Op.ID)
	if err == nil {
		if !j.Intent.SnapshotSendAttempted || j.Intent.StatePoint == nil || !statePointDigestValid(gate.BarrierDigest) {
			j.Written = true
			return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "Worker receipt lacks the persisted managed Automation capture"})
		}
		return j.confirmManagedCheckpoint(ctx, control, receipt)
	}
	if !launchReceiptMissing(err) {
		return err
	}
	if j.Intent.SnapshotSourceThawed {
		j.Written = true
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "Worker lost a managed snapshot receipt after the source was thawed"})
	}
	if j.Intent.StatePoint == nil {
		if prepared == nil {
			dispatch, err := j.prepareStatePoint(ctx, control, rt.VMSnapshot)
			if err != nil {
				return j.failUnsubmittedManagedCheckpoint(ctx, err)
			}
			prepared = &dispatch
		}
		if prepared.Parameters.CaptureID != gate.CaptureID {
			return j.failUnsubmittedManagedCheckpoint(ctx, &Failure{"RECOVERY_REQUIRED", "managed capture identifier changed"})
		}
		if err := j.prepareManagedCheckpoint(ctx, gate); err != nil {
			return j.failUnsubmittedManagedCheckpoint(ctx, err)
		}
		j.Intent.StatePoint = prepared
		if err := j.Stage(ctx, "statepoint_dispatch", ""); err != nil {
			return err
		}
	} else if err := j.verifyManagedCheckpoint(ctx, gate); err != nil {
		if j.Intent.SnapshotSendAttempted {
			// The cut may still be settling after a transport error. An
			// authoritative receipt must be checked before source release.
			return err
		}
		return j.failUnsubmittedManagedCheckpoint(ctx, err)
	}

	if !j.Intent.SnapshotSendAttempted {
		if err := j.DB.CheckGuestDispatch(ctx, j.Op.ID); err != nil {
			if errors.Is(err, registry.ErrGuestAuthorityRevoked) {
				return j.failUnsubmittedManagedCheckpoint(ctx, &Failure{"PERMISSION_DENIED", err.Error()})
			}
			return err
		}
		j.Intent.SnapshotSendAttempted = true
		if err := j.Stage(ctx, "statepoint_dispatch", ""); err != nil {
			return err
		}
	}
	request := j.Intent.StatePoint
	if !validManagedCheckpointRequest(gate, request) {
		j.Written = true
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "managed StatePoint dispatch intent changed"})
	}
	receipt, err = control.SubmitStatePoint(ctx, *request)
	if err == nil {
		return j.confirmManagedCheckpoint(ctx, control, receipt)
	}
	var capability *rt.CapabilityError
	refusal := statePointRefusal(err)
	if refusal == nil && errors.As(err, &capability) {
		refusal = capability
	}
	if refusal == nil {
		return err
	}
	prior, queryErr := control.QueryOperation(ctx, j.Op.ID)
	if queryErr == nil {
		return j.confirmManagedCheckpoint(ctx, control, prior)
	}
	if !launchReceiptMissing(queryErr) {
		return queryErr
	}
	if j.Intent.SnapshotCancelRequested {
		return j.cancelManagedCheckpoint(ctx)
	}
	return j.failUnsubmittedManagedCheckpoint(ctx, refusal)
}

func validManagedCheckpointRequest(gate *managedAutomationCapture, request *rt.StatePointSubmission) bool {
	return gate != nil && request != nil && request.Kind == rt.VMSnapshot && request.OperationID == gate.OperationID &&
		request.Parameters.CaptureID == gate.CaptureID && request.RequestDigest == statePointDigest(*request) &&
		request.Expected.InstanceID == gate.Execution.InstanceID && request.Expected.ExecutionEpoch == gate.Execution.ExecutionEpoch &&
		request.Expected.IncarnationID != nil && *request.Expected.IncarnationID == gate.Execution.IncarnationID
}

func (j *Job) readManagedCapture(ctx context.Context, gate *managedAutomationCapture) (*tasks.Capture, error) {
	reply, err := j.Call(ctx, j.Binding, tasks.Request{Method: "prepare_managed_snapshot", OperationID: gate.OperationID, CaptureDigest: gate.BarrierDigest})
	if err != nil {
		return nil, err
	}
	capture := reply.Capture
	if reply.Binding == nil || *reply.Binding != gate.Source || capture == nil || !capture.Ready ||
		capture.ReadyAt == nil || capture.ReadyAt.IsZero() || capture.Source != gate.Source ||
		capture.OperationID != gate.OperationID || capture.Purpose != tasks.ManagedSnapshotCapturePurpose || capture.Policy != "automations" {
		return nil, &Failure{"CAPABILITY_NOT_VERIFIED", "Guest did not prove the selected Automation cgroups frozen"}
	}
	return capture, nil
}

func (j *Job) verifyManagedCheckpoint(ctx context.Context, gate *managedAutomationCapture) error {
	capture, err := j.readManagedCapture(ctx, gate)
	if err != nil {
		return err
	}
	if capture.Digest() != gate.BarrierDigest {
		return &Failure{"CAPABILITY_NOT_VERIFIED", "Guest capture barrier changed after the saved definitions were fixed"}
	}
	return nil
}

func (j *Job) prepareManagedCheckpoint(ctx context.Context, gate *managedAutomationCapture) error {
	status, err := j.Call(ctx, j.Binding, tasks.Request{Method: "hello"})
	if err != nil {
		return err
	}
	if status.Hello == nil || !status.Hello.Cgroup || status.Hello.Protocol != tasks.ProtocolVersion {
		return &Failure{"CAPABILITY_NOT_VERIFIED", "Guest Task Manager or cgroup freezer is unavailable"}
	}
	if status.Binding == nil || *status.Binding != gate.Source || status.Hello.Transition != "" {
		if _, err := j.syncNativeTaskIndex(ctx, j.Binding); err != nil {
			return err
		}
	}
	capture, err := j.readManagedCapture(ctx, gate)
	if err != nil {
		return err
	}
	read, err := j.DB.ReadDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer read.Rollback()
	frozen := make(map[string]bool, len(capture.Frozen))
	for _, item := range capture.Frozen {
		if item.ManagedPayload == nil || item.ManagedPayload.AutomationRunID == "" || frozen[item.ManagedPayload.AutomationRunID] {
			return &Failure{"CAPABILITY_NOT_VERIFIED", "frozen Automation identity is missing or duplicated"}
		}
		run, err := automation.GetRun(ctx, read, item.ManagedPayload.AutomationRunID)
		if errors.Is(err, registry.ErrNotFound) || (err == nil && (run.MachineID != gate.Source.MachineID || run.TaskID != item.ID ||
			run.BindingID != gate.Source.Nonce || run.BindingGeneration != gate.Source.Generation || run.ProofHash == "" ||
			run.ExecutionEpoch > gate.Execution.ExecutionEpoch || (run.ExecutionEpoch == gate.Execution.ExecutionEpoch && run.IncarnationID != gate.Execution.IncarnationID))) {
			return &Failure{"CAPABILITY_NOT_VERIFIED", "frozen Automation does not match its accepted Task and execution"}
		}
		if err != nil {
			return err
		}
		frozen[run.ID] = true
	}
	jobs, err := j.captureAutomationDefinitions(ctx, read, frozen)
	if err != nil {
		return err
	}
	described := make([]capturedSnapshotAutomation, 0, len(jobs))
	for _, job := range jobs {
		description, err := automationdocs.CaptureSnapshotDescription(ctx, read, job.ID, job.SourceHash)
		if err != nil {
			return err
		}
		described = append(described, capturedSnapshotAutomation{Definition: job, Description: description})
	}
	gate.BarrierDigest, gate.Jobs = capture.Digest(), described
	return read.Commit()
}

func (j *Job) failUnsubmittedManagedCheckpoint(ctx context.Context, failure error) error {
	if ctx.Err() != nil || errors.Is(failure, rt.ErrUnavailable) || errors.Is(failure, rt.ErrUncertain) {
		return failure
	}
	if j.Intent.SnapshotRefusal == nil {
		j.Intent.SnapshotRefusal = &Failure{operationFailureCode(failure), failure.Error()}
		if err := j.transition(ctx, registry.TransitionRequest{State: j.Op.State, Stage: j.Op.Stage, Dispatch: JSON(j.Intent)}); err != nil {
			return err
		}
	}
	if err := j.thawManagedCheckpointSource(ctx); err != nil {
		return err
	}
	return j.Failed(ctx, registry.TransitionRequest{Effect: registry.EffectNone, Dispatch: JSON(j.Intent),
		Error: JSON(map[string]string{"code": j.Intent.SnapshotRefusal.Code, "message": j.Intent.SnapshotRefusal.Message})})
}

func (j *Job) thawManagedCheckpointSource(ctx context.Context) error {
	gate := j.Intent.ManagedSnapshot
	if gate == nil || j.Intent.SnapshotSourceThawed {
		return nil
	}
	if gate.Source != *GuestBinding(j.Binding) || gate.Execution != j.Binding.ExecutionRef() {
		return &Failure{"RECOVERY_REQUIRED", "cannot release an unverified managed Automation source"}
	}
	status, err := j.Call(ctx, j.Binding, tasks.Request{Method: "hello"})
	if err != nil {
		return err
	}
	if status.Hello == nil {
		return &Failure{"CAPABILITY_NOT_VERIFIED", "Guest Task capture status is unavailable"}
	}
	if barrier := status.Hello.Barrier; barrier != nil && barrier.OperationID == gate.OperationID {
		if status.Binding == nil || *status.Binding != gate.Source || barrier.Source != gate.Source ||
			barrier.Purpose != tasks.ManagedSnapshotCapturePurpose || barrier.Policy != "automations" {
			return &Failure{"RECOVERY_REQUIRED", "Guest source owns a different capture barrier"}
		}
		reply, err := j.Call(ctx, j.Binding, tasks.Request{Method: "finish_capture", OperationID: gate.OperationID})
		if err != nil {
			return err
		}
		if reply.Binding == nil || *reply.Binding != gate.Source {
			return &Failure{"CAPABILITY_NOT_VERIFIED", "Guest did not confirm release of frozen Automation tasks"}
		}
	} else if gate.BarrierDigest != "" && (status.Binding == nil || *status.Binding != gate.Source || status.Hello.Barrier != nil) {
		return &Failure{"RECOVERY_REQUIRED", "Guest does not prove the saved Automation barrier was released"}
	}
	j.Intent.SnapshotSourceThawed = true
	return nil
}

func (j *Job) confirmManagedCheckpoint(ctx context.Context, control rt.StatePointControl, receipt rt.OperationReceipt) error {
	if !validManagedCheckpointRequest(j.Intent.ManagedSnapshot, j.Intent.StatePoint) ||
		!statePointDigestValid(j.Intent.ManagedSnapshot.BarrierDigest) {
		j.Written = true
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "managed StatePoint receipt has no exact prepared dispatch"})
	}
	return j.confirmStatePoint(ctx, control, receipt)
}

func (j *Job) observeManagedCheckpointSource(ctx context.Context, control rt.StatePointControl, receipt rt.OperationReceipt) (bool, error) {
	point := receipt.StatePoint
	if point.ActivationDecision == "commit" || (receipt.Phase != "NEW" && receipt.Phase != "COMPLETED" && receipt.Phase != "ABORTED") {
		return true, j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "Worker did not prove a source-only managed checkpoint receipt"})
	}
	if point.SourceReleased && !j.Intent.SnapshotSourceThawed {
		if point.OriginalSourceDisposition != "RUNNING" {
			return true, j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "Worker did not return the original running Automation source"})
		}
		if err := j.thawManagedCheckpointSource(ctx); err != nil {
			return true, err
		}
		if err := j.persistManagedCheckpointThaw(ctx, registry.SourceRunning); err != nil {
			return true, err
		}
	}
	if receipt.Phase == "ABORTED" && !j.Intent.SnapshotSourceThawed {
		return true, j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "Worker aborted the snapshot without proving source release"})
	}
	if !j.Intent.SnapshotCancelRequested {
		return false, nil
	}
	switch receipt.Phase {
	case "ABORTED":
		if point.Error == "" && point.ErrorCode == "" {
			return true, j.cancelManagedCheckpoint(ctx)
		}
	case "NEW":
		if !point.SourceReleased {
			return true, j.requestWorkerCheckpointCancellation(ctx, control, receipt)
		}
		j.Intent.SnapshotCancelRequested = false
		return true, j.recordCheckpointCancellationRefusal(ctx, receipt.StatePoint.Stage, "the managed capture has passed its cancellation boundary")
	}
	return false, nil
}

func (j *Job) persistManagedCheckpointThaw(ctx context.Context, disposition registry.SourceDisposition) error {
	return j.transition(ctx, registry.TransitionRequest{State: j.Op.State, Stage: j.Op.Stage, Dispatch: JSON(j.Intent),
		SourceDisposition: disposition})
}

func (j *Job) requestWorkerCheckpointCancellation(ctx context.Context, control rt.StatePointControl, receipt rt.OperationReceipt) error {
	cancel, ok := control.(rt.ForkCancelControl)
	if !ok {
		j.Intent.SnapshotCancelRequested = false
		return j.recordCheckpointCancellationRefusal(ctx, receipt.StatePoint.Stage, "Worker cannot cancel an active managed snapshot")
	}
	request := j.Intent.StatePoint
	_, err := cancel.CancelFork(ctx, j.Op.ID, rt.ForkControl{RequestDigest: request.RequestDigest, Expected: j.Intent.ManagedSnapshot.Execution,
		ExpectedRevision: receipt.Revision})
	var fault *rt.Error
	if errors.As(err, &fault) {
		switch fault.NativeCode {
		case "E_STALE_REVISION", "E_ALREADY_COMMITTED":
			return nil
		case "E_OPERATION_HAS_EFFECTS", "E_CAPABILITY_UNSUPPORTED":
			j.Intent.SnapshotCancelRequested = false
			return j.recordCheckpointCancellationRefusal(ctx, receipt.StatePoint.Stage, fault.Message)
		}
	}
	return err
}

func (j *Job) recordCheckpointCancellationRefusal(ctx context.Context, stage, message string) error {
	if stage == "" {
		stage = "statepoint_pending"
	}
	return j.transition(ctx, registry.TransitionRequest{State: registry.Observing, Stage: stage, Effect: registry.EffectUnknown,
		Dispatch: JSON(j.Intent), Error: JSON(map[string]string{"code": "OPERATION_IN_PROGRESS", "message": message})})
}

func (j *Job) cancelManagedCheckpoint(ctx context.Context) error {
	if err := j.thawManagedCheckpointSource(ctx); err != nil {
		return err
	}
	return j.transition(ctx, registry.TransitionRequest{State: registry.Cancelled, Stage: "completed", Effect: registry.EffectNone,
		Dispatch: JSON(j.Intent), Error: JSON(map[string]string{"code": "SNAPSHOT_CANCELLED", "message": "managed Automation snapshot was cancelled"})})
}

// CancelManagedAutomationSnapshotTx commits cancellation before the lifecycle
// worker interprets it. It owns both native cancellation and Guest cleanup.
func (e *Engine) CancelManagedAutomationSnapshotTx(ctx context.Context, tx *sql.Tx, id string, version int64) (registry.Operation, error) {
	op, err := e.DB.GetOperationTx(ctx, tx, id)
	if err != nil {
		return op, err
	}
	if version != 0 && version != op.Version {
		return registry.Operation{}, registry.ErrRevision
	}
	if !registry.IsManagedAutomationSnapshot(op) || op.Terminal() || op.State == registry.RecoveryRequired {
		return registry.Operation{}, registry.ErrOperationState
	}
	if op.State == registry.Queued {
		return e.DB.TransitionTx(ctx, tx, op.ID, registry.TransitionRequest{State: registry.Cancelled,
			Stage: "completed", Effect: registry.EffectNone, ExpectedVersion: op.Version})
	}
	var intent Intent
	if err := json.Unmarshal(op.Dispatch, &intent); err != nil {
		return registry.Operation{}, err
	}
	if intent.SnapshotCancelRequested {
		return op, nil
	}
	if intent.SnapshotSourceThawed && intent.SnapshotSendAttempted {
		return registry.Operation{}, &Failure{"OPERATION_IN_PROGRESS", "the managed capture has returned its source and is settling"}
	}
	intent.SnapshotCancelRequested = true
	return e.DB.TransitionTx(ctx, tx, op.ID, registry.TransitionRequest{State: op.State, Stage: registry.ManagedAutomationSnapshotCancelling,
		Dispatch: JSON(intent), ExpectedVersion: op.Version})
}
