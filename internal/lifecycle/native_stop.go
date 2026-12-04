package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func verifyStoppedBinding(ctx context.Context, lookup func(context.Context, string) (rt.LaunchBinding, error), name string, expected rt.LaunchBinding) error {
	observed, err := lookup(ctx, name)
	if err == nil && (expected.IncarnationID != nil || observed != expected) {
		return registry.ErrStaleObservation
	}
	return err
}

func (j *Job) confirmNativeStop(ctx context.Context, receipt rt.OperationReceipt) error {
	control, ok := j.Runtime.(rt.NativeStopControl)
	if !ok {
		return &Failure{"RECOVERY_REQUIRED", "Worker did not confirm the stopped execution and writer fence"}
	}
	source := j.Intent.Native.Expected
	if err := verifyStoppedBinding(ctx, control.DiscoverLaunchBinding, j.Binding.RuntimeName, rt.LaunchBinding{InstanceID: source.InstanceID, ExecutionEpoch: source.ExecutionEpoch}); err != nil {
		return err
	}
	observation := stoppedNativeObservation(j.Binding, source)
	observation.Native.VerifiedStop = true
	observation.GuestManagementEvidence = JSON(map[string]any{})
	step := registry.TransitionRequest{
		Observation: &observation, Effect: registry.EffectApplied, SourceDisposition: registry.SourceExited, DesiredPower: "stopped",
		Result: JSON(map[string]any{"machine_id": j.Op.MachineID, "execution_epoch": source.ExecutionEpoch}),
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			return registry.ClearStoppedExecutionActivity(ctx, tx, j.Binding, "execution_stopped_after_worker_fence", "execution stopped")
		},
	}
	if j.Op.Kind == "delete" {
		j.Intent.SelfStopped = true
		j.Intent.Stage = "delete_stopped"
		var request struct {
			SelfDelete *GuestSelfDeleteRequest `json:"guest_self_delete"`
		}
		if err := json.Unmarshal(j.Op.Request, &request); err != nil {
			return err
		}
		if request.SelfDelete != nil {
			j.Intent.Stage = "guest_self_stopped"
		}
		step.State, step.Stage = registry.Observing, j.Intent.Stage
		step.Effect, step.Dispatch = registry.EffectPartial, JSON(j.Intent)
		return j.transition(ctx, step)
	}
	if j.Op.Kind == "reboot" {
		return j.recordRebootStopped(ctx, step)
	}
	return j.Done(ctx, step)
}
