package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/placement"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/sealed"
)

type migrationFixture struct {
	engine         *Engine
	source, target *migrationTestWorker
	op             registry.Operation
	ctx            context.Context
	dbFile         string
}

type migrationTestWorker struct {
	createRuntime
	id         string
	steps      *[]string
	ticket     string
	fail       map[string]error
	proof      func(rt.MigrationStepRequest)
	details    func(rt.MigrationStepRequest) json.RawMessage
	attachment *wc.NetworkAttachment
}

func (w *migrationTestWorker) LookupAttachment(_ context.Context, expected wc.Execution) (wc.NetworkAttachment, error) {
	if w.attachment != nil && w.attachment.Lease.Execution == expected {
		return *w.attachment, nil
	}
	return wc.NetworkAttachment{}, &wc.Fault{Code: "E_NOT_FOUND", Message: "execution has no managed network attachment"}
}

func (w *migrationTestWorker) MigrationStep(_ context.Context, in rt.MigrationStepRequest) (rt.MigrationReceipt, error) {
	if w.ticket != "" && w.ticket != in.Ticket.Digest() || w.id != in.Endpoint().WorkerID {
		return rt.MigrationReceipt{}, rt.ErrConflict
	}
	w.ticket = in.Ticket.Digest()
	*w.steps = append(*w.steps, in.Step)
	if w.proof != nil {
		w.proof(in)
	}
	if err := w.fail[in.Step]; err != nil {
		delete(w.fail, in.Step)
		return rt.MigrationReceipt{}, err
	}
	receipt := rt.MigrationReceipt{
		MigrationID: in.Ticket.ID, TicketDigest: w.ticket, Step: in.Step, Execution: in.Endpoint().Execution, Proof: "proof-" + in.Step,
	}
	if in.Step == rt.MigrationHoldSource || in.Step == rt.MigrationPrepareTarget || in.Step == rt.MigrationFenceSource {
		receipt.ManifestDigest = "manifest"
		if in.Ticket.Mode == rt.MigrationLive {
			receipt.CaptureID = "live-capture"
		}
	}
	if w.details != nil {
		receipt.Details = w.details(in)
	}
	side := "source"
	endpoint := in.Endpoint()
	if endpoint == in.Ticket.Target {
		side = "target"
	}
	receipt.ProofScope = &rt.MigrationProofScope{Side: side, OwnerEpoch: endpoint.OwnerEpoch,
		BindingRevision: endpoint.Generation, ManifestDigest: receipt.ManifestDigest}
	return receipt, nil
}

func newMigrationFixture(t *testing.T, mode, power string) migrationFixture {
	t.Helper()
	ctx := context.Background()
	dbFile := filepath.Join(t.TempDir(), "migration.db")
	db, err := registry.Open(ctx, dbFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctl, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	routes := map[rt.BundleRoute]rt.Adapter{}
	steps := []string{}
	src := &migrationTestWorker{id: "source-worker", steps: &steps, fail: make(map[string]error)}
	dst := &migrationTestWorker{id: "target-worker", steps: &steps, fail: make(map[string]error)}
	for _, worker := range []*migrationTestWorker{src, dst} {
		route := rt.BundleRoute{WorkerID: worker.id, InstanceID: worker.id + "-route", LocalInstanceID: "local", BundleID: "bundle"}
		if err := db.RegisterWorker(ctx, registry.Worker{ID: worker.id, Name: worker.id}); err != nil {
			t.Fatal(err)
		}
		if err := db.RegisterRuntime(ctx, route, "node-endpoint", json.RawMessage(`{"contracts":{"state_reader_id":"reader"}}`)); err != nil {
			t.Fatal(err)
		}
		routes[route] = worker
	}
	_, err = db.DB().ExecContext(ctx, `
	INSERT INTO principals(id,username,created_at) VALUES ('owner','migrator',1);
	INSERT INTO templates(id,name,version,image_digest,spec_json,capabilities_json) VALUES('t','base',1,'image','{}','{}');
	INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running,worker_id)
		 VALUES('m_machine','m_machine','t',1,1,?,'{}','{}',1,'source-worker');
	INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,observed_state,
		worker_id,runtime_instance_id,runtime_bundle_id,runtime_instance_object_id,incarnation_id,execution_epoch,power_state,last_capture_id)
		VALUES('source-binding','m_machine',1,'machine-runtime','current','namespace','spec',?,
			'source-worker','source-worker-route','bundle','source-execution','source-incarnation',5,?,'original-capture');
	INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,worker_id,
		runtime_instance_id,runtime_bundle_id) VALUES('old-attempt','m_machine',2,'failed-runtime','retired','old-namespace','spec',
		'source-worker','source-worker-route','bundle');
	UPDATE machines SET current_binding_id='source-binding' WHERE id='m_machine';`, power, power, power)
	if err != nil {
		t.Fatal(err)
	}
	engine := New(db, rt.NewResolver(nil, routes), config.Config{})
	input := registry.MigrationInput{Mode: mode, TargetWorkerID: dst.id}
	request := registry.AcceptRequest{Kind: rt.MigrateMachine, MachineID: "m_machine", PrincipalID: "owner", Epoch: ctl.ControlEpoch,
		Key: "one-migration", Scope: "POST /v1/machines/m_machine/migrations", ExpectedRevision: 1, Request: JSON(input),
		AdmitRuntime: engine.AdmitMigrationRoute,
		OnAccepted: func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
			return db.SeedMigrationTx(ctx, tx, op, input)
		}}
	op, replayed, err := db.Accept(ctx, request)
	if err != nil || replayed {
		t.Fatalf("accept %v replay=%v", err, replayed)
	}
	replay, replayed, err := db.Accept(ctx, request)
	if err != nil || !replayed || replay.ID != op.ID {
		t.Fatalf("replay %+v, replay=%v, err=%v", replay, replayed, err)
	}
	var active *registry.ActiveOperationError
	if err := db.CheckMigrationAccess(ctx, "m_machine"); !errors.As(err, &active) || active.OperationID != op.ID {
		t.Fatalf("gateway access overlapped migration: %v", err)
	}
	_, err = db.DB().ExecContext(ctx, `UPDATE machines SET worker_id='target-worker' WHERE id='m_machine'`)
	if err == nil {
		t.Fatal("direct Worker owner change bypassed the migration journal")
	}
	return migrationFixture{engine: engine, source: src, target: dst, op: op, ctx: ctx, dbFile: dbFile}
}

func (f migrationFixture) runTo(t *testing.T, stage string) registry.Operation {
	t.Helper()
	for range 30 {
		op, err := f.engine.DB.GetOperation(f.ctx, f.op.ID)
		if err != nil {
			t.Fatal(err)
		}
		if op.Stage == stage || op.State == stage {
			return op
		}
		if op.Terminal() || op.State == registry.RecoveryRequired {
			t.Fatalf("before %s, got operation %s/%s (%s)", stage, op.State, op.Stage, op.Error)
		}
		if err := f.engine.driveMigrationStep(f.ctx, op); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatalf("did not reach %s", stage)
	return registry.Operation{}
}

func (f migrationFixture) action(t *testing.T, op registry.Operation, action string) error {
	t.Helper()
	tx, err := f.engine.DB.DB().BeginTx(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := f.engine.DB.RequestMigrationActionTx(f.ctx, tx, op.ID, op.Version, action, op.Version); err != nil {
		return err
	}
	return tx.Commit()
}

func TestMachineMigrationPreservesSourceWhenColdBootEnvironmentCannotBeApplied(t *testing.T) {
	for _, phase := range []string{rt.MigrationPreflightTarget, registry.MigrationSourceFenced} {
		t.Run(phase, func(t *testing.T) {
			f := newMigrationFixture(t, rt.MigrationCold, string(registry.PowerStopped))
			f.runTo(t, phase)
			store := environment.New(f.engine.DB, t.TempDir())
			view, err := store.Machine(f.ctx, "m_machine")
			if err != nil {
				t.Fatal(err)
			}
			tx, err := f.engine.DB.DB().BeginTx(f.ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := store.Configure(f.ctx, tx, "m_machine", view.Revision.Machine, environment.Configuration{
				Env: map[string]string{"BOOT_REQUIRED": "synthetic"},
			}); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			op := f.runTo(t, registry.Failed)
			var fault struct{ Code string }
			if err := json.Unmarshal(op.Error, &fault); err != nil || fault.Code != "BOOT_ENVIRONMENT_MIGRATION_UNAVAILABLE" {
				t.Fatalf("unexpected failure %s: %v", op.Error, err)
			}
			machine, err := f.engine.DB.GetMachine(f.ctx, "m_machine")
			if err != nil || machine.WorkerID != f.source.id || machine.BindingGeneration != 1 ||
				slices.Contains(*f.target.steps, rt.MigrationActivateTarget) {
				t.Fatalf("cold migration changed owner or activated the target: %v", err)
			}
			if phase == registry.MigrationSourceFenced && !slices.Contains(*f.source.steps, rt.MigrationResumeSource) {
				t.Fatal("fenced source was not released")
			}
		})
	}
}

func TestMachineMigrationReplaysCommittedTargetAfterLostActivation(t *testing.T) {
	f := newMigrationFixture(t, rt.MigrationCold, "hibernated")
	f.target.fail[rt.MigrationActivateTarget] = rt.ErrUnavailable
	f.target.proof = func(in rt.MigrationStepRequest) {
		if in.Step != rt.MigrationActivateTarget {
			if in.Decision != nil && in.Step == rt.MigrationPrepareTarget {
				t.Fatal("target prepared with an owner decision")
			}
			return
		}
		m, err := f.engine.DB.GetMachine(f.ctx, "m_machine")
		if err != nil || in.Decision == nil || m.WorkerID != f.target.id || m.BindingGeneration != 3 ||
			in.Decision.Source.OwnerEpoch != 1 || in.Decision.Target.OwnerEpoch != 2 ||
			in.Decision.SourceFenceProof != "proof-fence_source" || in.Decision.TargetReadyProof != "proof-prepare_target" {
			t.Fatalf("activation preceded exact committed owner: machine=%+v decision=%+v err=%v", m, in.Decision, err)
		}
	}
	op := f.runTo(t, registry.RecoveryRequired)
	if err := f.action(t, op, "cancel"); !errors.Is(err, registry.ErrOperationState) {
		t.Fatalf("post-CAS cancel error = %v", err)
	}
	if err := f.action(t, op, "retry"); err != nil {
		t.Fatal(err)
	}
	final := f.runTo(t, registry.Succeeded)
	source, err := f.engine.DB.GetBinding(f.ctx, "source-binding")
	if err != nil || source.Status != "retired" || source.LastCaptureID != "original-capture" {
		t.Fatalf("original capture or binding changed: %+v %v", source, err)
	}
	machine, err := f.engine.DB.GetMachine(f.ctx, "m_machine")
	if err != nil || machine.WorkerID != f.target.id || machine.CurrentBinding.PowerState != registry.PowerRunning || machine.ID != "m_machine" {
		t.Fatalf("unexpected target machine %+v %v", machine, err)
	}
	if slices.Contains(*f.source.steps, rt.MigrationResumeSource) {
		t.Fatal("source resumed after target ownership")
	}
	if err := f.engine.DB.CheckMigrationAccess(f.ctx, "m_machine"); err != nil {
		t.Fatalf("completed migration retained access lock: %v", err)
	}
	result, err := f.engine.DB.GetMigrationStatus(f.ctx, final.ID, machine.ID)
	if err != nil || result.Phase != registry.MigrationCompleted || result.Decision != "target" || result.Connections != "isolated" {
		t.Fatalf("unexpected result %+v %v", result, err)
	}
}

func TestMigrationReleasesSourcePlacementAfterFinalReceipt(t *testing.T) {
	f := newMigrationFixture(t, rt.MigrationCold, "hibernated")
	db := f.engine.DB
	const launchID = "original-start"
	if _, err := db.DB().ExecContext(f.ctx, `
		INSERT INTO operations(id,control_epoch,principal_id,machine_id,binding_id,binding_generation,runtime_name,kind,
			state,stage,effect,request_json,created_at,updated_at,heavy,worker_id,runtime_instance_id,runtime_bundle_id)
		SELECT ?,control_epoch,principal_id,machine_id,binding_id,binding_generation,runtime_name,'start',
			'succeeded','completed','applied','{}',1,1,1,worker_id,runtime_instance_id,runtime_bundle_id FROM operations WHERE id=?;
		INSERT INTO placement_reservations(operation_id,worker_id,runtime_instance_id,bundle_id,control_epoch,request_digest,
			vcpus,memory_mib,storage_bytes,heavy_slots,phase,updated_at)
		SELECT id,worker_id,runtime_instance_id,runtime_bundle_id,control_epoch,'old-request',1,512,0,1,'unknown',1
			FROM operations WHERE id=?`, launchID, f.op.ID, launchID); err != nil {
		t.Fatal(err)
	}
	f.runTo(t, registry.MigrationCleanupPending)
	enrollment := registry.WorkerEnrollment{WorkerID: f.source.id, Generation: 1,
		Authority: f.op.ControlEpoch, CertificateFingerprint: "migration-test"}
	if err := db.EnrollWorker(f.ctx, enrollment); err != nil {
		t.Fatal(err)
	}
	sample := placement.Sample{WorkerID: f.source.id, EnrollmentGeneration: 1, ControlEpoch: f.op.ControlEpoch,
		Session: placement.Session{HostBootID: "worker-boot", BrokerSessionID: "broker", NodeSessionID: "node"},
		Source:  placement.SourceWorkerBudget, Reconciled: true,
		Budget: placement.Budget{Capacity: placement.Resources{VCPUs: 4, MemoryMiB: 4096, HeavySlots: 1}}}
	check := func(sequence int64, nonce, phase string) {
		t.Helper()
		sample.Sequence, sample.QueryNonce = sequence, nonce
		now := time.Now()
		if err := db.RecordWorkerSample(f.ctx, sample, placement.Query{Nonce: nonce, StartedAt: now, CompletedAt: now}); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetPlacementReservation(f.ctx, launchID)
		if err != nil || got.Phase != phase {
			t.Fatalf("source reservation = %+v, want %s, err=%v", got, phase, err)
		}
	}
	check(1, "before-finalization", placement.Unknown)
	f.runTo(t, registry.Succeeded)
	check(2, "after-finalization", placement.Released)
}

func TestMachineMigrationRejectsNetworkedInactiveColdSourceBeforeHold(t *testing.T) {
	for _, power := range []string{"stopped", "hibernated"} {
		t.Run(power, func(t *testing.T) {
			f := newMigrationFixture(t, rt.MigrationCold, power)
			_, err := f.engine.DB.DB().ExecContext(f.ctx, `UPDATE machines
				SET spec_json='{"network":{"network_id":"private","mode":"native"}}' WHERE id='m_machine'`)
			if err != nil {
				t.Fatal(err)
			}
			final := f.runTo(t, registry.Failed)
			status, err := f.engine.DB.GetMigrationStatus(f.ctx, final.ID, "m_machine")
			if err != nil || final.Effect != registry.EffectNone || status.Decision != "source" ||
				!slices.Equal(*f.source.steps, []string{rt.MigrationInspectSource}) {
				t.Fatalf("inactive network safety: operation=%+v status=%+v steps=%v err=%v",
					final, status, *f.source.steps, err)
			}
			source, err := f.engine.DB.GetBinding(f.ctx, "source-binding")
			if err != nil || source.Status != "current" || source.LastCaptureID != "original-capture" {
				t.Fatalf("inactive source or saved point changed: %+v %v", source, err)
			}
		})
	}
}

func TestMachineMigrationAbortTargetBeforeResumingFencedSource(t *testing.T) {
	f := newMigrationFixture(t, rt.MigrationLive, "running")
	op := f.runTo(t, registry.MigrationSourceFenced)
	if err := f.action(t, op, "cancel"); err != nil {
		t.Fatal(err)
	}
	final := f.runTo(t, registry.Cancelled)
	if final.ID != op.ID {
		t.Fatal("cancel created a second operation")
	}
	steps := *f.source.steps
	aborted, resumed := slices.Index(steps, rt.MigrationAbortTarget), slices.Index(steps, rt.MigrationResumeSource)
	if aborted < 0 || resumed <= aborted || slices.Contains(steps, rt.MigrationActivateTarget) {
		t.Fatalf("invalid rollback sequence %v", steps)
	}
	m, err := f.engine.DB.GetMachine(f.ctx, "m_machine")
	if err != nil || m.WorkerID != f.source.id || m.BindingGeneration != 1 || m.CurrentBinding.ID != "source-binding" {
		t.Fatalf("rollback altered ownership %+v %v", m, err)
	}
}

func TestMachineMigrationRequiresFenceWhenSourceUnreachable(t *testing.T) {
	f := newMigrationFixture(t, rt.MigrationLive, "running")
	f.source.fail[rt.MigrationFenceSource] = rt.ErrUnavailable
	unknown := f.runTo(t, registry.RecoveryRequired)
	m, err := f.engine.DB.GetMachine(f.ctx, "m_machine")
	if err != nil || m.WorkerID != f.source.id || slices.Contains(*f.source.steps, rt.MigrationActivateTarget) {
		t.Fatalf("source outage allowed activation: %+v %v %v", m, err, *f.source.steps)
	}
	if err := f.action(t, unknown, "reconcile"); err != nil {
		t.Fatal(err)
	}
	final := f.runTo(t, registry.Succeeded)
	status, err := f.engine.DB.GetMigrationStatus(f.ctx, final.ID, m.ID)
	if err != nil || status.CaptureID != "live-capture" || status.PauseMS == nil {
		t.Fatalf("live receipt missing: %+v %v", status, err)
	}
	if f.source.ticket == "" || f.source.ticket != f.target.ticket {
		t.Fatalf("Workers did not reconcile one immutable ticket: %q %q", f.source.ticket, f.target.ticket)
	}
}

func TestMachineMigrationRebindsAutomaticGuestCredentials(t *testing.T) {
	f := newMigrationFixture(t, rt.MigrationLive, "running")
	service := auth.New(f.engine.DB)
	owner, err := service.Bootstrap(f.ctx, "migration-owner", "migration-fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	grant, err := service.CreateGuestGrant(f.ctx, owner, auth.GuestGrantSpec{SourceMachineID: "m_machine",
		Action: auth.GuestRead, Automatic: true, Scope: auth.GuestScopeSelf, MaximumUses: 4, ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	attestation := func() auth.AttestedGuestContext {
		t.Helper()
		m, err := f.engine.DB.GetMachine(f.ctx, "m_machine")
		if err != nil || m.CurrentBinding == nil {
			t.Fatalf("machine missing current binding: %+v %v", m, err)
		}
		b := m.CurrentBinding
		return auth.AttestedGuestContext{MachineID: m.ID, WorkerID: b.WorkerID, BindingID: b.ID, Generation: b.Generation,
			RuntimeInstanceID: b.RuntimeInstanceID, RuntimeBundleID: b.RuntimeBundleID, RuntimeObjectID: b.RuntimeInstanceObjectID,
			IncarnationID: b.IncarnationID, ExecutionEpoch: b.ExecutionEpoch}
	}
	issue := func(peer auth.AttestedGuestContext) (auth.GuestCredential, error) {
		return service.IssueAutomaticGuestCredential(f.ctx, peer, auth.GuestCredentialRequest{Action: auth.GuestRead, Target: peer.MachineID})
	}
	use := func(peer auth.AttestedGuestContext, secret string) error {
		return service.UseGuestGrant(f.ctx, peer, secret, auth.GuestRead, peer.MachineID, func(_ *sql.Tx, p auth.GuestPrincipal) error {
			if p.GrantID != grant {
				t.Fatalf("grant changed after migration: %s", p.GrantID)
			}
			return nil
		})
	}
	source := attestation()
	prior, err := issue(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := use(source, prior.Token); err != nil {
		t.Fatal(err)
	}
	f.runTo(t, registry.Succeeded)
	target := attestation()
	if source.MachineID != target.MachineID || source.BindingID == target.BindingID || target.WorkerID != f.target.id ||
		target.Generation <= source.Generation || target.IncarnationID == source.IncarnationID {
		t.Fatalf("target did not rotate exact scope: source=%+v target=%+v", source, target)
	}
	if _, err := issue(source); err == nil {
		t.Fatal("retired source attestation could renew credentials")
	}
	if err := use(source, prior.Token); err == nil {
		t.Fatal("retired source attestation still authorized old credential")
	}
	if err := use(target, prior.Token); err == nil {
		t.Fatal("target attestation accepted the old credential")
	}
	next, err := issue(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := use(target, next.Token); err != nil {
		t.Fatal(err)
	}
}

func TestMachineMigrationReplaysWorkerProgress(t *testing.T) {
	f := newMigrationFixture(t, rt.MigrationCold, "running")
	f.source.fail[rt.MigrationHoldSource] = &wc.Fault{Code: "E_OPERATION_IN_PROGRESS", Message: "still holding"}
	f.runTo(t, registry.Succeeded)
	var holds int
	for _, step := range *f.source.steps {
		if step == rt.MigrationHoldSource {
			holds++
		}
	}
	if holds != 2 {
		t.Fatalf("source hold replay count = %d", holds)
	}
}

func TestMigrationDrainsDurableStepsAndYieldsOnPendingWorker(t *testing.T) {
	f := newMigrationFixture(t, rt.MigrationCold, "running")
	f.source.fail[rt.MigrationHoldSource] = &wc.Fault{Code: "E_OPERATION_IN_PROGRESS"}
	if err := f.engine.followOperation(f.ctx, f.op.ID); err != nil {
		t.Fatal(err)
	}
	op, err := f.engine.DB.GetOperation(f.ctx, f.op.ID)
	if err != nil || op.Stage != rt.MigrationHoldSource {
		t.Fatalf("operation did not yield at the pending source hold: %+v, %v", op, err)
	}
	if !slices.Equal(*f.source.steps, []string{rt.MigrationInspectSource, rt.MigrationPreflightTarget, rt.MigrationHoldSource}) {
		t.Fatalf("source was polled again without new durable progress: %v", *f.source.steps)
	}
	op = f.runTo(t, registry.MigrationCleanupPending)
	if !slices.Contains(*f.source.steps, rt.MigrationFinalizeTarget) {
		t.Fatal("target availability precedes finalization")
	}
	if slices.Contains(*f.source.steps, rt.MigrationFinalizeSource) {
		t.Fatal("source finalizer ran in the target-ready scheduling turn")
	}
	f.runTo(t, registry.Succeeded)
}

func TestMigrationDoesNotDispatchTheNextPhaseInMaintenance(t *testing.T) {
	f := newMigrationFixture(t, rt.MigrationCold, "running")
	op := f.runTo(t, rt.MigrationPrepareTarget)
	dispatched := len(*f.source.steps)
	if _, err := f.engine.DB.SetMaintenance(f.ctx, true, "test maintenance"); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.drive(f.ctx, op); !errors.Is(err, registry.ErrMaintenance) {
		t.Fatalf("migration during maintenance returned %v", err)
	}
	if len(*f.source.steps) != dispatched {
		t.Fatalf("maintenance dispatched the next phase: %v", *f.source.steps)
	}
}

func migrationTestAttachment(source rt.MigrationEndpoint) wc.NetworkAttachment {
	a := wc.NetworkAttachment{NetworkID: "private", DNSName: "synthetic.private", PolicyRevision: 1,
		RequestDigest: "sha256:" + strings.Repeat("f", 64)}
	a.Lease.Execution = workerExecutionRef(source.Execution)
	a.Lease.IncarnationID = source.BindingIncarnationID
	a.Lease.RouteID, a.Lease.HostBootID = "deep", "boot-test"
	a.Lease.LeaseID, a.Lease.OperationID, a.Lease.Session = "source-tap", "source-launch", "source-session"
	a.Lease.Bundle, a.Lease.Revision, a.Lease.State, a.Lease.Gate = source.BundleDigest, 11, "attached", "open"
	net := &a.Lease.Attachment
	net.ID, net.Schema, net.Mode, net.RouteDomain, net.DeviceID = "source-network", "NetworkAttachment/1", rt.FixedInternalNetwork, "fixed", "net0"
	net.Address = netip.MustParseAddr("10.38.0.4")
	net.GuestAddress = netip.MustParseAddr("192.168.30.2")
	net.Gateway, net.Prefix, net.MAC = netip.MustParseAddr("192.168.30.1"), 24, [6]uint8{2, 0, 0, 0, 0, 4}
	return a
}

func migrationTestTransfer(ticket rt.MigrationTicket, source wc.NetworkAttachment) wc.NetworkTransfer {
	geometry := source.Lease.Attachment
	return wc.NetworkTransfer{
		MigrationID: ticket.ID, MachineID: ticket.MachineID, SourceWorkerID: ticket.Source.WorkerID, TargetWorkerID: ticket.Target.WorkerID,
		ExpectedOwnerEpoch: ticket.Source.OwnerEpoch, TargetExecutionEpoch: ticket.Target.Execution.ExecutionEpoch,
		AttachmentID: geometry.ID, AttachmentRevision: source.Lease.Revision, PolicyRevision: source.PolicyRevision,
		TargetAttachmentID: "target-network", TargetAttachmentRevision: 2, NetworkMode: geometry.Mode,
		PrivateAddress: geometry.Address, GuestAddress: geometry.GuestAddress, GuestGateway: geometry.Gateway,
		GuestPrefix: geometry.Prefix, GuestMAC: geometry.MAC, RouteDomainID: geometry.RouteDomain,
	}
}

func networkTestReady(ticket rt.MigrationTicket, transfer wc.NetworkTransfer) json.RawMessage {
	return JSON(map[string]any{"network": migrationNetworkReadyProof{
		Transfer: transfer, OperationID: ticket.TargetOperationID(), RequestDigest: ticket.Digest(),
	}, "network_prepared": wc.NetworkTransferReceipt{Transfer: transfer, State: "prepared", ActivationRevision: 1}})
}

func TestMachineMigrationInactiveSourceUsesExactHistoricalLease(t *testing.T) {
	for _, stale := range []bool{false, true} {
		name := "exact lease"
		if stale {
			name = "wrong retired revision"
		}
		t.Run(name, func(t *testing.T) {
			f := newMigrationFixture(t, rt.MigrationCold, "hibernated")
			m, err := f.engine.DB.GetMachineMigration(f.ctx, f.op.ID)
			if err != nil {
				t.Fatal(err)
			}
			source := migrationTestAttachment(m.Ticket.Source)
			retired := source.Lease.Revision + 1
			if stale {
				retired++
			}
			_, err = f.engine.DB.DB().ExecContext(f.ctx, `UPDATE machines
				SET spec_json='{"network":{"network_id":"private","mode":"fixed_internal"}}' WHERE id='m_machine'`)
			if err != nil {
				t.Fatal(err)
			}
			f.source.details = func(in rt.MigrationStepRequest) json.RawMessage {
				switch in.Step {
				case rt.MigrationInspectSource:
					return JSON(map[string]any{"reversible_network": true, "source_attachment": source,
						"historical_network": historicalMigrationAttachment{PublishedRevision: source.Lease.Revision - 1, RetiredRevision: retired}})
				case rt.MigrationFenceSource:
					if in.Ready == nil || in.Hold == nil {
						t.Fatal("fence did not cite both sides")
					}
					return JSON(map[string]string{"writer_gate": "confirmed_stopped", "relay_gate": "exited", "tap_gate": "retired"})
				}
				return nil
			}
			if !stale {
				transfer := migrationTestTransfer(m.Ticket, source)
				f.target.details = func(in rt.MigrationStepRequest) json.RawMessage {
					switch in.Step {
					case rt.MigrationPrepareTarget:
						return networkTestReady(m.Ticket, transfer)
					case rt.MigrationActivateTarget:
						if in.Decision == nil {
							t.Fatal("target activation lacked owner decision")
						}
						return JSON(map[string]any{"network_published": wc.NetworkTransferReceipt{
							Transfer: transfer, State: "committed", ActivationRevision: 2, Published: true}})
					}
					return nil
				}
			}
			if stale {
				f.runTo(t, registry.Failed)
				if slices.Contains(*f.source.steps, rt.MigrationHoldSource) {
					t.Fatal("stale historical lease reached source hold")
				}
				return
			}
			final := f.runTo(t, registry.Succeeded)
			status, err := f.engine.DB.GetMigrationStatus(f.ctx, final.ID, m.Ticket.MachineID)
			if err != nil || status.Connections != "reconnect" || status.Decision != "target" {
				t.Fatalf("unexpected migration status: %+v, %v", status, err)
			}
			binding, err := f.engine.DB.GetBinding(f.ctx, m.Ticket.Source.BindingID)
			if err != nil || binding.Status != "retired" || binding.LastCaptureID != "original-capture" {
				t.Fatalf("historical capture changed: %+v, %v", binding, err)
			}
		})
	}
}

func TestMachineMigrationRequiresTargetRelayFenceBeforeNetworkRollback(t *testing.T) {
	f := newMigrationFixture(t, rt.MigrationLive, "running")
	m, err := f.engine.DB.GetMachineMigration(f.ctx, f.op.ID)
	if err != nil {
		t.Fatal(err)
	}
	source := migrationTestAttachment(m.Ticket.Source)
	f.source.attachment = &source
	f.source.details = func(in rt.MigrationStepRequest) json.RawMessage {
		switch in.Step {
		case rt.MigrationInspectSource:
			return JSON(map[string]bool{"reversible_network": true})
		case rt.MigrationFenceSource:
			return JSON(map[string]string{"writer_gate": "capture_stop_reserved", "relay_gate": "parked", "tap_gate": "closed"})
		case rt.MigrationResumeSource:
			restored := source
			restored.Lease.Revision++
			f.source.attachment = &restored
			return JSON(map[string]wc.NetworkAttachment{"reopened_attachment": restored})
		}
		return nil
	}
	transfer := migrationTestTransfer(m.Ticket, source)
	relayClosed := false
	f.target.details = func(in rt.MigrationStepRequest) json.RawMessage {
		switch in.Step {
		case rt.MigrationPrepareTarget:
			return networkTestReady(m.Ticket, transfer)
		case rt.MigrationAbortTarget:
			return JSON(map[string]any{"network_aborted": wc.NetworkTransferReceipt{
				Transfer: transfer, State: "aborted", ActivationRevision: 2,
			}, "writer_closed": true, "tap_closed": true, "relay_closed": relayClosed})
		}
		return nil
	}
	hold := f.runTo(t, registry.MigrationSourceFenced)
	if err := f.action(t, hold, "cancel"); err != nil {
		t.Fatal(err)
	}
	recovery := f.runTo(t, registry.RecoveryRequired)
	if slices.Contains(*f.source.steps, rt.MigrationResumeSource) {
		t.Fatal("source resumed without the target relay fence")
	}
	relayClosed = true
	if err := f.action(t, recovery, "reconcile"); err != nil {
		t.Fatal(err)
	}
	f.runTo(t, registry.Cancelled)
	binding, err := f.engine.DB.GetBinding(f.ctx, m.Ticket.Source.BindingID)
	if err != nil || binding.Status != "current" || f.source.attachment.Lease.Revision != source.Lease.Revision+1 {
		t.Fatalf("original source was not restored: %+v, %v", binding, err)
	}
}

func TestMachineMigrationReopenAfterWorkerTAPRecovery(t *testing.T) {
	f := newMigrationFixture(t, rt.MigrationLive, "running")
	m, err := f.engine.DB.GetMachineMigration(f.ctx, f.op.ID)
	if err != nil {
		t.Fatal(err)
	}
	original := migrationTestAttachment(m.Ticket.Source)
	tun := migrationTestTransfer(m.Ticket, original)
	d := migrationDriver{engine: f.engine, source: f.source, record: m}
	d.record.Evidence.Receipts = make(map[string]rt.MigrationReceipt)
	n := migrationNetwork{Source: original, Ready: &migrationNetworkReadyProof{Transfer: tun},
		TargetAbort: &wc.NetworkTransferReceipt{Transfer: tun, State: "aborted", ActivationRevision: 2}}
	d.saveNetwork(n)
	proof := migrationRecoveredTAP{OriginalRevision: original.Lease.Revision,
		ClosedRevision: original.Lease.Revision + 2, BrokerSessionID: "new-broker-session"}
	for _, test := range []struct {
		name      string
		change    func(*migrationRecoveredTAP, *wc.NetworkAttachment)
		disagrees bool
		wantErr   bool
	}{
		{name: "exact recovery"},
		{name: "missing proof", change: func(p *migrationRecoveredTAP, _ *wc.NetworkAttachment) { *p = migrationRecoveredTAP{} }, wantErr: true},
		{name: "wrong original revision", change: func(p *migrationRecoveredTAP, _ *wc.NetworkAttachment) { p.OriginalRevision++ }, wantErr: true},
		{name: "wrong closed revision", change: func(p *migrationRecoveredTAP, _ *wc.NetworkAttachment) { p.ClosedRevision++ }, wantErr: true},
		{name: "reused broker session", change: func(p *migrationRecoveredTAP, _ *wc.NetworkAttachment) { p.BrokerSessionID = original.Lease.Session }, wantErr: true},
		{name: "different host boot", change: func(_ *migrationRecoveredTAP, a *wc.NetworkAttachment) { a.Lease.HostBootID = "different-boot" }, wantErr: true},
		{name: "current Worker lease disagrees", disagrees: true, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			received := proof
			reopened := original
			reopened.Lease.Revision = proof.ClosedRevision + 1
			if test.change != nil {
				test.change(&received, &reopened)
			}
			observed := reopened
			if test.disagrees {
				observed.Lease.Revision++
			}
			f.source.attachment = &observed
			details := map[string]any{"reopened_attachment": reopened}
			if received != (migrationRecoveredTAP{}) {
				details["recovered_tap"] = received
			}
			d.record.Evidence.Receipts[rt.MigrationResumeSource] = rt.MigrationReceipt{
				MigrationID: m.Ticket.ID, TicketDigest: m.Ticket.Digest(), Step: rt.MigrationResumeSource,
				Execution: m.Ticket.Source.Execution, Proof: "resume-proof", Details: JSON(details),
				ProofScope: &rt.MigrationProofScope{Side: "source", OwnerEpoch: m.Ticket.Source.OwnerEpoch, BindingRevision: m.Ticket.Source.Generation},
			}
			err := d.restoreAbortedNetwork(f.ctx)
			if test.wantErr && !errors.Is(err, rt.ErrUncertain) || !test.wantErr && err != nil {
				t.Fatalf("restore with recovery proof returned %v", err)
			}
		})
	}
}

type migrationBootTestTarget struct {
	*migrationTestWorker
	delivered int
}

func (*migrationBootTestTarget) CheckMigrationBootEnvironment(context.Context, rt.MigrationTicket) error {
	return nil
}

func (w *migrationBootTestTarget) SubmitMigrationBootEnvironment(_ context.Context, ticket rt.MigrationTicket, attempt rt.BootEnvironmentAttempt, nonce string, values map[string]string) (rt.OperationReceipt, error) {
	if values["MIGRATION_BOOT"] != "synthetic-m13-boot-value" || len(nonce) != 64 || attempt.Revision.Machine != 2 {
		return rt.OperationReceipt{}, rt.ErrInvalid
	}
	w.delivered++
	slot := ticket.BootDelivery()
	return rt.OperationReceipt{OperationID: slot.OperationID, RequestDigest: slot.RequestDigest, InstanceID: slot.Expected.InstanceID,
		RouteID: "deep", BundleDigest: ticket.Target.BundleDigest, ExpectedExecutionEpoch: slot.Expected.ExecutionEpoch,
		Kind: rt.Launch, Phase: "NEW", Revision: 1}, nil
}

func TestMachineMigrationColdBootDeliverySurvivesActivationReplyLoss(t *testing.T) {
	f := newMigrationFixture(t, rt.MigrationCold, "stopped")
	f.engine.Config.StateDir = t.TempDir()
	m, err := f.engine.DB.GetMachineMigration(f.ctx, f.op.ID)
	if err != nil {
		t.Fatal(err)
	}
	target := &migrationBootTestTarget{migrationTestWorker: f.target}
	f.engine.runtimes = rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{
		migrationBinding(m.Ticket.Source).BundleRoute(): f.source, migrationBinding(m.Ticket.Target).BundleRoute(): target,
	})
	store := environment.New(f.engine.DB, f.engine.Config.StateDir)
	tx, err := f.engine.DB.DB().BeginTx(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := store.Configure(f.ctx, tx, "m_machine", 1, environment.Configuration{
		Env: map[string]string{"MIGRATION_BOOT": "synthetic-m13-boot-value"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var frozen rt.BootEnvironmentAttempt
	activations := 0
	f.target.proof = func(in rt.MigrationStepRequest) {
		if in.Step == rt.MigrationPreflightTarget {
			if in.BootEnvironment == nil {
				t.Fatal("missing frozen attempt")
			}
			frozen = *in.BootEnvironment
		}
		if (in.Step == rt.MigrationPrepareTarget || in.Step == rt.MigrationActivateTarget) &&
			(in.BootEnvironment == nil || *in.BootEnvironment != frozen) {
			t.Fatal("attempt diverged")
		}
		if in.Step == rt.MigrationActivateTarget {
			activations++
			switch activations {
			case 1:
				f.target.fail[in.Step] = &wc.Fault{Code: "E_OPERATION_IN_PROGRESS", Message: "awaiting boot"}
			case 2:
				f.target.fail[in.Step] = rt.ErrUnavailable
			}
		}
	}
	f.target.details = func(in rt.MigrationStepRequest) json.RawMessage {
		switch in.Step {
		case rt.MigrationPreflightTarget:
			return JSON(map[string]bool{"boot_environment_migration": true})
		case rt.MigrationActivateTarget:
			return JSON(map[string]rt.BootEnvironmentProof{"boot_environment": {Revision: frozen.Revision, Execution: m.Ticket.Target.Execution}})
		}
		return nil
	}
	recovery := f.runTo(t, registry.RecoveryRequired)
	held, err := f.engine.DB.GetMachineMigration(f.ctx, f.op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if held.Evidence.BootEnvironment == nil || held.Decision != "target" || target.delivered != 1 ||
		strings.Contains(string(JSON(held.Evidence)), "synthetic-m13-boot-value") {
		t.Fatalf("unexpected boot evidence, decision=%s deliveries=%d", held.Decision, target.delivered)
	}
	if err := f.action(t, recovery, "retry"); err != nil {
		t.Fatal(err)
	}
	final := f.runTo(t, registry.Succeeded)
	status, err := f.engine.DB.GetMigrationStatus(f.ctx, final.ID, "m_machine")
	if err != nil || status.BootEnvironment == nil || status.BootEnvironment.Revision != frozen.Revision ||
		status.BootEnvironment.Execution != m.Ticket.Target.Execution || target.delivered != 1 ||
		slices.Contains(*f.source.steps, rt.MigrationResumeSource) {
		t.Fatalf("unexpected boot result %+v error=%v deliveries=%d", status, err, target.delivered)
	}
	if _, err := sealed.New(f.engine.Config.StateDir).OpenBootEnvironment(held.Evidence.BootEnvironment.Material, time.Now()); err == nil {
		t.Fatal("completed boot retained sealed delivery")
	}
}

func TestMigrationTargetAvailableWhileSourceCleanupReplays(t *testing.T) {
	f := newMigrationFixture(t, rt.MigrationLive, "running")
	db := f.engine.DB
	var backupAttempts int
	f.source.fail[rt.MigrationFinalizeSource] = rt.ErrUnavailable
	f.source.proof = func(in rt.MigrationStepRequest) {
		if in.Step == rt.MigrationFinalizeSource {
			backupAttempts++
			if in.Ticket.ID != f.op.ID || in.Ticket.Digest() != f.source.ticket || in.Decision == nil {
				t.Fatalf("cleanup used a different migration decision: %+v", in)
			}
		}
	}
	source := f.source
	route := func(worker string) rt.BundleRoute {
		return rt.BundleRoute{WorkerID: worker, InstanceID: worker + "-route", LocalInstanceID: "local", BundleID: "bundle"}
	}
	resolver := rt.NewResolver(source, map[rt.BundleRoute]rt.Adapter{route(f.source.id): source, route(f.target.id): f.target})
	f.engine = New(db, resolver, config.Config{})
	available := f.runTo(t, rt.MigrationFinalizeTarget)
	published, err := db.GetMigrationStatus(f.ctx, available.ID, available.MachineID)
	if err != nil || !published.TargetAvailable || published.TargetAvailableMS == nil ||
		published.Milestones.CleanupPending != 0 {
		t.Fatalf("proved Guest did not become available before target cleanup: %+v %v", published, err)
	}
	if err := db.CheckMigrationAccess(f.ctx, available.MachineID); err != nil {
		t.Fatalf("proved Guest was denied access while target cleanup was pending: %v", err)
	}
	ready := f.runTo(t, registry.MigrationCleanupPending)
	var status registry.MigrationStatus
	if err := json.Unmarshal(ready.Result, &status); err != nil {
		t.Fatal(err)
	}
	milestones := status.Milestones
	if !status.TargetAvailable || status.TargetAvailableMS == nil || status.CleanupCompletedMS != nil || status.PauseMS == nil ||
		milestones.Activated == 0 || milestones.GuestReady < milestones.Activated ||
		milestones.NetworkReady < milestones.Activated || milestones.CleanupPending < milestones.GuestReady ||
		milestones.SourceFinalized != 0 || milestones.BackupReleased != 0 || milestones.Completed != 0 {
		t.Fatalf("premature or missing readiness milestone: %+v", status)
	}
	if err := db.CheckMigrationAccess(f.ctx, status.MachineID); err != nil {
		t.Fatalf("committed target denied gateway access: %v", err)
	}
	migration, err := db.GetMachineMigration(f.ctx, f.op.ID)
	if err != nil {
		t.Fatal(err)
	}
	retiredBinding := migrationBindingForTest(migration.Ticket.Source, status.MachineID)
	var unavailable *registry.ActiveOperationError
	if err := db.CheckMigrationBindingAccess(f.ctx, retiredBinding); !errors.As(err, &unavailable) {
		t.Fatalf("retired source admitted gateway access: %v", err)
	}
	if err := db.RegisterConnectionActivity(f.ctx, retiredBinding, "retired-conn", "owner", "{}", "session"); !errors.As(err, &unavailable) {
		t.Fatalf("retired source obtained connection authority: %v", err)
	}
	targetMachine, err := db.GetMachine(f.ctx, status.MachineID)
	if err != nil || targetMachine.CurrentBinding == nil || targetMachine.CurrentBinding.ID != migration.Ticket.Target.BindingID {
		t.Fatalf("read published target: %v", err)
	}
	if err := db.RegisterConnectionActivity(f.ctx, *targetMachine.CurrentBinding, "target-conn", "owner", "{}", "session"); err != nil {
		t.Fatalf("ready target could not obtain connection authority: %v", err)
	}
	if err := f.action(t, ready, "cancel"); !errors.Is(err, registry.ErrOperationState) {
		t.Fatalf("cancellation after CAS: %v", err)
	}

	if err := f.engine.driveMigrationStep(f.ctx, ready); err != nil {
		t.Fatal(err)
	}
	pending, err := db.GetMigrationStatus(f.ctx, ready.ID, status.MachineID)
	if err != nil || pending.Phase != registry.MigrationCleanupPending || !pending.TargetAvailable ||
		len(pending.CleanupError) == 0 || backupAttempts != 1 {
		t.Fatalf("failed cleanup changed target availability: %+v, %v", pending, err)
	}
	// Reopen the same registry and reconstruct the engine with no in-memory
	// lifecycle state, then let the persisted cleanup attempt settle.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = registry.Open(f.ctx, f.dbFile)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	f.engine = New(db, resolver, config.Config{})
	engineCtx, stop := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.engine.Run(engineCtx)
	}()
	defer func() { stop(); <-done }()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		changed, release := db.Watch(ready.ID)
		t.Cleanup(release)
		if mustMigrationOperation(t, db, ready.ID).State == registry.Succeeded {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("restarted scheduler did not finish source cleanup")
		case <-changed:
		}
	}
	stop()
	<-done
	settled, err := db.GetMigrationStatus(f.ctx, ready.ID, status.MachineID)
	if err != nil || settled.Phase != registry.MigrationCompleted || !settled.TargetAvailable || settled.CleanupCompletedMS == nil ||
		settled.PauseMS == nil || *settled.PauseMS != *status.PauseMS || settled.Milestones.SourceFinalized == 0 || settled.Milestones.BackupReleased < settled.Milestones.SourceFinalized ||
		settled.Milestones.Completed < settled.Milestones.BackupReleased || len(settled.CleanupError) != 0 || backupAttempts != 2 {
		t.Fatalf("cleanup replay changed readiness or pause: %+v, %v", settled, err)
	}
	var finalizers int
	for _, step := range *f.source.steps {
		if step == rt.MigrationFinalizeSource {
			finalizers++
		}
		if step == rt.MigrationResumeSource {
			t.Fatal("source resumed after committed activation")
		}
	}
	retired, err := db.GetBinding(f.ctx, migration.Ticket.Source.BindingID)
	if err != nil || retired.Status != "retired" || finalizers != 2 {
		t.Fatalf("retired source or finalizer replay mismatch: %s calls=%d err=%v", retired.Status, finalizers, err)
	}
}

func migrationBindingForTest(endpoint rt.MigrationEndpoint, machine string) registry.Binding {
	binding := migrationBinding(endpoint)
	binding.MachineID = machine
	return binding
}

func mustMigrationOperation(t *testing.T, db *registry.Store, id string) registry.Operation {
	t.Helper()
	op, err := db.GetOperation(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return op
}

func TestLiveMigrationPreflightPreparationAbortsBeforeHold(t *testing.T) {
	f := newMigrationFixture(t, rt.MigrationLive, "running")
	f.target.fail[rt.MigrationPreflightTarget] = &wc.Fault{Code: "E_RESOURCE_LIMIT"}
	f.target.proof = func(in rt.MigrationStepRequest) {
		if in.Step != rt.MigrationPreflightTarget {
			return
		}
		journal, err := f.engine.DB.GetMachineMigration(f.ctx, f.op.ID)
		if err != nil || !journal.Evidence.TargetMayExist || journal.Evidence.SourceMayBeHeld {
			t.Fatalf("target preparation was not durably registered before the call: %+v, %v", journal.Evidence, err)
		}
	}
	failed := f.runTo(t, registry.Failed)
	if failed.Stage != registry.MigrationAborted || !slices.Contains(*f.source.steps, rt.MigrationAbortTarget) ||
		slices.Contains(*f.source.steps, rt.MigrationHoldSource) || slices.Contains(*f.source.steps, rt.MigrationResumeSource) {
		t.Fatalf("unexpected source or target effects: %s %v", failed.Stage, *f.source.steps)
	}
}

func TestLiveMigrationAbortsWhenSourceCannotReserveItsCapture(t *testing.T) {
	f := newMigrationFixture(t, rt.MigrationLive, "running")
	f.source.fail[rt.MigrationHoldSource] = &wc.Fault{Code: "E_RESOURCE_LIMIT"}
	failed := f.runTo(t, registry.Failed)
	steps := *f.source.steps
	if failed.Stage != registry.MigrationAborted ||
		!slices.Contains(steps, rt.MigrationAbortTarget) || !slices.Contains(steps, rt.MigrationResumeSource) ||
		slices.Contains(steps, rt.MigrationFenceSource) {
		t.Fatalf("capture admission failure did not return authority to the source: %s %v", failed.Stage, steps)
	}
}

func TestLiveMigrationRejectsCorruptTargetBeforeReturningSource(t *testing.T) {
	f := newMigrationFixture(t, rt.MigrationLive, "running")
	f.target.fail[rt.MigrationPrepareTarget] = &wc.Fault{Code: "E_STATEPOINT_CORRUPT"}
	f.source.proof = func(in rt.MigrationStepRequest) {
		if in.Step == rt.MigrationResumeSource && in.Abort == nil {
			t.Fatal("source resumed without the target tombstone")
		}
	}
	failed := f.runTo(t, registry.Failed)
	if failed.Stage != registry.MigrationAborted || !slices.Contains(*f.source.steps, rt.MigrationAbortTarget) ||
		!slices.Contains(*f.source.steps, rt.MigrationResumeSource) || slices.Contains(*f.source.steps, rt.MigrationFenceSource) {
		t.Fatalf("unexpected outcome %s with effects %v", failed.Stage, *f.source.steps)
	}
	m, err := f.engine.DB.GetMachine(f.ctx, "m_machine")
	if err != nil || m.WorkerID != f.source.id || m.BindingGeneration != 1 {
		t.Fatalf("corrupt image changed the source binding: %+v %v", m.CurrentBinding, err)
	}
}
