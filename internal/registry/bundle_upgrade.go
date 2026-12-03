package registry

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	rt "sandbox-platform/internal/runtime"
)

// checkBundleUpgrade runs under the registry writer lock. Refuse ambiguous states
// before the old Serve is stopped, and check again in the migration transaction.
func checkBundleUpgrade(ctx context.Context, tx *sql.Tx, r rt.BundleRoute, endpoint, previous string) error {
	var matches bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runtime_instances WHERE id=? AND worker_id=?
		AND local_instance_id=? AND worker_endpoint_key=? AND runtime_bundle_id=?)`, r.InstanceID, r.Owner(), r.LocalID(), endpoint, previous).Scan(&matches); err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("%w: installed bundle or Worker/Serve endpoint differs from registry", ErrConflict)
	}
	for _, guard := range []struct {
		query, remedy string
		args          []any
	}{
		{`SELECT id FROM operations WHERE state NOT IN ('succeeded','failed','cancelled') LIMIT 1`, "finish or reconcile operation", nil},
		{`SELECT b.machine_id FROM runtime_bindings b JOIN machines m ON m.id=b.machine_id
		  WHERE b.runtime_instance_id=? AND b.status<>'retired' AND m.deleted_at IS NULL
		  AND (b.status<>'current' OR b.power_state<>'stopped' OR m.current_binding_id IS NOT b.id OR b.runtime_bundle_id<>?) LIMIT 1`, "cold-stop and reconcile machine", []any{r.InstanceID, previous}},
	} {
		var id string
		err := tx.QueryRowContext(ctx, guard.query, guard.args...).Scan(&id)
		if err == nil {
			return fmt.Errorf("%w: %s %s before upgrading", ErrConflict, guard.remedy, id)
		}
		if err != sql.ErrNoRows {
			return err
		}
	}
	return nil
}

func (s *Store) CheckBundleUpgrade(ctx context.Context, r rt.BundleRoute, endpoint string) error {
	return s.Write(ctx, func(tx *sql.Tx) error { return checkBundleUpgrade(ctx, tx, r, endpoint, r.BundleID) })
}

// UpgradeRuntimeBundle is an offline operator action. Normal registration never
// invokes it. Only current cold bindings and available disks acquire the new pin.
func (s *Store) UpgradeRuntimeBundle(ctx context.Context, r rt.BundleRoute, endpoint, previous string, manifest json.RawMessage) error {
	if previous == r.BundleID || previous == "" || r.BundleID == "" || !json.Valid(manifest) {
		return ErrInvalid
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		if err := checkBundleUpgrade(ctx, tx, r, endpoint, previous); err != nil {
			return err
		}
		var warm bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM warm_pool_slots
			WHERE json_extract(route_json,'$.InstanceID')=? AND claimed_operation<>'@retired')`, r.InstanceID).Scan(&warm); err != nil {
			return err
		}
		if warm {
			return fmt.Errorf("%w: drain private warm slots on the old bundle before upgrading", ErrConflict)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO runtime_bundles(id,manifest_digest,manifest_json,verification_status,security_status,created_at) VALUES(?,?,?,'manifest_pinned','unknown',?)
			ON CONFLICT(id) DO NOTHING`, r.BundleID, r.BundleID, string(manifest), time.Now().UnixMilli()); err != nil {
			return err
		}
		var allowed bool
		if err := tx.QueryRowContext(ctx, `SELECT security_status IN ('unknown','active','legacy-allowed','ready') FROM runtime_bundles WHERE id=?`, r.BundleID).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return fmt.Errorf("%w: target bundle is disabled", ErrConflict)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO runtime_bundle_upgrades(instance_id,previous,next) VALUES(?,?,?)", r.InstanceID, previous, r.BundleID); err != nil {
			return err
		}
		return AppendEvent(ctx, tx, "maintenance", "", "", map[string]string{
			"action":              "runtime_bundle_upgraded",
			"runtime_instance_id": r.InstanceID, "previous": previous, "bundle": r.BundleID}, true)
	})
}
