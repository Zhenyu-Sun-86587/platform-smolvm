package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

func TestPressureStopProjectsExactReceiptAndRequiresExplicitStart(t *testing.T) {
	ctx := t.Context()
	engine, _, _ := runtimeTestEngine(t, ctx, &createRuntime{})
	db := engine.DB
	route := rt.BundleRoute{InstanceID: "serve", BundleID: "bundle"}
	if err := db.RegisterRuntime(ctx, route, "isolation-socket", JSON(map[string]string{"schema": "RuntimeBundle/1"})); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, `
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES ('m_pressure','pressure','t1',1,1,'running','{}','{}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,runtime_bundle_id)
		VALUES ('b_pressure','m_pressure',1,'pressure','current','ns_pressure','digest','serve','bundle');
		UPDATE machines SET current_binding_id='b_pressure' WHERE id='m_pressure';
		INSERT INTO tasks(id,machine_id,binding_generation,task_namespace,guest_task_id,start_token,spec_hash,spec_json,state,observed_at,result_json)
		VALUES ('task_active','m_pressure',1,'ns_pressure','guest_active','key-active','digest','{}','running',1,'{}');`); err != nil {
		t.Fatal(err)
	}
	ref := rt.ExecutionRef{InstanceID: "native-object", IncarnationID: "native-incarnation", ExecutionEpoch: 7}
	worker := &nativePowerRuntime{route: route, execution: ref, disposition: "STANDBY"}
	binding, err := db.GetBinding(ctx, "b_pressure")
	if err != nil || !engine.observeNativePower(ctx, binding, worker) {
		t.Fatal("failed to persist native standby binding", err)
	}
	binding, err = db.GetBinding(ctx, binding.ID)
	if err != nil || binding.PowerState != registry.PowerStandby {
		t.Fatal(binding, err)
	}
	_, _ = worker.SubmitNative(ctx, rt.NativeSubmission{OperationID: "worker-pressure-stop", Expected: ref, Kind: "stop"})
	var status WorkerLifecycleStatus
	err = json.Unmarshal([]byte(`{"power":"STOPPED","stop_reason":"oom_pressure_evicted","instance_id":"native-object","execution_epoch":7,
		"last_decision":{"operation_id":"worker-pressure-stop","kind":"stop","origin":"pressure","stage":"completed"}}`), &status)
	if err != nil {
		t.Fatal(err)
	}
	wrong := "wrong-incarnation"
	worker.receipt.ExpectedIncarnationID = &wrong
	if err = engine.projectAutoPower(ctx, binding, worker, status, status.Decision.ID, ""); !errors.Is(err, registry.ErrStaleObservation) {
		t.Fatalf("accepted stop of a different incarnation: %v", err)
	}
	worker.receipt.ExpectedIncarnationID = &ref.IncarnationID
	if err = engine.projectAutoPower(ctx, binding, worker, status, status.Decision.ID, ""); err != nil {
		t.Fatal(err)
	}
	m, err := db.GetMachine(ctx, binding.MachineID)
	if err != nil || m.DesiredPower != "stopped" || m.CurrentBinding == nil ||
		!pressureEvictedBinding(*m.CurrentBinding) || m.CurrentBinding.ExecutionRef() != ref {
		t.Fatalf("durable evicted execution: %+v, %v", m, err)
	}
	var taskState, taskReason string
	err = db.ReadDB().QueryRowContext(ctx, `SELECT state,json_extract(result_json,'$.reason') FROM tasks WHERE id='task_active'`).Scan(&taskState, &taskReason)
	if err != nil || taskState != "interrupted" || taskReason != registry.ReasonOOMPressureEvicted {
		t.Fatalf("exited execution left a running task: %s, %s, %v", taskState, taskReason, err)
	}
	// The persisted retirement blocks ingress even while the broker is unavailable.
	_, _, err = engine.workerAccess(ctx, auth.Principal{}, *m.CurrentBinding, nil, AccessEndpoint{})
	var refusal *Failure
	if !errors.As(err, &refusal) || refusal.Code != "OOM_PRESSURE_EVICTED" {
		t.Fatalf("ingress tried to wake the evicted execution: %v", err)
	}
}

func TestAccessRetriesPressureOnlyOnceWithSameWakeIdentity(t *testing.T) {
	attempts := 0
	ref := workerclient.Execution{InstanceID: "instance", Epoch: 2}
	worker := accessPolicyWorker{policyCall(func(_ context.Context, method, key string, expected workerclient.Execution, _, _ any) error {
		attempts++
		if method != "RequestWake" || key != "wake-admit" || expected != ref {
			t.Fatalf("wake admission identity changed on retry: %s %s %+v", method, key, expected)
		}
		return &workerclient.Fault{Code: "E_RESOURCE_PRESSURE"}
	})}
	if err := worker.Lifecycle(t.Context(), "RequestWake", "wake-admit", ref, nil, nil); !errors.Is(err, rt.ErrResourcePressure) || attempts != 2 {
		t.Fatalf("pressure attempts=%d, err=%v", attempts, err)
	}
}
