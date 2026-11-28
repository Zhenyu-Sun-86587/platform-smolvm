package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func readBucketObservation(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, binding string) (rt.BucketStorageStatus, int64, error) {
	var previous rt.BucketStorageStatus
	var recordedAt int64
	var raw []byte
	err := db.QueryRowContext(ctx, `SELECT observed_at,status_json FROM machine_bucket_observations WHERE binding_id=?`, binding).
		Scan(&recordedAt, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return previous, 0, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &previous)
	}
	return previous, recordedAt, err
}

// rememberBucketObservation keeps the last verified remote identity even when
// the next attempt has uncommitted writes or the Worker is temporarily gone.
func (s *Server) rememberBucketObservation(ctx context.Context, b registry.Binding, at time.Time,
	next rt.BucketStorageStatus) (rt.BucketStorageStatus, error) {
	tx, err := s.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		return next, err
	}
	defer tx.Rollback()
	previous, recordedAt, err := readBucketObservation(ctx, tx, b.ID)
	if err != nil {
		return next, err
	}
	if !keepVerifiedBucketCommit(&next, previous) {
		return next, rt.ErrConflict
	}
	if at.UnixNano() < recordedAt {
		return next, nil
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return next, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO machine_bucket_observations(binding_id,observed_at,status_json) VALUES(?,?,?)
		ON CONFLICT(binding_id) DO UPDATE SET observed_at=excluded.observed_at,status_json=excluded.status_json`,
		b.ID, at.UnixNano(), string(raw)); err != nil {
		return next, err
	}
	return next, tx.Commit()
}

func keepVerifiedBucketCommit(next *rt.BucketStorageStatus, previous rt.BucketStorageStatus) bool {
	if previous.LastRemoteCommit == nil {
		return true
	}
	if next.LastRemoteCommit == nil || next.LastRemoteCommit.Before(*previous.LastRemoteCommit) {
		// A completed sync must identify the new commit it actually verified.
		if next.Durability == "remote_committed" {
			return false
		}
		next.LastRemoteCommit, next.ClosureDigest, next.RemoteRef = previous.LastRemoteCommit, previous.ClosureDigest, previous.RemoteRef
	} else if next.LastRemoteCommit.Equal(*previous.LastRemoteCommit) {
		if next.ClosureDigest != previous.ClosureDigest {
			return false
		}
		if next.RemoteRef == nil {
			next.RemoteRef = previous.RemoteRef
		}
	}
	return true
}
