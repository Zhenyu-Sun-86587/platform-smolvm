package lifecycle

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type operationWaitKey struct{}

type pendingOperation struct {
	publish       func(string, rt.ExecutionRef)
	deliveryError error
	version       int64
	wait          func(context.Context) error
}

func noteOperationWait(ctx context.Context, op registry.Operation, adapter rt.Adapter, change rt.OperationChange) bool {
	pending, ok := ctx.Value(operationWaitKey{}).(*pendingOperation)
	if !ok {
		return false
	}
	waiter, ok := adapter.(rt.OperationWaiter)
	if !ok || change.OperationID == "" || change.InstanceID == "" {
		return false
	}
	pending.version = op.Version
	pending.wait = func(ctx context.Context) error {
		for ctx.Err() == nil {
			if changed, err := waiter.WaitOperationChange(ctx, change); changed || err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	return true
}

// AwaitWorkerChange resumes a staged job when its Worker operation advances.
// A missing version or unavailable delivery instead retries the same intent.
func (j *Job) AwaitWorkerChange(ctx context.Context, change rt.OperationChange, cause error) error {
	if cause == nil && change.Revision > 0 && noteOperationWait(ctx, j.Op, j.Runtime, change) {
		return nil
	}
	if cause == nil {
		cause = rt.ErrUnavailable
	}
	if pending, ok := ctx.Value(operationWaitKey{}).(*pendingOperation); ok {
		pending.deliveryError = cause
		return nil
	}
	return cause
}

// The durable intent survives a lost submission reply. Retry delivery against
// the same ID only after observing that the original dispatch is still pending.
func (j *Job) awaitSubmission(ctx context.Context, stage string, cause error) error {
	if p, ok := ctx.Value(operationWaitKey{}).(*pendingOperation); ok {
		p.deliveryError = cause
	}
	return j.awaitStage(ctx, stage, "")
}

func (j *Job) awaitNativeRevision(ctx context.Context, receipt rt.OperationReceipt, err error) error {
	if err == nil && receipt.Revision > 0 {
		change := rt.OperationChange{
			OperationID: receipt.OperationID,
			InstanceID:  receipt.InstanceID,
			Revision:    receipt.Revision,
		}
		if rt.IsNativeFork(receipt.Kind) && receipt.Fork != nil {
			change.Fork = &rt.ForkChange{SourceReleased: receipt.Fork.SourceReleased}
			for _, child := range receipt.Fork.Children {
				if child.Phase == "COMPLETED" || child.Phase == "ABORTED" {
					change.Fork.SettledChildren++
				}
			}
		}
		noteOperationWait(ctx, j.Op, j.Runtime, change)
	}
	return err
}

func (e *Engine) operationStep(ctx context.Context, id string, retry *time.Duration) (bool, error) {
	op, err := e.DB.GetOperation(ctx, id)
	if err != nil || op.State == registry.RecoveryRequired {
		return false, err
	}
	if op.Terminal() {
		if op.Stage == warmCreateStage {
			e.observePublishedGuest(ctx, op.MachineID, op.BindingID, rt.ExecutionRef{})
		}
		if op.State == registry.Succeeded && op.WakePending {
			err = e.wakeSuccessor(ctx, op)
		}
		return false, err
	}
	p := pendingOperation{publish: func(machine string, ref rt.ExecutionRef) {
		e.workers.Go(func() { e.observePublishedGuest(ctx, machine, "", ref) })
	}}
	err = e.DB.Until(ctx, "capacity", func() (bool, error) {
		err := e.drive(context.WithValue(ctx, operationWaitKey{}, &p), op)
		if errors.Is(err, registry.ErrHeavyBusy) || errors.Is(err, registry.ErrMaintenance) {
			return false, nil
		}
		return true, err
	})
	if err == nil {
		err = p.deliveryError
	}
	if p.wait != nil && err == nil {
		err = e.WithOperationRevision(ctx, id, p.version, p.wait)
		if err == nil {
			*retry = 0
			return true, nil
		}
	}
	if err == nil || errors.Is(err, registry.ErrRevision) || errors.Is(err, registry.ErrOperationState) {
		*retry = 0
		return false, nil
	}
	if errors.Is(err, rt.ErrUnsupported) || errors.Is(err, registry.ErrControlEpoch) || ctx.Err() != nil {
		return false, err
	}
	*retry = min(max(time.Second, *retry*2), time.Minute)
	slog.Warn("lifecycle operation retry", "operation", id, "stage", op.Stage, "cause", err, "delay", *retry)
	err = e.WithOperationRevision(ctx, id, op.Version, after(time.Now().Add(*retry)))
	return ctx.Err() == nil, err
}

func after(at time.Time) func(context.Context) error {
	return func(ctx context.Context) error {
		t := time.NewTimer(time.Until(at))
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}
}

// A committed operator action cancels a blocking Worker call at the exact revision.
func (e *Engine) WithOperationRevision(ctx context.Context, id string, version int64, fn func(context.Context) error) error {
	changed, release := e.DB.Watch(id)
	defer release()
	op, err := e.DB.GetOperation(ctx, id)
	if err != nil {
		return err
	}
	if op.Version != version {
		return registry.ErrRevision
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		select {
		case <-ctx.Done():
		case <-changed:
			cancel(registry.ErrRevision)
		}
	}()
	err = fn(ctx)
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}
