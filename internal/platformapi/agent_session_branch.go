package platformapi

import (
	"context"
	"encoding/json"
	"time"

	"sandbox-platform/internal/agents"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type agentBranch struct {
	sourceMachine string
	captureID     string
	capturedAt    *time.Time
	boundary      json.RawMessage
}

func (s *Server) agentBranchStart(ctx context.Context, p auth.Principal, child registry.Binding, input agentStartInput, cfg *agents.Config) (agentBranch, error) {
	var branch agentBranch
	if input.ForkOperationID == "" {
		return branch, nil
	}
	op, err := s.DB.GetOperation(ctx, input.ForkOperationID)
	if err != nil {
		return branch, err
	}
	if !rt.IsNativeFork(op.Kind) {
		return branch, registry.ErrInvalid
	}
	if err := p.Authorize(auth.ActionRead, op.MachineID); err != nil {
		return branch, err
	}
	if !op.Terminal() || op.Effect != registry.EffectApplied && op.Effect != "partial" {
		return branch, agentFailure("AGENT_FORK_NOT_READY", "The original managed Fork has no settled applied result")
	}
	targetReady := false
	for _, target := range op.Children {
		if target.MachineID == child.MachineID && target.BindingID == child.ID && target.State == "ready" {
			targetReady = true
			break
		}
	}
	if !targetReady {
		return branch, agentFailure("AGENT_FORK_NOT_READY", "The Fork receipt does not contain this ready child binding")
	}
	var result struct {
		CaptureID string `json:"capture_id"`
		Capture   struct {
			ObservedAt *time.Time `json:"observed_at"`
		} `json:"vm_capture"`
		Sessions []struct {
			SessionID    string           `json:"session_id"`
			Harness      string           `json:"harness"`
			Model        string           `json:"model"`
			Effort       string           `json:"effort"`
			Cwd          string           `json:"cwd"`
			AccountID    string           `json:"account_id"`
			GuestAccount bool             `json:"guest_account,omitempty"`
			Boundary     *agents.Boundary `json:"boundary"`
		} `json:"managed_agent_sessions"`
	}
	if json.Unmarshal(op.Result, &result) != nil || result.CaptureID == "" {
		return branch, agentFailure("AGENT_FORK_NOT_READY", "The Fork receipt has no managed conversation boundary")
	}
	for _, source := range result.Sessions {
		if source.SessionID != input.SourceSessionID {
			continue
		}
		if mismatchedAgentSetting(input.Harness, source.Harness) || mismatchedAgentSetting(input.Model, source.Model) ||
			mismatchedAgentSetting(input.Effort, source.Effort) || mismatchedAgentSetting(input.Cwd, source.Cwd) ||
			mismatchedAgentSetting(input.AccountID, source.AccountID) || input.Instructions != "" || input.GuestAccount && source.AccountID != "" {
			return branch, agentFailure("AGENT_FORK_CONFIG_MISMATCH", "The branch must use the captured Agent configuration")
		}
		if source.Boundary != nil && source.Boundary.SourceMachineID != op.MachineID {
			return branch, registry.ErrStaleObservation
		}
		cfg.Harness, cfg.Model, cfg.Effort, cfg.Cwd, cfg.AccountID = source.Harness, source.Model, source.Effort, source.Cwd, source.AccountID
		if source.GuestAccount {
			cfg.GuestAccount = true
		}
		cfg.BranchSourceSessionID, cfg.Boundary = source.SessionID, source.Boundary
		branch = agentBranch{sourceMachine: op.MachineID, captureID: result.CaptureID, capturedAt: result.Capture.ObservedAt}
		if source.Boundary != nil {
			branch.boundary = lifecycle.JSON(source.Boundary)
		}
		return branch, nil
	}
	return branch, registry.ErrNotFound
}

func mismatchedAgentSetting(request, captured string) bool {
	return request != "" && request != captured
}
