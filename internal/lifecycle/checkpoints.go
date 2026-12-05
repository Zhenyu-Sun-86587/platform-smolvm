package lifecycle

import (
	"context"
	"database/sql"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/snapshots"
)

func (e *Engine) StatePointReleaseWorker(ctx context.Context, snapshot snapshots.Snapshot) (workerclient.BindingControl, error) {
	a, bundle, err := e.StatePointStorageAdapter(ctx, snapshot)
	if err != nil {
		return nil, err
	}
	if worker := workerclient.ForAdapter(a, bundle); worker != nil {
		return worker, nil
	}
	return nil, rt.ErrUnsupported
}

// StatePointStorageAdapter resolves the currently registered endpoint of the
// original Serve. Storage callers separately scope the resource to its capture bundle.
func (e *Engine) StatePointStorageAdapter(ctx context.Context, snapshot snapshots.Snapshot) (rt.Adapter, string, error) {
	vm := snapshot.VM
	if vm == nil || vm.RuntimeCaptureID == "" || vm.RuntimeBundleID == "" || snapshot.Hash == "" {
		return nil, "", rt.ErrUnsupported
	}
	route, err := e.DB.GetRuntimeRoute(ctx, vm.RuntimeInstanceID)
	if err != nil {
		return nil, "", err
	}
	a, err := e.ForBinding(registry.Binding{WorkerID: route.WorkerID, LocalInstanceID: route.LocalID(),
		RuntimeInstanceID: route.InstanceID, RuntimeBundleID: route.BundleID})
	return a, route.BundleID, err
}

func (j *Job) releaseMachineCheckpoints(ctx context.Context) error {
	catalog := snapshots.Catalog{DB: j.DB}
	points, err := catalog.ListCheckpoints(ctx, j.Op.MachineID)
	if err != nil {
		return err
	}
	for _, point := range points {
		if err := j.reserveCheckpointRelease(ctx, point); err != nil {
			return err
		}
		worker, err := j.StatePointReleaseWorker(ctx, point)
		if err != nil {
			return err
		}
		if err := worker.ReleaseStatePoint(ctx, point.VM.RuntimeCaptureID, point.Hash, point.VM.OperationID, point.VM.RuntimeBundleID); err != nil {
			return err
		}
		if err := j.markReleasedMachineCheckpoint(ctx, point.ID); err != nil {
			return err
		}
	}
	return nil
}

func (j *Job) reserveCheckpointRelease(ctx context.Context, point snapshots.Snapshot) error {
	if point.MachineID != j.Op.MachineID {
		return registry.ErrConflict
	}
	return j.StageApply(ctx, "release_machine_checkpoint", "absent", func(ctx context.Context, tx *sql.Tx) error {
		if point.State == "deleting" {
			var own bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM snapshot_pins
				WHERE snapshot_id=? AND owner_kind='delete' AND owner_id=?)`, point.ID, j.Op.ID).Scan(&own); err != nil {
				return err
			}
			if !own {
				return registry.ErrOperationActive
			}
			return nil
		}
		res, err := tx.ExecContext(ctx, `UPDATE snapshots SET state='deleting',revision=revision+1
			WHERE id=? AND source_machine_id=? AND revision=? AND state='ready'`, point.ID, j.Op.MachineID, point.Revision)
		if err != nil {
			return err
		}
		if count, err := res.RowsAffected(); err != nil || count != 1 {
			if err != nil {
				return err
			}
			return registry.ErrRevision
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO snapshot_pins VALUES(?,'delete',?,?)`, point.ID, j.Op.ID, j.Op.UpdatedAt.UnixMilli())
		return err
	})
}

func (j *Job) markReleasedMachineCheckpoint(ctx context.Context, id string) error {
	return j.StageApply(ctx, "release_machine_checkpoint", "absent", func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE snapshots SET state='deleted',revision=revision+1
			WHERE id=? AND source_machine_id=? AND state='deleting' AND EXISTS(SELECT 1 FROM snapshot_pins
				WHERE snapshot_id=? AND owner_kind='delete' AND owner_id=?)`, id, j.Op.MachineID, id, j.Op.ID)
		if err != nil {
			return err
		}
		if count, err := res.RowsAffected(); err != nil || count != 1 {
			if err != nil {
				return err
			}
			return registry.ErrRevision
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM snapshot_pins WHERE snapshot_id=?", id); err != nil {
			return err
		}
		return registry.AppendEvent(ctx, tx, "snapshot", j.Op.MachineID, j.Op.ID, map[string]string{"snapshot_id": id, "state": "deleted"}, false)
	})
}
