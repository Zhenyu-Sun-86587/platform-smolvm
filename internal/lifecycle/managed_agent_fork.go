package lifecycle

import (
	"context"
	"errors"
	"time"

	"sandbox-platform/internal/agents"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/tasks"
)

type managedAgentFork struct {
	Ready             bool            `json:"ready"`
	PreparedAt        time.Time       `json:"prepared_at,omitempty"`
	CaptureObservedAt *time.Time      `json:"capture_observed_at,omitempty"`
	Sessions          []capturedAgent `json:"sessions"`
}

type capturedAgent struct {
	SessionID string           `json:"session_id"`
	RequestID string           `json:"request_id"`
	Harness   string           `json:"harness"`
	Model     string           `json:"model"`
	Effort    string           `json:"effort"`
	Cwd       string           `json:"cwd"`
	AccountID string           `json:"account_id,omitempty"`
	Boundary  *agents.Boundary `json:"boundary"`
}

func (j *Job) advanceAgentFork(ctx context.Context, control rt.NativeForkControl) error {
	if j.Intent.Fork.Submission.Expected != j.Binding.ExecutionRef() || j.Intent.SourceTaskBinding == nil ||
		*j.Intent.SourceTaskBinding != *GuestBinding(j.Binding) {
		return j.fail(ctx, &Failure{"RECOVERY_REQUIRED", "managed Agent fork source execution changed"})
	}
	if err := j.prepareAgentForkSource(ctx); err != nil {
		if errors.Is(err, rt.ErrUnavailable) || ctx.Err() != nil {
			return err
		}
		if cleanupErr := j.finishAgentForkSource(ctx); cleanupErr != nil {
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
	reply, err := j.Call(ctx, j.Binding, tasks.Request{Method: "prepare_managed_fork", OperationID: j.Op.ID})
	if err != nil {
		return err
	}
	capture := reply.Capture
	if capture == nil || !capture.Ready || capture.ReadyAt == nil || capture.Source != *binding ||
		capture.OperationID != j.Op.ID || capture.Purpose != "managed_agent_fork" {
		return &Failure{"CAPABILITY_NOT_VERIFIED", "source did not prove its managed Agent cgroups frozen"}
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
		if payload == nil || seen[payload.SessionID] {
			return &Failure{"CAPABILITY_NOT_VERIFIED", "frozen payload has no unique Session identity"}
		}
		seen[payload.SessionID] = true
		snapshot, err := agents.Call(ctx, run, agents.Request{Method: "snapshot", SessionID: payload.SessionID, OwnerEpoch: payload.OwnerEpoch})
		if err != nil {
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
			Model: session.Model, Effort: session.Effort, Cwd: session.Cwd, AccountID: session.AccountID, Boundary: session.Boundary})
	}
	gate := j.Intent.Fork.AgentGate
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
