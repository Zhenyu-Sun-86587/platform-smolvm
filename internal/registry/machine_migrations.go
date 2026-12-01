package registry

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/sealed"
)

const (
	MigrationPreparing      = "preparing"
	MigrationSourceFenced   = "source_fenced"
	MigrationActivating     = "activating"
	MigrationCleanupPending = "cleanup_pending"
	MigrationCompleted      = "completed"
	MigrationAborting       = "aborting"
	MigrationAborted        = "aborted"
)

type MigrationInput struct {
	TargetWorkerID string `json:"target_worker_id"`
	Mode           string `json:"mode"`
}

// MigrationEvidence is private control state. Raw network and Worker receipt
// data can contain transport authorizations and must stay out of user results.
type MigrationEvidence struct {
	Receipts        map[string]rt.MigrationReceipt `json:"receipts,omitempty"`
	Network         json.RawMessage                `json:"network,omitempty"`
	BootRevision    *rt.EnvironmentRevision        `json:"boot_revision,omitempty"`
	BootEnvironment *BootEnvironmentIntent         `json:"boot_environment,omitempty"`
	BootApplied     *rt.BootEnvironmentProof       `json:"boot_applied,omitempty"`
	SourcePower     PowerState                     `json:"source_power"`
	SourceMayBeHeld bool                           `json:"source_may_be_held,omitempty"`
	TargetMayExist  bool                           `json:"target_may_exist,omitempty"`
	HoldStarted     int64                          `json:"hold_started_unix_ms,omitempty"`
	ActivatedAt     int64                          `json:"activated_at_unix_ms,omitempty"`
	Milestones      MigrationMilestones            `json:"milestones,omitzero"`
	CleanupAttempts int                            `json:"cleanup_attempts,omitempty"`
	CleanupRetryAt  int64                          `json:"cleanup_retry_at_unix_ms,omitempty"`
	CleanupError    json.RawMessage                `json:"cleanup_error,omitempty"`
	Connection      string                         `json:"connections,omitempty"`
	Precopy         json.RawMessage                `json:"precopy,omitempty"`
}

type BootEnvironmentIntent struct {
	rt.BootEnvironmentAttempt
	Material sealed.Ref `json:"material"`
}

type MachineMigration struct {
	Ticket          rt.MigrationTicket
	Phase           string
	Decision        string
	CancelRequested bool
	Evidence        MigrationEvidence
}

// MigrationMilestones records Unix milliseconds at which Platform observed
// each durable boundary. Unobserved milestones are omitted.
type MigrationMilestones struct {
	OwnerCommitted  int64 `json:"owner_committed,omitempty"`
	Activated       int64 `json:"activated,omitempty"`
	GuestReady      int64 `json:"guest_ready,omitempty"`
	NetworkReady    int64 `json:"network_ready,omitempty"`
	CleanupPending  int64 `json:"cleanup_pending,omitempty"`
	SourceFinalized int64 `json:"source_finalized,omitempty"`
	BackupReleased  int64 `json:"backup_released,omitempty"`
	Completed       int64 `json:"completed,omitempty"`
}

type MigrationStatus struct {
	ID                 string                   `json:"migration_id"`
	MachineID          string                   `json:"machine_id"`
	Mode               string                   `json:"mode"`
	SourceWorkerID     string                   `json:"source_worker_id"`
	TargetWorkerID     string                   `json:"target_worker_id"`
	ExpectedOwnerEpoch int64                    `json:"expected_owner_epoch"`
	TargetOwnerEpoch   int64                    `json:"target_owner_epoch"`
	Phase              string                   `json:"phase"`
	State              string                   `json:"state"`
	Decision           string                   `json:"decision"`
	CancelRequested    bool                     `json:"cancel_requested"`
	CaptureID          string                   `json:"capture_id,omitempty"`
	ManifestDigest     string                   `json:"manifest_digest,omitempty"`
	PauseMS            *int64                   `json:"pause_ms,omitempty"`
	TargetAvailable    bool                     `json:"target_available"`
	Milestones         MigrationMilestones      `json:"milestones,omitzero"`
	TargetAvailableMS  *int64                   `json:"target_available_ms,omitempty"`
	CleanupCompletedMS *int64                   `json:"cleanup_completed_ms,omitempty"`
	CleanupError       json.RawMessage          `json:"cleanup_error,omitempty"`
	Connections        string                   `json:"connections"`
	BootEnvironment    *rt.BootEnvironmentProof `json:"boot_environment,omitempty"`
	Precopy            json.RawMessage          `json:"precopy,omitempty"`
	Error              json.RawMessage          `json:"error,omitempty"`
}

func (m MachineMigration) Status(op Operation) MigrationStatus {
	hold := m.Evidence.Receipts[rt.MigrationHoldSource]
	var pause *int64
	if m.Ticket.Mode == rt.MigrationLive && m.Evidence.HoldStarted > 0 && m.Evidence.ActivatedAt >= m.Evidence.HoldStarted {
		value := m.Evidence.ActivatedAt - m.Evidence.HoldStarted
		pause = &value
	}
	milestones := m.Evidence.Milestones
	milestones.Activated = m.Evidence.ActivatedAt
	elapsed := func(at int64) *int64 {
		if op.CreatedAt.IsZero() || at < op.CreatedAt.UnixMilli() || at == 0 {
			return nil
		}
		ms := at - op.CreatedAt.UnixMilli()
		return &ms
	}
	return MigrationStatus{
		ID: m.Ticket.ID, MachineID: m.Ticket.MachineID, Mode: m.Ticket.Mode,
		SourceWorkerID: m.Ticket.Source.WorkerID, TargetWorkerID: m.Ticket.Target.WorkerID,
		ExpectedOwnerEpoch: m.Ticket.Source.OwnerEpoch, TargetOwnerEpoch: m.Ticket.Target.OwnerEpoch,
		Phase: m.Phase, State: op.State, Decision: m.Decision, CancelRequested: m.CancelRequested, CaptureID: hold.CaptureID,
		ManifestDigest: hold.ManifestDigest, PauseMS: pause, Connections: m.Evidence.Connection, BootEnvironment: m.Evidence.BootApplied,
		TargetAvailable: m.Decision == "target" && oneOf(m.Phase, MigrationCleanupPending, MigrationCompleted),
		Milestones:      milestones, TargetAvailableMS: elapsed(milestones.CleanupPending),
		CleanupCompletedMS: elapsed(milestones.Completed), CleanupError: m.Evidence.CleanupError,
		Precopy: m.Evidence.Precopy, Error: op.Error,
	}
}

func (m MachineMigration) OwnerDecision() *rt.MigrationOwnerDecision {
	if m.Decision != "target" {
		return nil
	}
	return &rt.MigrationOwnerDecision{MigrationID: m.Ticket.ID, TicketDigest: m.Ticket.Digest(),
		Source: m.Ticket.Source, Target: m.Ticket.Target,
		SourceFenceProof: m.Evidence.Receipts[rt.MigrationFenceSource].Proof,
		TargetReadyProof: m.Evidence.Receipts[rt.MigrationPrepareTarget].Proof,
	}
}

func readMachineMigration(ctx context.Context, db queryer, id string) (MachineMigration, error) {
	var m MachineMigration
	var ticket, evidence string
	err := db.QueryRowContext(ctx, `SELECT ticket_json,phase,decision,cancel_requested,evidence_json
		FROM machine_migrations WHERE operation_id=?`, id).Scan(&ticket, &m.Phase, &m.Decision, &m.CancelRequested, &evidence)
	if err != nil {
		return MachineMigration{}, notFound(err)
	}
	if err := json.Unmarshal([]byte(ticket), &m.Ticket); err != nil {
		return MachineMigration{}, err
	}
	return m, json.Unmarshal([]byte(evidence), &m.Evidence)
}

func (s *Store) GetMachineMigration(ctx context.Context, id string) (MachineMigration, error) {
	return readMachineMigration(ctx, s.reader, id)
}

func (s *Store) GetMigrationStatus(ctx context.Context, id, machine string) (MigrationStatus, error) {
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return MigrationStatus{}, err
	}
	defer tx.Rollback()
	m, err := readMachineMigration(ctx, tx, id)
	if err != nil {
		return MigrationStatus{}, err
	}
	if m.Ticket.MachineID != machine {
		return MigrationStatus{}, ErrNotFound
	}
	op, err := readOperation(ctx, tx, id)
	if err != nil {
		return MigrationStatus{}, err
	}
	return m.Status(op), tx.Commit()
}

func migrationRoute(ctx context.Context, db queryer, worker, instance, bundle string) (rt.MigrationEndpoint, error) {
	var endpoint rt.MigrationEndpoint
	err := db.QueryRowContext(ctx, `SELECT r.worker_id,r.id,r.local_instance_id,r.runtime_bundle_id,b.manifest_digest,
		COALESCE(json_extract(b.manifest_json,'$.contracts.state_reader_id'),'')
		FROM runtime_instances r JOIN runtime_bundles b ON b.id=r.runtime_bundle_id
		JOIN workers w ON w.id=r.worker_id WHERE r.worker_id=? AND r.id=? AND r.runtime_bundle_id=?
		AND w.desired_mode<>'decommissioned' AND b.security_status IN ('unknown','active','legacy-allowed','ready')`,
		worker, instance, bundle).Scan(&endpoint.WorkerID, &endpoint.RuntimeInstanceID, &endpoint.LocalInstanceID,
		&endpoint.BundleID, &endpoint.BundleDigest, &endpoint.ReaderID)
	if err != nil {
		return endpoint, notFound(err)
	}
	if endpoint.ReaderID == "" || endpoint.BundleDigest == "" {
		return endpoint, &rt.Error{Code: "NOT_SUPPORTED", Message: "migration requires an installed Bundle reader"}
	}
	return endpoint, nil
}

func migrationTarget(ctx context.Context, tx *sql.Tx, worker, bundle string) (rt.MigrationEndpoint, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.id FROM runtime_instances r JOIN workers w ON w.id=r.worker_id
		WHERE w.id=? AND w.desired_mode='active' AND r.runtime_bundle_id=? AND r.status='registered'
		ORDER BY r.id LIMIT 2`, worker, bundle)
	if err != nil {
		return rt.MigrationEndpoint{}, err
	}
	var candidates []string
	for rows.Next() {
		var route string
		if err := rows.Scan(&route); err != nil {
			rows.Close()
			return rt.MigrationEndpoint{}, err
		}
		candidates = append(candidates, route)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return rt.MigrationEndpoint{}, err
	}
	rows.Close()
	if len(candidates) != 1 {
		return rt.MigrationEndpoint{}, &rt.Error{Code: "NOT_SUPPORTED", Message: "target must have one active route for the source Bundle and reader"}
	}
	return migrationRoute(ctx, tx, worker, candidates[0], bundle)
}

// SeedMigrationTx runs inside standard Operation acceptance. The source
// revision and lifecycle exclusion are checked by that same transaction.
func (s *Store) SeedMigrationTx(ctx context.Context, tx *sql.Tx, op Operation, in MigrationInput) error {
	if op.Kind != rt.MigrateMachine || !validWorkerID(in.TargetWorkerID) || op.WorkerID == in.TargetWorkerID ||
		!oneOf(in.Mode, rt.MigrationCold, rt.MigrationLive) {
		return fmt.Errorf("%w: migration requires another Worker and a cold or live mode", ErrInvalid)
	}
	m, err := readMachine(ctx, tx, op.MachineID)
	if err != nil {
		return err
	}
	b := m.CurrentBinding
	if b == nil || b.ID != op.BindingID || b.BundleRoute().Legacy() || b.RuntimeInstanceObjectID == "" || b.ExecutionEpoch <= 0 {
		return &rt.Error{Code: "NOT_SUPPORTED", Message: "migration requires a managed machine with an exact source execution"}
	}
	var spec struct {
		LiveComputeGrowth bool `json:"live_compute_growth"`
	}
	if err := json.Unmarshal(m.Spec, &spec); err != nil {
		return err
	}
	if in.Mode == rt.MigrationLive && (b.PowerState != PowerRunning || spec.LiveComputeGrowth) ||
		in.Mode == rt.MigrationCold && !oneOf(string(b.PowerState), string(PowerStopped), string(PowerRunning), string(PowerHibernated)) {
		return &rt.Error{Code: "NOT_SUPPORTED", Message: "source power state or live compute growth is incompatible with migration mode"}
	}
	if b.PowerState == PowerRunning && b.IncarnationID == "" {
		return ErrGeneration
	}
	if b.PowerState != PowerRunning {
		var pending bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM worker_access_wake_holds WHERE binding_id=? AND phase<>'released')
			OR EXISTS(SELECT 1 FROM connection_activity WHERE binding_id=? AND closing=0)`, b.ID, b.ID).Scan(&pending); err != nil {
			return err
		}
		if pending {
			return fmt.Errorf("%w: source has a pending Worker wake", ErrConflict)
		}
	}
	var dependency bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM dependencies WHERE (parent_binding_id=? OR child_binding_id=?)
		AND kind='live_branch_resource' AND status<>'released')`, b.ID, b.ID).Scan(&dependency)
	if err != nil {
		return err
	}
	if dependency {
		return &rt.Error{Code: "NOT_SUPPORTED", Message: "an active live branch dependency prevents cross-Worker migration"}
	}
	source, err := migrationRoute(ctx, tx, op.WorkerID, b.RuntimeInstanceID, b.RuntimeBundleID)
	if err != nil {
		return err
	}
	target, err := migrationTarget(ctx, tx, in.TargetWorkerID, b.RuntimeBundleID)
	if err != nil {
		return err
	}
	source.BindingID, source.Generation, source.RuntimeName, source.Execution = b.ID, b.Generation, b.RuntimeName, b.ExecutionRef()
	source.BindingIncarnationID = b.IncarnationID
	if b.PowerState == PowerStopped || b.PowerState == PowerHibernated {
		source.Execution.IncarnationID = ""
	}
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(migration_owner_epoch,binding_generation),
		(SELECT MAX(generation) FROM runtime_bindings WHERE machine_id=machines.id) FROM machines WHERE id=?`, m.ID).
		Scan(&source.OwnerEpoch, &target.Generation)
	if err != nil {
		return err
	}
	if source.OwnerEpoch == math.MaxInt64 || target.Generation == math.MaxInt64 {
		return ErrGeneration
	}
	target.Generation++
	target.OwnerEpoch = source.OwnerEpoch + 1
	target.BindingID, err = NewID("bind_")
	if err != nil {
		return err
	}
	target.RuntimeName, err = NewID("sbox_")
	if err != nil {
		return err
	}
	nativeOp := (rt.MigrationTicket{ID: op.ID}).TargetOperationID()
	incarnation := sha256.Sum256([]byte(nativeOp + "\x00vmm\x000"))
	target.Execution = rt.ExecutionRef{InstanceID: nodeproto.ManagedInstanceID(target.LocalInstanceID, target.RuntimeName),
		IncarnationID: fmt.Sprintf("vmm-%x", incarnation[:16]), ExecutionEpoch: 1}
	ticket := rt.MigrationTicket{ID: op.ID, MachineID: m.ID, Mode: in.Mode, Source: source, Target: target}
	encoded, err := json.Marshal(ticket)
	if err != nil {
		return err
	}
	evidence, err := json.Marshal(MigrationEvidence{SourcePower: b.PowerState, Connection: "reconnect"})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO machine_migrations(operation_id,machine_id,source_worker_id,source_binding_id,
		source_owner_epoch,target_worker_id,target_binding_id,target_generation,target_owner_epoch,ticket_json,phase,evidence_json)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, op.ID, m.ID, source.WorkerID, source.BindingID, source.OwnerEpoch, target.WorkerID,
		target.BindingID, target.Generation, target.OwnerEpoch, string(encoded), MigrationPreparing, string(evidence))
	if err != nil {
		return err
	}
	return seedMigrationVolumes(ctx, tx, ticket)
}

// CheckMigrationSourceOwner guards a pre-commit source reauthorization with
// the current machine, binding, execution, operation lock and original owner.
func (s *Store) CheckMigrationSourceOwner(ctx context.Context, ticket rt.MigrationTicket, power PowerState) error {
	source := ticket.Source
	var matches bool
	err := s.reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machines m
		JOIN runtime_bindings b ON b.id=m.current_binding_id AND b.machine_id=m.id AND b.status='current'
		JOIN operation_locks l ON l.machine_id=m.id
		JOIN machine_migrations mm ON mm.operation_id=l.operation_id AND mm.machine_id=m.id
		WHERE m.id=? AND m.deleted_at IS NULL AND m.worker_id=? AND m.binding_generation=?
		AND COALESCE(m.migration_owner_epoch,m.binding_generation)=? AND b.id=? AND b.worker_id=m.worker_id
		AND b.generation=m.binding_generation AND b.runtime_instance_id=? AND b.runtime_bundle_id=?
		AND b.runtime_instance_object_id=? AND COALESCE(b.incarnation_id,'')=? AND b.execution_epoch=? AND b.power_state=?
		AND l.operation_id=? AND l.expected_generation=b.generation AND mm.decision='pending' AND mm.phase='aborting')`,
		ticket.MachineID, source.WorkerID, source.Generation, source.OwnerEpoch, source.BindingID,
		source.RuntimeInstanceID, source.BundleID, source.Execution.InstanceID, source.BindingIncarnationID,
		source.Execution.ExecutionEpoch, power, ticket.ID).Scan(&matches)
	if err == nil && !matches {
		return ErrStaleObservation
	}
	return err
}

func migrationRequiredOne(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrStaleObservation
	}
	return nil
}

func checkMigrationOperator(ctx context.Context, tx *sql.Tx, op Operation, m MachineMigration, version int64) error {
	if op.Kind != rt.MigrateMachine || op.Terminal() || op.Version != version || op.ID != m.Ticket.ID ||
		op.MachineID != m.Ticket.MachineID || op.BindingID != m.Ticket.Source.BindingID || op.WorkerID != m.Ticket.Source.WorkerID {
		return ErrOperationState
	}
	ctl, err := readControl(ctx, tx)
	if err != nil {
		return err
	}
	if ctl.Maintenance {
		return ErrMaintenance
	}
	if ctl.ControlEpoch != op.ControlEpoch {
		return ErrControlEpoch
	}
	_, err = verifyOperationLocks(ctx, tx, op)
	return err
}

func writeMigrationOperation(ctx context.Context, tx *sql.Tx, op Operation, m MachineMigration, state, effect string, fault json.RawMessage) (Operation, error) {
	op.State, op.Stage, op.Effect, op.Error = state, m.Phase, effect, fault
	op.UpdatedAt = time.Now().UTC()
	if op.Terminal() || m.Evidence.ActivatedAt > 0 {
		op.Result, _ = json.Marshal(m.Status(op))
	}
	op.Dispatch, _ = json.Marshal(map[string]string{"migration_id": m.Ticket.ID, "ticket_digest": m.Ticket.Digest(), "stage": m.Phase})
	if err := migrationRequiredOne(tx.ExecContext(ctx, `UPDATE operations SET state=?,stage=?,effect=?,
		updated_at=?,version=version+1,result_json=?,error_json=?,dispatch_json=? WHERE id=? AND version=?`,
		op.State, op.Stage, op.Effect, op.UpdatedAt.UnixMilli(), rawValue(op.Result), rawValue(op.Error), rawValue(op.Dispatch), op.ID, op.Version)); err != nil {
		return Operation{}, err
	}
	op.Version++
	if op.Terminal() {
		if err := migrationRequiredOne(tx.ExecContext(ctx, `DELETE FROM operation_locks WHERE machine_id=? AND operation_id=?`, op.MachineID, op.ID)); err != nil {
			return Operation{}, err
		}
		if err := appendMachineEvent(ctx, tx, op.MachineID, op.ID, false); err != nil {
			return Operation{}, err
		}
	}
	return op, appendOperationEvent(ctx, tx, op)
}

// UpdateMachineMigration persists each outgoing step, its receipt, or an
// explicit recovery state. The Operation version serializes RPC replies
// against cancellation and operator reconciliation.
func (s *Store) UpdateMachineMigration(ctx context.Context, op Operation, phase string, evidence MigrationEvidence, state string, fault json.RawMessage) (Operation, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return Operation{}, err
	}
	defer tx.Rollback()
	current, m, err := checkMachineMigration(ctx, tx, op.ID, op.Version)
	if err != nil {
		return Operation{}, err
	}
	if current.State == RecoveryRequired || !oneOf(state, Observing, RecoveryRequired, Succeeded, Failed, Cancelled) ||
		(current.State == Queued && state != Observing) ||
		m.Evidence.SourceMayBeHeld && !evidence.SourceMayBeHeld ||
		m.Evidence.TargetMayExist && !evidence.TargetMayExist || m.Evidence.SourcePower != evidence.SourcePower || (state == Succeeded && (m.Decision != "target" || phase != MigrationCompleted)) ||
		(oneOf(state, Failed, Cancelled) && (m.Decision == "target" || phase != MigrationAborted)) ||
		(state == Cancelled && !m.CancelRequested) {
		return Operation{}, ErrOperationState
	}
	if phase == MigrationCleanupPending || phase == MigrationCompleted {
		activation := rt.MigrationStepRequest{Ticket: m.Ticket, Step: rt.MigrationActivateTarget}
		targetFinalized := rt.MigrationStepRequest{Ticket: m.Ticket, Step: rt.MigrationFinalizeTarget}
		sourceFinalized := rt.MigrationStepRequest{Ticket: m.Ticket, Step: rt.MigrationFinalizeSource}
		if m.Decision != "target" || !activation.Matches(evidence.Receipts[activation.Step]) ||
			!targetFinalized.Matches(evidence.Receipts[targetFinalized.Step]) ||
			phase == MigrationCleanupPending && (!oneOf(m.Phase, rt.MigrationFinalizeTarget, MigrationCleanupPending) ||
				state != Observing || evidence.Milestones.CleanupPending == 0) ||
			phase == MigrationCompleted && (m.Phase != MigrationCleanupPending ||
				!sourceFinalized.Matches(evidence.Receipts[sourceFinalized.Step]) ||
				evidence.Milestones.SourceFinalized == 0 || evidence.Milestones.BackupReleased == 0 ||
				evidence.Milestones.Completed == 0) {
			return Operation{}, ErrOperationState
		}
	}
	m.Phase, m.Evidence = phase, evidence
	stopped := evidence.Receipts[rt.MigrationResumeSource].StoppedSource()
	if phase == MigrationAborted {
		abort := rt.MigrationStepRequest{Ticket: m.Ticket, Step: rt.MigrationAbortTarget}
		resume := rt.MigrationStepRequest{Ticket: m.Ticket, Step: rt.MigrationResumeSource}
		if !oneOf(state, Failed, Cancelled) ||
			(m.Evidence.SourceMayBeHeld || m.Evidence.TargetMayExist) && !abort.Matches(evidence.Receipts[rt.MigrationAbortTarget]) ||
			m.Evidence.SourceMayBeHeld && !resume.Matches(evidence.Receipts[rt.MigrationResumeSource]) {
			return Operation{}, ErrOperationState
		}
		if stopped != nil {
			if state != Failed || m.Ticket.Mode != rt.MigrationCold || *stopped != m.Ticket.Source.Execution ||
				m.Evidence.SourcePower != PowerRunning || !m.Evidence.SourceMayBeHeld {
				return Operation{}, ErrStaleObservation
			}
			if err := projectMigrationSourceExit(ctx, tx, m); err != nil {
				return Operation{}, err
			}
		}
		m.Decision = "source"
	}
	if err := writeMachineMigration(ctx, tx, m); err != nil {
		return Operation{}, err
	}
	effect := EffectNone
	if phase == MigrationAborted && stopped != nil {
		effect = EffectPartial
	}
	if m.Decision == "target" {
		effect = EffectApplied
	}
	if state == RecoveryRequired {
		effect = EffectUnknown
	}
	updated, err := writeMigrationOperation(ctx, tx, current, m, state, effect, fault)
	if err != nil {
		return Operation{}, err
	}
	return updated, s.commitOperation(tx, updated.Terminal())
}

func projectMigrationSourceExit(ctx context.Context, tx *sql.Tx, m MachineMigration) error {
	ticket := m.Ticket
	source := ticket.Source
	machine, err := readMachine(ctx, tx, ticket.MachineID)
	if err != nil {
		return err
	}
	binding := machine.CurrentBinding
	if binding == nil || binding.ID != source.BindingID || binding.Generation != source.Generation ||
		binding.WorkerID != source.WorkerID || binding.RuntimeInstanceID != source.RuntimeInstanceID ||
		binding.RuntimeBundleID != source.BundleID || binding.ExecutionRef() != source.Execution ||
		binding.PowerState != PowerRunning {
		return ErrStaleObservation
	}
	if err := migrationRequiredOne(tx.ExecContext(ctx, `UPDATE machines SET desired_power='stopped'
		WHERE id=? AND deleted_at IS NULL AND worker_id=? AND current_binding_id=? AND binding_generation=?
		AND COALESCE(migration_owner_epoch,binding_generation)=?`,
		ticket.MachineID, source.WorkerID, source.BindingID, source.Generation, source.OwnerEpoch)); err != nil {
		return err
	}
	execution := binding.ExecutionRef()
	if _, err := persistObservation(ctx, tx, *binding, Observation{
		ExpectedExecutionEpoch: &execution.ExecutionEpoch, ObservedState: "stopped", NativeState: "exited",
		Ports: json.RawMessage("[]"), GuestManagementStatus: "unknown",
		Native: &NativeObservation{Execution: execution, PowerState: PowerStopped, VerifiedStop: true},
	}); err != nil {
		return err
	}
	return ClearStoppedExecutionActivity(ctx, tx, *binding, "execution_stopped_after_worker_fence", "cold migration source exited")
}

func checkMachineMigration(ctx context.Context, tx *sql.Tx, id string, version int64) (Operation, MachineMigration, error) {
	op, err := readOperation(ctx, tx, id)
	if err != nil {
		return Operation{}, MachineMigration{}, err
	}
	m, err := readMachineMigration(ctx, tx, id)
	if err != nil {
		return Operation{}, MachineMigration{}, err
	}
	return op, m, checkMigrationOperator(ctx, tx, op, m, version)
}

func writeMachineMigration(ctx context.Context, tx *sql.Tx, m MachineMigration) error {
	evidence, err := json.Marshal(m.Evidence)
	if err != nil {
		return err
	}
	return migrationRequiredOne(tx.ExecContext(ctx, `UPDATE machine_migrations SET phase=?,decision=?,cancel_requested=?,evidence_json=? WHERE operation_id=?`,
		m.Phase, m.Decision, m.CancelRequested, string(evidence), m.Ticket.ID))
}

func (s *Store) RequestMigrationActionTx(ctx context.Context, tx *sql.Tx, id string, version int64, action string, suppliedVersion int64) (Operation, error) {
	if suppliedVersion > 0 && suppliedVersion != version {
		return Operation{}, ErrRevision
	}
	op, m, err := checkMachineMigration(ctx, tx, id, version)
	if err != nil {
		return Operation{}, err
	}
	switch action {
	case "cancel":
		if m.Decision != "pending" {
			return Operation{}, fmt.Errorf("%w: the migration owner decision is already committed", ErrOperationState)
		}
		m.CancelRequested = true
	case "retry", "reconcile":
		if op.State != RecoveryRequired {
			return Operation{}, ErrOperationState
		}
	default:
		return Operation{}, ErrInvalid
	}
	if err := writeMachineMigration(ctx, tx, m); err != nil {
		return Operation{}, err
	}
	effect := EffectNone
	if m.Decision == "target" {
		effect = EffectApplied
	}
	return writeMigrationOperation(ctx, tx, op, m, Observing, effect, nil)
}

func migrationReceiptsValid(m MachineMigration) bool {
	if !m.Evidence.SourceMayBeHeld || !m.Evidence.TargetMayExist {
		return false
	}
	for _, stage := range []string{rt.MigrationHoldSource, rt.MigrationPrepareTarget, rt.MigrationFenceSource} {
		call := rt.MigrationStepRequest{Ticket: m.Ticket, Step: stage}
		if !call.Matches(m.Evidence.Receipts[stage]) {
			return false
		}
	}
	hold := m.Evidence.Receipts[rt.MigrationHoldSource]
	ready := m.Evidence.Receipts[rt.MigrationPrepareTarget]
	return hold.ManifestDigest != "" && hold.ManifestDigest == ready.ManifestDigest &&
		hold.CaptureID == ready.CaptureID && (m.Ticket.Mode != rt.MigrationLive || hold.CaptureID != "")
}

func checkMigrationRouteFence(ctx context.Context, tx *sql.Tx, migration MachineMigration) error {
	if migration.Evidence.Network == nil {
		return nil
	}
	var network struct {
		Ready struct {
			Transfer json.RawMessage `json:"transfer"`
		} `json:"ready"`
		Prepared struct {
			Transfer  json.RawMessage `json:"transfer"`
			State     string          `json:"state"`
			Published bool            `json:"published"`
		} `json:"prepared"`
		OverlayFence json.RawMessage `json:"overlay_fence"`
		Withdrawn    bool            `json:"withdrawn"`
	}
	if err := json.Unmarshal(migration.Evidence.Network, &network); err != nil {
		return err
	}
	if network.Prepared.State != "prepared" || network.Prepared.Published ||
		string(network.Prepared.Transfer) != string(network.Ready.Transfer) {
		return ErrStaleObservation
	}
	var transfer struct {
		Mode        string `json:"network_mode"`
		MigrationID string `json:"migration_id"`
		MachineID   string `json:"machine_id"`
	}
	if err := json.Unmarshal(network.Ready.Transfer, &transfer); err != nil {
		return err
	}
	if transfer.MigrationID != migration.Ticket.ID || transfer.MachineID != migration.Ticket.MachineID {
		return ErrStaleObservation
	}
	if transfer.Mode == rt.FixedInternalNetwork {
		return nil
	}
	if transfer.Mode != rt.NativeNetwork || !network.Withdrawn || len(network.OverlayFence) == 0 {
		return ErrStaleObservation
	}
	var matches bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM managed_route_overlay_withdrawals
		WHERE migration_id=? AND machine_id=? AND phase='withdrawn' AND transfer_json=? AND source_fence_json=?)`,
		migration.Ticket.ID, migration.Ticket.MachineID, string(network.Ready.Transfer), string(network.OverlayFence)).Scan(&matches)
	if err == nil && !matches {
		return ErrStaleObservation
	}
	return err
}

// CommitMachineMigration is the only cross-Worker owner change. The journal
// decision, operation lock generation, and exact source/target bindings
// commit together before the Worker can accept an activation decision.
func (s *Store) CommitMachineMigration(ctx context.Context, op Operation) (Operation, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return Operation{}, err
	}
	defer tx.Rollback()
	current, m, err := checkMachineMigration(ctx, tx, op.ID, op.Version)
	if err != nil {
		return Operation{}, err
	}
	if current.State != Observing || m.Decision != "pending" || m.CancelRequested || m.Phase != MigrationSourceFenced ||
		!migrationReceiptsValid(m) {
		return Operation{}, ErrOperationState
	}
	if revision := m.Evidence.BootRevision; revision != nil {
		var current rt.EnvironmentRevision
		err := tx.QueryRowContext(ctx, `SELECT e.revision, COALESCE(NULLIF(json_extract(m.spec_json,'$.environment.revision'),0),1)
			FROM environment_catalog e JOIN machines m ON m.id=? WHERE e.singleton=1`, m.Ticket.MachineID).
			Scan(&current.Catalog, &current.Machine)
		if err != nil {
			return Operation{}, err
		}
		if current != *revision {
			return Operation{}, &rt.Error{Code: "BOOT_ENVIRONMENT_MIGRATION_CHANGED",
				Message: "The boot environment changed before the owner decision", Cause: ErrConflict}
		}
	}
	if err := checkMigrationRouteFence(ctx, tx, m); err != nil {
		return Operation{}, err
	}
	source, target := m.Ticket.Source, m.Ticket.Target
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workers w JOIN runtime_instances r ON r.worker_id=w.id
		WHERE w.id=? AND w.desired_mode='active' AND r.id=? AND r.local_instance_id=? AND r.runtime_bundle_id=? AND r.status='registered')`,
		target.WorkerID, target.RuntimeInstanceID, target.LocalInstanceID, target.BundleID).Scan(&active); err != nil {
		return Operation{}, err
	}
	if !active {
		return Operation{}, fmt.Errorf("%w: target Worker route no longer admits placement", ErrConflict)
	}

	// The owner trigger permits a candidate only while this exact decision is
	// owned by the lock. The activating phase is published with that decision.
	m.Decision, m.Phase = "target", MigrationActivating
	m.Evidence.Milestones.OwnerCommitted = time.Now().UnixMilli()
	if err := writeMachineMigration(ctx, tx, m); err != nil {
		return Operation{}, err
	}
	namespace, err := NewID("ns_")
	if err != nil {
		return Operation{}, err
	}
	if err := migrationRequiredOne(tx.ExecContext(ctx, `INSERT INTO runtime_bindings
		(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,worker_id,runtime_instance_id,runtime_bundle_id,
		runtime_instance_object_id,incarnation_id,execution_epoch,power_state,observed_state,availability)
		SELECT ?,?,?,?,'candidate',?,b.spec_hash,?,?,?,?,?,?,'unknown','unknown','blocked'
		FROM runtime_bindings b WHERE b.id=? AND b.machine_id=? AND b.generation=? AND b.status='current' AND b.worker_id=?
		AND b.runtime_instance_id=? AND b.runtime_bundle_id=? AND b.runtime_instance_object_id=? AND COALESCE(b.incarnation_id,'')=?
		AND b.execution_epoch=? AND b.power_state=?`,
		target.BindingID, m.Ticket.MachineID, target.Generation, target.RuntimeName, namespace, target.WorkerID,
		target.RuntimeInstanceID, target.BundleID, target.Execution.InstanceID, target.Execution.IncarnationID, target.Execution.ExecutionEpoch,
		source.BindingID, m.Ticket.MachineID, source.Generation, source.WorkerID, source.RuntimeInstanceID, source.BundleID,
		source.Execution.InstanceID, source.BindingIncarnationID, source.Execution.ExecutionEpoch, m.Evidence.SourcePower)); err != nil {
		return Operation{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO runtime_bundle_refs(bundle_id,owner_kind,owner_id) VALUES(?,'binding',?)`,
		target.BundleID, target.BindingID); err != nil {
		return Operation{}, err
	}
	if err := migrationRequiredOne(tx.ExecContext(ctx, `UPDATE runtime_bindings SET status='retired' WHERE id=? AND status='current'`,
		source.BindingID)); err != nil {
		return Operation{}, err
	}
	if err := migrationRequiredOne(tx.ExecContext(ctx, `UPDATE runtime_bindings SET status='current' WHERE id=? AND status='candidate'`,
		target.BindingID)); err != nil {
		return Operation{}, err
	}
	if err := migrationRequiredOne(tx.ExecContext(ctx, `UPDATE machines SET worker_id=?,current_binding_id=?,binding_generation=?,
		migration_owner_epoch=?,desired_power='running',revision=revision+1
		WHERE id=? AND worker_id=? AND current_binding_id=? AND binding_generation=? AND deleted_at IS NULL
		AND COALESCE(migration_owner_epoch,binding_generation)=?`,
		target.WorkerID, target.BindingID, target.Generation, target.OwnerEpoch,
		m.Ticket.MachineID, source.WorkerID, source.BindingID, source.Generation, source.OwnerEpoch)); err != nil {
		return Operation{}, err
	}
	if err := migrationRequiredOne(tx.ExecContext(ctx, `UPDATE operation_locks SET expected_generation=? WHERE machine_id=?
		AND operation_id=? AND expected_generation=?`, target.Generation, m.Ticket.MachineID, m.Ticket.ID, source.Generation)); err != nil {
		return Operation{}, err
	}
	if err := commitMigrationVolumes(ctx, tx, m); err != nil {
		return Operation{}, err
	}
	// Historical Guest credentials remain available as operation evidence.
	// Moving current_binding_id immediately removes their dispatch authority.
	if err := appendMachineEvent(ctx, tx, op.MachineID, op.ID, false); err != nil {
		return Operation{}, err
	}
	updated, err := writeMigrationOperation(ctx, tx, current, m, Observing, EffectApplied, nil)
	if err != nil {
		return Operation{}, err
	}
	return updated, s.commitOperation(tx, updated.Terminal())
}

func (s *Store) RecordMigrationActivation(ctx context.Context, op Operation, phase string, evidence MigrationEvidence) (Operation, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return Operation{}, err
	}
	defer tx.Rollback()
	current, m, err := checkMachineMigration(ctx, tx, op.ID, op.Version)
	if err != nil {
		return Operation{}, err
	}
	target := m.Ticket.Target
	call := rt.MigrationStepRequest{Ticket: m.Ticket, Step: rt.MigrationActivateTarget}
	if current.State != Observing || m.Decision != "target" || m.Phase != MigrationActivating ||
		!call.Matches(evidence.Receipts[rt.MigrationActivateTarget]) {
		return Operation{}, ErrOperationState
	}
	if attempt := m.Evidence.BootEnvironment; attempt != nil {
		if evidence.BootApplied == nil || evidence.BootApplied.Revision != attempt.Revision ||
			evidence.BootApplied.Execution != target.Execution {
			return Operation{}, ErrStaleObservation
		}
	}
	if err := activateMigrationVolumes(ctx, tx, m, evidence.Receipts[rt.MigrationActivateTarget]); err != nil {
		return Operation{}, err
	}
	now := time.Now().UnixMilli()
	if err := migrationRequiredOne(tx.ExecContext(ctx, `UPDATE runtime_bindings SET power_state='running',
		observed_state='running',native_state='running',availability='ready',observed_at=? WHERE id=? AND status='current'
		AND generation=? AND worker_id=? AND runtime_instance_object_id=? AND incarnation_id=? AND execution_epoch=?`,
		now, target.BindingID, target.Generation, target.WorkerID, target.Execution.InstanceID,
		target.Execution.IncarnationID, target.Execution.ExecutionEpoch)); err != nil {
		return Operation{}, err
	}
	m.Phase, m.Evidence = phase, evidence
	if err := writeMachineMigration(ctx, tx, m); err != nil {
		return Operation{}, err
	}
	if err := appendMachineEvent(ctx, tx, op.MachineID, op.ID, false); err != nil {
		return Operation{}, err
	}
	updated, err := writeMigrationOperation(ctx, tx, current, m, Observing, EffectApplied, nil)
	if err != nil {
		return Operation{}, err
	}
	return updated, s.commitOperation(tx, updated.Terminal())
}

func checkMigrationAccess(ctx context.Context, db queryer, machine, binding string) error {
	var active string
	err := db.QueryRowContext(ctx, `SELECT o.id FROM operation_locks l JOIN operations o ON o.id=l.operation_id
		LEFT JOIN machine_migrations j ON j.operation_id=o.id JOIN machines m ON m.id=l.machine_id
		WHERE l.machine_id=? AND o.kind=?
			AND NOT COALESCE((j.phase=? AND j.decision='target' AND m.current_binding_id IS j.target_binding_id AND m.worker_id=j.target_worker_id
				AND m.binding_generation=j.target_generation AND m.migration_owner_epoch IS j.target_owner_epoch
				AND (?='' OR j.target_binding_id=?)), 0)`,
		machine, rt.MigrateMachine, MigrationCleanupPending, binding, binding).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return &ActiveOperationError{MachineID: machine, OperationID: active}
}

// CheckMigrationAccess holds new gateway wakes until the exact committed
// target is usable. The lifecycle lock remains until retired-source cleanup.
func (s *Store) CheckMigrationAccess(ctx context.Context, machine string) error {
	return checkMigrationAccess(ctx, s.reader, machine, "")
}

func (s *Store) CheckMigrationBindingAccess(ctx context.Context, binding Binding) error {
	return checkMigrationAccess(ctx, s.reader, binding.MachineID, binding.ID)
}

func (s *Store) RegisterConnectionActivity(ctx context.Context, binding Binding, id, principal, execution, session string) error {
	_, err := s.AdmitConnectionActivity(ctx, binding, id, principal, execution, session, "", 0)
	return err
}

func (s *Store) AdmitConnectionActivity(ctx context.Context, binding Binding, id, principal, execution, session string, wakeKind string, epoch int64) (bool, error) {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := checkMigrationAccess(ctx, tx, binding.MachineID, binding.ID); err != nil {
		return false, err
	}
	machine, err := readMachine(ctx, tx, binding.MachineID)
	if err != nil {
		return false, err
	}
	current := machine.CurrentBinding
	if machine.DeletedAt != nil || current == nil || current.ID != binding.ID ||
		current.ExecutionRef() != binding.ExecutionRef() || current.Generation != binding.Generation ||
		current.LastCaptureID != binding.LastCaptureID || current.PowerState != binding.PowerState ||
		wakeKind != "" && current.ExecutionEpoch != epoch {
		return false, ErrGeneration
	}
	if err := migrationRequiredOne(tx.ExecContext(ctx, `INSERT INTO connection_activity(id,binding_id,principal,execution_json,owner_session)
		VALUES(?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET execution_json=excluded.execution_json
		WHERE connection_activity.closing=0 AND connection_activity.binding_id=excluded.binding_id
		  AND connection_activity.principal=excluded.principal AND connection_activity.owner_session=excluded.owner_session`,
		id, binding.ID, principal, execution, session)); err != nil {
		return false, err
	}
	var held bool
	if wakeKind != "" {
		held, err = beginAccessWake(ctx, tx, id, machine, binding, epoch, wakeKind)
		if err != nil {
			return false, err
		}
	}
	return held, tx.Commit()
}
