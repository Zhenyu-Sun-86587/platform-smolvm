package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/snapshots"
)

type checkpointRetirementWorker struct {
	*recoveredSystemWorker
	workerclient.BindingControl
	decisions map[string]bool
	attempts  []string
}

func (w *checkpointRetirementWorker) ReleaseStatePoint(_ context.Context, id, digest, operation, bundle string) error {
	if digest != "sha256:fixture" || id != "capture-"+operation || bundle != "bundle" {
		return rt.ErrInvalid
	}
	w.attempts = append(w.attempts, id)
	alreadyReleased := w.decisions[id]
	w.decisions[id] = true
	if id == "capture-snap_second" && !alreadyReleased {
		return rt.ErrUnavailable
	}
	return nil
}

func TestMachineDeleteResumesCheckpointReleaseWithoutListingReleasedPoints(t *testing.T) {
	ctx := t.Context()
	official := &createRuntime{}
	e, owner, epoch := runtimeTestEngine(t, ctx, official)
	route := rt.BundleRoute{InstanceID: "serve", BundleID: "bundle"}
	if err := e.DB.RegisterRuntime(ctx, route, "socket", json.RawMessage(`{"contracts":{"state_reader_id":"test-reader"}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DB.DB().ExecContext(ctx, `INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES ('m','machine','t1',1,1,'stopped','{"boot_mode":"system"}','{}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,runtime_bundle_id,
			runtime_instance_object_id,execution_epoch,incarnation_id,power_state,observed_state)
		VALUES ('b','m',1,'machine','current','ns','digest','serve','bundle','instance',1,'','stopped','stopped');
		UPDATE machines SET current_binding_id='b' WHERE id='m'`); err != nil {
		t.Fatal(err)
	}
	for _, point := range []struct{ id, manifest string }{
		{"snap_first", `{"machine_checkpoint":true}`},
		{"snap_second", `{"machine_checkpoint":true}`},
		{"snap_named", `{}`},
	} {
		if _, err := e.DB.DB().ExecContext(ctx, `INSERT INTO operations
			(id,control_epoch,principal_id,machine_id,binding_id,binding_generation,runtime_name,kind,state,stage,request_json,effect,created_at,updated_at,worker_id,runtime_instance_id,runtime_bundle_id,heavy)
			VALUES (?,?,?,'m','b',1,'machine','vm_snapshot','succeeded','completed','{}','applied',1,1,'local-worker','serve','bundle',1);
			INSERT INTO snapshots(id,source_machine_id,source_generation,purpose,label,task_content,state,relative_path,sha256,manifest_json,provenance,created_at)
			VALUES (?,'m',1,'recovery','','unknown','ready',?,'sha256:fixture',?,'worker',1);
			INSERT INTO vm_snapshot_provenance VALUES(?,?,'serve','bundle','test-reader',?)`,
			point.id, epoch, owner, point.id, point.id, point.manifest, point.id, point.id, "capture-"+point.id); err != nil {
			t.Fatal(err)
		}
	}
	next := route
	next.BundleID = "new-bundle"
	if err := e.DB.UpgradeRuntimeBundle(ctx, next, "socket", route.BundleID, json.RawMessage(`{"contracts":{"state_reader_id":"new-reader"}}`)); err != nil {
		t.Fatal(err)
	}
	worker := &checkpointRetirementWorker{recoveredSystemWorker: &recoveredSystemWorker{warmDrainTestWorker: &warmDrainTestWorker{
		binding: rt.LaunchBinding{InstanceID: "instance", ExecutionEpoch: 1}, bundle: next.BundleID, receipts: map[string]rt.OperationReceipt{},
	}}, decisions: map[string]bool{}}
	e.runtimes = rt.NewResolver(official, map[rt.BundleRoute]rt.Adapter{next: worker})
	deleteRequest := registry.AcceptRequest{PrincipalID: owner, Epoch: epoch, Kind: "delete", Key: "delete",
		Scope: "DELETE /v1/machines/m", MachineID: "m", ExpectedRevision: 1, ExpectedGeneration: 1,
		AdmitRuntime: e.AdmitRuntime, AdmitNative: e.AdmitNativeDelete}
	op, _, err := e.DB.Accept(ctx, deleteRequest)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.drive(ctx, op); !errors.Is(err, rt.ErrUnavailable) {
		t.Fatalf("lost release receipt: %v", err)
	}
	catalog := snapshots.Catalog{DB: e.DB}
	points, err := catalog.ListCheckpoints(ctx, "m")
	if err != nil || len(points) != 1 || points[0].ID != "snap_second" || points[0].State != "deleting" {
		t.Fatal(points, err)
	}
	active, err := e.DB.GetOperation(ctx, op.ID)
	if err != nil || active.Terminal() {
		t.Fatal(active, err)
	}
	_, _, err = e.DB.Accept(ctx, registry.AcceptRequest{PrincipalID: owner, Epoch: epoch, Kind: rt.VMSnapshot, Key: "new",
		Scope: "POST /v1/machines/m/checkpoints", MachineID: "m", ExpectedGeneration: 1, AdmitRuntime: func(rt.BundleRoute, string) error { return nil }})
	if !errors.Is(err, registry.ErrOperationActive) {
		t.Fatalf("capture admission during deletion: %v", err)
	}
	e = New(e.DB, e.runtimes, e.Config)
	if err := e.drive(ctx, active); err != nil {
		t.Fatal(err)
	}
	done, err := e.DB.GetOperation(ctx, op.ID)
	if err != nil || done.State != registry.Succeeded || !slices.Equal(worker.attempts, []string{"capture-snap_first", "capture-snap_second", "capture-snap_second"}) {
		t.Fatal(done.State, worker.attempts, err)
	}
	points, err = catalog.ListCheckpoints(ctx, "m")
	if err != nil || len(points) != 0 {
		t.Fatal(points, err)
	}
	named, err := catalog.Get(ctx, "snap_named")
	if err != nil || named.State != "ready" || named.Checkpoint {
		t.Fatal(named.State, named.Checkpoint, err)
	}
}
