package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"sandbox-platform/internal/backups"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func setInheritedBackupSchedules(ctx context.Context, tx *sql.Tx, org string, raw json.RawMessage) error {
	eligible := `SELECT own.machine_id FROM machine_ownership own JOIN machines m ON m.id=own.machine_id
		WHERE own.organization_id=? AND m.deleted_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM machine_backup_schedule_overrides WHERE machine_id=own.machine_id)`
	if len(raw) == 0 {
		_, err := tx.ExecContext(ctx, "DELETE FROM machine_backup_schedules WHERE machine_id IN ("+eligible+")", org)
		return err
	}
	var spec backups.MachineScheduleSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return err
	}
	due, err := spec.Next(time.Now())
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO machine_backup_schedules(machine_id,revision,interval_seconds,cron,retention_seconds,next_at)
		SELECT eligible.machine_id,1,NULLIF(?,0),NULLIF(?,''),?,? FROM (`+eligible+`) eligible WHERE true
		ON CONFLICT(machine_id) DO UPDATE SET revision=machine_backup_schedules.revision+1,
		interval_seconds=excluded.interval_seconds,cron=excluded.cron,retention_seconds=excluded.retention_seconds,next_at=excluded.next_at`,
		spec.IntervalSeconds, spec.Cron, spec.RetentionSeconds, due.UnixMilli(), org)
	return err
}

func withOrganizationBackupDefaults(req *registry.AcceptRequest) {
	switch req.Kind {
	case "create", "restore", rt.VMRestore, "fork", "branch", "clone", rt.IndependentFork, rt.ForkBatch:
	default:
		return
	}
	prior := req.OnAccepted
	req.OnAccepted = func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
		if prior != nil {
			if err := prior(ctx, tx, op); err != nil {
				return err
			}
		}
		machine := op.MachineID
		if len(op.Children) != 0 {
			machine = op.Children[0].MachineID
		}
		own, err := registry.MachineOwnershipTx(ctx, tx, machine)
		if errors.Is(err, registry.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		defaults, err := registry.OrganizationDefaultsTx(ctx, tx, own.OrganizationID)
		if err != nil || len(defaults.BackupSchedule) == 0 {
			return err
		}
		var spec backups.MachineScheduleSpec
		if err := json.Unmarshal(defaults.BackupSchedule, &spec); err != nil {
			return err
		}
		due, err := spec.Next(op.CreatedAt)
		if err != nil {
			return err
		}
		machines := []string{op.MachineID}
		if len(op.Children) != 0 {
			machines = make([]string, 0, len(op.Children))
			for _, child := range op.Children {
				machines = append(machines, child.MachineID)
			}
		}
		for _, id := range machines {
			if _, err := tx.ExecContext(ctx, `INSERT INTO machine_backup_schedules
				(machine_id,revision,interval_seconds,cron,retention_seconds,next_at) VALUES(?,1,NULLIF(?,0),NULLIF(?,''),?,?)`,
				id, spec.IntervalSeconds, spec.Cron, spec.RetentionSeconds, due.UnixMilli()); err != nil {
				return err
			}
		}
		return nil
	}
}
