package platformapi

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/accounts"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
)

func TestM03AccountAndHostBoundManagementPaths(t *testing.T) {
	ctx, state := t.Context(), t.TempDir()
	db, err := registry.Open(ctx, filepath.Join(state, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.DB().ExecContext(ctx, `
		INSERT INTO templates(id,name,version,image_digest,spec_json,capabilities_json) VALUES('template','fixture',1,'x','{}','{}');
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES('machine','fixture','template',1,0,'stopped','{}','{}',0)`); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.StateDir, cfg.API.PublicOrigin = state, "https://m03.example.test"
	t.Setenv("SANDBOX_GITHUB_OAUTH_CLIENT_ID", "")
	t.Setenv("SANDBOX_GITHUB_OAUTH_CLIENT_SECRET_FILE", filepath.Join(state, "absent"))
	s := New(lifecycle.New(db, rt.NewResolver(nil, nil), cfg), &snapshots.Catalog{DB: db, Stage: state}, nil)
	owner, err := s.Auth.Bootstrap(ctx, "fixture-owner", "fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO machine_ownership
		SELECT 'machine',organization_id,principal_id,'shared'
		FROM organization_members WHERE principal_id=?`, owner.ID); err != nil {
		t.Fatal(err)
	}
	_, token, err := s.Auth.IssueTokenTx(ctx, tx, owner, "fixture", owner.Scope, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	control, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fixtureOwnsMachines(t, db, "machine")
	call := func(server *Server, method, path, body, key, revision string, status int, out any) {
		t.Helper()
		request := httptest.NewRequest(method, cfg.API.PublicOrigin+path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("If-Control-Epoch", control.ControlEpoch)
		request.Header.Set("Idempotency-Key", key)
		request.Header.Set("If-Match", revision)
		w := httptest.NewRecorder()
		server.ServeHTTP(w, request)
		if w.Code != status {
			t.Fatalf("%s %s returned %d, expected %d", method, path, w.Code, status)
		}
		if strings.Contains(w.Body.String(), "fixture-material") {
			t.Fatal("management response returned synthetic credential material")
		}
		if out != nil && json.Unmarshal(w.Body.Bytes(), out) != nil {
			t.Fatal("management response is not valid JSON")
		}
	}
	const gitPath = "/v1/credential-accounts/git/github"
	var cap accounts.Capabilities
	call(s, "GET", gitPath+"/capabilities", "", "", "", 200, &cap)
	if cap.BrowserLogin != "configuration_required" || cap.ManagedUse != "guest_relay_required" {
		t.Fatal("unconfigured GitHub capability", cap)
	}
	call(s, "POST", gitPath+"/oauth-logins", `{"alias":"GitHub"}`, "m03-oauth-unconfigured", "", 409, nil)
	keyPath := filepath.Join(state, "synthetic-oauth-file")
	if err := os.WriteFile(keyPath, []byte("fixture-material-oauth"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SANDBOX_GITHUB_OAUTH_CLIENT_ID", "m03-fixture")
	t.Setenv("SANDBOX_GITHUB_OAUTH_CLIENT_SECRET_FILE", keyPath)
	configured := New(lifecycle.New(db, rt.NewResolver(nil, nil), cfg), &snapshots.Catalog{DB: db, Stage: state}, nil)
	cap = accounts.Capabilities{}
	call(configured, "GET", gitPath+"/capabilities", "", "", "", 200, &cap)
	if cap.BrowserLogin != "configured" || cap.ReasonCode != "" || len(cap.AuthTypes) != 2 {
		t.Fatal("configured GitHub capability", cap)
	}
	var login accounts.Login
	call(configured, "POST", gitPath+"/oauth-logins", `{"alias":"GitHub"}`, "m03-oauth-configured", "", 201, &login)
	if login.Status != "pending" || !strings.HasPrefix(login.URL, "https://github.com/login/oauth/authorize?") {
		t.Fatal("GitHub start did not issue a pending browser authorization")
	}
	var poll accounts.Login
	call(configured, "GET", gitPath+"/oauth-logins/"+login.ID, "", "", "", 200, &poll)
	if poll.ID != login.ID || poll.Status != "pending" || poll.URL != "" {
		t.Fatal("OAuth status exposed the authorization URL")
	}
	const modelPath = "/v1/credential-accounts/model/codex"
	for _, model := range []string{"codex", "claude", "antigravity"} {
		call(s, "GET", "/v1/credential-accounts/model/"+model+"/capabilities", "", "", "", 200, &cap)
		if cap.AuthTypes[0] != accounts.APIKey || cap.BrowserLogin != "guest" || cap.ManagedSubscription == "" {
			t.Fatal("model provider capability missing", model)
		}
	}
	var model accounts.Metadata
	call(s, "POST", modelPath, `{"alias":"Model","token":"fixture-material-model"}`, "m03-model-add", "", 201, &model)
	if model.Status != "configured" || model.Version != 1 {
		t.Fatal("stored model key has incorrect state")
	}
	expired := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	call(s, "PUT", modelPath+"/"+model.ID, `{"alias":"Model","token":"fixture-material-expired","expires_at":"`+expired+`"}`,
		"m03-model-expire", `"1"`, 200, &model)
	const installation = "/v1/credential-account-selections/model/codex"
	body := `{"mode":"account","account_id":"` + model.ID + `","revision":0}`
	call(s, "PUT", installation, body, "m03-model-select", "", 200, nil)
	var selection accounts.SelectionView
	call(s, "GET", "/v1/machines/machine/credential-account-selections/model/codex", "", "", "", 200, &selection)
	if selection.Mode != "inherit" || selection.Effective.Source != "default" || selection.Effective.Account == nil || selection.Effective.Account.Status != "expired" {
		t.Fatal("machine selection did not report an expired inherited account")
	}
	const trustPath = "/v1/machines/machine/environment/host-bound-trust"
	var trust hostBoundTrustStatus
	call(s, "GET", trustPath, "", "", "", 200, &trust)
	if trust.Status != "not_configured" {
		t.Fatal("machine without a host-bound secret had wrong trust state", trust.Status)
	}
	const secretPath = "/v1/environment/secret/global/TOKEN"
	call(s, "PUT", secretPath, `{"value":"fixture-material-v1","domains":["selected.example.test"],"replace_in":["headers"]}`,
		"m03-secret-add", `"1"`, 200, nil)
	call(s, "GET", trustPath, "", "", "", 200, &trust)
	if trust.Status != "execution_required" {
		t.Fatal("stopped machine had wrong trust state", trust.Status)
	}
	assertPlan := func(value string, bound bool) string {
		t.Helper()
		resolved, err := s.environmentStore().Resolve(ctx, "machine", nil)
		if err != nil {
			t.Fatal(err)
		}
		if !bound {
			if len(resolved.HostBound) != 0 || resolved.Values["TOKEN"] != value {
				t.Fatal("ordinary Secret did not resolve")
			}
			return ""
		}
		if len(resolved.HostBound) != 1 || resolved.Values["TOKEN"] == value || !strings.HasPrefix(resolved.Values["TOKEN"], "SMOLVM_SECRET_") {
			t.Fatal("host-bound Secret did not resolve to its placeholder")
		}
		ref := resolved.HostBound[0]
		raw, err := environment.New(db, state).Secrets.Open(ref.Ref)
		defer clear(raw)
		if err != nil || string(raw) != value || strings.Join(ref.Domains, ",") != "selected.example.test" || strings.Join(ref.ReplaceIn, ",") != "headers" {
			t.Fatal("host-bound route had wrong credential version or delivery settings")
		}
		return ref.Placeholder
	}
	placeholder := assertPlan("fixture-material-v1", true)
	rotate := `{"value":"fixture-material-v2","preserve_host_bound":true}`
	call(s, "PUT", secretPath, rotate, "m03-secret-rotate", `"2"`, 200, nil)
	call(s, "PUT", secretPath, rotate, "m03-secret-rotate", `"2"`, 200, nil)
	if assertPlan("fixture-material-v2", true) != placeholder {
		t.Fatal("rotation changed the stable placeholder")
	}
	call(s, "PUT", secretPath, `{"value":"fixture-material-v3"}`, "m03-secret-plain", `"3"`, 200, nil)
	assertPlan("fixture-material-v3", false)
	call(s, "GET", trustPath, "", "", "", 200, &trust)
	if trust.Status != "not_configured" {
		t.Fatal("full API update did not remove host-bound delivery")
	}
}
