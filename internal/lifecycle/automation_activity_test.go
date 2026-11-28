package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/tasks"
)

type automationStandbyRuntime struct {
	*forkRuntime
	rt.NativeGuestControl
	status tasks.Hello
}

func (w *automationStandbyRuntime) GuestExec(_ context.Context, ref rt.ExecutionRef, req rt.ExecRequest) (rt.ExecResult, error) {
	var input tasks.Request
	if ref != w.references["source"] || len(req.Command) != 2 || req.Command[0] != tasks.TaskctlPath || req.Command[1] != "rpc" ||
		json.Unmarshal([]byte(req.Stdin), &input) != nil || input.Method != "hello" {
		return rt.ExecResult{}, errors.New("unexpected standby probe")
	}
	return rt.ExecResult{Stdout: JSON(tasks.Response{Hello: &w.status, Binding: input.Binding})}, nil
}

func TestStandbyIgnoresOnlyVerifiedIdleAutomation(t *testing.T) {
	ctx := t.Context()
	engine, base, _ := nativeForkFixture(t, ctx)
	worker := &automationStandbyRuntime{forkRuntime: base, status: tasks.Hello{Protocol: tasks.ProtocolVersion, Cgroup: true,
		IdleAutomationTasks: []string{"task_waiting"}}}
	engine.runtimes = rt.NewResolver(&createRuntime{}, map[rt.BundleRoute]rt.Adapter{base.route: worker})
	binding, err := engine.DB.GetBinding(ctx, "source-bind")
	if err != nil {
		t.Fatal(err)
	}
	job := Job{Engine: engine, Runtime: worker, Op: registry.Operation{MachineID: binding.MachineID, Request: json.RawMessage(`{}`)}, Binding: binding}
	add := func(id string) {
		t.Helper()
		if _, err := engine.DB.DB().ExecContext(ctx, `INSERT INTO tasks(id,machine_id,binding_generation,task_namespace,guest_task_id,
          start_token,spec_hash,spec_json,state,observed_at,result_json) VALUES(?,?,?,?,?,?,'spec','{}','running',0,'{}')`,
			id, binding.MachineID, binding.Generation, binding.TaskNamespace, id, id); err != nil {
			t.Fatal(err)
		}
	}
	add("task_waiting")
	if err := job.checkNativeStandbyActivity(ctx); err != nil {
		t.Fatalf("idle Automation prevented standby: %v", err)
	}
	worker.status.Unknown = 1
	if err := job.checkNativeStandbyActivity(ctx); err == nil {
		t.Fatal("incomplete Task sample allowed standby")
	}
	worker.status.Unknown = 0
	ids := worker.status.IdleAutomationTasks
	worker.status.IdleAutomationTasks = nil
	if err := job.checkNativeStandbyActivity(ctx); err == nil {
		t.Fatal("working Automation allowed standby")
	}
	worker.status.IdleAutomationTasks = ids
	add("task_ordinary")
	if err := job.checkNativeStandbyActivity(ctx); err == nil {
		t.Fatal("ordinary Task allowed standby")
	}
}
