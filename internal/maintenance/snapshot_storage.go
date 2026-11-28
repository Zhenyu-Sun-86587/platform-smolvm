package maintenance

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/snapshots"
	"sandbox-platform/internal/storage"
)

type archivedSnapshots struct {
	catalog *snapshots.Catalog
	refs    map[string]storage.Ref
}

func hasSnapshotStorage(ctx context.Context, db *sql.DB) (bool, error) {
	var exists bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='snapshot_storage')`).Scan(&exists)
	return exists, err
}

// The sealed backup catalog keeps remote-only snapshots ready. Copy those
// snapshots through the same verifier as unarchive so the backup is portable.
func loadArchivedSnapshots(ctx context.Context, db *sql.DB, cfg config.Config) (archivedSnapshots, error) {
	var out archivedSnapshots
	present, err := hasSnapshotStorage(ctx, db)
	if err != nil || !present {
		return out, err
	}
	rows, err := db.QueryContext(ctx, `SELECT s.relative_path,a.closure_digest,a.bundle_digest,a.reader_id,a.disk_generations_json
		FROM snapshots s JOIN snapshot_storage a ON s.id=a.snapshot_id
		WHERE s.state='ready' AND s.provenance<>'worker' AND a.residency='remote'`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	out.refs = make(map[string]storage.Ref)
	for rows.Next() {
		var relative, generations string
		var ref storage.Ref
		if err := rows.Scan(&relative, &ref.ClosureDigest, &ref.BundleDigest, &ref.ReaderID, &generations); err != nil {
			return out, err
		}
		if err := json.Unmarshal([]byte(generations), &ref.DiskGenerations); err != nil {
			return out, err
		}
		out.refs[filepath.Join("artifacts", relative)] = ref
	}
	if err := rows.Err(); err != nil || len(out.refs) == 0 {
		return out, err
	}
	provider, err := cfg.SiloArchiveProvider()
	if err != nil {
		return out, err
	}
	if provider == nil {
		return out, errors.New("Silo storage is required to back up remote snapshots")
	}
	trust, err := snapshots.LoadTrust(cfg)
	if err != nil {
		return out, err
	}
	out.catalog = &snapshots.Catalog{ArchiveProvider: provider, Trust: trust}
	return out, nil
}

func (a archivedSnapshots) copy(ctx context.Context, work string, item readyArtifact, ref storage.Ref) error {
	dir := filepath.Join(work, item.Path)
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return err
	}
	snapshot := snapshots.Snapshot{Hash: item.Digest, Size: item.Size, Manifest: item.Manifest, Ref: ref}
	if err := a.catalog.EnsurePortableLocal(ctx, snapshot, dir, nil); err != nil {
		return fmt.Errorf("back up archived %s: %w", item.Path, err)
	}
	return nil
}

// The recovery package carries every ready standalone artifact. Its copied
// catalog already belongs to a new control epoch, so a historical transfer
// must not prevent fresh work against the verified local copy.
func reconcileRestoredStandaloneSnapshots(ctx context.Context, db *sql.DB) error {
	present, err := hasSnapshotStorage(ctx, db)
	if err != nil || !present {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE snapshot_storage SET residency='both' WHERE residency='remote'
		AND snapshot_id IN (SELECT id FROM snapshots WHERE state='ready' AND provenance<>'worker')`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE snapshot_transfers
		SET state=CASE state WHEN 'committed' THEN 'succeeded' ELSE 'cancelled' END,
			error_code=CASE state WHEN 'committed' THEN NULL ELSE 'CONTROL_EPOCH_CHANGED' END, updated_at=?
		WHERE state IN ('queued','running','cancelling','aborting','committed')
		AND snapshot_id IN (SELECT id FROM snapshots WHERE provenance<>'worker')
		AND operation_id IN (SELECT id FROM operations WHERE stage='backup_restore')`, time.Now().UnixMilli()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM snapshot_pins WHERE owner_kind='transfer'
		AND owner_id IN (SELECT t.operation_id FROM snapshot_transfers t JOIN operations o ON o.id=t.operation_id
			WHERE o.stage='backup_restore' AND t.state IN ('succeeded','cancelled'))`); err != nil {
		return err
	}
	return tx.Commit()
}
