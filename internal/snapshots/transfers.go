package snapshots

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/storage"
)

var ErrSnapshotRemote = errors.New("Snapshot version is archived")

func (s Snapshot) RequireLocal() error {
	if s.State != "ready" {
		return registry.ErrConflict
	}
	if s.Residency == "remote" {
		return ErrSnapshotRemote
	}
	return nil
}

type Transfer struct {
	ID               string    `json:"transfer_attempt_id"`
	SnapshotID       string    `json:"snapshot_id"`
	Direction        string    `json:"direction"`
	SnapshotRevision int64     `json:"snapshot_revision"`
	State            string    `json:"state"`
	Attempt          int64     `json:"attempt"`
	BytesTransferred int64     `json:"bytes_transferred"`
	ErrorCode        string    `json:"error_code,omitempty"`
	Updated          time.Time `json:"updated_at"`
}

const transferProjection = `SELECT operation_id,snapshot_id,direction,expected_snapshot_revision,state,attempt,bytes_transferred,
	COALESCE(error_code,''),updated_at FROM snapshot_transfers`
const transferQuery = transferProjection + ` WHERE operation_id=?`

func scanTransfer(row scanner) (Transfer, error) {
	var a Transfer
	var updated int64
	err := row.Scan(&a.ID, &a.SnapshotID, &a.Direction, &a.SnapshotRevision, &a.State, &a.Attempt, &a.BytesTransferred, &a.ErrorCode, &updated)
	a.Updated = time.UnixMilli(updated).UTC()
	return a, err
}

func (c *Catalog) Transfer(ctx context.Context, id string) (Transfer, error) {
	return scanTransfer(c.DB.ReadDB().QueryRowContext(ctx, transferQuery, id))
}

func (c *Catalog) ActiveUnarchive(ctx context.Context, snapshot string) (Transfer, error) {
	return scanTransfer(c.DB.ReadDB().QueryRowContext(ctx, transferProjection+` WHERE snapshot_id=? AND direction='unarchive'
		AND state IN ('queued','running','cancelling','aborting','committed')`, snapshot))
}

func ReserveTransfer(ctx context.Context, tx *sql.Tx, id, snapshot, direction string, revision int64) error {
	if err := checkTransferAdmission(ctx, tx, snapshot, direction, revision); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO snapshot_transfers(operation_id,snapshot_id,direction,expected_snapshot_revision,state,updated_at)
		VALUES(?,?,?,?,'queued',?)`, id, snapshot, direction, revision, time.Now().UnixMilli()); err != nil {
		return err
	}
	return pinTransfer(ctx, tx, id, snapshot)
}

func checkTransferAdmission(ctx context.Context, tx *sql.Tx, snapshot, direction string, expected int64) error {
	var revision int64
	var state, residency string
	var busy, checkpoint bool
	if err := tx.QueryRowContext(ctx, `SELECT s.revision,s.state,COALESCE(a.residency,'local'),
		EXISTS(SELECT 1 FROM snapshot_transfers t WHERE t.snapshot_id=s.id AND t.state IN ('queued','running','cancelling','aborting','committed')),
		CASE WHEN json_valid(s.manifest_json) THEN COALESCE(json_extract(s.manifest_json,'$.machine_checkpoint'),0) ELSE 0 END=1
		FROM snapshots s LEFT JOIN snapshot_storage a ON a.snapshot_id=s.id WHERE s.id=?`, snapshot).Scan(&revision, &state, &residency, &busy, &checkpoint); err != nil {
		return err
	}
	if revision != expected {
		return registry.ErrRevision
	}
	if busy {
		return registry.ErrOperationActive
	}
	if checkpoint || state != "ready" || direction == "archive" && residency == "remote" || direction == "unarchive" && residency == "local" {
		return registry.ErrConflict
	}
	return nil
}

func pinTransfer(ctx context.Context, tx *sql.Tx, id, snapshot string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO snapshot_pins(snapshot_id,owner_kind,owner_id,created_at) VALUES(?,'transfer',?,?)`,
		snapshot, id, time.Now().UnixMilli())
	return err
}

func RetryTransfer(ctx context.Context, tx *sql.Tx, id string) error {
	a, err := scanTransfer(tx.QueryRowContext(ctx, transferQuery, id))
	if err != nil {
		return err
	}
	if a.State != "failed" && a.State != "cancelled" {
		return registry.ErrOperationState
	}
	if err := checkTransferAdmission(ctx, tx, a.SnapshotID, a.Direction, a.SnapshotRevision); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE snapshot_transfers
		SET state='queued',attempt=attempt+1,bytes_transferred=0,error_code=NULL,updated_at=? WHERE operation_id=?`,
		time.Now().UnixMilli(), id); err != nil {
		return err
	}
	return pinTransfer(ctx, tx, id, a.SnapshotID)
}

func StartTransfer(ctx context.Context, tx *sql.Tx, a Transfer) error {
	result, err := tx.ExecContext(ctx, `UPDATE snapshot_transfers SET state='running',updated_at=?
		WHERE operation_id=? AND attempt=? AND state IN ('queued','running')`, time.Now().UnixMilli(), a.ID, a.Attempt)
	return transferChanged(result, err)
}

func (c *Catalog) TransferProgress(ctx context.Context, a Transfer) storage.Progress {
	return func(bytes int64) error {
		result, err := c.DB.DB().ExecContext(ctx, `UPDATE snapshot_transfers SET bytes_transferred=MAX(bytes_transferred,?),updated_at=?
			WHERE operation_id=? AND attempt=? AND state='running'`, bytes, time.Now().UnixMilli(), a.ID, a.Attempt)
		return transferChanged(result, err)
	}
}

func MarkTransferForCleanup(ctx context.Context, tx *sql.Tx, id, state, code string) error {
	result, err := tx.ExecContext(ctx, `UPDATE snapshot_transfers SET state=?,error_code=NULLIF(?,''),updated_at=?
		WHERE operation_id=? AND state='running'`, state, code, time.Now().UnixMilli(), id)
	return transferChanged(result, err)
}

func transferChanged(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return registry.ErrOperationState
	}
	return nil
}

func FinishTransfer(ctx context.Context, tx *sql.Tx, id, state, code string) error {
	prior := map[string]string{"cancelled": "cancelling", "failed": "aborting", "succeeded": "committed"}[state]
	result, err := tx.ExecContext(ctx, `UPDATE snapshot_transfers SET state=?,error_code=NULLIF(?,''),updated_at=?
		WHERE operation_id=? AND (state=? OR ?='cancelled' AND state='queued')`, state, code, time.Now().UnixMilli(), id, prior, state)
	if err := transferChanged(result, err); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM snapshot_pins WHERE owner_id=? AND owner_kind='transfer'`, id)
	return err
}

// CommitTransfer publishes only a provider-verified copy. The established
// copy is retained if another actor holds a local reference.
func CommitTransfer(ctx context.Context, tx *sql.Tx, item Snapshot, a Transfer, commit storage.Commit) error {
	residency := "both"
	if a.Direction == "archive" && item.VM == nil {
		var keepLocal bool
		if err := tx.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM snapshot_pins WHERE snapshot_id=? AND owner_kind!='transfer')
			OR EXISTS(SELECT 1 FROM snapshot_names WHERE ready_snapshot_id=?)`, item.ID, item.ID).Scan(&keepLocal); err != nil {
			return err
		}
		if !keepLocal {
			residency = "remote"
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE snapshots SET revision=revision+1 WHERE id=? AND revision=? AND state='ready'`, item.ID, a.SnapshotRevision)
	if err := transferChanged(result, err); err != nil {
		return err
	}
	generations, err := json.Marshal(commit.DiskGenerations)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO snapshot_storage
		(snapshot_id,residency,closure_digest,bundle_digest,reader_id,disk_generations_json,remote_committed_at,transfer_operation_id)
		VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(snapshot_id) DO UPDATE SET
		residency=excluded.residency,closure_digest=excluded.closure_digest,bundle_digest=excluded.bundle_digest,reader_id=excluded.reader_id,
		disk_generations_json=excluded.disk_generations_json,remote_committed_at=excluded.remote_committed_at,transfer_operation_id=excluded.transfer_operation_id`,
		item.ID, residency, commit.ClosureDigest, commit.BundleDigest, commit.ReaderID, string(generations), commit.RemoteCommittedAt.UnixMilli(), a.ID)
	if err != nil {
		return err
	}
	result, err = tx.ExecContext(ctx, `UPDATE snapshot_transfers SET state='committed',updated_at=?
		WHERE operation_id=? AND attempt=? AND state='running'`, time.Now().UnixMilli(), a.ID, a.Attempt)
	if err := transferChanged(result, err); err != nil {
		return err
	}
	return registry.AppendEvent(ctx, tx, "snapshot", item.MachineID, a.ID, map[string]string{
		"snapshot_id": item.ID, "residency": residency, "closure_digest": commit.ClosureDigest,
	}, false)
}

// EvictCommittedLocal runs after the remote copy is committed. A committed
// attempt holds the exclusive transfer slot until this cleanup is durable.
func (c *Catalog) EvictCommittedLocal(item Snapshot, a Transfer) error {
	if item.Residency != "remote" || item.TransferAttemptID != a.ID || a.State != "committed" || a.Direction != "archive" {
		return nil
	}
	if err := os.RemoveAll(filepath.Join(c.Root, item.ID)); err != nil {
		return err
	}
	return syncDir(c.Root)
}

func (c *Catalog) NativeArchivePath(id string) string {
	return filepath.Join(c.Root, "native-archive", id)
}

func (c *Catalog) RemoveNativeArchive(item Snapshot) error {
	if c.Root == "" || item.TransferAttemptID == "" {
		return nil
	}
	path := c.NativeArchivePath(item.ID)
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func ForgetArchivedClosure(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM snapshot_storage WHERE snapshot_id=?", id)
	return err
}
