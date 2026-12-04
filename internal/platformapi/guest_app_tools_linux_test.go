package platformapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/composio"
	"sandbox-platform/internal/lifecycle"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/sealed"
)

func TestGuestAppToolsRequireCurrentMachineBinding(t *testing.T) {
	ctx := t.Context()
	s, base, _ := automationFixture(t)
	owner := auth.Principal{ID: base.PrincipalID, Scope: auth.Scope{Access: auth.AccessManage}}
	control, err := s.DB.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DB.RegisterRuntime(ctx, rt.BundleRoute{InstanceID: "serve", BundleID: "bundle"}, "/run/guest-app-tools-test", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.DB().ExecContext(ctx, `
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		  VALUES ('m_tools','tools','template',1,1,'running','{"boot_mode":"system"}','{}',0),
		        ('m_other','other','template',1,1,'running','{"boot_mode":"system"}','{}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,
		  runtime_bundle_id,runtime_instance_object_id,incarnation_id,execution_epoch,power_state,capability_profile_id,health_json,observed_at)
		  VALUES ('tools-binding','m_tools',1,'tools','current','tools-ns','digest','serve','bundle','tools-vm','tools-1',1,'running',
		          'profile','{}',unixepoch()*1000),
		         ('other-binding','m_other',1,'other','current','other-ns','digest','serve','bundle','other-vm','other-1',1,'running',
		          'profile','{}',unixepoch()*1000);
		UPDATE machines SET current_binding_id='tools-binding' WHERE id='m_tools';
		UPDATE machines SET current_binding_id='other-binding' WHERE id='m_other';`); err != nil {
		t.Fatal(err)
	}
	fixtureOwnsMachines(t, s.DB, "m_tools", "m_other")
	organization := fixtureOrganization(t, s.DB, owner.ID)
	calls := 0
	revokeDuringSession := false
	tool := composio.ToolSchema{Slug: "GITHUB_READ_FIXTURE", Name: "Read fixture", Toolkit: "github",
		Input: json.RawMessage(`{"type":"object","required":["name"],"properties":{"name":{"type":"string"}}}`)}
	provider := automationProviderFunc(func(_ context.Context, _ []byte, operation string, input, output any) error {
		switch operation {
		case "connection.get":
			return json.Unmarshal([]byte(`{"id":"ca_bound","toolkit":"github","authConfigId":"ac_fixture","status":"ACTIVE"}`), output)
		case "tool_catalogue":
			output.(*composio.Catalogue).Tools = []composio.ToolSchema{tool}
		case "tool_schema":
			*output.(*composio.ToolSchema) = tool
		case "tool_session":
			if input.(map[string]any)["connected_account_id"] != "ca_bound" {
				t.Fatalf("selected another account: %v", input)
			}
			if revokeDuringSession {
				if _, err := s.DB.DB().ExecContext(ctx, "UPDATE composio_connections SET status='canceled' WHERE id='appconn_bound'"); err != nil {
					return err
				}
			}
			return json.Unmarshal([]byte(`{"session_id":"tr_fixture"}`), output)
		case "tool_execute":
			calls++
			if got := string(input.(map[string]any)["arguments"].(json.RawMessage)); got != `{"name":"fixture"}` {
				t.Fatalf("wrong tool input: %s", got)
			}
			return json.Unmarshal([]byte(`{"result_type":"completed","data":{"matched":true}}`), output)
		default:
			return fmt.Errorf("unexpected provider operation %s", operation)
		}
		return nil
	})
	s.automation.accounts = composio.New(s.DB, sealed.New(s.Config.StateDir), provider)
	s.automation.tools = composio.NewToolService(s.DB, s.automation.accounts, 2)
	if _, err := s.automation.accounts.ConfigureProject(ctx, composio.ProjectConfig{APIKey: "fixture-key"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.DB().ExecContext(ctx, `
		INSERT INTO composio_connections(id,organization_id,principal_id,provider_user_id,toolkit,alias,status,connected_account_id,authorize_key,authorize_request,expires_at,updated_at)
		  VALUES ('appconn_bound',?,?,'user','github','fixture','active','ca_bound','fixture','{}',0,unixepoch()*1000),
		         ('appconn_other',?,?,'user','github','other','active','ca_other','other','{}',0,unixepoch()*1000)`,
		organization, owner.ID, organization, owner.ID); err != nil {
		t.Fatal(err)
	}
	type guest struct {
		handler http.Handler
		peer    auth.AttestedGuestContext
		token   string
		grant   string
		id      string
	}
	makeGuest := func(machine, bindingID string) guest {
		t.Helper()
		grant, err := s.Auth.CreateGuestGrant(ctx, owner, auth.GuestGrantSpec{
			SourceMachineID: machine, Automatic: true, Action: auth.GuestAutomation, Scope: auth.GuestScopeSelf, MaximumUses: 10, ExpiresAt: time.Now().Add(time.Hour),
		})
		if err != nil {
			t.Fatal(err)
		}
		binding, err := s.DB.GetBinding(ctx, bindingID)
		if err != nil {
			t.Fatal(err)
		}
		peer := guestContext(binding)
		credential, err := s.Auth.IssueAutomaticGuestCredential(ctx, peer, auth.GuestCredentialRequest{Action: auth.GuestAutomation})
		if err != nil {
			t.Fatal(err)
		}
		caller, err := s.Auth.AuthenticateGuest(ctx, peer, credential.Token, auth.GuestAutomation, machine)
		if err != nil {
			t.Fatal(err)
		}
		return guest{s.guestRelayHandler(peer, s.verifiedGuestRelay(binding, func(context.Context) error { return nil })), peer, credential.Token, grant, caller.ID}
	}
	allowed, other := makeGuest("m_tools", "tools-binding"), makeGuest("m_other", "other-binding")
	call := func(g guest, method, path, body, token, key string, want int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("If-Control-Epoch", control.ControlEpoch)
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		g.handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, want, w.Body)
		}
		return w.Body.Bytes()
	}
	cataloguePath := guestToolsPath + "/catalogue?toolkit=github"
	denied := call(allowed, "GET", cataloguePath, "", allowed.token, "", 409)
	if !strings.Contains(string(denied), "sandboxctl auth composio bind m_tools github") {
		t.Fatalf("missing authorization instructions: %s", denied)
	}

	bindingServer := &Server{Engine: s.Engine, Auth: s.Auth, mux: http.NewServeMux()}
	bindingServer.registerComposioBindingRoutes(s.automation.accounts)
	admin := issueScopedToken(t, s, s.DB, owner, "manage", auth.Scope{Access: auth.AccessManage})
	r := httptest.NewRequest("PUT", "/v1/integrations/composio/machines/m_tools/bindings/github", strings.NewReader(`{"connection":"appconn_bound"}`))
	r.Host = s.ManagementHost()
	r.Header.Set("Authorization", "Bearer "+admin)
	r.Header.Set("If-Control-Epoch", control.ControlEpoch)
	r.Header.Set("Idempotency-Key", "bind-fixture-app")
	w := httptest.NewRecorder()
	bindingServer.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("bind app: %d %s", w.Code, w.Body)
	}

	if body := call(allowed, "GET", guestToolsPath+"/bindings", "", allowed.token, "", 200); !strings.Contains(string(body), "github") {
		t.Fatalf("discovery omitted bound app: %s", body)
	}
	call(other, "GET", cataloguePath, "", other.token, "", 409)
	call(other, "GET", cataloguePath, "", allowed.token, "", 401)
	var catalogue composio.Catalogue
	if err := json.Unmarshal(call(allowed, "GET", cataloguePath, "", allowed.token, "", 200), &catalogue); err != nil ||
		len(catalogue.Tools) != 1 || catalogue.Tools[0].Slug != tool.Slug || catalogue.Tools[0].Hash == "" {
		t.Fatalf("unexpected real catalogue: %+v %v", catalogue, err)
	}
	module := call(allowed, "GET", cataloguePath+"&format=automation-typescript", "", allowed.token, "", 200)
	if !strings.Contains(string(module), `"name": string`) || !strings.Contains(string(module), "defineMachineToolkit") {
		t.Fatalf("unexpected generated module: %s", module)
	}
	executePath := guestToolsPath + "/" + tool.Slug + "/execute"
	validInput := string(lifecycle.JSON(composio.ToolCall{Toolkit: "github", SchemaHash: catalogue.Tools[0].Hash, Arguments: json.RawMessage(`{"name":"fixture"}`)}))
	call(allowed, "POST", executePath, strings.Replace(validInput, `"connection":""`, `"connection":"appconn_other"`, 1), allowed.token, "account-override", 400)
	bad := call(allowed, "POST", executePath, strings.Replace(validInput, `"name":"fixture"`, `"name":1`, 1), allowed.token, "invalid-schema-input", 200)
	if !strings.Contains(string(bad), "COMPOSIO_INVALID_ARGUMENTS") || calls != 0 {
		t.Fatalf("invalid schema input was dispatched: %s (%d calls)", bad, calls)
	}
	result := call(allowed, "POST", executePath, validInput, allowed.token, "direct-tool-run", 200)
	if !strings.Contains(string(result), `"data":{"matched":true}`) || calls != 1 {
		t.Fatalf("tool did not use the bound account: %s (%d calls)", result, calls)
	}
	call(allowed, "GET", guestToolsPath+"/executions/direct-tool-run", "", allowed.token, "", 200)
	call(other, "GET", guestToolsPath+"/executions/direct-tool-run", "", other.token, "", 404)

	run := base
	run.PrincipalID, run.GuestGrantID, run.MachineID = allowed.id, allowed.grant, allowed.peer.MachineID
	run.ID, run.JobID, run.JobKey, run.State, run.ControlEpoch = "arun_tools", "", "ajob_tools", "running", control.ControlEpoch
	run.BindingID, run.BindingGeneration, run.ExecutionEpoch, run.IncarnationID = allowed.peer.BindingID, allowed.peer.Generation, allowed.peer.ExecutionEpoch, allowed.peer.IncarnationID
	run.ProofHash = automation.HashProof("test-run-proof")
	writeAutomationFixture(t, s, run, nil)
	runPath := "/v1/guest/automation/" + run.ID
	runModule := call(allowed, "POST", runPath+"/machine-toolkit", `{"toolkit":"github"}`, "test-run-proof", "", 200)
	if !strings.Contains(string(runModule), "defineMachineToolkit") {
		t.Fatalf("missing module from automation run: %s", runModule)
	}
	runInput := fmt.Sprintf(`{"toolkit":"github","slug":%q,"schema_hash":%q,"invocation_id":"managed-tool-run","args":{"name":"fixture"}}`, tool.Slug, catalogue.Tools[0].Hash)
	call(allowed, "POST", runPath+"/machine-tool", runInput, "test-run-proof", "", 200)
	call(other, "POST", runPath+"/machine-tool", runInput, "test-run-proof", "", 401)

	revokeDuringSession = true
	result = call(allowed, "POST", executePath, validInput, allowed.token, "revoke-before-dispatch", 200)
	if !strings.Contains(string(result), `"state":"not_dispatched"`) || calls != 2 {
		t.Fatalf("revoked connection still dispatched: %s (%d calls)", result, calls)
	}
	call(allowed, "GET", cataloguePath, "", allowed.token, "", 409)
	call(allowed, "POST", runPath+"/machine-tool", runInput, "test-run-proof", "", 409)
}
