package platformapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/runtime"
	"sandbox-platform/internal/sealed"
	"sandbox-platform/internal/tasks"
)

func (s *Server) resolveGuestBridgeSource(r *http.Request, peer auth.AttestedGuestContext) (bridgeSource, func(context.Context) error, error) {
	proofs := r.Header.Values(bridgeSourceHeader)
	if len(proofs) == 0 {
		return bridgeSource{}, nil, nil
	}
	if len(proofs) != 1 || len(proofs[0]) > 160 {
		return bridgeSource{}, nil, auth.ErrUnauthenticated
	}
	kind, proof, split := strings.Cut(proofs[0], ".")
	if !split {
		return bridgeSource{}, nil, auth.ErrUnauthenticated
	}
	switch kind {
	case string(bridgeExecStream), string(bridgeSSHStream):
		if s.bridge == nil {
			return bridgeSource{}, nil, auth.ErrUnauthenticated
		}
		value, ok := s.bridge.sourceProofs.Load(proofs[0])
		if !ok {
			return bridgeSource{}, nil, auth.ErrUnauthenticated
		}
		live := value.(liveBridgeSource)
		if live.peer != peer {
			return bridgeSource{}, nil, auth.ErrUnauthenticated
		}
		fence := func(ctx context.Context) error {
			if _, ok := s.bridge.sourceProofs.Load(proofs[0]); !ok {
				return auth.ErrUnauthenticated
			}
			return live.check(ctx)
		}
		return live.source, fence, fence(r.Context())
	case "agent":
		return s.resolveAgentBridgeSource(r.Context(), peer, proof)
	case "automation":
		id, secret, ok := strings.Cut(proof, ".")
		if !ok || s.automation == nil {
			return bridgeSource{}, nil, auth.ErrUnauthenticated
		}
		run, err := automation.GetRun(r.Context(), s.DB.ReadDB(), id)
		if err != nil || secret == "" ||
			subtle.ConstantTimeCompare([]byte(run.BridgeProofHash), []byte(automation.HashProof(secret))) != 1 {
			return bridgeSource{}, nil, auth.ErrUnauthenticated
		}
		run, err = s.currentAutomationGuest(r.Context(), peer, run)
		if err != nil {
			return bridgeSource{}, nil, err
		}
		source := automationBridgeSource(run.SourceDeviceID, run.SourceCredentialID, run.CredentialID)
		fence := s.automationBridgeFence(peer, run)
		return source, fence, fence(r.Context())
	default:
		return bridgeSource{}, nil, auth.ErrUnauthenticated
	}
}

// Include every trusted binding coordinate in an installation-keyed proof.
// The receiving Guest can relay the proof but cannot mint an execution claim.
func (s *Server) agentBridgeSourceProof(id, credential string, b registry.Binding) (string, error) {
	p := guestContext(b)
	claim := lifecycle.JSON([]any{"sandbox.agent.bridge.source/v1", id, credential, p.MachineID, p.BindingID,
		p.WorkerID, p.RuntimeInstanceID, p.RuntimeBundleID, p.RuntimeObjectID, p.IncarnationID, p.Generation, p.ExecutionEpoch})
	proof, err := sealed.New(s.Config.StateDir).Fingerprint(claim)
	if err != nil {
		return "", err
	}
	return "agent." + id + "." + proof, nil
}

func (s *Server) resolveAgentBridgeSource(ctx context.Context, peer auth.AttestedGuestContext, proof string) (bridgeSource, func(context.Context) error, error) {
	id, _, ok := strings.Cut(proof, ".")
	if !ok {
		return bridgeSource{}, nil, auth.ErrUnauthenticated
	}
	row, err := s.agentIndex().Get(ctx, id)
	if err != nil || row.MachineID != peer.MachineID || row.BindingID != peer.BindingID ||
		row.BindingGeneration != peer.Generation || row.SourceDeviceID == "" || row.SourceCredentialID == "" {
		return bridgeSource{}, nil, auth.ErrUnauthenticated
	}
	binding, err := s.runningAgentBinding(ctx, row)
	if err != nil || guestContext(binding) != peer {
		return bridgeSource{}, nil, auth.ErrUnauthenticated
	}
	operation := row.OperationID
	if row.ResumeEpoch == binding.ExecutionEpoch && row.ResumeOperationID != "" &&
		row.TaskID == agentRecoveryTask(row.ResumeOperationID) {
		operation = row.ResumeOperationID
	}
	op, err := s.DB.GetOperation(ctx, operation)
	var launch struct {
		Execution *runtime.ExecutionRef `json:"task_execution"`
		Target    string                `json:"expected_state,omitempty"`
	}
	if err != nil || op.BindingID != peer.BindingID || op.PrincipalID != row.PrincipalID ||
		(op.State != registry.Dispatching && op.State != registry.Observing && op.State != registry.Succeeded) ||
		json.Unmarshal(op.Dispatch, &launch) != nil || launch.Execution == nil ||
		*launch.Execution != binding.ExecutionRef() || launch.Target != row.TaskID {
		return bridgeSource{}, nil, auth.ErrUnauthenticated
	}
	expected, err := s.agentBridgeSourceProof(id, row.SourceCredentialID, binding)
	if err != nil {
		return bridgeSource{}, nil, err
	}
	if subtle.ConstantTimeCompare([]byte(expected), []byte("agent."+proof)) != 1 {
		return bridgeSource{}, nil, auth.ErrUnauthenticated
	}
	fence := func(ctx context.Context) error {
		control, err := s.DB.Control(ctx)
		if err != nil {
			return err
		}
		if control.Maintenance || control.ControlEpoch != op.ControlEpoch {
			return auth.ErrForbidden
		}
		current, err := s.agentIndex().Get(ctx, id)
		if err != nil || current.State == "closed" || current.State == "failed" || current.TaskID != row.TaskID ||
			current.SourceDeviceID != row.SourceDeviceID || current.SourceCredentialID != row.SourceCredentialID {
			return auth.ErrUnauthenticated
		}
		b, err := s.runningAgentBinding(ctx, current)
		if err != nil || guestContext(b) != peer {
			return auth.ErrUnauthenticated
		}
		return s.checkBridgeTask(ctx, b, row.TaskID)
	}
	source := bridgeSource{DeviceID: row.SourceDeviceID, CredentialID: row.SourceCredentialID}
	return source, fence, fence(ctx)
}

func (s *Server) checkBridgeTask(ctx context.Context, b registry.Binding, id string) error {
	reply, err := s.Call(ctx, b, tasks.Request{Method: "status", TaskID: id})
	if err != nil {
		return err
	}
	task := reply.Task
	if task == nil || task.ID != id || task.MachineID != b.MachineID || task.Generation != b.Generation ||
		task.Namespace != b.TaskNamespace || task.OriginTaskID != "" || task.State != "running" || task.Runner == nil {
		return auth.ErrUnauthenticated
	}
	return nil
}

// Recheck a private run proof's original execution and durable generation
// before consuming a device delivery or exposing a result.
func (s *Server) automationBridgeFence(peer auth.AttestedGuestContext, expected automation.RunRecord) func(context.Context) error {
	return func(ctx context.Context) error {
		b, err := s.currentBridgeExecution(ctx, peer)
		if err != nil {
			return err
		}
		control, err := s.DB.Control(ctx)
		if err != nil {
			return err
		}
		if control.Maintenance || control.ControlEpoch != expected.ControlEpoch {
			return auth.ErrForbidden
		}
		run, err := automation.GetRun(ctx, s.DB.ReadDB(), expected.ID)
		if err != nil || run.ProofHash != expected.ProofHash || run.BridgeProofHash != expected.BridgeProofHash || run.Generation != expected.Generation ||
			run.BindingID != b.ID || run.BindingGeneration != b.Generation ||
			run.IncarnationID != b.IncarnationID || run.ExecutionEpoch != b.ExecutionEpoch {
			return auth.ErrUnauthenticated
		}
		if err := currentAutomationRun(ctx, s.DB.ReadDB(), run); err != nil {
			return err
		}
		if _, err := s.automationActor(ctx, run.PrincipalID, run.CredentialID, run.GuestGrantID, run.MachineID); err != nil {
			return err
		}
		return s.checkBridgeTask(ctx, b, run.TaskID)
	}
}
