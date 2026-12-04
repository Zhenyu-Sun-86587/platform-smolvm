package platformapi

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/snapshots"
)

type scheduledResizeRuntime struct {
	rt.Adapter
	workerclient.BindingControl
	lostReplies int
	operation   string
	completed   bool
	slot        rt.LaunchBinding
}

var resizeExecution = workerclient.Execution{InstanceID: "instance", IncarnationID: "execution", Epoch: 1}

func (*scheduledResizeRuntime) Ready(context.Context) error { return nil }

func (w *scheduledResizeRuntime) DiscoverLaunchBinding(_ context.Context, name string) (rt.LaunchBinding, error) {
	if name != "machine" {
		return rt.LaunchBinding{}, rt.ErrInvalid
	}
	return w.slot, nil
}

func (*scheduledResizeRuntime) Admit(kind string) error {
	if kind == "configure" {
		return nil
	}
	return rt.ErrUnsupported
}

func (*scheduledResizeRuntime) ComputeResources(_ context.Context, ref workerclient.Execution) (workerclient.ComputeResources, error) {
	return workerclient.ComputeResources{
		Execution: ref, Profile: "parked-capture", Capabilities: map[string]workerclient.ComputeCapability{"balloon": {Supported: true, Available: true}},
		Observed: json.RawMessage(`{"memory_mib":512,"balloon":{"target_mib":0,"actual_mib":0}}`),
	}, nil
}

func (w *scheduledResizeRuntime) ResizeResources(_ context.Context, id string, ref workerclient.Execution, change workerclient.ResourceChange) (workerclient.ResizeReceipt, error) {
	if ref != resizeExecution || !strings.HasSuffix(id, "-balloon") || w.operation != "" && w.operation != id ||
		change.Kind != "balloon" || change.TargetMiB == nil || *change.TargetMiB != 32 {
		return workerclient.ResizeReceipt{}, errors.New("resize did not reuse the fenced intent")
	}
	w.operation = id
	if w.lostReplies > 0 {
		w.lostReplies--
		return workerclient.ResizeReceipt{}, rt.ErrUnavailable
	}
	if !w.completed {
		return workerclient.ResizeReceipt{Phase: "NEW", Decision: "NONE", Revision: 1}, nil
	}
	return workerclient.ResizeReceipt{Phase: "COMPLETED", Decision: "NONE", Revision: 2, Resize: &workerclient.ResourceProgress{
		OperationID: id, Change: change, Stage: "completed", Observed: json.RawMessage(`{"balloon":{"target_mib":32,"actual_mib":32}}`),
	}}, nil
}

func (w *scheduledResizeRuntime) WaitOperationChange(_ context.Context, change rt.OperationChange) (bool, error) {
	if change.OperationID != w.operation || change.InstanceID != resizeExecution.InstanceID || change.Revision != 1 {
		return false, errors.New("resize wait is missing the Worker operation scope or revision")
	}
	w.completed = true
	return true, nil
}

func TestManagedResizeSettlesThroughScheduler(t *testing.T) {
	for _, name := range []string{"new_receipt", "lost_submission_reply", "stopped", "stale_stopped_slot"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "registry.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			route := rt.BundleRoute{InstanceID: "resize-serve", BundleID: "resize-bundle"}
			if err := db.RegisterRuntime(ctx, route, "resize.sock", json.RawMessage(`{}`)); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTemplate(ctx, registry.Template{ID: "system", Name: "System", Version: 1, ImageDigest: "sha256:image"}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.DB().ExecContext(ctx, `INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
			VALUES ('machine','machine','system',1,1,'running','{"boot_mode":"system"}','{}',0);
			INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,runtime_bundle_id,
				runtime_instance_object_id,execution_epoch,incarnation_id,power_state,observed_state,runtime_identity_json)
			VALUES ('binding','machine',1,'machine','current','ns','digest','resize-serve','resize-bundle','instance',1,'execution','running','running','{"pid":10,"start_time":12}');
			UPDATE machines SET current_binding_id='binding' WHERE id='machine'`); err != nil {
				t.Fatal(err)
			}
			worker := &scheduledResizeRuntime{slot: rt.LaunchBinding{InstanceID: resizeExecution.InstanceID, ExecutionEpoch: resizeExecution.Epoch}}
			request := `{"resources":{"balloon_target_mib":32},"expected_generation":1}`
			wantResult, wantResources := `"actual_mib":32`, `"balloon_target_mib":32`
			wantState, wantEffect := registry.Succeeded, registry.EffectApplied
			switch name {
			case "lost_submission_reply":
				worker.lostReplies = 2
			case "stopped", "stale_stopped_slot":
				if _, err := db.DB().ExecContext(ctx, `UPDATE runtime_bindings SET power_state='stopped',observed_state='stopped';
					UPDATE machines SET desired_power='stopped'`); err != nil {
					t.Fatal(err)
				}
				request = `{"resources":{"cpu_count":2,"memory_mib":1536},"expected_generation":1}`
				wantResult, wantResources = `"status":"applies_on_start"`, `"cpu_count":2,"memory_mib":1536`
				if name == "stale_stopped_slot" {
					worker.slot.ExecutionEpoch++
					wantState, wantEffect = registry.Failed, registry.EffectNone
					wantResult = `"code":"STATE_CONFLICT"`
				}
			}
			cfg := config.Defaults()
			cfg.StateDir = t.TempDir()
			engine := lifecycle.New(db, rt.NewResolver(worker, map[rt.BundleRoute]rt.Adapter{route: worker}), cfg)
			s := New(engine, &snapshots.Catalog{DB: db, Stage: t.TempDir()}, nil)
			owner, err := s.Auth.Bootstrap(ctx, "owner", "resize-test-password")
			if err != nil {
				t.Fatal(err)
			}
			control, err := db.Control(ctx)
			if err != nil {
				t.Fatal(err)
			}
			op, _, err := db.Accept(ctx, registry.AcceptRequest{
				Kind: "configure", MachineID: "machine", PrincipalID: owner.ID, ExpectedGeneration: 1,
				ExpectedRevision: 1, Epoch: control.ControlEpoch, Key: name, Scope: "PATCH /v1/machines/machine", Heavy: true,
				Request: json.RawMessage(request), AdmitRuntime: s.AdmitRuntime,
			})
			if err != nil {
				t.Fatal(err)
			}
			finished := make(chan struct{})
			go func() { defer close(finished); s.Run(ctx) }()
			defer func() { cancel(); <-finished }()
			if err := db.Until(ctx, op.ID, func() (bool, error) {
				op, err = db.GetOperation(ctx, op.ID)
				return op.Terminal(), err
			}); err != nil || op.State != wantState || op.Effect != wantEffect || !strings.Contains(string(op.Result)+string(op.Error), wantResult) {
				t.Fatalf("unexpected operation outcome: %s/%s %s %s %v", op.State, op.Stage, op.Result, op.Error, err)
			}
			machine, err := db.GetMachine(ctx, "machine")
			if err != nil || strings.Contains(string(machine.Spec), wantResources) != (wantState == registry.Succeeded) {
				t.Fatalf("unexpected stored resources: %s %v", machine.Spec, err)
			}
		})
	}
}
