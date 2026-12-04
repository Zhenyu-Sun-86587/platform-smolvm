package lifecycle

import (
	"context"
	"encoding/json"
	"errors"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func (j *Job) recordRebootStopped(ctx context.Context, transition registry.TransitionRequest) error {
	j.Intent.RebootStopped = true
	j.Intent.Stage, j.Intent.Target = "reboot_stopped", "stopped"
	transition.State, transition.Stage = registry.Observing, j.Intent.Stage
	transition.Effect, transition.Dispatch = registry.EffectPartial, JSON(j.Intent)
	return j.transition(ctx, transition)
}

func (j *Job) driveReboot(ctx context.Context, routeErr error) error {
	if routeErr != nil {
		return j.failRouteError(ctx, j.Intent.Native != nil || j.Intent.RebootSource != nil, routeErr)
	}
	if err := readyRuntime(ctx, j.Runtime); err != nil {
		return err
	}
	if bindingRuntime(j.Binding).Legacy() {
		return j.driveLegacyReboot(ctx)
	}
	if j.Intent.RebootStopped {
		machine, err := j.DB.GetMachine(ctx, j.Op.MachineID)
		if err != nil {
			return err
		}
		var launch Create
		if err := json.Unmarshal(machine.Spec, &launch); err != nil {
			return j.fail(ctx, err)
		}
		launch.Name = machine.Name
		return j.driveSystemLaunch(ctx, launch, nil)
	}
	control, ok := j.Runtime.(rt.NativeStopControl)
	if !ok || !control.NativeStopContract() {
		return j.failRouteError(ctx, j.Intent.Native != nil, rt.NativePowerUnavailable("stop"))
	}
	if j.Intent.Native != nil {
		return j.reconcileNative(ctx, control)
	}
	if err := j.prepareDispatch(ctx); err != nil || j.Op.Terminal() {
		return err
	}
	id := j.Op.ID + "-stop"
	request, err := j.nativePowerRequest(ctx, control, "stop", id)
	if errors.Is(err, rt.ErrUnavailable) {
		return err
	}
	if err != nil {
		return j.fail(ctx, err)
	}
	j.Intent.Native = &request
	if err := j.Stage(ctx, "reboot_stopping", "stopped"); err != nil {
		return err
	}
	if err := j.submitNative(ctx, control, id); err != nil {
		if errors.Is(err, registry.ErrOperationState) || errors.Is(err, rt.ErrUnavailable) || ctx.Err() != nil {
			return err
		}
		return j.fail(ctx, err)
	}
	return nil
}

func (j *Job) driveLegacyReboot(ctx context.Context) error {
	if j.Intent.RebootStopped {
		if j.Intent.Stage == "reboot_stopped" {
			if err := j.Stage(ctx, "start", "running"); err != nil {
				return err
			}
			if err := j.start(ctx, j.Binding.RuntimeName); err != nil {
				return j.fail(ctx, err)
			}
		}
		j.Written = true
		if err := j.verify(ctx); err != nil {
			return j.fail(ctx, err)
		}
		return nil
	}
	if j.Intent.RebootSource == nil {
		if err := j.prepareDispatch(ctx); err != nil || j.Op.Terminal() {
			return err
		}
		source, err := j.loadOwned(ctx)
		if err != nil {
			return j.fail(ctx, err)
		}
		if source.State != "running" || !source.Identity.Complete() {
			return j.fail(ctx, &Failure{"STATE_CONFLICT", "reboot requires a running execution"})
		}
		if err := j.checkHolds(ctx, "stop"); err != nil {
			return j.fail(ctx, err)
		}
		j.Intent.RebootSource = source.Identity
		if err := j.Stage(ctx, "reboot_stopping", "stopped"); err != nil {
			return err
		}
		if _, err := j.Runtime.Stop(ctx, j.Binding.RuntimeName); err != nil {
			return j.fail(ctx, err)
		}
	}
	j.Written = true
	stopped, err := j.loadOwned(ctx)
	if err != nil {
		return j.fail(ctx, err)
	}
	if stopped.State != "stopped" {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "reboot could not confirm that the original execution stopped"})
	}
	observation := Evidence(stopped)
	return j.recordRebootStopped(ctx, registry.TransitionRequest{
		Observation: &observation, SourceDisposition: registry.SourceExited, DesiredPower: "stopped",
	})
}
