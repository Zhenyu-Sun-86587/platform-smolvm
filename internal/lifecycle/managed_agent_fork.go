package lifecycle

import (
	"context"
	"errors"
	"time"

	"sandbox-platform/internal/agents"
	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/tasks"
)

type managedAgentFork struct {
	Ready             bool                   `json:"ready"`
	PreparedAt        time.Time              `json:"prepared_at,omitempty"`
	CaptureObservedAt *time.Time             `json:"capture_observed_at,omitempty"`
	Sessions          []capturedAgent        `json:"sessions"`
	CaptureAutomation bool                   `json:"capture_automation,omitempty"`
	AutomationOnly    bool                   `json:"automation_only,omitempty"`
	Automations       []automation.JobRecord `json:"automations,omitempty"`
}

type capturedAgent struct {
	SessionID    string           `json:"session_id"`
	RequestID    string           `json:"request_id"`
	Harness      string           `json:"harness"`
	Model        string           `json:"model"`
	Effort       string           `json:"effort"`
	Cwd          string           `json:"cwd"`
	AccountID    string           `json:"account_id,omitempty"`
	GuestAccount bool             `json:"guest_account,omitempty"`
	Boundary     *agents.Boundary `json:"boundary"`
}

func (j *Job) advanceAgentFork(ctx context.Context, control rt.NativeForkControl) error {
	if j.Intent.Fork.Submission.Expected != j.Binding.ExecutionRef() || j.Intent.SourceTaskBinding == nil ||
		*j.Intent.SourceTaskBinding != *GuestBinding(j.Binding) {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "managed Agent fork source execution changed"})
	}
	// The prepared gate is committed before SubmitFork. A Worker receipt
	// in this earlier stage therefore cannot prove a protected cut.
	prior, err := control.QueryOperation(ctx, j.Op.ID)
	if err == nil {
		j.Written = true
		if prior.Fork != nil && prior.Fork.SourceReleased && j.checkForkReceipt(prior) == nil {
			if err := j.cleanupAgentForkSource(ctx); err != nil {
				return err
			}
		}
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "Worker has a fork receipt without durable managed Agent gate evidence"})
	}
	if !launchReceiptMissing(err) {
		return err
	}
	if j.Intent.Fork.CancelRequested {
		return j.cancelUnsubmittedAgentFork(ctx)
	}
	if err := j.prepareAgentForkSource(ctx); err != nil {
		if errors.Is(err, rt.ErrUnavailable) || ctx.Err() != nil {
			return err
		}
		if cleanupErr := j.cleanupAgentForkSource(ctx); cleanupErr != nil {
			return cleanupErr
		}
		j.Written = false
		return j.fail(ctx, err)
	}
	if err := j.Stage(ctx, "worker_fork", ""); err != nil {
		return err
	}
	return j.submitNativeFork(ctx, control)
}

func (j *Job) checkForkSubmission(ctx context.Context, control rt.NativeForkControl) (*rt.OperationReceipt, error) {
	if j.Intent.Fork.AgentGate == nil {
		return j.checkGuestSubmission(ctx, control.QueryOperation)
	}
	current, err := j.DB.GetOperation(ctx, j.Op.ID)
	if err != nil {
		return nil, err
	}
	if current.Version != j.Op.Version {
		return nil, registry.ErrOperationState
	}
	if j.Intent.Fork.CancelRequested {
		return nil, j.cancelUnsubmittedAgentFork(ctx)
	}
	err = j.DB.CheckGuestDispatch(ctx, j.Op.ID)
	if !errors.Is(err, registry.ErrGuestAuthorityRevoked) {
		return nil, err
	}
	prior, queryErr := control.QueryOperation(ctx, j.Op.ID)
	if queryErr == nil {
		return &prior, nil
	}
	if !launchReceiptMissing(queryErr) {
		return nil, queryErr
	}
	if cleanupErr := j.cleanupAgentForkSource(ctx); cleanupErr != nil {
		return nil, cleanupErr
	}
	j.Written = false
	return nil, j.fail(ctx, &Failure{"PERMISSION_DENIED", err.Error()})
}

func (j *Job) cancelUnsubmittedAgentFork(ctx context.Context) error {
	if err := j.cleanupAgentForkSource(ctx); err != nil {
		return err
	}
	j.Written = false
	step := registry.TransitionRequest{Effect: registry.EffectNone, SourceDisposition: registry.SourceRunning, ReleaseSourceLock: true,
		Error: JSON(map[string]string{"code": "FORK_CANCELLED", "message": "managed Agent fork cancelled before Worker submission"})}
	for _, child := range j.Op.Children {
		step.ForkChildren = append(step.ForkChildren, registry.ForkChildTransition{Ordinal: child.Ordinal, State: "quarantined", ErrorCode: "FORK_CANCELLED"})
	}
	return j.finish(ctx, registry.Cancelled, step)
}

func (j *Job) cleanupAgentForkSource(ctx context.Context) error {
	status, err := j.Call(ctx, j.Binding, tasks.Request{Method: "hello"})
	if err != nil {
		return err
	}
	if status.Hello == nil {
		return &Failure{"CAPABILITY_NOT_VERIFIED", "source Task capture status is unavailable"}
	}
	if status.Hello.Barrier == nil || status.Hello.Barrier.OperationID != j.Op.ID {
		return nil
	}
	return j.finishAgentForkSource(ctx)
}

func (j *Job) prepareAgentForkSource(ctx context.Context) error {
	status, err := j.Call(ctx, j.Binding, tasks.Request{Method: "hello"})
	if err != nil {
		return err
	}
	if status.Hello == nil || !status.Hello.Cgroup {
		return &Failure{"CAPABILITY_NOT_VERIFIED", "source Task freezer is unavailable"}
	}
	binding := GuestBinding(j.Binding)
	if status.Binding == nil || *status.Binding != *binding || status.Hello.Transition != "" {
		if _, err := j.Engine.syncNativeTaskIndex(ctx, j.Binding); err != nil {
			return err
		}
	}
	gate := j.Intent.Fork.AgentGate
	policy := ""
	if gate.CaptureAutomation {
		policy = "agents_and_automations"
		if gate.AutomationOnly {
			policy = "automations"
		}
	}
	reply, err := j.Call(ctx, j.Binding, tasks.Request{Method: "prepare_managed_fork", OperationID: j.Op.ID, Policy: policy})
	if err != nil {
		return err
	}
	capture := reply.Capture
	if capture == nil || !capture.Ready || capture.ReadyAt == nil || capture.Source != *binding ||
		capture.OperationID != j.Op.ID || capture.Purpose != "managed_agent_fork" || capture.Policy != policy {
		return &Failure{"CAPABILITY_NOT_VERIFIED", "source did not prove its selected managed cgroups frozen"}
	}
	guest, ok := j.Runtime.(rt.NativeGuestControl)
	if !ok {
		return rt.ErrUnsupported
	}
	run := func(ctx context.Context, argv []string, stdin []byte) ([]byte, error) {
		reply, err := guest.GuestExec(ctx, j.Binding.ExecutionRef(), rt.ExecRequest{Command: argv, Stdin: string(stdin), TimeoutSeconds: 15})
		if err != nil {
			return nil, err
		}
		if reply.ExitCode != 0 {
			return nil, errors.New("Agent Session snapshot command failed")
		}
		return reply.Stdout, nil
	}
	sessions := make([]capturedAgent, 0, len(capture.Frozen))
	seen := map[string]bool{}
	for _, frozen := range capture.Frozen {
		payload := frozen.ManagedPayload
		if payload != nil && payload.AutomationRunID != "" {
			if !gate.CaptureAutomation || seen[payload.AutomationRunID] {
				return &Failure{"CAPABILITY_NOT_VERIFIED", "unexpected frozen Automation identity"}
			}
			if err := j.verifyFrozenAutomation(ctx, frozen); err != nil {
				return err
			}
			seen[payload.AutomationRunID] = true
			continue
		}
		if payload == nil || gate.AutomationOnly || seen[payload.SessionID] {
			return &Failure{"CAPABILITY_NOT_VERIFIED", "frozen payload has no unique Session identity"}
		}
		seen[payload.SessionID] = true
		snapshot, err := agents.Call(ctx, run, agents.Request{Method: "snapshot", SessionID: payload.SessionID, OwnerEpoch: payload.OwnerEpoch})
		if err != nil {
			var refusal *agents.RPCError
			if errors.As(err, &refusal) && refusal.Code == "CAPABILITY_NOT_VERIFIED" {
				return &Failure{refusal.Code, refusal.Message}
			}
			return err
		}
		session := snapshot.Session
		if session == nil || session.ID != payload.SessionID || session.OwnerEpoch != payload.OwnerEpoch ||
			session.MachineID != j.Binding.MachineID || session.ExecutionEpoch != j.Binding.ExecutionEpoch ||
			session.ProviderSessionID == "" || session.State == "starting" || session.State == "failed" {
			return &Failure{"CAPABILITY_NOT_VERIFIED", "frozen payload has no verified conversation boundary"}
		}
		if boundary := session.Boundary; boundary != nil && (boundary.ProviderSessionID != session.ProviderSessionID ||
			boundary.CompletedAt.IsZero() || boundary.ProviderTurnID == "" || boundary.Seq > session.LastSeq) {
			return &Failure{"CAPABILITY_NOT_VERIFIED", "frozen payload conversation boundary is inconsistent"}
		}
		sessions = append(sessions, capturedAgent{SessionID: session.ID, RequestID: session.RequestID, Harness: session.Harness,
			Model: session.Model, Effort: session.Effort, Cwd: session.Cwd, AccountID: session.AccountID,
			GuestAccount: session.GuestAccount, Boundary: session.Boundary})
	}
	if gate.CaptureAutomation {
		var err error
		gate.Automations, err = j.captureAutomationDefinitions(ctx, j.DB.ReadDB(), seen)
		if err != nil {
			return err
		}
	}
	gate.Ready, gate.PreparedAt, gate.Sessions = true, *capture.ReadyAt, sessions
	return nil
}

func (j *Job) finishAgentForkSource(ctx context.Context) error {
	if j.Intent.Fork.AgentGate == nil {
		return nil
	}
	reply, err := j.Call(ctx, j.Binding, tasks.Request{Method: "finish_capture", OperationID: j.Op.ID})
	if err != nil {
		return err
	}
	if reply.Binding == nil || *reply.Binding != *GuestBinding(j.Binding) {
		return &Failure{"CAPABILITY_NOT_VERIFIED", "source did not confirm release of its managed Agent cgroups"}
	}
	return nil
}

func (j *Job) completeAgentForkChild(ctx context.Context, child registry.Binding, ref rt.ExecutionRef) error {
	if j.Intent.Fork.AgentGate == nil {
		return nil
	}
	child.RuntimeInstanceObjectID, child.IncarnationID, child.ExecutionEpoch = ref.InstanceID, ref.IncarnationID, ref.ExecutionEpoch
	target := GuestBinding(child)
	reply, err := j.Call(ctx, child, tasks.Request{Method: "complete_managed_fork", OperationID: j.Op.ID, Source: j.Intent.SourceTaskBinding, Binding: target})
	if err != nil {
		var refusal *tasks.RPCError
		if errors.As(err, &refusal) {
			return &Failure{"RECOVERY_REQUIRED", "child Agent freezer disposition was refused: " + refusal.Error()}
		}
		// The Guest control agent may still be rebinding its transport.
		return errors.Join(rt.ErrUnavailable, err)
	}
	if reply.Binding == nil || *reply.Binding != *target {
		return &Failure{"RECOVERY_REQUIRED", "child Agent freezer disposition did not prove its binding"}
	}
	return nil
}
