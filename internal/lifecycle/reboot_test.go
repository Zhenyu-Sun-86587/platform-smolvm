package lifecycle

import (
	"context"
	"testing"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

type recoveredSystemWorker struct {
	*warmDrainTestWorker
	status WorkerLifecycleStatus
}

func (*recoveredSystemWorker) Admit(kind string) error {
	if kind == "delete" {
		return nil
	}
	return rt.ErrUnsupported
}

func (*recoveredSystemWorker) NativeStopContract() bool { return true }

func (w *recoveredSystemWorker) Lifecycle(ctx context.Context, method, id string, ref workerclient.Execution, args, out any) error {
	if method == "GetLifecycleStatus" {
		*out.(*WorkerLifecycleStatus) = w.status
		return nil
	}
	return w.warmDrainTestWorker.Lifecycle(ctx, method, id, ref, args, out)
}

func (w *recoveredSystemWorker) SubmitLaunch(_ context.Context, in rt.LaunchSubmission) (rt.OperationReceipt, error) {
	if in.Expected != w.binding {
		return rt.OperationReceipt{}, registry.ErrStaleObservation
	}
	w.launch = in
	inc := "second-incarnation"
	w.binding.IncarnationID, w.binding.ExecutionEpoch = &inc, in.Expected.ExecutionEpoch+1
	w.disposition = "RUNNING"
	r := w.receipt(in.OperationID, rt.Launch, in.RequestDigest, in.Expected.ExecutionEpoch, nil)
	r.Execution = &rt.ExecutionRef{InstanceID: in.Expected.InstanceID, IncarnationID: inc, ExecutionEpoch: w.binding.ExecutionEpoch}
	w.receipts[in.OperationID] = r
	return r, nil
}

func (w *recoveredSystemWorker) NativeInventory(ctx context.Context, ref rt.ExecutionRef) (rt.NativeInventory, error) {
	inv, err := w.warmDrainTestWorker.NativeInventory(ctx, ref)
	inv.Execution.HostBootID, inv.Execution.PID, inv.Execution.PIDStartTime = "new-boot", 42, 100
	inv.Inventory.Devices = []rt.NativeDevice{{VirtioType: 2}}
	return inv, err
}

func TestRecoveredSystemCanStartOrDelete(t *testing.T) {
	for _, tc := range []struct{ kind, power string }{{"start", "running"}, {"delete", "standby"}} {
		t.Run(tc.kind, func(t *testing.T) {
			ctx := t.Context()
			engine, owner, epoch := runtimeTestEngine(t, ctx, &createRuntime{})
			route := rt.BundleRoute{InstanceID: "serve", BundleID: "bundle"}
			if err := engine.DB.RegisterRuntime(ctx, route, "socket", JSON(map[string]string{"schema": "RuntimeBundle/1"})); err != nil {
				t.Fatal(err)
			}
			template := registry.Template{
				ID: "system", Name: "System", Version: 1, ImageDigest: snapshotManifestDigest,
				Spec: []byte(`{"boot_mode":"system","root_generation_id":"base"}`),
			}
			if err := engine.DB.EnsureTemplate(ctx, template); err != nil {
				t.Fatal(err)
			}
			_, err := engine.DB.DB().ExecContext(ctx, `
				INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
				VALUES ('m','machine','system',1,1,'running','{"boot_mode":"system","template_id":"system"}','{}',0);
				INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,runtime_bundle_id,
					runtime_instance_object_id,execution_epoch,incarnation_id,power_state,observed_state,runtime_identity_json)
				VALUES ('b','m',1,'machine','current','ns','digest','serve','bundle','instance',1,'first',?,'running','{"pid":10,"start_time":12,"boot_id":"old-boot"}');
				UPDATE machines SET current_binding_id='b' WHERE id='m';
				INSERT INTO tasks(id,machine_id,binding_generation,task_namespace,guest_task_id,start_token,spec_hash,spec_json,state,result_json)
				VALUES ('active','m',1,'ns','guest','key','digest','{}','running',NULL),
					('done','m',1,'ns','guest2','key2','digest','{}','succeeded','{"reason":"completed"}'),
					('lost','m',1,'ns','guest3','key3','digest','{}','unknown','{"reason":"previously_unknown"}');`, tc.power)
			if err != nil {
				t.Fatal(err)
			}
			worker := &recoveredSystemWorker{warmDrainTestWorker: &warmDrainTestWorker{
				binding: rt.LaunchBinding{InstanceID: "instance", ExecutionEpoch: 1},
				bundle:  "bundle", receipts: map[string]rt.OperationReceipt{},
			}}
			engine.runtimes = rt.NewResolver(&createRuntime{}, map[rt.BundleRoute]rt.Adapter{route: worker})
			b, err := engine.DB.GetBinding(ctx, "b")
			if err != nil {
				t.Fatal(err)
			}
			worker.status = WorkerLifecycleStatus{Instance: "instance", Epoch: 1, HostBootID: "new-boot", Power: "HIBERNATED", StatePoint: "capture"}
			if engine.observeNativePower(ctx, b, worker) {
				t.Fatal("vacant saved execution projected as stopped")
			}
			worker.status.StatePoint, worker.status.Power = "", "STOPPED"
			worker.binding.ExecutionEpoch++
			if engine.observeNativePower(ctx, b, worker) {
				t.Fatal("different epoch projected as stopped")
			}
			worker.binding.ExecutionEpoch--
			other := "different-incarnation"
			worker.binding.IncarnationID = &other
			if engine.observeNativePower(ctx, b, worker) {
				t.Fatal("occupied binding projected as stopped")
			}
			worker.binding.IncarnationID = nil
			if !engine.observeNativePower(ctx, b, worker) {
				t.Fatal("fenced execution still live")
			}
			m, err := engine.DB.GetMachine(ctx, "m")
			if err != nil {
				t.Fatal(err)
			}
			b = *m.CurrentBinding
			if m.DesiredPower != "stopped" || b.PowerState != registry.PowerStopped || b.IncarnationID != "" ||
				b.ExecutionEpoch != 1 || b.ObservedState != "stopped" || b.Availability != "blocked" || len(b.RuntimeIdentity) > 0 {
				t.Fatal(b)
			}
			for _, task := range []struct{ id, state, reason string }{
				{"active", "unknown", "host_boot_changed"},
				{"done", "succeeded", "completed"},
				{"lost", "unknown", "previously_unknown"},
			} {
				var state, reason string
				err := engine.DB.ReadDB().QueryRowContext(ctx, `SELECT state,json_extract(result_json,'$.reason')
					FROM tasks WHERE id=?`, task.id).Scan(&state, &reason)
				if err != nil || state != task.state || reason != task.reason {
					t.Fatalf("task %s: state=%s reason=%s error=%v", task.id, state, reason, err)
				}
			}
			request := registry.AcceptRequest{
				PrincipalID: owner, Epoch: epoch, Kind: tc.kind, Key: tc.kind,
				Scope: "POST /v1/machines/m/" + tc.kind, MachineID: "m",
				ExpectedRevision: m.Revision, ExpectedGeneration: b.Generation, ExpectedPowerState: registry.PowerStopped,
				Request: JSON(map[string]any{}), AdmitRuntime: engine.AdmitRuntime,
			}
			if tc.kind == "delete" {
				request.Scope = "DELETE /v1/machines/m"
				request.AdmitNative = engine.AdmitNativeDelete
			}
			op, _, err := engine.DB.Accept(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			if err = engine.drive(ctx, op); err != nil {
				t.Fatal(err)
			}
			done, err := engine.DB.GetOperation(ctx, op.ID)
			if err != nil || done.State != registry.Succeeded {
				t.Fatal(done.State, string(done.Error), err)
			}
			if tc.kind == "delete" {
				if !worker.retired {
					t.Fatal("Worker did not retire the instance")
				}
			} else {
				b, err = engine.DB.GetBinding(ctx, "b")
				if err != nil || b.ExecutionEpoch != 2 || b.IncarnationID != "second-incarnation" || b.PowerState != registry.PowerRunning ||
					worker.launch.Parameters.Disks[0].AttachmentID != "b-root" {
					t.Fatal(b, err)
				}
			}
		})
	}
}

func TestRebootDrainsConfiguredGoldenAndReadyChild(t *testing.T) {
	e, w, p := newPoolTestEngine(t)
	e.Config.WarmPool = []config.WarmPoolProfile{p}
	for range 8 {
		if err := e.maintainWarmPool(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	slots, err := e.warmSlots(t.Context())
	if err != nil || len(slots) != 1 || len(w.instances) != 2 {
		t.Fatal(slots, err)
	}
	for name, slot := range slots {
		if slot.ready == "" {
			t.Fatal("no ready witness")
		}
		var before []*unpublishedWarmWorker
		for _, inst := range w.instances {
			before = append(before, inst)
			inst.binding.IncarnationID = nil
		}
		for range 3 {
			if err := e.maintainWarmPool(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		slots, err = e.warmSlots(t.Context())
		if err != nil || slots[name].claim != warmSlotRetired || slots[name].childJSON.Valid {
			t.Fatal(slots[name], err)
		}
		for _, inst := range before {
			if !inst.retired || len(inst.calls) != 1 || inst.calls[0] != "retire" {
				t.Fatal(inst.calls)
			}
		}
	}
}
