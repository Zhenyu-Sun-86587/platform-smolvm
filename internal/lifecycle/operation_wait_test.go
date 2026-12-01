package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type forkWaitRuntime struct {
	*forkRuntime
	wait func(rt.OperationChange) (bool, error)
}

func (r *forkWaitRuntime) WaitOperationChange(_ context.Context, change rt.OperationChange) (bool, error) {
	return r.wait(change)
}

func TestForkRevisionHintRereadsReceipt(t *testing.T) {
	for _, name := range []string{"finish", "different_receipt", "legacy"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			engine, worker, request := nativeForkWorkerFixture(t, ctx, rt.LocalWorkerID)
			accepted, release := engine.DB.Watch(request.MachineID)
			defer release()
			op, _, err := engine.DB.Accept(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-accepted:
			default:
				t.Fatal("operation acceptance did not notify after commit")
			}
			if err := engine.drive(ctx, op); err != nil {
				t.Fatal(err)
			}
			op, err = engine.DB.GetOperation(ctx, op.ID)
			if err != nil {
				t.Fatal(err)
			}

			probes := 0
			waiter := &forkWaitRuntime{forkRuntime: worker, wait: func(change rt.OperationChange) (bool, error) {
				probes++
				if change.OperationID != op.ID || change.InstanceID != worker.forkReceipt.InstanceID ||
					change.Revision != worker.forkReceipt.Revision || change.MigrationCursor != "" ||
					change.Fork == nil || !change.Fork.SourceReleased || change.Fork.SettledChildren != 1 {
					return false, errors.New("unexpected operation hint")
				}
				if name == "legacy" {
					return false, rt.ErrUnsupported
				}
				worker.forkReceipt.Phase = "COMPLETED"
				worker.forkReceipt.Revision++
				worker.forkReceipt.Fork.Stage = "complete"
				worker.forkReceipt.Fork.Children[1].Phase = "COMPLETED"
				if name == "different_receipt" {
					worker.forkReceipt.BundleDigest = "foreign"
				}
				return true, nil
			}}
			engine.runtimes = rt.NewResolver(engine.OfficialRuntime(), map[rt.BundleRoute]rt.Adapter{worker.route: waiter})
			if err := engine.followOperation(ctx, op.ID); err != nil && !(name == "legacy" && errors.Is(err, rt.ErrUnsupported)) {
				t.Fatal(err)
			}
			current, err := engine.DB.GetOperation(ctx, op.ID)
			if err != nil || probes != 1 || !current.SourceLockReleased || current.Children[0].State != "ready" {
				t.Fatalf("after hint got %s/%s after %d waits: %v", current.State, current.Stage, probes, err)
			}
			wantState, wantChild := registry.Succeeded, "ready"
			switch name {
			case "different_receipt":
				wantState, wantChild = registry.RecoveryRequired, "pending"
			case "legacy":
				wantState, wantChild = registry.Observing, "pending"
			}
			if current.State != wantState || current.Children[1].State != wantChild {
				t.Fatalf("unverified receipt escaped or valid completion was lost: %+v", current)
			}
		})
	}
}

// Advance an isolated scheduler turn until its Worker receipt and durable revision
// both stop changing. Engine.Run receives these same revisions in its callback.
func (e *Engine) followOperation(ctx context.Context, id string) error {
	var retry time.Duration
	for {
		before, err := e.DB.GetOperation(ctx, id)
		if err != nil {
			return err
		}
		more, err := e.operationStep(ctx, id, &retry)
		if err != nil && !errors.Is(err, registry.ErrRevision) {
			return err
		}
		after, err := e.DB.GetOperation(ctx, id)
		if err != nil || !more && before.Version == after.Version {
			return err
		}
	}
}

type delayedForkRuntime struct {
	*forkRuntime
	dispatches    []rt.ForkSubmission
	evidenceReads int
}

func (w *delayedForkRuntime) SubmitFork(ctx context.Context, request rt.ForkSubmission) (rt.OperationReceipt, error) {
	w.dispatches = append(w.dispatches, request)
	if len(w.dispatches) < 3 {
		return rt.OperationReceipt{}, rt.ErrUnavailable
	}
	_, err := w.forkRuntime.SubmitFork(ctx, request)
	w.forkReceipt.Phase, w.forkReceipt.Fork.Stage = "COMPLETED", "complete"
	w.forkReceipt.Fork.Children[1].Phase = "COMPLETED"
	return rt.OperationReceipt{}, err
}

func (w *delayedForkRuntime) QueryOperation(ctx context.Context, id string) (rt.OperationReceipt, error) {
	receipt, err := w.forkRuntime.QueryOperation(ctx, id)
	if err == nil && len(receipt.ChildReady) > 1 {
		w.evidenceReads++
		if w.evidenceReads < 3 {
			receipt.ChildReady = receipt.ChildReady[:1]
		}
	}
	return receipt, err
}

func TestForkRetriesDeliveryAndEvidenceWithoutAnotherRevision(t *testing.T) {
	ctx := t.Context()
	engine, original, request := nativeForkFixture(t, ctx)
	worker := &delayedForkRuntime{forkRuntime: original}
	engine.runtimes = rt.NewResolver(engine.OfficialRuntime(), map[rt.BundleRoute]rt.Adapter{worker.route: worker})
	op, _, err := engine.DB.Accept(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.followOperation(ctx, op.ID); err != nil {
		t.Fatal(err)
	}
	engine.workers.Wait()
	op, err = engine.DB.GetOperation(ctx, op.ID)
	if err != nil || op.State != registry.Succeeded || !op.SourceLockReleased || len(worker.dispatches) != 3 ||
		worker.evidenceReads != 3 || worker.forkReceipt.Revision != 1 || op.Children[0].State != "ready" || op.Children[1].State != "ready" {
		t.Fatalf("state=%s, dispatches=%d, evidence reads=%d, receipt revision=%d, err=%v", op.State, len(worker.dispatches), worker.evidenceReads, worker.forkReceipt.Revision, err)
	}
	for _, attempt := range worker.dispatches {
		if attempt.OperationID != op.ID || string(JSON(attempt)) != string(JSON(worker.dispatches[0])) {
			t.Fatalf("changed durable submission: %+v", attempt)
		}
	}
}
