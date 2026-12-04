package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/accounts"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/gitcredentials"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
)

func TestGuestAutomaticIdentityRequiresCurrentRelayProof(t *testing.T) {
	ctx := t.Context()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "platform.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	route := rt.BundleRoute{InstanceID: "serve", BundleID: "bundle"}
	if err := db.RegisterRuntime(ctx, route, "/run/smoke", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	template := registry.Template{ID: "t_system", Name: "system", Version: 1, ImageDigest: "sha256:" + strings.Repeat("a", 64),
		Spec: json.RawMessage(`{"boot_mode":"system","root_generation_id":"os"}`)}
	if err := db.EnsureTemplate(ctx, template); err != nil {
		t.Fatal(err)
	}
	if _, err = db.DB().ExecContext(ctx, `
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES('m_source','source','t_system',1,1,'running','{}','{}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,
			runtime_bundle_id,runtime_instance_object_id,incarnation_id,execution_epoch,power_state)
		VALUES('source-bind','m_source',1,'source','current','source-task','digest','serve','bundle','source-vm','source-1',1,'running');
		UPDATE machines SET current_binding_id='source-bind' WHERE id='m_source'`); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.StateDir = t.TempDir()
	server := New(lifecycle.New(db, rt.NewResolver(nil, nil), cfg), &snapshots.Catalog{DB: db}, nil)
	owner, err := server.Auth.Bootstrap(ctx, "owner", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	fixtureOwnsMachines(t, db, "m_source")
	expiry := time.Now().Add(time.Hour)
	_, err = server.Auth.CreateGuestGrant(ctx, owner, auth.GuestGrantSpec{SourceMachineID: "m_source", Automatic: true,
		Action: auth.GuestCreate, MaximumUses: 1, ExpiresAt: expiry, Limits: auth.GuestLimits{
			MaximumChildren: 2, MaximumMemoryMiB: 1024, ChildIdentityUses: 4,
			Create: &auth.GuestCreateProfile{TemplateID: template.ID, RuntimeInstanceID: route.InstanceID, CPUs: 1, MemoryMiB: 512},
		}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = server.Auth.CreateGuestGrant(ctx, owner, auth.GuestGrantSpec{SourceMachineID: "m_source", Automatic: true,
		Action: auth.GuestList, Scope: auth.GuestScopeBoth, MaximumUses: 4, ExpiresAt: expiry})
	if err != nil {
		t.Fatal(err)
	}

	binding := func(id string) registry.Binding {
		t.Helper()
		machine, err := db.GetMachine(ctx, id)
		if err != nil || machine.CurrentBinding == nil {
			t.Fatalf("fixture machine %s: %+v %v", id, machine, err)
		}
		return *machine.CurrentBinding
	}
	source := binding("m_source")
	var proofErr error = auth.ErrUnauthenticated
	handler := func(b registry.Binding) http.Handler {
		return server.guestRelayHandler(guestContext(b), server.verifiedGuestRelay(b, func(context.Context) error {
			return proofErr
		}))
	}
	call := func(h http.Handler, method, path, body, token string, status int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, cfg.API.PublicOrigin+path, strings.NewReader(body))
		r.Header.Set("X-Attested-Worker", source.WorkerID)
		r.Header.Set("X-Execution-Epoch", "1")
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		recorder := httptest.NewRecorder()
		h.ServeHTTP(recorder, r)
		if recorder.Code != status {
			t.Fatalf("%s %s: %d, expected %d: %s", method, path, recorder.Code, status, recorder.Body)
		}
		return recorder.Body.Bytes()
	}
	relay := handler(source)
	call(server, "GET", "/v1/guest/identity", "", "", http.StatusNotFound)
	call(server.GuestRelay("/unused", source).Handler, "GET", "/v1/guest/identity", "", "", http.StatusUnauthorized)
	call(relay, "GET", "/v1/guest/identity", "", "", http.StatusUnauthorized)
	proofErr = context.DeadlineExceeded
	if body := call(relay, "GET", "/v1/guest/identity", "", "", http.StatusServiceUnavailable); !strings.Contains(string(body), `"code":"RUNTIME_UNAVAILABLE"`) {
		t.Fatalf("temporary proof failure returned %s", body)
	}
	proofErr = nil
	getIdentity := func(h http.Handler) auth.GuestIdentity {
		t.Helper()
		var identity auth.GuestIdentity
		if err := json.Unmarshal(call(h, "GET", "/v1/guest/identity", "", "", http.StatusOK), &identity); err != nil {
			t.Fatal(err)
		}
		if identity.Version != 1 || !identity.ExpiresAt.After(time.Now()) {
			t.Fatalf("invalid identity %+v", identity)
		}
		return identity
	}
	mint := func(h http.Handler, body string) auth.GuestCredential {
		t.Helper()
		var credential auth.GuestCredential
		if err := json.Unmarshal(call(h, "POST", "/v1/guest/credential", body, "", http.StatusOK), &credential); err != nil {
			t.Fatal(err)
		}
		if credential.Token == "" || !credential.ExpiresAt.After(time.Now()) || credential.ExpiresAt.After(time.Now().Add(5*time.Minute)) {
			t.Fatalf("credential returned invalid expiry %s", credential.ExpiresAt)
		}
		return credential
	}
	{
		grant := auth.GuestGrantSpec{SourceMachineID: "m_source", Automatic: true, Action: auth.GuestGitCredentials,
			Scope: auth.GuestScopeCreated, MaximumUses: 1, ExpiresAt: expiry}
		if _, err := server.Auth.CreateGuestGrant(ctx, owner, grant); err != registry.ErrInvalid {
			t.Fatalf("cross-machine Git grant returned %v", err)
		}
		grant.Scope = auth.GuestScopeSelf
		id, err := server.Auth.CreateGuestGrant(ctx, owner, grant)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := db.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		const fixture = "github-test-credential"
		account, err := server.accounts.SaveManualTx(ctx, tx, accounts.Git, "github", "", 0, accounts.Mutation{Alias: "lab", Token: fixture})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := server.accounts.SetSelectionTx(ctx, tx, accounts.Choice{Kind: accounts.Git, Provider: "github", MachineID: "m_source"},
			accounts.Selection{Mode: accounts.ModeAccount, AccountID: account.ID}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		body := `{"tool":"gh","protocol":"https","host":"github.com"}`
		call(relay, "POST", gitcredentials.Path, body, "", http.StatusUnauthorized)
		call(relay, "POST", "/v1/guest/credential", `{"action":"git.credentials.use","target_machine_id":"m_child"}`, "", http.StatusForbidden)
		credential := mint(relay, `{"action":"git.credentials.use"}`)
		call(server, "POST", gitcredentials.Path, body, credential.Token, http.StatusNotFound)
		var delivered gitcredentials.Response
		if err := json.Unmarshal(call(relay, "POST", gitcredentials.Path, body, credential.Token, http.StatusOK), &delivered); err != nil || delivered.Password != fixture {
			t.Fatal("Git helper did not receive the selected fixture credential")
		}
		call(relay, "POST", gitcredentials.Path, body, credential.Token, http.StatusForbidden)
		if err := server.Auth.RevokeGuestGrant(ctx, owner, id, 1); err != nil {
			t.Fatal(err)
		}
		call(relay, "POST", gitcredentials.Path, body, credential.Token, http.StatusUnauthorized)
	}
	if identity := getIdentity(relay); identity.MachineID != "m_source" || identity.BindingGeneration != 1 || identity.ExecutionEpoch != 1 || identity.WorkerID != rt.LocalWorkerID {
		t.Fatalf("wrong attested identity %+v", identity)
	}
	call(relay, "POST", "/v1/guest/credential", `{"action":"machine.create","machine_id":"m_child"}`, "", http.StatusBadRequest)
	create := `{"action":"machine.create"}`
	first := mint(relay, create)
	if _, err := db.DB().ExecContext(ctx, "UPDATE guest_credentials SET expires_at=0 WHERE grant_id=?", first.GrantID); err != nil {
		t.Fatal(err)
	}
	call(relay, "GET", "/v1/control", "", first.Token, http.StatusUnauthorized)
	second := mint(relay, create)
	if second.Token == first.Token || second.GrantID != first.GrantID {
		t.Fatal("renewal failed to replace the credential within the original grant")
	}
	call(relay, "GET", "/v1/control", "", second.Token, http.StatusOK)

	peer := guestContext(source)
	caller, err := server.Auth.AuthenticateGuest(ctx, peer, second.Token, auth.GuestCreate, "")
	if err != nil {
		t.Fatal(err)
	}
	control, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	op, _, err := db.Accept(ctx, registry.AcceptRequest{Kind: "create", OrganizationID: fixtureOrganization(t, db, owner.ID), OwnerPrincipalID: owner.ID, PrincipalID: caller.ID,
		Epoch: control.ControlEpoch, Key: "child", Scope: "POST /v1/machines", Name: "new child", TemplateID: template.ID,
		RuntimeInstanceID: route.InstanceID, Request: lifecycle.JSON(map[string]string{"name": "new child"}),
		AdmitRuntime: func(rt.BundleRoute, string) error { return nil },
		AdmitGuest: func(ctx context.Context, tx *sql.Tx, op registry.Operation, replay bool) error {
			return server.Auth.AuthorizeGuestOperation(ctx, tx, peer, second.Token, caller, op, replay, 512)
		}})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CheckGuestDispatch(ctx, op.ID); err != nil {
		t.Fatal(err)
	}
	call(relay, "POST", "/v1/guest/credential", create, "", http.StatusForbidden)
	receipt := mint(relay, `{"operation_id":"`+op.ID+`"}`)
	call(relay, "GET", "/v1/operations/"+op.ID, "", receipt.Token, http.StatusOK)
	call(relay, "GET", "/v1/operations/"+op.ID+"/wait?until=change&after_revision=0", "", receipt.Token, http.StatusOK)
	call(relay, "GET", "/v1/operations/op_other/wait?until=change", "", receipt.Token, http.StatusForbidden)
	call(relay, "GET", "/v1/operations/op_other", "", receipt.Token, http.StatusForbidden)
	call(relay, "POST", "/v1/machines", `{"name":"wrong"}`, receipt.Token, http.StatusForbidden)

	lookup := httptest.NewRequest("GET", "/v1/guest/operation?method=POST&path=/v1/machines", nil)
	lookup.Header.Set("If-Control-Epoch", control.ControlEpoch)
	lookup.Header.Set("Idempotency-Key", "child")
	observation := httptest.NewRecorder()
	relay.ServeHTTP(observation, lookup)
	if observation.Code != http.StatusOK || !strings.Contains(observation.Body.String(), op.ID) {
		t.Fatalf("lookup by original intent: %d %s", observation.Code, observation.Body)
	}

	if _, err := db.DB().ExecContext(ctx, `UPDATE runtime_bindings
		SET status='current',runtime_instance_object_id='child-vm',incarnation_id='child-1',execution_epoch=1,power_state='running'
		WHERE id=?;
		UPDATE machines SET current_binding_id=?,binding_generation=1 WHERE id=?`, op.BindingID, op.BindingID, op.MachineID); err != nil {
		t.Fatal(err)
	}
	childRelay := handler(binding(op.MachineID))
	call(childRelay, "GET", "/v1/control", "", second.Token, http.StatusUnauthorized)
	call(childRelay, "POST", "/v1/guest/credential", `{"operation_id":"`+op.ID+`"}`, "", http.StatusForbidden)
	call(childRelay, "POST", "/v1/guest/credential", create, "", http.StatusForbidden)
	childIdentity := getIdentity(childRelay)
	if childIdentity.MachineID != op.MachineID || childIdentity.BindingID == source.ID || len(childIdentity.Actions) != 1 || childIdentity.Actions[0] != auth.GuestRead {
		t.Fatalf("wrong child identity %+v", childIdentity)
	}
	read := mint(childRelay, `{"action":"machine.read","target_machine_id":"`+op.MachineID+`"}`)
	used := func() int {
		var count int
		if err := db.ReadDB().QueryRowContext(ctx, "SELECT used_count FROM guest_grants WHERE id=?", read.GrantID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	before := used()
	machinePath := "/v1/machines/" + op.MachineID + "/wait"
	pending, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	r := httptest.NewRequestWithContext(pending, "GET", cfg.API.PublicOrigin+machinePath+"?until=stopped", nil)
	r.Header.Set("Authorization", "Bearer "+read.Token)
	pendingResponse := httptest.NewRecorder()
	childRelay.ServeHTTP(pendingResponse, r)
	if pending.Err() == nil || used() != before {
		t.Fatalf("pending wait returned %d %s, deadline=%v uses=%d→%d", pendingResponse.Code, pendingResponse.Body.String(), pending.Err(), before, used())
	}
	call(childRelay, "GET", machinePath+"?until=change&after_revision=0", "", read.Token, http.StatusOK)
	if used() != before+1 {
		t.Fatal("a delivered machine snapshot must spend exactly one use")
	}

	if _, err := db.DB().ExecContext(ctx, "UPDATE runtime_bindings SET execution_epoch=2 WHERE id=?", source.ID); err != nil {
		t.Fatal(err)
	}
	call(relay, "GET", "/v1/guest/identity", "", "", http.StatusUnauthorized)
	currentRelay := handler(binding("m_source"))
	if identity := getIdentity(currentRelay); identity.ExecutionEpoch != 2 {
		t.Fatalf("restart retained an old execution: %+v", identity)
	}
	call(currentRelay, "GET", "/v1/operations/"+op.ID, "", receipt.Token, http.StatusUnauthorized)
	reacquired := mint(currentRelay, `{"operation_id":"`+op.ID+`"}`)
	call(currentRelay, "GET", "/v1/operations/"+op.ID, "", reacquired.Token, http.StatusOK)
}
