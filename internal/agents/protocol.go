package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"time"

	"sandbox-platform/internal/tasks"
)

const (
	CommandPath = "/usr/local/bin/sandbox-agent-session"
	ConfigEnv   = "SANDBOX_AGENT_SESSION_CONFIG"
	ModelKeyEnv = "SANDBOX_AGENT_SESSION_CODEX_API_KEY"
	StateDir    = "/var/lib/sandbox-agents"
	RuntimeDir  = "/run/sandbox-agents"
	maxDocument = 4 << 20
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,79}$`)

type Config struct {
	SessionID             string            `json:"session_id"`
	RequestID             string            `json:"request_id"`
	MachineID             string            `json:"machine_id"`
	OwnerEpoch            string            `json:"owner_epoch"`
	ExecutionEpoch        int64             `json:"execution_epoch"`
	BindingNonce          string            `json:"binding_nonce,omitempty"`
	Harness               string            `json:"harness"`
	Model                 string            `json:"model,omitempty"`
	Effort                string            `json:"effort,omitempty"`
	Cwd                   string            `json:"cwd,omitempty"`
	AccountID             string            `json:"account_id,omitempty"`
	GuestAccount          bool              `json:"guest_account,omitempty"`
	Instructions          string            `json:"instructions,omitempty"`
	MaxSteps              int               `json:"max_steps,omitempty"`
	IdleReclaim           bool              `json:"idle_reclaim,omitempty"`
	BranchSourceSessionID string            `json:"branch_source_session_id,omitempty"`
	Boundary              *Boundary         `json:"boundary,omitempty"`
	Env                   map[string]string `json:"-"`
}

type Boundary struct {
	ProviderSessionID string `json:"provider_session_id"`
	// ProviderTurnID carries the official fork point. Claude uses a committed
	// message UUID in this field while a Codex fork point is a turn ID.
	ProviderTurnID       string    `json:"provider_turn_id"`
	Seq                  uint64    `json:"seq"`
	CompletedAt          time.Time `json:"completed_at"`
	SourceMachineID      string    `json:"source_machine_id"`
	SourceExecutionEpoch int64     `json:"source_execution_epoch"`
}

type Model struct {
	ID            string   `json:"id"`
	Efforts       []string `json:"efforts"`
	DefaultEffort string   `json:"default_effort,omitempty"`
	Default       bool     `json:"default,omitempty"`
}

type HarnessDescriptor struct {
	Harness                string   `json:"harness"`
	InstalledVersion       string   `json:"installed_version,omitempty"`
	ProtocolRevision       string   `json:"protocol_revision,omitempty"`
	Models                 []Model  `json:"models,omitempty"`
	AuthModes              []string `json:"auth_modes,omitempty"`
	AuthState              string   `json:"auth_state,omitempty"`
	MidTurnInput           bool     `json:"mid_turn_input"`
	ForkBoundaryCapability bool     `json:"fork_boundary_capability"`
	RootPermissionMode     string   `json:"root_permission_mode,omitempty"`
	Available              bool     `json:"available"`
	Reason                 string   `json:"reason,omitempty"`
}

type Session struct {
	ID                string    `json:"id"`
	RequestID         string    `json:"request_id"`
	MachineID         string    `json:"machine_id"`
	OwnerEpoch        string    `json:"owner_epoch"`
	ExecutionEpoch    int64     `json:"execution_epoch"`
	TaskID            string    `json:"task_id,omitempty"`
	Harness           string    `json:"harness"`
	HarnessVersion    string    `json:"harness_version,omitempty"`
	ProviderSessionID string    `json:"provider_session_id,omitempty"`
	Model             string    `json:"model,omitempty"`
	Effort            string    `json:"effort,omitempty"`
	Cwd               string    `json:"cwd"`
	AccountID         string    `json:"account_id,omitempty"`
	GuestAccount      bool      `json:"guest_account,omitempty"`
	State             string    `json:"state"`
	ActiveTurn        string    `json:"active_turn,omitempty"`
	Queued            int       `json:"queued"`
	BackgroundCount   int       `json:"background_count"`
	LastSeq           uint64    `json:"last_seq"`
	CloseWhenDone     bool      `json:"close_when_done"`
	RexSessionID      string    `json:"rex_session_id,omitempty"`
	RexBlockID        string    `json:"rex_block_id,omitempty"`
	RexError          string    `json:"rex_error,omitempty"`
	Error             string    `json:"error,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	OriginBoundary    *Boundary `json:"origin_boundary,omitempty"`
	Boundary          *Boundary `json:"boundary,omitempty"`
}

type Message struct {
	ID          string    `json:"id"`
	RequestID   string    `json:"request_id"`
	Input       string    `json:"input,omitempty"`
	When        string    `json:"when"`
	AcceptedAt  time.Time `json:"accepted_at"`
	Delivery    string    `json:"delivery"`
	TargetTurn  string    `json:"target_turn,omitempty"`
	QueueState  string    `json:"queue_state"`
	ErrorCode   string    `json:"error_code,omitempty"`
	TimeoutSecs int       `json:"timeout_secs,omitempty"`
	MaxSteps    int       `json:"max_steps,omitempty"`
}

type Turn struct {
	ID              string          `json:"id"`
	Ordinal         int             `json:"ordinal"`
	ProviderTurnID  string          `json:"provider_turn_id,omitempty"`
	StartedAt       time.Time       `json:"started_at"`
	FinishedAt      *time.Time      `json:"finished_at,omitempty"`
	FinishReason    string          `json:"finish_reason,omitempty"`
	MessageIDs      []string        `json:"message_ids"`
	Usage           json.RawMessage `json:"usage,omitempty"`
	LastReply       string          `json:"last_reply,omitempty"`
	BackgroundCount int             `json:"background_count"`
	Error           string          `json:"error,omitempty"`
}

type Event struct {
	Seq     uint64          `json:"seq"`
	Time    time.Time       `json:"time"`
	Type    string          `json:"type"`
	TurnID  string          `json:"turn_id,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

type EventPage struct {
	Events       []Event `json:"events"`
	RetainedFrom uint64  `json:"retained_from"`
	ResumeAfter  uint64  `json:"resume_after"`
	LastSeq      uint64  `json:"last_seq"`
	Gap          bool    `json:"gap"`
}

type Summary struct {
	Ordinal      uint64          `json:"ordinal"`
	SessionID    string          `json:"session_id"`
	MachineID    string          `json:"machine_id"`
	TurnID       string          `json:"turn_id"`
	Harness      string          `json:"harness"`
	Model        string          `json:"model"`
	FinishedAt   time.Time       `json:"finished_at"`
	FinishReason string          `json:"finish_reason"`
	DurationMS   int64           `json:"duration_ms"`
	Usage        json.RawMessage `json:"usage,omitempty"`
	HasError     bool            `json:"has_error,omitempty"`
}

type Request struct {
	Method             string          `json:"method"`
	SessionID          string          `json:"session_id,omitempty"`
	OwnerEpoch         string          `json:"owner_epoch,omitempty"`
	RequestID          string          `json:"request_id,omitempty"`
	Input              string          `json:"input,omitempty"`
	When               string          `json:"when,omitempty"`
	TurnID             string          `json:"turn_id,omitempty"`
	MessageID          string          `json:"message_id,omitempty"`
	ClearQueue         bool            `json:"clear_queue,omitempty"`
	ExpectedActiveTurn *string         `json:"expected_active_turn,omitempty"`
	AfterSeq           uint64          `json:"after_seq,omitempty"`
	WaitMillis         int             `json:"wait_ms,omitempty"`
	Limit              int             `json:"limit,omitempty"`
	TimeoutSecs        int             `json:"timeout_secs,omitempty"`
	MaxSteps           int             `json:"max_steps,omitempty"`
	WhenDone           bool            `json:"when_done,omitempty"`
	ProviderRequestID  string          `json:"provider_request_id,omitempty"`
	ProviderResponse   json.RawMessage `json:"provider_response,omitempty"`
}

type Response struct {
	Session   *Session            `json:"session,omitempty"`
	Message   *Message            `json:"message,omitempty"`
	Turn      *Turn               `json:"turn,omitempty"`
	Events    []Event             `json:"events,omitempty"`
	EventPage *EventPage          `json:"event_page,omitempty"`
	Summaries []Summary           `json:"summaries,omitempty"`
	Harnesses []HarnessDescriptor `json:"harnesses,omitempty"`
	Rex       *RexVersion         `json:"rex,omitempty"`
	Error     *RPCError           `json:"error,omitempty"`
}

type RexVersion struct {
	Version        string `json:"rex_version"`
	Commit         string `json:"commit"`
	APIRevision    int    `json:"api_revision"`
	APIMinRevision int    `json:"api_min_revision"`
	Platform       string `json:"platform"`
	Dirty          bool   `json:"dirty"`
}

type RPCError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return e.Code + ": " + e.Message }

func failure(code, message string) *RPCError { return &RPCError{Code: code, Message: message} }

func (c *Config) validate() error {
	if !idPattern.MatchString(c.SessionID) || !idPattern.MatchString(c.OwnerEpoch) ||
		!idPattern.MatchString(c.MachineID) || c.RequestID == "" || len(c.RequestID) > 512 || c.ExecutionEpoch < 0 {
		return errors.New("session, request, machine and owner identity are required")
	}
	if c.Cwd == "" {
		c.Cwd = tasks.DefaultWorkDir
	}
	if !filepath.IsAbs(c.Cwd) || filepath.Clean(c.Cwd) != c.Cwd || len(c.Instructions) > 64<<10 || c.MaxSteps < 0 {
		return errors.New("invalid workspace or instructions limit")
	}
	switch c.Harness {
	case "codex", "claude", "antigravity":
	default:
		return errors.New("unsupported harness")
	}
	if c.BranchSourceSessionID != "" && !idPattern.MatchString(c.BranchSourceSessionID) {
		return errors.New("invalid source Agent Session identity")
	}
	if c.Boundary != nil && (c.Boundary.ProviderTurnID == "" || c.Boundary.ProviderSessionID == "" || c.Boundary.CompletedAt.IsZero()) {
		return errors.New("a completed provider turn is required to branch")
	}
	return nil
}

// TaskSpec embeds launch settings in the Task environment so the platform can
// seal them alongside existing Task overrides.
func TaskSpec(cfg Config) (tasks.Spec, error) {
	if err := cfg.validate(); err != nil {
		return tasks.Spec{}, err
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return tasks.Spec{}, err
	}
	env := make(map[string]string, len(cfg.Env)+1)
	for key, value := range cfg.Env {
		env[key] = value
	}
	env[ConfigEnv] = string(raw)
	return tasks.Spec{Argv: []string{CommandPath, "serve"}, Cwd: cfg.Cwd, Env: env}, nil
}

func Call(ctx context.Context, exec tasks.ExecFunc, request Request) (Response, error) {
	raw, err := json.Marshal(request)
	if err != nil {
		return Response{}, err
	}
	out, err := exec(ctx, []string{CommandPath, "rpc"}, raw)
	if err != nil {
		return Response{}, err
	}
	var response Response
	if err := json.Unmarshal(out, &response); err != nil {
		return Response{}, fmt.Errorf("decode Guest Agent Session response: %w", err)
	}
	if response.Error != nil {
		return response, response.Error
	}
	return response, nil
}

func decode(input io.Reader, dest any) error {
	raw, err := io.ReadAll(io.LimitReader(input, maxDocument+1))
	if err != nil {
		return err
	}
	if len(raw) > maxDocument {
		return errors.New("Agent Session document exceeds limit")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(dest); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("Agent Session document must contain one object")
	}
	return nil
}
