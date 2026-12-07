package platformapi

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/placement"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func TestDesktopStartDisplayUsesConsistentSandboxDesktopAccount(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "guest", "templates", "desktop", "start-display"))
	if err != nil {
		t.Fatalf("read start-display: %v", err)
	}
	script := string(raw)
	if strings.Contains(script, "pock-desktop") {
		t.Fatalf("start-display must not reference non-existent pock-desktop user")
	}
	if strings.Contains(script, "sandbox-desktop:sandbox") {
		t.Fatalf("start-display must not reference non-existent sandbox group")
	}
	if !strings.Contains(script, "chown sandbox-desktop:pock") || !strings.Contains(script, "--reuid=sandbox-desktop --regid=sandbox-desktop") {
		t.Fatalf("start-display missing expected sandbox-desktop:pock and setpriv identity:\n%s", script)
	}
}

func TestEnvironmentCreateOnlyRejectsExistingEntry(t *testing.T) {
	s, _, execSQL := testIngressServer(t)
	ctx := t.Context()
	execSQL("INSERT INTO organizations(id,name,created_at) VALUES('org_env','Env Org',1)")
	store := s.environmentStore()
	store.OrganizationID = "org_env"
	err := s.DB.Write(ctx, func(tx *sql.Tx) error {
		_, err := store.Change(ctx, tx, 1, environment.Change{
			Reference: environment.Reference{Kind: environment.Env, Scope: environment.Global, Name: "API_URL"},
			Action:    "set",
			Value:     "https://a.example",
		})
		return err
	})
	if err != nil {
		t.Fatalf("initial set failed: %v", err)
	}
	err = s.DB.Write(ctx, func(tx *sql.Tx) error {
		_, err := store.Change(ctx, tx, 2, environment.Change{
			Reference:  environment.Reference{Kind: environment.Env, Scope: environment.Global, Name: "API_URL"},
			Action:     "set",
			Value:      "https://b.example",
			CreateOnly: true,
		})
		return err
	})
	if !errors.Is(err, registry.ErrConflict) {
		t.Fatalf("create_only duplicate returned %v, want ErrConflict", err)
	}
}

func TestAutomationAuthExpiredAndReenableRefreshesCredential(t *testing.T) {
	s, mid, _ := testIngressServer(t)
	ctx := t.Context()
	control, err := s.DB.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := auth.New(s.DB).Bootstrap(ctx, "autoowner", "auto-pass-12345")
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	job := automation.JobRecord{
		Job: automation.Job{
			Definition: automation.Definition{
				Schedule: "*/5 * * * *",
				Enabled:  &enabled,
			},
			ID:         "job_auth_exp",
			MachineID:  mid,
			EntryPath:  automationManagedDir + "/nightly.run.ts",
			Generation: 1,
			State:      "ready",
		},
		PrincipalID:  owner.ID,
		CredentialID: "cred_old",
	}
	if err := s.DB.Write(ctx, func(tx *sql.Tx) error {
		return automation.SaveJob(ctx, tx, job)
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.markAutomationAuthExpired(ctx, job); err != nil {
		t.Fatalf("markAutomationAuthExpired failed: %v", err)
	}
	updated, err := automation.GetJob(ctx, s.DB.ReadDB(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.State != "auth_expired" || updated.Enabled == nil || *updated.Enabled || updated.Error == "" {
		t.Fatalf("expected auth_expired disabled job, got %+v", updated)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPatch, "/v1/automations/"+job.ID, strings.NewReader(`{"enabled":true}`))
	req.SetPathValue("job", job.ID)
	req.Header.Set("If-Control-Epoch", control.ControlEpoch)
	req.Header.Set("Idempotency-Key", "reenable-1")
	w := httptest.NewRecorder()
	if err := s.toggleAutomation(w, req, owner); err != nil {
		t.Fatalf("toggleAutomation re-enable failed: %v", err)
	}
	revived, err := automation.GetJob(ctx, s.DB.ReadDB(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if revived.State != "ready" || revived.CredentialID != owner.CredentialID || revived.Enabled == nil || !*revived.Enabled || revived.Error != "" {
		t.Fatalf("expected ready job with refreshed credential, got %+v", revived)
	}
}

func TestSystemNetworkPreservesModeWithoutNetworkIDOnRemoteWorker(t *testing.T) {
	s, _, _ := testIngressServer(t)
	net, err := s.systemNetwork(lifecycle.Create{Placement: &lifecycle.Placement{Mode: "auto"}}, settings{NetworkMode: rt.NativeNetwork}, false)
	if err != nil {
		t.Fatalf("systemNetwork returned error: %v", err)
	}
	if net == nil || net.Mode != rt.NativeNetwork || net.NetworkID != "" {
		t.Fatalf("systemNetwork = %+v, want Mode=%q with empty NetworkID", net, rt.NativeNetwork)
	}
	var emptyProfile placement.RuntimeProfile
	resolved, ok := emptyProfile.LaunchNetwork(net)
	if !ok || resolved != nil {
		t.Fatalf("LaunchNetwork on worker without default network = (%+v, %v), want (nil, true)", resolved, ok)
	}
}

func TestListOperationsRestoreIncludesRollbackAndDiskBackupRestore(t *testing.T) {
	s, mid, execSQL := testIngressServer(t)
	ctx := t.Context()
	control, err := s.DB.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	execSQL(`INSERT INTO operations(id,control_epoch,kind,machine_id,binding_generation,state,stage,effect,request_json,created_at,updated_at,heavy) VALUES
		('op_r1',?,'restore',?,1,'succeeded','done','applied','{}',1,1,0),
		('op_r2',?,'vm_restore',?,1,'succeeded','done','applied','{}',2,2,0),
		('op_r3',?,'vm_rollback',?,1,'succeeded','done','applied','{}',3,3,0),
		('op_r4',?,'machine_disk_backup',?,1,'succeeded','done','applied','{"action":"restore"}',4,4,0),
		('op_cap',?,'machine_disk_backup',?,1,'succeeded','done','applied','{"action":"capture"}',5,5,0)`,
		control.ControlEpoch, mid, control.ControlEpoch, mid, control.ControlEpoch, mid, control.ControlEpoch, mid, control.ControlEpoch, mid)
	ops, err := s.DB.ListOperations(ctx, "restore", func(registry.Operation) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, op := range ops {
		ids[op.ID] = true
	}
	for _, want := range []string{"op_r1", "op_r2", "op_r3", "op_r4"} {
		if !ids[want] {
			t.Fatalf("restore list missing %s: %+v", want, ids)
		}
	}
	if ids["op_cap"] {
		t.Fatalf("restore list unexpectedly included capture op_cap")
	}
}

func TestDormantForkRequiresStartedExecutionEpoch(t *testing.T) {
	s, _, _ := testIngressServer(t)
	ctx := t.Context()
	if err := s.DB.EnsureTemplate(ctx, registry.Template{
		ID: "tpl_sys_dormant", Name: "sys", Version: 1,
		ImageDigest: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		Spec:        json.RawMessage(`{"boot_mode":"system","root_generation_id":"gen_root_1"}`),
	}); err != nil {
		t.Fatal(err)
	}
	v0, err := s.viewMachine(ctx, registry.Machine{
		ID: "m_epoch0", TemplateID: "tpl_sys_dormant", Spec: json.RawMessage(`{}`),
		CurrentBinding: &registry.Binding{
			ID: "b0", RuntimeBundleID: "bundle", PowerState: registry.PowerStopped, ExecutionEpoch: 0,
		},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if v0.Capabilities["state.dormant_fork"].Supported {
		t.Fatalf("expected dormant_fork unsupported for execution_epoch=0, got %+v", v0.Capabilities["state.dormant_fork"])
	}
	v1, err := s.viewMachine(ctx, registry.Machine{
		ID: "m_epoch1", TemplateID: "tpl_sys_dormant", Spec: json.RawMessage(`{}`),
		CurrentBinding: &registry.Binding{
			ID: "b1", RuntimeBundleID: "bundle", PowerState: registry.PowerStopped, ExecutionEpoch: 1,
		},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !v1.Capabilities["state.dormant_fork"].Supported {
		t.Fatalf("expected dormant_fork supported for execution_epoch=1, got %+v", v1.Capabilities["state.dormant_fork"])
	}
}

func TestRejectRollbackWithWritableProductVolumes(t *testing.T) {
	s, mid, execSQL := testIngressServer(t)
	ctx := t.Context()
	owner, err := auth.New(s.DB).Bootstrap(ctx, "voluser", "vol-pass-12345")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DB.RegisterRuntime(ctx, rt.BundleRoute{InstanceID: "rt_vol", BundleID: "b_vol"}, "/run/test-vol", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	execSQL(`INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,runtime_bundle_id,runtime_instance_object_id,power_state)
		VALUES('bind_vol',?,1,'vm-vol','current','ns','h','rt_vol','b_vol','inst_vol','running')`, mid)
	execSQL(`UPDATE machines SET current_binding_id='bind_vol' WHERE id=?`, mid)
	receipt := `{"volume_id":"vol_rw","revision":1,"size_bytes":1073741824,"attachments":[{"attachment_id":"vatt_1","device_key":"data-00","instance_id":"inst_vol","mode":"rw","generation_id":"gen_1"}]}`
	execSQL(`INSERT INTO volumes(id,owner_id,name,runtime_instance_id,runtime_bundle_id,revision,state,worker_receipt_json,created_at)
		VALUES('vol_rw',?,'data','rt_vol','b_vol',1,'available',?,1)`, owner.ID, receipt)
	execSQL(`INSERT INTO volume_attachments(id,volume_id,machine_id,binding_id,state,revision)
		VALUES('vatt_1','vol_rw',?,'bind_vol','reserved',1)`, mid)
	err = s.rejectRollbackWithWritableProductVolumes(ctx, mid, rt.RestoreCloneConflicts)
	var failure *lifecycle.Failure
	if !errors.As(err, &failure) || failure.Code != "VOLUME_ROLLBACK_UNSUPPORTED" {
		t.Fatalf("expected VOLUME_ROLLBACK_UNSUPPORTED, got %v", err)
	}
}

func TestServicePatchRejectsProtocolChangeSynchronously(t *testing.T) {
	s, mid, execSQL := testIngressServer(t)
	ctx := t.Context()
	control, err := s.DB.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	execSQL(`INSERT INTO services(id,machine_id,name,revision,kind,guest_port,enabled,readiness_json,access_json)
		VALUES('svc_proto',?,'web',1,'http',8080,1,'{"type":"tcp"}','{"private":true}')`, mid)
	p := auth.Principal{ID: "usr_owner", CredentialID: "cred_1", Scope: auth.Scope{Access: auth.AccessManage}}
	req := httptest.NewRequestWithContext(ctx, http.MethodPatch, "/v1/services/svc_proto", strings.NewReader(`{"protocol":"https"}`))
	req.SetPathValue("svc", "svc_proto")
	req.Header.Set("If-Control-Epoch", control.ControlEpoch)
	req.Header.Set("If-Match", `"1"`)
	req.Header.Set("Idempotency-Key", "proto-reject-1")
	w := httptest.NewRecorder()
	err = s.acceptServiceChange(w, req, p, "svc_proto", 1, "service_update", serviceChange{
		Edit: serviceEdit{Protocol: "https"}, ID: "svc_proto", Revision: 1,
	})
	var failure *lifecycle.Failure
	if !errors.As(err, &failure) || failure.Code != "PROFILE_UNSUPPORTED" {
		t.Fatalf("expected sync PROFILE_UNSUPPORTED, got %v", err)
	}
}

func TestMachineBackupRequestDisablesManagedAutomations(t *testing.T) {
	falseVal := false
	raw, err := json.Marshal(machineBackupRequest{
		ExpectedGeneration: 1,
		ManagedAutomations: &falseVal,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"managed_automations":false`) {
		t.Fatalf("expected explicit managed_automations:false, got %s", string(raw))
	}
}
