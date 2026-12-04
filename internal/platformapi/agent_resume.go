package platformapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"sandbox-platform/internal/agents"
	"sandbox-platform/internal/agentsindex"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/tasks"
)

var (
	errAgentResumeFailed   = errors.New("Agent recovery Task failed")
	errAgentResumeProtocol = errors.New("Agent recovery status did not identify a Session")
)

func (s *Server) resumeAgentExecution(ctx context.Context, row agentsindex.Record, b registry.Binding,
	p auth.Principal, in agentsindex.Inbox) (agentsindex.Record, error) {
	keyHash := sha256.Sum256(lifecycle.JSON([4]any{row.ID, b.ExecutionEpoch, in.ControlEpoch, in.RequestID}))
	key := fmt.Sprintf("agent_resume_%x", keyHash[:20])
	if agentReplacementPending(row, b) {
		op, err := s.DB.GetOperation(ctx, row.ResumeOperationID)
		if err != nil || !op.Terminal() {
			return row, err
		}
		candidate := row
		candidate.ExecutionEpoch = b.ExecutionEpoch
		candidate.TaskID = agentRecoveryTask(op.ID)
		switch op.State {
		case registry.Succeeded:
			status, err := s.sessionRPC(ctx, candidate, b, agents.Request{Method: "status"})
			phase, err := agentResumePhase(status, err)
			if err != nil {
				return row, err
			}
			switch phase {
			case "idle", "running":
				if _, err := s.observeAgentStatus(ctx, candidate, b, status.Session); err != nil {
					return row, err
				}
				return s.agentIndex().Get(ctx, row.ID)
			case "failed", "closed", "dormant":
				row.TaskID = candidate.TaskID
			default:
				reply, err := s.Call(ctx, b, tasks.Request{Method: "status", TaskID: candidate.TaskID})
				if err != nil {
					return row, err
				}
				if !taskMatches(reply.Task, candidate.TaskID, b) {
					return row, registry.ErrStaleObservation
				}
				if !reply.Task.Terminal() {
					return row, nil
				}
				row.TaskID = candidate.TaskID
			}
		}
		var submitted storedTask
		if json.Unmarshal(op.Request, &submitted) != nil || submitted.TaskKey == key {
			return row, errAgentResumeFailed
		}
	}

	source, err := s.DB.GetOperation(ctx, row.OperationID)
	if err != nil {
		return row, err
	}
	var saved storedTask
	if json.Unmarshal(source.Request, &saved) != nil || !saved.ManagedAgent || saved.EnvDigest == "" ||
		source.MachineID != row.MachineID || source.BindingID != row.BindingID || source.State != registry.Succeeded {
		return row, errAgentResumeFailed
	}
	if _, err := s.agentInboxPrincipal(ctx, in, row.MachineID); err != nil {
		return row, err
	}
	// Retain any confirmed send and retire uncertain claims before installing
	// another provider. Messages still pending have never been sent.
	sending, err := s.agentIndex().Sending(ctx, row.ID)
	if err != nil {
		return row, err
	}
	for _, claim := range sending {
		if _, err := s.recoverAgentDelivery(ctx, row, b, claim); err != nil {
			return row, err
		}
	}
	if err := s.stopPreviousAgentTask(ctx, row, b); err != nil {
		return row, err
	}
	if _, err := s.agentInboxPrincipal(ctx, in, row.MachineID); err != nil {
		return row, err
	}
	saved.TaskKey, saved.ExpectedGeneration, saved.AgentResumeEpoch = key, b.Generation, b.ExecutionEpoch
	accept := registry.AcceptRequest{
		Kind: "task_start", MachineID: row.MachineID, PrincipalID: p.ID, CredentialID: p.CredentialID,
		Epoch: in.ControlEpoch, Key: key, Scope: "POST /internal/agents/" + row.ID + "/resume",
		ExpectedGeneration: b.Generation, Request: lifecycle.JSON(saved), AdmitRuntime: s.AdmitRuntime,
		AdmitNative: s.AdmitNativePower,
		OnAccepted: func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
			return agentsindex.ReserveResume(ctx, tx, row, b, op)
		},
	}
	if strings.HasPrefix(in.CredentialID, "gc_") {
		accept.CredentialID = ""
		accept.AdmitGuest = func(ctx context.Context, tx *sql.Tx, op registry.Operation, replay bool) error {
			return s.Auth.AuthorizeGuestAgentRecoveryTx(ctx, tx, op, in.CredentialID, replay)
		}
	}
	_, _, err = s.DB.Accept(ctx, accept)
	return row, err
}

func agentResumePhase(status agents.Response, err error) (string, error) {
	if err != nil {
		return "", err
	}
	if status.Session == nil {
		return "", errAgentResumeProtocol
	}
	switch status.Session.State {
	case "idle", "running", "starting", "unknown", "failed", "closed", "dormant":
		return status.Session.State, nil
	default:
		return "", errAgentResumeProtocol
	}
}

func agentReplacementPending(row agentsindex.Record, b registry.Binding) bool {
	return row.ResumeOperationID != "" && row.ResumeEpoch == b.ExecutionEpoch &&
		row.TaskID != agentRecoveryTask(row.ResumeOperationID)
}

func agentRecoveryTask(operation string) string {
	return "task_" + strings.TrimPrefix(operation, "op_")
}

func (s *Server) recoverAgentDelivery(ctx context.Context, row agentsindex.Record, b registry.Binding, in agentsindex.Inbox) (agentsindex.Message, error) {
	result := in.Message
	reply, err := s.agentRPC(ctx, b, agents.Request{
		Method: "request", SessionID: row.ID, OwnerEpoch: row.OwnerEpoch, RequestID: in.RequestID,
	})
	if err != nil && !errors.Is(agentRPCFailure(err), registry.ErrNotFound) {
		return result, err
	}
	if err == nil && reply.Message != nil && reply.Message.RequestID == in.RequestID &&
		(reply.Message.TargetTurn != "" && reply.Message.QueueState != "dispatching" ||
			reply.Message.QueueState == "queued" || reply.Message.QueueState == "cancelled" || reply.Message.ErrorCode != "") {
		result = agentMessage(in, reply.Message)
	} else {
		result.Delivery, result.QueueState, result.ErrorCode = "unknown", "rejected", "AGENT_DELIVERY_UNKNOWN"
	}
	err = s.agentIndex().Complete(ctx, in, result)
	if errors.Is(err, registry.ErrConflict) {
		prior, err := s.agentIndex().Inbox(ctx, in.SessionID, in.RequestID)
		return prior.Message, err
	}
	return result, err
}

func (s *Server) stopPreviousAgentTask(ctx context.Context, row agentsindex.Record, b registry.Binding) error {
	if row.TaskID == "" {
		return nil
	}
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	zero := 0
	for cancelled := false; ; cancelled = true {
		request := tasks.Request{Method: "status", TaskID: row.TaskID}
		if !cancelled {
			request.Method, request.GraceSeconds = "cancel", &zero
			request.OperationID = "agent_resume_cancel_" + row.TaskID
		}
		reply, err := s.Call(wait, b, request)
		var refusal *tasks.RPCError
		if errors.As(err, &refusal) && refusal.Code == "NOT_FOUND" {
			return nil
		}
		if err != nil {
			return err
		}
		if !taskMatches(reply.Task, row.TaskID, b) {
			return registry.ErrStaleObservation
		}
		if reply.Task.Terminal() {
			return s.observeTask(ctx, row.BindingID, *reply.Task)
		}
		select {
		case <-wait.Done():
			return wait.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
