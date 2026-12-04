package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type forkRuntime struct {
	nativePowerRuntime
	memoryFork   rt.MemoryForkObservation
	references   map[string]rt.ExecutionRef
	forkRequest  rt.ForkSubmission
	forkReceipt  rt.OperationReceipt
	retries      int
	cancels      int
	retryAborts  bool
	retryRefusal error
}

func (n *forkRuntime) DiscoverExecution(_ context.Context, name string) (rt.ExecutionRef, error) {
	return n.references[name], nil
}

func (n *forkRuntime) NativeInventory(_ context.Context, ref rt.ExecutionRef) (rt.NativeInventory, error) {
	var result rt.NativeInventory
	result.Execution.ExecutionRef = ref
	result.Execution.RouteID, result.Execution.BundleDigest, result.Execution.Phase = "deep", n.route.BundleID, "registered"
	result.Execution.PID, result.Execution.PIDStartTime, result.Execution.HostBootID = 5, 12, "boot"
	result.Capabilities = map[string]rt.Capability{
		"state.independent_fork": {Status: "supported", Supported: true, ContractVersion: 1, VerifiedProfile: rt.NativeForkProfile},
		"state.fork_batch":       {Status: "supported", Supported: true, ContractVersion: 1, VerifiedProfile: rt.NativeForkProfile},
	}
	result.Inventory.Protocol, result.Inventory.SourceDisposition, result.Inventory.MeasuredHelper = rt.ManagedStandbyContract, "RUNNING", true
	result.Inventory.StopBarrier = n.stopBarrier
	result.Inventory.StandbyBlocker = json.RawMessage("null")
	result.MemoryFork = &n.memoryFork
	var device rt.NativeDevice
	err := json.Unmarshal([]byte(fmt.Sprintf(`{"virtio_type":2,"block":{"read_only":false,"managed_attachment":{
		"attachment_id":%q,"device_id":"root","role":"root","volume_id":%q,"generation_id":"base",
		"writable_head_id":%q,"grant_id":%q,"execution_epoch":%d}}}`,
		ref.InstanceID+"-disk", ref.InstanceID+"-volume", ref.InstanceID+"-head", ref.InstanceID+"-grant", ref.ExecutionEpoch)), &device)
	result.Inventory.Devices = []rt.NativeDevice{device}
	return result, err
}

func (n *forkRuntime) SubmitFork(_ context.Context, input rt.ForkSubmission) (rt.OperationReceipt, error) {
	n.submissions++
	n.forkRequest = input
	selected, err := n.memoryFork.Select(input.Parameters.MemoryForkBackend)
	if err != nil {
		return rt.OperationReceipt{}, err
	}
	progress := &rt.ForkProgress{Stage: "children", CaptureID: "one-source-cut", SourceReleased: true, OriginalSourceDisposition: "RUNNING",
		RequestedMemoryForkBackend: input.Parameters.MemoryForkBackend, SelectedMemoryForkBackend: selected, MemoryForkProfile: n.memoryFork.Profile}
	if progress.RequestedMemoryForkBackend == "" {
		progress.RequestedMemoryForkBackend = "native"
	}
	for i, name := range input.Parameters.Children {
		ref := rt.ExecutionRef{InstanceID: fmt.Sprintf("child-%d", i), IncarnationID: fmt.Sprintf("child-vmm-%d", i), ExecutionEpoch: 1}
		n.references[name] = ref
		progress.Children = append(progress.Children, rt.ForkChildReceipt{Name: name, InstanceID: ref.InstanceID,
			OperationID: fmt.Sprintf("worker-child-%d", i), Phase: "NEW", IncarnationID: &ref.IncarnationID, ExecutionEpoch: 1})
	}
	progress.Children[0].Phase = "COMPLETED"
	n.forkReceipt = rt.OperationReceipt{OperationID: input.OperationID, RequestDigest: input.RequestDigest, Kind: input.Kind,
		RouteID: "deep", InstanceID: input.Expected.InstanceID, ExpectedExecutionEpoch: input.Expected.ExecutionEpoch,
		ExpectedIncarnationID: &input.Expected.IncarnationID, BundleDigest: n.route.BundleID, Phase: "NEW", Decision: "NONE", Revision: 1, Fork: progress}
	return rt.OperationReceipt{}, rt.ErrUnavailable
}

func (n *forkRuntime) QueryOperation(ctx context.Context, id string) (rt.OperationReceipt, error) {
	r := n.forkReceipt
	if id != r.OperationID {
		return rt.OperationReceipt{}, &rt.Error{Code: "NOT_FOUND", NativeCode: "E_NOT_FOUND"}
	}
	if r.Fork == nil {
		return r, nil
	}
	for ordinal, child := range r.Fork.Children {
		if child.Phase != "COMPLETED" {
			continue
		}
		inv, err := n.NativeInventory(ctx, n.references[child.Name])
		if err != nil {
			return r, err
		}
		r.ChildReady = append(r.ChildReady, rt.ForkChildWitness{Ordinal: ordinal, OperationID: child.OperationID,
			Observation: rt.LaunchObservation{NativeInventory: inv, RuntimeCapabilities: inv.Capabilities}})
	}
	return r, nil
}

func (n *forkRuntime) RetryFork(_ context.Context, id string, control rt.ForkControl) (rt.OperationReceipt, error) {
	n.retries++
	if id != n.forkReceipt.OperationID || control.RequestDigest != n.forkReceipt.RequestDigest ||
		control.Expected.InstanceID != n.forkReceipt.InstanceID || control.Expected.ExecutionEpoch != n.forkReceipt.ExpectedExecutionEpoch ||
		control.ExpectedRevision != n.forkReceipt.Revision {
		return rt.OperationReceipt{}, rt.ErrInvalid
	}
	if n.retryRefusal != nil {
		return rt.OperationReceipt{}, n.retryRefusal
	}
	n.forkReceipt.Revision++
	for i := range n.forkReceipt.Fork.Children {
		failed := &n.forkReceipt.Fork.Children[i]
		if failed.Phase != "ABORTED" || failed.Cancelled || failed.AdmissionError != "" {
			continue
		}
		failed.Attempt++
		failed.ExecutionEpoch++
		failed.OperationID += "-retry"
		inc := fmt.Sprintf("child-vmm-retry-%d", i)
		failed.IncarnationID = &inc
		failed.Phase, failed.ActivationDecision = "COMPLETED", "commit"
		if n.retryAborts {
			failed.Phase, failed.ActivationDecision = "ABORTED", "none"
		}
		n.references[failed.Name] = rt.ExecutionRef{InstanceID: failed.InstanceID, IncarnationID: inc, ExecutionEpoch: failed.ExecutionEpoch}
	}
	return rt.OperationReceipt{}, rt.ErrUnavailable
}

func (n *forkRuntime) CancelFork(_ context.Context, id string, control rt.ForkControl) (rt.OperationReceipt, error) {
	if id != n.forkReceipt.OperationID || control.RequestDigest != n.forkReceipt.RequestDigest ||
		control.Expected != n.references["source"] || control.ExpectedRevision != n.forkReceipt.Revision {
		return rt.OperationReceipt{}, rt.ErrInvalid
	}
	n.cancels++
	n.forkReceipt.Revision++
	for i := range n.forkReceipt.Fork.Children {
		child := &n.forkReceipt.Fork.Children[i]
		if child.Phase == "NEW" {
			child.Cancelled, child.Phase = true, "ABORTED"
		}
	}
	n.forkReceipt.Phase, n.forkReceipt.Fork.Stage = "COMPLETED", "complete"
	return rt.OperationReceipt{}, rt.ErrUncertain
}

func nativeForkFixture(t *testing.T, ctx context.Context) (*Engine, *forkRuntime, registry.AcceptRequest) {
	t.Helper()
	return nativeForkWorkerFixture(t, ctx, rt.LocalWorkerID)
}

func nativeForkWorkerFixture(t *testing.T, ctx context.Context, workerID string) (*Engine, *forkRuntime, registry.AcceptRequest) {
	t.Helper()
	official := &createRuntime{}
	engine, owner, epoch := runtimeTestEngine(t, ctx, official)
	engine.Config.StateDir = t.TempDir()
	engine.Config.Storage.MinBytes, engine.Config.Storage.MinPercent = 0, 0
	db := engine.DB
	source := rt.ExecutionRef{InstanceID: "source", IncarnationID: "source-vmm", ExecutionEpoch: 8}
	route := rt.BundleRoute{WorkerID: workerID, InstanceID: "serve", LocalInstanceID: "serve", BundleID: "managed"}
	if workerID != rt.LocalWorkerID {
		route.InstanceID = "global-" + workerID
		if err := db.RegisterWorker(ctx, registry.Worker{ID: workerID, Name: workerID}); err != nil {
			t.Fatal(err)
		}
	}
	worker := &forkRuntime{memoryFork: rt.MemoryForkObservation{Profile: "native", NativeSupported: true}, references: map[string]rt.ExecutionRef{"source": source}}
	worker.route = route
	engine.runtimes = rt.NewResolver(official, map[rt.BundleRoute]rt.Adapter{route: worker})
	if err := db.RegisterRuntime(ctx, route, "fork-socket", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, `INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running,worker_id)
		VALUES ('source','source','t1',1,1,'running','{"resources":{"cpu_count":1,"memory_mib":512}}','{}',0,?);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,runtime_bundle_id,worker_id)
		VALUES ('source-bind','source',1,'source','current','source-ns','digest',?,'managed',?);
		UPDATE machines SET current_binding_id='source-bind' WHERE id='source';`, workerID, route.InstanceID, workerID); err != nil {
		t.Fatal(err)
	}
	organization := ownLifecycleFixtureMachine(t, ctx, db, owner, "source")
	binding, err := db.GetBinding(ctx, "source-bind")
	if err != nil || !engine.observeNativePower(ctx, binding, worker) {
		t.Fatal("source lacks verified fork evidence", err)
	}
	request := registry.AcceptRequest{Kind: rt.ForkBatch, OrganizationID: organization, PrincipalID: owner, Epoch: epoch, Key: "fork-key", Scope: "POST /v1/machines/source/fork-batches",
		MachineID: "source", ExpectedGeneration: 1, Heavy: true, Request: json.RawMessage(`{"children":[{"name":"first"},{"name":"second"}]}`),
		ForkChildren: []string{"first", "second"}, AdmitRuntime: engine.AdmitRuntime,
		AdmitNative: func(binding registry.Binding, kind string) error {
			return engine.AdmitNativeForkMemory(binding, kind, "")
		}}
	return engine, worker, request
}

func TestNativeForkKeepsPartialChildrenAfterSourceRemoval(t *testing.T) {
	for _, workerID := range []string{rt.LocalWorkerID, "worker-b"} {
		t.Run(workerID, func(t *testing.T) {
			t.Run("original_capture_available", func(t *testing.T) { testPartialAfterSourceRemoval(t, workerID, false) })
			t.Run("original_capture_lost", func(t *testing.T) { testPartialAfterSourceRemoval(t, workerID, true) })
		})
	}
}

type forkEvidenceRuntime struct {
	*forkRuntime
	started chan string
	release chan struct{}
}

func (r *forkEvidenceRuntime) QueryOperation(ctx context.Context, id string) (rt.OperationReceipt, error) {
	receipt, err := r.forkRuntime.QueryOperation(ctx, id)
	if err != nil {
		return receipt, err
	}
	r.started <- id
	select {
	case <-r.release:
		for _, proof := range receipt.ChildReady {
			proof.Observation.Inventory.Devices[0].Block.ManagedAttachment.WritableHeadID = "duplicate-head"
		}
		return receipt, nil
	case <-ctx.Done():
		return rt.OperationReceipt{}, ctx.Err()
	}
}

func TestNativeForkBatchEvidencePreservesPublicationFences(t *testing.T) {
	for _, scenario := range []string{"duplicate_writer", "cancel_read"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			engine, worker, request := nativeForkWorkerFixture(t, ctx, rt.LocalWorkerID)
			read := func(id string) registry.Operation {
				t.Helper()
				op, err := engine.DB.GetOperation(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				return op
			}
			op, _, err := engine.DB.Accept(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			if err := engine.drive(ctx, op); err != nil {
				t.Fatal(err)
			}
			worker.forkReceipt.Fork.Children[0].Phase = "NEW"
			if err := engine.drive(ctx, read(op.ID)); err != nil {
				t.Fatal(err)
			}
			op = read(op.ID)
			if !op.SourceLockReleased {
				t.Fatal("source lock has not been released")
			}
			worker.forkReceipt.Phase = "COMPLETED"
			worker.forkReceipt.Revision++
			worker.forkReceipt.Fork.Stage = "complete"
			worker.forkReceipt.Fork.Children[0].Phase = "COMPLETED"
			worker.forkReceipt.Fork.Children[1].Phase = "COMPLETED"
			probes := &forkEvidenceRuntime{worker, make(chan string, 2), make(chan struct{})}
			engine.runtimes = rt.NewResolver(engine.OfficialRuntime(), map[rt.BundleRoute]rt.Adapter{worker.route: probes})
			verify, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- engine.drive(verify, op) }()
			select {
			case seen := <-probes.started:
				if seen != worker.forkReceipt.OperationID {
					t.Fatal(seen)
				}
			case <-verify.Done():
				<-done
				t.Fatal("Worker batch evidence was not queried")
			}
			if scenario == "cancel_read" {
				cancel()
				err := <-done
				current := read(op.ID)
				if !errors.Is(err, context.Canceled) || current.Version != op.Version ||
					current.Children[0].State != "pending" || current.Children[1].State != "pending" {
					t.Fatal(current, err)
				}
				return
			}
			close(probes.release)
			err = <-done
			current := read(op.ID)
			if err != nil || current.State != registry.RecoveryRequired ||
				current.Children[0].State != "pending" || current.Children[1].State != "pending" {
				t.Fatal(current, err)
			}
		})
	}
}

func TestNativeForkBatchPublishesEachChildWithItsInheritedNetworkPolicy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		isolated bool
		networks []string
	}{
		{name: "ordinary default network"},
		{name: "isolated without members", isolated: true, networks: []string{}},
		{name: "isolated on explicit network", isolated: true, networks: []string{"team"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			engine, worker, request := nativeForkFixture(t, ctx)
			if tc.isolated {
				seed := JSON(map[string]any{"spec": map[string]any{"version": 1, "isolated": true, "networks": tc.networks}})
				tx, err := engine.DB.DB().BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if err := registry.SeedMachineSpec(ctx, tx, "source", "", "source", "create", seed, nil,
					time.Now(), request.PrincipalID, ""); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				request.Request = json.RawMessage(`{"isolated":false,"children":[{"name":"first"},{"name":"second"}]}`)
			}
			op, _, err := engine.DB.Accept(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			if err := engine.drive(ctx, op); err != nil {
				t.Fatal(err)
			}
			parameters := worker.forkRequest.Parameters
			if len(parameters.ChildNetworkPolicies) != len(op.Children) || len(op.Children) != 2 {
				t.Fatalf("Fork dispatched the wrong policy vector: %+v", parameters)
			}
			bindings, err := engine.DB.ForkBindings(ctx, op.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, child := range op.Children {
				index := child.Ordinal
				if index < 0 || index >= len(parameters.ChildNetworkPolicies) {
					t.Fatalf("unexpected child ordinal %d", index)
				}
				policy := parameters.ChildNetworkPolicies[index]
				desired, err := engine.DB.MachineNetworkPolicy(ctx, child.MachineID)
				if err != nil {
					t.Fatal(err)
				}
				if parameters.Children[index] != bindings[child.BindingID].RuntimeName || policy == nil ||
					policy.PolicyRevision != 2 || policy.Isolated != tc.isolated || !slices.Equal(policy.Networks, desired.RuntimePolicy().Networks) ||
					(tc.isolated && len(tc.networks) == 0 && len(policy.Networks) != 0) {
					t.Fatalf("child %d received network policy %+v", index, policy)
				}
			}
			worker.forkReceipt.Phase, worker.forkReceipt.Fork.Stage = "COMPLETED", "complete"
			worker.forkReceipt.Fork.Children[1].Phase = "COMPLETED"
			worker.forkReceipt.Revision++
			op, err = engine.DB.GetOperation(ctx, op.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := engine.drive(ctx, op); err != nil {
				t.Fatal(err)
			}
			op, err = engine.DB.GetOperation(ctx, op.ID)
			if err != nil || !op.SourceLockReleased {
				t.Fatalf("Fork did not release its source: %s, %v", op.State, err)
			}
			if err := engine.drive(ctx, op); err != nil {
				t.Fatal(err)
			}
			op, err = engine.DB.GetOperation(ctx, op.ID)
			if err != nil || op.State != registry.Succeeded {
				t.Fatalf("Fork did not publish both children: state %s, stage %s, %v", op.State, op.Stage, err)
			}
			for _, child := range op.Children {
				policy, err := engine.DB.MachineNetworkPolicy(ctx, child.MachineID)
				if err != nil || child.State != "ready" || policy.Status != "applied" ||
					policy.Isolated != tc.isolated || !slices.Equal(policy.Networks, tc.networks) {
					t.Fatalf("child %d published with network policy %+v, %v", child.Ordinal, policy, err)
				}
			}
		})
	}
}

func TestNativeForkReadyVectorUsesExactOrderedChildAttempts(t *testing.T) {
	for _, scenario := range []string{"out_of_order", "duplicate", "ordinal", "epoch", "operation", "pending", "empty"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			_, worker, _ := nativeForkFixture(t, ctx)
			input := rt.ForkSubmission{OperationID: "fork", Kind: rt.ForkBatch}
			input.Parameters.Children = []string{"first", "second"}
			_, _ = worker.SubmitFork(ctx, input)
			worker.forkReceipt.Fork.Children[1].Phase = "COMPLETED"
			r, err := worker.QueryOperation(ctx, input.OperationID)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "out_of_order":
				r.ChildReady[0], r.ChildReady[1] = r.ChildReady[1], r.ChildReady[0]
			case "duplicate":
				r.ChildReady[1] = r.ChildReady[0]
			case "ordinal":
				r.ChildReady[0].Ordinal = 2
			case "epoch":
				r.ChildReady[0].Observation.Execution.ExecutionEpoch++
			case "operation":
				r.ChildReady[0].OperationID = "foreign-operation"
			case "pending":
				r.Fork.Children[0].Phase = "NEW"
			case "empty":
				r.ChildReady = nil
			}
			proofs, err := forkChildWitnesses(r)
			switch scenario {
			case "out_of_order":
				if err != nil || len(proofs) != 2 || proofs[0] != &r.ChildReady[1].Observation || proofs[1] != &r.ChildReady[0].Observation {
					t.Fatalf("ordered proofs %v, %v", proofs, err)
				}
			case "empty":
				if err != nil || len(proofs) != 2 || proofs[0] != nil || proofs[1] != nil {
					t.Fatalf("missing proofs %v, %v", proofs, err)
				}
			default:
				if !errors.Is(err, rt.ErrUncertain) {
					t.Fatalf("unscoped proofs %v, %v", proofs, err)
				}
			}
		})
	}
}

func testPartialAfterSourceRemoval(t *testing.T, workerID string, captureLost bool) {
	ctx := context.Background()
	engine, worker, request := nativeForkWorkerFixture(t, ctx, workerID)
	db, owner, epoch := engine.DB, request.PrincipalID, request.Epoch
	accepted, _, err := db.Accept(ctx, request)
	if err != nil || accepted.WorkerID != workerID || len(accepted.Children) != 2 ||
		accepted.Children[0].WorkerID != workerID || accepted.Children[1].WorkerID != workerID {
		t.Fatal(accepted, err)
	}
	read := func() registry.Operation {
		t.Helper()
		op, err := db.GetOperation(ctx, accepted.ID)
		if err != nil || op.BundleRoute() != worker.route || len(op.Children) != 2 ||
			op.Children[0].WorkerID != workerID || op.Children[1].WorkerID != workerID {
			t.Fatal(op, err)
		}
		return op
	}
	drive := func(op registry.Operation) {
		t.Helper()
		if err := engine.drive(ctx, op); err != nil {
			t.Fatal(err)
		}
	}
	drive(accepted)
	if op := read(); op.State != registry.Observing || op.Effect != registry.EffectUnknown || op.SourceLockReleased {
		t.Fatal(op)
	}
	engine = New(db, engine.runtimes, engine.Config)
	drive(read())
	if op := read(); !op.SourceLockReleased || op.SourceDisposition != registry.SourceRunning || op.Children[0].State != "pending" {
		t.Fatal(op)
	}
	machine, err := db.GetMachine(ctx, "source")
	if err != nil || machine.ActiveOperationID != "" {
		t.Fatal(machine, err)
	}
	if _, err := db.DB().ExecContext(ctx, `UPDATE machines SET current_binding_id=NULL,deleted_at=1 WHERE id='source';
		UPDATE runtime_bindings SET status='retired' WHERE id='source-bind'`); err != nil {
		t.Fatal(err)
	}
	drive(read())
	partial := read()
	if partial.State != registry.Observing || partial.Effect != registry.EffectPartial || partial.Children[0].ResourceIndependence != "verified" {
		t.Fatal(partial)
	}
	machine, err = db.GetMachine(ctx, partial.Children[0].MachineID)
	if err != nil || machine.WorkerID != workerID || machine.ActiveOperationID != "" || machine.CurrentBinding == nil ||
		machine.CurrentBinding.BundleRoute() != worker.route || machine.CurrentBinding.PowerState != registry.PowerRunning {
		t.Fatal(machine, err)
	}
	worker.forkReceipt.Phase, worker.forkReceipt.Fork.Stage, worker.forkReceipt.Fork.Children[1].Phase = "COMPLETED", "complete", "ABORTED"
	worker.forkReceipt.Fork.Children[1].ActivationDecision = "commit"
	worker.forkReceipt.Revision++
	drive(partial)
	replayed, found, err := db.Accept(ctx, request)
	if err != nil || !found || replayed.ID != accepted.ID || worker.submissions != 1 || replayed.Effect != registry.EffectPartial ||
		replayed.State != registry.Succeeded || replayed.Children[0].MachineID != accepted.Children[0].MachineID ||
		replayed.Children[1].MachineID != accepted.Children[1].MachineID || replayed.Children[1].State != "quarantined" {
		t.Fatal(replayed, found, worker.submissions, err)
	}
	previous := read()
	envelope := registry.MutationRequest{PrincipalID: owner, Epoch: epoch, Key: "retry-key", Scope: "POST /v1/operations/" + previous.ID + "/retry", Request: JSON(struct{}{}), ExpectedRevision: previous.Version}
	apply := func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		op, err := engine.RetryNativeFork(ctx, tx, previous, previous.Version)
		return registry.MutationResult{Response: JSON(op)}, err
	}
	if _, replay, err := db.Mutate(ctx, envelope, apply); err != nil || replay {
		t.Fatal(replay, err)
	}
	if captureLost {
		worker.retryRefusal = &rt.Error{NativeCode: "E_CAPTURE_LOST", Message: "original anchor exited"}
		drive(read())
		op := read()
		var refusal struct{ Code string }
		if err := json.Unmarshal(op.Error, &refusal); err != nil || refusal.Code != "CAPTURE_LOST" ||
			op.Effect != registry.EffectPartial || !op.SourceLockReleased || !op.Terminal() ||
			op.Children[0].MachineID != previous.Children[0].MachineID || op.Children[0].State != "ready" ||
			op.Children[1].Attempt != previous.Children[1].Attempt || worker.retries != 1 {
			t.Fatal(op, worker.retries, err)
		}
		return
	}
	if err := engine.drive(ctx, read()); err != rt.ErrUnavailable || worker.retries != 1 {
		t.Fatal(worker.retries, err)
	}
	engine = New(db, engine.runtimes, engine.Config)
	drive(read())
	if op := read(); op.Children[0].State != "ready" || op.Children[1].State != "pending" || op.Children[1].Attempt != 1 {
		t.Fatal(op)
	}
	drive(read())
	completed := read()
	if completed.State != registry.Succeeded || completed.Effect != registry.EffectApplied || worker.retries != 1 || !completed.SourceLockReleased ||
		worker.forkReceipt.Fork.CaptureID != "one-source-cut" ||
		completed.Children[0].MachineID != previous.Children[0].MachineID || completed.Children[0].Attempt != 0 ||
		completed.Children[1].MachineID != previous.Children[1].MachineID || completed.Children[1].State != "ready" {
		t.Fatal(completed, worker.retries)
	}
	if _, replay, err := db.Mutate(ctx, envelope, apply); err != nil || !replay {
		t.Fatal(replay, err)
	}
}

func TestNativeForkFailedEffectsPreserveAbortedActivationAcrossRetry(t *testing.T) {
	for _, tc := range []struct {
		name, decision, effect string
	}{
		{"legacy_receipt", "", registry.EffectNone},
		{"aborted_before_commit", "none", registry.EffectNone},
		{"one_committed_attempt", "commit", registry.EffectUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			engine, worker, request := nativeForkFixture(t, ctx)
			db := engine.DB
			accepted, _, err := db.Accept(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			read := func() registry.Operation {
				t.Helper()
				op, err := db.GetOperation(ctx, accepted.ID)
				if err != nil {
					t.Fatal(err)
				}
				return op
			}
			drive := func() {
				t.Helper()
				if err := engine.drive(ctx, read()); err != nil {
					t.Fatal(err)
				}
			}
			drive()
			worker.forkReceipt.Phase, worker.forkReceipt.Fork.Stage = "COMPLETED", "complete"
			worker.forkReceipt.Fork.Children[0].Phase = "ABORTED"
			worker.forkReceipt.Fork.Children[1].Phase = "ABORTED"
			worker.forkReceipt.Fork.Children[1].ActivationDecision = tc.decision
			drive()
			drive()
			failed, replay, err := db.Accept(ctx, request)
			if err != nil || !replay || failed.State != registry.Failed || failed.Effect != tc.effect || !failed.SourceLockReleased ||
				failed.Children[0].State != "quarantined" || failed.Children[1].State != "quarantined" || worker.submissions != 1 {
				t.Fatal(failed, replay, worker.submissions, err)
			}
			if tc.effect != registry.EffectUnknown {
				return
			}
			worker.retryAborts = true
			envelope := registry.MutationRequest{PrincipalID: request.PrincipalID, Epoch: request.Epoch, Key: "fenced-retry",
				Scope: "POST /v1/operations/" + failed.ID + "/retry", Request: JSON(struct{}{}), ExpectedRevision: failed.Version}
			if _, _, err := db.Mutate(ctx, envelope, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
				op, err := engine.RetryNativeFork(ctx, tx, failed, failed.Version)
				return registry.MutationResult{Response: JSON(op)}, err
			}); err != nil {
				t.Fatal(err)
			}
			if err := engine.drive(ctx, read()); err != rt.ErrUnavailable || worker.retries != 1 {
				t.Fatal(err, worker.retries)
			}
			engine = New(db, engine.runtimes, engine.Config)
			drive()
			drive()
			retried := read()
			if retried.ID != failed.ID || retried.State != registry.Failed || retried.Effect != registry.EffectUnknown ||
				retried.Children[0].Attempt != 1 || retried.Children[1].Attempt != 1 || worker.submissions != 1 || worker.retries != 1 {
				t.Fatal(retried, worker.submissions, worker.retries)
			}
		})
	}
}

func TestNativeForkValidatesOptionalActivationDecision(t *testing.T) {
	submission := rt.ForkSubmission{OperationID: "fork", Expected: rt.ExecutionRef{InstanceID: "parent", IncarnationID: "parent-execution"}}
	submission.Parameters.Children = []string{"child"}
	incarnation := "child-execution"
	for _, tc := range []struct {
		decision    string
		incarnation *string
		valid       bool
	}{
		{"", nil, true},
		{"none", &incarnation, true},
		{"commit", &incarnation, true},
		{"commit", nil, false},
		{"commit", &submission.Expected.IncarnationID, false},
		{"unrecognized", &incarnation, false},
	} {
		child := rt.ForkChildReceipt{Name: "child", InstanceID: "child-slot", OperationID: "attempt-1", Phase: "ABORTED",
			ExecutionEpoch: 1, IncarnationID: tc.incarnation, ActivationDecision: tc.decision}
		if err := verifyForkReceiptChildren(submission, &rt.ForkProgress{Children: []rt.ForkChildReceipt{child}}); (err == nil) != tc.valid {
			t.Fatal(child, err)
		}
	}
}

func TestNativeForkAcceptsLossOfItsOriginalKernelCapture(t *testing.T) {
	submission := rt.ForkSubmission{OperationID: "fork", Expected: rt.ExecutionRef{InstanceID: "parent"}}
	submission.Parameters.Children = []string{"child"}
	reserved := rt.ForkChildReceipt{Name: "child", InstanceID: "child-slot", OperationID: "child-attempt",
		Phase: "RESERVED", ExecutionEpoch: 2, Attempt: 1}
	lost := reserved
	lost.Phase, lost.AdmissionError = "ABORTED", "E_CAPTURE_LOST"
	progress := rt.ForkProgress{Stage: "complete", SelectedMemoryForkBackend: "kernel_cow",
		SourceReleased: true, Children: []rt.ForkChildReceipt{lost}}
	if err := verifyForkReceiptChildren(submission, &progress); err != nil || !sameForkAttempt(lost, reserved) {
		t.Fatal("original unlaunched attempt did not settle", err)
	}
	for _, mutate := range []func(*rt.ForkProgress){
		func(p *rt.ForkProgress) { p.SelectedMemoryForkBackend = "native" },
		func(p *rt.ForkProgress) { p.SourceReleased = false },
		func(p *rt.ForkProgress) { p.Children[0].IncarnationID = &reserved.OperationID },
		func(p *rt.ForkProgress) { p.Children[0].Cancelled = true },
	} {
		invalid := progress
		invalid.Children = []rt.ForkChildReceipt{lost}
		mutate(&invalid)
		if err := verifyForkReceiptChildren(submission, &invalid); err == nil {
			t.Fatalf("accepted inconsistent lost capture %+v", invalid)
		}
	}
	reserved.Phase = "NEW"
	if sameForkAttempt(lost, reserved) {
		t.Fatal("interpreted a launched target as an unlaunched capture loss")
	}
}

func TestNativeForkRetainsKnownActivationAfterReceiptRegression(t *testing.T) {
	ctx := context.Background()
	engine, worker, request := nativeForkFixture(t, ctx)
	accepted, _, err := engine.DB.Accept(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	read := func() registry.Operation {
		t.Helper()
		op, err := engine.DB.GetOperation(ctx, accepted.ID)
		if err != nil {
			t.Fatal(err)
		}
		return op
	}
	if err := engine.drive(ctx, accepted); err != nil {
		t.Fatal(err)
	}
	worker.forkReceipt.Fork.Children[0].Phase = "NEW"
	worker.forkReceipt.Fork.Children[0].ActivationDecision = "commit"
	if err := engine.drive(ctx, read()); err != nil {
		t.Fatal(err)
	}
	worker.forkReceipt.Revision++
	worker.forkReceipt.Phase, worker.forkReceipt.Fork.Stage = "COMPLETED", "complete"
	worker.forkReceipt.Fork.Children[0].Phase = "ABORTED"
	worker.forkReceipt.Fork.Children[0].ActivationDecision = "none"
	worker.forkReceipt.Fork.Children[1].Phase = "ABORTED"
	if err := engine.drive(ctx, read()); err != nil {
		t.Fatal(err)
	}
	if result := read(); result.State != registry.RecoveryRequired || result.Effect != registry.EffectUnknown {
		t.Fatal(result)
	}
}

func TestNativeForkCancellationOwnsOnlyUncommittedTargets(t *testing.T) {
	for _, stage := range []string{"preflight", "children", "partial"} {
		t.Run(stage, func(t *testing.T) {
			ctx := context.Background()
			engine, worker, req := nativeForkFixture(t, ctx)
			db := engine.DB
			op, _, err := db.Accept(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			read := func() registry.Operation {
				t.Helper()
				got, err := db.GetOperation(ctx, op.ID)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			drive := func() {
				t.Helper()
				if err := engine.drive(ctx, read()); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "preflight" {
				_, err = db.Transition(ctx, op.ID, registry.TransitionRequest{State: registry.Dispatching,
					Stage: "preflight", Dispatch: JSON(Intent{Stage: "preflight"})})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				drive()
				if stage == "children" {
					worker.forkReceipt.Fork.Children[0].Phase = "NEW"
				}
				drive()
				drive()
			}
			current := read()
			envelope := registry.MutationRequest{PrincipalID: req.PrincipalID, Epoch: req.Epoch, Key: "cancel",
				Scope: "POST /v1/operations/" + op.ID + "/cancel", Request: JSON(struct{}{}), ExpectedRevision: current.Version}
			apply := func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
				out, err := engine.CancelNativeForkTx(ctx, tx, op.ID, current.Version)
				return registry.MutationResult{Response: JSON(out)}, err
			}
			first, replay, err := db.Mutate(ctx, envelope, apply)
			if err != nil || replay {
				t.Fatal(err, replay)
			}
			if stage != "preflight" {
				if read().Stage != "fork_cancel_requested" || engine.drive(ctx, read()) != rt.ErrUncertain {
					t.Fatal(read())
				}
				engine = New(db, engine.runtimes, engine.Config)
				drive()
			}
			final := read()
			if stage == "partial" {
				if final.State != registry.Succeeded || final.Effect != registry.EffectPartial || final.Children[0].State != "ready" ||
					final.Children[0].MachineID != op.Children[0].MachineID || final.Children[1].ErrorCode != "FORK_CHILD_CANCELLED" {
					t.Fatal(final)
				}
			} else if final.State != registry.Cancelled || final.Effect != registry.EffectNone {
				t.Fatal(final)
			}
			wantCalls := 1
			if stage == "preflight" {
				wantCalls = 0
			}
			if worker.submissions != wantCalls || worker.cancels != wantCalls {
				t.Fatal(worker.submissions, worker.cancels)
			}
			last, replay, err := db.Mutate(ctx, envelope, apply)
			if err != nil || !replay || string(last) != string(first) {
				t.Fatal(err, replay, string(last))
			}
		})
	}
}

func TestOmittedForkBackendDispatchedAsAuto(t *testing.T) {
	for _, tc := range []struct{ kind, profile, want string }{
		{rt.IndependentFork, rt.KernelCowProfile, "kernel_cow"}, {rt.ForkBatch, "native", "native"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			ctx := context.Background()
			e, worker, req := nativeForkFixture(t, ctx)
			req.Kind = tc.kind
			req.ForkChildren = []string{"First Fork", "Second.Box"}
			req.Request = json.RawMessage(`{"children":[{"name":"First Fork"},{"name":"Second.Box"}]}`)
			wantNames := []string{"first-fork", "second-box"}
			if tc.kind == rt.IndependentFork {
				wantNames = wantNames[:1]
				req.ForkChildren = req.ForkChildren[:1]
				req.Request = json.RawMessage(`{"child_name":"First Fork","require_independent":true}`)
			}
			worker.memoryFork = rt.MemoryForkObservation{Profile: tc.profile, KernelCowSupported: tc.want == "kernel_cow", NativeSupported: tc.want == "native"}
			b, err := e.DB.GetBinding(ctx, "source-bind")
			if err != nil || !e.observeNativePower(ctx, b, worker) {
				t.Fatal("failed to publish source inventory", err)
			}
			op, _, err := e.DB.Accept(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.drive(ctx, op); err != nil {
				t.Fatal(err)
			}
			op, err = e.DB.GetOperation(ctx, op.ID)
			if err != nil {
				t.Fatal(err)
			}
			var intent Intent
			if err := json.Unmarshal(op.Dispatch, &intent); err != nil || intent.Fork == nil ||
				!slices.Equal(intent.Fork.Submission.Parameters.ChildHostnames, wantNames) || len(intent.Fork.Submission.Parameters.Children) != len(wantNames) ||
				intent.Fork.SelectedMemoryBackend != tc.want || intent.Fork.Submission.Parameters.MemoryForkBackend != "auto" ||
				worker.forkReceipt.Fork == nil || worker.forkReceipt.Fork.RequestedMemoryForkBackend != "auto" {
				t.Fatalf("fork intent=%s receipt=%+v: %v", op.Dispatch, worker.forkReceipt.Fork, err)
			}
		})
	}
}

func TestMemoryForkSelectionAndReceipt(t *testing.T) {
	native := &rt.MemoryForkObservation{Profile: "native", NativeSupported: true}
	cow := &rt.MemoryForkObservation{Profile: rt.KernelCowProfile, KernelCowSupported: true}
	for _, tc := range []struct {
		source        *rt.MemoryForkObservation
		request, want string
	}{
		{nil, "", "native"}, {nil, "auto", "native"}, {nil, "kernel_cow", ""},
		{native, "kernel_cow", ""}, {native, "auto", "native"},
		{native, "", "native"}, {native, "native", "native"}, {cow, "", "kernel_cow"}, {cow, "native", ""}, {cow, "kernel_cow", "kernel_cow"}, {cow, "auto", "kernel_cow"},
		{&rt.MemoryForkObservation{Profile: rt.KernelCowProfile}, "auto", ""},
		{&rt.MemoryForkObservation{Profile: "future", KernelCowSupported: true}, "auto", ""},
	} {
		got, err := tc.source.Select(tc.request)
		if got != tc.want || (tc.want == "") != (err != nil) {
			t.Errorf("source=%+v request=%q got %q, %v", tc.source, tc.request, got, err)
		}
	}
	intent := nativeForkIntent{RequestedMemoryBackend: "auto", SelectedMemoryBackend: "kernel_cow", MemoryProfile: rt.KernelCowProfile}
	good := rt.ForkProgress{RequestedMemoryForkBackend: "auto", SelectedMemoryForkBackend: "kernel_cow", MemoryForkProfile: rt.KernelCowProfile}
	if !intent.memoryReceiptMatches(&good) {
		t.Fatal("expected same cut")
	}
	for _, change := range []func(*rt.ForkProgress){
		func(p *rt.ForkProgress) { p.RequestedMemoryForkBackend = "kernel_cow" },
		func(p *rt.ForkProgress) { p.SelectedMemoryForkBackend = "native" },
		func(p *rt.ForkProgress) { p.MemoryForkProfile = "" },
	} {
		p := good
		change(&p)
		if intent.memoryReceiptMatches(&p) {
			t.Fatalf("accepted changed receipt %+v", p)
		}
	}
	var old nativeForkIntent
	if !old.memoryReceiptMatches(&rt.ForkProgress{}) || old.memoryReceiptMatches(&good) {
		t.Fatal("legacy progress accepted a different backend")
	}
}

// Waiting for a remote model response may use no CPU. The running lease and
// active connection still protect sleep, while manual Fork gets its own checks.
func TestLongRequestProtectsSleepAndAllowsOwnerFork(t *testing.T) {
	ctx := t.Context()
	engine, worker, request := nativeForkWorkerFixture(t, ctx, "worker-b")
	b, err := engine.DB.GetBinding(ctx, "source-bind")
	if err != nil {
		t.Fatal(err)
	}
	job := Job{Engine: engine, Runtime: worker, Op: registry.Operation{MachineID: "source", Request: json.RawMessage(`{}`)}, Binding: b}
	engine.holds["source"] = 1
	if err = job.checkNativeStandbyActivity(ctx); err == nil {
		t.Fatal("sleep allowed during active model request")
	}
	delete(engine.holds, "source")
	if _, err = engine.DB.DB().ExecContext(ctx, `INSERT INTO leases(id,machine_id,binding_generation,principal_id,token_hash,reason,expires_at,state,revision,
			semantics_version,execution_epoch,incarnation_id,worker_revision)
		VALUES('model-lease','source',1,?,'hash','waiting for model',?,'active',1,2,?,?,1)`,
		request.PrincipalID, time.Now().Add(time.Hour).UnixMilli(), b.ExecutionEpoch, b.IncarnationID); err != nil {
		t.Fatal(err)
	}
	if err = job.checkNativeStandbyActivity(ctx); err == nil {
		t.Fatal("sleep allowed with active running lease")
	}
	op, _, err := engine.DB.Accept(ctx, request)
	if err != nil || op.WorkerID != "worker-b" || len(op.Children) != 2 {
		t.Fatalf("manual fork admission %+v: %v", op, err)
	}
	if err = engine.drive(ctx, op); err != nil {
		t.Fatal(err)
	}
	if worker.forkReceipt.OperationID != op.ID {
		t.Fatal("owner did not receive the original manual Fork")
	}
}
