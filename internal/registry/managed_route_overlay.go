package registry

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
)

// OverlayCandidate binds a route to the currently authorized owner, execution
// and applied policy. NetworksJSON keeps the candidate comparable on re-read.
type OverlayCandidate struct {
	MachineID         string
	WorkerID          string
	RuntimeInstanceID string
	LocalInstanceID   string
	BundleDigest      string
	BindingID         string
	OwnerEpoch        int64
	InstanceID        string
	IncarnationID     string
	ExecutionEpoch    int64
	PolicyRevision    int64
	NetworksJSON      string
	Isolated          bool
}

// OverlayCandidates reads registry ownership and policy in one SQLite view.
// Legacy rows derive the owner epoch from their original binding generation.
func (s *Store) OverlayCandidates(ctx context.Context, runtimeIDs []string) ([]OverlayCandidate, error) {
	return overlayCandidates(ctx, s.reader, runtimeIDs)
}

func overlayCandidates(ctx context.Context, db queryer, runtimeIDs []string) ([]OverlayCandidate, error) {
	runtimes, err := json.Marshal(runtimeIDs)
	if err != nil {
		return nil, err
	}
	return queryRows(ctx, db, `SELECT m.id,m.worker_id,b.runtime_instance_id,r.local_instance_id,
		b.runtime_bundle_id,b.id,COALESCE(m.migration_owner_epoch,m.binding_generation),b.runtime_instance_object_id,b.incarnation_id,b.execution_epoch,
		COALESCE(n.policy_revision,1),COALESCE(n.networks_json,'[]'),COALESCE(json_extract(spec.current_json,'$.isolated'),0)
		FROM machines m
		JOIN runtime_bindings b ON b.id=m.current_binding_id AND b.machine_id=m.id AND b.status='current'
			AND b.worker_id=m.worker_id AND b.generation=m.binding_generation
		JOIN runtime_instances r ON r.id=b.runtime_instance_id AND r.worker_id=b.worker_id
		LEFT JOIN machine_network_memberships n ON n.machine_id=m.id
		LEFT JOIN machine_specs spec ON spec.machine_id=m.id
		WHERE b.runtime_instance_id IN (SELECT value FROM json_each(?))
			AND m.deleted_at IS NULL AND b.execution_epoch>0 AND b.incarnation_id<>''
			AND b.runtime_instance_object_id IS NOT NULL AND b.runtime_bundle_id IS NOT NULL
			AND (n.machine_id IS NULL OR (n.applied_revision=n.policy_revision AND n.applied_binding_id=b.id))
		ORDER BY m.id`, func(row scanner) (OverlayCandidate, error) {
		var c OverlayCandidate
		err := row.Scan(&c.MachineID, &c.WorkerID, &c.RuntimeInstanceID, &c.LocalInstanceID,
			&c.BundleDigest, &c.BindingID, &c.OwnerEpoch, &c.InstanceID,
			&c.IncarnationID, &c.ExecutionEpoch, &c.PolicyRevision, &c.NetworksJSON, &c.Isolated)
		return c, err
	}, string(runtimes))
}

// ReserveOverlayRevision compares the complete domain view and increments the
// publication revision in one writer transaction. Any changed owner, binding,
// execution, or policy invalidates the out-of-lock probes.
func (s *Store) ReserveOverlayRevision(ctx context.Context, domain string, runtimeIDs []string, expected []OverlayCandidate, observed int64) (revision int64, err error) {
	if observed < 0 || observed == math.MaxInt64 {
		return 0, ErrInvalid
	}
	err = s.Write(ctx, func(tx *sql.Tx) error {
		current, err := overlayCandidates(ctx, tx, runtimeIDs)
		if err != nil {
			return err
		}
		if !slices.Equal(current, expected) {
			return ErrStaleObservation
		}
		return tx.QueryRowContext(ctx, `INSERT INTO managed_route_overlay_revisions(route_domain_id,revision)
			VALUES(?,?+1) ON CONFLICT(route_domain_id) DO UPDATE SET
			revision=max(managed_route_overlay_revisions.revision,excluded.revision-1)+1
			RETURNING revision`, domain, observed).Scan(&revision)
	})
	return revision, err
}

type OverlayWithdrawal struct {
	MigrationID   string
	RouteDomainID string
	MachineID     string
	PrivateIPv4   string
	TransferJSON  string
	SourceJSON    string
	Phase         string
}

func (s *Store) OverlayWithdrawals(ctx context.Context, domain string) ([]OverlayWithdrawal, error) {
	return queryRows(ctx, s.reader, `SELECT migration_id,route_domain_id,machine_id,private_ipv4,transfer_json,source_fence_json,phase
		FROM managed_route_overlay_withdrawals WHERE route_domain_id=? AND phase='withdrawn' ORDER BY migration_id`,
		func(row scanner) (OverlayWithdrawal, error) {
			var w OverlayWithdrawal
			err := row.Scan(&w.MigrationID, &w.RouteDomainID, &w.MachineID, &w.PrivateIPv4, &w.TransferJSON, &w.SourceJSON, &w.Phase)
			return w, err
		}, domain)
}

// RecordOverlayWithdrawal records route intent only. M13 still owns the
// compare-and-swap of machines.worker_id and the associated binding.
func (s *Store) RecordOverlayWithdrawal(ctx context.Context, withdrawal OverlayWithdrawal, source string, epoch int64, instance, incarnation string, executionEpoch int64) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		recorded := OverlayWithdrawal{MigrationID: withdrawal.MigrationID}
		err := tx.QueryRowContext(ctx, `SELECT route_domain_id,machine_id,private_ipv4,transfer_json,source_fence_json,phase
			FROM managed_route_overlay_withdrawals WHERE migration_id=?`, withdrawal.MigrationID).Scan(&recorded.RouteDomainID,
			&recorded.MachineID, &recorded.PrivateIPv4, &recorded.TransferJSON, &recorded.SourceJSON, &recorded.Phase)
		if err == nil {
			if recorded != withdrawal {
				return ErrConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var matches bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machines m
			JOIN runtime_bindings b ON b.id=m.current_binding_id AND b.worker_id=m.worker_id AND b.status='current'
			WHERE m.id=? AND m.deleted_at IS NULL AND m.worker_id=? AND COALESCE(m.migration_owner_epoch,m.binding_generation)=? AND b.generation=m.binding_generation AND b.runtime_instance_object_id=? AND b.incarnation_id=? AND b.execution_epoch=?)`,
			withdrawal.MachineID, source, epoch, instance, incarnation, executionEpoch).Scan(&matches); err != nil {
			return err
		}
		if !matches {
			return ErrStaleObservation
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO managed_route_overlay_withdrawals
			(migration_id,route_domain_id,machine_id,private_ipv4,transfer_json,source_fence_json,phase) VALUES (?,?,?,?,?,?,?)`,
			withdrawal.MigrationID, withdrawal.RouteDomainID, withdrawal.MachineID, withdrawal.PrivateIPv4,
			withdrawal.TransferJSON, withdrawal.SourceJSON, withdrawal.Phase)
		return uniqueConflict(err)
	})
}

func (s *Store) FinishOverlayWithdrawal(ctx context.Context, withdrawal OverlayWithdrawal, phase string, owner OverlayCandidate) error {
	if phase != "transferred" && phase != "aborted" || owner.MachineID != withdrawal.MachineID {
		return ErrInvalid
	}
	result, err := s.writer.ExecContext(ctx, `UPDATE managed_route_overlay_withdrawals SET phase=?
		WHERE migration_id=? AND route_domain_id=? AND transfer_json=? AND source_fence_json=? AND phase IN ('withdrawn',?)
		AND EXISTS(SELECT 1 FROM machines m JOIN runtime_bindings b ON b.id=m.current_binding_id
			WHERE m.id=managed_route_overlay_withdrawals.machine_id AND m.deleted_at IS NULL
				AND m.worker_id=? AND COALESCE(m.migration_owner_epoch,m.binding_generation)=? AND b.generation=m.binding_generation AND b.worker_id=m.worker_id AND b.status='current'
				AND b.id=? AND b.runtime_instance_object_id=? AND b.incarnation_id=? AND b.execution_epoch=?)`, phase, withdrawal.MigrationID,
		withdrawal.RouteDomainID, withdrawal.TransferJSON, withdrawal.SourceJSON, phase, owner.WorkerID, owner.OwnerEpoch, owner.BindingID,
		owner.InstanceID, owner.IncarnationID, owner.ExecutionEpoch)
	return requireOneRow(result, err, ErrStaleObservation)
}
