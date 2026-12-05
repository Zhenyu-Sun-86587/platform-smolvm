package platformapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

// Keep the current version, its most recent predecessors, and an independent
// window of staged or newer captures that can still be promoted.
const organizationSnapshotRetentionCTE = `WITH version_windows AS (
	SELECT s.id, s.revision, sv.organization_id,
		CASE WHEN sv.publication!='published' OR (s.created_at,s.id)>(current.created_at,current.id) THEN 1 ELSE 0 END AS staged,
		COALESCE(d.keep_snapshot_versions,1) AS keep, s.created_at
	FROM snapshot_version_saves sv JOIN snapshots s ON s.id=sv.snapshot_id
	JOIN snapshot_names n ON n.organization_id=sv.organization_id AND n.name=sv.name
	JOIN snapshots current ON current.id=n.ready_snapshot_id
	LEFT JOIN organization_defaults d ON d.organization_id=sv.organization_id
	WHERE s.state='ready' AND s.id!=current.id
), ranked AS (
	SELECT w.id,w.revision,w.staged,w.keep,
		row_number() OVER(PARTITION BY w.organization_id,sv.name,w.staged ORDER BY w.created_at DESC,w.id DESC) AS position
	FROM version_windows w JOIN snapshot_version_saves sv ON sv.snapshot_id=w.id
), excess_versions AS (
	SELECT id,revision FROM ranked WHERE position > keep-1+staged
)`

func (s *Server) reconcileSnapshotVersionRetention(ctx context.Context, now time.Time, owner, epoch string) error {
	rows, err := s.DB.ReadDB().QueryContext(ctx, organizationSnapshotRetentionCTE+`
		SELECT e.id FROM excess_versions e
		WHERE NOT EXISTS(SELECT 1 FROM snapshot_pins p WHERE p.snapshot_id=e.id)
		AND NOT EXISTS(SELECT 1 FROM operations o WHERE o.kind IN ('snapshot_delete','vm_snapshot_delete')
			AND o.state NOT IN ('succeeded','failed','cancelled') AND json_extract(o.request_json,'$.snapshot_id')=e.id)
		ORDER BY e.id LIMIT 64`)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var allErrors error
	for _, id := range ids {
		item, err := s.Snapshots.Get(ctx, id)
		if err != nil {
			return errors.Join(allErrors, err)
		}
		kind := "snapshot_delete"
		input := map[string]any{"snapshot_id": id, "revision": item.Revision, "version_retention": true}
		if item.VM != nil {
			if _, err := s.StatePointReleaseWorker(ctx, item); err != nil {
				allErrors = errors.Join(allErrors, err)
				continue
			}
			kind = rt.VMSnapshotDelete
			input["runtime_instance_id"], input["runtime_bundle_id"] = item.VM.RuntimeInstanceID, item.VM.RuntimeBundleID
		}
		_, _, err = s.DB.Accept(ctx, registry.AcceptRequest{
			Kind: kind, PrincipalID: owner, Epoch: epoch, Scope: "DELETE /internal/snapshot-versions/" + id,
			Key: fmt.Sprintf("retention-%d-%d", item.Revision, now.Unix()/60), Request: lifecycle.JSON(input),
			AdmitRuntime: s.AdmitRuntime,
			OnAccepted: func(ctx context.Context, tx *sql.Tx, _ registry.Operation) error {
				var eligible bool
				if err := tx.QueryRowContext(ctx, organizationSnapshotRetentionCTE+`
					SELECT EXISTS(SELECT 1 FROM excess_versions WHERE id=? AND revision=?)
					AND NOT EXISTS(SELECT 1 FROM snapshot_pins WHERE snapshot_id=?)`, id, item.Revision, id).Scan(&eligible); err != nil {
					return err
				}
				if !eligible {
					return registry.ErrRevision
				}
				return nil
			},
		})
		if err != nil && !errors.Is(err, registry.ErrRevision) {
			allErrors = errors.Join(allErrors, err)
		}
	}
	return allErrors
}

func snapshotDeleteRetentionSQL(versionRetention bool) (string, string) {
	if versionRetention {
		return organizationSnapshotRetentionCTE + " ", " AND id IN (SELECT id FROM excess_versions)"
	}
	return "", ""
}
