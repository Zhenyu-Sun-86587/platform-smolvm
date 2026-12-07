package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/volumes"
)

type dormantForkIntent struct {
	Power          registry.PowerState      `json:"source_power"`
	Source         rt.LaunchBinding         `json:"source"`
	Target         rt.LaunchBinding         `json:"target"`
	Restore        *rt.StatePointSubmission `json:"restore,omitempty"`
	DiskCapture    *rt.DiskBackupRequest    `json:"disk_capture,omitempty"`
	DiskReceipt    *rt.DiskBackupReceipt    `json:"disk_receipt,omitempty"`
	PausedJobs     json.RawMessage          `json:"paused_jobs,omitempty"`
	PausedJobCount int                      `json:"paused_job_count,omitempty"`
	Failure        *Failure                 `json:"failure,omitempty"`
}

type forkSlotLookup interface {
	DiscoverLaunchBinding(context.Context, string) (rt.LaunchBinding, error)
}

func (j *Job) driveDormantFork(ctx context.Context, routeErr error) error {
	lookup, ok := j.Runtime.(forkSlotLookup)
	if routeErr != nil || !ok {
		return j.failRouteError(ctx, j.Intent.DormantFork != nil, rt.FullStateUnavailable(j.Op.Kind, false))
	}
	if len(j.Op.Children) != 1 {
		return j.failBeforeDispatch(ctx, &Failure{"STATE_CONFLICT", "fork one child at a time from a hibernated or stopped source"})
	}
	child := j.Op.Children[0]
	childBinding, err := j.DB.GetBinding(ctx, child.BindingID)
	if err != nil {
		return err
	}
	if err := j.CheckSameRuntime(childBinding); err != nil {
		return j.failBeforeDispatch(ctx, err)
	}
	source := rt.LaunchBinding{InstanceID: j.Binding.RuntimeInstanceObjectID, ExecutionEpoch: j.Binding.ExecutionEpoch}
	if j.Intent.DormantFork == nil {
		if err := j.prepareDispatch(ctx); err != nil || j.Op.Terminal() {
			return err
		}
		var input struct {
			ManagedAgentSessions bool  `json:"managed_agent_sessions"`
			ManagedAutomations   *bool `json:"managed_automations"`
		}
		if err := json.Unmarshal(j.Op.Request, &input); err != nil {
			return j.fail(ctx, registry.ErrInvalid)
		}
		if input.ManagedAgentSessions {
			return j.fail(ctx, &Failure{"STATE_CONFLICT", "managed Agent fork requires a running source"})
		}
		if source.InstanceID == "" || source.ExecutionEpoch < 1 {
			return j.fail(ctx, &Failure{"STATE_CONFLICT", "fork needs an initialized System machine with a verified disk set"})
		}
		if err := verifyStoppedBinding(ctx, lookup.DiscoverLaunchBinding, j.Binding.RuntimeName, source); err != nil {
			return j.workerFailure(ctx, err)
		}
		target, err := lookup.DiscoverLaunchBinding(ctx, childBinding.RuntimeName)
		if err != nil {
			return j.workerFailure(ctx, err)
		}
		if target.InstanceID == "" || target.InstanceID == source.InstanceID || target.ExecutionEpoch != 0 || target.IncarnationID != nil {
			return j.fail(ctx, &Failure{"STATE_CONFLICT", "the fork child does not have a fresh Worker binding"})
		}
		plan := &dormantForkIntent{Power: j.Binding.PowerState, Source: source, Target: target}
		if input.ManagedAutomations == nil || *input.ManagedAutomations {
			plan.PausedJobs, plan.PausedJobCount, err = j.CapturePausedJobDefinitions(ctx, j.Binding.MachineID)
			if err != nil {
				return err
			}
		}
		if plan.Power == registry.PowerHibernated {
			if j.Binding.LastCaptureID == "" {
				return j.fail(ctx, &Failure{"MEMORY_FORK_UNAVAILABLE", "the hibernated source has no retained memory point"})
			}
			policy, err := j.DB.MachineNetworkPolicy(ctx, child.MachineID)
			if err != nil {
				return err
			}
			plan.Restore = &rt.StatePointSubmission{OperationID: j.Op.ID + "-saved", Kind: rt.VMRestore, Expected: target,
				Parameters: rt.StatePointParameters{Name: childBinding.RuntimeName,
					CaptureID: j.Binding.LastCaptureID, Mode: rt.RestoreCloneConflicts, NetworkPolicy: policy.RuntimePolicy()}}
			plan.Restore.RequestDigest = statePointDigest(*plan.Restore)
		} else {
			var ownerEpoch int64
			if err := j.DB.ReadDB().QueryRowContext(ctx, `SELECT COALESCE(migration_owner_epoch,binding_generation) FROM machines WHERE id=?`, j.Op.MachineID).Scan(&ownerEpoch); err != nil {
				return err
			}
			id := j.Op.ID + "-disks"
			plan.DiskCapture = &rt.DiskBackupRequest{Action: rt.DiskBackupCapture, AttemptID: id, BackupID: "backup_" + id,
				Expected:   rt.ExecutionRef{InstanceID: source.InstanceID, ExecutionEpoch: source.ExecutionEpoch},
				OwnerEpoch: ownerEpoch, BindingGeneration: j.Binding.Generation}
		}
		j.Intent.DormantFork = plan
		if err := j.Stage(ctx, "dormant_fork", "stopped_source"); err != nil {
			return err
		}
	}
	plan := j.Intent.DormantFork
	if source != plan.Source || j.Binding.PowerState != plan.Power || plan.Power == registry.PowerHibernated &&
		(plan.Restore == nil || j.Binding.LastCaptureID != plan.Restore.Parameters.CaptureID) {
		j.Written = true
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "the original fork source changed while its child was being created"})
	}
	if plan.Restore != nil {
		return j.restoreDormantFork(ctx, childBinding)
	}
	return j.startStoppedFork(ctx, childBinding)
}

func (j *Job) restoreDormantFork(ctx context.Context, child registry.Binding) error {
	control, ok := j.Runtime.(rt.StatePointControl)
	if !ok {
		return j.fail(ctx, &Failure{"MEMORY_FORK_UNAVAILABLE", "the Worker cannot restore the source machine's saved memory"})
	}
	request := *j.Intent.DormantFork.Restore
	receipt, err := control.QueryOperation(ctx, request.OperationID)
	if launchReceiptMissing(err) {
		if guard := j.DB.CheckGuestDispatch(ctx, j.Op.ID); guard != nil {
			if errors.Is(guard, registry.ErrGuestAuthorityRevoked) {
				return j.fail(ctx, &Failure{"PERMISSION_DENIED", guard.Error()})
			}
			return guard
		}
		reply, sendErr := control.SubmitStatePoint(ctx, request)
		var refused bool
		receipt, refused, err = submittedReceipt(ctx, control, request.OperationID, reply, sendErr, capabilityRefusal(sendErr, statePointRefusal(sendErr)))
		if refused {
			return j.fail(ctx, &Failure{"MEMORY_FORK_UNAVAILABLE", err.Error()})
		}
		if err != nil {
			return j.awaitSubmission(ctx, "dormant_fork", sendErr)
		}
	}
	if err != nil {
		return err
	}
	j.Written = true
	point := receipt.StatePoint
	if !receiptMatches(receipt, request.OperationID, "restore_target", request.RequestDigest, child.RuntimeBundleID,
		request.Expected.InstanceID, request.Expected.ExecutionEpoch, nil) || point == nil || point.CaptureID != request.Parameters.CaptureID {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "the Worker restore receipt differs from the saved-memory fork intent"})
	}
	switch receipt.Phase {
	case "NEW":
		return j.awaitNativeRevision(ctx, receipt, j.awaitStage(ctx, "dormant_fork", registry.SourceExited))
	case "ABORTED":
		if receipt.Decision != "ABORT" || receipt.Execution != nil || point.Stage != "aborted" {
			return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "the failed saved-memory fork lacks a fenced target outcome"})
		}
		const code = "MEMORY_FORK_UNAVAILABLE"
		reason := "the Worker aborted the retained execution before releasing the child"
		if message := strings.TrimSpace(point.Error); message != "" {
			reason = "could not restore the retained execution: " + message
		}
		detail := map[string]string{"code": code, "message": reason}
		if point.ErrorCode != "" {
			detail["reason_code"] = point.ErrorCode
		}
		step := registry.TransitionRequest{Effect: registry.EffectNone, SourceDisposition: registry.SourceExited, Error: JSON(detail)}
		if point.ActivationDecision == "commit" {
			step.Effect, step.FencedActivationFailure = registry.EffectUnknown, true
		}
		step.ForkChildren = []registry.ForkChildTransition{{Ordinal: 0, State: "quarantined", ErrorCode: code}}
		return j.Failed(ctx, step)
	case "COMPLETED":
		if receipt.Execution == nil || receipt.Decision != "NONE" || point.Stage != "released" || point.ActivationDecision != "commit" ||
			!statePointDigestValid(point.ManifestDigest) || point.RepresentationID == "" {
			return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "the saved-memory fork lacks its committed execution and capture evidence"})
		}
		return j.publishDormantFork(ctx, control, receipt, child, "saved-memory")
	default:
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "the Worker returned an invalid saved-memory fork phase"})
	}
}

func (j *Job) startStoppedFork(ctx context.Context, child registry.Binding) error {
	control, ok := j.Runtime.(rt.DiskBackupControl)
	launcher, canStart := j.Runtime.(rt.NativeLauncher)
	if !ok || !canStart {
		return j.fail(ctx, &Failure{"CAPABILITY_UNSUPPORTED", "the Worker cannot fork a fenced stopped System disk set"})
	}
	plan := j.Intent.DormantFork
	if plan.DiskReceipt == nil {
		if guard := j.DB.CheckGuestDispatch(ctx, j.Op.ID); guard != nil {
			if errors.Is(guard, registry.ErrGuestAuthorityRevoked) {
				return j.fail(ctx, &Failure{"PERMISSION_DENIED", guard.Error()})
			}
			return guard
		}
		receipt, err := control.DiskBackup(ctx, *plan.DiskCapture)
		if err != nil {
			return err
		}
		if receipt.AttemptID != plan.DiskCapture.AttemptID || receipt.BackupID != plan.DiskCapture.BackupID ||
			(receipt.Phase != "ready" && receipt.Phase != "failed") {
			return j.fail(ctx, rt.ErrUncertain)
		}
		if receipt.Phase == "failed" {
			return j.fail(ctx, &Failure{receipt.ErrorCode, receipt.Error})
		}
		plan.DiskReceipt = &receipt
		if err := j.Stage(ctx, "stopped_fork_disks_ready", "stopped_source"); err != nil {
			return err
		}
	}
	if plan.Failure != nil {
		return j.finishStoppedForkFailure(ctx, control)
	}
	if j.Intent.Launch == nil {
		machine, err := j.DB.GetMachine(ctx, child.MachineID)
		if err != nil {
			return err
		}
		var request Create
		if err := json.Unmarshal(machine.Spec, &request); err != nil {
			return err
		}
		spec, err := j.systemLaunchSpec(ctx, request)
		if err != nil {
			return j.abortStoppedFork(ctx, control, err)
		}
		params, err := j.systemLaunchParameters(ctx, child, plan.Target.InstanceID, request, spec.RootGenerationID)
		if err != nil {
			return j.abortStoppedFork(ctx, control, err)
		}
		disks, err := stoppedForkDisks(child, plan.DiskReceipt.Disks)
		if err != nil {
			return j.abortStoppedFork(ctx, control, err)
		}
		params.Disks = disks
		launch := rt.LaunchSubmission{OperationID: j.Op.ID + "-cold", Expected: plan.Target, Kind: rt.Launch, Parameters: params}
		childJob := *j
		childJob.Binding = child
		if err := childJob.freezeBootEnvironment(ctx, launcher, &launch); err != nil {
			return j.abortStoppedFork(ctx, control, err)
		}
		j.Intent.BootEnvironment = childJob.Intent.BootEnvironment
		launch.RequestDigest = j.systemLaunchDigest(launch)
		j.Intent.Launch = &launch
		if err := j.Stage(ctx, "stopped_fork_launch", "stopped_source"); err != nil {
			j.releaseBootEnvironment()
			return err
		}
	}
	launch := *j.Intent.Launch
	receipt, err := launcher.QueryOperation(ctx, launch.OperationID)
	if launchReceiptMissing(err) {
		if guard := j.DB.CheckGuestDispatch(ctx, j.Op.ID); guard != nil {
			if errors.Is(guard, registry.ErrGuestAuthorityRevoked) {
				return j.abortStoppedFork(ctx, control, &Failure{"PERMISSION_DENIED", guard.Error()})
			}
			return guard
		}
		reply, sendErr := j.submitBootEnvironment(ctx, launcher)
		var refused bool
		receipt, refused, err = submittedReceipt(ctx, launcher, launch.OperationID, reply, sendErr, capabilityRefusal(sendErr, nativeRefusal(sendErr)))
		if refused {
			return j.abortStoppedFork(ctx, control, err)
		}
		if err != nil {
			return j.awaitSubmission(ctx, "stopped_fork_launch", sendErr)
		}
	}
	if err != nil {
		return err
	}
	j.Written = true
	if !checkedLaunchReceipt(receipt, launch, child.RuntimeBundleID) {
		return j.fail(ctx, rt.ErrUncertain)
	}
	switch receipt.Phase {
	case "NEW":
		return j.awaitNativeRevision(ctx, receipt, j.awaitStage(ctx, "stopped_fork_launch", registry.SourceExited))
	case "ABORTED":
		return j.abortStoppedFork(ctx, control, &Failure{"NATIVE_FORK_ABORTED", "the Worker aborted the cold fork child"})
	}
	return j.publishDormantFork(ctx, launcher, receipt, child, "cold-fork")
}

func stoppedForkDisks(target registry.Binding, disks []rt.DiskBackupDisk) ([]rt.LaunchDisk, error) {
	result := make([]rt.LaunchDisk, 0, len(disks))
	for _, disk := range disks {
		if disk.DeviceID == "" || disk.GenerationID == "" || disk.CapacityBytes == 0 {
			return nil, &Failure{"FORK_DISKS_UNAVAILABLE", "the saved disk set lacks a verified generation"}
		}
		result = append(result, rt.LaunchDisk{AttachmentID: target.ID + "-" + disk.DeviceID, DeviceID: disk.DeviceID,
			Role: disk.Role, ReadOnly: disk.ReadOnly, GenerationID: disk.GenerationID})
	}
	root := slices.IndexFunc(result, func(d rt.LaunchDisk) bool { return d.Role == "root" && d.DeviceID == "root" && !d.ReadOnly })
	if root < 0 {
		return nil, &Failure{"FORK_DISKS_UNAVAILABLE", "the stopped source did not provide its system disk"}
	}
	result[0], result[root] = result[root], result[0]
	return result, nil
}

func (j *Job) dropStoppedForkDisks(ctx context.Context, control rt.DiskBackupControl) error {
	request := *j.Intent.DormantFork.DiskCapture
	request.Action, request.AttemptID = rt.DiskBackupDelete, j.Op.ID+"-release-disks"
	proof, err := control.DiskBackup(ctx, request)
	if err != nil {
		return err
	}
	if proof.Phase != "deleted" || proof.BackupID != request.BackupID || proof.AttemptID != request.AttemptID {
		return rt.ErrUncertain
	}
	return nil
}

func (j *Job) abortStoppedFork(ctx context.Context, control rt.DiskBackupControl, reason error) error {
	plan := j.Intent.DormantFork
	plan.Failure = &Failure{operationFailureCode(reason), reason.Error()}
	if err := j.Stage(ctx, "stopped_fork_cleanup", "stopped_source"); err != nil {
		return err
	}
	return j.finishStoppedForkFailure(ctx, control)
}

func (j *Job) finishStoppedForkFailure(ctx context.Context, control rt.DiskBackupControl) error {
	if err := j.dropStoppedForkDisks(ctx, control); err != nil {
		return err
	}
	j.Written = false
	return j.fail(ctx, j.Intent.DormantFork.Failure)
}

func (j *Job) publishDormantFork(ctx context.Context, control rt.NativeControl, receipt rt.OperationReceipt, child registry.Binding, mode string) error {
	plan := j.Intent.DormantFork
	ref := receipt.Execution
	if ref == nil || ref.InstanceID != plan.Target.InstanceID || ref.ExecutionEpoch != plan.Target.ExecutionEpoch+1 || ref.IncarnationID == "" {
		return j.fail(ctx, rt.ErrUncertain)
	}
	inventory, err := completedLaunchInventory(ctx, control, receipt, *ref)
	if err != nil {
		return err
	}
	if !validRunningInventory(inventory, *ref, child.RuntimeBundleID) {
		return j.fail(ctx, rt.ErrUncertain)
	}
	proof := make([]rt.ForkDiskEvidence, 0)
	var root bool
	for _, device := range inventory.Inventory.Devices {
		if block := device.Block; block != nil && block.ManagedAttachment != nil {
			disk := block.ManagedAttachment
			root = root || disk.Role == "root" && disk.WritableHeadID != ""
			proof = append(proof, rt.ForkDiskEvidence{DeviceID: disk.DeviceID, Role: disk.Role, VolumeID: disk.VolumeID,
				WritableHeadID: disk.WritableHeadID, ReadOnly: block.ReadOnly})
		}
	}
	if !root {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "the fork child has no verified writable system disk"})
	}
	lookup := j.Runtime.(forkSlotLookup)
	if err := verifyStoppedBinding(ctx, lookup.DiscoverLaunchBinding, j.Binding.RuntimeName, plan.Source); err != nil {
		return j.workerFailure(ctx, err)
	}
	if prepare := j.Engine.PrepareForkCredentials; prepare != nil {
		if err := prepare(ctx, j.Op.MachineID, child, *ref); err != nil {
			return err
		}
	}
	observation := runningNativeObservation(child, *ref, inventory)
	var products []volumes.Volume
	if point := receipt.StatePoint; point != nil {
		observation.Native.VerifiedRestore = true
		observation.Native.InitialNetworkPolicy = plan.Restore.Parameters.NetworkPolicy
		workerJob := *j
		workerJob.Binding = child
		products, err = workerJob.observeRestoredVolumes(ctx, inventory, point.VolumeMap, point.ProductAttachments)
		if err != nil {
			return err
		}
	} else {
		observation.Native.VerifiedLaunch = true
		observation.Native.InitialNetworkPolicy = j.Intent.Launch.Parameters.NetworkPolicy
		for _, saved := range plan.DiskReceipt.Disks {
			i := slices.IndexFunc(proof, func(item rt.ForkDiskEvidence) bool { return item.DeviceID == saved.DeviceID })
			if i < 0 || proof[i].ReadOnly != saved.ReadOnly || !saved.ReadOnly && (proof[i].VolumeID == saved.VolumeID || proof[i].WritableHeadID == "") {
				return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "the cold fork child did not receive its independent disk set"})
			}
		}
		if err := j.dropStoppedForkDisks(ctx, j.Runtime.(rt.DiskBackupControl)); err != nil {
			return err
		}
	}
	result := map[string]any{"machine_id": j.Op.MachineID, "child_machine_id": child.MachineID, "fork_mode": mode}
	if plan.PausedJobCount != 0 {
		result["paused_automations"] = plan.PausedJobCount
	}
	return j.Done(ctx, registry.TransitionRequest{Effect: registry.EffectApplied, SourceDisposition: registry.SourceExited, ReleaseSourceLock: true,
		Result:       JSON(result),
		ForkChildren: []registry.ForkChildTransition{{Ordinal: 0, State: "ready", Observation: &observation, ResourceProof: proof}},
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			for _, product := range products {
				childAttachmentID := receipt.StatePoint.ProductAttachments[product.ID]
				if err := volumes.Apply(ctx, tx, product.VolumeRoute, product.Name, child.MachineID, child.ID,
					childAttachmentID, "attach", product.VolumeObservation); err != nil {
					return err
				}
				if err := volumes.CopyMountPath(ctx, tx, j.Binding.ID, childAttachmentID, product.VolumeObservation); err != nil {
					return err
				}
			}
			if err := j.RestorePausedJobDefinitions(ctx, tx, child.MachineID, plan.PausedJobs); err != nil {
				return err
			}
			if j.Intent.Launch == nil {
				return nil
			}
			_, err := tx.ExecContext(ctx, `UPDATE machines SET spec_json=json_set(spec_json,'$.fork_boot_disks',json(?)) WHERE id=?`,
				string(JSON(j.Intent.Launch.Parameters.Disks)), child.MachineID)
			return err
		},
	})
}
