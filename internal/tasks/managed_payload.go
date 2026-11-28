package tasks

import (
	"path/filepath"
)

const managedAgentExecutable = "/usr/local/bin/sandbox-agent-session"
const managedAgentStateDir = "/var/lib/sandbox-agents"
const ManagedAutomationExecutable = "/usr/local/bin/sandbox-automation"
const managedAutomationActivityDir = "/run/sandbox-automation"

func validateManagedPayload(payload *ManagedPayload, spec Spec) error {
	if payload == nil {
		return nil
	}
	if spec.User != "" && spec.User != "root" && spec.User != "0" {
		return rpcError("INVALID_REQUEST", "managed payload requires the verified root adapter")
	}
	if payload.AutomationRunID != "" {
		if !identifier.MatchString(payload.AutomationRunID) || payload.SessionID != "" || payload.OwnerEpoch != "" ||
			len(spec.Argv) < 4 || spec.Argv[0] != ManagedAutomationExecutable || spec.Argv[1] != "run" ||
			spec.Argv[2] != "--" || !filepath.IsAbs(spec.Argv[3]) {
			return rpcError("INVALID_REQUEST", "managed payload must be a verified Automation runner")
		}
		return nil
	}
	if !identifier.MatchString(payload.SessionID) || !identifier.MatchString(payload.OwnerEpoch) ||
		len(spec.Argv) != 2 || spec.Argv[0] != managedAgentExecutable || spec.Argv[1] != "serve" {
		return rpcError("INVALID_REQUEST", "managed payload must be a verified Agent Session adapter")
	}
	return nil
}

func sameManagedPayload(a, b *ManagedPayload) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func (m *manager) managedPayload(task Task) (*ManagedPayload, error) {
	var request taskRequest
	if err := readJSON(m.j.run(task.RunID, "request.json"), &request); err != nil {
		return nil, err
	}
	return request.ManagedPayload, nil
}

func (m *manager) idleManagedPayload(task Task) *ManagedPayload {
	if task.State != "running" || task.Runner == nil || task.OriginTaskID != "" {
		return nil
	}
	payload, err := m.managedPayload(task)
	if err != nil || payload == nil {
		return nil
	}
	var activity struct {
		PID  int  `json:"pid"`
		Busy bool `json:"busy"`
	}
	path := filepath.Join(managedAgentStateDir, payload.SessionID, "activity.json")
	if payload.AutomationRunID != "" {
		path = filepath.Join(managedAutomationActivityDir, payload.AutomationRunID+".json")
	}
	err = readJSON(path, &activity)
	if err != nil || activity.Busy || activity.PID != task.Runner.ChildPID {
		return nil
	}
	start, err := processStart(activity.PID)
	if err != nil || start != task.Runner.ChildTime {
		return nil
	}
	return payload
}

func (m *manager) dispositionCancelled(frozen FrozenTask, operationID string) bool {
	result, err := m.readResult(taskIndex{RunID: frozen.RunID})
	if err != nil || result == nil || result.Reason != "interrupted_by_restore" {
		return false
	}
	return m.hasRestoreCancellationIntent(frozen, operationID)
}

func (m *manager) hasRestoreCancellationIntent(frozen FrozenTask, operationID string) bool {
	var intent cancelIntent
	err := readJSON(m.j.run(frozen.RunID, "cancel.json"), &intent)
	return err == nil && intent.OperationID == operationID && intent.Reason == "interrupted_by_restore"
}
