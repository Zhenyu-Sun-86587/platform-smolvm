package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sandbox-platform/internal/agents"
	"sandbox-platform/internal/agentsindex"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func TestBoxdAgentRunHistoryFromHibernatedMachine(t *testing.T) {
	f := newM12StorageFixture(t)
	ctx := t.Context()
	if _, err := f.DB.DB().ExecContext(ctx, "UPDATE runtime_bindings SET power_state='hibernated' WHERE id='m12-binding'"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	since := now.Add(-time.Hour)
	for _, item := range []agentsindex.Summary{
		{ID: "matching", SessionID: "wanted", FinishedAt: since.Add(time.Minute), DurationMS: time.Minute.Milliseconds()},
		{ID: "started-too-early", SessionID: "wanted", FinishedAt: now, DurationMS: (2 * time.Hour).Milliseconds()},
		{ID: "other-session", SessionID: "other", FinishedAt: now},
		{ID: "expired", SessionID: "wanted", FinishedAt: now.Add(-31 * 24 * time.Hour)},
	} {
		item.MachineID = m12TestMachine
		if _, err := f.DB.DB().ExecContext(ctx, `INSERT INTO agent_run_summaries(id,machine_id,finished_at,document) VALUES (?,?,?,?)`,
			item.ID, item.MachineID, item.FinishedAt.UnixMilli(), lifecycle.JSON(item)); err != nil {
			t.Fatal(err)
		}
	}
	var result struct{ Items []agentsindex.Summary }
	const path = "/v1/agent-runs?session_id=wanted"
	f.request("GET", path+"&since="+url.QueryEscape(since.Format(time.RFC3339)), "", "", f.readToken, 0, 200, &result)
	if len(result.Items) != 1 || result.Items[0].ID != "matching" {
		t.Fatalf("unexpected filtered history: %+v", result.Items)
	}
	f.request("GET", path, "", "", f.readToken, 0, 200, &result)
	if len(result.Items) != 2 {
		t.Fatalf("expired or unrelated summary returned: %+v", result.Items)
	}
	f.request("GET", path+"&since=invalid", "", "", f.readToken, 0, 400, nil)
	machine, err := f.DB.GetMachine(ctx, m12TestMachine)
	if err != nil || machine.CurrentBinding == nil || machine.CurrentBinding.PowerState != registry.PowerHibernated {
		t.Fatalf("history changed machine state: %+v, %v", machine.CurrentBinding, err)
	}
	var operations int
	if err := f.DB.ReadDB().QueryRowContext(ctx, "SELECT count(*) FROM operations").Scan(&operations); err != nil || operations != 0 {
		t.Fatalf("history scheduled lifecycle work: %d, %v", operations, err)
	}
}

type boxdAgentEventsGuest struct {
	m12TestAdapter
	rt.NativeGuestControl
	mu      sync.Mutex
	last    uint64
	changed chan struct{}
	waiting chan struct{}
	calls   atomic.Uint64
}

func (g *boxdAgentEventsGuest) publish(last uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.last = last
	close(g.changed)
	g.changed = make(chan struct{})
}

func (g *boxdAgentEventsGuest) GuestExec(ctx context.Context, ref rt.ExecutionRef, req rt.ExecRequest) (rt.ExecResult, error) {
	var input agents.Request
	if err := json.Unmarshal([]byte(req.Stdin), &input); err != nil {
		return rt.ExecResult{}, err
	}
	if input.Method != "events" || input.SessionID != "a_events" || input.OwnerEpoch != "owner-epoch" || ref.ExecutionEpoch != 1 {
		return rt.ExecResult{}, fmt.Errorf("invalid session execution: %+v %+v", input, ref)
	}
	g.calls.Add(1)
	g.mu.Lock()
	last, changed := g.last, g.changed
	g.mu.Unlock()
	if input.AfterSeq >= last && input.WaitMillis > 0 {
		g.waiting <- struct{}{}
		select {
		case <-ctx.Done():
			return rt.ExecResult{}, ctx.Err()
		case <-changed:
		}
		g.mu.Lock()
		last = g.last
		g.mu.Unlock()
	}
	page := &agents.EventPage{RetainedFrom: 5, LastSeq: last, ResumeAfter: input.AfterSeq}
	if input.AfterSeq < 4 {
		page.Gap, page.ResumeAfter = true, 4
	}
	for seq := page.ResumeAfter + 1; seq <= last; seq++ {
		page.Events = append(page.Events, agents.Event{Seq: seq, Type: "message.delta"})
		page.ResumeAfter = seq
	}
	return rt.ExecResult{Stdout: lifecycle.JSON(agents.Response{EventPage: page})}, nil
}

func TestBoxdAgentEventStreamOrderGapCancelAndScope(t *testing.T) {
	guest := &boxdAgentEventsGuest{changed: make(chan struct{}), waiting: make(chan struct{}, 8)}
	f := newM12StorageFixture(t, guest)
	if _, err := f.DB.DB().Exec("UPDATE runtime_bindings SET power_state='running' WHERE id='m12-binding'"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	principal, err := f.Auth.Authenticate(ctx, f.readToken)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	now := time.Now()
	err = agentsindex.Insert(ctx, tx, agentsindex.Record{Session: agentsindex.Session{
		ID: "a_events", MachineID: m12TestMachine, BindingGeneration: 1, ExecutionEpoch: 1,
		Harness: "codex", State: "running", CreatedAt: now, UpdatedAt: now,
	}, PrincipalID: principal.ID, BindingID: "m12-binding", OwnerEpoch: "owner-epoch"})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(f.Server)
	defer srv.Close()
	open := func(ctx context.Context, after int, token string, status int) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/v1/agents/a_events/events?after_seq=%d", srv.URL, after), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = f.ManagementHost()
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", agentEventStreamType)
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != status {
			res.Body.Close()
			t.Fatalf("unexpected HTTP status %d, want %d", res.StatusCode, status)
		}
		return res
	}
	open(ctx, 1, "wrong-token", 401).Body.Close()
	if guest.calls.Load() != 0 {
		t.Fatal("unauthorized request reached the Guest")
	}
	guest.publish(5)
	watch, stop := context.WithCancel(ctx)
	defer stop()
	connection := open(watch, 1, f.readToken, 200)
	defer connection.Body.Close()
	if connection.Header.Get("Content-Type") != agentEventStreamType {
		t.Fatal(connection.Header)
	}
	decoder := json.NewDecoder(connection.Body)
	read := func(dec *json.Decoder, seq uint64) agentEventPage {
		t.Helper()
		var page agentEventPage
		if err := dec.Decode(&page); err != nil || len(page.Items) != 1 || page.Items[0].Seq != seq || page.Next != seq {
			t.Fatalf("expected seq %d, got %+v, %v", seq, page, err)
		}
		return page
	}
	if page := read(decoder, 5); !page.Gap || page.Resume != 4 {
		t.Fatalf("invalid gap: %+v", page)
	}
	select {
	case <-guest.waiting:
	case <-ctx.Done():
		t.Fatal("event connection did not start a blocking read")
	}
	select {
	case <-guest.waiting:
		t.Fatal("idle event connection repeatedly called the Guest")
	case <-time.After(450 * time.Millisecond):
	}
	if got := guest.calls.Load(); got != 2 {
		t.Fatalf("initial read and one blocking read expected, got %d", got)
	}
	guest.publish(6)
	read(decoder, 6)
	stop()
	if err := decoder.Decode(new(agentEventPage)); err == nil {
		t.Fatal("cancelled observation still readable")
	}
	guest.publish(7)
	next := open(ctx, 6, f.readToken, 200)
	defer next.Body.Close()
	if page := read(json.NewDecoder(next.Body), 7); page.Gap {
		t.Fatalf("unexpected gap on reconnect: %+v", page)
	}
	// A credential revoked during the connection must not reveal the next event.
	if _, err := f.DB.DB().Exec("UPDATE credentials SET revoked_at=? WHERE id=?", time.Now().UnixMilli(), principal.CredentialID); err != nil {
		t.Fatal(err)
	}
	var failed agentEventPage
	if err := json.NewDecoder(next.Body).Decode(&failed); err != nil || failed.Error == nil ||
		failed.Error.Status != 401 || failed.Error.Code != "UNAUTHENTICATED" || len(failed.Items) != 0 {
		t.Fatalf("revocation did not terminate with a permission frame: %+v, %v", failed, err)
	}
}

func TestAgentEventStreamHTTP2RevocationAndCancelBoundary(t *testing.T) {
	guest := &boxdAgentEventsGuest{changed: make(chan struct{}), waiting: make(chan struct{}, 8)}
	f := newM12StorageFixture(t, guest)
	if _, err := f.DB.DB().Exec("UPDATE runtime_bindings SET power_state='running' WHERE id='m12-binding'"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	principal, err := f.Auth.Authenticate(ctx, f.readToken)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	now := time.Now()
	if err := agentsindex.Insert(ctx, tx, agentsindex.Record{Session: agentsindex.Session{
		ID: "a_events", MachineID: m12TestMachine, BindingGeneration: 1, ExecutionEpoch: 1,
		Harness: "codex", State: "running", CreatedAt: now, UpdatedAt: now,
	}, PrincipalID: principal.ID, BindingID: "m12-binding", OwnerEpoch: "owner-epoch"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(f.Server)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	guest.publish(5)
	// Hammer rapid HTTP/2 stream open + immediate cancel to exercise AfterFunc vs handler return.
	for i := 0; i < 8; i++ {
		reqCtx, reqCancel := context.WithCancel(ctx)
		req, err := http.NewRequestWithContext(reqCtx, "GET", srv.URL+"/v1/agents/a_events/events?after_seq=0", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = f.ManagementHost()
		req.Header.Set("Authorization", "Bearer "+f.readToken)
		req.Header.Set("Accept", agentEventStreamType)
		res, err := srv.Client().Do(req)
		if err != nil {
			reqCancel()
			t.Fatal(err)
		}
		if res.ProtoMajor != 2 {
			res.Body.Close()
			reqCancel()
			t.Fatalf("expected HTTP/2, got %s", res.Proto)
		}
		var page agentEventPage
		_ = json.NewDecoder(res.Body).Decode(&page)
		reqCancel()
		res.Body.Close()
	}

	// Open a live HTTP/2 stream, revoke credential, and notify authorization watch.
	req, err := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v1/agents/a_events/events?after_seq=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = f.ManagementHost()
	req.Header.Set("Authorization", "Bearer "+f.readToken)
	req.Header.Set("Accept", agentEventStreamType)
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.ProtoMajor != 2 || res.StatusCode != 200 {
		t.Fatalf("unexpected HTTP/2 response: proto=%s status=%d", res.Proto, res.StatusCode)
	}
	dec := json.NewDecoder(res.Body)
	var first agentEventPage
	if err := dec.Decode(&first); err != nil || first.Next != 5 {
		t.Fatalf("first HTTP/2 page: %+v %v", first, err)
	}
	if _, err := f.DB.DB().Exec("UPDATE credentials SET revoked_at=? WHERE id=?", time.Now().UnixMilli(), principal.CredentialID); err != nil {
		t.Fatal(err)
	}
	f.DB.Notify("authorization")
	var failed agentEventPage
	if err := dec.Decode(&failed); err != nil || failed.Error == nil || failed.Error.Status != 401 {
		t.Fatalf("HTTP/2 revocation frame: %+v %v", failed, err)
	}
}

type boxdAgentInterruptGuest struct {
	m12TestAdapter
	rt.NativeGuestControl
	active   string
	requests []agents.Request
}

func (g *boxdAgentInterruptGuest) GuestExec(_ context.Context, ref rt.ExecutionRef, req rt.ExecRequest) (rt.ExecResult, error) {
	var input agents.Request
	if err := json.Unmarshal([]byte(req.Stdin), &input); err != nil {
		return rt.ExecResult{}, err
	}
	if input.SessionID != "a_interrupt" || input.OwnerEpoch != "owner-epoch" || ref.ExecutionEpoch != 1 {
		return rt.ExecResult{}, fmt.Errorf("invalid session execution: %+v %+v", input, ref)
	}
	var response agents.Response
	switch input.Method {
	case "status":
		response.Session = &agents.Session{ID: input.SessionID, MachineID: m12TestMachine, OwnerEpoch: input.OwnerEpoch,
			ExecutionEpoch: 1, ActiveTurn: g.active, State: "running", UpdatedAt: time.Now()}
	case "turn":
		response.Turn = &agents.Turn{ID: input.TurnID, MessageIDs: []string{"msg_" + input.TurnID}}
	case "summaries":
	case "interrupt":
		if input.TurnID != "" && input.TurnID != g.active ||
			input.ExpectedActiveTurn != nil && *input.ExpectedActiveTurn != g.active {
			response.Error = &agents.RPCError{Code: "NOT_FOUND", Message: "specified turn is not active"}
		} else {
			g.requests = append(g.requests, input)
		}
	default:
		return rt.ExecResult{}, fmt.Errorf("unexpected Agent RPC %q", input.Method)
	}
	return rt.ExecResult{Stdout: lifecycle.JSON(response)}, nil
}

func TestBoxdAgentInterruptHTTPOwnershipAndReplay(t *testing.T) {
	guest := &boxdAgentInterruptGuest{active: "turn_2"}
	f := newM12StorageFixture(t, guest)
	ctx := t.Context()
	if _, err := f.DB.DB().Exec("UPDATE runtime_bindings SET power_state='running' WHERE id='m12-binding'"); err != nil {
		t.Fatal(err)
	}
	sender, err := f.Auth.Authenticate(ctx, f.manageToken)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := f.Auth.Bootstrap(ctx, "owner", "storage-test-fixture")
	if err != nil {
		t.Fatal(err)
	}
	anotherCredential := issueScopedToken(t, f.Server, f.DB, owner, "other-agent-interrupt", auth.Scope{Access: auth.AccessManage, MachineID: m12TestMachine})
	db, now := f.DB.DB(), time.Now()
	commit := func(fn func(*sql.Tx) error) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := fn(tx); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	row := agentsindex.Record{Session: agentsindex.Session{
		ID: "a_interrupt", MachineID: m12TestMachine, BindingGeneration: 1, ExecutionEpoch: 1,
		Harness: "codex", State: "running", CreatedAt: now, UpdatedAt: now,
	}, PrincipalID: sender.ID, BindingID: "m12-binding", OwnerEpoch: "owner-epoch"}
	commit(func(tx *sql.Tx) error { return agentsindex.Insert(ctx, tx, row) })
	for _, turn := range []string{"turn_1", "turn_2", ""} {
		in := agentsindex.Inbox{SessionID: row.ID, PrincipalID: sender.ID, CredentialID: sender.CredentialID, ControlEpoch: f.epoch,
			Fingerprint: "fingerprint-" + turn, State: "pending", Ciphertext: []byte("test"),
			Message: agentsindex.Message{RequestID: "req_" + turn, QueueState: "pending", AcceptedAt: now}}
		commit(func(tx *sql.Tx) error {
			_, err := agentsindex.Reserve(ctx, tx, in)
			return err
		})
		if turn != "" {
			if claimed, err := f.agentIndex().Claim(ctx, in); err != nil || !claimed {
				t.Fatalf("test send claim %v, %v", claimed, err)
			}
			in.State = "sending"
			in.ID, in.TargetTurnID, in.QueueState = "msg_"+turn, turn, "delivered"
			if err := f.agentIndex().Complete(ctx, in, in.Message); err != nil {
				t.Fatal(err)
			}
		}
	}
	const path = "/v1/agents/a_interrupt/interrupt"
	f.request("POST", path, "{}", "readonly", f.readToken, 0, 403, nil)
	f.request("POST", path, "{}", "other-credential", anotherCredential, 0, 403, nil)
	f.request("POST", path, `{"turn_id":"turn_1"}`, "finished-turn", f.manageToken, 0, 404, nil)
	f.request("POST", path, "{}", "current-turn", f.manageToken, 0, 200, nil)
	if len(guest.requests) != 1 || guest.requests[0].ExpectedActiveTurn == nil || *guest.requests[0].ExpectedActiveTurn != "turn_2" {
		t.Fatalf("wrong authorized target: %+v", guest.requests)
	}
	guest.active = "unrelated"
	f.request("POST", path, "{}", "current-turn", f.manageToken, 0, 200, nil)
	if len(guest.requests) != 1 {
		t.Fatal("replayed interruption reached a different turn")
	}
	guest.active = ""
	f.request("POST", path, `{"clear_queue":true}`, "clear-queue", f.manageToken, 0, 200, nil)
	receipt, err := f.agentIndex().Inbox(ctx, row.ID, "req_")
	if err != nil || !guest.requests[1].ClearQueue || receipt.QueueState != "cancelled" {
		t.Fatalf("clear queue receipt: %+v, %v", receipt, err)
	}
}
