package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

type migrationFixture struct {
	engine         *Engine
	source, target *migrationTestWorker
	op             registry.Operation
	ctx            context.Context
}

type migrationTestWorker struct {
	createRuntime
	id     string
	steps  *[]string
	ticket string
	fail   map[string]error
	proof  func(rt.MigrationStepRequest)
}

func (w *migrationTestWorker) LookupAttachment(context.Context, wc.Execution) (wc.NetworkAttachment, error) {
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
	if in.Step == rt.MigrationHoldSource || in.Step == rt.MigrationPrepareTarget {
		receipt.ManifestDigest = "manifest"
		if in.Ticket.Mode == rt.MigrationLive {
			receipt.CaptureID = "live-capture"
		}
	}
	return receipt, nil
}

func newMigrationFixture(t *testing.T, mode, power string) migrationFixture {
	t.Helper()
	ctx := context.Background()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "migration.db"))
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
	return migrationFixture{engine: engine, source: src, target: dst, op: op, ctx: ctx}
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
		if err := f.engine.drive(f.ctx, op); err != nil {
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
