package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/tasks"
)

type automationForkRuntime struct {
	*forkRuntime
	rt.NativeGuestControl
	barrier    *tasks.Capture
	canDispose bool
	disposed   bool
}

func (w *automationForkRuntime) GuestExec(_ context.Context, ref rt.ExecutionRef, req rt.ExecRequest) (rt.ExecResult, error) {
	var input tasks.Request
	if len(req.Command) != 2 || req.Command[0] != tasks.TaskctlPath || req.Command[1] != "rpc" ||
		json.Unmarshal([]byte(req.Stdin), &input) != nil || input.Binding == nil {
		return rt.ExecResult{}, errors.New("unexpected managed Fork Guest request")
	}
	out := tasks.Response{Binding: input.Binding}
	switch input.Method {
	case "hello":
		out.Hello = &tasks.Hello{Protocol: tasks.ProtocolVersion, Cgroup: true, Barrier: w.barrier}
	case "prepare_managed_fork":
		if input.Policy != "automations" || ref.InstanceID != "source" {
			return rt.ExecResult{}, errors.New("invalid capture selection")
		}
		now := time.Now().UTC()
		w.barrier = &tasks.Capture{OperationID: input.OperationID, Purpose: "managed_agent_fork", Policy: input.Policy,
			Source: *input.Binding, Ready: true, ReadyAt: &now,
			Frozen: []tasks.FrozenTask{{ID: "task_source", ManagedPayload: &tasks.ManagedPayload{AutomationRunID: "arun_source"}}}}
		out.Capture = w.barrier
	case "finish_capture":
		if ref.InstanceID != "source" || w.barrier == nil {
			return rt.ExecResult{}, errors.New("invalid source thaw")
		}
		w.barrier = nil
	case "complete_managed_fork":
		if ref.InstanceID == "source" || w.barrier != nil || input.Source == nil || input.Source.MachineID != "source" {
			return rt.ExecResult{}, errors.New("invalid child disposition")
		}
		if !w.canDispose {
			return rt.ExecResult{}, rt.ErrUnavailable
		}
		w.disposed = true
	default:
		return rt.ExecResult{}, errors.New("unexpected managed Fork Task command")
	}
	return rt.ExecResult{Stdout: JSON(out)}, nil
}

func TestManagedAutomationForkPublishesPausedDefinitionsOnlyAfterDisposition(t *testing.T) {
	t.Run("default", func(t *testing.T) { testManagedAutomationFork(t, false) })
	t.Run("isolated targets", func(t *testing.T) { testManagedAutomationFork(t, true) })
}

func testManagedAutomationFork(t *testing.T, isolated bool) {
	ctx := t.Context()
	engine, base, req := nativeForkFixture(t, ctx)
	worker := &automationForkRuntime{forkRuntime: base}
	engine.runtimes = rt.NewResolver(&createRuntime{}, map[rt.BundleRoute]rt.Adapter{base.route: worker})
	var exists bool
	if err := engine.DB.ReadDB().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='automation_jobs')").Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if !exists {
		ddl, err := os.ReadFile("../../migrations/pending/automation.sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := engine.DB.DB().ExecContext(ctx, string(ddl)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := engine.DB.DB().ExecContext(ctx, `INSERT INTO operations(id,control_epoch,principal_id,machine_id,binding_id,binding_generation,
        kind,state,stage,request_json,effect,created_at,updated_at,heavy,worker_id,runtime_instance_id,runtime_bundle_id)
        SELECT 'op_source',?,?,'source',id,generation,'task_start','succeeded','done','{}','applied',0,0,0,worker_id,runtime_instance_id,runtime_bundle_id
        FROM runtime_bindings WHERE id='source-bind'`, req.Epoch, req.PrincipalID); err != nil {
		t.Fatal(err)
	}
	tx, err := engine.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	active := automation.JobRecord{Job: automation.Job{ID: automation.JobID("source", "/workspace/active.run.ts"), MachineID: "source",
		EntryPath: "/workspace/active.run.ts", State: "background", Generation: 5, SourceHash: "digest", SourceDeviceID: "device_source",
		Registrations: []automation.Registration{{ID: "reg_1", Kind: "trigger", Toolkit: "github", Alias: "qa", ProviderID: "trigger_source"}}},
		PrincipalID: req.PrincipalID, RunID: "arun_source"}
	run := automation.RunRecord{Run: automation.Run{ID: active.RunID, MachineID: "source", TaskID: "task_source", JobID: active.ID,
		OperationID: "op_source", Generation: active.Generation, State: "background", EntryPath: active.EntryPath}, JobKey: active.ID,
		PrincipalID: req.PrincipalID, BindingID: "source-bind", BindingGeneration: 1, ProofHash: "proof"}
	if err := automation.SaveRun(ctx, tx, run); err != nil {
		t.Fatal(err)
	}
	for _, job := range []automation.JobRecord{active,
		{Job: automation.Job{ID: automation.JobID("source", "/workspace/blocked.run.ts"), MachineID: "source", EntryPath: "/workspace/blocked.run.ts", State: "blocked", Generation: 2}, PrincipalID: req.PrincipalID},
		{Job: automation.Job{ID: automation.JobID("source", "/workspace/failed.run.ts"), MachineID: "source", EntryPath: "/workspace/failed.run.ts", State: "failed", Generation: 2}, PrincipalID: req.PrincipalID}} {
		if err := automation.SaveJob(ctx, tx, job); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	req.Request = JSON(map[string]bool{"isolated": isolated})
	op, _, err := engine.DB.Accept(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	read := func() registry.Operation {
		t.Helper()
		current, err := engine.DB.GetOperation(ctx, op.ID)
		if err != nil {
			t.Fatal(err)
		}
		return current
	}
	for i := 0; i < 2; i++ {
		if err := engine.drive(ctx, read()); err != nil {
			t.Fatal(err)
		}
	}
	child := read().Children[0]
	childJobID := automation.JobID(child.MachineID, active.EntryPath)
	if child.State == "ready" || worker.disposed || worker.barrier != nil {
		t.Fatal("source thaw and unpublished child not preserved")
	}
	if _, err := automation.GetJob(ctx, engine.DB.ReadDB(), childJobID); !errors.Is(err, registry.ErrNotFound) {
		t.Fatalf("unverified child has a Job: %v", err)
	}

	worker.canDispose = true
	if err := engine.drive(ctx, read()); err != nil {
		t.Fatal(err)
	}
	current := read()
	if isolated {
		if !worker.disposed || current.Children[0].State != "ready" {
			t.Fatalf("isolated child published without disposing the copied process: %s", current.Result)
		}
		for _, target := range current.Children {
			spec, err := engine.DB.GetMachineSpec(ctx, target.MachineID)
			if err != nil || spec.Current.Isolated == nil || !*spec.Current.Isolated {
				t.Fatalf("batch child has different isolation: %+v %v", target, err)
			}
			rows, err := readCopyableAutomationJobs(ctx, engine.DB.ReadDB(), target.MachineID)
			if target.State != "ready" {
				if err != nil || len(rows) != 0 {
					t.Fatalf("unpublished isolated child received definitions: %+v %v", rows, err)
				}
				continue
			}
			if err != nil || len(rows) != 2 {
				t.Fatalf("isolated batch child did not receive the paused definitions: %+v %v", rows, err)
			}
			for _, job := range rows {
				if job.State != "paused" || job.SourceDeviceID != "" || job.SourceBinding != "unbound" || job.TaskID != "" ||
					job.RunID != "" || job.SourceCredentialID != "" {
					t.Fatalf("isolated batch child retained execution authority: %+v", job)
				}
			}
		}
	}
	wantDevice := active.SourceDeviceID
	if isolated {
		wantDevice = ""
	}
	childJob, err := automation.GetJob(ctx, engine.DB.ReadDB(), childJobID)
	if err != nil || !worker.disposed || current.Children[0].State != "ready" || childJob.State != "paused" || childJob.TaskID != "" ||
		childJob.Generation != 1 || childJob.SourceDeviceID != wantDevice || len(childJob.Registrations) != 1 || childJob.Registrations[0].ProviderID != "" {
		t.Fatalf("managed child projection %+v %#v: %v", childJob, current, err)
	}
	source, err := automation.GetJob(ctx, engine.DB.ReadDB(), active.ID)
	if err != nil || source.State != "background" || source.Registrations[0].ProviderID != "trigger_source" {
		t.Fatalf("source changed: %+v %v", source, err)
	}
	var paused struct {
		Count int `json:"paused_automations"`
	}
	if err := json.Unmarshal(current.Result, &paused); err != nil || paused.Count != 2 {
		t.Fatalf("paused count: %s %v", current.Result, err)
	}
	excluded := automation.JobID(child.MachineID, "/workspace/failed.run.ts")
	if _, err := automation.GetJob(ctx, engine.DB.ReadDB(), excluded); !errors.Is(err, registry.ErrNotFound) {
		t.Fatalf("failed Job copied: %v", err)
	}
}
