package lifecycle

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

type warmDrainTestWorker struct {
	createRuntime
	launch        rt.LaunchSubmission
	bundle        string
	binding       rt.LaunchBinding
	disposition   string
	receipts      map[string]rt.OperationReceipt
	calls         []string
	lostWakeReply bool
	lostRetire    bool
	retired       bool
}

func (*warmDrainTestWorker) SystemBoot(context.Context) (rt.Capability, error) {
	return rt.Capability{}, nil
}

func (w *warmDrainTestWorker) DiscoverLaunchBinding(context.Context, string) (rt.LaunchBinding, error) {
	if w.retired {
		return rt.LaunchBinding{}, registry.ErrStaleObservation
	}
	return w.binding, nil
}

func (*warmDrainTestWorker) SubmitLaunch(context.Context, rt.LaunchSubmission) (rt.OperationReceipt, error) {
	panic("a drain must never launch a VM")
}

func (w *warmDrainTestWorker) DiscoverExecution(context.Context, string) (rt.ExecutionRef, error) {
	if w.binding.IncarnationID == nil {
		return rt.ExecutionRef{}, registry.ErrStaleObservation
	}
	return rt.ExecutionRef{InstanceID: w.binding.InstanceID, IncarnationID: *w.binding.IncarnationID, ExecutionEpoch: w.binding.ExecutionEpoch}, nil
}

func (w *warmDrainTestWorker) NativeInventory(ctx context.Context, ref rt.ExecutionRef) (rt.NativeInventory, error) {
	var inventory rt.NativeInventory
	actual, err := w.DiscoverExecution(ctx, "")
	if err != nil || actual != ref {
		return inventory, registry.ErrStaleObservation
	}
	inventory.Execution.ExecutionRef = ref
	inventory.Execution.BundleDigest, inventory.Execution.RouteID, inventory.Execution.Phase = w.bundle, "deep", "registered"
	inventory.Execution.LastOperationID = w.launch.OperationID
	inventory.Inventory.SourceDisposition, inventory.Inventory.StopBarrier = w.disposition, true
	return inventory, nil
}

func (w *warmDrainTestWorker) QueryOperation(_ context.Context, id string) (rt.OperationReceipt, error) {
	if receipt, ok := w.receipts[id]; ok {
		return receipt, nil
	}
	return rt.OperationReceipt{}, &rt.Error{Code: "NOT_FOUND", NativeCode: "E_NOT_FOUND"}
}

func (w *warmDrainTestWorker) SubmitNative(ctx context.Context, req rt.NativeSubmission) (rt.OperationReceipt, error) {
	actual, err := w.DiscoverExecution(ctx, "")
	if err != nil || req.Expected != actual {
		return rt.OperationReceipt{}, registry.ErrStaleObservation
	}
	next := "EXITED"
	switch req.Kind {
	case rt.Wake:
		if w.disposition != "STANDBY" {
			return rt.OperationReceipt{}, registry.ErrStaleObservation
		}
		next = "RUNNING"
	case "stop":
		if w.disposition != "RUNNING" {
			return rt.OperationReceipt{}, registry.ErrStaleObservation
		}
		w.binding.IncarnationID = nil
	default:
		return rt.OperationReceipt{}, rt.ErrUnsupported
	}
	w.calls = append(w.calls, req.Kind)
	w.disposition = next
	receipt := w.receipt(req.OperationID, req.Kind, req.RequestDigest, req.Expected.ExecutionEpoch, &req.Expected.IncarnationID)
	receipt.Native = &rt.NativeProgress{Stage: "complete", Mode: "managed", SourceDisposition: next}
	w.receipts[req.OperationID] = receipt
	if w.lostWakeReply && req.Kind == rt.Wake {
		return rt.OperationReceipt{}, rt.ErrUnavailable
	}
	return receipt, nil
}

func (w *warmDrainTestWorker) Lifecycle(_ context.Context, method, id string, expected workerclient.Execution, args any, out any) error {
	if method != retireInstanceMethod || expected.InstanceID != w.binding.InstanceID || expected.Epoch != w.binding.ExecutionEpoch ||
		expected.IncarnationID != "" || w.binding.IncarnationID != nil {
		return registry.ErrStaleObservation
	}
	digest, err := workerclient.LifecycleDigest(method, id, expected, args)
	if err != nil {
		return err
	}
	w.calls = append(w.calls, "retire")
	w.retired = true
	receipt := w.receipt(id, "retire_instance", digest, expected.Epoch, nil)
	w.receipts[id] = receipt
	if w.lostRetire {
		return rt.ErrUnavailable
	}
	*out.(*rt.OperationReceipt) = receipt
	return nil
}

func (*warmDrainTestWorker) OpenScopedGuest(context.Context, workerclient.Execution) (net.Conn, error) {
	panic("a drain must never access the Guest")
}

func (w *warmDrainTestWorker) receipt(id, kind, digest string, epoch int64, incarnation *string) rt.OperationReceipt {
	return rt.OperationReceipt{OperationID: id, Kind: kind, RequestDigest: digest, InstanceID: w.binding.InstanceID,
		BundleDigest: w.bundle, RouteID: "deep", ExpectedExecutionEpoch: epoch, ExpectedIncarnationID: incarnation,
		Phase: "COMPLETED", Revision: 1, Decision: "NONE"}
}

func warmDrainFixture(t *testing.T, live bool) (*Engine, *warmDrainTestWorker, string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "warm.db")
	db, err := registry.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	route := rt.BundleRoute{WorkerID: "worker-id", InstanceID: "runtime-id", LocalInstanceID: "local-id", BundleID: "sha256:" + strings.Repeat("a", 64)}
	name := "dfwarm-" + strings.Repeat("a", 24)
	launch := rt.LaunchSubmission{OperationID: "warm_test", Kind: rt.Launch,
		Expected: rt.LaunchBinding{InstanceID: "original-golden"},
		Parameters: rt.LaunchParameters{Name: name, BootProfile: rt.SystemBootProfile,
			Disks: []rt.LaunchDisk{{AttachmentID: name + "-root", DeviceID: "root", Role: "root", GenerationID: "template-gen"}}}}
	launch.RequestDigest = launchDigest(launch)
	worker := &warmDrainTestWorker{launch: launch, bundle: route.BundleID, binding: launch.Expected, receipts: make(map[string]rt.OperationReceipt)}
	if live {
		incarnation := "original-incarnation"
		worker.binding.IncarnationID, worker.binding.ExecutionEpoch = &incarnation, 1
		worker.disposition = "STANDBY"
		receipt := worker.receipt(launch.OperationID, launch.Kind, launch.RequestDigest, 0, nil)
		receipt.Execution = &rt.ExecutionRef{InstanceID: worker.binding.InstanceID, IncarnationID: incarnation, ExecutionEpoch: 1}
		worker.receipts[launch.OperationID] = receipt
	}
	if _, err := db.DB().ExecContext(t.Context(), `INSERT INTO warm_pool_slots(name,route_json,launch_json,ready_incarnation)
		VALUES(?,?,?,'original-incarnation')`, name, string(JSON(route)), string(JSON(launch))); err != nil {
		t.Fatal(err)
	}
	return New(db, rt.NewResolver(worker, map[rt.BundleRoute]rt.Adapter{route: worker}), config.Config{}), worker, name, path
}

func TestWarmDrainReplaysExactPrivateRetirement(t *testing.T) {
	engine, worker, name, path := warmDrainFixture(t, true)
	worker.lostWakeReply, worker.lostRetire = true, true
	engine.Config.StateDir = t.TempDir()
	keyDir := filepath.Join(engine.Config.StateDir, "secrets", "ssh")
	if err := os.MkdirAll(keyDir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{name, "m_user_key"} {
		if err := os.WriteFile(filepath.Join(keyDir, key), []byte("controlled placeholder"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for i, wantErr := range []bool{true, false, true, false} {
		if i == 3 {
			if err := engine.DB.Close(); err != nil {
				t.Fatal(err)
			}
			db, err := registry.Open(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			engine = New(db, engine.runtimes, engine.Config)
		}
		err := engine.maintainWarmPool(t.Context())
		if wantErr && !errors.Is(err, rt.ErrUnavailable) || !wantErr && err != nil {
			t.Fatalf("drain attempt %d: %v", i, err)
		}
	}
	if got := strings.Join(worker.calls, ","); got != "wake,stop,retire" {
		t.Fatalf("lost replies caused unsafe replay: %s", got)
	}
	if _, err := os.Stat(filepath.Join(keyDir, name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("golden key remained after Worker retirement: %v", err)
	}
	if _, err := os.Stat(filepath.Join(keyDir, "m_user_key")); err != nil {
		t.Fatalf("drain removed a user's key: %v", err)
	}
	slots, err := engine.warmSlots(t.Context())
	if next := warmGoldenSlotName(slots, name); err != nil || next != name+"-1" {
		t.Fatalf("retired name reused: %s, %v", next, err)
	}
	var machines int
	if err := engine.DB.ReadDB().QueryRowContext(t.Context(), "SELECT count(*) FROM machines").Scan(&machines); err != nil || machines != 0 {
		t.Fatalf("private drain projected a public machine: %d, %v", machines, err)
	}
}

func TestWarmDrainFencesUnusedSlotAndSkipsUnclassifiableProfiles(t *testing.T) {
	engine, worker, name, _ := warmDrainFixture(t, false)
	engine.Config.WarmPool = []config.WarmPoolProfile{{TemplateID: "missing", RuntimeInstanceID: "missing"}}
	if err := engine.maintainWarmPool(t.Context()); err == nil || len(worker.calls) != 0 {
		t.Fatalf("incomplete profile view released a slot: %v, %v", err, worker.calls)
	}
	engine.Config.WarmPool = nil
	if _, err := engine.DB.DB().ExecContext(t.Context(), `UPDATE warm_pool_slots SET claimed_operation='op_unknown' WHERE name=?`, name); err != nil {
		t.Fatal(err)
	}
	if err := engine.maintainWarmPool(t.Context()); err != nil || len(worker.calls) != 0 {
		t.Fatalf("unknown claim allowed private retirement: %v, %v", err, worker.calls)
	}
	if _, err := engine.DB.DB().ExecContext(t.Context(), `UPDATE warm_pool_slots SET claimed_operation='' WHERE name=?`, name); err != nil {
		t.Fatal(err)
	}
	if err := engine.maintainWarmPool(t.Context()); err != nil || strings.Join(worker.calls, ",") != "retire" || !worker.retired {
		t.Fatalf("unused Worker slot did not get tombstoned: %v, %v", err, worker.calls)
	}
}

func TestWarmDrainRejectsReplacementIncarnation(t *testing.T) {
	engine, worker, _, _ := warmDrainFixture(t, true)
	replacement := "replacement"
	worker.binding.IncarnationID = &replacement
	if err := engine.maintainWarmPool(t.Context()); !errors.Is(err, registry.ErrStaleObservation) || len(worker.calls) != 0 {
		t.Fatalf("drain touched the replacement execution: %v, %v", err, worker.calls)
	}
}

func TestWarmDrainNeverActsOnAPublicBinding(t *testing.T) {
	engine, worker, name, _ := warmDrainFixture(t, true)
	db := engine.DB
	route := rt.BundleRoute{WorkerID: "worker-id", InstanceID: "runtime-id", LocalInstanceID: "local-id", BundleID: worker.bundle}
	if err := db.RegisterWorker(t.Context(), registry.Worker{ID: route.WorkerID, Name: route.WorkerID}); err != nil {
		t.Fatal(err)
	}
	if err := db.RegisterRuntime(t.Context(), route, "node", JSON(map[string]string{"test": "warm-drain"})); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTemplate(t.Context(), registry.Template{ID: "template", Name: "template", Version: 1, ImageDigest: "image"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(t.Context(), `
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running,worker_id)
		VALUES('m_public','m_public','template',1,1,'running','{}','{}',0,?)`, route.WorkerID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(t.Context(), `
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,worker_id,runtime_instance_id,
			runtime_bundle_id,runtime_instance_object_id,incarnation_id,execution_epoch)
		VALUES('bind_public','m_public',1,?,'retired','namespace','spec',?,?,?,?,?,1)`,
		name, route.WorkerID, route.InstanceID, route.BundleID, worker.binding.InstanceID, *worker.binding.IncarnationID); err != nil {
		t.Fatal(err)
	}
	if err := engine.maintainWarmPool(t.Context()); err != nil || len(worker.calls) != 0 {
		t.Fatalf("drain attempted Worker mutation with public binding history: %v, %v", err, worker.calls)
	}
}

// Each new golden reserves a distinct Worker instance before launch.
type poolTargetWorker struct{ warmDrainTestWorker }

func (w *poolTargetWorker) DiscoverLaunchBinding(_ context.Context, name string) (rt.LaunchBinding, error) {
	w.binding = rt.LaunchBinding{InstanceID: name + "-instance"}
	return w.binding, nil
}
func TestLiveWarmPoolReconcilesSlotCount(t *testing.T) {
	ctx := t.Context()
	e, _, _ := runtimeTestEngine(t, ctx, &createRuntime{})
	route := rt.BundleRoute{WorkerID: rt.LocalWorkerID, InstanceID: "serve", LocalInstanceID: "serve", BundleID: "bundle"}
	worker := &poolTargetWorker{warmDrainTestWorker{bundle: route.BundleID, receipts: map[string]rt.OperationReceipt{}}}
	e.runtimes = rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{route: worker})
	if err := e.DB.RegisterRuntime(ctx, route, "socket", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	tpl := registry.Template{ID: "eligible", Name: "eligible", Version: 1, GuestRelease: rt.SystemBootProfile, ImageDigest: "sha256:" + strings.Repeat("1", 64), Spec: []byte(`{"boot_mode":"system","root_generation_id":"root","managed_ssh":true}`)}
	if err := e.DB.EnsureTemplate(ctx, tpl); err != nil {
		t.Fatal(err)
	}
	profile := config.WarmPoolProfile{TemplateID: tpl.ID, RuntimeInstanceID: route.InstanceID, CPUCount: 2, MemoryMiB: 2048}
	set := func(count int) {
		t.Helper()
		targets := []config.WarmPoolTarget{{WarmPoolProfile: profile, TargetReady: count}}
		if _, err := e.DB.DB().ExecContext(ctx, `UPDATE meta SET settings_json=json_set(settings_json,'$.warm_pool',json(?))`, string(JSON(targets))); err != nil {
			t.Fatal(err)
		}
		if err := e.maintainWarmPool(ctx); err != nil {
			t.Fatal(err)
		}
	}
	set(3)
	slots, err := e.warmSlots(ctx)
	if err != nil || len(slots) != 3 {
		t.Fatal(slots, err)
	}
	for _, s := range slots {
		_, launch, err := s.originalLaunch()
		if err != nil || launch.Parameters.CPUs != 2 || launch.Parameters.MemoryMiB != 2048 {
			t.Fatal(s.name, err)
		}
	}
	set(0)
	slots, err = e.warmSlots(ctx)
	if err != nil || len(worker.calls) != 3 {
		t.Fatal(worker.calls, err)
	}
	for _, s := range slots {
		if s.claim != warmSlotRetired {
			t.Fatal(s.name, s.claim)
		}
	}
	set(2)
	slots, err = e.warmSlots(ctx)
	if err != nil || len(slots) != 5 {
		t.Fatal(slots, err)
	}
	for name, s := range slots {
		if s.claim != warmSlotRetired && !strings.HasSuffix(name, "-1") {
			t.Fatal("reused a retired name", name)
		}
	}
}

func TestWarmPoolKeepsOriginalProfilePrefix(t *testing.T) {
	profile := config.WarmPoolProfile{TemplateID: "template", RuntimeInstanceID: "serve", CPUCount: 2, MemoryMiB: 2048}
	route := rt.BundleRoute{WorkerID: "local-worker", InstanceID: "serve", BundleID: "bundle", LocalInstanceID: "serve"}
	if got := WarmPoolPrefix("installation", profile, route, "image"); got != "dfwarm-ee6169ac03f85701dd10a37c" {
		t.Fatal(got)
	}
}

func TestBundleUpgradeDrainsOriginalWorker(t *testing.T) {
	e, w, name, _ := warmDrainFixture(t, true)
	route := rt.BundleRoute{WorkerID: "worker-id", InstanceID: "runtime-id", LocalInstanceID: "local-id", BundleID: w.bundle}
	if err := e.DrainBundleWarmSlots(t.Context(), route); err != nil {
		t.Fatal(err)
	}
	slots, err := e.warmSlots(t.Context())
	if err != nil || slots[name].claim != warmSlotRetired || slots[name].ready != "" || !w.retired {
		t.Fatal(slots, err)
	}
}
