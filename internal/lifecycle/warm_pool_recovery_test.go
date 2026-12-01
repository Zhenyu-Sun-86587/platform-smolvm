package lifecycle

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"testing"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

type unpublishedWarmWorker struct {
	*warmDrainTestWorker
	evidenceMode string
}

func (*unpublishedWarmWorker) SubmitFork(context.Context, rt.ForkSubmission) (rt.OperationReceipt, error) {
	panic("reconciliation submitted a second Fork")
}

func (w *unpublishedWarmWorker) ForkEvidence(ctx context.Context, q rt.ForkEvidenceQuery) (rt.ForkEvidencePage, error) {
	r := w.receipts[q.OperationID]
	if !q.GuestIdentity || q.Revision != r.Revision {
		panic("unscoped evidence request")
	}
	page := rt.ForkEvidencePage{OperationID: r.OperationID, InstanceID: r.InstanceID, RequestDigest: r.RequestDigest, BundleDigest: r.BundleDigest, Revision: r.Revision}
	switch w.evidenceMode {
	case "empty_page":
		return page, nil
	case "tampered_identity":
		return page, &workerclient.Fault{Code: "E_FENCE_UNPROVEN"}
	}
	ref := rt.ExecutionRef{InstanceID: w.binding.InstanceID, IncarnationID: *w.binding.IncarnationID, ExecutionEpoch: w.binding.ExecutionEpoch}
	inv, err := w.NativeInventory(ctx, ref)
	inv.Execution.PID, inv.Execution.PIDStartTime, inv.Execution.HostBootID = 41, 7, "boot"
	if err != nil {
		return page, err
	}
	if err := json.Unmarshal([]byte(`[{"virtio_type":2,"block":{"capacity_bytes":4096,"managed_attachment":{
		"attachment_id":"a","device_id":"root","role":"root","volume_id":"child-root","generation_id":"g",
		"writable_head_id":"head","grant_id":"writer","execution_epoch":1}}}]`), &inv.Inventory.Devices); err != nil {
		return page, err
	}
	attestation := rt.LaunchObservation{NativeInventory: inv}
	if w.evidenceMode == "valid" {
		attestation.GuestIdentity = &rt.GuestIdentity{MachineID: strings.Repeat("2", 32), Hostname: "private",
			SourceVolumeID: "golden-root", SourceHead: "golden-old", NextSourceHead: "golden-next"}
	}
	page.Children = []rt.ForkChildWitness{{OperationID: w.launch.OperationID, Observation: attestation}}
	return page, nil
}

func TestWarmClaimRecoveryDoesNotPublishOrReforkAnUnprovenChild(t *testing.T) {
	for _, tc := range []string{"legacy_absent", "legacy_completed", "missing_identity", "empty_page", "tampered_identity"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			engine, source, owner := nativeForkFixture(t, ctx)
			accepted, _, err := engine.DB.Accept(ctx, registry.AcceptRequest{
				Kind: "create", PrincipalID: owner.PrincipalID, Epoch: owner.Epoch, Key: "warm", Scope: "POST /v1/machines",
				Name: "child", TemplateID: "t1", RuntimeInstanceID: source.route.InstanceID,
				Request: JSON(Create{Name: "child", TemplateID: "t1", Start: true}), AdmitRuntime: func(rt.BundleRoute, string) error { return nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			b, err := engine.DB.GetBinding(ctx, accepted.BindingID)
			if err != nil {
				t.Fatal(err)
			}
			inc := "unpublished-incarnation"
			worker := &unpublishedWarmWorker{evidenceMode: tc, warmDrainTestWorker: &warmDrainTestWorker{bundle: b.RuntimeBundleID, disposition: "RUNNING", launch: rt.LaunchSubmission{OperationID: "child-op"},
				binding: rt.LaunchBinding{InstanceID: "child-slot", IncarnationID: &inc, ExecutionEpoch: 1}, receipts: map[string]rt.OperationReceipt{}}}
			fork := rt.ForkSubmission{OperationID: accepted.ID + "-warm", Kind: rt.IndependentFork, Expected: source.references["source"]}
			fork.Parameters.Children = []string{b.RuntimeName}
			fork.RequestDigest = nativeForkDigest(fork)
			intent := warmChild{Target: rt.LaunchBinding{InstanceID: "child-slot"}, Fork: fork}
			if tc != "legacy_absent" {
				r := worker.receipt(fork.OperationID, fork.Kind, fork.RequestDigest, fork.Expected.ExecutionEpoch, &fork.Expected.IncarnationID)
				r.InstanceID = fork.Expected.InstanceID
				r.Fork = &rt.ForkProgress{OriginalSourceDisposition: "STANDBY", SourceReleased: true, Children: []rt.ForkChildReceipt{{
					Name: b.RuntimeName, InstanceID: "child-slot", IncarnationID: &inc, ExecutionEpoch: 1, Phase: "COMPLETED", OperationID: "child-op",
				}}}
				worker.receipts[r.OperationID] = r
			}
			j := Job{Engine: engine, Runtime: worker, Op: accepted, Binding: b, Intent: Intent{WarmFork: &intent}}
			err = j.StageApply(ctx, "worker_warm_fork", "running", func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `INSERT INTO warm_pool_slots(name,route_json,launch_json,claimed_operation) VALUES('private','{}','{}',?)`, accepted.ID)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			for attempt := 0; attempt < 4 && !j.Op.Terminal(); attempt++ {
				if err := json.Unmarshal(j.Op.Dispatch, &j.Intent); err != nil {
					t.Fatal(err)
				}
				if err := j.reconcileLegacyWarmCreate(ctx, worker); err != nil && !errors.Is(err, rt.ErrUnavailable) {
					t.Fatal(err)
				}
				j.Op, err = engine.DB.GetOperation(ctx, accepted.ID)
				if err != nil {
					t.Fatal(err)
				}
			}
			var claim string
			if err := engine.DB.ReadDB().QueryRowContext(ctx, `SELECT claimed_operation FROM warm_pool_slots WHERE name='private'`).Scan(&claim); err != nil {
				t.Fatal(err)
			}
			if j.Op.State != registry.Failed || j.Op.Effect != registry.EffectNone || !strings.Contains(string(j.Op.Error), "WARM_IDENTITY_UNPROVEN") || claim != "" {
				t.Fatalf("unsettled warm claim: %#v %q", j.Op, claim)
			}
			want := "stop,retire"
			if tc == "legacy_absent" {
				want = ""
			}
			if strings.Join(worker.calls, ",") != want {
				t.Fatalf("worker cleanup: %v", worker.calls)
			}
		})
	}
}

func TestWarmClaimTransfersOnlyOneExactPrivateExecution(t *testing.T) {
	ctx := t.Context()
	engine, source, owner := nativeForkFixture(t, ctx)
	var jobs []*Job
	for _, name := range []string{"first", "second", "cancelled", "stale"} {
		op, _, err := engine.DB.Accept(ctx, registry.AcceptRequest{Kind: "create", PrincipalID: owner.PrincipalID, Epoch: owner.Epoch,
			Key: name, Scope: "POST /v1/machines", Name: name, TemplateID: "t1", RuntimeInstanceID: source.route.InstanceID,
			Request: JSON(Create{Name: name, TemplateID: "t1", Start: true}), AdmitRuntime: func(rt.BundleRoute, string) error { return nil }})
		if err != nil {
			t.Fatal(err)
		}
		b, err := engine.DB.GetBinding(ctx, op.BindingID)
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, &Job{Engine: engine, Runtime: source, Op: op, Binding: b})
	}
	ctl, err := engine.DB.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := engine.DB.GetTemplate(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	b := jobs[0].Binding
	profile := config.WarmPoolProfile{TemplateID: "t1", RuntimeInstanceID: source.route.InstanceID, CPUCount: 1, MemoryMiB: 512}
	engine.Config.WarmPool = []config.WarmPoolProfile{profile}
	golden := warmReadyProof{ExecutionRef: source.references["source"], Profile: profile, Image: tpl.ImageDigest,
		Installation: ctl.InstallationID, RootGeneration: "generation"}

	privateName := "dfwchild-private"
	ref := rt.ExecutionRef{InstanceID: "private-object", IncarnationID: "private-incarnation", ExecutionEpoch: 1}
	child := warmChild{Target: rt.LaunchBinding{InstanceID: ref.InstanceID}, Fork: rt.ForkSubmission{OperationID: "warm_private"}}
	child.Fork.Parameters.Children = []string{privateName}
	observation := nativeObservation(b, ref, registry.PowerRunning, "")
	observation.Native.VerifiedLaunch = true
	child.Ready = &warmChildProof{OperationID: "private-child-op", Observation: observation, Native: *observation.Native, Identity: rt.GuestIdentity{MachineID: strings.Repeat("2", 32)}}
	if _, err := engine.DB.DB().ExecContext(ctx, `INSERT INTO warm_pool_slots(name,route_json,launch_json,ready_incarnation,guest_machine_id,ready_proof,child_fork)
		VALUES('private',?,'{}',?,'11111111111111111111111111111111',?,?)`,
		string(JSON(b.BundleRoute())), ref.IncarnationID, string(JSON(golden)), string(JSON(child))); err != nil {
		t.Fatal(err)
	}
	request := Create{TemplateID: "t1", Start: true}
	request.Resources.CPUs, request.Resources.Memory = 1, 512
	if _, err := engine.DB.Cancel(ctx, jobs[2].Op.ID); err != nil {
		t.Fatal(err)
	}
	if hit, err := jobs[2].claimWarmChild(ctx, request, "generation"); hit || !errors.Is(err, registry.ErrOperationState) {
		t.Fatalf("cancelled claim hit=%t err=%v", hit, err)
	}
	if hit, err := jobs[3].claimWarmChild(ctx, request, "old-generation"); hit || err != nil {
		t.Fatalf("stale claim hit=%t err=%v", hit, err)
	}

	type result struct {
		hit bool
		err error
	}
	results := make(chan result, 2)
	// A new Engine reads the durable prepared child after a restart.
	recovered := New(engine.DB, engine.runtimes, engine.Config)
	for _, j := range jobs[:2] {
		j.Engine = recovered
		go func() {
			hit, err := j.claimWarmChild(ctx, request, "generation")
			results <- result{hit, err}
		}()
	}
	hits := 0
	for range 2 {
		got := <-results
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.hit {
			hits++
		}
	}
	if hits != 1 {
		t.Fatalf("claimed %d times", hits)
	}
	for _, j := range jobs[:2] {
		op, err := engine.DB.GetOperation(ctx, j.Op.ID)
		if err != nil {
			t.Fatal(err)
		}
		if op.State == registry.Succeeded {
			binding, err := engine.DB.GetBinding(ctx, op.BindingID)
			if err != nil || binding.RuntimeName != privateName || binding.ExecutionRef() != ref || binding.Status != "current" ||
				op.RuntimeName != privateName || !strings.Contains(string(op.Result), child.Ready.OperationID) {
				t.Fatalf("published a different execution: %+v %+v %v", op, binding, err)
			}
		} else if op.State != registry.Queued {
			t.Fatalf("claim miss changed operation state: %+v", op)
		}
	}
	if hit, err := jobs[3].claimWarmChild(ctx, request, "generation"); hit || err != nil {
		t.Fatalf("restart replay hit=%t err=%v", hit, err)
	}
}

type warmPreparationWorker struct {
	*unpublishedWarmWorker
	submitted int
}

func (w *warmPreparationWorker) SubmitFork(_ context.Context, fork rt.ForkSubmission) (rt.OperationReceipt, error) {
	w.submitted++
	inc := "private-incarnation"
	w.binding.IncarnationID, w.binding.ExecutionEpoch = &inc, 1
	w.launch.OperationID = "private-child-op"
	r := w.receipt(fork.OperationID, fork.Kind, fork.RequestDigest, fork.Expected.ExecutionEpoch, &fork.Expected.IncarnationID)
	r.InstanceID = fork.Expected.InstanceID
	r.Fork = &rt.ForkProgress{OriginalSourceDisposition: "STANDBY", SourceReleased: true, SelectedMemoryForkBackend: "kernel_cow",
		Children: []rt.ForkChildReceipt{{Name: fork.Parameters.Children[0], InstanceID: w.binding.InstanceID,
			IncarnationID: &inc, ExecutionEpoch: 1, Phase: "COMPLETED", OperationID: w.launch.OperationID}}}
	w.receipts[r.OperationID] = r
	return rt.OperationReceipt{}, rt.ErrUnavailable
}

func TestWarmPoolRecoversOnePrivateForkAfterLostReply(t *testing.T) {
	ctx := t.Context()
	engine, source, _ := nativeForkFixture(t, ctx)
	golden := warmReadyProof{ExecutionRef: source.references["source"], RootGeneration: "generation"}
	binding := warmBinding(source.route, "golden")
	worker := &warmPreparationWorker{unpublishedWarmWorker: &unpublishedWarmWorker{evidenceMode: "valid",
		warmDrainTestWorker: &warmDrainTestWorker{bundle: source.route.BundleID, disposition: "RUNNING",
			binding: rt.LaunchBinding{InstanceID: "private-child-slot"}, receipts: map[string]rt.OperationReceipt{}}}}
	if _, err := engine.DB.DB().ExecContext(ctx, `INSERT INTO warm_pool_slots(name,route_json,launch_json,ready_proof)
		VALUES('golden',?,'{}',?)`, string(JSON(source.route)), string(JSON(golden))); err != nil {
		t.Fatal(err)
	}
	slot := warmDrainSlot{name: "golden"}
	read := func() (stored sql.NullString, ready string) {
		t.Helper()
		if err := engine.DB.ReadDB().QueryRowContext(ctx, `SELECT child_fork,ready_incarnation FROM warm_pool_slots WHERE name='golden'`).Scan(&stored, &ready); err != nil {
			t.Fatal(err)
		}
		return
	}
	prepare := func(e *Engine, stored sql.NullString) error {
		return e.prepareWarmChild(ctx, slot, binding, worker, worker, stored, golden, strings.Repeat("1", 32))
	}
	if err := prepare(engine, sql.NullString{}); err != nil || worker.submitted != 0 {
		t.Fatalf("failed to persist the intent before submission: %v", err)
	}
	stored, ready := read()
	if ready != "" || !stored.Valid {
		t.Fatal("private child was exposed without a receipt")
	}
	if err := prepare(engine, stored); !errors.Is(err, rt.ErrUnavailable) || worker.submitted != 1 {
		t.Fatalf("lost reply: %v, submissions=%d", err, worker.submitted)
	}
	if err := prepare(New(engine.DB, engine.runtimes, engine.Config), stored); err != nil || worker.submitted != 1 {
		t.Fatalf("original Fork was not recovered: %v, submissions=%d", err, worker.submitted)
	}
	persisted, ready := read()
	var child warmChild
	if err := json.Unmarshal([]byte(persisted.String), &child); err != nil || ready != "private-incarnation" ||
		child.Ready == nil || child.Ready.OperationID != worker.launch.OperationID || child.Ready.Backend != "kernel_cow" ||
		child.Ready.Root.VolumeID != "child-root" || child.Ready.Native.Execution.IncarnationID != ready {
		t.Fatalf("unproven private child %s, %q: %v", persisted.String, ready, err)
	}
	var public int
	if err := engine.DB.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM runtime_bindings WHERE runtime_name=? OR runtime_instance_object_id=?`,
		child.Fork.Parameters.Children[0], child.Target.InstanceID).Scan(&public); err != nil || public != 0 {
		t.Fatalf("prepared child has public binding: %d %v", public, err)
	}
}

type goldenGuest struct {
	workerclient.LifecycleControl
	execution workerclient.Execution
	socket    net.Conn
}

func (g goldenGuest) OpenScopedGuest(_ context.Context, execution workerclient.Execution) (net.Conn, error) {
	if execution != g.execution {
		return nil, registry.ErrStaleObservation
	}
	return g.socket, nil
}

func TestGoldenPreparationUsesRootWorkdirOnTheScopedGuestStream(t *testing.T) {
	client, agent := net.Pipe()
	defer agent.Close()
	ref := workerclient.Execution{InstanceID: "golden", IncarnationID: "live", Epoch: 8}
	const identity = "123456789abcdef0123456789abcdef0"
	result := make(chan error, 1)
	go func() {
		id, err := prepareGolden(t.Context(), goldenGuest{execution: ref, socket: client}, ref, "warm_prepare")
		if err == nil && id != identity {
			err = registry.ErrStaleObservation
		}
		result <- err
	}()
	read := func(want string) struct {
		Command []string
		Workdir string
	} {
		t.Helper()
		var frame struct {
			Method  string
			Session struct {
				Command []string
				Workdir string
			}
		}
		var n uint32
		if err := binary.Read(agent, binary.BigEndian, &n); err != nil {
			t.Fatal(err)
		}
		if err := json.NewDecoder(io.LimitReader(agent, int64(n))).Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame.Method != want {
			t.Fatalf("method %q, want %q", frame.Method, want)
		}
		return frame.Session
	}
	write := func(frame any) {
		t.Helper()
		body, err := json.Marshal(frame)
		if err != nil {
			t.Fatal(err)
		}
		if err := binary.Write(agent, binary.BigEndian, uint32(len(body))); err != nil {
			t.Fatal(err)
		}
		if _, err := agent.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	read("ping")
	write(map[string]any{"status": "pong", "version": 1, "capabilities": []string{rt.SystemExecStreamCapability}})
	req := read("vm_exec_controlled")
	if req.Workdir != "/" || len(req.Command) != 4 || strings.Join(req.Command[:3], " ") != "/bin/sh -eu -c" || !strings.HasSuffix(req.Command[3], "exec /usr/sbin/smolvm-identity-helper --prepare-warm") {
		t.Fatalf("invalid golden exec: %+v", req)
	}
	write(map[string]string{"status": "started"})
	read("stdin")
	write(map[string]any{"status": "stdout", "data": []byte(identity + "\n")})
	write(map[string]any{"status": "exited", "exit_code": 0})
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}
