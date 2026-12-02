package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

type guestSelfDeleteWorker struct {
	nativePowerRuntime
	workerclient.LifecycleControl
	failStopQuery bool
	retireCalls   int
	retired       rt.OperationReceipt
}

func (*guestSelfDeleteWorker) Admit(string) error { return nil }

func (*guestSelfDeleteWorker) SystemBoot(context.Context) (rt.Capability, error) {
	return rt.Capability{}, rt.ErrUnsupported
}

func (*guestSelfDeleteWorker) SubmitLaunch(context.Context, rt.LaunchSubmission) (rt.OperationReceipt, error) {
	return rt.OperationReceipt{}, rt.ErrUnsupported
}

func (w *guestSelfDeleteWorker) QueryOperation(ctx context.Context, id string) (rt.OperationReceipt, error) {
	if w.failStopQuery {
		return rt.OperationReceipt{}, rt.ErrUnavailable
	}
	if id == w.retired.OperationID {
		return w.retired, nil
	}
	receipt, err := w.nativePowerRuntime.QueryOperation(ctx, id)
	if errors.Is(err, rt.ErrNotFound) {
		return rt.OperationReceipt{}, &rt.Error{Code: "NOT_FOUND", NativeCode: "E_NOT_FOUND"}
	}
	return receipt, err
}

func (w *guestSelfDeleteWorker) Lifecycle(_ context.Context, method, id string, scope workerclient.Execution, body, _ any) error {
	if method != retireInstanceMethod || scope.InstanceID != w.execution.InstanceID ||
		scope.Epoch != w.execution.ExecutionEpoch || scope.IncarnationID != "" || w.disposition != "EXITED" {
		return errors.New("retirement did not match the stopped Guest incarnation")
	}
	digest, err := workerclient.LifecycleDigest(method, id, scope, body)
	if err != nil {
		return err
	}
	w.retireCalls++
	w.retired = rt.OperationReceipt{
		OperationID: id, RequestDigest: digest, Kind: "retire_instance", RouteID: "deep",
		BundleDigest: w.route.BundleID, InstanceID: scope.InstanceID, ExpectedExecutionEpoch: scope.Epoch,
		Phase: "COMPLETED", Decision: "NONE",
	}
	// The Worker committed the receipt before its reply was lost.
	return rt.ErrUnavailable
}

func TestGuestSelfDeleteReconcilesExactOperationAcrossRestart(t *testing.T) {
	for _, scenario := range []string{"revoked before native submission", "revoked after lost stop reply"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "platform.db")
			db, err := registry.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			service := auth.New(db)
			owner, err := service.Bootstrap(ctx, "owner", "test-password")
			if err != nil {
				t.Fatal(err)
			}
			ctl, err := db.Control(ctx)
			if err != nil {
				t.Fatal(err)
			}
			route := rt.BundleRoute{InstanceID: "serve", BundleID: "bundle"}
			execution := rt.ExecutionRef{InstanceID: "object", IncarnationID: "guest", ExecutionEpoch: 7}
			worker := &guestSelfDeleteWorker{nativePowerRuntime: nativePowerRuntime{
				route: route, execution: execution, disposition: "RUNNING", stopBarrier: true,
			}}
			resolver := rt.NewResolver(&createRuntime{}, map[rt.BundleRoute]rt.Adapter{route: worker})
			engine := New(db, resolver, config.Defaults())
			if err := db.RegisterRuntime(ctx, route, "/run/self-delete-test", []byte(`{}`)); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTemplate(ctx, registry.Template{ID: "t_system", Name: "system", Version: 1, ImageDigest: "image"}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.DB().ExecContext(ctx, `
				INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
				VALUES ('m_source','m_source','t_system',1,1,'running','{"boot_mode":"system"}','{}',0);
				INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,runtime_bundle_id)
				VALUES ('source-binding','m_source',1,'m_source','current','source-ns','digest','serve','bundle');
				UPDATE machines SET current_binding_id='source-binding' WHERE id='m_source';
				INSERT INTO tasks(id,machine_id,binding_generation,task_namespace,guest_task_id,start_token,spec_hash,spec_json,state,observed_at,result_json)
				VALUES ('caller','m_source',1,'source-ns','caller','key','digest','{}','running',1,'{"state":"running"}')`); err != nil {
				t.Fatal(err)
			}
			binding, err := db.GetBinding(ctx, "source-binding")
			if err != nil || !engine.observeNativePower(ctx, binding, worker) {
				t.Fatal("could not confirm native stop capability", err)
			}
			peer := auth.AttestedGuestContext{MachineID: "m_source", BindingID: binding.ID, Generation: binding.Generation,
				WorkerID: route.Owner(), RuntimeInstanceID: route.InstanceID, RuntimeBundleID: route.BundleID, RuntimeObjectID: execution.InstanceID,
				IncarnationID: execution.IncarnationID, ExecutionEpoch: execution.ExecutionEpoch}
			grant, err := service.CreateGuestGrant(ctx, owner, auth.GuestGrantSpec{
				SourceMachineID: peer.MachineID, Automatic: true, Action: auth.GuestDelete, Scope: auth.GuestScopeSelf,
				MaximumUses: 1, ExpiresAt: time.Now().Add(time.Hour),
			})
			if err != nil {
				t.Fatal(err)
			}
			credential, err := service.IssueAutomaticGuestCredential(ctx, peer, auth.GuestCredentialRequest{Action: auth.GuestDelete, Target: peer.MachineID})
			if err != nil {
				t.Fatal(err)
			}
			caller, err := service.AuthenticateGuest(ctx, peer, credential.Token, auth.GuestDelete, peer.MachineID)
			if err != nil {
				t.Fatal(err)
			}
			request := GuestSelfDeleteRequest{BindingID: peer.BindingID, BindingGeneration: peer.Generation, Execution: execution}
			const key = "original-self-delete"
			accepted, _, err := db.Accept(ctx, registry.AcceptRequest{
				Kind: "delete", MachineID: peer.MachineID, PrincipalID: caller.ID, Epoch: ctl.ControlEpoch, Key: key, Scope: "POST " + registry.GuestSelfDeletePath,
				ExpectedGeneration: peer.Generation, ExpectedPowerState: registry.PowerRunning, AdmitRuntime: engine.AdmitRuntime,
				AdmitNative: func(b registry.Binding, _ string) error { return engine.AdmitGuestSelfDelete(b) },
				Request:     JSON(map[string]GuestSelfDeleteRequest{"guest_self_delete": request}),
				AdmitGuest: func(ctx context.Context, tx *sql.Tx, op registry.Operation, replay bool) error {
					return service.AuthorizeGuestOperation(ctx, tx, peer, credential.Token, caller, op, replay, 0)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			restart := func() {
				t.Helper()
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				reopened, err := registry.Open(ctx, path)
				if err != nil {
					t.Fatal(err)
				}
				db = reopened
				engine = New(db, resolver, config.Defaults())
			}
			load := func() registry.Operation {
				t.Helper()
				op, err := db.GuestSelfDeleteOperation(ctx, peer.MachineID, ctl.ControlEpoch, key)
				if err != nil || op.ID != accepted.ID {
					t.Fatal("could not recover the original operation", op, err)
				}
				return op
			}

			beforeSubmission := scenario == "revoked before native submission"
			worker.failStopQuery = beforeSubmission
			err = engine.drive(ctx, accepted)
			if beforeSubmission && !errors.Is(err, rt.ErrUnavailable) || !beforeSubmission && err != nil {
				t.Fatal(err)
			}
			original := load()
			if beforeSubmission && (original.Stage != "guest_self_stop" || worker.submissions != 0) ||
				!beforeSubmission && (original.Effect != registry.EffectUnknown || worker.submissions != 1 || worker.receipt.OperationID != original.ID+"-stop") {
				t.Fatal(original, worker.submissions, worker.receipt)
			}
			if err := service.RevokeGuestGrant(ctx, owner, grant, 1); err != nil {
				t.Fatal(err)
			}
			restart()
			worker.failStopQuery = false
			if err := engine.drive(ctx, load()); err != nil {
				t.Fatal(err)
			}
			stopped := load()
			if beforeSubmission {
				if stopped.State != registry.Failed || stopped.Effect != registry.EffectNone ||
					worker.submissions != 0 || worker.retireCalls != 0 || worker.disposition != "RUNNING" {
					t.Fatal(stopped, worker.submissions, worker.retireCalls, worker.disposition)
				}
				return
			}
			if stopped.Stage != "guest_self_stopped" || stopped.State != registry.Observing || stopped.Effect != registry.EffectPartial ||
				stopped.SourceDisposition != registry.SourceExited || worker.submissions != 1 || worker.retireCalls != 0 {
				t.Fatal(stopped, worker.submissions, worker.retireCalls)
			}
			active, err := db.ActiveOperation(ctx, peer.MachineID)
			if err != nil || active.ID != accepted.ID {
				t.Fatal("self-delete released its lock before retirement", active, err)
			}
			var taskState string
			if err := db.ReadDB().QueryRowContext(ctx, "SELECT state FROM tasks WHERE id='caller'").Scan(&taskState); err != nil || taskState != "interrupted" {
				t.Fatal(taskState, err)
			}
			// A restart after the stop checkpoint has no live Guest, grant, or
			// HTTP request to consult. It retires only the original Worker slot.
			restart()
			if err := engine.drive(ctx, load()); err != nil {
				t.Fatal(err)
			}
			retiring := load()
			if retiring.Stage != "worker_retirement" || retiring.Effect != registry.EffectUnknown ||
				worker.retireCalls != 1 || worker.retired.OperationID != accepted.ID {
				t.Fatal(retiring, worker.retireCalls, worker.retired)
			}
			restart()
			if err := engine.drive(ctx, load()); err != nil {
				t.Fatal(err)
			}
			completed := load()
			machine, err := db.GetMachine(ctx, peer.MachineID)
			if err != nil || machine.DeletedAt == nil || machine.CurrentBinding != nil || completed.State != registry.Succeeded ||
				completed.Effect != registry.EffectApplied || worker.submissions != 1 || worker.retireCalls != 1 {
				t.Fatal(machine, completed, worker.submissions, worker.retireCalls, err)
			}
		})
	}
}

func TestStopAndDeleteForkedSystemAfterRestart(t *testing.T) {
	ctx := t.Context()
	e, source, request := nativeForkFixture(t, ctx)
	db := e.DB
	source.stopBarrier = true
	if _, err := db.DB().ExecContext(ctx, `UPDATE machines SET spec_json='{"boot_mode":"system"}' WHERE id='source'`); err != nil {
		t.Fatal(err)
	}
	op, _, err := db.Accept(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	drive := func(engine *Engine, op registry.Operation) registry.Operation {
		t.Helper()
		if err := engine.drive(ctx, op); err != nil && !errors.Is(err, rt.ErrUnavailable) {
			t.Fatal(err)
		}
		op, err := db.GetOperation(ctx, op.ID)
		if err != nil {
			t.Fatal(err)
		}
		return op
	}
	for i := 0; i < 3; i++ {
		op = drive(e, op)
	}
	id := op.Children[0].MachineID
	m, err := db.GetMachine(ctx, id)
	if err != nil || m.CurrentBinding == nil {
		t.Fatal(m, err)
	}
	b := m.CurrentBinding
	var health struct {
		Barrier bool `json:"native_stop_barrier"`
	}
	if err := json.Unmarshal(b.Health, &health); err != nil || !health.Barrier {
		t.Fatalf("published child lost its stop barrier: %s", b.Health)
	}
	if _, err := db.DB().ExecContext(ctx, `UPDATE runtime_bindings SET observed_at=1,capability_profile_id=NULL,
 health_json=json_remove(health_json,'$.native_stop_barrier') WHERE id=?`, b.ID); err != nil {
		t.Fatal(err)
	}
	worker := &guestSelfDeleteWorker{nativePowerRuntime: nativePowerRuntime{route: source.route, execution: b.ExecutionRef(), disposition: "RUNNING", stopBarrier: true, standbyBlocker: "standby unavailable"}}
	e = New(db, rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{source.route: worker}), e.Config)
	for _, kind := range []string{"stop", "delete"} {
		m, err = db.GetMachine(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		admit := e.AdmitNativePower
		if kind == "delete" {
			admit = e.AdmitNativeDelete
		}
		action, _, err := db.Accept(ctx, registry.AcceptRequest{Kind: kind, PrincipalID: request.PrincipalID, Epoch: request.Epoch, Key: kind,
			Scope: "POST /v1/machines/" + id + "/" + kind, MachineID: id, ExpectedRevision: m.Revision, ExpectedGeneration: m.BindingGeneration, AdmitRuntime: e.AdmitRuntime, AdmitNative: admit})
		if err != nil {
			t.Fatal(kind, err)
		}
		for i := 0; i < 4 && !action.Terminal(); i++ {
			action = drive(e, action)
		}
		if action.State != registry.Succeeded {
			t.Fatalf("%s: %s %s %s", kind, action.State, action.Stage, action.Error)
		}
	}
	m, err = db.GetMachine(ctx, id)
	if err != nil || m.DeletedAt == nil || worker.submissions != 1 || worker.retireCalls != 1 {
		t.Fatal(m, worker.submissions, worker.retireCalls, err)
	}
}
