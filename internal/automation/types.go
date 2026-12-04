package automation

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

const (
	ConfigEnv   = "SANDBOX_AUTOMATION_EXECUTION"
	EventTTL    = 15 * time.Minute
	MaxAttempts = 5
)

type SourceFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

type SourceBundle struct {
	Entry      string       `json:"entry"`
	SourceHash string       `json:"source_hash"`
	Files      []SourceFile `json:"files"`
	Truncated  bool         `json:"truncated"`
}

type Dependency struct {
	Toolkit          string `json:"toolkit"`
	Alias            string `json:"alias,omitempty"`
	ConnectionID     string `json:"connection_id,omitempty"`
	AuthorizationURL string `json:"authorization_url,omitempty"`
}

type Registration struct {
	ID         string          `json:"id"`
	Kind       string          `json:"kind"`
	Spec       string          `json:"spec,omitempty"`
	Toolkit    string          `json:"toolkit,omitempty"`
	Alias      string          `json:"alias,omitempty"`
	Slug       string          `json:"slug,omitempty"`
	SchemaHash string          `json:"schema_hash,omitempty"`
	Config     json.RawMessage `json:"config,omitempty"`
	ProviderID string          `json:"provider_id,omitempty"`
	NextAt     *time.Time      `json:"next_at,omitempty"`
}

type Definition struct {
	Description     string     `json:"description,omitempty"`
	Schedule        string     `json:"schedule,omitempty"`
	Enabled         *bool      `json:"enabled,omitempty"`
	NextScheduledAt *time.Time `json:"next_scheduled_at,omitempty"`
}

type Job struct {
	Definition
	ID             string          `json:"id"`
	MachineID      string          `json:"machine_id"`
	EntryPath      string          `json:"entry_path"`
	Generation     int64           `json:"generation"`
	State          string          `json:"state"`
	SourceHash     string          `json:"source_hash,omitempty"`
	SourceDeviceID string          `json:"source_device_id,omitempty"`
	SourceBinding  string          `json:"source_binding,omitempty"`
	EnvRevision    json.RawMessage `json:"env_revision,omitempty"`
	Bindings       []Dependency    `json:"bindings"`
	Registrations  []Registration  `json:"registrations"`
	Attempt        int             `json:"attempt"`
	NextAttemptAt  *time.Time      `json:"next_attempt_at,omitempty"`
	LastRunAt      *time.Time      `json:"last_run_at,omitempty"`
	TaskID         string          `json:"task_id,omitempty"`
	Error          string          `json:"error,omitempty"`
	Name           string          `json:"name,omitempty"`
}

type JobRecord struct {
	ScriptContent string `json:"script_content,omitempty"`
	Job
	RunID              string   `json:"run_id"`
	Args               []string `json:"args,omitempty"`
	PrincipalID        string   `json:"principal_id"`
	CredentialID       string   `json:"credential_id"`
	GuestGrantID       string   `json:"guest_grant_id,omitempty"`
	SourceCredentialID string   `json:"source_credential_id,omitempty"`
}

type Run struct {
	ID             string `json:"id"`
	MachineID      string `json:"machine_id"`
	EntryPath      string `json:"entry_path"`
	State          string `json:"state"`
	JobID          string `json:"job_id,omitempty"`
	TaskID         string `json:"task_id,omitempty"`
	OperationID    string `json:"operation_id"`
	ExitCode       *int   `json:"exit_code,omitempty"`
	Error          string `json:"error,omitempty"`
	Generation     int64  `json:"generation,omitempty"`
	SourceHash     string `json:"source_hash,omitempty"`
	SourceDeviceID string `json:"source_device_id,omitempty"`
	SourceBinding  string `json:"source_binding,omitempty"`
}

type RunRecord struct {
	Run
	JobKey             string          `json:"job_key"`
	Args               []string        `json:"args,omitempty"`
	PrincipalID        string          `json:"principal_id"`
	CredentialID       string          `json:"credential_id"`
	GuestGrantID       string          `json:"guest_grant_id,omitempty"`
	SourceCredentialID string          `json:"source_credential_id,omitempty"`
	BindingID          string          `json:"binding_id"`
	BindingGeneration  int64           `json:"binding_generation"`
	ExecutionEpoch     int64           `json:"execution_epoch,omitempty"`
	IncarnationID      string          `json:"incarnation_id,omitempty"`
	ControlEpoch       string          `json:"control_epoch,omitempty"`
	ProofHash          string          `json:"proof_hash,omitempty"`
	BridgeProofHash    string          `json:"bridge_proof_hash,omitempty"`
	Attempt            int             `json:"attempt"`
	Bindings           []Dependency    `json:"bindings,omitempty"`
	EnvRevision        json.RawMessage `json:"env_revision,omitempty"`
	Settled            bool            `json:"settled,omitempty"`
}

type GuestConfig struct {
	RunID             string `json:"run_id"`
	MachineID         string `json:"machine_id"`
	BindingID         string `json:"binding_id"`
	BindingGeneration int64  `json:"binding_generation"`
	IncarnationID     string `json:"incarnation_id"`
	ExecutionEpoch    int64  `json:"execution_epoch"`
	SourceDeviceID    string `json:"source_device_id,omitempty"`
	Proof             string `json:"proof"`
	BridgeProof       string `json:"bridge_proof,omitempty"`
	AuthorizeSchedule bool   `json:"authorize_schedule,omitempty"`
}

type Preflight struct {
	SourceHash        string       `json:"source_hash"`
	AuthorizeSchedule bool         `json:"authorize_schedule,omitempty"`
	Bindings          []Dependency `json:"bindings"`
	Source            SourceBundle `json:"source,omitempty"`
}

type Delivery struct {
	ID            string          `json:"id"`
	Registrations []string        `json:"registration_ids"`
	Payload       json.RawMessage `json:"payload"`
	EventID       string          `json:"event_id"`
	ProviderLogID string          `json:"provider_log_id,omitempty"`
	ExpiresAt     time.Time       `json:"expires_at"`
}

func JobID(machine, path string) string { return "job_" + hash(machine, path)[:32] }
func RunID(machine, actor, request string) string {
	return "arun_" + hash(machine, actor, request)[:32]
}
func RouteID(ownerID, toolkit, alias string) string {
	return "ajr_" + hash(ownerID, toolkit, alias)[:32]
}
func HashProof(proof string) string { return hash(proof) }

func hash(parts ...string) string {
	h := sha256.New()
	for _, value := range parts {
		fmt.Fprintf(h, "%d:", len(value))
		h.Write([]byte(value))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func RetryAt(attempt int, now time.Time) *time.Time {
	if attempt < 1 || attempt >= MaxAttempts {
		return nil
	}
	due := now.Add(time.Second * time.Duration(1<<attempt))
	return &due
}

func (job Job) CronDue(now time.Time) bool {
	return job.Enabled != nil && *job.Enabled && job.NextScheduledAt != nil && !job.NextScheduledAt.After(now) &&
		(job.State == "ready" || job.State == "exited" || job.State == "failed")
}

func (job Job) NextWake() *time.Time {
	if job.State != "background" {
		return job.NextScheduledAt
	}
	// A running guest with registered handlers owns its wake schedule.
	var next *time.Time
	for _, registration := range job.Registrations {
		if at := registration.NextAt; registration.Kind == "schedule" && at != nil && (next == nil || at.Before(*next)) {
			next = at
		}
	}
	return next
}
