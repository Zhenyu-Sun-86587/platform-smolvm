package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/volumes"
)

const retireInstanceMethod = "RetireStoppedInstance"

type systemRetirement struct {
	Execution workerclient.Execution `json:"expected"`
	Digest    string                 `json:"request_digest"`
	CaptureID string                 `json:"capture_id,omitempty"`
}

func retirementIntent(id string, expected workerclient.Execution, name string) (systemRetirement, error) {
	return retirementWithCapture(id, expected, name, "")
}

func retirementWithCapture(id string, expected workerclient.Execution, name, captureID string) (systemRetirement, error) {
	intent := systemRetirement{Execution: expected, CaptureID: captureID}
	digest, err := workerclient.LifecycleDigest(retireInstanceMethod, id, expected, intent.payload(name))
	intent.Digest = digest
	return intent, err
}

func (r systemRetirement) payload(name string) map[string]string {
	body := map[string]string{"name": name}
	if r.CaptureID != "" {
		body["capture_id"] = r.CaptureID
	}
	return body
}

func (r systemRetirement) accepts(receipt rt.OperationReceipt, id, bundle string) bool {
	return receiptMatches(receipt, id, "retire_instance", r.Digest, bundle, r.Execution.InstanceID, r.Execution.Epoch, nil) &&
		receipt.Execution == nil && receipt.Decision == "NONE" && (receipt.Phase == "NEW" || receipt.Phase == "COMPLETED")
}

func (r systemRetirement) submit(ctx context.Context, client workerclient.LifecycleControl, id, name string) (rt.OperationReceipt, error) {
	var receipt rt.OperationReceipt
	err := client.Lifecycle(ctx, retireInstanceMethod, id, r.Execution, r.payload(name), &receipt)
	return receipt, err
}

func (e *Engine) AdmitNativeDelete(b registry.Binding, _ string) error {
	adapter, err := e.ForBinding(b)
	if err != nil {
		return err
	}
	if _, ok := adapter.(rt.NativeLauncher); !ok {
		return rt.ErrUnsupported
	}
	if _, ok := PolicyClient(adapter, b); !ok {
		return rt.ErrUnsupported
	}
	switch b.PowerState {
	case registry.PowerStopped:
		return nil
	case registry.PowerRunning:
		return e.AdmitNativePower(b, "stop")
	case registry.PowerStandby:
		return e.AdmitNativePower(b, rt.Wake)
	case registry.PowerHibernated:
		if b.LastCaptureID != "" {
			return nil
		}
	}
	return &Failure{"STATE_CONFLICT", "System deletion requires confirmed execution or saved state"}
}

func (j *Job) driveSystemDelete(ctx context.Context, routeError error) error {
	var request struct {
		SelfDelete *GuestSelfDeleteRequest `json:"guest_self_delete,omitempty"`
	}
	if err := json.Unmarshal(j.Op.Request, &request); err != nil {
		return err
	}
	if request.SelfDelete != nil {
		if err := j.checkGuestSelfDelete(ctx, *request.SelfDelete); err != nil || j.Op.Terminal() || j.Op.State == registry.RecoveryRequired {
			return err
		}
	}
	if j.Intent.SelfStopped {
		stop := j.Intent.Native
		if stop == nil || stop.Kind != "stop" || stop.OperationID != j.Op.ID+"-stop" ||
			stop.Expected.InstanceID != j.Binding.RuntimeInstanceObjectID || stop.Expected.ExecutionEpoch != j.Binding.ExecutionEpoch ||
			j.Binding.PowerState != registry.PowerStopped || j.Op.SourceDisposition != registry.SourceExited {
			j.Written = true
			return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "the delete stop has no matching checkpoint"})
		}
	}
	if j.Intent.Retirement == nil && !j.Intent.SelfStopped && request.SelfDelete == nil &&
		(j.Binding.PowerState == registry.PowerStandby || j.Intent.Native != nil && j.Intent.Native.Kind == rt.Wake) {
		return j.wakeForSystemDelete(ctx, routeError)
	}
	if j.Intent.Retirement == nil && !j.Intent.SelfStopped &&
		(j.Intent.Native != nil || j.Binding.PowerState == registry.PowerRunning) {
		return j.stopForSystemDelete(ctx, routeError, request.SelfDelete)
	}
	return j.driveSystemRetirement(ctx, routeError)
}

func (j *Job) wakeForSystemDelete(ctx context.Context, routeError error) error {
	control, ok := j.Runtime.(rt.NativeControl)
	if routeError != nil || !ok {
		if routeError == nil {
			routeError = rt.NativePowerUnavailable(rt.Wake)
		}
		return j.failRouteError(ctx, j.Intent.Native != nil, routeError)
	}
	id := j.Op.ID + "-wake"
	if j.Intent.Native != nil {
		return j.reconcileNative(ctx, control)
	}
	if err := j.prepareDispatch(ctx); err != nil || j.Op.Terminal() {
		return err
	}
	if err := j.checkSystemDeleteEligibility(ctx); err != nil {
		return j.workerFailure(ctx, err)
	}
	request, err := j.nativePowerRequest(ctx, control, rt.Wake, id)
	if err != nil {
		return j.workerFailure(ctx, err)
	}
	j.Intent.Native = &request
	if err := j.Stage(ctx, "delete_waking", "running"); err != nil {
		return err
	}
	return j.reconcileNative(ctx, control)
}

func (j *Job) stopForSystemDelete(ctx context.Context, routeError error, scope *GuestSelfDeleteRequest) error {
	stopID := j.Op.ID + "-stop"
	stop := j.Intent.Native
	if stop != nil && (stop.Kind != "stop" || stop.OperationID != stopID || stop.Expected != j.Binding.ExecutionRef()) {
		j.Written = true
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "stop intent differs from the accepted System execution"})
	}
	control, supported := j.Runtime.(rt.NativeStopControl)
	if routeError != nil || !supported || !control.NativeStopContract() {
		if routeError == nil {
			routeError = rt.NativePowerUnavailable("stop")
		}
		return j.failRouteError(ctx, stop != nil, routeError)
	}
	if err := readyRuntime(ctx, j.Runtime); err != nil {
		return err
	}
	if stop == nil {
		if err := j.prepareDispatch(ctx); err != nil || j.Op.Terminal() {
			return err
		}
		if err := j.checkSystemDeleteEligibility(ctx); err != nil {
			return j.workerFailure(ctx, err)
		}
		request, err := j.nativePowerRequest(ctx, control, "stop", stopID)
		if err != nil {
			return j.workerFailure(ctx, err)
		}
		j.Intent.Native = &request
		stage := "delete_stopping"
		if scope != nil {
			stage = "guest_self_stop"
		}
		if err := j.Stage(ctx, stage, "stopped"); err != nil {
			return err
		}
	}
	return j.reconcileNative(ctx, control)
}

func (j *Job) driveSystemRetirement(ctx context.Context, routeError error) error {
	launcher, supported := j.Runtime.(rt.NativeLauncher)
	client, managed := PolicyClient(j.Runtime, j.Binding)
	if routeError != nil || !supported || !managed {
		if routeError == nil {
			routeError = rt.ErrUnsupported
		}
		return j.failRouteError(ctx, j.Intent.Retirement != nil, routeError)
	}
	var captureID string
	execution := WorkerExecution(j.Binding)
	if j.Binding.PowerState == registry.PowerHibernated {
		captureID = j.Binding.LastCaptureID
		execution.IncarnationID = ""
	}
	expected, err := retirementWithCapture(j.Op.ID, execution, j.Binding.RuntimeName, captureID)
	if err != nil {
		return err
	}
	if j.Intent.Retirement == nil {
		if !j.Intent.SelfStopped {
			if err := j.prepareDispatch(ctx); err != nil || j.Op.Terminal() {
				return err
			}
		}
		if j.Binding.PowerState != registry.PowerStopped && captureID == "" {
			return j.fail(ctx, &Failure{"STATE_CONFLICT", "retirement requires a stopped System machine"})
		}
		if err := j.checkSystemDeleteEligibility(ctx); err != nil {
			return j.workerFailure(ctx, err)
		}
		stopped := rt.LaunchBinding{InstanceID: expected.Execution.InstanceID, ExecutionEpoch: expected.Execution.Epoch}
		if err := verifyStoppedBinding(ctx, launcher.DiscoverLaunchBinding, j.Binding.RuntimeName, stopped); err != nil {
			return j.workerFailure(ctx, err)
		}
		j.Intent.Retirement = &expected
		if err := j.Stage(ctx, "worker_retirement", "absent"); err != nil {
			return err
		}
	}
	j.Written = true
	intent := j.Intent.Retirement
	if *intent != expected || expected.Execution.IncarnationID != "" {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "retirement intent differs from the pinned System binding"})
	}
	receipt, err := launcher.QueryOperation(ctx, j.Op.ID)
	if launchReceiptMissing(err) {
		var prior *rt.OperationReceipt
		if !j.Intent.SelfStopped {
			var authErr error
			prior, authErr = j.checkGuestSubmission(ctx, launcher.QueryOperation)
			if authErr != nil || j.Op.Terminal() {
				return authErr
			}
		}
		if prior != nil {
			receipt, err = *prior, nil
		} else {
			receipt, err = intent.submit(ctx, client, j.Op.ID, j.Binding.RuntimeName)
			if refusal := retirementRefusal(err); refusal != nil {
				j.Written = false
				return j.fail(ctx, refusal)
			}
			if j.Intent.SelfStopped && workerclient.RetryDelivery(err) && ctx.Err() == nil && j.Op.Effect != registry.EffectUnknown {
				return j.transition(ctx, registry.TransitionRequest{
					State: registry.Observing, Stage: j.Intent.Stage, Effect: registry.EffectUnknown,
				})
			}
		}
	}
	if err != nil {
		return err
	}
	if !intent.accepts(receipt, j.Op.ID, j.Binding.RuntimeBundleID) {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "Worker retirement receipt differs from the accepted intent"})
	}
	if receipt.Phase == "NEW" {
		return j.awaitNativeRevision(ctx, receipt, j.awaitStage(ctx, "worker_retirement", ""))
	}
	return j.finishDelete(ctx, &receipt)
}

func retirementRefusal(err error) error {
	var fault *workerclient.Fault
	if !errors.As(err, &fault) {
		return nil
	}
	return nativeRefusal(&rt.Error{NativeCode: fault.Code, Message: fault.Message})
}

func (j *Job) checkSystemDeleteEligibility(ctx context.Context) error {
	machine, err := j.DB.GetMachine(ctx, j.Op.MachineID)
	if err != nil {
		return err
	}
	var spec Create
	if err := json.Unmarshal(machine.Spec, &spec); err != nil {
		return err
	}
	if spec.BootMode != rt.BootSystem {
		return rt.ErrUnsupported
	}
	var dependent bool
	if err := j.DB.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM dependencies
		WHERE parent_binding_id=? AND kind='live_branch_resource' AND status!='released')`, j.Binding.ID).Scan(&dependent); err != nil {
		return err
	}
	if dependent {
		return &Failure{"DEPENDENCY_BLOCKED", "live fork child retains a native resource dependency"}
	}
	return nil
}

func (j *Job) finishDelete(ctx context.Context, receipt *rt.OperationReceipt) error {
	finish := registry.TransitionRequest{MarkDeleted: true, Effect: registry.EffectApplied, DesiredPower: "deleted"}
	var retired []volumes.Volume
	if receipt != nil {
		finish.SourceDisposition = registry.SourceExited
		finish.Result = JSON(map[string]any{"machine_id": j.Op.MachineID, "execution_epoch": receipt.ExpectedExecutionEpoch})
		var err error
		retired, err = j.observeRetiredMachineVolumes(ctx, receipt.InstanceID)
		if err != nil {
			return err
		}
		if err := j.releaseMachineCheckpoints(ctx); err != nil {
			return err
		}
	}
	finish.Apply = func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE dependencies SET status='released' WHERE child_binding_id=? AND kind='live_branch_resource'", j.Binding.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE port_allocations SET state='released' WHERE binding_id=?", j.Binding.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM snapshot_pins WHERE owner_kind='binding' AND owner_id=?
			OR owner_kind='pre_replacement' AND owner_id IN (SELECT id FROM operations WHERE machine_id=? AND kind='rollback')`, j.Binding.ID, j.Binding.MachineID); err != nil {
			return err
		}
		if receipt == nil {
			return nil
		}
		for _, volume := range retired {
			if err := volumes.Apply(ctx, tx, volume.VolumeRoute, volume.Name, j.Op.MachineID, j.Binding.ID, "", "delete", volume.VolumeObservation); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE volume_attachments SET state='detached',revision=revision+1
			WHERE binding_id=? AND state='reserved'`, j.Binding.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE leases SET state='released',revision=revision+1,release_reason='instance retired'
			WHERE machine_id=? AND binding_generation=? AND state!='released'`, j.Op.MachineID, j.Binding.Generation); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE lifecycle_lease_intents SET state='desktop_closed',secret=x''
			WHERE binding_id=? AND state IN ('desktop_pending','desktop_sent','desktop_applied')`, j.Binding.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE services SET enabled=0,revision=revision+1 WHERE machine_id=? AND enabled=1`, j.Op.MachineID)
		return err
	}
	return j.Done(ctx, finish)
}

func (j *Job) observeRetiredMachineVolumes(ctx context.Context, instance string) ([]volumes.Volume, error) {
	route := rt.VolumeRoute{RuntimeInstanceID: j.Binding.RuntimeInstanceID, RuntimeBundleID: j.Binding.RuntimeBundleID}
	owned, err := volumes.OwnedByMachineInstance(ctx, j.DB.ReadDB(), route, instance)
	if err != nil || len(owned) == 0 {
		return owned, err
	}
	control, ok := j.Runtime.(rt.VolumeControl)
	if !ok {
		return nil, rt.ErrUnsupported
	}
	for index, volume := range owned {
		actual, err := control.ObserveVolume(ctx, volume.ID, volume.OwnerID)
		if err != nil {
			return nil, err
		}
		if actual.State != "deleted" || actual.Lifecycle != "machine" || actual.MachineInstanceID != instance ||
			actual.Revision <= volume.Revision || actual.HeadResourceID != "" {
			return nil, &Failure{"RECOVERY_REQUIRED", "machine volume retirement has no matching Worker receipt"}
		}
		for _, lease := range actual.Attachments {
			if lease.InstanceID == instance || lease.Mode != "ro" || lease.GenerationID == "" {
				return nil, &Failure{"RECOVERY_REQUIRED", "retired machine volume has an unexpected active attachment"}
			}
		}
		owned[index].VolumeObservation = actual
	}
	return owned, nil
}
