package lifecycle

import (
	"context"
	"errors"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

// GuestSelfDeleteRequest is the server-derived scope saved with the delete
// Operation. The attested Guest supplies only explicit confirmation.
type GuestSelfDeleteRequest struct {
	BindingID         string          `json:"binding_id"`
	BindingGeneration int64           `json:"binding_generation"`
	Execution         rt.ExecutionRef `json:"execution"`
}

func (scope GuestSelfDeleteRequest) MatchesBinding(binding registry.Binding) bool {
	return scope.BindingID == binding.ID && scope.BindingGeneration == binding.Generation &&
		scope.Execution == binding.ExecutionRef()
}

func (e *Engine) AdmitGuestSelfDelete(binding registry.Binding) error {
	if err := e.AdmitNativePower(binding, "stop"); err != nil {
		return err
	}
	adapter, err := e.ForBinding(binding)
	if err != nil {
		return err
	}
	if _, ok := adapter.(rt.NativeLauncher); !ok {
		return rt.ErrUnsupported
	}
	if _, ok := PolicyClient(adapter, binding); !ok {
		return rt.ErrUnsupported
	}
	return nil
}

func (j *Job) driveGuestSelfDelete(ctx context.Context, routeError error, scope GuestSelfDeleteRequest) error {
	if !scope.MatchesBinding(j.Binding) || j.Binding.Status != "current" || j.Binding.MachineID != j.Op.MachineID ||
		j.Op.BindingGeneration != scope.BindingGeneration {
		if j.Op.State == registry.Queued {
			if err := j.Stage(ctx, "preflight", ""); err != nil {
				return err
			}
		}
		j.Written = j.Intent.Retirement != nil || j.Intent.Native != nil && !j.Intent.SelfStopped
		return j.fail(ctx, registry.ErrStaleObservation)
	}

	// The Worker journals stop and retirement as different native mutations.
	// The single Platform delete Operation retains its machine lock for both.
	stopID := j.Op.ID + "-stop"
	stop := j.Intent.Native
	if stop != nil && (stop.Kind != "stop" || stop.OperationID != stopID || stop.Expected != scope.Execution) {
		j.Written = true
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "stop intent differs from the attested Guest execution"})
	}
	if j.Intent.SelfStopped {
		if stop == nil || j.Binding.PowerState != registry.PowerStopped || j.Op.SourceDisposition != registry.SourceExited {
			j.Written = true
			return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "the attested Guest stop has no matching checkpoint"})
		}
		return j.driveSystemRetirement(ctx, routeError)
	}

	control, supported := j.Runtime.(rt.NativeStopControl)
	if routeError != nil || !supported || !control.NativeStopContract() {
		if j.Op.State == registry.Queued {
			if err := j.Stage(ctx, "preflight", ""); err != nil {
				return err
			}
		}
		j.Written = stop != nil
		if routeError == nil {
			routeError = rt.NativePowerUnavailable("stop")
		}
		return j.fail(ctx, routeError)
	}
	if err := readyRuntime(ctx, j.Runtime); err != nil {
		return err
	}

	if stop == nil {
		if err := j.prepareDispatch(ctx); err != nil || j.Op.Terminal() {
			return err
		}
		if err := j.checkSystemDeleteEligibility(ctx); err != nil {
			return j.fail(ctx, err)
		}
		request, err := j.nativePowerRequest(ctx, control, "stop", stopID)
		if errors.Is(err, rt.ErrUnavailable) {
			return err
		}
		if err != nil {
			return j.fail(ctx, err)
		}
		j.Intent.Native = &request
		if err := j.Stage(ctx, "guest_self_stop", "stopped"); err != nil {
			return err
		}
	}
	err := j.reconcileGuestSelfStop(ctx, control, stopID)
	if err == nil || ctx.Err() != nil || errors.Is(err, registry.ErrOperationState) || errors.Is(err, rt.ErrUnavailable) {
		return err
	}
	return j.fail(ctx, err)
}

func (j *Job) reconcileGuestSelfStop(ctx context.Context, control rt.NativeStopControl, stopID string) error {
	j.Written = true
	receipt, err := control.QueryOperation(ctx, stopID)
	if launchReceiptMissing(err) {
		// When no receipt exists the original Guest must still be current
		// and hold the exact grant admitted before stop dispatch.
		prior, err := j.checkGuestSubmissionFor(ctx, stopID, control.QueryOperation)
		if err != nil || j.Op.Terminal() {
			return err
		}
		if prior != nil {
			return j.recordNativeReceipt(ctx, *prior, stopID)
		}
		return j.submitNative(ctx, control, stopID)
	}
	if err != nil {
		return err
	}
	return j.recordNativeReceipt(ctx, receipt, stopID)
}
