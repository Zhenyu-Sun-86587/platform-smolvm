package platformapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/backups"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

type scheduledMachineBackup struct {
	backups.MachineScheduleSpec
	machine  string
	revision int64
	due      int64
}

const machineBackupScheduleProjection = `SELECT machine_id,revision,COALESCE(interval_seconds,0),COALESCE(cron,''),
	retention_seconds,next_at FROM machine_backup_schedules`

func scanMachineBackupSchedule(row interface{ Scan(...any) error }) (scheduledMachineBackup, error) {
	var v scheduledMachineBackup
	err := row.Scan(&v.machine, &v.revision, &v.IntervalSeconds, &v.Cron, &v.RetentionSeconds, &v.due)
	return v, err
}

func (v scheduledMachineBackup) public() backups.MachineSchedule {
	at := time.UnixMilli(v.due).UTC()
	return backups.MachineSchedule{MachineScheduleSpec: v.MachineScheduleSpec, Enabled: true, Revision: v.revision, NextAt: &at}
}

func (s *Server) machineBackupScheduleRoutes() {
	path := machineBackupURL + "/schedule"
	s.route("GET "+path, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		machine := r.PathValue("machine")
		if err := s.backupReadMachine(r.Context(), p, machine); err != nil {
			return err
		}
		record, err := scanMachineBackupSchedule(s.DB.ReadDB().QueryRowContext(r.Context(), machineBackupScheduleProjection+" WHERE machine_id=?", machine))
		if errors.Is(err, sql.ErrNoRows) {
			return write(w, http.StatusOK, backups.MachineSchedule{})
		}
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, record.public())
	})
	s.route("PUT "+path, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		machine := r.PathValue("machine")
		if err := p.Authorize(auth.ActionManage, machine); err != nil {
			return err
		}
		var v backups.MachineScheduleSpec
		if err := decode(r, &v); err != nil {
			return err
		}
		if err := v.Normalize(); err != nil {
			return err
		}
		now := time.Now().UTC()
		due, err := v.Next(now)
		if err != nil {
			return err
		}
		err = s.mutate(w, r, p, v, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			if err := requireBackupScheduleMachine(ctx, tx, machine); err != nil {
				return registry.MutationResult{}, err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO machine_backup_schedule_overrides(machine_id) VALUES(?) ON CONFLICT DO NOTHING", machine); err != nil {
				return registry.MutationResult{}, err
			}
			var nextRevision int64
			err := tx.QueryRowContext(ctx, `INSERT INTO machine_backup_schedules
				(machine_id,revision,interval_seconds,cron,retention_seconds,next_at) VALUES(?,1,NULLIF(?,0),NULLIF(?,''),?,?)
				ON CONFLICT(machine_id) DO UPDATE SET revision=machine_backup_schedules.revision+1,
				interval_seconds=excluded.interval_seconds,cron=excluded.cron,retention_seconds=excluded.retention_seconds,
				next_at=excluded.next_at RETURNING revision`, machine, v.IntervalSeconds, v.Cron, v.RetentionSeconds, due.UnixMilli()).Scan(&nextRevision)
			return registry.MutationResult{Response: lifecycle.JSON(backups.MachineSchedule{MachineScheduleSpec: v, Enabled: true, Revision: nextRevision, NextAt: &due})}, err
		})
		if err == nil {
			s.DB.Notify("events")
		}
		return err
	})
	s.route("DELETE "+path, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		machine := r.PathValue("machine")
		if err := p.Authorize(auth.ActionManage, machine); err != nil {
			return err
		}
		var body struct{}
		if err := decode(r, &body); err != nil {
			return err
		}
		err := s.mutate(w, r, p, body, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			if err := requireBackupScheduleMachine(ctx, tx, machine); err != nil {
				return registry.MutationResult{}, err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO machine_backup_schedule_overrides(machine_id) VALUES(?) ON CONFLICT DO NOTHING", machine); err != nil {
				return registry.MutationResult{}, err
			}
			_, err := tx.ExecContext(ctx, "DELETE FROM machine_backup_schedules WHERE machine_id=?", machine)
			return registry.MutationResult{Response: lifecycle.JSON(backups.MachineSchedule{})}, err
		})
		if err == nil {
			s.DB.Notify("events")
		}
		return err
	})
}

func requireBackupScheduleMachine(ctx context.Context, tx *sql.Tx, machine string) error {
	var exists bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM machines WHERE id=? AND deleted_at IS NULL)", machine).Scan(&exists)
	if err != nil {
		return err
	}
	if !exists {
		return registry.ErrNotFound
	}
	return nil
}

func updateMachineBackupDue(ctx context.Context, tx *sql.Tx, machine string, now time.Time, observed *scheduledMachineBackup) error {
	current, err := scanMachineBackupSchedule(tx.QueryRowContext(ctx, machineBackupScheduleProjection+" WHERE machine_id=?", machine))
	if observed == nil && (errors.Is(err, sql.ErrNoRows) || err == nil && current.IntervalSeconds == 0) {
		return nil
	}
	if observed != nil && errors.Is(err, sql.ErrNoRows) {
		return registry.ErrRevision
	}
	if err != nil {
		return err
	}
	if observed != nil && (current.revision != observed.revision || current.due != observed.due || current.due > now.UnixMilli()) {
		return registry.ErrRevision
	}
	due, err := current.Next(now)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE machine_backup_schedules SET next_at=? WHERE machine_id=?", due.UnixMilli(), machine)
	return err
}

// ReconcileMachineBackups is called by the existing installation backup loop.
// The supplied UTC clock drives both admission windows and retention.
func (s *Server) ReconcileMachineBackups(ctx context.Context, now time.Time, retention bool) error {
	control, err := s.DB.Control(ctx)
	if err != nil || control.Maintenance {
		return err
	}
	if retention {
		if _, err := s.DB.DB().ExecContext(ctx, "DELETE FROM saved_file_views WHERE expires_at<=?", now.UnixMilli()); err != nil {
			return err
		}
	}
	rows, err := s.DB.ReadDB().QueryContext(ctx, machineBackupScheduleProjection+` WHERE next_at<=?
		AND EXISTS(SELECT 1 FROM machines WHERE id=machine_id AND deleted_at IS NULL)
		ORDER BY next_at,machine_id`, now.UnixMilli())
	if err != nil {
		return err
	}
	due := []scheduledMachineBackup{}
	for rows.Next() {
		record, err := scanMachineBackupSchedule(rows)
		if err != nil {
			rows.Close()
			return err
		}
		due = append(due, record)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if len(due) == 0 && !retention {
		return nil
	}
	owner, err := s.DB.OwnerID(ctx)
	if err != nil {
		return err
	}
	var allErrors error
	for _, record := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		machine, err := s.DB.GetMachine(ctx, record.machine)
		if err == nil && machine.DeletedAt == nil && machine.CurrentBinding != nil && !machine.CurrentBinding.BundleRoute().Legacy() && machine.ActiveOperationID == "" {
			env := registry.MutationRequest{PrincipalID: owner, Epoch: control.ControlEpoch,
				Key: fmt.Sprintf("schedule-%d-%d", record.revision, record.due), Scope: "POST /internal/machine-backups/" + record.machine}
			_, err = s.acceptMachineBackup(ctx, env, record.machine, machine.Revision, machine.BindingGeneration, now, &record)
		}
		if err != nil && !noMachineBackupWork(err) {
			allErrors = errors.Join(allErrors, err)
		}
	}
	if retention {
		allErrors = errors.Join(allErrors, s.retireMachineBackups(ctx, now, owner, control.ControlEpoch),
			s.reconcileSnapshotVersionRetention(ctx, now, owner, control.ControlEpoch))
	}
	return allErrors
}

func (s *Server) retireMachineBackups(ctx context.Context, now time.Time, owner, epoch string) error {
	rows, err := s.DB.ReadDB().QueryContext(ctx, machineBackupProjection+`
		JOIN machine_backup_schedules sch ON sch.machine_id=b.machine_id
		JOIN machines target ON target.id=b.machine_id AND target.deleted_at IS NULL
		WHERE o.state='succeeded' AND (b.kind='disk' OR s.state='ready') AND (d.state IS NULL OR d.state IN ('failed','cancelled'))
		AND o.updated_at <= ? - (sch.retention_seconds * 1000)
		AND NOT EXISTS(SELECT 1 FROM snapshot_pins p WHERE p.snapshot_id=s.id AND NOT (p.owner_kind='machine_backup' AND p.owner_id=b.id))
		ORDER BY o.updated_at,b.id`, now.UnixMilli())
	if err != nil {
		return err
	}
	finished := []machineBackup{}
	for rows.Next() {
		item, err := scanMachineBackup(rows)
		if err != nil {
			rows.Close()
			return err
		}
		finished = append(finished, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var allErrors error
	for _, item := range finished {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		env := registry.MutationRequest{PrincipalID: owner, Epoch: epoch,
			Key: fmt.Sprintf("retention-%d-%s", item.Revision, item.DeleteOperationID), Scope: "DELETE /internal/machine-backups/" + item.ID}
		_, err = s.acceptMachineBackupDelete(ctx, env, item, item.Revision, &now)
		if err != nil && !noMachineBackupWork(err) {
			allErrors = errors.Join(allErrors, err)
		}
	}
	return allErrors
}
