package registry

import (
	"context"
	"database/sql"
	"time"
)

const (
	SnapshotArchive   = "snapshot_archive"
	SnapshotUnarchive = "snapshot_unarchive"
)

func IsSnapshotTransfer(kind string) bool {
	return kind == SnapshotArchive || kind == SnapshotUnarchive
}

func (s *Store) RetrySnapshotTransferTx(ctx context.Context, tx *sql.Tx, id string, version int64, apply func(context.Context, *sql.Tx) error) (Operation, error) {
	op, err := readOperation(ctx, tx, id)
	if err != nil {
		return op, err
	}
	if op.Version != version {
		return Operation{}, ErrRevision
	}
	if !IsSnapshotTransfer(op.Kind) || !oneOf(op.State, Failed, Cancelled) || op.Effect != EffectNone {
		return Operation{}, ErrOperationState
	}
	if err := apply(ctx, tx); err != nil {
		return Operation{}, err
	}
	op.State, op.Stage = Queued, "accepted"
	op.Dispatch, op.Error, op.Result = nil, nil, nil
	op.Version++
	op.UpdatedAt = time.Now().UTC()
	_, err = tx.ExecContext(ctx, `UPDATE operations SET state=?,stage=?,dispatch_json=NULL,error_json=NULL,result_json=NULL,version=?,updated_at=? WHERE id=?`,
		op.State, op.Stage, op.Version, op.UpdatedAt.UnixMilli(), id)
	if err != nil {
		return Operation{}, err
	}
	return op, appendOperationEvent(ctx, tx, op)
}

func snapshotTransferCancellation(op Operation, request TransitionRequest) bool {
	return IsSnapshotTransfer(op.Kind) && request.State == Cancelled && request.Apply != nil &&
		oneOf(op.State, Dispatching, Observing)
}
