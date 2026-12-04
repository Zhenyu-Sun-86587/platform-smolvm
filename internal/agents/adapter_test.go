package agents

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type controlledApp struct {
	mu             sync.Mutex
	methods        []string
	nextTurn       int
	unknown        bool
	interruptReply *wirePacket
}

func fixtureAdapter(t *testing.T) (*adapter, *controlledApp) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "events"), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{SessionID: "sess", RequestID: "start", MachineID: "machine",
		OwnerEpoch: "owner", Harness: "codex", Cwd: dir, ExecutionEpoch: 1}
	a, err := newAdapter(t.Context(), dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	t.Cleanup(func() { w.Close(); r.Close() })
	a.app = &appServer{in: w, pending: map[string]chan wirePacket{}, done: make(chan struct{})}
	provider := &controlledApp{}
	a.state.Session.State, a.state.Session.ProviderSessionID, a.midTurn, a.maxSteps = "idle", "codex-thread", true, true
	go provider.read(t, r, a.app)
	return a, provider
}

func (p *controlledApp) read(t *testing.T, pipe io.Reader, app *appServer) {
	source := bufio.NewScanner(pipe)
	for source.Scan() {
		var frame wirePacket
		if err := json.Unmarshal(source.Bytes(), &frame); err != nil {
			t.Error(err)
			return
		}
		p.mu.Lock()
		p.methods = append(p.methods, frame.Method)
		result := json.RawMessage("{}")
		switch frame.Method {
		case "turn/start":
			p.nextTurn++
			result = json.RawMessage(fmt.Sprintf(`{"turn":{"id":"provider_%d"}}`, p.nextTurn))
		case "thread/turns/list":
			result = json.RawMessage(`{"data":[{"id":"inherited","status":"completed"}]}`)
		case "turn/steer":
			var params struct {
				TurnID string `json:"expectedTurnId"`
			}
			if err := json.Unmarshal(frame.Params, &params); err != nil {
				t.Error(err)
			}
			result = json.RawMessage(fmt.Sprintf(`{"turnId":%q}`, params.TurnID))
		}
		reply := wirePacket{Result: result}
		if frame.Method == "turn/interrupt" && p.interruptReply != nil {
			reply = *p.interruptReply
		}
		unknown := p.unknown
		p.mu.Unlock()
		if unknown {
			close(app.done)
			return
		}
		app.mu.Lock()
		pending := app.pending[string(frame.ID)]
		app.mu.Unlock()
		if pending != nil {
			pending <- reply
		}
	}
}

func (p *controlledApp) calls() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.methods, ",")
}

func request(method string) Request {
	return Request{Method: method, SessionID: "sess", OwnerEpoch: "owner"}
}

func send(t *testing.T, a *adapter, id, when, input string) Response {
	t.Helper()
	req := request("send")
	req.RequestID, req.When, req.Input = id, when, input
	got, err := a.request(req)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func event(a *adapter, method, params string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.notification(wirePacket{Method: method, Params: json.RawMessage(params)})
}

func complete(a *adapter, turn int) {
	event(a, "turn/completed", fmt.Sprintf(`{"threadId":"codex-thread","turn":{"id":"provider_%d","status":"completed","items":[{"type":"agentMessage","text":"finished reply","phase":"final_answer"}]}}`, turn))
}

func TestDeliveryJournalAndCloseWaitForBackground(t *testing.T) {
	a, provider := fixtureAdapter(t)
	first := send(t, a, "a", "next", "first prompt")
	if first.Message.Delivery != "started" || first.Message.TargetTurn != "turn_1" {
		t.Fatalf("start receipt %#v", first.Message)
	}
	event(a, "item/started", `{"threadId":"codex-thread","turnId":"provider_1","item":{"type":"commandExecution","id":"tool","processId":"child"}}`)
	if now := send(t, a, "b", "now", "steer"); now.Message.Delivery != "joined" {
		t.Fatalf("steer receipt %#v", now.Message)
	}
	if again := send(t, a, "b", "now", "steer"); again.Message.Delivery != "joined" {
		t.Fatalf("replay receipt %#v", again.Message)
	}
	conflict := request("send")
	conflict.RequestID, conflict.When, conflict.Input = "b", "now", "changed content"
	if _, err := a.request(conflict); err == nil {
		t.Fatal("changed content reused a request")
	}
	a.midTurn = false
	if fallback := send(t, a, "c", "now", "fallback"); fallback.Message.Delivery != "queued_fallback" {
		t.Fatalf("fallback receipt %#v", fallback.Message)
	}
	closeWhenDone := request("close")
	closeWhenDone.WhenDone = true
	if receipt, err := a.request(closeWhenDone); err != nil || !receipt.Session.CloseWhenDone {
		t.Fatalf("deferred close failed %#v %v", receipt.Session, err)
	}
	if next := send(t, a, "d", "next", "accepted during deferred close"); next.Message.Delivery != "queued" {
		t.Fatalf("queue receipt %#v", next.Message)
	}
	stopQueued := request("interrupt")
	stopQueued.MessageID = "msg_4"
	if _, err := a.request(stopQueued); err != nil {
		t.Fatal(err)
	}
	complete(a, 1)
	complete(a, 2)
	if a.state.Session.State != "idle" || !a.state.Session.CloseWhenDone || a.state.Session.BackgroundCount != 1 {
		t.Fatalf("session closed before background tool completed %#v", a.state.Session)
	}
	event(a, "process/exited", `{"processHandle":"child","exitCode":0}`)
	if a.state.Session.State != "closed" || a.state.Session.BackgroundCount != 0 {
		t.Fatalf("session did not close %#v", a.state.Session)
	}
	if calls := provider.calls(); calls != "turn/start,turn/steer,turn/start" {
		t.Fatalf("unexpected provider requests %q", calls)
	}
	reopened, err := load(a.dir)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Session.Boundary == nil || reopened.Session.Boundary.ProviderTurnID != "provider_2" ||
		reopened.Turns["turn_1"].LastReply != "finished reply" ||
		reopened.Messages["d"].QueueState != "cancelled" {
		t.Fatalf("stored boundary or receipts are invalid %#v", reopened.Session)
	}
	events := request("events")
	events.Limit = 2
	firstPage, err := reopened.view(a.dir, events)
	if err != nil {
		t.Fatal(err)
	}
	events.AfterSeq = firstPage.EventPage.ResumeAfter
	secondPage, err := reopened.view(a.dir, events)
	if err != nil || len(secondPage.Events) == 0 || secondPage.Events[0].Seq != events.AfterSeq+1 {
		t.Fatalf("invalid event continuation %#v %v", secondPage, err)
	}
	sums, err := reopened.view(a.dir, request("summaries"))
	if err != nil || len(sums.Summaries) != 2 || sums.Summaries[0].FinishReason != "done" {
		t.Fatalf("invalid run summaries %#v %v", sums, err)
	}
}

func TestUnknownDeliveryOnlyReturnsOriginalReceipt(t *testing.T) {
	a, provider := fixtureAdapter(t)
	provider.unknown = true
	initial := send(t, a, "unknown-a", "next", "original prompt")
	if initial.Message.Delivery != "unknown" || initial.Session.State != "unknown" {
		t.Fatalf("unknown receipt %#v %#v", initial.Message, initial.Session)
	}
	req := request("request")
	req.RequestID = "unknown-a"
	reopened, err := load(a.dir)
	if err != nil {
		t.Fatal(err)
	}
	original, err := reopened.view(a.dir, req)
	if err != nil || original.Message.ID != initial.Message.ID || original.Message.Input != "" {
		t.Fatalf("original receipt unavailable or exposes prompt %#v %v", original, err)
	}
	replay := send(t, a, "unknown-a", "next", "original prompt")
	if replay.Message.ID != original.Message.ID || provider.calls() != "turn/start" {
		t.Fatal("unknown delivery transmitted the prompt twice")
	}
	req = request("send")
	req.OwnerEpoch = "old"
	if _, err := a.request(req); err == nil {
		t.Fatal("old owner can write to a managed Agent Session")
	} else {
		var fault *RPCError
		if !errors.As(err, &fault) || fault.Code != "STALE_OWNER" {
			t.Fatalf("unexpected stale owner error %v", err)
		}
	}
}

func TestEventGapAndRecoveryPosition(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "events"), 0700); err != nil {
		t.Fatal(err)
	}
	last := uint64(eventReplayLimit + 4)
	for _, seq := range []uint64{5, 6} {
		if err := atomicJSON(eventPath(dir, seq), Event{Seq: seq, Type: "test", Time: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	s := diskState{Session: Session{LastSeq: last}}
	page, err := s.events(dir, Request{AfterSeq: 0, Limit: 2})
	if err != nil || !page.EventPage.Gap || page.EventPage.RetainedFrom != 5 ||
		page.EventPage.ResumeAfter != 6 || len(page.Events) != 2 {
		t.Fatalf("invalid gap %#v %v", page, err)
	}
}

func TestForkChecksAndRetainsInheritedCompletedTurn(t *testing.T) {
	a, _ := fixtureAdapter(t)
	now := time.Now().UTC()
	a.cfg.BranchSourceSessionID = "parent"
	a.cfg.Boundary = &Boundary{ProviderSessionID: "parent-thread", ProviderTurnID: "inherited", CompletedAt: now, SourceMachineID: "parent-machine"}
	if err := a.verifyForkBoundary(); err != nil {
		t.Fatal(err)
	}
	origin, boundary := a.state.Session.OriginBoundary, a.state.Session.Boundary
	if origin == nil || origin.ProviderSessionID != "parent-thread" || boundary == nil || boundary.ProviderSessionID != "codex-thread" ||
		boundary.ProviderTurnID != "inherited" || !boundary.CompletedAt.Equal(now) || boundary.SourceMachineID != "machine" {
		t.Fatalf("inherited boundary does not belong to the new Session %#v %#v", origin, boundary)
	}
	a.cfg.Boundary = &Boundary{ProviderSessionID: "parent-thread", ProviderTurnID: "different", CompletedAt: now}
	if err := a.verifyForkBoundary(); err == nil {
		t.Fatal("a different provider turn was accepted")
	}
}

func TestSummaryUsageUsesTurnBoundaries(t *testing.T) {
	from := &Turn{Ordinal: 1, Usage: json.RawMessage(`{"total":{"inputTokens":100,"outputTokens":10},"last":{"inputTokens":40,"outputTokens":5}}`)}
	to := &Turn{Ordinal: 2, Usage: json.RawMessage(`{"total":{"inputTokens":130,"outputTokens":22},"last":{"inputTokens":10,"outputTokens":3}}`)}
	state := diskState{Turns: map[string]*Turn{"turn_1": from, "turn_2": to}}
	if actual := string(state.summaryUsage(to)); actual != `{"input_tokens":30,"output_tokens":12}` {
		t.Fatal(actual)
	}
	state.Session.OriginBoundary = &Boundary{}
	if actual := state.summaryUsage(from); actual != nil {
		t.Fatalf("inherited usage attributed to child: %s", actual)
	}
}

func TestBoxdCodexToolStepLimitIsPerTurn(t *testing.T) {
	a, provider := fixtureAdapter(t)
	req := request("send")
	req.RequestID, req.Input, req.MaxSteps = "limited", "tools", 2
	if _, err := a.request(req); err != nil {
		t.Fatal(err)
	}
	send(t, a, "after", "next", "continue without a limit")
	tool := func(method, id string, turn int) {
		event(a, method, fmt.Sprintf(`{"threadId":"codex-thread","turnId":"provider_%d","item":{"id":%q,"type":"commandExecution","status":"completed"}}`, turn, id))
	}
	tool("item/started", "first", 1)
	tool("item/started", "first", 1)
	tool("item/started", "unrelated", 9)
	if calls := provider.calls(); calls != "turn/start" {
		t.Fatalf("one tool should fit the budget: %s", calls)
	}
	tool("item/started", "second", 1)
	tool("item/completed", "first", 1)
	if calls := provider.calls(); calls != "turn/start,turn/interrupt" {
		t.Fatalf("second distinct tool should stop the first turn: %s", calls)
	}
	event(a, "turn/completed", `{"threadId":"codex-thread","turn":{"id":"provider_1","status":"interrupted"}}`)
	tool("item/started", "third", 2)
	tool("item/started", "fourth", 2)
	complete(a, 2)
	if a.state.Turns["turn_1"].FinishReason != "max_steps" || a.state.Turns["turn_2"].FinishReason != "done" ||
		provider.calls() != "turn/start,turn/interrupt,turn/start" {
		t.Fatalf("unexpected results: first=%+v second=%+v calls=%s", a.state.Turns["turn_1"], a.state.Turns["turn_2"], provider.calls())
	}
}

func TestBoxdCodexToolStepLimitReportsUnconfirmedInterrupt(t *testing.T) {
	cases := []struct {
		name   string
		reply  wirePacket
		code   string
		reason string
	}{
		{name: "rejected", reply: wirePacket{Error: &wireError{Code: -32602, Message: "tool keeps running"}}, code: "TURN_NOT_INTERRUPTED"},
		{name: "unconfirmed", reply: wirePacket{}, code: "OUTCOME_UNKNOWN", reason: "max_steps"},
		{name: "finished before confirmation", reply: wirePacket{Result: json.RawMessage(`{}`)}, reason: "max_steps"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			a, provider := fixtureAdapter(t)
			provider.mu.Lock()
			provider.interruptReply = &tt.reply
			provider.mu.Unlock()
			req := request("send")
			req.RequestID, req.Input, req.MaxSteps = "limited", "tools", 1
			if _, err := a.request(req); err != nil {
				t.Fatal(err)
			}
			event(a, "item/started", `{"threadId":"codex-thread","turnId":"provider_1","item":{"type":"commandExecution","id":"first"}}`)
			event(a, "item/started", `{"threadId":"codex-thread","turnId":"provider_1","item":{"type":"commandExecution","id":"in-flight"}}`)
			if a.state.InterruptReason != tt.reason {
				t.Fatalf("interrupt reason %q, want %q", a.state.InterruptReason, tt.reason)
			}
			complete(a, 1)
			if finish := a.state.Turns["turn_1"].FinishReason; finish != "done" {
				t.Fatalf("rewrote natural completion to %s", finish)
			}
			page, err := a.state.events(a.dir, Request{Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			var failureCode string
			var inFlight bool
			for _, item := range page.Events {
				var payload map[string]string
				_ = json.Unmarshal(item.Payload, &payload)
				if item.Type == "turn.interrupt_failed" {
					failureCode = payload["error_code"]
				}
				if item.Type == "tool.started" && payload["item_id"] == "in-flight" {
					inFlight = true
				}
			}
			if failureCode != tt.code || !inFlight {
				t.Fatalf("interrupt outcome %q, extra in-flight tool %v", failureCode, inFlight)
			}
			send(t, a, "after", "next", "another turn")
			complete(a, 2)
			if calls := provider.calls(); calls != "turn/start,turn/interrupt,turn/start" {
				t.Fatalf("unexpected retry or missing follow-up: %s", calls)
			}
		})
	}
}
