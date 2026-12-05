package platformapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/storage"
)

type diskBackupTestWorker struct {
	rt.Adapter
	calls []rt.DiskBackupRequest
}

func (*diskBackupTestWorker) Admit(string) error { return nil }

func (worker *diskBackupTestWorker) DiskBackup(_ context.Context, req rt.DiskBackupRequest) (rt.DiskBackupReceipt, error) {
	worker.calls = append(worker.calls, req)
	receipt := rt.DiskBackupReceipt{AttemptID: req.AttemptID, BackupID: req.BackupID}
	switch req.Action {
	case rt.DiskBackupCapture:
		if len(worker.calls) == 1 {
			return receipt, rt.ErrUncertain
		}
		receipt.Phase = "ready"
		receipt.Disks = []rt.DiskBackupDisk{
			{DeviceID: "root", Role: "root", VolumeID: "root-volume", GenerationID: "root-generation", CapacityBytes: 1024},
			{DeviceID: "extra", Role: "data", VolumeID: "data-volume", GenerationID: "data-generation", CapacityBytes: 512},
		}
	case rt.DiskBackupDelete:
		receipt.Phase = "deleted"
	default:
		return receipt, rt.ErrInvalid
	}
	return receipt, nil
}

func (f m12StorageFixture) storageJob(id string) *lifecycle.Job {
	f.t.Helper()
	ctx := f.t.Context()
	op, err := f.DB.GetOperation(ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	binding, err := f.DB.GetBinding(ctx, op.BindingID)
	if err != nil {
		f.t.Fatal(err)
	}
	job := &lifecycle.Job{Engine: f.Engine, Op: op, Binding: binding}
	if len(op.Dispatch) != 0 {
		if err := json.Unmarshal(op.Dispatch, &job.Intent); err != nil {
			f.t.Fatal(err)
		}
	}
	return job
}

func (f m12StorageFixture) storageMachine() registry.Machine {
	f.t.Helper()
	machine, err := f.DB.GetMachine(f.t.Context(), m12TestMachine)
	if err != nil {
		f.t.Fatal(err)
	}
	return machine
}

func TestMachineDiskBackupPinsAttemptAndRejectsWriterChanges(t *testing.T) {
	worker := &diskBackupTestWorker{}
	f := newM12StorageFixture(t, worker)
	ctx := t.Context()
	if _, err := f.DB.DB().ExecContext(ctx, `UPDATE machines SET spec_json='{"boot_mode":"system"}' WHERE id=?`, m12TestMachine); err != nil {
		t.Fatal(err)
	}
	backupsURL := "/v1/machines/" + m12TestMachine + "/backups"
	var capture registry.Operation
	f.request(http.MethodPost, backupsURL, `{"kind":"disk","expected_generation":1}`, "capture", f.manageToken,
		f.storageMachine().Revision, http.StatusAccepted, &capture)
	if err := f.driveMachineDiskBackup(ctx, f.storageJob(capture.ID)); !errors.Is(err, rt.ErrUncertain) {
		t.Fatalf("unconfirmed capture: %v", err)
	}
	var pending registry.Operation
	f.request(http.MethodGet, "/v1/operations/"+capture.ID, "", "", f.manageToken, 0, http.StatusOK, &pending)
	if pending.State != registry.Dispatching || pending.Effect != registry.EffectUnknown {
		t.Fatalf("lost reply reported the wrong effect: %+v", pending)
	}
	if err := f.driveMachineDiskBackup(ctx, f.storageJob(capture.ID)); err != nil {
		t.Fatal(err)
	}
	if len(worker.calls) != 2 || worker.calls[0] != worker.calls[1] || worker.calls[0].Expected.IncarnationID != "" ||
		worker.calls[0].Expected.ExecutionEpoch != 1 || worker.calls[0].OwnerEpoch != 1 {
		t.Fatalf("capture did not replay its original stopped authority: %+v", worker.calls)
	}
	backupID := machineBackupID(capture.ID)
	var saved machineBackup
	f.request(http.MethodGet, backupsURL+"/"+backupID, "", "", f.manageToken, 0, http.StatusOK, &saved)
	if saved.State != "ready" || saved.IncludesRAM || saved.SnapshotID != "" || len(saved.Disks) != 2 ||
		saved.Disks[1].GenerationID != "data-generation" {
		t.Fatalf("wrong disk-only projection: %+v", saved)
	}

	setPower := func(power string) {
		t.Helper()
		if _, err := f.DB.DB().ExecContext(ctx, "UPDATE runtime_bindings SET power_state=? WHERE id='m12-binding'", power); err != nil {
			t.Fatal(err)
		}
	}
	restoreURL := backupsURL + "/" + backupID + "/restore"
	restoreBody := `{"expected_generation":1,"confirm":true}`
	setPower("running")
	refused := f.request(http.MethodPost, restoreURL, restoreBody, "running", f.manageToken,
		f.storageMachine().Revision, http.StatusConflict, nil)
	if !strings.Contains(refused.Body.String(), "DISK_BACKUP_RESTORE_REQUIRES_STOPPED") {
		t.Fatalf("running restore denial: %s", refused.Body.String())
	}
	setPower("stopped")
	var cancelled registry.Operation
	f.request(http.MethodPost, restoreURL, restoreBody, "cancel", f.manageToken,
		f.storageMachine().Revision, http.StatusAccepted, &cancelled)
	if op, err := f.DB.Cancel(ctx, cancelled.ID); err != nil || op.State != registry.Cancelled || op.Effect != registry.EffectNone {
		t.Fatalf("queued disk restore cancellation: %+v %v", op, err)
	}
	var restore registry.Operation
	revision := f.storageMachine().Revision
	f.request(http.MethodPost, restoreURL, restoreBody, "restore", f.manageToken, revision, http.StatusAccepted, &restore)
	if _, err := f.DB.DB().ExecContext(ctx, "UPDATE machines SET migration_owner_epoch=2 WHERE id=?", m12TestMachine); err != nil {
		t.Fatal(err)
	}
	if err := f.driveMachineDiskBackup(ctx, f.storageJob(restore.ID)); err != nil {
		t.Fatal(err)
	}
	var replay registry.Operation
	f.request(http.MethodPost, restoreURL, restoreBody, "restore", f.manageToken, revision, http.StatusAccepted, &replay)
	if replay.ID != restore.ID || replay.State != registry.Failed || replay.Effect != registry.EffectNone ||
		!strings.Contains(string(replay.Error), "DISK_BACKUP_WRITER_CHANGED") || len(worker.calls) != 2 {
		t.Fatalf("changed writer reached the Worker or lost its original receipt: %+v calls=%+v", replay, worker.calls)
	}

	next := rt.BundleRoute{InstanceID: "m12-serve", BundleID: "new-m12-bundle"}
	if err := f.DB.UpgradeRuntimeBundle(ctx, next, "/test/socket", "m12-bundle", json.RawMessage(`{"contracts":{"state_reader_id":"new-reader"}}`)); err != nil {
		t.Fatal(err)
	}
	f.Server = New(lifecycle.New(f.DB, rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{next: worker}), f.Config), f.Snapshots, nil)
	f.request(http.MethodPut, backupsURL+"/schedule", `{"interval_seconds":86400,"retention_seconds":60}`, "retention", f.manageToken, 0, http.StatusOK, nil)
	if err := f.ReconcileMachineBackups(ctx, saved.FinishedAt.Add(59*time.Second), true); err != nil {
		t.Fatal(err)
	}
	if pending, err := f.DB.ListPending(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("retention removed a fresh disk backup: %+v %v", pending, err)
	}
	if err := f.ReconcileMachineBackups(ctx, saved.FinishedAt.Add(time.Minute), true); err != nil {
		t.Fatal(err)
	}
	deletes, err := f.DB.ListPending(ctx)
	if err != nil || len(deletes) != 1 {
		t.Fatalf("retention did not enqueue the disk release: %+v %v", deletes, err)
	}
	if err := f.driveMachineDiskBackup(ctx, f.storageJob(deletes[0].ID)); err != nil {
		t.Fatal(err)
	}
	f.request(http.MethodGet, backupsURL+"/"+backupID, "", "", f.manageToken, 0, http.StatusOK, &saved)
	if saved.State != "deleted" || len(worker.calls) != 3 || worker.calls[2].Action != rt.DiskBackupDelete ||
		worker.calls[2].OwnerEpoch != 1 || worker.calls[2].SourceBundle != "m12-bundle" {
		t.Fatalf("retention did not release the original pin: %+v calls=%+v", saved, worker.calls)
	}
}

func TestRunningDiskBackupRequiresOffsiteStorage(t *testing.T) {
	worker := &diskBackupTestWorker{}
	f := newM12StorageFixture(t, worker)
	ctx := t.Context()
	if _, err := f.DB.DB().ExecContext(ctx, `
		UPDATE templates SET spec_json='{"boot_mode":"system","root_generation_id":"root"}',image_digest=? WHERE id='m12';
		UPDATE machines SET spec_json='{"boot_mode":"system"}' WHERE id='m_storage';
		UPDATE runtime_bindings SET power_state='running',observed_at=? WHERE id='m12-binding'`,
		"sha256:"+strings.Repeat("1", 64), time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	url := "/v1/machines/" + m12TestMachine
	var view machineView
	f.request(http.MethodGet, url, "", "", f.readToken, 0, http.StatusOK, &view)
	capability := view.Capabilities[rt.DiskBackupOperation]
	if view.PowerState != registry.PowerRunning || capability.Supported || capability.Status != "unsupported" ||
		capability.ReasonCode != "DISK_BACKUP_STORAGE_UNAVAILABLE" {
		t.Fatalf("running disk backup capability: %+v", capability)
	}
	refused := f.request(http.MethodPost, url+"/backups", `{"kind":"disk","expected_generation":1}`, "live-without-silo", f.manageToken,
		f.storageMachine().Revision, http.StatusConflict, nil)
	if !strings.Contains(refused.Body.String(), capability.ReasonCode) || len(worker.calls) != 0 {
		t.Fatalf("running disk capture without independent storage: %s, worker calls: %d", refused.Body.String(), len(worker.calls))
	}
	if _, err := f.DB.DB().ExecContext(ctx, "UPDATE runtime_bindings SET power_state='stopped' WHERE id='m12-binding'"); err != nil {
		t.Fatal(err)
	}
	f.request(http.MethodGet, url, "", "", f.readToken, 0, http.StatusOK, &view)
	if capability := view.Capabilities[rt.DiskBackupOperation]; view.PowerState != registry.PowerStopped ||
		!capability.Supported || capability.Status != "supported" {
		t.Fatalf("stopped disk backup capability: %+v", capability)
	}
}

type refusedLiveDiskBackupWorker struct {
	m12TestAdapter
	calls []rt.DiskBackupRequest
}

func (worker *refusedLiveDiskBackupWorker) WorkerSocket() string {
	return "/unused-live-disk-backup.sock"
}

func (worker *refusedLiveDiskBackupWorker) DiskBackup(_ context.Context, req rt.DiskBackupRequest) (rt.DiskBackupReceipt, error) {
	worker.calls = append(worker.calls, req)
	receipt := rt.DiskBackupReceipt{AttemptID: req.AttemptID, BackupID: req.BackupID, Phase: "pending"}
	if len(worker.calls) > 1 {
		receipt.Phase = "failed"
		receipt.ErrorCode = "DISK_BACKUP_CAPTURE_FAILED"
		receipt.Error = "held pivot was rejected"
	}
	return receipt, nil
}

func TestRunningDiskBackupPublishesConfirmedCaptureFailure(t *testing.T) {
	worker := &refusedLiveDiskBackupWorker{}
	f := newM12StorageFixture(t, worker)
	f.Snapshots.ArchiveProvider = storage.NewProvider(nil)
	ctx := t.Context()
	if _, err := f.DB.DB().ExecContext(ctx, `
		UPDATE machines SET spec_json='{"boot_mode":"system"}' WHERE id='m_storage';
		UPDATE runtime_bindings SET power_state='running' WHERE id='m12-binding'`); err != nil {
		t.Fatal(err)
	}
	backups := "/v1/machines/" + m12TestMachine + "/backups"
	var capture registry.Operation
	f.request(http.MethodPost, backups, `{"kind":"disk","expected_generation":1}`, "live-capture-refused", f.manageToken,
		f.storageMachine().Revision, http.StatusAccepted, &capture)
	if err := f.driveMachineDiskBackup(ctx, f.storageJob(capture.ID)); !errors.Is(err, rt.ErrUnavailable) {
		t.Fatalf("unconfirmed capture: %v", err)
	}
	operation := "/v1/operations/" + capture.ID
	var pending registry.Operation
	f.request(http.MethodGet, operation, "", "", f.manageToken, 0, http.StatusOK, &pending)
	if pending.State != registry.Dispatching || pending.Effect != registry.EffectUnknown {
		t.Fatalf("capture was settled before the Worker confirmed it: %+v", pending)
	}

	if err := f.driveMachineDiskBackup(ctx, f.storageJob(capture.ID)); err != nil {
		t.Fatal(err)
	}
	var failed registry.Operation
	f.request(http.MethodGet, operation+"/wait?until=terminal", "", "", f.manageToken, 0, http.StatusOK, &failed)
	var problem struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	var receipt rt.DiskBackupReceipt
	if err := json.Unmarshal(failed.Error, &problem); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(failed.Result, &receipt); err != nil {
		t.Fatal(err)
	}
	if failed.State != registry.Failed || failed.Effect != registry.EffectNone ||
		problem.Code != "DISK_BACKUP_CAPTURE_FAILED" || problem.Message != "held pivot was rejected" ||
		receipt.Phase != "failed" || receipt.AttemptID != capture.ID || receipt.BackupID != machineBackupID(capture.ID) ||
		receipt.ErrorCode != problem.Code || receipt.Error != problem.Message || len(receipt.Disks) != 0 {
		t.Fatalf("unexpected terminal capture: %+v %+v %+v", failed, problem, receipt)
	}
	var backup machineBackup
	f.request(http.MethodGet, backups+"/"+receipt.BackupID, "", "", f.manageToken, 0, http.StatusOK, &backup)
	if backup.State != "failed" || string(backup.Failure) != string(failed.Error) ||
		backup.IncludesRAM || len(backup.Disks) != 0 || backup.Remote != nil {
		t.Fatalf("unexpected public backup: %+v failure=%s", backup, backup.Failure)
	}
	source := f.storageJob(capture.ID).Binding
	if source.PowerState != registry.PowerRunning || source.ExecutionEpoch != 1 || source.IncarnationID != "prior-inc" ||
		len(worker.calls) != 2 || worker.calls[0] != worker.calls[1] || worker.calls[0].Expected != source.ExecutionRef() {
		t.Fatalf("source execution or capture scope changed: %+v calls=%+v", source, worker.calls)
	}
}
