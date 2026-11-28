package tasks

import (
	"path/filepath"
)

const managedAgentExecutable = "/usr/local/bin/sandbox-agent-session"
const managedAgentStateDir = "/var/lib/sandbox-agents"

func validateManagedPayload(payload *ManagedPayload, spec Spec) error {
	if payload == nil {
		return nil
	}
	if !identifier.MatchString(payload.SessionID) || !identifier.MatchString(payload.OwnerEpoch) ||
		len(spec.Argv) != 2 || spec.Argv[0] != managedAgentExecutable || spec.Argv[1] != "serve" ||
		(spec.User != "" && spec.User != "root" && spec.User != "0") {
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

func (m *manager) idleManagedPayload(task Task) bool {
	if task.State != "running" || task.Runner == nil || task.OriginTaskID != "" {
		return false
	}
	payload, err := m.managedPayload(task)
	if err != nil || payload == nil {
		return false
	}
	var activity struct {
		PID  int  `json:"pid"`
		Busy bool `json:"busy"`
	}
	err = readJSON(filepath.Join(managedAgentStateDir, payload.SessionID, "activity.json"), &activity)
	if err != nil || activity.Busy || activity.PID != task.Runner.ChildPID {
		return false
	}
	start, err := processStart(activity.PID)
	return err == nil && start == task.Runner.ChildTime
}

func (m *manager) dispositionCancelled(frozen FrozenTask, operationID string) bool {
	result, err := m.readResult(taskIndex{RunID: frozen.RunID})
	if err != nil || result == nil || result.Reason != "interrupted_by_restore" {
		return false
	}
	var intent cancelIntent
	err = readJSON(m.j.run(frozen.RunID, "cancel.json"), &intent)
	return err == nil && intent.OperationID == operationID && intent.Reason == result.Reason
}
