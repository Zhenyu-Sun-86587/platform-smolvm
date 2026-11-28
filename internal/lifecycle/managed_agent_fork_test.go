package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"sandbox-platform/internal/agents"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/tasks"
)

type controlledManagedFork struct {
	*forkRuntime
	rt.NativeGuestControl
	barrier          *tasks.Capture
	lostPrepareReply bool
	unverifiedBranch bool
	methods          []string
}

func (w *controlledManagedFork) GuestExec(_ context.Context, ref rt.ExecutionRef, req rt.ExecRequest) (rt.ExecResult, error) {
	if len(req.Command) != 2 || req.Command[1] != "rpc" {
		return rt.ExecResult{}, errors.New("unexpected Guest command")
	}
	if req.Command[0] == agents.CommandPath {
		w.methods = append(w.methods, "snapshot")
		if ref.InstanceID != "source" || w.barrier == nil {
			return rt.ExecResult{}, errors.New("snapshot without source freezer")
		}
		var input agents.Request
		if err := json.Unmarshal([]byte(req.Stdin), &input); err != nil {
			return rt.ExecResult{}, err
		}
		now := time.Now().UTC()
		session := agents.Session{ID: input.SessionID, OwnerEpoch: input.OwnerEpoch, MachineID: "source", ExecutionEpoch: ref.ExecutionEpoch,
			Harness: "codex", Model: "test-model", Effort: "high", Cwd: "/workspace", State: "running", ActiveTurn: "turn_2", LastSeq: 11, ProviderSessionID: "provider",
			Boundary: &agents.Boundary{ProviderSessionID: "provider", ProviderTurnID: "provider_turn_1", CompletedAt: now.Add(-time.Second), Seq: 5, SourceMachineID: "source", SourceExecutionEpoch: ref.ExecutionEpoch}}
		if w.unverifiedBranch {
			return rt.ExecResult{Stdout: JSON(agents.Response{Error: &agents.RPCError{Code: "CAPABILITY_NOT_VERIFIED",
				Message: "Harness has no verified exact branch for the completed conversation"}})}, nil
		}
		return rt.ExecResult{Stdout: JSON(agents.Response{Session: &session})}, nil
	}
	if req.Command[0] != tasks.TaskctlPath {
		return rt.ExecResult{}, errors.New("unexpected Guest executable")
	}
	var input tasks.Request
	if err := json.Unmarshal([]byte(req.Stdin), &input); err != nil {
		return rt.ExecResult{}, err
	}
	w.methods = append(w.methods, input.Method)
	out := tasks.Response{Binding: input.Binding}
	switch input.Method {
	case "hello":
		out.Hello = &tasks.Hello{Protocol: tasks.ProtocolVersion, Cgroup: true, Barrier: w.barrier}
	case "prepare_managed_fork":
		if w.barrier == nil {
			now := time.Now().UTC()
			w.barrier = &tasks.Capture{OperationID: input.OperationID, Purpose: "managed_agent_fork", Source: *input.Binding, Ready: true, ReadyAt: &now,
				Frozen: []tasks.FrozenTask{{ManagedPayload: &tasks.ManagedPayload{SessionID: "sess", OwnerEpoch: "owner"}}}}
		}
		out.Capture = w.barrier
		if w.lostPrepareReply {
			w.lostPrepareReply = false
			return rt.ExecResult{}, rt.ErrUnavailable
		}
	case "finish_capture":
		if ref.InstanceID != "source" || w.barrier == nil {
			return rt.ExecResult{}, errors.New("thaw without source freezer")
		}
		w.barrier = nil
	case "complete_managed_fork":
		if ref.InstanceID == "source" || w.barrier != nil || input.Source.MachineID != "source" || input.Binding.MachineID == "source" {
			return rt.ExecResult{}, errors.New("child disposition ran on the wrong execution")
		}
	default:
		return rt.ExecResult{}, errors.New("unexpected Task method")
	}
	return rt.ExecResult{Stdout: JSON(out)}, nil
}

func TestManagedAgentForkGateReconcilesBeforeSubmission(t *testing.T) {
	for _, scenario := range []string{"continue", "cancel", "unexpected_worker_receipt", "unverified_branch"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			engine, worker, req := nativeForkFixture(t, ctx)
			fixture := &controlledManagedFork{forkRuntime: worker, lostPrepareReply: true, unverifiedBranch: scenario == "unverified_branch"}
			engine.runtimes = rt.NewResolver(&createRuntime{}, map[rt.BundleRoute]rt.Adapter{worker.route: fixture})
			req.Request = JSON(map[string]bool{"managed_agent_sessions": true})
			op, _, err := engine.DB.Accept(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			read := func() registry.Operation {
				t.Helper()
				result, err := engine.DB.GetOperation(ctx, op.ID)
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			if err := engine.drive(ctx, read()); !errors.Is(err, rt.ErrUnavailable) ||
				read().Stage != "managed_agent_prepare" || fixture.barrier == nil || worker.submissions != 0 {
				t.Fatalf("unconfirmed prepare was not persisted safely: %v %#v", err, read())
			}
			engine = New(engine.DB, engine.runtimes, engine.Config)
			switch scenario {
			case "unverified_branch":
				if err := engine.drive(ctx, read()); err != nil {
					t.Fatal(err)
				}
				final := read()
				var failure Failure
				if final.State != registry.Failed || json.Unmarshal(final.Error, &failure) != nil || failure.Code != "CAPABILITY_NOT_VERIFIED" ||
					fixture.barrier != nil || worker.submissions != 0 {
					t.Fatalf("unsupported history did not release source before Worker submission: %#v", final)
				}
			case "cancel":
				current := read()
				_, _, err := engine.DB.Mutate(ctx, registry.MutationRequest{PrincipalID: req.PrincipalID, Epoch: req.Epoch, Key: "cancel",
					Scope: "POST /v1/operations/" + op.ID + "/cancel", Request: JSON(struct{}{}), ExpectedRevision: current.Version},
					func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
						out, err := engine.CancelNativeForkTx(ctx, tx, op.ID, current.Version)
						return registry.MutationResult{Response: JSON(out)}, err
					})
				if err != nil {
					t.Fatal(err)
				}
				if err := engine.drive(ctx, read()); err != nil {
					t.Fatal(err)
				}
				final := read()
				if final.State != registry.Cancelled || final.Effect != registry.EffectNone || fixture.barrier != nil || worker.submissions != 0 {
					t.Fatalf("cancel before dispatch did not thaw source %#v", final)
				}
			case "unexpected_worker_receipt":
				worker.forkReceipt = rt.OperationReceipt{OperationID: op.ID, Revision: 1}
				before := len(fixture.methods)
				if err := engine.drive(ctx, read()); err != nil {
					t.Fatal(err)
				}
				if read().State != registry.RecoveryRequired || len(fixture.methods) != before || worker.submissions != 0 {
					t.Fatal("existing Worker receipt did not fence re-preparation")
				}
			case "continue":
				for i := 0; i < 3; i++ {
					if err := engine.drive(ctx, read()); err != nil {
						t.Fatal(err)
					}
				}
				final := read()
				var result struct {
					Sessions []capturedAgent `json:"managed_agent_sessions"`
					Capture  struct {
						ID         string    `json:"capture_id"`
						ObservedAt time.Time `json:"observed_at"`
					} `json:"vm_capture"`
				}
				if err := json.Unmarshal(final.Result, &result); err != nil {
					t.Fatal(err)
				}
				if worker.submissions != 1 || fixture.barrier != nil || len(result.Sessions) != 1 || result.Sessions[0].Boundary.ProviderTurnID != "provider_turn_1" ||
					result.Capture.ID != "one-source-cut" || result.Capture.ObservedAt.IsZero() || final.Children[0].State != "ready" {
					t.Fatalf("managed fork did not retain boundaries and gate ordering %#v %#v", final, result)
				}
				if methods := fmt.Sprint(fixture.methods); methods != "[hello prepare_managed_fork hello prepare_managed_fork snapshot finish_capture complete_managed_fork]" {
					t.Fatalf("unexpected managed fork method order %s", methods)
				}
			}
		})
	}
}
