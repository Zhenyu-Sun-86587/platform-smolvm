package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/snapshots"
	"sandbox-platform/internal/storage"
)

type machineDiskBackupCommand struct {
	Action             string `json:"action"`
	BackupID           string `json:"backup_id,omitempty"`
	ExpectedGeneration int64  `json:"expected_generation,omitempty"`
}

type machineDiskBackupAttempt struct {
	rt.DiskBackupRequest
	BindingID string
	Live      bool
}

type offsiteDiskBackup struct {
	storage.Commit
	WorkerManifestDigest string `json:"worker_manifest_digest"`
}

type diskBackupExecution struct {
	rt.ExecutionRef
	Live bool `json:"live_capture,omitempty"`
}

const diskBackupAttemptProjection = `SELECT action,backup_id,source_binding_id,source_owner_epoch,source_generation,execution_json
	FROM machine_disk_backup_attempts WHERE operation_id=?`

func scanDiskBackupAttempt(row interface{ Scan(...any) error }, operationID string) (machineDiskBackupAttempt, error) {
	var attempt machineDiskBackupAttempt
	attempt.AttemptID = operationID
	var raw []byte
	err := row.Scan(&attempt.Action, &attempt.BackupID, &attempt.BindingID, &attempt.OwnerEpoch, &attempt.BindingGeneration, &raw)
	if err == nil {
		var execution diskBackupExecution
		err = json.Unmarshal(raw, &execution)
		attempt.Expected, attempt.Live = execution.ExecutionRef, execution.Live
	}
	return attempt, err
}

func (s *Server) diskBackupControl(binding registry.Binding) (rt.DiskBackupControl, error) {
	if binding.BundleRoute().Legacy() {
		return nil, machineDiskBackupUnavailable()
	}
	adapter, err := s.ForBinding(binding)
	if err != nil {
		return nil, err
	}
	control, ok := adapter.(rt.DiskBackupControl)
	if !ok {
		return nil, machineDiskBackupUnavailable()
	}
	if local, ok := adapter.(interface{ WorkerSocket() string }); ok && local.WorkerSocket() == "" {
		return nil, machineDiskBackupUnavailable()
	}
	return control, nil
}

func (s *Server) machineDiskBackupCapability(binding registry.Binding) rt.Capability {
	_, err := s.diskBackupControl(binding)
	if err == nil && binding.PowerState == registry.PowerRunning {
		err = s.checkLiveDiskBackupStorage(binding)
	}
	if err == nil {
		return rt.Capability{Status: "supported", Supported: true}
	}
	var unavailable *lifecycle.Failure
	if errors.As(err, &unavailable) {
		return rt.Capability{Status: "unsupported", ReasonCode: unavailable.Code, Message: unavailable.Message}
	}
	var capability *rt.CapabilityError
	if errors.As(err, &capability) {
		return capability.Status
	}
	return rt.Capability{Status: "unknown", ReasonCode: "CAPABILITY_NOT_VERIFIED"}
}

func (s *Server) acceptMachineDiskBackup(ctx context.Context, env registry.MutationRequest, machine string, revision int64,
	command machineDiskBackupCommand, now time.Time, retentionAt *time.Time) (registry.Operation, error) {
	job := registry.AcceptRequest{
		Kind: rt.DiskBackupOperation, MachineID: machine, Heavy: true, ExpectedGeneration: command.ExpectedGeneration,
		PrincipalID: env.PrincipalID, CredentialID: env.CredentialID, Epoch: env.Epoch, Key: env.Key, Scope: env.Scope, IdempotencyOrganizationID: env.OrganizationID,
		Request: lifecycle.JSON(command),
		AdmitRuntime: func(route rt.BundleRoute, _ string) error {
			// Delete routes back to the original Worker that pinned the disks.
			if command.Action == rt.DiskBackupDelete {
				return nil
			}
			_, err := s.diskBackupControl(registry.Binding{WorkerID: route.WorkerID, RuntimeInstanceID: route.InstanceID,
				RuntimeBundleID: route.BundleID, LocalInstanceID: route.LocalInstanceID})
			return err
		},
		OnAccepted: func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
			if op.BundleRoute().Legacy() && command.Action != rt.DiskBackupDelete {
				return machineDiskBackupUnavailable()
			}
			return s.recordDiskBackupAttempt(ctx, tx, op, command, revision, now, retentionAt)
		},
	}
	if command.Action != rt.DiskBackupDelete {
		job.ExpectedRevision = revision
	}
	op, _, err := s.DB.Accept(ctx, job)
	return op, err
}

func requiredDiskBackupPower(action string, power registry.PowerState) error {
	if power == registry.PowerStopped || action == rt.DiskBackupCapture && power == registry.PowerRunning {
		return nil
	}
	if action == rt.DiskBackupRestore {
		return &lifecycle.Failure{Code: "DISK_BACKUP_RESTORE_REQUIRES_STOPPED", Message: "Stop the machine before restoring its disk backup."}
	}
	return &lifecycle.Failure{Code: "DISK_BACKUP_CAPTURE_REQUIRES_RUNNING_OR_STOPPED", Message: "Disk backups require a running or stopped System machine."}
}

func (s *Server) recordDiskBackupAttempt(ctx context.Context, tx *sql.Tx, op registry.Operation, command machineDiskBackupCommand,
	revision int64, now time.Time, retentionAt *time.Time) error {
	attempt := machineDiskBackupAttempt{DiskBackupRequest: rt.DiskBackupRequest{
		Action: command.Action, AttemptID: op.ID, BackupID: command.BackupID,
	}, BindingID: op.BindingID}
	switch command.Action {
	case rt.DiskBackupCapture:
		attempt.BackupID = machineBackupID(op.ID)
		if err := updateMachineBackupDue(ctx, tx, op.MachineID, now, nil); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO machine_backups(id,machine_id,operation_id,kind,trigger)
			VALUES(?,?,?,'disk','manual')`, attempt.BackupID, op.MachineID, op.ID); err != nil {
			return err
		}
	case rt.DiskBackupRestore, rt.DiskBackupDelete:
		item, err := getMachineBackup(ctx, tx, op.MachineID, command.BackupID)
		if err != nil {
			return err
		}
		if item.Kind != machineBackupDisk || item.State != "ready" {
			return registry.ErrOperationState
		}
		source, err := scanDiskBackupAttempt(tx.QueryRowContext(ctx, diskBackupAttemptProjection, item.OperationID), item.OperationID)
		if err != nil {
			return err
		}
		if source.Action != rt.DiskBackupCapture || source.BackupID != command.BackupID {
			return registry.ErrConflict
		}
		if command.Action == rt.DiskBackupDelete {
			if revision != item.Revision {
				return registry.ErrRevision
			}
			if retentionAt != nil {
				var due bool
				err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machine_backup_schedules
					WHERE machine_id=? AND ? <= ? - retention_seconds * 1000)`,
					op.MachineID, item.FinishedAt.UnixMilli(), retentionAt.UnixMilli()).Scan(&due)
				if err != nil {
					return err
				}
				if !due {
					return registry.ErrRevision
				}
			}
			if _, err := tx.ExecContext(ctx, "UPDATE machine_backups SET delete_operation_id=? WHERE id=?", op.ID, item.ID); err != nil {
				return err
			}
			attempt.BindingID, attempt.BindingGeneration = source.BindingID, source.BindingGeneration
			attempt.OwnerEpoch, attempt.Expected = source.OwnerEpoch, source.Expected
		} else if source.BindingID != op.BindingID || source.BindingGeneration != op.BindingGeneration {
			return registry.ErrGeneration
		} else {
			attempt.OwnerEpoch = source.OwnerEpoch
			attempt.Expected.InstanceID = source.Expected.InstanceID
		}
	default:
		return registry.ErrInvalid
	}

	if command.Action != rt.DiskBackupDelete {
		var expected rt.ExecutionRef
		var power registry.PowerState
		var generation, ownerEpoch int64
		var bootMode string
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(b.runtime_instance_object_id,''),COALESCE(b.incarnation_id,''),COALESCE(b.execution_epoch,0),b.power_state,
			m.binding_generation,COALESCE(m.migration_owner_epoch,m.binding_generation),COALESCE(json_extract(m.spec_json,'$.boot_mode'),'')
			FROM machines m JOIN runtime_bindings b ON b.id=m.current_binding_id
			WHERE m.id=? AND b.id=? AND m.deleted_at IS NULL AND b.generation=m.binding_generation
				AND b.status='current' AND b.worker_id=m.worker_id AND b.worker_id=?`,
			op.MachineID, op.BindingID, op.WorkerID).Scan(&expected.InstanceID, &expected.IncarnationID, &expected.ExecutionEpoch,
			&power, &generation, &ownerEpoch, &bootMode)
		if errors.Is(err, sql.ErrNoRows) {
			return registry.ErrGeneration
		}
		if err != nil {
			return err
		}
		if bootMode != string(rt.BootSystem) || expected.InstanceID == "" || expected.ExecutionEpoch < 1 {
			return machineDiskBackupUnavailable()
		}
		if generation != op.BindingGeneration ||
			(command.Action == rt.DiskBackupRestore && (ownerEpoch != attempt.OwnerEpoch || expected.InstanceID != attempt.Expected.InstanceID)) {
			return registry.ErrGeneration
		}
		if err := requiredDiskBackupPower(command.Action, power); err != nil {
			return err
		}
		attempt.Live = power == registry.PowerRunning
		if attempt.Live {
			if expected.IncarnationID == "" {
				return registry.ErrGeneration
			}
			if err := s.checkLiveDiskBackupStorage(registry.Binding{WorkerID: op.WorkerID,
				RuntimeInstanceID: op.RuntimeInstanceID, RuntimeBundleID: op.RuntimeBundleID, LocalInstanceID: op.LocalInstanceID}); err != nil {
				return err
			}
		}
		attempt.BindingGeneration, attempt.OwnerEpoch, attempt.Expected = generation, ownerEpoch, expected
	}

	_, err := tx.ExecContext(ctx, `INSERT INTO machine_disk_backup_attempts
		(operation_id,action,backup_id,source_binding_id,source_owner_epoch,source_generation,execution_json) VALUES(?,?,?,?,?,?,?)`,
		op.ID, attempt.Action, attempt.BackupID, attempt.BindingID, attempt.OwnerEpoch, attempt.BindingGeneration, lifecycle.JSON(diskBackupExecution{ExecutionRef: attempt.Expected, Live: attempt.Live}))
	return err
}

func (s *Server) driveMachineDiskBackup(ctx context.Context, j *lifecycle.Job) error {
	if j.Intent.DiskBackup != nil {
		return j.ColdStartDiskBackup(ctx)
	}
	attempt, err := scanDiskBackupAttempt(s.DB.ReadDB().QueryRowContext(ctx, diskBackupAttemptProjection, j.Op.ID), j.Op.ID)
	if err != nil {
		return err
	}
	binding := j.Binding
	var item machineBackup
	if attempt.Action != rt.DiskBackupCapture {
		item, err = getMachineBackup(ctx, s.DB.ReadDB(), j.Op.MachineID, attempt.BackupID)
		if err != nil {
			return err
		}
	}
	if attempt.Action == rt.DiskBackupDelete {
		// A cold upgrade can rewrite the binding's bundle. The capture operation
		// still records the original Worker and the bundle that owns the pin.
		source, err := s.DB.GetOperation(ctx, item.OperationID)
		if err != nil {
			return err
		}
		route, err := s.DB.GetRuntimeRoute(ctx, source.RuntimeInstanceID)
		if err != nil {
			return err
		}
		if source.BundleRoute().Owner() != route.Owner() || source.RuntimeBundleID == "" {
			return registry.ErrConflict
		}
		binding.WorkerID, binding.LocalInstanceID = route.WorkerID, route.LocalID()
		binding.RuntimeInstanceID, binding.RuntimeBundleID = route.InstanceID, route.BundleID
		if route.BundleID != source.RuntimeBundleID {
			attempt.SourceBundle = source.RuntimeBundleID
		}
	}
	control, err := s.diskBackupControl(binding)
	if err != nil {
		var unavailable *rt.CapabilityError
		if errors.As(err, &unavailable) {
			return failStorageOperation(ctx, j, unavailable.Status.ReasonCode, unavailable.Error(), nil)
		}
		return err
	}
	if j.Op.State == registry.Queued {
		if attempt.Action != rt.DiskBackupDelete {
			if err := s.verifyDiskBackupFence(ctx, j, attempt); err != nil {
				var failure *lifecycle.Failure
				if errors.As(err, &failure) {
					return failStorageOperation(ctx, j, failure.Code, failure.Message, nil)
				}
				return err
			}
		}
		if err := j.DispatchStorage(ctx, "disk_backup_dispatched"); err != nil {
			return err
		}
	}
	// Normal Stop retains the last incarnation in the platform for history.
	// The Worker RPC scopes mutations to the stopped slot at that same epoch.
	request := attempt.DiskBackupRequest
	if !attempt.Live {
		request.Expected.IncarnationID = ""
	}
	if attempt.Action == rt.DiskBackupRestore && item.Remote != nil && j.Intent.Stage != "disk_backup_remote_verified" {
		err := s.retrieveDiskBackup(ctx, binding, j.Op.ID, *item.Remote)
		if errors.Is(err, storage.ErrMissing) || errors.Is(err, storage.ErrDigest) || errors.Is(err, storage.ErrIncompatible) {
			return failStorageOperation(ctx, j, "DISK_BACKUP_REMOTE_CONTENT_INVALID", "The offsite disk backup could not be verified. The current disks were not changed.", nil)
		}
		if err != nil {
			return err
		}
		if err := j.Stage(ctx, "disk_backup_remote_verified", ""); err != nil {
			return err
		}
	}
	receipt, err := control.DiskBackup(ctx, request)
	if err != nil {
		var fault *wc.Fault
		if errors.Is(err, rt.ErrUnsupported) || errors.As(err, &fault) && (fault.Code == "E_METHOD_UNSUPPORTED" || fault.Code == "E_CAPABILITY_UNSUPPORTED") {
			return failStorageOperation(ctx, j, "DISK_BACKUP_RUNTIME_UNAVAILABLE", machineDiskBackupUnavailable().Error(), nil)
		}
		if errors.As(err, &fault) {
			switch fault.Code {
			case "E_STALE_OBSERVATION", "E_STALE_EXECUTION", "E_CONFLICT", "E_INVALID_STATE":
				return failStorageOperation(ctx, j, fault.Code, fault.Message, nil)
			}
		}
		return err
	}
	if receipt.BackupID != attempt.BackupID || receipt.AttemptID != j.Op.ID {
		return rt.ErrUnavailable
	}
	switch receipt.Phase {
	case "pending":
		return rt.ErrUnavailable
	case "failed":
		if receipt.ErrorCode == "" || receipt.Error == "" {
			return rt.ErrUnavailable
		}
		return failStorageOperation(ctx, j, receipt.ErrorCode, receipt.Error, lifecycle.JSON(receipt))
	}
	result := struct {
		rt.DiskBackupReceipt
		Remote *offsiteDiskBackup `json:"remote,omitempty"`
	}{DiskBackupReceipt: receipt}
	switch attempt.Action {
	case rt.DiskBackupCapture:
		if receipt.Phase != "ready" || !validDiskBackupDisks(receipt.Disks) {
			return rt.ErrUnavailable
		}
		if attempt.Live {
			if j.Intent.Stage != "disk_backup_uploading" {
				if err := j.Stage(ctx, "disk_backup_uploading", ""); err != nil {
					return err
				}
			}
			commit, err := s.uploadDiskBackup(ctx, j.Binding, receipt)
			if err != nil {
				return err
			}
			result.Remote = &commit
		}
	case rt.DiskBackupRestore:
		if receipt.Phase != "restored" || !validDiskBackupDisks(receipt.Disks) {
			return rt.ErrUnavailable
		}
		if !matchesDiskBackupSlots(item, receipt.Disks) {
			return rt.ErrUnavailable
		}
		if item.Remote != nil {
			client, err := s.diskBackupArchiveWorker(binding)
			if err != nil {
				return err
			}
			if err := client.ReleaseImmutableClosure(ctx, "restore-"+j.Op.ID, item.Remote.ClosureDigest, item.Remote.WorkerManifestDigest); err != nil {
				return err
			}
		}
		if err := j.CommitDiskBackupRestore(ctx, receipt); err != nil {
			return err
		}
		return j.ColdStartDiskBackup(ctx)
	case rt.DiskBackupDelete:
		if receipt.Phase != "deleted" {
			return rt.ErrUnavailable
		}
		if item.Remote != nil {
			client, err := s.diskBackupArchiveWorker(binding)
			if err != nil {
				return err
			}
			if attempt.SourceBundle != "" {
				client.Bundle = attempt.SourceBundle
			}
			if err := client.ReleaseBackup(ctx, diskBackupPin(request.BackupID)); err != nil {
				return err
			}
		}
	}
	return j.Done(ctx, registry.TransitionRequest{Effect: registry.EffectApplied, Result: lifecycle.JSON(result)})
}

func (s *Server) verifyDiskBackupFence(ctx context.Context, j *lifecycle.Job, attempt machineDiskBackupAttempt) error {
	power := registry.PowerStopped
	if attempt.Live {
		power = registry.PowerRunning
	}
	if j.Binding.ID == attempt.BindingID && j.Binding.Generation == attempt.BindingGeneration &&
		j.Binding.ExecutionRef() == attempt.Expected && j.Binding.PowerState == power {
		var ownerCurrent bool
		err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machines WHERE id=? AND deleted_at IS NULL
			AND current_binding_id=? AND binding_generation=? AND worker_id=? AND COALESCE(migration_owner_epoch,binding_generation)=?)`,
			j.Op.MachineID, j.Binding.ID, attempt.BindingGeneration, j.Binding.WorkerID, attempt.OwnerEpoch).Scan(&ownerCurrent)
		if err != nil || ownerCurrent {
			return err
		}
	}
	return &lifecycle.Failure{Code: "DISK_BACKUP_WRITER_CHANGED", Message: "The disk writer changed after this backup operation was accepted."}
}

func (s *Server) diskBackupArchiveWorker(b registry.Binding) (wc.Client, error) {
	adapter, err := s.ForBinding(b)
	if err != nil {
		return wc.Client{}, err
	}
	worker, ok := wc.ForAdapter(adapter, b.RuntimeBundleID).(wc.Client)
	if !ok {
		return wc.Client{}, &lifecycle.Failure{Code: "DISK_BACKUP_STORAGE_UNAVAILABLE", Message: "This route cannot import an offsite disk backup."}
	}
	return worker, nil
}

func (s *Server) checkLiveDiskBackupStorage(b registry.Binding) error {
	if s.Snapshots == nil || s.Snapshots.ArchiveProvider == nil {
		return &lifecycle.Failure{Code: "DISK_BACKUP_STORAGE_UNAVAILABLE", Message: "Running disk backups require configured Silo object storage."}
	}
	_, err := s.diskBackupArchiveWorker(b)
	return err
}

func diskBackupPin(id string) string { return "offsite-" + id }

func (s *Server) diskArchiveBundle(ctx context.Context, bundle string) (json.RawMessage, string, error) {
	var manifest, reader string
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT manifest_json,
		COALESCE(json_extract(manifest_json,'$.contracts.state_reader_id'),'') FROM runtime_bundles WHERE id=?`, bundle).Scan(&manifest, &reader)
	return json.RawMessage(manifest), reader, err
}

func (s *Server) uploadDiskBackup(ctx context.Context, b registry.Binding, receipt rt.DiskBackupReceipt) (offsiteDiskBackup, error) {
	if s.Snapshots == nil || s.Snapshots.ArchiveProvider == nil {
		return offsiteDiskBackup{}, errArchiveNotConfigured
	}
	client, err := s.diskBackupArchiveWorker(b)
	if err != nil {
		return offsiteDiskBackup{}, err
	}
	manifest, reader, err := s.diskArchiveBundle(ctx, b.RuntimeBundleID)
	if err != nil {
		return offsiteDiskBackup{}, err
	}
	generations := make([]string, 0, len(receipt.Disks))
	for _, disk := range receipt.Disks {
		generations = append(generations, disk.GenerationID)
	}
	slices.Sort(generations)
	pin, err := storage.PinClosure(ctx, client, wc.BackupSelection{
		ID: diskBackupPin(receipt.BackupID), Reader: reader, Generations: slices.Compact(generations), BundleManifest: manifest,
	}, b.RuntimeBundleID)
	if err != nil {
		return offsiteDiskBackup{}, err
	}
	commit, err := s.Snapshots.ArchiveProvider.UploadClosure(ctx, pin.Manifest, pin, nil)
	if err != nil {
		return offsiteDiskBackup{}, fmt.Errorf("store running disk backup: %w", err)
	}
	return offsiteDiskBackup{Commit: commit, WorkerManifestDigest: pin.WorkerManifestDigest}, nil
}

func (s *Server) retrieveDiskBackup(ctx context.Context, b registry.Binding, operation string, remote offsiteDiskBackup) error {
	if s.Snapshots == nil || s.Snapshots.ArchiveProvider == nil {
		return errArchiveNotConfigured
	}
	client, err := s.diskBackupArchiveWorker(b)
	if err != nil {
		return err
	}
	manifest, reader, err := s.diskArchiveBundle(ctx, b.RuntimeBundleID)
	if err != nil {
		return err
	}
	_, err = s.Snapshots.ArchiveProvider.RecoverBucketDisks(ctx, remote.Ref, storage.BucketWorker{
		Client: client, Reader: reader, LoadManifest: func() (json.RawMessage, error) { return manifest, nil },
	}, "restore-"+operation)
	return err
}

func failStorageOperation(ctx context.Context, j *lifecycle.Job, code, message string, receipt json.RawMessage) error {
	if j.Op.State == registry.Queued {
		if err := j.Stage(ctx, "storage_preflight", ""); err != nil {
			return err
		}
	}
	return j.Failed(ctx, registry.TransitionRequest{Effect: registry.EffectNone, Result: receipt,
		Error: lifecycle.JSON(map[string]string{"code": code, "message": message})})
}

func validDiskBackupDisks(disks []rt.DiskBackupDisk) bool {
	seen := map[string]bool{}
	roots := 0
	for _, disk := range disks {
		if disk.DeviceID == "" || disk.GenerationID == "" || disk.CapacityBytes == 0 || seen[disk.DeviceID] {
			return false
		}
		seen[disk.DeviceID] = true
		if disk.Role == "root" && !disk.ReadOnly {
			roots++
		} else if disk.Role != "data" || disk.VolumeID == "" {
			return false
		}
	}
	return roots == 1
}

func matchesDiskBackupSlots(backup machineBackup, restored []rt.DiskBackupDisk) bool {
	if len(backup.Disks) != len(restored) {
		return false
	}
	for _, disk := range restored {
		if !slices.ContainsFunc(backup.Disks, func(saved snapshots.CaptureDisk) bool {
			return disk.DeviceID == saved.DeviceID && disk.Role == saved.Role && disk.VolumeID == saved.VolumeID &&
				disk.ReadOnly == saved.ReadOnly && disk.CapacityBytes == saved.CapacityBytes &&
				disk.GenerationID == saved.GenerationID
		}) {
			return false
		}
	}
	return true
}
