package platformapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func TestWarmPoolEndpoint(t *testing.T) {
	ctx := context.Background()
	s, db, owner, token := newTestAPIServer(t)

	// Empty warm pool config returns an empty list with 200.
	req := httptest.NewRequest(http.MethodGet, "/v1/warm-pool", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /v1/warm-pool empty = %d %s", w.Code, w.Body.String())
	}
	var emptyResp struct {
		Items []warmPoolStatus `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &emptyResp); err != nil || len(emptyResp.Items) != 0 {
		t.Fatalf("expected 0 warm pool items, got %+v err=%v", emptyResp, err)
	}

	// Register template + runtime bundle + runtime instance + warm pool profile + slot.
	tpl := registry.Template{
		ID:          "tpl_warm",
		Name:        "debian-system",
		Version:     1,
		ImageDigest: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		Spec:        json.RawMessage(`{"boot_mode":"system","managed_ssh":true}`),
	}
	if err := db.EnsureTemplate(ctx, tpl); err != nil {
		t.Fatal(err)
	}
	route := rt.BundleRoute{WorkerID: registry.LocalWorkerID, InstanceID: "serve-warm", LocalInstanceID: "serve-warm", BundleID: "bundle-warm"}
	if err := db.RegisterRuntime(ctx, route, "/run/serve-warm.sock", json.RawMessage(`{"contracts":{"state_reader_id":"reader"}}`)); err != nil {
		t.Fatal(err)
	}

	profile := config.WarmPoolProfile{
		TemplateID:        tpl.ID,
		RuntimeInstanceID: route.InstanceID,
		CPUCount:          2,
		MemoryMiB:         2048,
	}
	s.Config.WarmPool = []config.WarmPoolProfile{profile}

	var installation string
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT installation_id FROM meta WHERE id=1`).Scan(&installation); err != nil {
		t.Fatal(err)
	}
	slot := warmPoolPrefix(installation, profile, route, tpl.ImageDigest)
	if _, err := db.DB().ExecContext(ctx, `INSERT INTO warm_pool_slots(name,route_json,launch_json,ready_incarnation,claimed_operation,ready_proof)
		VALUES(?,?,?,?,?,?)`, slot, string(lifecycle.JSON(route)), "{}", "inc-ready-1", "", `{"preparation_ms":1450}`); err != nil {
		t.Fatal(err)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/warm-pool", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /v1/warm-pool populated = %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Items []warmPoolStatus `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 1 || resp.Items[0].Status != "ready" || resp.Items[0].ReadySlots != 1 || resp.Items[0].TemplateName != "debian-system" {
		t.Fatalf("unexpected warm pool status: %+v", resp.Items)
	}
	if resp.Items[0].PreparationMS == nil || *resp.Items[0].PreparationMS != 1450 {
		t.Fatalf("expected preparation_ms=1450, got %+v", resp.Items[0].PreparationMS)
	}

	// Non-admin token cannot drain or warm the pool.
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, readerToken, err := s.Auth.IssueTokenTx(ctx, tx, owner, "warm-reader", auth.Scope{Access: auth.AccessRead}, nil)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/warm-pool/drain", bytes.NewBufferString(`{}`))
	req.Header.Set("Authorization", "Bearer "+readerToken)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("non-admin POST /v1/warm-pool/drain = %d %s, want 403", w.Code, w.Body.String())
	}

	// Admin drain marks unclaimed slot @draining and pauses profile.
	req = httptest.NewRequest(http.MethodPost, "/v1/warm-pool/drain", bytes.NewBufferString(`{"template_id":"tpl_warm","runtime_instance_id":"serve-warm"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST /v1/warm-pool/drain = %d %s", w.Code, w.Body.String())
	}
	var actionResp struct {
		Items   []warmPoolStatus `json:"items"`
		Matched int              `json:"matched"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &actionResp); err != nil {
		t.Fatal(err)
	}
	if actionResp.Matched != 1 || len(actionResp.Items) != 1 || actionResp.Items[0].Status != "draining" || actionResp.Items[0].DrainingSlots != 1 || actionResp.Items[0].ReadySlots != 0 {
		t.Fatalf("unexpected drain response: %+v", actionResp)
	}
	if !s.IsWarmPoolPaused(profile) {
		t.Fatalf("expected warm pool profile to be paused after drain")
	}

	// Once the worker retires the draining slot, paused status reports reclaimed (not warming).
	if _, err := db.DB().ExecContext(ctx, `UPDATE warm_pool_slots SET claimed_operation='@retired' WHERE name=?`, slot); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/warm-pool", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /v1/warm-pool reclaimed = %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 1 || resp.Items[0].Status != "reclaimed" || resp.Items[0].WarmingSlots != 0 || resp.Items[0].DrainingSlots != 0 {
		t.Fatalf("expected reclaimed status with 0 slots, got %+v", resp.Items)
	}

	// Admin warm unpauses profile and moves status out of reclaimed.
	req = httptest.NewRequest(http.MethodPost, "/v1/warm-pool/warm", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST /v1/warm-pool/warm = %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &actionResp); err != nil {
		t.Fatal(err)
	}
	if actionResp.Matched != 1 || len(actionResp.Items) != 1 || actionResp.Items[0].Status != "idle" {
		t.Fatalf("unexpected warm response: %+v", actionResp)
	}
	if s.IsWarmPoolPaused(profile) {
		t.Fatalf("expected warm pool profile to be unpaused after warm")
	}
}
