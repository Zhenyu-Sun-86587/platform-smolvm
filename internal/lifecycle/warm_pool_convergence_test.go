package lifecycle

import (
	"context"
	"errors"
	"strings"
	"testing"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

// Serve decorates aggregate fork receipts with live child inventory. Once
// the child exits even a previously completed aggregate can return stale.
type poolWorker struct {
	*warmDrainTestWorker
	rt.NativeGuestControl
	instances map[string]*unpublishedWarmWorker
}

func (w *poolWorker) DiscoverLaunchBinding(ctx context.Context, name string) (rt.LaunchBinding, error) {
	inst := w.instances[name]
	if inst == nil {
		inst = &unpublishedWarmWorker{evidenceMode: "valid", warmDrainTestWorker: &warmDrainTestWorker{binding: rt.LaunchBinding{InstanceID: name}, bundle: w.bundle, receipts: w.receipts}}
		w.instances[name] = inst
	}
	return inst.DiscoverLaunchBinding(ctx, name)
}

func (w *poolWorker) SubmitLaunch(_ context.Context, in rt.LaunchSubmission) (rt.OperationReceipt, error) {
	inst := w.instances[in.Parameters.Name]
	inc := in.Expected.InstanceID + "-inc"
	inst.launch = in
	inst.disposition = "RUNNING"
	inst.binding.IncarnationID, inst.binding.ExecutionEpoch = &inc, 1
	r := inst.receipt(in.OperationID, in.Kind, in.RequestDigest, 0, nil)
	r.Execution = &rt.ExecutionRef{InstanceID: in.Expected.InstanceID, IncarnationID: inc, ExecutionEpoch: 1}
	w.receipts[in.OperationID] = r
	return r, nil
}

func (w *poolWorker) GuestExec(context.Context, rt.ExecutionRef, rt.ExecRequest) (rt.ExecResult, error) {
	return rt.ExecResult{Stdout: []byte(strings.Repeat("1", 32))}, nil
}
func (w *poolWorker) SubmitNative(ctx context.Context, in rt.NativeSubmission) (rt.OperationReceipt, error) {
	inst := w.instances[in.Expected.InstanceID]
	if in.Kind != rt.Standby {
		return inst.SubmitNative(ctx, in)
	}
	inst.disposition = "STANDBY"
	r := inst.receipt(in.OperationID, in.Kind, in.RequestDigest, in.Expected.ExecutionEpoch, &in.Expected.IncarnationID)
	r.Native = &rt.NativeProgress{Stage: "complete", Mode: "managed", SourceDisposition: "STANDBY"}
	w.receipts[in.OperationID] = r
	return r, nil
}
func (w *poolWorker) NativeInventory(ctx context.Context, ref rt.ExecutionRef) (rt.NativeInventory, error) {
	inv, err := w.instances[ref.InstanceID].NativeInventory(ctx, ref)
	inv.Execution.PID, inv.Execution.PIDStartTime, inv.Execution.HostBootID = 37, 5, "boot"
	return inv, err
}
func (w *poolWorker) Lifecycle(ctx context.Context, method, id string, ref workerclient.Execution, args, out any) error {
	return w.instances[ref.InstanceID].Lifecycle(ctx, method, id, ref, args, out)
}
func (w *poolWorker) SubmitFork(ctx context.Context, f rt.ForkSubmission) (rt.OperationReceipt, error) {
	child := w.instances[f.Parameters.Children[0]]
	child.launch.OperationID = f.OperationID + "-child"
	inc := child.binding.InstanceID + "-inc"
	child.binding.IncarnationID, child.binding.ExecutionEpoch = &inc, 1
	child.disposition = "RUNNING"
	r := w.instances[f.Expected.InstanceID].receipt(f.OperationID, f.Kind, f.RequestDigest, f.Expected.ExecutionEpoch, &f.Expected.IncarnationID)
	r.Fork = &rt.ForkProgress{OriginalSourceDisposition: "STANDBY", SourceReleased: true, Children: []rt.ForkChildReceipt{{Name: child.binding.InstanceID, InstanceID: child.binding.InstanceID, IncarnationID: &inc, ExecutionEpoch: 1, Phase: "COMPLETED", OperationID: child.launch.OperationID}}}
	w.receipts[f.OperationID] = r
	return w.QueryOperation(ctx, f.OperationID)
}
func (w *poolWorker) QueryOperation(ctx context.Context, id string) (rt.OperationReceipt, error) {
	r, err := w.warmDrainTestWorker.QueryOperation(ctx, id)
	if err != nil || r.Fork == nil {
		return r, err
	}
	child := w.instances[r.Fork.Children[0].Name]
	if child.binding.IncarnationID == nil {
		return rt.OperationReceipt{}, &rt.Error{Code: "CONFLICT", NativeCode: "E_STALE_EXECUTION"}
	}
	return child.QueryOperation(ctx, id)
}

func TestWarmPoolRestartResizeAndDrain(t *testing.T) {
	ctx := t.Context()
	e, _, _ := runtimeTestEngine(t, ctx, &createRuntime{})
	route := rt.BundleRoute{WorkerID: rt.LocalWorkerID, InstanceID: "serve", LocalInstanceID: "serve", BundleID: "bundle"}
	worker := &poolWorker{warmDrainTestWorker: &warmDrainTestWorker{bundle: route.BundleID, receipts: map[string]rt.OperationReceipt{}}, instances: map[string]*unpublishedWarmWorker{}}
	e.runtimes = rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{route: worker})
	if err := e.DB.RegisterRuntime(ctx, route, "socket", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	tpl := registry.Template{ID: "system", Name: "System", Version: 1, GuestRelease: rt.SystemBootProfile, ImageDigest: "sha256:" + strings.Repeat("3", 64), Spec: []byte(`{"boot_mode":"system","root_generation_id":"root","managed_ssh":true}`)}
	if err := e.DB.EnsureTemplate(ctx, tpl); err != nil {
		t.Fatal(err)
	}
	p := config.WarmPoolProfile{TemplateID: tpl.ID, RuntimeInstanceID: route.InstanceID, CPUCount: 2, MemoryMiB: 2048}
	resize := func(n int) {
		t.Helper()
		targets := []config.WarmPoolTarget{{WarmPoolProfile: p, TargetReady: n}}
		if _, err := e.DB.DB().ExecContext(ctx, `UPDATE meta SET settings_json=json_set(settings_json,'$.warm_pool',json(?))`, string(JSON(targets))); err != nil {
			t.Fatal(err)
		}
	}
	tick := func() {
		t.Helper()
		if err := e.maintainWarmPool(ctx); err != nil && !errors.Is(err, rt.ErrUnavailable) {
			t.Fatal(err)
		}
	}
	converge := func(n int) {
		t.Helper()
		for range 25 {
			tick()
		}
		var ready, warming, draining int
		err := e.DB.ReadDB().QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE ready_incarnation<>'' AND claimed_operation=''),
     count(*) FILTER(WHERE ready_incarnation='' AND claimed_operation=''),
     count(*) FILTER(WHERE claimed_operation='@draining') FROM warm_pool_slots`).Scan(&ready, &warming, &draining)
		if err != nil || ready != n || warming != 0 || draining != 0 {
			t.Fatalf("target %d, got ready=%d warming=%d draining=%d: %v", n, ready, warming, draining, err)
		}
		live := 0
		for _, inst := range worker.instances {
			if inst.binding.IncarnationID != nil {
				live++
			} else if !inst.retired {
				t.Fatal("leaked Worker binding", inst.binding)
			}
		}
		if live != 2*n {
			t.Fatalf("%d live private instances, want %d", live, 2*n)
		}
	}
	resize(1)
	tick() // Crash after reserving an empty golden, before submitting launch.
	if _, err := e.DB.DB().ExecContext(ctx, "UPDATE warm_pool_slots SET preparation_started_ms=1"); err != nil {
		t.Fatal(err)
	}
	e = New(e.DB, e.runtimes, e.Config)
	converge(1)
	resize(2)
	converge(2)
	// Simulate a dead ready child on the surviving slot.
	ctl, err := e.DB.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	prefix := WarmPoolPrefix(ctl.InstallationID, p, route, tpl.ImageDigest)
	var dead string
	if err := e.DB.ReadDB().QueryRowContext(ctx, `SELECT json_extract(child_fork,'$.target.instance_id') FROM warm_pool_slots WHERE name=? AND claimed_operation=''`, prefix+"-1").Scan(&dead); err != nil {
		t.Fatal(err)
	}
	worker.instances[dead].binding.IncarnationID = nil
	resize(1)
	tick()
	e = New(e.DB, e.runtimes, e.Config)
	converge(1)
	if count, err := e.DrainWarmPool(ctx, p.TemplateID, p.RuntimeInstanceID); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	e = New(e.DB, e.runtimes, e.Config)
	converge(0)
	if _, err := e.TriggerWarmPool(ctx, p.TemplateID, p.RuntimeInstanceID); err != nil {
		t.Fatal(err)
	}
	e = New(e.DB, e.runtimes, e.Config)
	converge(1)
	resize(0)
	converge(0)
}
