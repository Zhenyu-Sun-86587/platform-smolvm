package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
)

const (
	MigrateMachine = "machine_migrate"
	MigrationCold  = "cold"
	MigrationLive  = "live"

	MigrationInspectSource   = "inspect_source"
	MigrationPreflightTarget = "preflight_target"
	MigrationPrewarmTarget   = "prewarm_target"
	MigrationPrecopyTarget   = "precopy_target"
	MigrationHoldSource      = "hold_source"
	MigrationPrepareTarget   = "prepare_target"
	MigrationFenceSource     = "fence_source"
	MigrationActivateTarget  = "activate_target"
	MigrationAbortTarget     = "abort_target"
	MigrationResumeSource    = "resume_source"
	MigrationFinalizeSource  = "finalize_source"
	MigrationFinalizeTarget  = "finalize_target"
)

// MigrationEndpoint binds a logical owner to one particular Worker route and
// execution. Owner epochs advance by one even when unused binding generations
// were allocated by other lifecycle operations.
type MigrationEndpoint struct {
	WorkerID             string       `json:"worker_id"`
	RuntimeInstanceID    string       `json:"runtime_instance_id"`
	LocalInstanceID      string       `json:"local_instance_id"`
	RuntimeName          string       `json:"runtime_name"`
	BundleID             string       `json:"bundle_id"`
	BundleDigest         string       `json:"bundle_digest"`
	ReaderID             string       `json:"reader_id"`
	BindingID            string       `json:"binding_id"`
	Generation           int64        `json:"generation"`
	OwnerEpoch           int64        `json:"owner_epoch"`
	Execution            ExecutionRef `json:"execution"`
	BindingIncarnationID string       `json:"binding_incarnation_id,omitempty"`
}

type MigrationTicket struct {
	ID        string            `json:"id"`
	MachineID string            `json:"machine_id"`
	Mode      string            `json:"mode"`
	Source    MigrationEndpoint `json:"source"`
	Target    MigrationEndpoint `json:"target"`
}

func (t MigrationTicket) TargetOperationID() string {
	digest := sha256.Sum256([]byte(t.ID))
	return fmt.Sprintf("migration-target-%x", digest[:16])
}

func (t MigrationTicket) Digest() string {
	encoded, _ := json.Marshal(t)
	return fmt.Sprintf("sha256:%x", sha256.Sum256(encoded))
}

// MigrationReceipt records a Worker response for a single immutable attempt
// and endpoint. Details are internal to the authenticated transfer path.
type MigrationReceipt struct {
	MigrationID    string               `json:"migration_id"`
	TicketDigest   string               `json:"ticket_digest"`
	Step           string               `json:"step"`
	Execution      ExecutionRef         `json:"execution"`
	Proof          string               `json:"proof"`
	ProofScope     *MigrationProofScope `json:"proof_scope"`
	CaptureID      string               `json:"capture_id,omitempty"`
	ManifestDigest string               `json:"manifest_digest,omitempty"`
	PausedAtUnixMS int64                `json:"paused_at_unix_ms,omitempty"`
	Details        json.RawMessage      `json:"details,omitempty"`
}

type MigrationProofScope struct {
	Side            string `json:"side"`
	OwnerEpoch      int64  `json:"owner_epoch"`
	BindingRevision int64  `json:"binding_revision"`
	ManifestDigest  string `json:"manifest_digest,omitempty"`
}

func (r MigrationReceipt) StoppedSource() *ExecutionRef {
	var details struct {
		Execution *ExecutionRef `json:"stopped_execution"`
	}
	if r.Step != MigrationResumeSource || json.Unmarshal(r.Details, &details) != nil {
		return nil
	}
	return details.Execution
}

type MigrationOwnerDecision struct {
	MigrationID      string            `json:"migration_id"`
	TicketDigest     string            `json:"ticket_digest"`
	Source           MigrationEndpoint `json:"source"`
	Target           MigrationEndpoint `json:"target"`
	SourceFenceProof string            `json:"source_fence_proof"`
	TargetReadyProof string            `json:"target_ready_proof"`
}

type MigrationStepRequest struct {
	PrecopyAckedRound uint32                  `json:"precopy_acked_round,omitempty"`
	Ticket            MigrationTicket         `json:"ticket"`
	Step              string                  `json:"step"`
	Hold              *MigrationReceipt       `json:"hold,omitempty"`
	Ready             *MigrationReceipt       `json:"ready,omitempty"`
	Fence             *MigrationReceipt       `json:"fence,omitempty"`
	Abort             *MigrationReceipt       `json:"abort,omitempty"`
	Decision          *MigrationOwnerDecision `json:"decision,omitempty"`
	Network           json.RawMessage         `json:"network,omitempty"`
	BootEnvironment   *BootEnvironmentAttempt `json:"boot_environment,omitempty"`
}

func (r MigrationStepRequest) Endpoint() MigrationEndpoint {
	switch r.Step {
	case MigrationPreflightTarget, MigrationPrewarmTarget, MigrationPrecopyTarget, MigrationPrepareTarget, MigrationActivateTarget, MigrationAbortTarget, MigrationFinalizeTarget:
		return r.Ticket.Target
	default:
		return r.Ticket.Source
	}
}

func (r MigrationStepRequest) Matches(out MigrationReceipt) bool {
	endpoint := r.Endpoint()
	side := "source"
	if endpoint == r.Ticket.Target {
		side = "target"
	}
	scope := out.ProofScope
	return out.MigrationID == r.Ticket.ID && out.TicketDigest == r.Ticket.Digest() &&
		out.Step == r.Step && out.Execution == endpoint.Execution && out.Proof != "" &&
		scope != nil && *scope == (MigrationProofScope{side, endpoint.OwnerEpoch, endpoint.Generation, out.ManifestDigest})
}

// MigrationControl is an authenticated route to the Worker for the selected
// step. Repeating the same step observes or continues the original attempt.
type MigrationControl interface {
	MigrationStep(context.Context, MigrationStepRequest) (MigrationReceipt, error)
}
