package lifecycle

import (
	"context"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func (j *Job) DispatchStorage(ctx context.Context, stage string) error {
	j.Intent.Stage = stage
	return j.transition(ctx, registry.TransitionRequest{
		State: registry.Dispatching, Stage: stage, Dispatch: JSON(j.Intent),
		Effect: registry.EffectUnknown, MaxHeavy: j.Config.Lifecycle.Heavy,
	})
}

func (j *Job) ObserveBucketStorage(ctx context.Context, status rt.BucketStorageStatus) error {
	raw := JSON(status)
	if j.Op.State == registry.Observing && string(j.Op.Result) == string(raw) {
		return nil
	}
	return j.transition(ctx, registry.TransitionRequest{
		State: registry.Observing, Stage: "bucket_storage_pending",
		Effect: registry.EffectUnknown, Result: raw,
	})
}
