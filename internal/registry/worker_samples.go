package registry

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"sandbox-platform/internal/placement"
)

type workerSample struct {
	placement.Sample
	oldestAt       time.Time
	queryStartedAt time.Time
	receivedAt     time.Time
}

func readWorkerSample(ctx context.Context, q queryer, id string) (workerSample, error) {
	var out workerSample
	var raw string
	var oldest, started, received int64
	err := q.QueryRowContext(ctx, `SELECT report_json, oldest_sample_at, query_started_at, received_at
		FROM worker_samples WHERE worker_id = ?`, id).Scan(&raw, &oldest, &started, &received)
	if err != nil {
		return out, notFound(err)
	}
	out.oldestAt = time.UnixMilli(oldest)
	out.queryStartedAt = time.Unix(0, started)
	// Treat the observed millisecond as a whole interval when comparing
	// request overlap. Rounding down could quarantine an in-flight reply.
	out.receivedAt = time.UnixMilli(received).Add(time.Millisecond)
	return out, json.Unmarshal([]byte(raw), &out.Sample)
}

func (s *Store) GetWorkerSample(ctx context.Context, id string) (placement.Sample, time.Time, error) {
	report, err := readWorkerSample(ctx, s.reader, id)
	return report.Sample, report.oldestAt, err
}

// MachineResourceRequests totals the logical resources requested by the
// Worker's non-deleted machines when no broker allocation ledger is available.
func (s *Store) MachineResourceRequests(ctx context.Context, worker string) (placement.Resources, error) {
	return localMachineRequests(ctx, s.reader, worker)
}

// Include accepted increases until the Worker publishes the new machine spec.
// A pending decrease cannot free capacity for a concurrent request.
func localMachineRequests(ctx context.Context, q queryer, worker string) (placement.Resources, error) {
	var r placement.Resources
	err := q.QueryRowContext(ctx, `WITH requests AS (
            SELECT json_extract(m.spec_json,'$.resources') AS spec, json_extract(o.request_json,'$.resources') AS pending,
                   COALESCE(NULLIF(json_extract(b.health_json,'$.root_disk_bytes'),0),a.capacity_bytes,t.root_disk_bytes,0) AS root
            FROM machines m
            JOIN templates t ON t.id=m.template_id
            LEFT JOIN runtime_bindings b ON b.id=COALESCE(m.current_binding_id,(
                SELECT id FROM runtime_bindings WHERE machine_id=m.id AND status='candidate' ORDER BY generation DESC LIMIT 1
            ))
            LEFT JOIN artifact_placements a ON a.runtime_instance_id=b.runtime_instance_id AND a.content_digest=t.image_digest
            LEFT JOIN operation_locks l ON l.machine_id=m.id
            LEFT JOIN operations o ON o.id=l.operation_id AND o.kind='configure'
            WHERE m.worker_id=? AND m.deleted_at IS NULL
        )
        SELECT COALESCE(SUM(MAX(COALESCE(json_extract(spec,'$.cpu_count'),0),COALESCE(json_extract(pending,'$.cpu_count'),0))),0),
               COALESCE(SUM(MAX(COALESCE(json_extract(spec,'$.memory_mib'),0),COALESCE(json_extract(pending,'$.memory_mib'),0))),0),
               COALESCE(SUM(
                   MAX(root, COALESCE(json_extract(spec,'$.storage_gib'),0)*1073741824, COALESCE(json_extract(pending,'$.storage_gib'),0)*1073741824)
                   + MAX(COALESCE(json_extract(spec,'$.overlay_gib'),0),COALESCE(json_extract(pending,'$.overlay_gib'),0))*1073741824
               ),0)
        FROM requests`, worker).Scan(&r.VCPUs, &r.MemoryMiB, &r.StorageBytes)
	return r, err
}

func workerGeneration(ctx context.Context, q queryer, worker, epoch string) (uint64, error) {
	var generation uint64
	err := q.QueryRowContext(ctx, `SELECT generation FROM worker_enrollments
		WHERE worker_id=? AND authority=? AND status='active'`, worker, epoch).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) && worker == "local-worker" {
		// Imported single-node installations have no enrollment. A managed
		// local gateway, once enrolled, uses the same rules as any other node.
		var enrolled bool
		err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM worker_enrollments WHERE worker_id=?)`, worker).Scan(&enrolled)
		if err == nil && enrolled {
			err = ErrNotFound
		}
	}
	return generation, notFound(err)
}

func validateWorkerSampleAuthority(ctx context.Context, tx *sql.Tx, sample placement.Sample) (uint64, error) {
	control, err := readControl(ctx, tx)
	if err != nil {
		return 0, err
	}
	generation, err := workerGeneration(ctx, tx, sample.WorkerID, control.ControlEpoch)
	if err != nil {
		return 0, err
	}
	if sample.ControlEpoch != control.ControlEpoch || sample.EnrollmentGeneration != generation {
		return 0, fmt.Errorf("%w: budget authority is stale", ErrConflict)
	}
	return generation, nil
}

// RecordWorkerSample stores one authenticated on-demand resource budget.
// An obsolete session may not replace the latest reconciled one, and a new
// host, broker, or gateway session invalidates prior admission watermarks.
func (s *Store) RecordWorkerSample(ctx context.Context, sample placement.Sample, query placement.Query) error {
	if err := sample.Validate(query, time.Now()); err != nil {
		return fmt.Errorf("%w: %s", ErrInvalid, err)
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		generation, err := validateWorkerSampleAuthority(ctx, tx, sample)
		if err != nil {
			return err
		}
		var observedSession string
		err = tx.QueryRowContext(ctx, `SELECT observed_node_session FROM worker_node_journals WHERE worker_id=?`, sample.WorkerID).
			Scan(&observedSession)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if observedSession != "" && observedSession != sample.Session.NodeSessionID {
			return fmt.Errorf("%w: Worker sample does not match the last authenticated handshake", ErrStaleObservation)
		}
		var mode, observed string
		if err := tx.QueryRowContext(ctx, `SELECT desired_mode, observed_status FROM workers WHERE id=?`, sample.WorkerID).
			Scan(&mode, &observed); err != nil {
			return notFound(err)
		}
		if observed == "identity_conflict" {
			return ErrWorkerIdentityConflict
		}
		if mode == "decommissioned" {
			return fmt.Errorf("%w: Worker is outside the current authority", ErrConflict)
		}
		prior, err := readWorkerSample(ctx, tx, sample.WorkerID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		same := err == nil && prior.ControlEpoch == sample.ControlEpoch &&
			prior.EnrollmentGeneration == generation && prior.Session == sample.Session
		if err == nil && (!query.StartedAt.After(prior.queryStartedAt) || sample.QueryNonce == prior.QueryNonce) {
			return fmt.Errorf("%w: older or replayed Worker budget query", ErrStaleObservation)
		}
		key := []any{sample.WorkerID, sample.ControlEpoch, generation, sample.Session.HostBootID, sample.Session.BrokerSessionID, sample.Session.NodeSessionID}
		if same {
			if sample.Sequence <= prior.Sequence {
				return fmt.Errorf("%w: replayed Worker budget", ErrStaleObservation)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE worker_sample_sessions SET latest_sequence=?
				WHERE worker_id=? AND control_epoch=? AND enrollment_generation=? AND host_boot_id=? AND broker_session_id=? AND node_session_id=?`,
				append([]any{sample.Sequence}, key...)...); err != nil {
				return err
			}
		} else {
			result, err := tx.ExecContext(ctx, `INSERT INTO worker_sample_sessions VALUES (?,?,?,?,?,?,?)
				ON CONFLICT DO NOTHING`, append(key, sample.Sequence)...)
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if count != 1 {
				return s.rejectRetiredWorkerSample(ctx, tx, sample, query, prior)
			}
			if !sample.Reconciled {
				return fmt.Errorf("%w: new Worker session requires reconciliation", ErrStaleObservation)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE worker_access_wake_holds SET phase='unknown',covered_sequence=NULL
				WHERE worker_id=? AND phase='covered'`, sample.WorkerID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE placement_reservations SET phase='unknown', covered_sequence=NULL,
				admitted_generation=NULL, admitted_host_boot_id=NULL, admitted_broker_session_id=NULL,
				admitted_node_session_id=NULL, admitted_through_sequence=NULL, admitted_receipt_id=NULL, updated_at=?
				WHERE worker_id=? AND phase IN ('dispatch_started','admitted','covered')`, time.Now().UnixMilli(), sample.WorkerID); err != nil {
				return err
			}
		}
		if !sample.Reconciled && !oneOf(observed, "ready", "degraded") {
			return fmt.Errorf("%w: Worker must reconcile before becoming ready", ErrStaleObservation)
		}

		raw, err := json.Marshal(sample)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO worker_samples VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(worker_id) DO UPDATE SET control_epoch=excluded.control_epoch,
			enrollment_generation=excluded.enrollment_generation, host_boot_id=excluded.host_boot_id,
			broker_session_id=excluded.broker_session_id, node_session_id=excluded.node_session_id,
			sequence=excluded.sequence, query_nonce=excluded.query_nonce, query_started_at=excluded.query_started_at,
			received_at=excluded.received_at, oldest_sample_at=excluded.oldest_sample_at, report_json=excluded.report_json`,
			sample.WorkerID, sample.ControlEpoch, generation, sample.Session.HostBootID, sample.Session.BrokerSessionID,
			sample.Session.NodeSessionID, sample.Sequence, sample.QueryNonce, query.StartedAt.UnixNano(),
			query.CompletedAt.UnixMilli(), query.StartedAt.Add(-sample.SampleAge).UnixMilli(), string(raw)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workers SET observed_status='ready' WHERE id=?`, sample.WorkerID); err != nil {
			return err
		}
		if err := releaseRetiredExecutionReservations(ctx, tx, sample.WorkerID); err != nil {
			return err
		}
		return coverReservations(ctx, tx, sample)
	})
}

// CheckWorkerSampleSession can fence a retired, responding Node before
// reading its known inventory. No new session becomes ready through this
// check; a reconciled sample still has to be recorded separately.
func (s *Store) CheckWorkerSampleSession(ctx context.Context, sample placement.Sample, query placement.Query) error {
	if err := sample.Validate(query, time.Now()); err != nil {
		return fmt.Errorf("%w: %s", ErrInvalid, err)
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		generation, err := validateWorkerSampleAuthority(ctx, tx, sample)
		if err != nil {
			return err
		}
		if err := checkWorkerEntrance(ctx, tx, sample.WorkerID, "admission"); err != nil {
			return err
		}
		prior, err := readWorkerSample(ctx, tx, sample.WorkerID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if prior.ControlEpoch == sample.ControlEpoch && prior.EnrollmentGeneration == generation && prior.Session == sample.Session {
			return nil
		}
		var retired bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM worker_sample_sessions
			WHERE worker_id=? AND control_epoch=? AND enrollment_generation=?
			AND host_boot_id=? AND broker_session_id=? AND node_session_id=?)`,
			sample.WorkerID, sample.ControlEpoch, generation, sample.Session.HostBootID,
			sample.Session.BrokerSessionID, sample.Session.NodeSessionID).Scan(&retired); err != nil {
			return err
		}
		if !retired {
			return nil
		}
		return s.rejectRetiredWorkerSample(ctx, tx, sample, query, prior)
	})
}

func (s *Store) rejectRetiredWorkerSample(ctx context.Context, tx *sql.Tx, sample placement.Sample, query placement.Query, prior workerSample) error {
	// An overlapping query may have reached a Worker before its restart. A
	// fresh challenge sent after observing the successor proves that a retired
	// authority is still answering.
	if !query.StartedAt.After(prior.receivedAt) || sample.QueryNonce == prior.QueryNonce {
		return fmt.Errorf("%w: reply from a retired Worker session", ErrStaleObservation)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workers SET observed_status='identity_conflict',revision=revision+1 WHERE id=?`,
		sample.WorkerID); err != nil {
		return err
	}
	if err := AppendEvent(ctx, tx, "maintenance", "", "", map[string]any{
		"action": "worker_identity_conflict", "worker_id": sample.WorkerID,
	}, true); err != nil {
		return err
	}
	if err := s.Commit(ctx, tx); err != nil {
		return err
	}
	return fmt.Errorf("%w: retired session answered a fresh budget query", ErrWorkerIdentityConflict)
}

func coverReservations(ctx context.Context, tx *sql.Tx, sample placement.Sample) error {
	_, err := tx.ExecContext(ctx, `UPDATE placement_reservations SET phase='covered', covered_sequence=?, updated_at=?
		WHERE worker_id=? AND phase='admitted' AND admitted_generation=?
		AND admitted_host_boot_id=? AND admitted_broker_session_id=? AND admitted_node_session_id=?
		AND admitted_through_sequence < ?`, sample.Sequence, time.Now().UnixMilli(), sample.WorkerID,
		sample.EnrollmentGeneration, sample.Session.HostBootID, sample.Session.BrokerSessionID, sample.Session.NodeSessionID, sample.Sequence)
	return err
}
