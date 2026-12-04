// Package apitypes defines the HTTP models used by the platform and sandboxctl.
package apitypes

import (
	"encoding/json"
	"time"
)

type AgentSession struct {
	ID                string          `json:"session_id"`
	RequestID         string          `json:"request_id"`
	OperationID       string          `json:"operation_id,omitempty"`
	MachineID         string          `json:"machine_id"`
	BindingGeneration int64           `json:"binding_generation"`
	ExecutionEpoch    int64           `json:"execution_epoch,omitempty"`
	TaskID            string          `json:"task_id,omitempty"`
	Harness           string          `json:"harness"`
	HarnessVersion    string          `json:"harness_version,omitempty"`
	ProviderSessionID string          `json:"provider_session_id,omitempty"`
	Model             string          `json:"model,omitempty"`
	Effort            string          `json:"effort,omitempty"`
	Cwd               string          `json:"cwd,omitempty"`
	AccountID         string          `json:"account_id,omitempty"`
	SourceDeviceID    string          `json:"source_device_id,omitempty"`
	SourceBinding     string          `json:"source_binding,omitempty"`
	State             string          `json:"state"`
	ActiveTurnID      string          `json:"active_turn_id,omitempty"`
	Queued            int             `json:"queued"`
	LastSeq           uint64          `json:"last_seq"`
	BackgroundCount   int             `json:"background_count"`
	CloseWhenDone     bool            `json:"close_when_done"`
	RexSessionID      string          `json:"rex_session_id,omitempty"`
	RexBlockID        string          `json:"rex_block_id,omitempty"`
	RexError          string          `json:"rex_error,omitempty"`
	ErrorCode         string          `json:"error_code,omitempty"`
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
	Boundary          json.RawMessage `json:"boundary,omitempty"`
	ForkOperationID   string          `json:"fork_operation_id,omitempty"`
	SourceSessionID   string          `json:"source_session_id,omitempty"`
	SourceMachineID   string          `json:"source_machine_id,omitempty"`
	VMCaptureID       string          `json:"vm_capture_id,omitempty"`
	VMCapturedAt      *time.Time      `json:"vm_captured_at,omitempty"`
}

type AgentInterrupt struct {
	TurnID     string `json:"turn_id,omitempty"`
	MessageID  string `json:"message_id,omitempty"`
	ClearQueue bool   `json:"clear_queue,omitempty"`
}

type AgentMessage struct {
	ID           string    `json:"message_id,omitempty"`
	RequestID    string    `json:"request_id"`
	Delivery     string    `json:"delivery"`
	TargetTurnID string    `json:"target_turn_id,omitempty"`
	QueueState   string    `json:"queue_state"`
	AcceptedAt   time.Time `json:"accepted_at"`
	ErrorCode    string    `json:"error_code,omitempty"`
}
