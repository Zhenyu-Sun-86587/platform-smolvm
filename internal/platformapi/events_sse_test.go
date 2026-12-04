package platformapi

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"io"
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

type sseFrame struct {
	id    string
	event string
	data  string
}

func readSSEUntil(t *testing.T, r io.Reader, match func(sseFrame) bool) []sseFrame {
	t.Helper()
	scanner := bufio.NewScanner(r)
	var frames []sseFrame
	var cur sseFrame
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			if cur.id != "" || cur.event != "" || cur.data != "" {
				frames = append(frames, cur)
				hit := match(cur)
				cur = sseFrame{}
				if hit {
					return frames
				}
			}
		case strings.HasPrefix(line, ":"):
			// heartbeat comment
		case strings.HasPrefix(line, "id: "):
			cur.id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "event: "):
			cur.event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			cur.data = strings.TrimPrefix(line, "data: ")
		}
	}
	return frames
}

func newTestAPIServer(t *testing.T) (*Server, *registry.Store, auth.Principal, string) {
	t.Helper()
	ctx := context.Background()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	e := lifecycle.New(db, rt.NewResolver(nil, nil), config.Defaults())
	s := New(e, &snapshots.Catalog{DB: db}, nil)
	p, err := s.Auth.Bootstrap(ctx, "owner", "a-test-password")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, token, err := s.Auth.IssueTokenTx(ctx, tx, p, "manage-token", auth.Scope{Access: auth.AccessManage}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(context.Background(), tx); err != nil {
		t.Fatal(err)
	}
	return s, db, p, token
}

func issueScopedToken(t *testing.T, s *Server, db *registry.Store, p auth.Principal, name string, scope auth.Scope) string {
	t.Helper()
	tx, err := db.DB().BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, tok, err := s.Auth.IssueTokenTx(context.Background(), tx, p, name, scope, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(context.Background(), tx); err != nil {
		t.Fatal(err)
	}
	return tok
}

func appendTestEvent(t *testing.T, db *registry.Store, kind, machineID, opID string, payload any) {
	t.Helper()
	tx, err := db.DB().BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := registry.AppendEvent(context.Background(), tx, kind, machineID, opID, payload, false); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(context.Background(), tx); err != nil {
		t.Fatal(err)
	}
}

func TestEventsSSEStreamsLiveAndReplaysLastEventID(t *testing.T) {
	s, db, owner, manageToken := newTestAPIServer(t)
	ctx := context.Background()
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "t_sse", Name: "sse", Version: 1, ImageDigest: "sha256:" + strings.Repeat("b", 64)}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, `
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES ('m_111111111111','m1','t_sse',1,1,'running','{}','{}',0), ('m_222222222222','m2','t_sse',1,1,'running','{}','{}',0)`); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.mux)
	defer ts.Close()

	// Seed two events on different machines plus an admin auth event.
	appendTestEvent(t, db, "machine", "m_111111111111", "", map[string]string{"state": "starting"})
	appendTestEvent(t, db, "machine", "m_222222222222", "", map[string]string{"state": "starting"})
	appendTestEvent(t, db, "auth", "", "", map[string]string{"action": "token_issued", "credential_id": "c1"})

	// 1. Tunnel-scoped token must be rejected on /v1/events.
	fixtureOwnsMachines(t, db, "m_111111111111", "m_222222222222")
	tunnelToken := issueScopedToken(t, s, db, owner, "tunnel", auth.Scope{Access: auth.AccessTunnel, MachineID: "m_111111111111"})
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+tunnelToken)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("tunnel token on /v1/events = %d, want 403", resp.StatusCode)
	}

	// 2. Live stream receives initial events and live appended event while open.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+manageToken)
	resp, err = ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		_ = resp.Body.Close()
		t.Fatalf("unexpected SSE status=%d content-type=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	framesCh := make(chan []sseFrame, 1)
	go func() {
		framesCh <- readSSEUntil(t, resp.Body, func(f sseFrame) bool {
			return f.event == "machine" && strings.Contains(f.data, `"running"`)
		})
	}()

	// Emit a live event while the stream is active to prove live delivery.
	time.Sleep(50 * time.Millisecond)
	appendTestEvent(t, db, "machine", "m_111111111111", "", map[string]string{"state": "running"})

	var frames []sseFrame
	select {
	case frames = <-framesCh:
	case <-ctx.Done():
		_ = resp.Body.Close()
		t.Fatal("timed out waiting for live SSE event delivery")
	}
	cancel()
	_ = resp.Body.Close()
	if len(frames) < 4 {
		t.Fatalf("got %d SSE frames, want at least 4: %+v", len(frames), frames)
	}
	liveFrame := frames[len(frames)-1]
	prevFrame := frames[len(frames)-2]
	if liveFrame.event != "machine" || !strings.Contains(liveFrame.data, `"running"`) {
		t.Fatalf("unexpected live SSE frame: %+v", liveFrame)
	}

	// 3. Reconnect with Last-Event-ID replays strictly newer events (no duplicates).
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	req2, _ := http.NewRequestWithContext(ctx2, http.MethodGet, ts.URL+"/v1/events", nil)
	req2.Header.Set("Authorization", "Bearer "+manageToken)
	req2.Header.Set("Last-Event-ID", prevFrame.id)
	resp2, err := ts.Client().Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	replayed := readSSEUntil(t, resp2.Body, func(f sseFrame) bool { return f.id == liveFrame.id })
	cancel2()
	_ = resp2.Body.Close()
	if len(replayed) != 1 || replayed[0].id != liveFrame.id {
		t.Fatalf("Last-Event-ID replay got %+v, want only frame id %s", replayed, liveFrame.id)
	}

	// A disconnected reader drains more than a full page from its durable cursor
	// without requiring another writer to wake the last partial page.
	if err := db.Write(t.Context(), func(tx *sql.Tx) error {
		for n := range 205 {
			if err := registry.AppendEvent(t.Context(), tx, "machine", "m_222222222222", "", map[string]int{"replay_item": n}, false); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	replayCtx, closeReplay := context.WithTimeout(t.Context(), 5*time.Second)
	defer closeReplay()
	reconnect, _ := http.NewRequestWithContext(replayCtx, http.MethodGet, ts.URL+"/v1/events", nil)
	reconnect.Header.Set("Authorization", "Bearer "+manageToken)
	reconnect.Header.Set("Last-Event-ID", liveFrame.id)
	long, err := ts.Client().Do(reconnect)
	if err != nil {
		t.Fatal(err)
	}
	backlog := readSSEUntil(t, long.Body, func(f sseFrame) bool { return strings.Contains(f.data, `"replay_item":204`) })
	closeReplay()
	long.Body.Close()
	if len(backlog) != 205 {
		t.Fatalf("cursor replay drained %d of 205 rows", len(backlog))
	}

	// 4. Machine-scoped read token sees only its machine's events (never m2 or admin auth).
	m1Token := issueScopedToken(t, s, db, owner, "m1-read", auth.Scope{Access: auth.AccessRead, MachineID: "m_111111111111"})
	ctx3, cancel3 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel3()
	req3, _ := http.NewRequestWithContext(ctx3, http.MethodGet, ts.URL+"/v1/events", nil)
	req3.Header.Set("Authorization", "Bearer "+m1Token)
	resp3, err := ts.Client().Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	scoped := readSSEUntil(t, resp3.Body, func(f sseFrame) bool { return f.id == liveFrame.id })
	cancel3()
	_ = resp3.Body.Close()
	if len(scoped) != 2 {
		t.Fatalf("m1-scoped SSE got %d frames, want 2: %+v", len(scoped), scoped)
	}
	for _, f := range scoped {
		if strings.Contains(f.data, `"m_222222222222"`) || f.event == "auth" {
			t.Fatalf("m1-scoped token leaked out-of-scope event: %+v", f)
		}
	}
}

func TestDailyOperationLifecycleAPIGoldenPath(t *testing.T) {
	s, db, owner, manageToken := newTestAPIServer(t)
	ctx := context.Background()
	ctl, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTemplate(ctx, registry.Template{
		ID: "t_daily", Name: "daily", Version: 1, ImageDigest: "sha256:" + strings.Repeat("a", 64),
	}); err != nil {
		t.Fatal(err)
	}

	do := func(method, path, token, body, idem string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		if ctl.ControlEpoch != "" {
			r.Header.Set("If-Control-Epoch", ctl.ControlEpoch)
		}
		if idem != "" {
			r.Header.Set("Idempotency-Key", idem)
		}
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, r)
		return w
	}

	// 1. List templates returns our template.
	if w := do(http.MethodGet, "/v1/templates", manageToken, "", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"t_daily"`) {
		t.Fatalf("GET /v1/templates = %d %s", w.Code, w.Body.String())
	}

	// 2. Read-only token cannot create a machine.
	readToken := issueScopedToken(t, s, db, owner, "reader", auth.Scope{Access: auth.AccessRead})
	if w := do(http.MethodPost, "/v1/machines", readToken, `{"name":"ro-denied","template_id":"t_daily","start":false}`, "ro-1"); w.Code != http.StatusForbidden {
		t.Fatalf("read-only create = %d %s, want 403", w.Code, w.Body.String())
	}

	// 3. Create machine and verify idempotent replay returns identical operation_id & machine_id.
	createBody := `{"name":"daily-box","template_id":"t_daily","start":false}`
	w1 := do(http.MethodPost, "/v1/machines", manageToken, createBody, "daily-create-1")
	if w1.Code != http.StatusAccepted {
		t.Fatalf("POST /v1/machines = %d %s", w1.Code, w1.Body.String())
	}
	var op1 struct {
		OperationID string `json:"operation_id"`
		MachineID   string `json:"machine_id"`
	}
	if err := json.Unmarshal(w1.Body.Bytes(), &op1); err != nil || op1.OperationID == "" || op1.MachineID == "" {
		t.Fatalf("unexpected create response: %s (%v)", w1.Body.String(), err)
	}
	w2 := do(http.MethodPost, "/v1/machines", manageToken, createBody, "daily-create-1")
	var op2 struct {
		OperationID string `json:"operation_id"`
		MachineID   string `json:"machine_id"`
	}
	if err := json.Unmarshal(w2.Body.Bytes(), &op2); err != nil || op2 != op1 {
		t.Fatalf("idempotent replay diverged: %+v vs %+v (status %d)", op2, op1, w2.Code)
	}

	// 4. GET operation and GET machine return consistent state; unknown machine returns 404.
	if w := do(http.MethodGet, "/v1/operations/"+op1.OperationID, manageToken, "", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), op1.OperationID) {
		t.Fatalf("GET /v1/operations/%s = %d %s", op1.OperationID, w.Code, w.Body.String())
	}
	if w := do(http.MethodGet, "/v1/machines/"+op1.MachineID, manageToken, "", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"daily-box"`) {
		t.Fatalf("GET /v1/machines/%s = %d %s", op1.MachineID, w.Code, w.Body.String())
	}
	if w := do(http.MethodGet, "/v1/machines/m_does_not_exist", manageToken, "", ""); w.Code != http.StatusNotFound {
		t.Fatalf("GET unknown machine = %d, want 404", w.Code)
	}
}
