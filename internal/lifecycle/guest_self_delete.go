package lifecycle

import (
	"context"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

// GuestSelfDeleteRequest is the server-derived scope saved with the delete
// Operation. Name is an explicit confirmation from the attested Guest.
type GuestSelfDeleteRequest struct {
	BindingID         string          `json:"binding_id"`
	BindingGeneration int64           `json:"binding_generation"`
	Execution         rt.ExecutionRef `json:"execution"`
	Name              string          `json:"name,omitempty"`
}

func (scope GuestSelfDeleteRequest) MatchesBinding(binding registry.Binding) bool {
	return scope.BindingID == binding.ID && scope.BindingGeneration == binding.Generation &&
		scope.Execution == binding.ExecutionRef()
}

func (e *Engine) AdmitGuestSelfDelete(binding registry.Binding) error {
	if binding.PowerState != registry.PowerRunning {
		return &Failure{"STATE_CONFLICT", "Guest self-delete requires a running System machine"}
	}
	return e.AdmitNativeDelete(binding, "delete")
}

func (j *Job) checkGuestSelfDelete(ctx context.Context, scope GuestSelfDeleteRequest) error {
	if j.Binding.Status != "current" || j.Binding.MachineID != j.Op.MachineID ||
		j.Op.BindingGeneration != scope.BindingGeneration || (j.Intent.SelfStopped &&
		(j.Intent.Native == nil || j.Intent.Native.Expected != scope.Execution ||
			j.Binding.ID != scope.BindingID || j.Binding.Generation != scope.BindingGeneration)) ||
		(!j.Intent.SelfStopped && !scope.MatchesBinding(j.Binding)) {
		return j.failRouteError(ctx, j.Intent.Retirement != nil || j.Intent.Native != nil, registry.ErrStaleObservation)
	}
	return nil
}
