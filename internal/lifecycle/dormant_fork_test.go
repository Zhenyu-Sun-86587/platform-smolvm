package lifecycle

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type dormantForkWorker struct {
	rt.Adapter
	rt.NativeForkControl
	memoryFailure string
	backup        []rt.DiskBackupRequest
	restore       rt.StatePointSubmission
	launch        rt.LaunchSubmission
}

func (*dormantForkWorker) DiscoverLaunchBinding(_ context.Context, name string) (rt.LaunchBinding, error) {
	if name == "original-runtime" {
		return rt.LaunchBinding{InstanceID: "source-slot", ExecutionEpoch: 4}, nil
	}
	return rt.LaunchBinding{InstanceID: "child-slot"}, nil
}

func (*dormantForkWorker) QueryOperation(context.Context, string) (rt.OperationReceipt, error) {
	return rt.OperationReceipt{}, &rt.Error{Code: "NOT_FOUND", NativeCode: "E_NOT_FOUND"}
}

func (*dormantForkWorker) NativeInventory(_ context.Context, ref rt.ExecutionRef) (rt.NativeInventory, error) {
	var inventory rt.NativeInventory
	inventory.Execution.ExecutionRef, inventory.Execution.BundleDigest = ref, "fork-bundle"
	inventory.Execution.Phase, inventory.Execution.HostBootID = "registered", "host-boot"
	inventory.Execution.PID, inventory.Execution.PIDStartTime, inventory.Inventory.SourceDisposition = 120, 100, "RUNNING"
	if err := json.Unmarshal([]byte(`[{"virtio_type":2,"block":{"capacity_bytes":100,"managed_attachment":{"device_id":"root","role":"root","volume_id":"child-root","writable_head_id":"child-writer","execution_epoch":1}}}]`), &inventory.Inventory.Devices); err != nil {
		return inventory, err
	}
	return inventory, nil
}

func (*dormantForkWorker) SystemBoot(context.Context) (rt.Capability, error) {
	return rt.Capability{Supported: true}, nil
}

func (*dormantForkWorker) StatePointCapability(context.Context, string) (rt.Capability, error) {
	return rt.Capability{Supported: true}, nil
}

func (w *dormantForkWorker) DiskBackup(_ context.Context, request rt.DiskBackupRequest) (rt.DiskBackupReceipt, error) {
	w.backup = append(w.backup, request)
	receipt := rt.DiskBackupReceipt{Phase: "deleted", AttemptID: request.AttemptID, BackupID: request.BackupID}
	if request.Action == rt.DiskBackupCapture {
		receipt.Phase = "ready"
		receipt.Disks = []rt.DiskBackupDisk{{DeviceID: "root", Role: "root", VolumeID: "source-root", GenerationID: "immutable-root", CapacityBytes: 100}}
	}
	return receipt, nil
}

func (w *dormantForkWorker) SubmitStatePoint(_ context.Context, request rt.StatePointSubmission) (rt.OperationReceipt, error) {
	w.restore = request
	receipt := dormantWorkerReceipt(request.OperationID, "restore_target", request.RequestDigest)
	receipt.StatePoint = &rt.StatePointProgress{CaptureID: request.Parameters.CaptureID, Stage: "released", ActivationDecision: "commit",
		RepresentationID: "point", ManifestDigest: "sha256:" + strings.Repeat("a", 64)}
	if w.memoryFailure != "" {
		receipt.Phase, receipt.Decision, receipt.Execution = "ABORTED", "ABORT", nil
		receipt.StatePoint.Stage = "aborted"
		receipt.StatePoint.ActivationDecision = ""
		if w.memoryFailure != "missing" {
			receipt.StatePoint.ActivationDecision = w.memoryFailure
			receipt.StatePoint.ErrorCode, receipt.StatePoint.Error = "E_STATEPOINT_CORRUPT", "saved memory could not be read"
		}
	}
	return receipt, nil
}

func (w *dormantForkWorker) SubmitLaunch(_ context.Context, request rt.LaunchSubmission) (rt.OperationReceipt, error) {
	w.launch = request
	return dormantWorkerReceipt(request.OperationID, rt.Launch, request.RequestDigest), nil
}

func dormantWorkerReceipt(operation, kind, digest string) rt.OperationReceipt {
	return rt.OperationReceipt{OperationID: operation, Kind: kind, RequestDigest: digest, RouteID: "deep", BundleDigest: "fork-bundle",
		Phase: "COMPLETED", Decision: "NONE", InstanceID: "child-slot",
		Execution: &rt.ExecutionRef{InstanceID: "child-slot", IncarnationID: "child-execution", ExecutionEpoch: 1}}
}

func TestDormantForkKeepsSourceFencedAndChoosesSavedMemoryOrDisks(t *testing.T) {
	for _, tc := range []struct {
		name           string
		stopped        bool
		isolatedSource bool
		isolatedTarget bool
		memoryFailure  string
	}{
		{name: "stopped", stopped: true},
		{name: "hibernated"},
		{name: "stopped_inherits_isolation", stopped: true, isolatedSource: true},
		{name: "hibernated_inherits_isolation", isolatedSource: true},
		{name: "explicit_isolation", isolatedTarget: true},
		{name: "stopped_explicit_isolation", stopped: true, isolatedTarget: true},
		{name: "unreadable_memory", memoryFailure: "none"},
		{name: "fenced_activation", memoryFailure: "commit"},
		{name: "missing_worker_error", memoryFailure: "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			engine, owner, epoch := runtimeTestEngine(t, ctx, &createRuntime{})
			engine.Config.StateDir = t.TempDir()
			engine.Config.Storage.MinBytes, engine.Config.Storage.MinPercent = 0, 0
			worker := &dormantForkWorker{memoryFailure: tc.memoryFailure}
			route := rt.BundleRoute{InstanceID: "fork-serve", BundleID: "fork-bundle"}
			engine.runtimes = rt.NewResolver(engine.OfficialRuntime(), map[rt.BundleRoute]rt.Adapter{route: worker})
			if err := engine.DB.RegisterRuntime(ctx, route, "fork.sock", json.RawMessage(`{}`)); err != nil {
				t.Fatal(err)
			}
			if err := engine.DB.EnsureTemplate(ctx, registry.Template{ID: "system", Name: "System", Version: 1, ImageDigest: "sha256:" + strings.Repeat("a", 64),
				Spec: json.RawMessage(`{"boot_mode":"system","root_generation_id":"template-root"}`)}); err != nil {
				t.Fatal(err)
			}
			power := registry.PowerHibernated
			if tc.stopped {
				power = registry.PowerStopped
			}
			if _, err := engine.DB.DB().ExecContext(ctx, `INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
				VALUES ('original','original','system',1,1,?,'{"name":"original","template_id":"system","boot_mode":"system","resources":{"cpu_count":1,"memory_mib":512}}','{}',0)`, power); err != nil {
				t.Fatal(err)
			}
			if _, err := engine.DB.DB().ExecContext(ctx, `INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,
				runtime_instance_id,runtime_bundle_id,runtime_instance_object_id,execution_epoch,incarnation_id,power_state,observed_state,last_capture_id)
				VALUES ('source-binding','original',1,'original-runtime','current','ns','digest','fork-serve','fork-bundle','source-slot',4,'previous-execution',?,?,'saved-point')`, power, power); err != nil {
				t.Fatal(err)
			}
			if _, err := engine.DB.DB().ExecContext(ctx, `UPDATE machines SET current_binding_id='source-binding' WHERE id='original'`); err != nil {
				t.Fatal(err)
			}
			organization := ownLifecycleFixtureMachine(t, ctx, engine.DB, owner, "original")
			request := `{"child_name":"child","expected_generation":1}`
			if tc.isolatedTarget {
				request = `{"child_name":"child","expected_generation":1,"isolated":true}`
			}
			if tc.isolatedSource {
				tx, err := engine.DB.DB().BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				spec := json.RawMessage(`{"spec":{"version":1,"isolated":true,"networks":["fixture-net"]}}`)
				if err := registry.SeedMachineSpec(ctx, tx, "original", "", "original", "create", spec, nil, time.Now(), owner, ""); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			if tc.memoryFailure == "" {
				seedDormantForkAutomation(t, engine, owner)
			}
			op, _, err := engine.DB.Accept(ctx, registry.AcceptRequest{Kind: "fork", OrganizationID: organization, MachineID: "original", Name: "child",
				ExpectedGeneration: 1, ExpectedRevision: 1, PrincipalID: owner, Epoch: epoch, Scope: "POST /v1/machines/original/forks", Key: tc.name,
				Request: json.RawMessage(request),
				AdmitNative: func(binding registry.Binding, kind string) error {
					return engine.AdmitNativeForkMemory(binding, kind, "")
				},
				AdmitRuntime: engine.AdmitRuntime})
			if err != nil {
				t.Fatal(err)
			}
			if err := engine.drive(ctx, op); err != nil {
				t.Fatal(err)
			}
			finished, err := engine.DB.GetOperation(ctx, op.ID)
			if err != nil {
				t.Fatal(err)
			}
			source, err := engine.DB.GetMachine(ctx, "original")
			if err != nil || source.CurrentBinding.PowerState != power || source.CurrentBinding.ExecutionEpoch != 4 {
				t.Fatalf("source did not stay %s: %+v %v", power, source.CurrentBinding, err)
			}
			if worker.memoryFailure != "" {
				wantEffect := registry.EffectNone
				if worker.memoryFailure == "commit" {
					wantEffect = registry.EffectUnknown
				}
				if finished.State != registry.Failed || finished.Effect != wantEffect || finished.Children[0].State != "quarantined" ||
					len(worker.backup) != 0 || worker.launch.OperationID != "" || !strings.Contains(string(finished.Error), "MEMORY_FORK_UNAVAILABLE") {
					t.Fatalf("failed memory fork fell back or hid its error: %+v", finished)
				}
				var detail map[string]string
				if err := json.Unmarshal(finished.Error, &detail); err != nil {
					t.Fatal(err)
				}
				if worker.memoryFailure == "missing" {
					if detail["reason_code"] != "" || !strings.Contains(detail["message"], "before releasing the child") {
						t.Fatalf("missing Worker diagnostics produced %v", detail)
					}
				} else if detail["reason_code"] != "E_STATEPOINT_CORRUPT" || !strings.Contains(detail["message"], "saved memory could not be read") {
					t.Fatalf("Worker restore fault lost its code or detail: %v", detail)
				}
				return
			}
			if finished.State != registry.Succeeded || len(finished.Children) != 1 || finished.Children[0].State != "ready" || !finished.SourceLockReleased {
				t.Fatalf("the verified child did not publish: %s/%s %s", finished.State, finished.Stage, finished.Error)
			}
			childID := finished.Children[0].MachineID
			isolated := tc.isolatedSource || tc.isolatedTarget
			checkDormantForkAutomation(t, engine, finished, childID, owner, isolated)

			policy := worker.launch.Parameters.NetworkPolicy
			if power == registry.PowerHibernated {
				policy = worker.restore.Parameters.NetworkPolicy
			}
			projected, err := engine.DB.MachineNetworkPolicy(ctx, childID)
			if err != nil || projected.Isolated != isolated {
				t.Fatalf("published network policy = %+v %v", projected, err)
			}
			if isolated {
				if policy == nil || !policy.Isolated || policy.PolicyRevision != 2 || projected.Status != "applied" ||
					projected.AppliedRevision != policy.PolicyRevision ||
					(tc.isolatedTarget && len(policy.Networks) != 0) ||
					(tc.isolatedSource && (!slices.Equal(projected.Networks, []string{"fixture-net"}) ||
						!slices.Equal(policy.Networks, projected.RuntimePolicy().Networks))) {
					t.Fatalf("the first execution did not receive its network policy: %+v", policy)
				}
			}
			if power == registry.PowerHibernated {
				if worker.restore.Parameters.CaptureID != "saved-point" || worker.restore.Parameters.Mode != rt.RestoreCloneConflicts || len(worker.backup) != 0 {
					t.Fatalf("unexpected saved-memory fork: %+v", worker.restore)
				}
				return
			}
			if len(worker.backup) != 2 || worker.backup[0].Action != rt.DiskBackupCapture || worker.backup[1].Action != rt.DiskBackupDelete ||
				worker.backup[0].BackupID != worker.backup[1].BackupID || worker.launch.Parameters.Disks[0].GenerationID != "immutable-root" {
				t.Fatalf("unexpected cold fork: %+v %+v", worker.backup, worker.launch)
			}
			child, err := engine.DB.GetMachine(ctx, childID)
			if err != nil || !strings.Contains(string(child.Spec), "immutable-root") {
				t.Fatalf("cold boot configuration was not saved: %s %v", child.Spec, err)
			}
		})
	}
}

const dormantForkAutomationPath = "/workspace/report.run.ts"

func seedDormantForkAutomation(t *testing.T, engine *Engine, owner string) {
	t.Helper()
	ctx := t.Context()
	tx, err := engine.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	enabled, next := true, time.Now().UTC().Add(time.Hour)
	job := automation.JobRecord{
		Job: automation.Job{
			Definition: automation.Definition{Description: "Build a report", Schedule: "0 * * * *", Enabled: &enabled, NextScheduledAt: &next},
			ID:         automation.JobID("original", dormantForkAutomationPath), MachineID: "original", EntryPath: dormantForkAutomationPath,
			State: "background", Generation: 5, TaskID: "source-task", SourceDeviceID: "source-device", SourceBinding: "source-binding",
			Bindings: []automation.Dependency{{Toolkit: "github", ConnectionID: "source-connection", AuthorizationURL: "https://example.test/authorize"}},
		},
		PrincipalID: owner, RunID: "source-run", CredentialID: "source-credential", GuestGrantID: "source-guest-grant",
	}
	if err := automation.SaveJob(ctx, tx, job); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func checkDormantForkAutomation(t *testing.T, engine *Engine, op registry.Operation, childID, owner string, isolated bool) {
	t.Helper()
	ctx, db := t.Context(), engine.DB.ReadDB()
	source, err := automation.GetJob(ctx, db, automation.JobID("original", dormantForkAutomationPath))
	if err != nil || source.State != "background" || source.Enabled == nil || !*source.Enabled || source.CredentialID != "source-credential" {
		t.Fatalf("source Job changed: %+v %v", source, err)
	}
	var result struct {
		Count int `json:"paused_automations"`
	}
	if err := json.Unmarshal(op.Result, &result); err != nil {
		t.Fatal(err)
	}
	var jobs, runs int
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM automation_jobs WHERE machine_id=?),
		(SELECT COUNT(*) FROM automation_runs WHERE machine_id=?)`, childID, childID).Scan(&jobs, &runs); err != nil {
		t.Fatal(err)
	}
	if isolated {
		if result.Count != 0 || jobs != 0 || runs != 0 {
			t.Fatalf("isolated child inherited Jobs: result %s, jobs %d, runs %d", op.Result, jobs, runs)
		}
		return
	}
	if result.Count != 1 || jobs != 1 || runs != 0 {
		t.Fatalf("child did not receive just one definition: result %s, jobs %d, runs %d", op.Result, jobs, runs)
	}
	child, err := automation.GetJob(ctx, db, automation.JobID(childID, dormantForkAutomationPath))
	if err != nil {
		t.Fatal(err)
	}
	if child.State != "paused" || child.Generation != 1 || child.PrincipalID != owner || child.Enabled == nil || *child.Enabled ||
		child.Schedule != source.Schedule || child.Description != source.Description || child.NextWake() != nil ||
		child.RunID != "" || child.TaskID != "" || child.SourceDeviceID != "" || child.SourceBinding != "unbound" ||
		child.CredentialID != "" || child.GuestGrantID != "" || len(child.Bindings) != 1 || child.Bindings[0].Toolkit != "github" ||
		child.Bindings[0].ConnectionID != "" || child.Bindings[0].AuthorizationURL != "" {
		t.Fatalf("child Job was not a paused definition with independent authority: %+v", child)
	}
}
