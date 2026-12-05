package platformapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/backups"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/guestfiles"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
	"sandbox-platform/migrations"
)

const m12TestMachine = "m_storage"
const m12TestDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type m12TestAdapter struct {
	rt.Adapter
	rt.StatePointControl
}

func (m12TestAdapter) Admit(string) error { return nil }

func (m12TestAdapter) ReadSavedFiles(_ context.Context, req rt.SavedFileRequest, dst io.Writer) (rt.SavedFileResult, error) {
	result := rt.SavedFileResult{CaptureID: req.CaptureID, Scope: []string{"root", "persistent:/vol"}}
	if req.SourceOperationID == "" || req.ManifestDigest != m12TestDigest || req.InstanceID != "worker-object" {
		return result, rt.ErrInvalid
	}
	if req.Operation == "read" && req.SourceBundle != "m12-bundle" {
		return result, rt.ErrConflict
	}
	switch req.Operation {
	case "scope":
		result.Mounts = []rt.SavedFileMount{{Path: "/vol", PathBytes: []byte("/vol"), VolumeID: "vol1", GenerationID: req.CaptureID, Filesystem: "ext4"}}
	case "list":
		if !bytes.Equal(req.Path, []byte("/vol")) {
			return result, rt.ErrInvalid
		}
		result.Items = []rt.SavedFileEntry{{Path: "/vol/a", PathBytes: []byte{'/', 'v', 'o', 'l', '/', 0xff},
			Name: "original", Type: "file", Size: 8, Mode: 0o644}}
	case "read":
		data := []byte(req.CaptureID)
		if req.Length == nil {
			return result, rt.ErrInvalid
		}
		data = data[req.Offset:min(int64(len(data)), req.Offset+*req.Length)]
		if _, err := dst.Write(data); err != nil {
			return result, err
		}
		result.Bytes, result.SHA256 = int64(len(data)), fmt.Sprintf("%x", sha256.Sum256(data))
	default:
		return result, rt.ErrUnsupported
	}
	return result, nil
}

type m12StorageFixture struct {
	*Server
	t                             *testing.T
	epoch, manageToken, readToken string
}

func newM12StorageFixture(t *testing.T, adapters ...rt.Adapter) m12StorageFixture {
	t.Helper()
	ctx := t.Context()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var schemaPresent bool
	if err := db.ReadDB().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='machine_backups')").Scan(&schemaPresent); err != nil {
		t.Fatal(err)
	}
	if !schemaPresent {
		files, err := fs.Glob(migrations.Files, "*saved_files_and_machine_backups.sql")
		if err != nil || len(files) != 1 {
			t.Fatalf("locate M12 registry DDL: %v %v", files, err)
		}
		ddl, err := migrations.Files.ReadFile(files[0])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB().ExecContext(ctx, string(ddl)); err != nil {
			t.Fatal(err)
		}
	}
	route := rt.BundleRoute{InstanceID: "m12-serve", BundleID: "m12-bundle"}
	if err := db.RegisterRuntime(ctx, route, "/test/socket", []byte(`{"contracts":{"managed_statepoint":1,"state_reader_id":"m12-reader"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "m12", Name: "M12", Version: 1, ImageDigest: "image", Spec: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, `
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES('m_storage','storage','m12',1,1,'stopped','{}','{}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,
			runtime_bundle_id,runtime_instance_object_id,incarnation_id,execution_epoch,power_state)
		VALUES('m12-binding','m_storage',1,'storage','current','m12-task','m12','m12-serve','m12-bundle','worker-object','prior-inc',1,'stopped');
		UPDATE machines SET current_binding_id='m12-binding' WHERE id='m_storage'`); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.API.PublicOrigin = "https://platform.test"
	var adapter rt.Adapter = m12TestAdapter{}
	if len(adapters) != 0 {
		adapter = adapters[0]
	}
	server := New(lifecycle.New(db, rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{route: adapter}), cfg), &snapshots.Catalog{DB: db}, nil)
	for pattern, register := range map[string]func(){
		machineBackupURL + "/schedule": server.machineBackupRoutes, bucketStoragePath: server.bucketStorageRoutes,
	} {
		r := httptest.NewRequest(http.MethodGet, cfg.API.PublicOrigin+strings.ReplaceAll(pattern, "{machine}", m12TestMachine), nil)
		if _, found := server.mux.Handler(r); found == "" {
			register()
		}
	}
	control, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p, err := server.Auth.Bootstrap(ctx, "owner", "storage-test-fixture")
	if err != nil {
		t.Fatal(err)
	}
	ownOrganizationTestMachines(t, server, p, m12TestMachine)
	token := func(access string) string {
		tx, err := db.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		_, secret, err := server.Auth.IssueTokenTx(ctx, tx, p, access, auth.Scope{Access: access, MachineID: m12TestMachine}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return secret
	}
	return m12StorageFixture{Server: server, t: t, epoch: control.ControlEpoch, manageToken: token(auth.AccessManage), readToken: token(auth.AccessRead)}
}

func (f m12StorageFixture) request(method, path, body, key, authToken string, expected int64, status int, result any) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequestWithContext(f.t.Context(), method, f.Config.API.PublicOrigin+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+authToken)
	r.Header.Set("If-Control-Epoch", f.epoch)
	r.Header.Set("Idempotency-Key", key)
	if expected > 0 {
		r.Header.Set("If-Match", fmt.Sprintf("%q", fmt.Sprint(expected)))
	}
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	if w.Code != status {
		f.t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, status, w.Body.String())
	}
	if result != nil {
		if err := json.Unmarshal(w.Body.Bytes(), result); err != nil {
			f.t.Fatal(err)
		}
	}
	return w
}

func (f m12StorageFixture) finishCapture(op registry.Operation, snapshot, capture string) registry.Operation {
	f.t.Helper()
	ctx := f.t.Context()
	var err error
	op, err = f.DB.Transition(ctx, op.ID, registry.TransitionRequest{State: registry.Dispatching, Stage: "capture",
		Dispatch: []byte(`{"statepoint":{"expected":{"instance_id":"worker-object"}}}`)})
	if err != nil {
		f.t.Fatal(err)
	}
	op, err = f.DB.Transition(ctx, op.ID, registry.TransitionRequest{State: registry.Observing, Stage: "verify"})
	if err != nil {
		f.t.Fatal(err)
	}
	op, err = f.DB.Transition(ctx, op.ID, registry.TransitionRequest{State: registry.Succeeded, Stage: "completed", Effect: registry.EffectApplied,
		Result: lifecycle.JSON(map[string]string{"snapshot_id": snapshot}),
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO snapshots
				(id,source_machine_id,source_generation,purpose,task_content,state,relative_path,provenance,manifest_json,created_at)
				VALUES(?,? ,1,'recovery','unknown','ready',?,'worker','{"captured_scope":{"disks":[{"device_id":"root","role":"root"}]}}',?)`, snapshot, op.MachineID, snapshot, time.Now().UnixMilli())
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO vm_snapshot_provenance VALUES(?,?,'m12-serve','m12-bundle','m12-reader',?)`, snapshot, op.ID, capture)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO managed_statepoint_receipts
				VALUES('m12-serve',?,'representation','m12-bundle','m12-binding',?,'checkpoint',?,'{}')`, capture, op.ID, m12TestDigest)
			return err
		}})
	if err != nil {
		f.t.Fatal(err)
	}
	return op
}

func TestM12MachineBackupScheduleAndPins(t *testing.T) {
	f := newM12StorageFixture(t)
	ctx := t.Context()
	root := "/v1/machines/" + m12TestMachine + "/backups"
	var schedule backups.MachineSchedule
	f.request(http.MethodGet, root+"/schedule", "", "", f.readToken, 0, http.StatusOK, &schedule)
	if schedule.Enabled {
		t.Fatal("schedule is enabled by default")
	}
	f.request(http.MethodPut, root+"/schedule", `{"interval_seconds":30,"retention_seconds":60}`, "forbidden", f.readToken, 0, http.StatusForbidden, nil)
	f.request(http.MethodPut, root+"/schedule", `{"interval_seconds":30,"cron":"* * * * *","retention_seconds":60}`, "invalid", f.manageToken, 0, http.StatusBadRequest, nil)
	owner, err := f.Auth.Login(ctx, "owner", "storage-test-fixture")
	if err != nil {
		t.Fatal(err)
	}
	orgToken := issueScopedToken(t, f.Server, f.DB, owner, "organization schedules", owner.Scope)
	org, err := f.DB.CurrentOrganization(ctx, owner.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.request(http.MethodPatch, "/v1/organizations/"+org.ID+"/defaults",
		`{"backup_schedule":{"interval_seconds":30,"retention_seconds":60}}`, "organization-schedule", orgToken, 0, http.StatusOK, nil)
	f.request(http.MethodGet, root+"/schedule", "", "", f.readToken, 0, http.StatusOK, &schedule)
	if !schedule.Enabled || schedule.IntervalSeconds != 30 || schedule.NextAt == nil {
		t.Fatalf("organization schedule was not inherited: %+v", schedule)
	}
	f.request(http.MethodPost, root, `{"kind":"disk","expected_generation":1}`, "unavailable", f.manageToken, 1, http.StatusConflict, nil)
	due := *schedule.NextAt
	if err := f.ReconcileMachineBackups(ctx, due.Add(-time.Millisecond), false); err != nil {
		t.Fatal(err)
	}
	if pending, err := f.DB.ListPending(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("backup queued before its due time: %v %v", pending, err)
	}
	if err := f.ReconcileMachineBackups(ctx, due, false); err != nil {
		t.Fatal(err)
	}
	if err := f.ReconcileMachineBackups(ctx, due, false); err != nil {
		t.Fatal(err)
	}
	pending, err := f.DB.ListPending(ctx)
	if err != nil || len(pending) != 1 || pending[0].Kind != rt.VMSnapshot {
		t.Fatalf("scheduled work: %+v %v", pending, err)
	}
	op := f.finishCapture(pending[0], "snap_test", "capture-1")
	backupID := machineBackupID(op.ID)
	var item machineBackup
	f.request(http.MethodGet, root+"/"+backupID, "", "", f.readToken, 0, http.StatusOK, &item)
	if item.State != "ready" || item.Trigger != "schedule" || !item.IncludesRAM || len(item.Disks) != 1 {
		t.Fatalf("wrong backup projection: %+v", item)
	}
	current, err := f.DB.GetMachine(ctx, m12TestMachine)
	if err != nil {
		t.Fatal(err)
	}
	f.request(http.MethodPost, root+"/"+backupID+"/restore", `{"confirm":false,"expected_generation":1}`, "bad-restore", f.manageToken, current.Revision, http.StatusBadRequest, nil)
	var restore registry.Operation
	f.request(http.MethodPost, root+"/"+backupID+"/restore", `{"confirm":true,"expected_generation":1}`, "restore", f.manageToken, current.Revision, http.StatusAccepted, &restore)
	if restore.Kind != rt.VMRollback || restore.MachineID != m12TestMachine || restore.BindingID != "m12-binding" {
		t.Fatalf("restore did not reuse the original managed binding: %+v", restore)
	}
	var restoreRequest struct {
		VolumeRestorePolicy rt.VolumeRestorePolicy `json:"volume_restore_policy"`
	}
	accepted, err := f.DB.GetOperation(ctx, restore.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(accepted.Request, &restoreRequest); err != nil || restoreRequest.VolumeRestorePolicy != rt.RestoreCloneConflicts {
		t.Fatalf("restore must provision writers for the backed-up generations: %s (%v)", accepted.Request, err)
	}
	if _, err := f.DB.Cancel(ctx, restore.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.DB.DB().ExecContext(ctx, `INSERT INTO snapshot_pins VALUES('snap_test','binding','dependent',0)`); err != nil {
		t.Fatal(err)
	}
	f.request(http.MethodDelete, root+"/"+backupID, "", "pinned-delete", f.manageToken, item.Revision, http.StatusConflict, nil)
	f.request(http.MethodDelete, root+"/schedule", "", "clear", f.manageToken, 0, http.StatusOK, nil)
	f.request(http.MethodPut, root+"/schedule", `{"interval_seconds":86400,"retention_seconds":60}`, "long-schedule", f.manageToken, 0, http.StatusOK, nil)
	if err := f.ReconcileMachineBackups(ctx, op.UpdatedAt.Add(60*time.Second), true); err != nil {
		t.Fatal(err)
	}
	if pending, err = f.DB.ListPending(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("retention removed a dependent backup: %+v %v", pending, err)
	}
	if _, err := f.DB.DB().ExecContext(ctx, `DELETE FROM snapshot_pins WHERE owner_id='dependent'`); err != nil {
		t.Fatal(err)
	}
	if err := f.ReconcileMachineBackups(ctx, op.UpdatedAt.Add(59*time.Second), true); err != nil {
		t.Fatal(err)
	}
	if pending, err = f.DB.ListPending(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("retention removed a fresh backup: %+v %v", pending, err)
	}
	if err := f.ReconcileMachineBackups(ctx, op.UpdatedAt.Add(60*time.Second), true); err != nil {
		t.Fatal(err)
	}
	if pending, err = f.DB.ListPending(ctx); err != nil || len(pending) != 1 || pending[0].Kind != rt.VMSnapshotDelete {
		t.Fatalf("retention did not enqueue real VM deletion: %+v %v", pending, err)
	}
}

func TestM12SavedFilesFollowFixedViewAcrossAliasSwitch(t *testing.T) {
	f := newM12StorageFixture(t)
	ctx := t.Context()
	root := "/v1/machines/" + m12TestMachine
	capture := func(key, snap, point string) {
		t.Helper()
		current, err := f.DB.GetMachine(ctx, m12TestMachine)
		if err != nil {
			t.Fatal(err)
		}
		var op registry.Operation
		f.request(http.MethodPost, root+"/backups", `{"expected_generation":1}`, key, f.manageToken, current.Revision, http.StatusAccepted, &op)
		f.finishCapture(op, snap, point)
		if _, err := f.DB.DB().ExecContext(ctx, `INSERT INTO snapshot_names(organization_id,name,ready_snapshot_id)
			SELECT organization_id,'files',? FROM machine_ownership WHERE machine_id='m_storage'
			ON CONFLICT(organization_id,name) DO UPDATE SET ready_snapshot_id=excluded.ready_snapshot_id,revision=snapshot_names.revision+1`, snap); err != nil {
			t.Fatal(err)
		}
	}
	capture("first", "old-snapshot", "capture-1")
	var first, newest guestfiles.FilePage
	fileRoot := root + "/files/v2"
	query := "?view=saved&snapshot_name=files&path=/vol"
	f.request(http.MethodGet, fileRoot+"/list"+query, "", "", f.manageToken, 0, http.StatusOK, &first)
	if first.View == nil || first.View.CaptureID != "capture-1" || len(first.Items) != 1 || first.Items[0].PathBytes[5] != 0xff ||
		len(first.View.Mounts) != 1 || first.View.Mounts[0].VolumeID != "vol1" {
		t.Fatalf("wrong saved file response: %+v", first)
	}
	capture("second", "new-snapshot", "capture-2")
	f.request(http.MethodGet, fileRoot+"/list"+query, "", "", f.manageToken, 0, http.StatusOK, &newest)
	if newest.View == nil || newest.View.CaptureID != "capture-2" || newest.View.ViewID == first.View.ViewID {
		t.Fatalf("new selection did not follow new alias: %+v", newest)
	}
	next := rt.BundleRoute{InstanceID: "m12-serve", BundleID: "new-m12-bundle"}
	if err := f.DB.UpgradeRuntimeBundle(ctx, next, "/test/socket", "m12-bundle", json.RawMessage(`{"contracts":{"state_reader_id":"new-reader"}}`)); err != nil {
		t.Fatal(err)
	}
	f.Server = New(lifecycle.New(f.DB, rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{next: m12TestAdapter{}}), f.Config), f.Snapshots, nil)
	params := url.Values{"view_id": {first.View.ViewID}, "path": {"/vol/a"}, "offset": {"8"}, "length": {"1"}}
	read := f.request(http.MethodGet, fileRoot+"/read?"+params.Encode(), "", "", f.manageToken, 0, http.StatusOK, nil)
	if read.Body.String() != "1" || read.Header().Get("Content-Type") != "application/octet-stream" ||
		read.Result().Trailer.Get("X-Content-SHA256") != fmt.Sprintf("%x", sha256.Sum256([]byte("1"))) {
		t.Fatalf("continued read crossed captures or lost integrity: %q %v %v", read.Body.String(), read.Header(), read.Result().Trailer)
	}
	f.request(http.MethodPut, fileRoot+"/write?view=saved&path=/vol/a", "bad", "never", f.manageToken, 0, http.StatusConflict, nil)
	var pins int
	checkPin := func(want int) {
		t.Helper()
		if err := f.DB.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM snapshot_pins
			WHERE snapshot_id='old-snapshot' AND owner_kind='saved_file_view' AND owner_id=?`, first.View.ViewID).Scan(&pins); err != nil || pins != want {
			t.Fatalf("old capture view pins = %d, want %d: %v", pins, want, err)
		}
	}
	checkPin(1)
	if err := f.ReconcileMachineBackups(ctx, time.Now().Add(savedFileViewLifetime+time.Second), true); err != nil {
		t.Fatal(err)
	}
	checkPin(0)
	f.request(http.MethodGet, fileRoot+"/read?"+params.Encode(), "", "", f.manageToken, 0, http.StatusNotFound, nil)
	machine, err := f.DB.GetMachine(ctx, m12TestMachine)
	if err != nil || machine.CurrentBinding.PowerState != registry.PowerStopped || machine.ActiveOperationID != "" {
		t.Fatalf("saved reads changed live power or acquired work: %+v %v", machine, err)
	}

	var status struct {
		BucketSupported bool `json:"bucket_supported"`
	}
	f.request(http.MethodGet, root+"/storage", "", "", f.readToken, 0, http.StatusOK, &status)
	if status.BucketSupported {
		t.Fatal("historical adapter was presented as an online Bucket backend")
	}
	f.request(http.MethodPut, root+"/storage", `{"backend":"bucket","expected_generation":1}`, "bucket", f.manageToken, machine.Revision, http.StatusConflict, nil)
}
