package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/snapshots"
)

type checkpointAPIRuntime struct {
	statePointProfileRuntime
	workerclient.BindingControl
	released string
}

func (*checkpointAPIRuntime) Admit(kind string) error {
	if kind == rt.VMSnapshotDelete {
		return nil
	}
	return rt.ErrUnsupported
}

func (worker *checkpointAPIRuntime) ReleaseStatePoint(_ context.Context, id, digest, operation, bundle string) error {
	if digest != "sha256:fixture" || operation == "" || bundle != "checkpoint-bundle" {
		return rt.ErrInvalid
	}
	worker.released = id
	return nil
}

func TestMachineCheckpointsAreQuotaBoundAndOriginalOnly(t *testing.T) {
	ctx := t.Context()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	route := rt.BundleRoute{InstanceID: "checkpoint-serve", BundleID: "checkpoint-bundle"}
	if err := db.RegisterRuntime(ctx, route, "checkpoint.sock", json.RawMessage(`{"contracts":{"state_reader_id":"test-reader","managed_statepoint":1}}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "system", Name: "System", Version: 1, ImageDigest: "sha256:image"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, `INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES ('source','source','system',1,1,'running','{"boot_mode":"system"}','{}',0),
		       ('other','other','system',1,0,'stopped','{}','{}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,runtime_bundle_id,
			runtime_instance_object_id,execution_epoch,incarnation_id,power_state,observed_state,runtime_identity_json)
		VALUES ('binding','source',1,'machine','current','ns','digest','checkpoint-serve','checkpoint-bundle','instance',1,'execution','running','running','{"pid":10,"start_time":12}');
		UPDATE machines SET current_binding_id='binding' WHERE id='source'`); err != nil {
		t.Fatal(err)
	}
	worker := &checkpointAPIRuntime{}
	catalog := &snapshots.Catalog{DB: db}
	s := New(lifecycle.New(db, rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{route: worker}), config.Defaults()), catalog, nil)
	p, err := s.Auth.Bootstrap(ctx, "owner", "checkpoint-test-password")
	if err != nil {
		t.Fatal(err)
	}
	ctl, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, token, err := s.Auth.IssueTokenTx(ctx, tx, p, "checkpoint-test", auth.Scope{Access: auth.AccessManage}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	fixtureOwnsMachines(t, db, "source")
	call := func(method, path, body, key string, revision int64, want int, out any) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("If-Control-Epoch", ctl.ControlEpoch)
		req.Header.Set("Idempotency-Key", key)
		if revision != 0 {
			req.Header.Set("If-Match", fmt.Sprintf(`"%d"`, revision))
		}
		res := httptest.NewRecorder()
		s.mux.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s %s = %d %s, expected %d", method, path, res.Code, res.Body, want)
		}
		if out != nil {
			if err := json.Unmarshal(res.Body.Bytes(), out); err != nil {
				t.Fatal(err, res.Body.String())
			}
		}
		return res.Body.String()
	}
	revision := func() int64 {
		t.Helper()
		machine, err := db.GetMachine(ctx, "source")
		if err != nil {
			t.Fatal(err)
		}
		return machine.Revision
	}
	const base = "/v1/machines/source/checkpoints"
	const request = `{"expected_generation":1}`
	capture := func(id string, checkpoint bool) {
		t.Helper()
		var operation registry.Operation
		path, body := "/v1/machines/source/snapshots", `{"expected_generation":1,"capture_mode":"vm","name":"named"}`
		if checkpoint {
			path, body = base, request
		}
		call(http.MethodPost, path, body, id, revision(), http.StatusAccepted, &operation)
		if operation.Kind != rt.VMSnapshot {
			t.Fatal(operation)
		}
		steps := []registry.TransitionRequest{
			{State: registry.Dispatching, Stage: "capture", Dispatch: json.RawMessage(`{}`)},
			{State: registry.Observing, Stage: "verify"},
			{State: registry.Succeeded, Stage: "completed", Effect: registry.EffectApplied,
				Apply: func(ctx context.Context, tx *sql.Tx) error {
					if _, err := tx.ExecContext(ctx, `INSERT INTO snapshots(id,source_machine_id,source_generation,purpose,label,task_content,
						state,relative_path,sha256,manifest_json,provenance,created_at)
						VALUES (?,'source',1,'recovery','','unknown','ready',?,'sha256:fixture',?,'worker',1)`,
						id, id, fmt.Sprintf(`{"machine_checkpoint":%t}`, checkpoint)); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `INSERT INTO vm_snapshot_provenance VALUES(?,?,'checkpoint-serve','checkpoint-bundle','test-reader',?)`,
						id, operation.ID, "capture-"+id); err != nil {
						return err
					}
					return snapshots.CompleteVersion(ctx, tx, operation.ID, id, "source")
				}},
		}
		for _, step := range steps {
			if _, err := db.Transition(ctx, operation.ID, step); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := range 10 {
		capture(fmt.Sprintf("snap_checkpoint_%d", i), true)
	}
	if body := call(http.MethodPost, base, request, "overflow", revision(), http.StatusConflict, nil); !strings.Contains(body, "CHECKPOINT_LIMIT") {
		t.Fatal(body)
	}
	capture("snap_named", false)
	var saved struct{ Items []snapshots.Snapshot }
	call(http.MethodGet, base, "", "", 0, http.StatusOK, &saved)
	if len(saved.Items) != 10 || !saved.Items[0].Checkpoint {
		t.Fatal(saved.Items)
	}
	saved.Items = nil
	call(http.MethodGet, "/v1/machines/source/snapshots", "", "", 0, http.StatusOK, &saved)
	if len(saved.Items) != 1 || saved.Items[0].ID != "snap_named" || saved.Items[0].Checkpoint {
		t.Fatal(saved.Items)
	}
	create := `{"snapshot_id":"snap_checkpoint_0","name":"derived"}`
	if body := call(http.MethodPost, "/v1/restores", create, "new-from-checkpoint", 0, http.StatusConflict, nil); !strings.Contains(body, "CHECKPOINT_REQUIRES_SOURCE") {
		t.Fatal(body)
	}
	var removed registry.Operation
	call(http.MethodDelete, base+"/snap_checkpoint_1", `{}`, "delete-oldest", 1, http.StatusAccepted, &removed)
	if removed.Kind != rt.VMSnapshotDelete || removed.MachineID != "source" {
		t.Fatal(removed)
	}
	removed, err = db.GetOperation(ctx, removed.ID)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := db.GetBinding(ctx, removed.BindingID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.deleteVMSnapshot(ctx, &lifecycle.Job{Engine: s.Engine, Op: removed, Binding: binding, Runtime: worker}); err != nil {
		t.Fatal(err)
	}
	if worker.released != "capture-snap_checkpoint_1" {
		t.Fatalf("released %q", worker.released)
	}
	call(http.MethodGet, base+"/snap_checkpoint_1", "", "", 0, http.StatusNotFound, nil)
	capture("snap_checkpoint_replacement", true)
	capture("snap_named_v2", false)
	if err := s.ReconcileMachineBackups(ctx, time.Now(), true); err != nil {
		t.Fatal(err)
	}
	pending, err := db.ListPending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Kind != rt.VMSnapshotDelete {
		t.Fatalf("unexpected retention operations: %+v", pending)
	}
	if err := s.deleteVMSnapshot(ctx, &lifecycle.Job{Engine: s.Engine, Op: pending[0], Runtime: worker}); err != nil {
		t.Fatal(err)
	}
	if worker.released != "capture-snap_named" {
		t.Fatalf("retention released %q", worker.released)
	}
	saved.Items = nil
	call(http.MethodGet, "/v1/machines/source/snapshots", "", "", 0, http.StatusOK, &saved)
	if len(saved.Items) != 1 || saved.Items[0].ID != "snap_named_v2" {
		t.Fatalf("snapshots after retention: %+v", saved.Items)
	}
	call(http.MethodPost, "/v1/machines/other/checkpoints/snap_checkpoint_0/rollback", request, "wrong-parent", 1, http.StatusNotFound, nil)
	var rollback registry.Operation
	call(http.MethodPost, base+"/snap_checkpoint_0/rollback", request, "right-parent", revision(), http.StatusAccepted, &rollback)
	if rollback.Kind != rt.VMRollback || rollback.MachineID != "source" || rollback.BindingID != "binding" {
		t.Fatal(rollback)
	}
	if _, err := db.Cancel(ctx, rollback.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, `UPDATE runtime_bindings SET power_state='stopped',observed_state='stopped' WHERE id='binding'`); err != nil {
		t.Fatal(err)
	}
	next := route
	next.BundleID = "upgraded-checkpoint-bundle"
	if err := db.UpgradeRuntimeBundle(ctx, next, "checkpoint.sock", route.BundleID, json.RawMessage(`{"contracts":{"state_reader_id":"test-reader","managed_statepoint":1}}`)); err != nil {
		t.Fatal(err)
	}
	s = New(lifecycle.New(db, rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{next: worker}), config.Defaults()), catalog, nil)
	call(http.MethodPost, base+"/snap_checkpoint_0/rollback", request, "old-rollback", revision(), http.StatusConflict, nil)
	call(http.MethodDelete, base+"/snap_checkpoint_0", `{}`, "delete-after-upgrade", 1, http.StatusAccepted, &removed)
	if removed.RuntimeBundleID != next.BundleID {
		t.Fatalf("deletion did not use installed route: %+v", removed)
	}
	removed, err = db.GetOperation(ctx, removed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.deleteVMSnapshot(ctx, &lifecycle.Job{Engine: s.Engine, Op: removed, Runtime: worker}); err != nil {
		t.Fatal(err)
	}
	if worker.released != "capture-snap_checkpoint_0" {
		t.Fatalf("released %q after upgrade", worker.released)
	}
	call(http.MethodGet, base+"/snap_checkpoint_0", "", "", 0, http.StatusNotFound, nil)
}
