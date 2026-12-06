package registry

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
)

func ensureJSON(raw json.RawMessage, fallback string) (string, error) {
	if len(raw) == 0 {
		return fallback, nil
	}
	if !json.Valid(raw) {
		return "", fmt.Errorf("%w: invalid JSON", ErrInvalid)
	}
	return string(raw), nil
}

func uniqueConflict(err error) error {
	var sqliteErr sqlite3.Error
	if errors.As(err, &sqliteErr) &&
		(sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique || sqliteErr.ExtendedCode == sqlite3.ErrConstraintPrimaryKey) {
		return ErrConflict
	}
	return err
}

func rawValue(raw json.RawMessage) any {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	return string(raw)
}

func (s *Store) EnsureTemplate(ctx context.Context, t Template) error {
	if t.ID == "" || t.Name == "" || t.Version < 1 || t.ImageDigest == "" {
		return fmt.Errorf("%w: template id, name, version and image digest are required", ErrInvalid)
	}
	spec, err := ensureJSON(t.Spec, "{}")
	if err != nil {
		return err
	}
	capabilities, err := ensureJSON(t.Capabilities, "{}")
	if err != nil {
		return err
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO templates
			(id, name, version, image_digest, guest_release, spec_json, capabilities_json, verified_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`, t.ID, t.Name, t.Version, t.ImageDigest,
			nullable(t.GuestRelease), spec, capabilities, timeValue(t.VerifiedAt)); err != nil {
			return uniqueConflict(err)
		}
		existing, err := readTemplate(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		if existing.Name != t.Name || existing.Version != t.Version || existing.ImageDigest != t.ImageDigest ||
			existing.GuestRelease != t.GuestRelease || !sameJSON(existing.Spec, []byte(spec)) ||
			!sameJSON(existing.Capabilities, []byte(capabilities)) {
			return fmt.Errorf("%w: template %s differs from its immutable definition", ErrConflict, t.ID)
		}
		return nil
	})
}

const templateColumns = `id, name, version, image_digest, COALESCE(guest_release, ''), spec_json, capabilities_json, verified_at`

func scanTemplate(row scanner) (Template, error) {
	var t Template
	var spec, capabilities string
	var verified sql.NullInt64
	err := row.Scan(&t.ID, &t.Name, &t.Version, &t.ImageDigest, &t.GuestRelease,
		&spec, &capabilities, &verified, &t.RootDiskBytes)
	t.Spec = json.RawMessage(spec)
	t.Capabilities = json.RawMessage(capabilities)
	t.VerifiedAt = timePtr(verified)
	return t, notFound(err)
}

func readTemplate(ctx context.Context, q queryer, id string) (Template, error) {
	return scanTemplate(q.QueryRowContext(ctx, "SELECT "+templateColumns+", COALESCE(root_disk_bytes,0) FROM templates WHERE id = ?", id))
}

func (s *Store) GetTemplate(ctx context.Context, id string) (Template, error) {
	return readTemplate(ctx, s.reader, id)
}

func (s *Store) ListTemplates(ctx context.Context) ([]Template, error) {
	// A verified import of the same raw image has the same length on every Worker.
	return queryRows(ctx, s.reader, "SELECT "+templateColumns+`, COALESCE(root_disk_bytes, imported.capacity, 0)
		FROM available_templates LEFT JOIN (
			SELECT content_digest, MIN(capacity_bytes) AS capacity FROM artifact_placements
			GROUP BY content_digest HAVING MIN(capacity_bytes) = MAX(capacity_bytes)
		) imported ON content_digest = image_digest AND json_extract(spec_json,'$.boot_mode') = 'system'
		ORDER BY name, version`, scanTemplate)
}

const machineColumns = `m.id, COALESCE(own.organization_id,''), COALESCE(own.owner_principal_id,''), COALESCE(own.visibility,''), m.name, m.template_id, m.revision, m.binding_generation,
	m.desired_power, m.spec_json, m.idle_policy_json, m.keep_running, m.last_user_activity_at,
	m.deleted_at, COALESCE(m.current_binding_id, ''), COALESCE(l.operation_id, ''), m.worker_id, (SELECT COALESCE(MAX(seq),0) FROM events WHERE machine_id=m.id)`

func scanMachine(row scanner) (Machine, string, error) {
	var m Machine
	var bindingID, spec, idle string
	var lastActivity, deleted sql.NullInt64
	err := row.Scan(&m.ID, &m.OrganizationID, &m.OwnerPrincipalID, &m.Visibility, &m.Name, &m.TemplateID, &m.Revision, &m.BindingGeneration,
		&m.DesiredPower, &spec, &idle, &m.KeepRunning, &lastActivity, &deleted, &bindingID, &m.ActiveOperationID, &m.WorkerID, &m.ReadinessRevision)
	m.Spec = json.RawMessage(spec)
	m.IdlePolicy = json.RawMessage(idle)
	m.LastUserActivityAt = timePtr(lastActivity)
	m.DeletedAt = timePtr(deleted)
	m.ObservedState = "unknown"
	m.Availability = "not_ready"
	if m.DeletedAt != nil {
		m.ObservedState = "deleted"
	}
	return m, bindingID, notFound(err)
}

func attachBinding(m *Machine, b Binding) {
	m.CurrentBinding = &b
	if m.DeletedAt == nil {
		m.ObservedState = b.ObservedState
		m.Availability = b.Availability
		m.ObservedAt = b.ObservedAt
	}
}

func readMachine(ctx context.Context, q queryer, id string) (Machine, error) {
	m, bindingID, err := scanMachine(q.QueryRowContext(ctx, "SELECT "+machineColumns+`
		FROM machines m LEFT JOIN operation_locks l ON l.machine_id = m.id
		LEFT JOIN machine_ownership own ON own.machine_id=m.id WHERE m.id = ?`, id))
	if err != nil || bindingID == "" {
		return m, err
	}
	b, err := readBinding(ctx, q, bindingID)
	if err != nil {
		return Machine{}, err
	}
	attachBinding(&m, b)
	return m, nil
}

// GetMachine returns tombstone records as well as active machines.
func (s *Store) GetMachine(ctx context.Context, id string) (m Machine, err error) {
	err = s.withReadTx(ctx, func(tx *sql.Tx) error {
		m, err = readMachine(ctx, tx, id)
		return err
	})
	return m, err
}

type MachineIdentity struct {
	ID   string `json:"machine_id"`
	Name string `json:"name"`
}

// MachineIdentitiesForRef finds exact name and ID matches without observing any runtime.
func (s *Store) MachineIdentitiesForRef(ctx context.Context, ref string) ([]MachineIdentity, error) {
	return queryRows(ctx, s.reader, `SELECT id, name FROM machines WHERE (name=? OR id=?) AND deleted_at IS NULL ORDER BY id`, func(row scanner) (MachineIdentity, error) {
		var m MachineIdentity
		err := row.Scan(&m.ID, &m.Name)
		return m, err
	}, ref, ref)
}

func (s *Store) ListMachines(ctx context.Context) ([]Machine, error) {
	return s.listMachines(ctx, false, "", "")
}

func (s *Store) ListOrganizationMachines(ctx context.Context, organization, visibleTo string) ([]Machine, error) {
	return s.listMachines(ctx, true, organization, visibleTo)
}

func (s *Store) listMachines(ctx context.Context, scoped bool, organization, visibleTo string) ([]Machine, error) {
	machines := []Machine{}
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		byBinding := make(map[string]int)
		rows, err := tx.QueryContext(ctx, "SELECT "+machineColumns+`
			FROM machines m LEFT JOIN operation_locks l ON l.machine_id = m.id
			LEFT JOIN machine_ownership own ON own.machine_id=m.id
			WHERE m.deleted_at IS NULL AND (NOT ? OR (own.organization_id=? AND (own.visibility='shared' OR own.owner_principal_id=?)
				AND (?='' OR EXISTS(SELECT 1 FROM organization_members member
					WHERE member.organization_id=own.organization_id AND member.principal_id=?))))
			ORDER BY m.name, m.id`, scoped, organization, visibleTo, visibleTo, visibleTo)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			m, bindingID, err := scanMachine(rows)
			if err != nil {
				return err
			}
			if bindingID != "" {
				byBinding[bindingID] = len(machines)
			}
			machines = append(machines, m)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		bindings, err := readBindings(ctx, tx, "WHERE status = 'current'")
		if err != nil {
			return err
		}
		for _, b := range bindings {
			if i, ok := byBinding[b.ID]; ok {
				attachBinding(&machines[i], b)
			}
		}
		return nil
	})
	return machines, err
}

const bindingColumns = `id, machine_id, generation, runtime_name, status, task_namespace, spec_hash,
	observed_state, native_state, availability, COALESCE(runtime_identity_json, ''), observed_at,
	COALESCE(runtime_pause_id, ''), COALESCE(pause_status, ''), ports_json, guest_management_status,
	guest_management_evidence_json, COALESCE(state_reason_json, ''),
	COALESCE(runtime_instance_id,''), COALESCE(runtime_bundle_id,''), COALESCE(runtime_instance_object_id,''),
	COALESCE(incarnation_id,''), COALESCE(execution_epoch,0), power_state, health_json,
	COALESCE(capability_profile_id,''), COALESCE(last_capture_id,''), worker_id,
	COALESCE((SELECT i.local_instance_id FROM runtime_instances i WHERE i.id=runtime_bindings.runtime_instance_id),'')`

func scanBinding(row scanner) (Binding, error) {
	var b Binding
	var identity, ports, guestEvidence, reason, health string
	var observed sql.NullInt64
	err := row.Scan(&b.ID, &b.MachineID, &b.Generation, &b.RuntimeName, &b.Status, &b.TaskNamespace,
		&b.SpecHash, &b.ObservedState, &b.NativeState, &b.Availability, &identity, &observed, &b.RuntimePauseID,
		&b.PauseStatus, &ports, &b.GuestManagementStatus, &guestEvidence, &reason,
		&b.RuntimeInstanceID, &b.RuntimeBundleID, &b.RuntimeInstanceObjectID, &b.IncarnationID,
		&b.ExecutionEpoch, &b.PowerState, &health, &b.CapabilityProfileID, &b.LastCaptureID, &b.WorkerID, &b.LocalInstanceID)
	b.Health = json.RawMessage(health)
	b.RuntimeIdentity = json.RawMessage(identity)
	b.ObservedAt = timePtr(observed)
	b.Ports = json.RawMessage(ports)
	b.GuestManagementEvidence = json.RawMessage(guestEvidence)
	b.StateReason = json.RawMessage(reason)
	return b, notFound(err)
}

func readBinding(ctx context.Context, q queryer, id string) (Binding, error) {
	return scanBinding(q.QueryRowContext(ctx, "SELECT "+bindingColumns+" FROM runtime_bindings WHERE id = ?", id))
}

func readBindings(ctx context.Context, q queryer, clause string, args ...any) ([]Binding, error) {
	return queryRows(ctx, q, "SELECT "+bindingColumns+" FROM runtime_bindings "+clause+" ORDER BY machine_id, generation", scanBinding, args...)
}

func (s *Store) GetBinding(ctx context.Context, id string) (Binding, error) {
	return readBinding(ctx, s.reader, id)
}

func (s *Store) ForkBindings(ctx context.Context, operationID string) (map[string]Binding, error) {
	bindings, err := readBindings(ctx, s.reader,
		"WHERE id IN (SELECT binding_id FROM operation_children WHERE operation_id=?)", operationID)
	result := make(map[string]Binding, len(bindings))
	for _, binding := range bindings {
		result[binding.ID] = binding
	}
	return result, err
}

func sameJSON(a, b json.RawMessage) bool {
	if bytes.Equal(a, b) {
		return true
	}
	normalizedA, err := canonicalJSON(a)
	if err != nil {
		return false
	}
	normalizedB, err := canonicalJSON(b)
	return err == nil && bytes.Equal(normalizedA, normalizedB)
}

func canonicalJSON(raw json.RawMessage) ([]byte, error) {
	if len(raw) == 0 {
		return []byte("null"), nil
	}
	if !json.Valid(raw) {
		return nil, fmt.Errorf("%w: invalid JSON", ErrInvalid)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func (s *Store) ObserveMachine(ctx context.Context, bindingID string, observation Observation) error {
	return s.ObserveOwnedMachine(ctx, bindingID, "", observation)
}

func (s *Store) ObserveUserActivity(ctx context.Context, latest map[string]int64) error {
	return s.withDBTx(ctx, s.observations, nil, func(tx *sql.Tx) error {
		for machine, at := range latest {
			if _, err := tx.ExecContext(ctx, `UPDATE machines SET last_user_activity_at=?
				WHERE id=? AND deleted_at IS NULL AND COALESCE(last_user_activity_at,0)<?`, at, machine, at); err != nil {
				return err
			}
		}
		return nil
	})
}

// An operation can project its verified wake while it holds the machine lock.
func (s *Store) ObserveOwnedMachine(ctx context.Context, bindingID, operationID string, observation Observation) error {
	writer := s.writer
	native := observation.Native
	if operationID == "" && (native == nil || !native.VerifiedRestore && !native.VerifiedLaunch &&
		!native.VerifiedStop && !native.StoppedAfterRollback && !native.PressureEvicted && native.HibernatedCapture == "") {
		writer = s.observations
	}
	var wakeAuth bool
	err := s.withDBTx(ctx, writer, nil, func(tx *sql.Tx) error {
		binding, err := readBinding(ctx, tx, bindingID)
		if err != nil {
			return err
		}
		m, err := readMachine(ctx, tx, binding.MachineID)
		if err != nil {
			return err
		}
		if m.DeletedAt != nil || m.CurrentBinding == nil || m.CurrentBinding.ID != bindingID || m.ActiveOperationID != operationID {
			return ErrStaleObservation
		}
		changed, err := persistObservation(ctx, tx, binding, observation)
		if err != nil {
			return err
		}
		if native != nil && (native.PressureEvicted || native.ExecutionExitReason != "") {
			reason := native.ExecutionExitReason
			if native.PressureEvicted {
				reason = ReasonOOMPressureEvicted
			}
			if err := retireStoppedExecution(ctx, tx, binding, reason); err != nil {
				return err
			}
			wakeAuth = true
		} else if native != nil && (native.PowerState != binding.PowerState || native.Execution != binding.ExecutionRef()) {
			wakeAuth = true
		}
		if changed {
			return appendMachineEvent(ctx, tx, binding.MachineID, "", false)
		}
		return nil
	})
	if err == nil && wakeAuth {
		s.signal("authorization")
	}
	return err
}

func persistObservation(ctx context.Context, tx *sql.Tx, old Binding, o Observation) (bool, error) {
	for _, field := range []json.RawMessage{o.RuntimeIdentity, o.ExpectedRuntimeIdentity, o.Ports, o.GuestManagementEvidence, o.StateReason} {
		if len(field) > 0 && !json.Valid(field) {
			return false, fmt.Errorf("%w: invalid observation JSON", ErrInvalid)
		}
	}
	if (o.ExpectedExecutionEpoch != nil && *o.ExpectedExecutionEpoch != old.ExecutionEpoch) ||
		(o.ExpectedPowerState != "" && o.ExpectedPowerState != old.PowerState) ||
		(o.ExpectedCaptureID != "" && o.ExpectedCaptureID != old.LastCaptureID) ||
		(len(o.ExpectedRuntimeIdentity) > 0 && !sameJSON(o.ExpectedRuntimeIdentity, old.RuntimeIdentity)) {
		return false, ErrStaleObservation
	}
	observedAt := o.ObservedAt
	if observedAt == nil {
		now := time.Now().UTC()
		observedAt = &now
	}
	if old.ObservedAt != nil && observedAt.UnixMilli() < old.ObservedAt.UnixMilli() {
		return false, ErrStaleObservation
	}
	if o.ObservedState == "" {
		o.ObservedState = old.ObservedState
		o.NativeState = old.NativeState
		o.RuntimeIdentity = old.RuntimeIdentity
		o.StateReason = old.StateReason
	}
	if o.Availability == "" {
		o.Availability = old.Availability
	}
	if o.RuntimePauseID == "" {
		o.RuntimePauseID = old.RuntimePauseID
	}
	if o.PauseStatus == "" {
		o.PauseStatus = old.PauseStatus
	}
	if len(o.Ports) == 0 {
		o.Ports = old.Ports
	}
	if o.GuestManagementStatus == "" {
		o.GuestManagementStatus = old.GuestManagementStatus
		o.GuestManagementEvidence = old.GuestManagementEvidence
		if !sameJSON(o.RuntimeIdentity, old.RuntimeIdentity) {
			o.GuestManagementStatus = "unknown"
			o.GuestManagementEvidence = json.RawMessage("{}")
		}
	}
	if len(o.GuestManagementEvidence) == 0 {
		o.GuestManagementEvidence = json.RawMessage("{}")
	}
	if !oneOf(o.GuestManagementStatus, "unknown", "degraded", "ready") ||
		!oneOf(o.PauseStatus, "", "active", "consumed", "unknown") {
		return false, fmt.Errorf("%w: invalid guest management or pause status", ErrInvalid)
	}

	nativeChanged := false
	health := old.Health
	if o.Native != nil || o.WorkloadError != nil {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(health, &fields); err != nil {
			return false, fmt.Errorf("decode persisted workload health: %w", err)
		}
		if o.Native != nil {
			native := o.Native
			ref := native.Execution
			initialStopped := native.VerifiedLaunch && native.PowerState == PowerStopped &&
				old.ExecutionEpoch == 0 && ref.ExecutionEpoch == 0 && ref.IncarnationID == ""
			nextLaunch := native.VerifiedLaunch && native.PowerState == PowerRunning && old.PowerState != PowerHibernated &&
				ref.ExecutionEpoch == old.ExecutionEpoch+1 && ref.IncarnationID != old.IncarnationID
			nextRestore := native.VerifiedRestore && native.PowerState == PowerRunning &&
				ref.ExecutionEpoch > old.ExecutionEpoch && ref.IncarnationID != old.IncarnationID
			hibernated := native.PowerState == PowerHibernated && native.HibernatedCapture != "" &&
				old.ExecutionEpoch > 0 && old.ExecutionRef() == ref
			stopped := native.VerifiedStop && native.PowerState == PowerStopped &&
				(old.PowerState == PowerRunning || (native.PressureEvicted || native.ExecutionExitReason != "") && old.PowerState == PowerStandby) &&
				old.IncarnationID != "" && old.ExecutionRef() == ref
			rollbackStopped := native.StoppedAfterRollback && native.PowerState == PowerStopped &&
				(old.PowerState == PowerRunning || old.PowerState == PowerStandby) &&
				(ref == old.ExecutionRef() || ref.ExecutionEpoch == old.ExecutionEpoch+1 && ref.IncarnationID != old.IncarnationID)
			if o.ExpectedExecutionEpoch == nil || old.RuntimeBundleID == "" || ref.InstanceID == "" ||
				(old.RuntimeInstanceObjectID != "" && old.RuntimeInstanceObjectID != ref.InstanceID) ||
				(!initialStopped && (ref.IncarnationID == "" || ref.ExecutionEpoch < 1)) ||
				(native.VerifiedLaunch && !initialStopped && !nextLaunch) ||
				(native.VerifiedRestore && !nextRestore) ||
				(native.VerifiedStop && !stopped) ||
				(native.ExecutionExitReason != "" && (!stopped || !oneOf(native.ExecutionExitReason, ReasonHostBootChanged, ReasonNativeExecutionEnded))) ||
				(native.StoppedAfterRollback && !rollbackStopped) ||
				(native.PressureEvicted && !stopped) ||
				(!nextLaunch && !nextRestore && !rollbackStopped && old.ExecutionEpoch > 0 && old.ExecutionRef() != ref) {
				return false, ErrStaleObservation
			}
			stopped = stopped || rollbackStopped
			if !initialStopped && !hibernated && !stopped && native.PowerState != PowerRunning && native.PowerState != PowerStandby {
				return false, fmt.Errorf("%w: invalid native power evidence", ErrInvalid)
			}
			var executionEpoch any
			if ref.ExecutionEpoch > 0 {
				executionEpoch = ref.ExecutionEpoch
			}
			incarnation := nullable(ref.IncarnationID)
			if native.ExecutionExitReason != "" {
				// A used epoch is non-NULL in the registry. Its empty incarnation
				// records a vacant Worker slot after an unrequested exit.
				incarnation = ""
			}
			_, err := tx.ExecContext(ctx, `UPDATE runtime_bindings SET runtime_instance_object_id=?,
				incarnation_id=?, execution_epoch=?, power_state=?, capability_profile_id=? WHERE id=?`,
				ref.InstanceID, incarnation, executionEpoch, native.PowerState, nullable(native.VerifiedStandbyProfile), old.ID)
			if err != nil {
				return false, err
			}
			if policy := native.InitialNetworkPolicy; policy != nil {
				if native.PowerState != PowerRunning || old.ExecutionRef() == ref {
					return false, ErrStaleObservation
				}
				if err := recordInitialMachineNetworkPolicy(ctx, tx, old, *policy); err != nil {
					return false, err
				}
			}
			if hibernated {
				if _, err := tx.ExecContext(ctx, "UPDATE runtime_bindings SET last_capture_id=? WHERE id=?", native.HibernatedCapture, old.ID); err != nil {
					return false, err
				}
			}
			fields["vm"], _ = json.Marshal(native.PowerState)
			fields["guest_management"], _ = json.Marshal(o.GuestManagementStatus)
			if native.NetworkIdentity != "" {
				fields["network_identity"], _ = json.Marshal(native.NetworkIdentity)
			} else if old.ExecutionRef() != ref || old.PowerState != native.PowerState {
				delete(fields, "network_identity")
			}
			if native.RootDiskBytes != nil && *native.RootDiskBytes > 0 {
				fields["root_disk_bytes"], _ = json.Marshal(*native.RootDiskBytes)
			} else if native.RootDiskBytes != nil || old.ExecutionRef() != ref {
				delete(fields, "root_disk_bytes")
			}
			if native.ForkCapabilities != nil {
				fields["native_fork_capabilities"], _ = json.Marshal(native.ForkCapabilities)
			} else if old.ExecutionRef() != ref {
				delete(fields, "native_fork_capabilities")
			}
			if native.ForkStorage != nil && native.ForkStorage.Execution == ref &&
				native.ForkStorage.HostBootID != "" && native.ForkStorage.WritableBytes > 0 {
				fields["native_fork_storage"], _ = json.Marshal(native.ForkStorage)
			} else if native.ForkCapabilities != nil || old.ExecutionRef() != ref || stopped || hibernated {
				delete(fields, "native_fork_storage")
			}
			if native.StopBarrier != nil {
				fields["native_stop_barrier"], _ = json.Marshal(*native.StopBarrier)
			} else if old.ExecutionRef() != ref {
				delete(fields, "native_stop_barrier")
			}
			if stopped {
				delete(fields, "native_fork_capabilities")
				delete(fields, "native_stop_barrier")
				delete(fields, "workload")
				delete(fields, "workload_error")
			}
			nativeChanged = old.ExecutionRef() != ref || old.PowerState != native.PowerState || old.CapabilityProfileID != native.VerifiedStandbyProfile
		}
		if o.WorkloadError != nil {
			if *o.WorkloadError == "" {
				delete(fields, "workload")
				delete(fields, "workload_error")
			} else {
				fields["workload"] = json.RawMessage(`"failed"`)
				detail, err := json.Marshal(map[string]string{"code": WorkloadStartFailed, "message": *o.WorkloadError})
				if err != nil {
					return false, err
				}
				fields["workload_error"] = detail
			}
		}
		var err error
		health, err = json.Marshal(fields)
		if err != nil {
			return false, err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE runtime_bindings SET observed_state = ?, native_state = ?, availability = ?,
		runtime_identity_json = ?, observed_at = ?, runtime_pause_id = ?, pause_status = ?, ports_json = ?,
		guest_management_status = ?, guest_management_evidence_json = ?, state_reason_json = ?, health_json = ?
		WHERE id = ?`, o.ObservedState, o.NativeState, o.Availability, rawValue(o.RuntimeIdentity), observedAt.UnixMilli(),
		nullable(o.RuntimePauseID), nullable(o.PauseStatus), string(o.Ports), o.GuestManagementStatus,
		string(o.GuestManagementEvidence), rawValue(o.StateReason), string(health), old.ID)
	if err != nil {
		return false, err
	}
	renewed := o.FreshFor > 0 && old.ObservedAt != nil && observedAt.Sub(*old.ObservedAt) > o.FreshFor
	changed := renewed || nativeChanged || o.ObservedState != old.ObservedState || o.NativeState != old.NativeState || o.Availability != old.Availability ||
		o.RuntimePauseID != old.RuntimePauseID || o.PauseStatus != old.PauseStatus ||
		o.GuestManagementStatus != old.GuestManagementStatus || !sameJSON(o.RuntimeIdentity, old.RuntimeIdentity) ||
		!sameJSON(o.Ports, old.Ports) || !sameJSON(o.GuestManagementEvidence, old.GuestManagementEvidence) ||
		!sameJSON(o.StateReason, old.StateReason) || !sameJSON(health, old.Health)
	return changed, nil
}

func oneOf(s string, values ...string) bool {
	return slices.Contains(values, s)
}

func validateLabel(label string, limit int) bool {
	return strings.TrimSpace(label) != "" && len(label) <= limit && strings.IndexByte(label, 0) == -1
}
