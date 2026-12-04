package platformapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
)

func requireMachineSpecRoutes(t *testing.T, s *Server) {
	t.Helper()
	probe := httptest.NewRequest(http.MethodGet, "/v1/machines/probe/spec", nil)
	if _, pattern := s.mux.Handler(probe); pattern == "" {
		t.Skip("requires the shared Machine Spec API and migration registration")
	}
}

func TestMachineSpecApplyCASDryRunLabelsAndExpiry(t *testing.T) {
	ctx := context.Background()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(lifecycle.New(db, rt.NewResolver(nil, nil), config.Defaults()), &snapshots.Catalog{DB: db}, nil)
	requireMachineSpecRoutes(t, s)
	owner, err := s.Auth.Bootstrap(ctx, "owner", "spec-test-password")
	if err != nil {
		t.Fatal(err)
	}
	ctl, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, token, err := s.Auth.IssueTokenTx(ctx, tx, owner, "test", auth.Scope{Access: auth.AccessManage}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "t", Name: "template", Version: 1, ImageDigest: "sha256:image"}); err != nil {
		t.Fatal(err)
	}
	_, err = db.DB().ExecContext(ctx, `INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES ('legacy','legacy','t',1,0,'stopped','{"resources":{"cpu_count":1},"old_routing":{"keep":"true"}}','{}',0),
		('second','second','t',1,0,'stopped','{}','{}',0)`)
	if err != nil {
		t.Fatal(err)
	}
	fixtureOwnsMachines(t, db, "legacy", "second")
	call := func(method, path, body, key string, code int, into any) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("If-Control-Epoch", ctl.ControlEpoch)
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s = %d %s, expected %d", method, path, w.Code, w.Body.String(), code)
		}
		if into != nil {
			if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
				t.Fatal(err, w.Body.String())
			}
		}
		return w.Body.String()
	}
	const path = "/v1/machines/legacy/spec"
	const change = `{"expected_revision":0,"patch":{"labels":{"team":"blue","deploy":"yes"},"delete_after":{"seconds":90}}}`
	var plan machineSpecPlan
	call(http.MethodPost, path+"/plan", change, "", 200, &plan)
	if !plan.Applicable || len(plan.Changes) != 2 {
		t.Fatal(plan)
	}
	var writes int
	if err := db.ReadDB().QueryRowContext(ctx, "SELECT (SELECT count(*) FROM machine_specs)+(SELECT count(*) FROM idempotency)").Scan(&writes); err != nil || writes != 0 {
		t.Fatal("dry-run wrote state", writes, err)
	}
	var rejected machineSpecResult
	call(http.MethodPatch, path, `{"expected_revision":0,"patch":{"base":"other","labels":{"wrong":"yes"}}}`, "refused", 200, &rejected)
	if rejected.Status != "refused" || rejected.Spec.Revision != 0 || rejected.Spec.Current.Labels != nil {
		t.Fatal(rejected)
	}
	var applied machineSpecResult
	call(http.MethodPatch, path, change, "apply", 200, &applied)
	if applied.Status != "applied" || applied.Spec.Revision != 1 || applied.Spec.AdoptedAt == nil || applied.Spec.Created != nil || applied.Spec.DeleteAt == nil {
		t.Fatal(applied)
	}
	call(http.MethodPatch, path, change, "apply", 200, nil)
	call(http.MethodPatch, path, change, "stale", 409, nil)
	const labelsPath = "/v1/machines/legacy/labels"
	var labels machineLabelsView
	call(http.MethodPatch, labelsPath, `{"expected_revision":1,"set":{"team":"green"},"remove":["deploy"]}`, "labels", 200, &labels)
	if labels.Revision != 2 || labels.Labels["team"] != "green" || len(labels.Labels) != 1 {
		t.Fatal(labels)
	}
	matching := call(http.MethodGet, "/v1/machines?label=team&label=team%3Dgreen", "", "", 200, nil)
	if !strings.Contains(matching, `"machine_id":"legacy"`) || !strings.Contains(matching, `"delete_at":`) || strings.Contains(matching, `"machine_id":"second"`) {
		t.Fatal(matching)
	}
	const addPreview = `{"expected_revision":2,"set":{"env":"preview","gpu":"","obsolete":"yes"}}`
	call(http.MethodPatch, labelsPath, addPreview, "add-preview", 200, &labels)
	if labels.Revision != 3 || labels.Labels["team"] != "green" {
		t.Fatal(labels)
	}
	conflict := call(http.MethodPatch, labelsPath, `{"expected_revision":2,"remove":["team"]}`, "stale-labels", 409, nil)
	if !strings.Contains(conflict, `"code":"REVISION_CONFLICT"`) {
		t.Fatal(conflict)
	}
	call(http.MethodPatch, labelsPath, `{"expected_revision":3,"remove":["obsolete"]}`, "remove-obsolete", 200, nil)
	var refreshed machineView
	call(http.MethodGet, "/v1/machines/legacy", "", "", 200, &refreshed)
	if len(refreshed.Labels) != 3 || refreshed.Labels["team"] != "green" || refreshed.Labels["env"] != "preview" {
		t.Fatal(refreshed.Labels)
	}
	call(http.MethodPatch, "/v1/machines/second/labels", `{"expected_revision":0,"set":{"env":"preview","gpu":"yes"}}`, "second-preview", 200, nil)
	_, err = db.DB().ExecContext(ctx, `INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES ('env-only','env-only','t',1,0,'stopped','{}','{}',0), ('gpu-only','gpu-only','t',1,0,'stopped','{}','{}',0)`)
	if err != nil {
		t.Fatal(err)
	}
	fixtureOwnsMachines(t, db, "env-only", "gpu-only")
	call(http.MethodPatch, "/v1/machines/env-only/labels", `{"expected_revision":0,"set":{"env":"preview"}}`, "env-only", 200, nil)
	call(http.MethodPatch, "/v1/machines/gpu-only/labels", `{"expected_revision":0,"set":{"env":"production","gpu":""}}`, "gpu-only", 200, nil)
	const selectors = "/v1/machines?label=env%3Dpreview&label=gpu&limit=1"
	var page struct {
		Items      []machineView `json:"items"`
		NextCursor string        `json:"next_cursor"`
	}
	call(http.MethodGet, selectors, "", "", 200, &page)
	if len(page.Items) != 1 || page.Items[0].ID != "legacy" || page.NextCursor == "" {
		t.Fatal(page)
	}
	cursor := page.NextCursor
	page.NextCursor = ""
	call(http.MethodGet, selectors+"&cursor="+cursor, "", "", 200, &page)
	if len(page.Items) != 1 || page.Items[0].ID != "second" || page.NextCursor != "" {
		t.Fatal(page)
	}
	original, err := db.GetMachine(ctx, "legacy")
	if err != nil || !strings.Contains(string(original.Spec), `"old_routing":{"keep":"true"}`) {
		t.Fatal(original.Spec, err)
	}
	expiry := *applied.Spec.DeleteAt
	s.ReconcileMachineSpecs(ctx, expiry.Add(-time.Millisecond))
	pending, err := db.ListPending(ctx)
	if err != nil || len(pending) != 0 {
		t.Fatal(pending, err)
	}
	s.ReconcileMachineSpecs(ctx, expiry)
	s.ReconcileMachineSpecs(ctx, expiry.Add(time.Second))
	pending, err = db.ListPending(ctx)
	if err != nil || len(pending) != 1 || pending[0].Kind != "delete" || pending[0].MachineID != "legacy" {
		t.Fatal(pending, err)
	}
}

func TestMachineSpecPostCreateKeepsOriginalHistory(t *testing.T) {
	ctx := context.Background()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(lifecycle.New(db, rt.NewResolver(nil, nil), config.Defaults()), &snapshots.Catalog{DB: db}, nil)
	requireMachineSpecRoutes(t, s)
	p, err := s.Auth.Bootstrap(ctx, "owner", "spec-create-password")
	if err != nil {
		t.Fatal(err)
	}
	ctl, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "t", Name: "template", Version: 1, ImageDigest: "sha256:image"}); err != nil {
		t.Fatal(err)
	}
	// Invoke the same public route with a normal API token.
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, token, err := s.Auth.IssueTokenTx(ctx, tx, p, "create", auth.Scope{Access: auth.AccessManage}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/machines",
		strings.NewReader(`{"name":"created","spec":{"version":1,"base":"t","labels":{"team":"blue"},"size":{"cpu_count":2}}}`))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("If-Control-Epoch", ctl.ControlEpoch)
	r.Header.Set("Idempotency-Key", "create")
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, r)
	var op registry.Operation
	if err := json.Unmarshal(w.Body.Bytes(), &op); err != nil || w.Code != 202 {
		t.Fatal(w.Code, w.Body.String(), err)
	}
	product, err := db.GetMachineSpec(ctx, op.MachineID)
	if err != nil || product.Created == nil || product.Revision != 1 || product.Created.Labels["team"] != "blue" || product.Created.Size.CPUs != 2 {
		t.Fatal(product, err)
	}
	m, err := db.GetMachine(ctx, op.MachineID)
	if err != nil || strings.Contains(string(m.Spec), `"spec":`) || !strings.Contains(string(m.Spec), `"cpu_count":2`) {
		t.Fatal(m.Spec, err)
	}
}
