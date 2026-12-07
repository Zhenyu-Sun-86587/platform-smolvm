package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
	"sandbox-platform/internal/volumes"
)

const machineBackupURL = "/v1/machines/{machine}/backups"

const (
	machineBackupFull = "statepoint"
	machineBackupDisk = "disk"
)

type machineBackup struct {
	ID                string                  `json:"backup_id"`
	MachineID         string                  `json:"machine_id"`
	OperationID       string                  `json:"operation_id"`
	Kind              string                  `json:"kind"`
	State             string                  `json:"state"`
	Trigger           string                  `json:"trigger"`
	IncludesRAM       bool                    `json:"includes_ram"`
	Disks             []snapshots.CaptureDisk `json:"disks,omitempty"`
	CreatedAt         time.Time               `json:"created_at"`
	FinishedAt        *time.Time              `json:"finished_at,omitempty"`
	SnapshotID        string                  `json:"snapshot_id,omitempty"`
	Revision          int64                   `json:"revision"`
	DeleteOperationID string                  `json:"delete_operation_id,omitempty"`
	Failure           json.RawMessage         `json:"failure,omitempty"`
	Remote            *offsiteDiskBackup      `json:"remote,omitempty"`
}

const machineBackupProjection = `SELECT b.id,b.machine_id,b.operation_id,b.kind,
	CASE WHEN d.state='succeeded' THEN 'deleted' WHEN d.state IN ('queued','dispatching','observing','recovery_required') THEN 'deleting'
	WHEN o.state='succeeded' THEN 'ready' ELSE o.state END,b.trigger,o.created_at,o.updated_at,o.state,
	COALESCE(b.snapshot_id,''),COALESCE(s.revision,1),COALESCE(b.delete_operation_id,''),
	COALESCE(o.error_json,'null'),
	COALESCE(CASE WHEN b.kind='disk' THEN json_extract(o.result_json,'$.disks')
		ELSE json_extract(s.manifest_json,'$.captured_scope.disks') END,'[]'),
	COALESCE(json_extract(o.result_json,'$.remote'),'null')
	FROM machine_backups b JOIN operations o ON o.id=b.operation_id
	LEFT JOIN operations d ON d.id=b.delete_operation_id LEFT JOIN snapshots s ON s.id=b.snapshot_id`

func scanMachineBackup(row interface{ Scan(...any) error }) (machineBackup, error) {
	var b machineBackup
	var created, last int64
	var failure, disks, operationState, remote string
	err := row.Scan(&b.ID, &b.MachineID, &b.OperationID, &b.Kind, &b.State, &b.Trigger, &created, &last, &operationState,
		&b.SnapshotID, &b.Revision, &b.DeleteOperationID, &failure, &disks, &remote)
	if err != nil {
		return b, err
	}
	b.IncludesRAM = b.Kind == machineBackupFull
	b.CreatedAt = time.UnixMilli(created).UTC()
	if operationState == registry.Succeeded || operationState == registry.Failed || operationState == registry.Cancelled {
		finished := time.UnixMilli(last).UTC()
		b.FinishedAt = &finished
	}
	if failure != "null" {
		b.Failure = json.RawMessage(failure)
	}
	if err := json.Unmarshal([]byte(disks), &b.Disks); err != nil {
		return b, err
	}
	return b, json.Unmarshal([]byte(remote), &b.Remote)
}

func getMachineBackup(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, machine, id string) (machineBackup, error) {
	return scanMachineBackup(db.QueryRowContext(ctx, machineBackupProjection+" WHERE b.machine_id=? AND b.id=?", machine, id))
}

func (s *Server) machineBackupRoutes() {
	s.route("GET "+machineBackupURL, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		machine := r.PathValue("machine")
		if err := s.backupReadMachine(r.Context(), p, machine); err != nil {
			return err
		}
		rows, err := s.DB.ReadDB().QueryContext(r.Context(), machineBackupProjection+` WHERE b.machine_id=?
			AND (d.state IS NULL OR d.state!='succeeded') ORDER BY o.created_at DESC,b.id DESC`, machine)
		if err != nil {
			return err
		}
		defer rows.Close()
		items := []machineBackup{}
		for rows.Next() {
			item, err := scanMachineBackup(rows)
			if err != nil {
				return err
			}
			items = append(items, item)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return list(w, r, items, func(b machineBackup) string { return b.ID })
	})
	s.route("GET "+machineBackupURL+"/{backup}", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		machine := r.PathValue("machine")
		if err := s.backupReadMachine(r.Context(), p, machine); err != nil {
			return err
		}
		item, err := getMachineBackup(r.Context(), s.DB.ReadDB(), machine, r.PathValue("backup"))
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, item)
	})
	s.Extra[rt.DiskBackupOperation] = s.driveMachineDiskBackup
	s.route("POST "+machineBackupURL, s.triggerMachineBackup)
	s.route("DELETE "+machineBackupURL+"/{backup}", s.deleteMachineBackup)
	s.route("POST "+machineBackupURL+"/{backup}/restore", s.restoreMachineBackup)
	s.machineBackupScheduleRoutes()
}

func (s *Server) backupReadMachine(ctx context.Context, p auth.Principal, machine string) error {
	if err := p.Authorize(auth.ActionRead, machine); err != nil {
		return err
	}
	current, err := s.DB.GetMachine(ctx, machine)
	if err == nil && current.DeletedAt != nil {
		err = registry.ErrNotFound
	}
	return err
}

type machineBackupRequest struct {
	Kind               string `json:"kind"`
	ExpectedGeneration int64  `json:"expected_generation"`
	Purpose            string `json:"purpose"`
	ManagedAutomations *bool  `json:"managed_automations,omitempty"`
}

func (s *Server) triggerMachineBackup(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine := r.PathValue("machine")
	if err := p.Authorize(auth.ActionManage, machine); err != nil {
		return err
	}
	var body struct {
		Kind               string `json:"kind"`
		ExpectedGeneration int64  `json:"expected_generation"`
	}
	if err := decode(r, &body); err != nil {
		return err
	}
	if body.ExpectedGeneration < 1 {
		return registry.ErrInvalid
	}
	if body.Kind == "" {
		body.Kind = machineBackupFull
	}
	if body.Kind != machineBackupFull && body.Kind != machineBackupDisk {
		return registry.ErrInvalid
	}
	expected, err := revision(r)
	if err != nil {
		return err
	}
	env := envelope(r, p, body)
	now := time.Now().UTC()
	var op registry.Operation
	if body.Kind == machineBackupDisk {
		op, err = s.acceptMachineDiskBackup(r.Context(), env, machine, expected, machineDiskBackupCommand{
			Action: rt.DiskBackupCapture, ExpectedGeneration: body.ExpectedGeneration,
		}, now, nil)
	} else {
		op, err = s.acceptMachineBackup(r.Context(), env, machine, expected, body.ExpectedGeneration, now, nil)
	}
	if err != nil {
		return err
	}
	return writeMachineBackupOperation(w, op)
}

func machineDiskBackupUnavailable() error {
	return &rt.CapabilityError{Capability: rt.DiskBackupOperation, Status: rt.Capability{
		Status: "unsupported", ReasonCode: "DISK_BACKUP_RUNTIME_UNAVAILABLE",
		Message: "This Worker cannot capture and cold-restore an in-place disk backup.",
	}}
}

func machineBackupID(opID string) string { return "backup_" + opID }

func (s *Server) acceptMachineBackup(ctx context.Context, env registry.MutationRequest, machine string, revision, generation int64,
	now time.Time, schedule *scheduledMachineBackup) (registry.Operation, error) {
	managedAutomations := false
	body := machineBackupRequest{Kind: machineBackupFull, ExpectedGeneration: generation, Purpose: "recovery", ManagedAutomations: &managedAutomations}
	trigger := "manual"
	if schedule != nil {
		trigger = "schedule"
	}
	job := registry.AcceptRequest{
		Kind: rt.VMSnapshot, MachineID: machine, Heavy: true, ExpectedRevision: revision, ExpectedGeneration: generation,
		PrincipalID: env.PrincipalID, CredentialID: env.CredentialID, Epoch: env.Epoch, Key: env.Key, Scope: env.Scope, IdempotencyOrganizationID: env.OrganizationID,
		Request: lifecycle.JSON(body), AdmitRuntime: s.AdmitRuntime,
		OnAccepted: func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
			if err := updateMachineBackupDue(ctx, tx, machine, now, schedule); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO machine_backups(id,machine_id,operation_id,kind,trigger)
				VALUES(?,?,?,?,?)`, machineBackupID(op.ID), machine, op.ID, body.Kind, trigger)
			return err
		},
	}
	// The keyed ledger returns the original operation even after the machine
	// revision advances. Resolve measured capability only for a new intent.
	if err := s.backupOperationAdmission(ctx, env, machine, rt.VMSnapshot); err != nil {
		return registry.Operation{}, err
	}
	op, _, err := s.DB.Accept(ctx, job)
	return op, err
}

func (s *Server) backupOperationAdmission(ctx context.Context, env registry.MutationRequest, machine, kind string) error {
	var exists bool
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM idempotency WHERE control_epoch=? AND
		principal_id=? AND scope=? AND key=?)`, env.Epoch, env.PrincipalID, env.StorageScope(), env.Key).Scan(&exists)
	if err != nil || exists {
		return err
	}
	return s.machineStatePointProfile(ctx, machine, kind)
}

func (s *Server) rejectRollbackWithWritableProductVolumes(ctx context.Context, machine string, policy rt.VolumeRestorePolicy) error {
	if policy != rt.RestoreCloneConflicts {
		return nil
	}
	m, err := s.DB.GetMachine(ctx, machine)
	if err != nil || m.CurrentBinding == nil {
		return err
	}
	b := *m.CurrentBinding
	if b.RuntimeInstanceID == "" || b.RuntimeBundleID == "" || b.RuntimeInstanceObjectID == "" {
		return nil
	}
	disks, err := volumes.LaunchDisks(ctx, s.DB.ReadDB(), machine, b.RuntimeInstanceObjectID,
		rt.VolumeRoute{RuntimeInstanceID: b.RuntimeInstanceID, RuntimeBundleID: b.RuntimeBundleID})
	if err != nil {
		if errors.Is(err, registry.ErrConflict) {
			return nil
		}
		return err
	}
	for _, disk := range disks {
		if !disk.ReadOnly {
			return &lifecycle.Failure{
				Code:    "VOLUME_ROLLBACK_UNSUPPORTED",
				Message: "in-place rollback with attached writable volumes requires restoring to a new machine or detaching writable volumes first",
			}
		}
	}
	return nil
}

func writeMachineBackupOperation(w http.ResponseWriter, op registry.Operation) error {
	w.Header().Set("Location", "/v1/operations/"+op.ID)
	return write(w, http.StatusAccepted, op)
}

func (s *Server) restoreMachineBackup(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine, id := r.PathValue("machine"), r.PathValue("backup")
	if err := p.Authorize(auth.ActionManage, machine); err != nil {
		return err
	}
	var body struct {
		ExpectedGeneration int64 `json:"expected_generation"`
		Confirm            bool  `json:"confirm"`
	}
	if err := decode(r, &body); err != nil {
		return err
	}
	if !body.Confirm || body.ExpectedGeneration < 1 {
		return fmt.Errorf("%w: in-place restore requires confirm and the observed generation", registry.ErrInvalid)
	}
	item, err := getMachineBackup(r.Context(), s.DB.ReadDB(), machine, id)
	if err != nil {
		return err
	}
	if item.Kind == machineBackupDisk {
		expected, err := revision(r)
		if err != nil {
			return err
		}
		op, err := s.acceptMachineDiskBackup(r.Context(), envelope(r, p, body), machine, expected, machineDiskBackupCommand{
			Action: rt.DiskBackupRestore, BackupID: id, ExpectedGeneration: body.ExpectedGeneration,
		}, time.Now().UTC(), nil)
		if err != nil {
			return err
		}
		return writeMachineBackupOperation(w, op)
	}
	if item.SnapshotID == "" {
		return registry.ErrOperationState
	}
	request := struct {
		SnapshotID          string                 `json:"snapshot_id"`
		ExpectedGeneration  int64                  `json:"expected_generation"`
		VolumeRestorePolicy rt.VolumeRestorePolicy `json:"volume_restore_policy"`
		MachineBackupID     string                 `json:"machine_backup_id"`
		Confirm             bool                   `json:"confirm"`
	}{item.SnapshotID, body.ExpectedGeneration, rt.RestoreCloneConflicts, id, body.Confirm}
	if err := s.backupOperationAdmission(r.Context(), envelope(r, p, request), machine, rt.VMRollback); err != nil {
		return err
	}
	if err := s.rejectRollbackWithWritableProductVolumes(r.Context(), machine, request.VolumeRestorePolicy); err != nil {
		return err
	}
	return s.accept(w, r, p, request, registry.AcceptRequest{
		Kind: rt.VMRollback, MachineID: machine, Heavy: true, ExpectedGeneration: body.ExpectedGeneration,
		OnAccepted: func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
			current, err := getMachineBackup(ctx, tx, machine, id)
			if err != nil {
				return err
			}
			if current.State != "ready" || current.SnapshotID != item.SnapshotID {
				return registry.ErrOperationState
			}
			return snapshots.PinLocal(ctx, tx, item.SnapshotID, op.ID)
		},
	})
}

func (s *Server) deleteMachineBackup(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine, id := r.PathValue("machine"), r.PathValue("backup")
	if err := p.Authorize(auth.ActionManage, machine); err != nil {
		return err
	}
	var body struct{}
	if err := decode(r, &body); err != nil {
		return err
	}
	expected, err := revision(r)
	if err != nil {
		return err
	}
	item, err := getMachineBackup(r.Context(), s.DB.ReadDB(), machine, id)
	if err != nil {
		return err
	}
	env := envelope(r, p, body)
	op, err := s.acceptMachineBackupDelete(r.Context(), env, item, expected, nil)
	if err != nil {
		return err
	}
	return writeMachineBackupOperation(w, op)
}

func (s *Server) acceptMachineBackupDelete(ctx context.Context, env registry.MutationRequest, item machineBackup, revision int64, retentionAt *time.Time) (registry.Operation, error) {
	if item.Kind == machineBackupDisk {
		return s.acceptMachineDiskBackup(ctx, env, item.MachineID, revision, machineDiskBackupCommand{
			Action: rt.DiskBackupDelete, BackupID: item.ID,
		}, time.Now().UTC(), retentionAt)
	}
	var empty registry.Operation
	if item.SnapshotID == "" {
		return empty, registry.ErrOperationState
	}
	var route rt.BundleRoute
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT v.runtime_instance_id,v.runtime_bundle_id
		FROM vm_snapshot_provenance v WHERE v.snapshot_id=?`, item.SnapshotID).Scan(&route.InstanceID, &route.BundleID)
	if err != nil {
		return empty, err
	}
	request := struct {
		ID                string `json:"snapshot_id"`
		Revision          int64  `json:"revision"`
		MachineBackupID   string `json:"machine_backup_id"`
		RuntimeInstanceID string `json:"runtime_instance_id"`
		RuntimeBundleID   string `json:"runtime_bundle_id"`
	}{item.SnapshotID, revision, item.ID, route.InstanceID, route.BundleID}
	op, _, err := s.DB.Accept(ctx, registry.AcceptRequest{
		Kind: rt.VMSnapshotDelete, MachineID: item.MachineID, Request: lifecycle.JSON(request), Scope: env.Scope, IdempotencyOrganizationID: env.OrganizationID, Epoch: env.Epoch,
		Key: env.Key, PrincipalID: env.PrincipalID, CredentialID: env.CredentialID,
		AdmitRuntime: s.AdmitRuntime,
		OnAccepted: func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
			current, err := getMachineBackup(ctx, tx, item.MachineID, item.ID)
			if err != nil {
				return err
			}
			if current.State != "ready" || current.SnapshotID != item.SnapshotID {
				return registry.ErrOperationState
			}
			if revision != current.Revision {
				return registry.ErrRevision
			}
			if retentionAt != nil {
				var due bool
				err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machine_backup_schedules
					WHERE machine_id=? AND ? <= ? - retention_seconds * 1000)`,
					item.MachineID, current.FinishedAt.UnixMilli(), retentionAt.UnixMilli()).Scan(&due)
				if err != nil {
					return err
				}
				if !due {
					return registry.ErrRevision
				}
			}
			var pinned bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM snapshot_pins WHERE snapshot_id=?
				AND NOT (owner_kind='machine_backup' AND owner_id=?))`, current.SnapshotID, item.ID).Scan(&pinned)
			if err != nil {
				return err
			}
			if pinned {
				return &lifecycle.Failure{Code: "DEPENDENCY_BLOCKED", Message: "A restore, reader, or dependent resource still references this backup."}
			}
			_, err = tx.ExecContext(ctx, "UPDATE machine_backups SET delete_operation_id=? WHERE id=?", op.ID, item.ID)
			return err
		},
	})
	return op, err
}

func noMachineBackupWork(err error) bool {
	return errors.Is(err, registry.ErrOperationActive) || errors.Is(err, registry.ErrOperationState) ||
		errors.Is(err, registry.ErrConflict) || errors.Is(err, registry.ErrRevision) || errors.Is(err, registry.ErrNotFound) ||
		errors.Is(err, sql.ErrNoRows)
}
