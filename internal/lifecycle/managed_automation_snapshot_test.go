package lifecycle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
	"sandbox-platform/internal/tasks"
)

const snapshotManifestDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type managedSnapshotRuntime struct {
	*forkRuntime
	rt.NativeGuestControl
	receipts                         map[string]rt.OperationReceipt
	sourceBarrier, copiedBarrier     *tasks.Capture
	losePrepare, loseThaw, loseAdopt bool
	refuseSubmit, keepSourceHeld     bool
	adopted                          bool
	frozen                           []tasks.FrozenTask
}

func (w *managedSnapshotRuntime) QueryOperation(_ context.Context, id string) (rt.OperationReceipt, error) {
	if receipt, ok := w.receipts[id]; ok {
		return receipt, nil
	}
	return rt.OperationReceipt{}, &rt.Error{Code: "NOT_FOUND", NativeCode: "E_NOT_FOUND"}
}

func (w *managedSnapshotRuntime) StatePointCapability(context.Context, string) (rt.Capability, error) {
	return rt.Capability{Supported: true}, nil
}

func (w *managedSnapshotRuntime) DiscoverLaunchBinding(_ context.Context, name string) (rt.LaunchBinding, error) {
	return rt.LaunchBinding{InstanceID: name}, nil
}

func (w *managedSnapshotRuntime) SubmitStatePoint(_ context.Context, submission rt.StatePointSubmission) (rt.OperationReceipt, error) {
	w.submissions++
	receipt := rt.OperationReceipt{OperationID: submission.OperationID, Kind: submission.Kind, RequestDigest: submission.RequestDigest, RouteID: "deep",
		InstanceID: submission.Expected.InstanceID, ExpectedExecutionEpoch: submission.Expected.ExecutionEpoch, ExpectedIncarnationID: submission.Expected.IncarnationID,
		BundleDigest: w.route.BundleID, Phase: "NEW", Revision: 1}
	point := &rt.StatePointProgress{CaptureID: submission.Parameters.CaptureID, RepresentationID: "saved-representation", ManifestDigest: snapshotManifestDigest}
	receipt.StatePoint = point
	switch submission.Kind {
	case rt.VMSnapshot:
		if w.sourceBarrier == nil || !w.sourceBarrier.Ready || w.sourceBarrier.OperationID != submission.OperationID {
			return rt.OperationReceipt{}, errors.New("submission lacks the exact frozen Guest")
		}
		if w.refuseSubmit {
			return rt.OperationReceipt{}, &rt.Error{Code: "STATE_CONFLICT", NativeCode: "E_STATE_CONFLICT", Message: "synthetic refusal"}
		}
		w.copiedBarrier = w.sourceBarrier
		point.Stage, point.OriginalSourceDisposition = "checkpoint_export", "RUNNING"
		point.SourceReleased = !w.keepSourceHeld
	case rt.VMRestore:
		ref := rt.ExecutionRef{InstanceID: submission.Expected.InstanceID, IncarnationID: "child-vmm", ExecutionEpoch: 1}
		w.references[submission.Parameters.Name] = ref
		receipt.Kind, receipt.Phase, receipt.Execution = "restore_target", "COMPLETED", &ref
		point.Stage, point.ActivationDecision = "released", "commit"
	default:
		return rt.OperationReceipt{}, errors.New("unexpected StatePoint submission")
	}
	w.receipts[submission.OperationID] = receipt
	return rt.OperationReceipt{}, rt.ErrUncertain
}

func (w *managedSnapshotRuntime) CancelFork(_ context.Context, id string, request rt.ForkControl) (rt.OperationReceipt, error) {
	receipt := w.receipts[id]
	if receipt.RequestDigest != request.RequestDigest || receipt.Revision != request.ExpectedRevision ||
		request.Expected != w.references["source"] || receipt.StatePoint.SourceReleased {
		return rt.OperationReceipt{}, rt.ErrInvalid
	}
	w.cancels++
	receipt.Phase, receipt.Decision, receipt.Revision = "ABORTED", "ABORT", receipt.Revision+1
	receipt.StatePoint.Stage, receipt.StatePoint.SourceReleased = "aborted", true
	w.receipts[id] = receipt
	return rt.OperationReceipt{}, rt.ErrUncertain
}

func (w *managedSnapshotRuntime) GuestExec(_ context.Context, ref rt.ExecutionRef, exec rt.ExecRequest) (rt.ExecResult, error) {
	var request tasks.Request
	if err := json.Unmarshal([]byte(exec.Stdin), &request); err != nil || request.Binding == nil {
		return rt.ExecResult{}, errors.New("invalid Guest Task request")
	}
	out := tasks.Response{Binding: request.Binding}
	switch request.Method {
	case "hello":
		if ref != w.references["source"] {
			return rt.ExecResult{}, errors.New("source reference changed")
		}
		out.Hello = &tasks.Hello{Protocol: tasks.ProtocolVersion, Cgroup: true, Barrier: w.sourceBarrier}
	case "prepare_managed_snapshot":
		if ref != w.references["source"] {
			return rt.ExecResult{}, errors.New("preparing a different execution")
		}
		if w.sourceBarrier == nil {
			now := time.Now().UTC()
			w.sourceBarrier = &tasks.Capture{OperationID: request.OperationID, Source: *request.Binding, ReadyAt: &now, Ready: true,
				Purpose: tasks.ManagedSnapshotCapturePurpose, Policy: "automations", Frozen: w.frozen}
		}
		if w.losePrepare {
			w.losePrepare = false
			return rt.ExecResult{}, rt.ErrUnavailable
		}
		out.Capture = w.sourceBarrier
	case "finish_capture":
		if ref != w.references["source"] || w.sourceBarrier == nil || request.OperationID != w.sourceBarrier.OperationID {
			return rt.ExecResult{}, errors.New("unexpected source release")
		}
		w.sourceBarrier = nil
		if w.loseThaw {
			w.loseThaw = false
			return rt.ExecResult{}, rt.ErrUnavailable
		}
	case "complete_managed_snapshot":
		if ref.IncarnationID != "child-vmm" || w.sourceBarrier != nil || w.copiedBarrier == nil ||
			request.Source == nil || *request.Source != w.copiedBarrier.Source || request.CaptureOperationID != w.copiedBarrier.OperationID ||
			request.OperationID == request.CaptureOperationID || request.CaptureDigest != w.copiedBarrier.Digest() {
			return rt.ExecResult{}, errors.New("unexpected restored gate scope")
		}
		w.adopted = true
		if w.loseAdopt {
			w.loseAdopt = false
			return rt.ExecResult{}, rt.ErrUnavailable
		}
	default:
		return rt.ExecResult{}, fmt.Errorf("unexpected Guest Task command %q", request.Method)
	}
	return rt.ExecResult{Stdout: JSON(out)}, nil
}

func managedAutomationSnapshotFixture(t *testing.T) (*Engine, *managedSnapshotRuntime, registry.AcceptRequest) {
	t.Helper()
	ctx := t.Context()
	e, base, req := nativeForkFixture(t, ctx)
	w := &managedSnapshotRuntime{forkRuntime: base, receipts: make(map[string]rt.OperationReceipt)}
	e.runtimes = rt.NewResolver(e.OfficialRuntime(), map[rt.BundleRoute]rt.Adapter{base.route: w})
	if _, err := e.DB.DB().ExecContext(ctx, `UPDATE runtime_bundles SET manifest_json='{"contracts":{"state_reader_id":"reader"}}' WHERE id='managed';
		UPDATE machines SET spec_json='{"boot_mode":"system","resources":{"cpu_count":1,"memory_mib":512}}' WHERE id='source'`); err != nil {
		t.Fatal(err)
	}
	req.Kind, req.Scope, req.Key = rt.VMSnapshot, "POST /v1/machines/source/snapshots", "managed-snapshot"
	req.Request = JSON(map[string]any{"capture_mode": "vm", "managed_automations": true})
	req.ForkChildren, req.AdmitNative = nil, nil
	return e, w, req
}

func TestManagedAutomationSnapshotUsesFixedGateAndDefinitions(t *testing.T) {
	t.Run("default", func(t *testing.T) { testManagedAutomationSnapshot(t, false) })
	t.Run("isolated target", func(t *testing.T) { testManagedAutomationSnapshot(t, true) })
}

func testManagedAutomationSnapshot(t *testing.T, isolated bool) {
	ctx := t.Context()
	e, w, request := managedAutomationSnapshotFixture(t)
	w.losePrepare, w.loseThaw, w.loseAdopt = true, true, true
	request.Request = JSON(map[string]any{"capture_mode": "vm"})
	db := e.DB
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO operations(id,control_epoch,machine_id,binding_id,binding_generation,runtime_name,
		kind,state,stage,request_json,effect,created_at,updated_at,heavy,worker_id,runtime_instance_id,runtime_bundle_id)
		SELECT 'op_automation',?,'source',id,generation,runtime_name,'task_start','succeeded','done','{}','applied',0,0,0,worker_id,runtime_instance_id,runtime_bundle_id
		FROM runtime_bindings WHERE id='source-bind'`, request.Epoch); err != nil {
		t.Fatal(err)
	}
	var background automation.JobRecord
	for _, state := range []string{"running", "background", "retrying", "blocked", "paused", "failed", "exited"} {
		path := "/workspace/" + state + ".run.ts"
		job := automation.JobRecord{Job: automation.Job{ID: automation.JobID("source", path), Name: "original " + state, MachineID: "source", EntryPath: path,
			State: state, SourceHash: "source-hash", Generation: 4, Attempt: 1, SourceDeviceID: "source-device",
			Bindings:      []automation.Dependency{{Toolkit: "test", Alias: "test", ConnectionID: "source-connection", AuthorizationURL: "synthetic"}},
			Registrations: []automation.Registration{{ID: "registration", Kind: "trigger", ProviderID: "provider-source"}}},
			PrincipalID: request.PrincipalID, CredentialID: "source-auth-reference"}
		if state == "background" {
			job.RunID, job.TaskID = "arun_source", "task_source"
			background = job
			ref := w.references["source"]
			run := automation.RunRecord{Run: automation.Run{ID: job.RunID, MachineID: "source", TaskID: job.TaskID, OperationID: "op_automation", State: state},
				JobKey: job.ID, BindingID: "source-bind", BindingGeneration: 1, ExecutionEpoch: ref.ExecutionEpoch, IncarnationID: ref.IncarnationID, ProofHash: "synthetic"}
			if err := automation.SaveRun(ctx, tx, run); err != nil {
				t.Fatal(err)
			}
			w.frozen = []tasks.FrozenTask{{ID: job.TaskID, RunID: "task-run", ManagedPayload: &tasks.ManagedPayload{AutomationRunID: job.RunID}}}
		}
		if err := automation.SaveJob(ctx, tx, job); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO automation_display_names(job_id,name) VALUES(?, 'saved name')`, background.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	accepted, _, err := db.Accept(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	drive := func(id string, want error) registry.Operation {
		t.Helper()
		e = New(db, e.runtimes, e.Config)
		return driveManagedSnapshotTest(t, e, id, want)
	}
	drive(accepted.ID, rt.ErrUnavailable)
	if w.sourceBarrier == nil || w.submissions != 0 {
		t.Fatal("lost prepare must leave its durable barrier and send no native mutation")
	}
	drive(accepted.ID, rt.ErrUncertain)
	drive(accepted.ID, rt.ErrUnavailable)
	exporting := drive(accepted.ID, nil)
	if w.sourceBarrier != nil || exporting.State != registry.Observing || w.submissions != 1 {
		t.Fatal("released source should thaw while the same export settles", exporting, w.submissions)
	}
	receipt := w.receipts[accepted.ID]
	receipt.Phase, receipt.StatePoint.Phase, receipt.StatePoint.Stage = "COMPLETED", "durable", "complete"
	w.receipts[accepted.ID] = receipt
	saved := drive(accepted.ID, nil)
	replayed, repeated, err := db.Accept(ctx, request)
	if err != nil || !repeated || replayed.ID != saved.ID || saved.State != registry.Succeeded {
		t.Fatal("fixed snapshot save did not settle idempotently", saved, repeated, err)
	}
	id := "snap_" + strings.TrimPrefix(saved.ID, "op_")
	item, err := (&snapshots.Catalog{DB: db}).Get(ctx, id)
	if err != nil || !strings.Contains(string(item.Manifest), `"captured_automations":5`) ||
		strings.Contains(string(item.Manifest), "provider-source") {
		t.Fatal("incorrect managed version metadata", item, err)
	}
	if _, err := db.DB().ExecContext(ctx, `UPDATE automation_display_names SET name='new name' WHERE job_id=?;
		DELETE FROM automation_jobs WHERE id=?`, background.ID, background.ID); err != nil {
		t.Fatal(err)
	}
	rollback := request
	rollback.Kind, rollback.Scope, rollback.Key = rt.VMRollback, "POST /v1/machines/source/rollback", "managed-rollback"
	rollback.Request = JSON(map[string]string{"snapshot_id": id})
	rollbackOp, _, err := db.Accept(ctx, rollback)
	if err != nil {
		t.Fatal(err)
	}
	result := drive(rollbackOp.ID, nil)
	if result.State != registry.Failed || !strings.Contains(string(result.Error), "MANAGED_AUTOMATION_ROLLBACK_UNSUPPORTED") || w.submissions != 1 {
		t.Fatal("unsafe in-place rollback reached the Worker", result, w.submissions)
	}
	restore := registry.AcceptRequest{Kind: rt.VMRestore, OrganizationID: request.OrganizationID, Scope: "POST /v1/restores", Key: "managed-restore",
		PrincipalID: request.PrincipalID, Epoch: request.Epoch, Name: "restored-child", TemplateID: "t1", RuntimeInstanceID: w.route.InstanceID,
		AllocateBinding: true, Request: JSON(map[string]any{"snapshot_id": id, "isolated": isolated}), AdmitRuntime: request.AdmitRuntime}
	child, _, err := db.Accept(ctx, restore)
	if err != nil {
		t.Fatal(err)
	}
	drive(child.ID, nil)
	drive(child.ID, rt.ErrUnavailable)
	childJobID := automation.JobID(child.MachineID, background.EntryPath)
	if m, err := db.GetMachine(ctx, child.MachineID); err != nil || m.CurrentBinding != nil || !w.adopted {
		t.Fatal("lost adoption reply must leave the target unpublished", m, err)
	}
	if _, err := automation.GetJob(ctx, db.ReadDB(), childJobID); !errors.Is(err, registry.ErrNotFound) {
		t.Fatal("target Job appeared before binding publication", err)
	}
	child = drive(child.ID, nil)
	job, err := automation.GetJob(ctx, db.ReadDB(), childJobID)
	if isolated {
		if child.State != registry.Succeeded || !errors.Is(err, registry.ErrNotFound) || strings.Contains(string(child.Result), "paused_automations") {
			t.Fatalf("isolated restore projected automations: %s %+v %v", child.Result, job, err)
		}
		return
	}
	if err != nil || child.State != registry.Succeeded || !strings.Contains(string(child.Result), `"paused_automations":5`) ||
		job.State != "paused" || job.Generation != 1 || job.RunID != "" || job.TaskID != "" || job.CredentialID != "" ||
		job.Registrations[0].ProviderID != "" || job.Bindings[0].ConnectionID != "" || job.SourceDeviceID != background.SourceDeviceID {
		t.Fatalf("restored Job has unexpected state or resources: %s %+v %v", child.Result, job, err)
	}
	var display string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT name FROM automation_display_names WHERE job_id=?`, childJobID).Scan(&display); err != nil || display != "saved name" {
		t.Fatal("restore did not use the saved document name", display, err)
	}
}

func TestManagedAutomationSnapshotThawsOnCancellationAndRefusal(t *testing.T) {
	for _, test := range []struct {
		name, terminal           string
		prepared, cancel, native bool
	}{
		{name: "before dispatch", terminal: registry.Cancelled, prepared: true, cancel: true},
		{name: "native cancellation loses response", terminal: registry.Cancelled, cancel: true, native: true},
		{name: "native refusal", terminal: registry.Failed, native: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			e, w, req := managedAutomationSnapshotFixture(t)
			ctx := t.Context()
			w.losePrepare, w.loseThaw, w.refuseSubmit, w.keepSourceHeld = test.prepared, true, !test.cancel, true
			accepted, _, err := e.DB.Accept(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			first := error(rt.ErrUnavailable)
			if test.native && test.cancel {
				first = rt.ErrUncertain
			}
			before := driveManagedSnapshotTest(t, e, accepted.ID, first)
			if test.cancel {
				tx, err := e.DB.DB().BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if _, err := e.CancelManagedAutomationSnapshotTx(ctx, tx, accepted.ID, before.Version); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				if test.native {
					driveManagedSnapshotTest(t, e, accepted.ID, rt.ErrUncertain)
				}
				driveManagedSnapshotTest(t, e, accepted.ID, rt.ErrUnavailable)
			}
			e = New(e.DB, e.runtimes, e.Config)
			final := driveManagedSnapshotTest(t, e, accepted.ID, nil)
			var intent Intent
			err = json.Unmarshal(final.Dispatch, &intent)
			if err != nil || w.sourceBarrier != nil || !intent.SnapshotSourceThawed ||
				final.State != test.terminal || final.Effect != registry.EffectNone || test.native != (w.submissions == 1) {
				t.Fatal("source cleanup did not settle without publishing a snapshot", final, w.submissions, err)
			}
			_, err = (&snapshots.Catalog{DB: e.DB}).Get(ctx, "snap_"+strings.TrimPrefix(accepted.ID, "op_"))
			if !errors.Is(err, sql.ErrNoRows) {
				t.Fatal("cancelled or failed snapshot was published", err)
			}
		})
	}
}

func driveManagedSnapshotTest(t *testing.T, e *Engine, id string, want error) registry.Operation {
	t.Helper()
	ctx := t.Context()
	op, err := e.DB.GetOperation(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.drive(ctx, op); !errors.Is(err, want) {
		t.Fatalf("drive stage %s: got %v, want %v", op.Stage, err, want)
	}
	op, err = e.DB.GetOperation(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return op
}
