package registry

import (
	"context"
	"database/sql"
	"time"
)

// ClearStoppedExecutionActivity is called only after the Worker proves the
// stopped binding and writer fence for this exact incarnation.
func ClearStoppedExecutionActivity(ctx context.Context, tx *sql.Tx, b Binding, taskReason, leaseReason string) error {
	return clearExecutionActivity(ctx, tx, b, "interrupted", taskReason, leaseReason)
}

func clearExecutionActivity(ctx context.Context, tx *sql.Tx, b Binding, taskState, taskReason, leaseReason string) error {
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET state=?,observed_at=?,result_json=
		json_set(COALESCE(result_json,'{}'),'$.state',?,'$.reason',?,'$.observed_at',?)
		WHERE machine_id=? AND binding_generation=? AND task_namespace=?
		AND state NOT IN ('succeeded','failed','cancelled','interrupted',?)`,
		taskState, now.UnixMilli(), taskState, taskReason, now.Format(time.RFC3339Nano), b.MachineID, b.Generation, b.TaskNamespace, taskState); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE exec_sessions SET state='lost',last_observed_at=? WHERE binding_id=?
		AND state NOT IN ('failed','exited','done','lost','closed','session_lost')`, now.UnixMilli(), b.ID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE leases SET state='released',revision=revision+1,release_reason=?
		WHERE machine_id=? AND binding_generation=? AND state!='released'
		AND (worker_revision IS NULL OR incarnation_id=? AND execution_epoch=?)`,
		leaseReason, b.MachineID, b.Generation, b.IncarnationID, b.ExecutionEpoch)
	return err
}

func retireStoppedExecution(ctx context.Context, tx *sql.Tx, b Binding, reason string) error {
	if _, err := tx.ExecContext(ctx, "UPDATE machines SET desired_power='stopped' WHERE id=? AND current_binding_id=?",
		b.MachineID, b.ID); err != nil {
		return err
	}
	taskState := "unknown"
	if reason == ReasonOOMPressureEvicted {
		taskState = "interrupted"
	}
	if err := clearExecutionActivity(ctx, tx, b, taskState, reason, reason); err != nil {
		return err
	}
	// Release only settled single-machine admissions and already proved access
	// wake admissions. Shared batch reservations and unknown sends stay fenced
	// until their own reconciliation.
	if _, err := tx.ExecContext(ctx, `UPDATE placement_reservations AS r SET phase='released',updated_at=?
		WHERE r.worker_id=? AND r.runtime_instance_id=? AND r.bundle_id=?
		AND r.phase IN ('dispatch_started','unknown','admitted','covered') AND EXISTS (
			SELECT 1 FROM operations o WHERE o.id=r.operation_id AND o.binding_id=? AND o.binding_generation=?
			AND o.kind IN ('create','start') AND o.state IN ('succeeded','failed') AND o.effect='applied'
		)`, time.Now().UnixMilli(), b.WorkerID, b.RuntimeInstanceID, b.RuntimeBundleID, b.ID, b.Generation); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE worker_access_wake_holds SET phase='released'
		WHERE binding_id=? AND worker_id=? AND runtime_instance_id=? AND bundle_id=? AND instance_id=?
		AND execution_epoch<? AND native_operation_id IS NOT NULL AND phase IN ('unknown','covered')`,
		b.ID, b.WorkerID, b.RuntimeInstanceID, b.RuntimeBundleID, b.RuntimeInstanceObjectID, b.ExecutionEpoch)
	return err
}
