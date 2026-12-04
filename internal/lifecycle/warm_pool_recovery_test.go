package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

type orgWarmWorker struct {
	*forkRuntime
	membership  workerclient.NetworkMembershipRequest
	beforeApply func()
}

func (w *orgWarmWorker) SystemBoot(context.Context) (rt.Capability, error) {
	return rt.Capability{Supported: true}, nil
}

func (w *orgWarmWorker) DiscoverLaunchBinding(context.Context, string) (rt.LaunchBinding, error) {
	panic("a warm Create must not launch a new execution")
}

func (w *orgWarmWorker) SubmitLaunch(context.Context, rt.LaunchSubmission) (rt.OperationReceipt, error) {
	panic("a warm Create must not launch a new execution")
}

func (w *orgWarmWorker) ApplyMachineNetworkMembership(_ context.Context, requested workerclient.NetworkMembershipRequest) (workerclient.NetworkMembership, error) {
	w.beforeApply()
	w.membership = requested
	return requested.Membership, nil
}

type unpublishedWarmWorker struct {
	*warmDrainTestWorker
	evidenceMode string
}

func (*unpublishedWarmWorker) SubmitFork(context.Context, rt.ForkSubmission) (rt.OperationReceipt, error) {
	panic("reconciliation submitted a second Fork")
}

func (w *unpublishedWarmWorker) QueryOperation(ctx context.Context, id string) (rt.OperationReceipt, error) {
	r, err := w.warmDrainTestWorker.QueryOperation(ctx, id)
	if err != nil || r.Fork == nil || w.binding.IncarnationID == nil || w.evidenceMode == "empty_page" || w.evidenceMode == "tampered_identity" {
		return r, err
	}
	ref := rt.ExecutionRef{InstanceID: w.binding.InstanceID, IncarnationID: *w.binding.IncarnationID, ExecutionEpoch: w.binding.ExecutionEpoch}
	inv, err := w.NativeInventory(ctx, ref)
	inv.Execution.PID, inv.Execution.PIDStartTime, inv.Execution.HostBootID = 41, 7, "boot"
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal([]byte(`[{"virtio_type":2,"block":{"capacity_bytes":4096,"managed_attachment":{
		"attachment_id":"a","device_id":"root","role":"root","volume_id":"child-root","generation_id":"g",
		"writable_head_id":"head","grant_id":"writer","execution_epoch":1}}}]`), &inv.Inventory.Devices); err != nil {
		return r, err
	}
	attestation := rt.LaunchObservation{NativeInventory: inv}
	if w.evidenceMode == "valid" {
		attestation.GuestIdentity = &rt.GuestIdentity{MachineID: strings.Repeat("2", 32), Hostname: "private",
			SourceVolumeID: "golden-root", SourceHead: "golden-old", NextSourceHead: "golden-next"}
	}
	r.ChildReady = []rt.ForkChildWitness{{OperationID: w.launch.OperationID, Observation: attestation}}
	return r, nil
}

func TestWarmClaimRecoveryDoesNotPublishOrReforkAnUnprovenChild(t *testing.T) {
	for _, tc := range []string{"legacy_absent", "legacy_completed", "missing_identity", "empty_page", "tampered_identity"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			engine, source, owner := nativeForkFixture(t, ctx)
			accepted, _, err := engine.DB.Accept(ctx, registry.AcceptRequest{
				Kind: "create", OrganizationID: owner.OrganizationID, PrincipalID: owner.PrincipalID, Epoch: owner.Epoch, Key: "warm", Scope: "POST /v1/machines",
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

func TestWarmAcceptTransfersOnlyOneExactPrivateExecution(t *testing.T) {
	ctx := t.Context()
	engine, source, owner := nativeForkFixture(t, ctx)
	ctl, err := engine.DB.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tpl := registry.Template{ID: "warm-system", Name: "System", Version: 1, ImageDigest: "image",
		Spec: JSON(map[string]string{"boot_mode": "system", "root_generation_id": "generation"})}
	if err := engine.DB.EnsureTemplate(ctx, tpl); err != nil {
		t.Fatal(err)
	}
	profile := config.WarmPoolProfile{TemplateID: tpl.ID, RuntimeInstanceID: source.route.InstanceID, CPUCount: 1, MemoryMiB: 512}
	engine.Config.WarmPool = []config.WarmPoolProfile{profile}
	slotName := WarmPoolPrefix(ctl.InstallationID, profile, source.route, tpl.ImageDigest)
	launch := rt.LaunchSubmission{Parameters: rt.LaunchParameters{Disks: []rt.LaunchDisk{{GenerationID: "generation"}}}}
	privateName := "dfwchild-private"
	ref := rt.ExecutionRef{InstanceID: "private-object", IncarnationID: "private-incarnation", ExecutionEpoch: 1}
	child := warmChild{Target: rt.LaunchBinding{InstanceID: ref.InstanceID}, Fork: rt.ForkSubmission{OperationID: "warm_private"}}
	child.Fork.Parameters.Children = []string{privateName}
	child.Ready = &rt.ForkChildWitness{OperationID: "private-child-op"}
	child.Ready.Observation.Execution.ExecutionRef = ref
	child.Ready.Observation.GuestIdentity = &rt.GuestIdentity{MachineID: strings.Repeat("2", 32)}
	if _, err := engine.DB.DB().ExecContext(ctx, `INSERT INTO warm_pool_slots(name,route_json,launch_json,ready_incarnation,guest_machine_id,ready_proof,child_fork)
		VALUES(?,?,?,?,'11111111111111111111111111111111','{}',?)`,
		slotName, string(JSON(source.route)), string(JSON(launch)), ref.IncarnationID, string(JSON(child))); err != nil {
		t.Fatal(err)
	}

	recovered := New(engine.DB, engine.runtimes, engine.Config)
	request := func(name string, cold bool) registry.AcceptRequest {
		input := Create{Name: name, TemplateID: tpl.ID, BootMode: rt.BootSystem, Start: true, ColdStart: cold}
		input.Resources.CPUs, input.Resources.Memory = 1, 512
		return registry.AcceptRequest{Kind: "create", OrganizationID: owner.OrganizationID, PrincipalID: owner.PrincipalID, Epoch: owner.Epoch,
			Key: name, Scope: "POST /v1/machines", Name: name, TemplateID: tpl.ID, DesiredPower: "running",
			RuntimeInstanceID: source.route.InstanceID, Request: JSON(input), ClaimWarm: recovered.ClaimWarmCreate,
			AdmitRuntime: func(rt.BundleRoute, string) error { return nil }}
	}
	revoked := request("revoked", false)
	revoked.AdmitGuest = func(context.Context, *sql.Tx, registry.Operation, bool) error {
		return registry.ErrGuestAuthorityRevoked
	}
	if _, _, err := engine.DB.Accept(ctx, revoked); !errors.Is(err, registry.ErrGuestAuthorityRevoked) {
		t.Fatalf("revoked claim returned %v", err)
	}
	if cold, _, err := engine.DB.Accept(ctx, request("explicit-cold", true)); err != nil || cold.State != registry.Queued {
		t.Fatalf("explicit cold consumed stock: %+v %v", cold, err)
	}
	if _, err := engine.DB.DB().ExecContext(ctx, `INSERT INTO environment_entries(organization_id,scope,name,kind,value,secret_ref,version,updated_at)
		VALUES(?,'global','BOOT_ENV','env','required',NULL,1,0)`, owner.OrganizationID); err != nil {
		t.Fatal(err)
	}
	withEnvironment := request("inherited-env", false)
	withEnvironment.Visibility = registry.MachineShared
	if cold, _, err := engine.DB.Accept(ctx, withEnvironment); err != nil || cold.State != registry.Queued {
		t.Fatalf("boot environment consumed stock: %+v %v", cold, err)
	}
	if _, err := engine.DB.DB().ExecContext(ctx, `DELETE FROM environment_entries WHERE organization_id=? AND scope='global' AND name='BOOT_ENV'`, owner.OrganizationID); err != nil {
		t.Fatal(err)
	}

	type result struct {
		op  registry.Operation
		err error
	}
	results := make(chan result, 2)
	for _, name := range []string{"first", "second"} {
		go func() {
			op, _, err := engine.DB.Accept(ctx, request(name, false))
			results <- result{op, err}
		}()
	}
	var hit registry.Operation
	for range 2 {
		got := <-results
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.op.State == registry.Dispatching && hit.ID == "" {
			hit = got.op
		} else if got.op.State != registry.Queued {
			t.Fatalf("two successful claims or failed cold fallback: %+v", got.op)
		}
	}
	if hit.ID == "" || hit.Stage != "warm_organization_network" || hit.RuntimeName != privateName || !strings.Contains(string(hit.Dispatch), child.Ready.OperationID) {
		t.Fatalf("no exact stock published: %+v", hit)
	}
	worker := &orgWarmWorker{forkRuntime: source, beforeApply: func() {
		machine, err := engine.DB.GetMachine(ctx, hit.MachineID)
		if err != nil || machine.CurrentBinding != nil {
			t.Fatalf("warm execution was published before the Worker installed network policy: %+v %v", machine, err)
		}
	}}
	recovered.runtimes = rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{source.route: worker})
	if err := recovered.drive(ctx, hit); err != nil {
		t.Fatal(err)
	}
	if worker.membership.Expected.InstanceID != ref.InstanceID || len(worker.membership.Membership.Networks) != 1 ||
		!strings.HasPrefix(worker.membership.Membership.Networks[0], "org-") {
		t.Fatal("expected scoped policy on the exact warm execution", worker.membership)
	}
	binding, err := engine.DB.GetBinding(ctx, hit.BindingID)
	if err != nil || binding.RuntimeName != privateName || binding.ExecutionRef() != ref || binding.Status != "current" {
		t.Fatalf("published a different execution: %+v %v", binding, err)
	}
	machine, err := engine.DB.GetMachine(ctx, hit.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	replayed, replay, err := engine.DB.Accept(ctx, request(machine.Name, false))
	if !replay || err != nil || replayed.ID != hit.ID || replayed.RuntimeName != privateName {
		t.Fatalf("idempotent Create replay: %+v %t %v", replayed, replay, err)
	}
	if _, err := engine.DB.Cancel(ctx, hit.ID); !errors.Is(err, registry.ErrOperationState) {
		t.Fatalf("cancelled committed warm ownership: %v", err)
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
	golden := source.references["source"]
	launch := rt.LaunchBinding{InstanceID: golden.InstanceID, ExecutionEpoch: golden.ExecutionEpoch - 1}
	binding := warmBinding(source.route, "golden")
	worker := &warmPreparationWorker{unpublishedWarmWorker: &unpublishedWarmWorker{evidenceMode: "valid",
		warmDrainTestWorker: &warmDrainTestWorker{bundle: source.route.BundleID, disposition: "RUNNING",
			binding: rt.LaunchBinding{InstanceID: "private-child-slot"}, receipts: map[string]rt.OperationReceipt{}}}}
	if _, err := engine.DB.DB().ExecContext(ctx, `INSERT INTO warm_pool_slots(name,route_json,launch_json,ready_proof)
		VALUES('golden',?,'{}','{}')`, string(JSON(source.route))); err != nil {
		t.Fatal(err)
	}
	slot := warmSlot{name: "golden", guestID: strings.Repeat("1", 32)}
	read := func() (stored sql.NullString, ready string) {
		t.Helper()
		if err := engine.DB.ReadDB().QueryRowContext(ctx, `SELECT child_fork,ready_incarnation FROM warm_pool_slots WHERE name='golden'`).Scan(&stored, &ready); err != nil {
			t.Fatal(err)
		}
		return
	}
	prepare := func(e *Engine, stored sql.NullString) error {
		slot.childJSON = stored
		return e.reconcileWarmChild(ctx, slot, binding, worker, worker, launch, config.WarmPoolProfile{})
	}
	if err := engine.reserveWarmChild(ctx, slot.name, worker, golden); err != nil || worker.submitted != 0 {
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
		child.Ready == nil || child.Ready.OperationID != worker.launch.OperationID || child.Backend != "kernel_cow" ||
		child.Ready.Observation.ForkEvidence().Disks[0].VolumeID != "child-root" || child.Ready.Observation.Execution.IncarnationID != ready {
		t.Fatalf("unproven private child %s, %q: %v", persisted.String, ready, err)
	}
	var public int
	if err := engine.DB.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM runtime_bindings WHERE runtime_name=? OR runtime_instance_object_id=?`,
		child.Fork.Parameters.Children[0], child.Target.InstanceID).Scan(&public); err != nil || public != 0 {
		t.Fatalf("prepared child has public binding: %d %v", public, err)
	}
	slot.ready, slot.childJSON = ready, persisted
	worker.binding.IncarnationID = nil
	if err := engine.reconcileWarmChild(ctx, slot, binding, worker, worker, launch, config.WarmPoolProfile{}); !errors.Is(err, registry.ErrStaleObservation) {
		t.Fatalf("lost child inventory: %v", err)
	}
	if _, ready := read(); ready != "" {
		t.Fatalf("retained a ready receipt for the exited Worker execution: %q", ready)
	}
}

type goldenGuest struct {
	rt.NativeGuestControl
	execution rt.ExecutionRef
	request   rt.ExecRequest
}

func (g *goldenGuest) GuestExec(_ context.Context, ref rt.ExecutionRef, request rt.ExecRequest) (rt.ExecResult, error) {
	if ref != g.execution {
		return rt.ExecResult{}, registry.ErrStaleObservation
	}
	g.request = request
	return rt.ExecResult{Stdout: []byte("123456789abcdef0123456789abcdef0\n")}, nil
}

func TestGoldenPreparationUsesRootWorkdirOnTheExactGuest(t *testing.T) {
	ref := rt.ExecutionRef{InstanceID: "golden", IncarnationID: "live", ExecutionEpoch: 8}
	guest := &goldenGuest{execution: ref}
	id, err := prepareGolden(t.Context(), guest, ref)
	if err != nil || id != "123456789abcdef0123456789abcdef0" {
		t.Fatalf("wrong golden identity: %q %v", id, err)
	}
	request := guest.request
	if request.Cwd != "/" || len(request.Command) != 4 || strings.Join(request.Command[:3], " ") != "/bin/sh -eu -c" ||
		strings.Count(request.Command[3], "systemctl is-system-running --wait") != 1 ||
		!strings.HasSuffix(request.Command[3], "exec /usr/sbin/smolvm-identity-helper --prepare-warm") {
		t.Fatalf("invalid golden exec: %+v", request)
	}
}
