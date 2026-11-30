package lifecycle

import (
	"context"
	"errors"
	"time"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type operationWaitKey struct{}

type pendingOperation struct {
	version int64
	wait    func(context.Context) (bool, error)
}

func noteOperationWait(ctx context.Context, op registry.Operation, adapter rt.Adapter, change rt.OperationChange) {
	pending, ok := ctx.Value(operationWaitKey{}).(*pendingOperation)
	if !ok {
		return
	}
	waiter, ok := adapter.(rt.OperationWaiter)
	if !ok || change.OperationID == "" || change.InstanceID == "" {
		return
	}
	pending.version = op.Version
	pending.wait = func(ctx context.Context) (bool, error) { return waiter.WaitOperationChange(ctx, change) }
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

func eventDrivenOperation(kind string) bool {
	return kind == "create" || kind == "start" || kind == rt.Wake || kind == rt.MigrateMachine || rt.IsNativeFork(kind)
}

func (e *Engine) drivePending(ctx context.Context, op registry.Operation) error {
	if !eventDrivenOperation(op.Kind) {
		return e.drive(ctx, op)
	}

	// Bound consecutive drives per scheduling turn. Local transitions and
	// Worker revision notices lead back to the same durable entry point.
	const maxImmediate = 8
	for range maxImmediate {
		pending := pendingOperation{}
		err := e.drive(context.WithValue(ctx, operationWaitKey{}, &pending), op)
		if err != nil && !errors.Is(err, registry.ErrRevision) && !errors.Is(err, registry.ErrOperationState) {
			return err
		}
		change := e.DB.OperationChanges()
		next, readErr := e.DB.GetOperation(ctx, op.ID)
		if readErr != nil {
			return readErr
		}
		if next.Terminal() || next.State == registry.RecoveryRequired ||
			next.Kind == rt.MigrateMachine && next.Stage == registry.MigrationCleanupPending && op.Stage != next.Stage {
			return err
		}
		if pending.wait != nil && pending.version == next.Version {
			if !e.waitForOperation(ctx, change, next, pending.wait) {
				return err
			}
			next, readErr = e.DB.GetOperation(ctx, op.ID)
			if readErr != nil {
				return readErr
			}
			if next.Terminal() || next.State == registry.RecoveryRequired {
				return err
			}
		} else if next.Version == op.Version {
			return err
		}
		op = next
	}
	return nil
}

func (e *Engine) waitForOperation(ctx context.Context, change <-chan struct{}, op registry.Operation, wait func(context.Context) (bool, error)) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	woken := make(chan bool, 1)
	go func() {
		// A clean timeout is the supported Worker's bounded fallback.
		_, err := wait(ctx)
		woken <- err == nil
	}()
	for {
		select {
		case <-ctx.Done():
			return false
		case changed := <-woken:
			return changed
		case <-change:
			change = e.DB.OperationChanges()
			next, err := e.DB.GetOperation(ctx, op.ID)
			if err != nil || next.Version != op.Version {
				return err == nil
			}
		}
	}
}

// Long transfers observe operator actions promptly and retain a periodic
// revision check for activity committed outside the in-process notifier.
func (e *Engine) watchOperationRevision(ctx context.Context, op registry.Operation, cancel context.CancelCauseFunc) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		changed := e.DB.OperationChanges()
		next, err := e.DB.GetOperation(ctx, op.ID)
		if err == nil && next.Version != op.Version {
			cancel(registry.ErrRevision)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-ticker.C:
		}
	}
}
