package platformapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/composio"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/customsmolvm"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/snapshots"
)

type guestAccessRuntime struct {
	localLaunchRuntime
	rt.NativeControl
	workerclient.LifecycleControl
}

func (*guestAccessRuntime) NativeStopContract() bool { return true }
func (*guestAccessRuntime) Admit(kind string) error {
	if kind != "delete" && kind != "task_start" {
		return rt.ErrUnsupported
	}
	return nil
}

func TestMachineGuestAccessFromWarmCreate(t *testing.T) {
	ctx := t.Context()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "guest-access.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	control, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	route := rt.BundleRoute{WorkerID: rt.LocalWorkerID, InstanceID: "serve", BundleID: "bundle", LocalInstanceID: "serve"}
	if err := db.RegisterRuntime(ctx, route, "/run/test-serve.sock", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	tpl := registry.Template{ID: "system", Name: "System", Version: 1, GuestRelease: rt.SystemBootProfile,
		ImageDigest: "sha256:" + strings.Repeat("a", 64), RootDiskBytes: 1 << 30,
		Spec: json.RawMessage(`{"boot_mode":"system","root_generation_id":"root"}`)}
	if err := db.EnsureTemplate(ctx, tpl); err != nil {
		t.Fatal(err)
	}
	network := &rt.LaunchNetwork{NetworkID: "pool", Mode: rt.NativeNetwork, RouteDomainID: "egress", CIDR: "10.0.1.0/24"}
	profile := config.WarmPoolProfile{TemplateID: tpl.ID, RuntimeInstanceID: route.InstanceID, CPUCount: 2, MemoryMiB: 2048}
	cfg := config.Defaults()
	cfg.StateDir = t.TempDir()
	cfg.WarmPool = []config.WarmPoolProfile{profile}
	cfg.Runtime.Custom = []customsmolvm.Route{{InstanceID: route.InstanceID, DefaultNetworkID: network.NetworkID,
		PrivateNetworks: []customsmolvm.PrivateNetwork{{ID: network.NetworkID, RouteDomainID: network.RouteDomainID, CIDR: network.CIDR}}}}
	launcher := &guestAccessRuntime{}
	s := New(lifecycle.New(db, rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{route: launcher}), cfg), &snapshots.Catalog{DB: db}, nil)
	owner, err := s.Auth.Bootstrap(ctx, "owner", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	org, err := db.CurrentOrganization(ctx, owner.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	admin := issueScopedToken(t, s, db, owner, "manage", auth.Scope{Access: auth.AccessManage})
	reader := issueScopedToken(t, s, db, owner, "read", auth.Scope{Access: auth.AccessRead})

	slot := lifecycle.WarmPoolPrefixForNetwork(control.InstallationID, profile, route, tpl.ImageDigest, network)
	stock := `{"fork":{"operation_id":"warm_stock","parameters":{"children":["dfwchild-stock"]}},"target":{"instance_id":"stock-vm"},
		"network_published":true,"ready":{"operation_id":"stock-op","observation":{"execution":{"instance_id":"stock-vm",
		"incarnation_id":"stock-inc","execution_epoch":1},"guest_identity":{"machine_id":"0123456789abcdef0123456789abcdef","hostname":"stock"}}}}`
	launch := lifecycle.JSON(rt.LaunchSubmission{Parameters: rt.LaunchParameters{Network: network, Disks: []rt.LaunchDisk{{GenerationID: "root"}}}})
	if _, err := db.DB().ExecContext(ctx, `INSERT INTO warm_pool_slots(name,route_json,launch_json,ready_incarnation,child_fork)
		VALUES(?,?,?,'stock-inc',?)`, slot, string(lifecycle.JSON(route)), string(launch), stock); err != nil {
		t.Fatal(err)
	}

	call := func(h http.Handler, method, path, body, bearer, key string, want int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Host = s.ManagementHost()
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("If-Control-Epoch", control.ControlEpoch)
		if strings.HasPrefix(path, "/v1/machines/") && (strings.HasSuffix(path, "/stop") || strings.HasSuffix(path, "/agents") && method == "POST" || method == "DELETE") {
			id, _, _ := strings.Cut(strings.TrimPrefix(path, "/v1/machines/"), "/")
			m, err := db.GetMachine(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			r.Header.Set("If-Match", fmt.Sprintf(`"%d"`, m.Revision))
		}
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		if key != "" {
			r.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		return w.Body.Bytes()
	}
	create := func(name, extra string) registry.Operation {
		t.Helper()
		body := fmt.Sprintf(`{"name":%q,"template_id":"system","runtime_instance_id":"serve","start":true,"resources":{"cpu_count":2,"memory_mib":2048}%s}`, name, extra)
		var op registry.Operation
		if err := json.Unmarshal(call(s, "POST", "/v1/machines", body, admin, name, 202), &op); err != nil {
			t.Fatal(err)
		}
		return op
	}
	status := func(machine string, enabled bool) {
		t.Helper()
		var state auth.GuestAccess
		body := call(s, "GET", "/v1/machines/"+machine+"/guest-access", "", admin, "", 200)
		if err := json.Unmarshal(body, &state); err != nil || state.Enabled != enabled {
			t.Fatalf("Guest access for %s = %s, want enabled=%v (%v)", machine, body, enabled, err)
		}
	}
	isolated := create("isolated", `,"isolated":true`)
	collaborator := create("private-member", `,"spec":{"version":1,"networks":["private-group"]}`)
	for _, candidate := range []registry.Operation{isolated, collaborator} {
		if candidate.State == registry.Succeeded || candidate.RuntimeName == "dfwchild-stock" {
			t.Fatalf("unpublished network policy claimed the shared warm slot: %+v", candidate)
		}
		status(candidate.MachineID, false)
		policy, err := db.MachineNetworkPolicy(ctx, candidate.MachineID)
		if err != nil || policy.Status != "pending" || policy.Isolated != (candidate.MachineID == isolated.MachineID) {
			t.Fatalf("pending network policy: %+v %v", policy, err)
		}
	}
	if _, err := db.DB().ExecContext(ctx, `
		INSERT INTO principals(id,username,created_at) VALUES('other-owner','other-owner',0);
		INSERT INTO composio_connections(id,organization_id,principal_id,provider_user_id,toolkit,alias,status,connected_account_id,authorize_key,authorize_request,expires_at,updated_at)
		  VALUES ('appconn_selected',?,?,'owner-user','github','work','active','ca_selected','selected','{}',0,0),
		         ('appconn_foreign',?,'other-owner','other-user','github','work','active','ca_foreign','foreign','{}',0,0);
		INSERT INTO agent_accounts(organization_id,principal_id,provider,secret,method,email,plan,expires_at,auto_sync,version,updated_at)
		  VALUES (?,?,'codex',X'01','import','','',0,0,1,0)`, org.ID, owner.ID, org.ID, org.ID, owner.ID); err != nil {
		t.Fatal(err)
	}
	specCreate := func(name, spec string) string {
		return fmt.Sprintf(`{"name":%q,"template_id":"system","runtime_instance_id":"serve","start":true,
			"resources":{"cpu_count":2,"memory_mib":2048},"spec":%s}`, name, spec)
	}
	call(s, "POST", "/v1/machines", specCreate("unavailable-connection", `{"version":1,"connections":{"github":"appconn_foreign"}}`),
		admin, "foreign-app", http.StatusConflict)
	call(s, "POST", "/v1/machines", specCreate("unavailable-agent", `{"version":1,"connections":{"github":"work"},"agents":["claude-code"]}`),
		admin, "missing-agent", http.StatusConflict)
	var partial int
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM machines WHERE name IN ('unavailable-connection','unavailable-agent'))+
		(SELECT COUNT(*) FROM composio_machine_bindings)`).Scan(&partial); err != nil || partial != 0 {
		t.Fatalf("refused accounts left partial machine state (%d): %v", partial, err)
	}
	const accountSpec = `,"spec":{"version":1,"connections":{"github":"work"},"agents":["codex"]}`
	ready := create("source", accountSpec)
	if ready.State != registry.Dispatching || ready.Stage != "warm_organization_network" || ready.RuntimeName != "dfwchild-stock" {
		t.Fatalf("did not reserve the ready warm guest before network publication: %+v", ready)
	}
	candidate, err := db.GetMachine(ctx, ready.MachineID)
	if err != nil || candidate.CurrentBinding != nil {
		t.Fatalf("reserved guest was visible before its network policy: %+v %v", candidate, err)
	}
	if replay := create("source", accountSpec); replay.ID != ready.ID {
		t.Fatalf("warm replay %s, want %s", replay.ID, ready.ID)
	}
	var grants int
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT COUNT(*) FROM guest_grants WHERE source_machine_id=?`, ready.MachineID).Scan(&grants); err != nil || grants != 9 {
		t.Fatalf("expected default grants plus the selected app tool grant, got %d: %v", grants, err)
	}
	bound, err := s.automation.accounts.ListMachineBindings(composio.WithOrganization(ctx, org.ID, false), owner.ID, ready.MachineID)
	if err != nil || len(bound) != 1 || bound[0].ConnectionID != "appconn_selected" {
		t.Fatalf("first boot did not have the selected personal connection: %+v, %v", bound, err)
	}
	ready, err = db.GetOperation(ctx, ready.ID)
	if err != nil {
		t.Fatal(err)
	}
	var proof struct {
		WarmAdmission registry.WarmAdmission `json:"warm_admission"`
	}
	if err := json.Unmarshal(ready.Dispatch, &proof); err != nil {
		t.Fatal(err)
	}
	policy, err := db.MachineNetworkPolicy(ctx, ready.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	proof.WarmAdmission.Native.InitialNetworkPolicy = policy.RuntimePolicy()
	proof.WarmAdmission.Observation.Native = &proof.WarmAdmission.Native
	initialEpoch := int64(0)
	proof.WarmAdmission.Observation.ExpectedExecutionEpoch = &initialEpoch
	if _, err := db.Transition(ctx, ready.ID, registry.TransitionRequest{State: registry.Observing, Stage: "verify"}); err != nil {
		t.Fatal(err)
	}
	ready, err = db.Transition(ctx, ready.ID, registry.TransitionRequest{
		State: registry.Succeeded, Stage: "completed", PromoteBinding: true, Effect: registry.EffectApplied,
		Observation: &proof.WarmAdmission.Observation, Result: proof.WarmAdmission.Result,
	})
	if err != nil {
		t.Fatal(err)
	}
	targets, err := s.agentTargets(ctx, org.ID, owner.ID, ready.MachineID)
	if err != nil || len(targets) != 1 || !slices.Equal(targets[0].SpecAgents, []string{"codex"}) {
		t.Fatalf("agent reconciliation did not select the specified account: %+v, %v", targets, err)
	}
	status(ready.MachineID, true)
	optedOut := create("opted-out", `,"guest_access":false`)
	status(optedOut.MachineID, false)
	call(s, "POST", "/v1/machines/"+isolated.MachineID+"/guest-access", `{"enabled":true}`, admin, "isolated-enable", 400)
	call(s, "POST", "/v1/machines/"+collaborator.MachineID+"/guest-access", `{"enabled":true}`, admin, "private-enable", 400)

	current := func(op registry.Operation) registry.Binding {
		t.Helper()
		// Publish a cold launch of the test adapter so the verified relay has a live binding.
		if op.State != registry.Succeeded {
			if _, err := db.DB().ExecContext(ctx, `UPDATE runtime_bindings SET status='current',runtime_instance_object_id=?,
				incarnation_id=?,execution_epoch=1,power_state='running' WHERE id=?;
				UPDATE machines SET current_binding_id=?,binding_generation=1 WHERE id=?;
				UPDATE operations SET state='succeeded',effect='applied' WHERE id=?;
				DELETE FROM operation_locks WHERE operation_id=?;
				UPDATE machine_network_memberships SET applied_binding_id=?,applied_revision=policy_revision WHERE machine_id=?`, op.MachineID+"-vm", op.MachineID+"-inc", op.BindingID,
				op.BindingID, op.MachineID, op.ID, op.ID, op.BindingID, op.MachineID); err != nil {
				t.Fatal(err)
			}
		}
		machine, err := db.GetMachine(ctx, op.MachineID)
		if err != nil || machine.CurrentBinding == nil {
			t.Fatalf("published machine %+v: %v", machine, err)
		}
		return *machine.CurrentBinding
	}
	relay := func(binding registry.Binding) http.Handler {
		return s.guestRelayHandler(guestContext(binding), s.verifiedGuestRelay(binding, func(context.Context) error { return nil }))
	}
	source := relay(current(ready))
	other := relay(current(optedOut))
	call(other, "GET", "/v1/guest/identity", "", "", "", 403)
	var identity auth.GuestIdentity
	if err := json.Unmarshal(call(source, "GET", "/v1/guest/identity", "", "", "", 200), &identity); err != nil ||
		!slices.Contains(identity.Actions, auth.GuestCreate) || !slices.Contains(identity.Actions, auth.GuestAgentSession) || slices.Contains(identity.Actions, auth.GuestFork) {
		t.Fatalf("unexpected source identity %+v: %v", identity, err)
	}
	credential := func(h http.Handler, action, target string, want int) string {
		t.Helper()
		body := lifecycle.JSON(auth.GuestCredentialRequest{Action: action, Target: target})
		result := call(h, "POST", "/v1/guest/credential", string(body), "", "", want)
		if want != 200 {
			return ""
		}
		var out auth.GuestCredential
		if err := json.Unmarshal(result, &out); err != nil || out.Token == "" {
			t.Fatalf("Guest credential for %s returned an invalid receipt: %v", action, err)
		}
		return out.Token
	}
	appToken := credential(source, auth.GuestAutomation, ready.MachineID, 200)
	bindings := call(source, "GET", "/v1/guest/tools/bindings", "", appToken, "", 200)
	if !strings.Contains(string(bindings), `"github"`) {
		t.Fatalf("new Guest could not discover its selected app: %s", bindings)
	}
	isolatedRelay := relay(current(isolated))
	call(isolatedRelay, "GET", "/v1/guest/identity", "", "", "", 403)
	credential(isolatedRelay, auth.GuestRead, isolated.MachineID, 403)
	credential(isolatedRelay, auth.GuestLocalBridge, isolated.MachineID, 403)
	credential(source, auth.GuestAgentSession, ready.MachineID, 403)
	credential(source, auth.GuestAgentSession, optedOut.MachineID, 403)
	secret := credential(source, auth.GuestCreate, "", 200)
	var child registry.Operation
	if err := json.Unmarshal(call(source, "POST", "/v1/machines", `{"name":"child"}`, secret, "guest-child", 202), &child); err != nil {
		t.Fatal(err)
	}
	if err := db.CheckGuestDispatch(ctx, child.ID); err != nil {
		t.Fatalf("guest create cannot dispatch: %v", err)
	}
	childMachine, err := db.GetMachine(ctx, child.MachineID)
	var launchSpec lifecycle.Create
	if err != nil || json.Unmarshal(childMachine.Spec, &launchSpec) != nil || launchSpec.Network == nil || *launchSpec.Network != *network {
		t.Fatalf("child lost the source network: %+v, %v", launchSpec.Network, err)
	}
	call(relay(current(child)), "GET", "/v1/guest/identity", "", "", "", 403)
	agentSecret := credential(source, auth.GuestAgentSession, child.MachineID, 200)
	agentPath := "/v1/machines/" + child.MachineID + "/agents"
	call(source, "GET", agentPath, "", agentSecret, "", 200)
	call(source, "GET", "/v1/agent-runs?machine_id="+child.MachineID, "", agentSecret, "", 200)
	call(source, "POST", agentPath, `{"harness":"codex","account_id":"owner-account","expected_generation":1}`, agentSecret, "forbidden-account", 403)
	call(source, "POST", agentPath, `{"harness":"codex","fork_operation_id":"other-op","source_session_id":"other-session","expected_generation":1}`, agentSecret, "forbidden-branch", 403)
	var started registry.Operation
	if err := json.Unmarshal(call(source, "POST", agentPath, `{"harness":"codex","cwd":"/root","request_id":"guest-session","expected_generation":1}`, agentSecret, "start-child-agent", 202), &started); err != nil {
		t.Fatal(err)
	}
	if err := db.CheckGuestDispatch(ctx, started.ID); err != nil {
		t.Fatal(err)
	}
	caller, err := s.Auth.AuthenticateGuest(ctx, guestContext(current(ready)), agentSecret, auth.GuestAgentSession, child.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Auth.GuestAgentSender(ctx, caller.ID, caller.CredentialID, child.MachineID); err != nil {
		t.Fatal(err)
	}
	session := agentSessionID(child.MachineID, caller.ID, "guest-session")
	call(source, "POST", "/v1/guest/credential", string(lifecycle.JSON(auth.GuestCredentialRequest{Action: auth.GuestAgentSession, SessionID: session})), "", "", 200)
	call(source, "POST", "/v1/guest/credential", string(lifecycle.JSON(auth.GuestCredentialRequest{Action: auth.GuestAgentSession, SessionID: "someone-elses-session"})), "", "", 403)
	call(source, "GET", "/v1/agents/"+session, "", agentSecret, "", 200)
	if _, err := db.DB().ExecContext(ctx, `UPDATE operations SET state='succeeded',effect='applied' WHERE id=?; DELETE FROM operation_locks WHERE operation_id=?`, started.ID, started.ID); err != nil {
		t.Fatal(err)
	}

	credential(source, auth.GuestExec, child.MachineID, 200)
	cleanup := credential(source, auth.GuestDelete, child.MachineID, 200)
	var stop registry.Operation
	if err := json.Unmarshal(call(source, "POST", "/v1/machines/"+child.MachineID+"/stop", `{"expected_generation":1}`, cleanup, "stop-child", 202), &stop); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, `UPDATE runtime_bindings SET power_state='stopped' WHERE id=?;
		UPDATE operations SET state='succeeded',effect='applied' WHERE id=?;
		DELETE FROM operation_locks WHERE operation_id=?`, child.BindingID, stop.ID, stop.ID); err != nil {
		t.Fatal(err)
	}
	call(source, "DELETE", "/v1/machines/"+child.MachineID, `{"expected_generation":1}`, cleanup, "delete-child", 202)

	const isolate = `INSERT INTO machine_network_memberships(machine_id,policy_revision,networks_json,applied_revision)
		VALUES(?,2,'["private-group"]',1)`
	if _, err := db.DB().ExecContext(ctx, isolate, ready.MachineID); err != nil {
		t.Fatal(err)
	}
	credential(source, auth.GuestAgentSession, child.MachineID, 403)
	if _, err := s.Auth.GuestAgentSender(ctx, caller.ID, caller.CredentialID, child.MachineID); err == nil {
		t.Fatal("queued sender retained access after source network changed")
	}
	call(source, "POST", "/v1/machines", `{"name":"blocked-after-isolation"}`, secret, "guest-isolated", 403)

	grant, err := s.Auth.CreateGuestGrant(ctx, owner, auth.GuestGrantSpec{SourceMachineID: optedOut.MachineID,
		Action: auth.GuestRead, Scope: auth.GuestScopeSelf, Automatic: true, MaximumUses: 4, ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	oldPath := "/v1/machines/" + optedOut.MachineID + "/guest-access"
	call(s, "POST", oldPath, `{"enabled":true}`, reader, "read-enable", 403)
	call(s, "POST", oldPath, `{"enabled":true}`, admin, "enable", 200)
	status(optedOut.MachineID, true)
	otherSecret := credential(other, auth.GuestCreate, "", 200)
	credential(other, auth.GuestAgentSession, child.MachineID, 403)
	call(s, "POST", oldPath, `{"enabled":false}`, admin, "disable", 200)
	status(optedOut.MachineID, false)
	call(other, "POST", "/v1/machines", `{"name":"after-revoke"}`, otherSecret, "guest-revoked", 401)
	manual := credential(other, auth.GuestRead, optedOut.MachineID, 200)
	caller, err = s.Auth.AuthenticateGuest(ctx, guestContext(current(optedOut)), manual, auth.GuestRead, optedOut.MachineID)
	if err != nil || caller.GrantID != grant {
		t.Fatalf("owner grant changed by bundled revocation: %+v %v", caller, err)
	}
}
