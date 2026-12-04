package agents

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

type fixtureHarness struct {
	initial     harnessSession
	resumed     string
	started     []harnessPrompt
	interrupted string
	responded   string
	dispatchErr error
}

func (p *fixtureHarness) Initialize(_ context.Context, resume string) (harnessSession, error) {
	p.resumed = resume
	return p.initial, nil
}

func (p *fixtureHarness) Start(_ context.Context, prompt harnessPrompt) (string, error) {
	p.started = append(p.started, prompt)
	return prompt.ID, p.dispatchErr
}

func (p *fixtureHarness) Interrupt(_ context.Context, turn string) error {
	p.interrupted = turn
	return nil
}

func (p *fixtureHarness) Respond(_ context.Context, request string, _ json.RawMessage) error {
	p.responded = request
	return nil
}

func (p *fixtureHarness) Events() <-chan harnessEvent { return nil }
func (p *fixtureHarness) Close()                      {}

func newHarnessFixture(t *testing.T, harness string, fork bool) (*adapter, *fixtureHarness) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "events"), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{SessionID: "session", RequestID: "start", MachineID: "machine", OwnerEpoch: "owner",
		Harness: harness, Cwd: dir, GuestAccount: true, ExecutionEpoch: 1}
	a, err := newAdapter(t.Context(), dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	p := &fixtureHarness{
		initial: harnessSession{Descriptor: HarnessDescriptor{Harness: harness, Available: true,
			InstalledVersion: "fixture", ForkBoundaryCapability: fork}, ProviderSessionID: "provider", Model: "discovered"},
	}
	a.harness = p
	if err := a.initializeHarness(); err != nil {
		t.Fatal(err)
	}
	return a, p
}

func TestManagedHarnessQueueEventsAndBackgroundClose(t *testing.T) {
	a, p := newHarnessFixture(t, "claude", true)
	send := func(id, when string) *Message {
		t.Helper()
		response, err := a.send(Request{RequestID: id, Input: id, When: when})
		if err != nil {
			t.Fatal(err)
		}
		return response.Message
	}
	first := send("one", "next")
	fallback := send("two", "now")
	if first.Delivery != "started" || fallback.Delivery != "queued_fallback" || send("one", "next").ID != first.ID || len(p.started) != 1 {
		t.Fatalf("unexpected prompt dispatch or duplicate receipt: %+v %+v %+v", first, fallback, p.started)
	}
	notify := a.harnessNotification
	notify(harnessEvent{TurnID: first.TargetTurn, Type: "provider.blocked", RequestID: "decision", Payload: json.RawMessage(`{"kind":"permission"}`)})
	if err := a.respond(Request{ProviderRequestID: "decision", ProviderResponse: json.RawMessage(`{"decision":"deny"}`)}); err != nil || p.responded != "decision" {
		t.Fatalf("provider response = %s, %v", p.responded, err)
	}
	notify(harnessEvent{TurnID: first.TargetTurn, Type: "tool.started", ItemID: "background", Background: true})
	notify(harnessEvent{TurnID: first.TargetTurn, Type: "tool.started", ItemID: "foreground"})
	notify(harnessEvent{TurnID: first.TargetTurn, Type: "message.completed", Text: "finished first"})
	notify(harnessEvent{TurnID: first.TargetTurn, Type: "usage", TurnUsage: true, Payload: json.RawMessage(`{"input_tokens":5,"output_tokens":2,"provider":{"input":5}}`)})
	notify(harnessEvent{TurnID: first.TargetTurn, Type: "turn.finished", FinishReason: "done", BoundaryID: "committed-message"})
	if a.state.Session.BackgroundCount != 1 || a.state.Session.ActiveTurn != "turn_2" || len(p.started) != 2 ||
		a.state.Session.Boundary.ProviderTurnID != "committed-message" || a.state.Turns[first.TargetTurn].LastReply != "finished first" {
		t.Fatalf("turn completion produced unexpected state: %+v", a.state.Session)
	}
	if err := a.closeSession(true); err != nil {
		t.Fatal(err)
	}
	if err := a.interrupt(Request{TurnID: "turn_2"}); err != nil || p.interrupted != "turn_2" {
		t.Fatalf("interrupt targeted %s: %v", p.interrupted, err)
	}
	notify(harnessEvent{TurnID: "turn_2", Type: "turn.finished", FinishReason: "interrupted"})
	if a.state.Session.State != "idle" || !a.state.Session.CloseWhenDone {
		t.Fatal("pending close did not wait for the inherited background task")
	}
	notify(harnessEvent{TurnID: first.TargetTurn, Type: "task.completed", Payload: json.RawMessage(`{"task_id":"background"}`)})
	notify(harnessEvent{TurnID: first.TargetTurn, Type: "tool.finished", ItemID: "background", Background: true})
	if a.state.Session.State != "closed" || a.state.Session.BackgroundCount != 0 {
		t.Fatalf("background completion did not close the session: %+v", a.state.Session)
	}
	events, err := a.state.view(a.dir, Request{Method: "events", AfterSeq: a.state.Session.LastSeq - 3})
	if err != nil || len(events.Events) != 3 || events.Events[0].Type != "task.completed" ||
		events.Events[0].TurnID != first.TargetTurn || events.Events[2].Type != "session.closed" {
		t.Fatalf("event replay = %+v, %v", events.Events, err)
	}
	summaries, err := a.state.view(a.dir, Request{Method: "summaries"})
	var usage map[string]int
	if err != nil || len(summaries.Summaries) != 2 ||
		json.Unmarshal(summaries.Summaries[0].Usage, &usage) != nil ||
		!reflect.DeepEqual(usage, map[string]int{"input_tokens": 5, "output_tokens": 2}) {
		t.Fatalf("run usage = %v, summaries=%+v err=%v", usage, summaries.Summaries, err)
	}
}

func TestManagedHarnessResumeDoesNotReplayAndFencesUnknownBranch(t *testing.T) {
	a, p := newHarnessFixture(t, "antigravity", false)
	p.dispatchErr = errors.New("dispatch receipt timed out")
	first, err := a.send(Request{RequestID: "first", Input: "first"})
	if err != nil || first.Message.Delivery != "unknown" {
		t.Fatalf("dispatch should be ambiguous: %+v, %v", first, err)
	}
	a.harnessNotification(harnessEvent{TurnID: "another", Type: "turn.finished", FinishReason: "done"})
	a.harnessNotification(harnessEvent{TurnID: "turn_1", Type: "turn.finished", FinishReason: "done"})
	snapshot, err := a.state.view(a.dir, Request{Method: "snapshot"})
	var refusal *RPCError
	if !errors.As(err, &refusal) || refusal.Code != "CAPABILITY_NOT_VERIFIED" || snapshot.Session != nil ||
		a.state.Messages["first"].Delivery != "started" {
		t.Fatalf("unforkable history not preserved: %+v %v", snapshot, err)
	}
	p.dispatchErr = nil
	_, err = a.send(Request{RequestID: "second", Input: "second"})
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := newAdapter(t.Context(), a.dir, a.cfg)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.harness = &fixtureHarness{initial: p.initial}
	if err := reloaded.initializeHarness(); err != nil {
		t.Fatal(err)
	}
	next := reloaded.harness.(*fixtureHarness)
	if next.resumed != "provider" || len(next.started) != 0 || reloaded.state.Turns["turn_2"].FinishReason != "unknown" ||
		!reloaded.state.UnverifiedBranch || reloaded.state.Session.State != "idle" {
		t.Fatalf("restart did not preserve receipt without replay: %+v %+v", next, reloaded.state)
	}
}

func TestManagedHarnessRequiresVerifiedChildBoundary(t *testing.T) {
	for _, result := range []struct {
		id, boundary string
		ok           bool
	}{{"parent", "same", false}, {"child", "", false}, {"child", "remapped", true}} {
		t.Run(result.id+result.boundary, func(t *testing.T) {
			a, p := newHarnessFixture(t, "claude", true)
			a.state.Session.ProviderSessionID = ""
			completed := time.Now().UTC()
			a.cfg.BranchSourceSessionID = "source"
			a.cfg.Boundary = &Boundary{ProviderSessionID: "parent", ProviderTurnID: "committed", CompletedAt: completed}
			p.initial.ProviderSessionID, p.initial.BoundaryID = result.id, result.boundary
			err := a.initializeHarness()
			if !result.ok {
				var rpc *RPCError
				if !errors.As(err, &rpc) || rpc.Code != "BRANCH_BOUNDARY_MISMATCH" {
					t.Fatalf("unverified child accepted: %v", err)
				}
			} else if err != nil || a.state.Session.OriginBoundary != a.cfg.Boundary ||
				a.state.Session.Boundary.ProviderTurnID != "remapped" || !a.state.Session.Boundary.CompletedAt.Equal(completed) {
				t.Fatalf("verified branch state = %+v, %v", a.state.Session, err)
			}
		})
	}
}

func TestBoxdInterruptCurrentTargetAndClearQueue(t *testing.T) {
	for _, mode := range []string{"current", "target", "clear"} {
		t.Run(mode, func(t *testing.T) {
			a, h := newHarnessFixture(t, "claude", true)
			send := func(id string) Message {
				t.Helper()
				res, err := a.send(Request{RequestID: id, Input: id, When: "next"})
				if err != nil {
					t.Fatal(err)
				}
				return *res.Message
			}
			finish := func(turn, reason string) {
				a.harnessNotification(harnessEvent{TurnID: turn, Type: "turn.finished", FinishReason: reason})
			}
			prior := send("prior")
			a.harnessNotification(harnessEvent{TurnID: prior.TargetTurn, Type: "message.completed", Text: "kept reply"})
			finish(prior.TargetTurn, "done")
			active, first, second := send("active"), send("first"), send("second")
			if err := a.interrupt(Request{TurnID: prior.TargetTurn}); err == nil || h.interrupted != "" {
				t.Fatalf("finished turn affected live work: %q, %v", h.interrupted, err)
			}
			if err := a.interrupt(Request{ExpectedActiveTurn: &prior.TargetTurn, ClearQueue: true}); err == nil || len(a.state.Queue) != 2 {
				t.Fatalf("stale current selection cleared the queue: %v", err)
			}
			req := Request{ClearQueue: mode == "clear"}
			if mode == "target" {
				req.TurnID = active.TargetTurn
			}
			if err := a.interrupt(req); err != nil || h.interrupted != active.TargetTurn {
				t.Fatalf("interruption targeted %q: %v", h.interrupted, err)
			}
			finish(active.TargetTurn, "interrupted")
			if got := a.state.Turns[prior.TargetTurn]; got.FinishReason != "done" || got.LastReply != "kept reply" {
				t.Fatalf("prior result changed: %+v", got)
			}
			if mode == "clear" {
				for _, msg := range []Message{first, second} {
					if got := a.state.Messages[msg.RequestID]; got == nil || got.QueueState != "cancelled" || got.TargetTurn != "" {
						t.Fatalf("queued message was dispatched: %+v", got)
					}
				}
				if a.state.Session.ActiveTurn != "" {
					t.Fatalf("expected idle after clearing: %+v", a.state.Session)
				}
				return
			}
			for _, msg := range []Message{first, second} {
				turn := a.state.Turns[a.state.Session.ActiveTurn]
				if turn == nil || turn.MessageIDs[0] != msg.ID {
					t.Fatalf("queue order changed, wanted %q, got %+v", msg.ID, turn)
				}
				finish(turn.ID, "done")
			}
		})
	}
}

func TestBoxdAgentEventWaitWakesOnPersistAndHonorsCancel(t *testing.T) {
	a, _ := newHarnessFixture(t, "claude", true)
	type result struct {
		response Response
		err      error
	}
	res := make(chan result, 1)
	req := Request{Method: "events", SessionID: a.cfg.SessionID, OwnerEpoch: a.cfg.OwnerEpoch, AfterSeq: a.state.Session.LastSeq, WaitMillis: 2000}
	read := func(ctx context.Context) {
		response, err := a.waitEvents(ctx, req)
		res <- result{response, err}
	}
	go read(t.Context())
	select {
	case early := <-res:
		t.Fatalf("idle read returned early: %+v", early)
	case <-time.After(50 * time.Millisecond):
	}
	closeReq := Request{Method: "close", SessionID: a.cfg.SessionID, OwnerEpoch: a.cfg.OwnerEpoch}
	if _, err := a.request(closeReq); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-res:
		page := got.response.EventPage
		if got.err != nil || got.response.Session == nil || got.response.Session.State != "closed" ||
			page == nil || len(page.Events) != 1 || page.Events[0].Type != "session.closed" {
			t.Fatalf("unexpected final event page: %+v error=%v", got.response, got.err)
		}
	case <-time.After(time.Second):
		t.Fatal("persisted event did not wake blocking read")
	}
	b, _ := newHarnessFixture(t, "claude", true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req.AfterSeq = b.state.Session.LastSeq
	go func() {
		_, err := b.waitEvents(ctx, req)
		res <- result{err: err}
	}()
	cancel()
	if got := <-res; !errors.Is(got.err, context.Canceled) {
		t.Fatalf("watch cancel returned %v", got.err)
	}
}

func TestBoxdAntigravityToolStepLimitIgnoresUpdates(t *testing.T) {
	a, h := newHarnessFixture(t, "antigravity", false)
	a.maxSteps = true
	first, err := a.send(Request{RequestID: "limited", Input: "tools", MaxSteps: 2})
	if err != nil {
		t.Fatal(err)
	}
	id := first.Message.TargetTurn
	a.harnessNotification(harnessEvent{Type: "tool.started", TurnID: id, ItemID: "first"})
	a.harnessNotification(harnessEvent{Type: "tool.finished", TurnID: id, ItemID: "first"})
	a.harnessNotification(harnessEvent{Type: "tool.started", TurnID: id, ItemID: "first"})
	if h.interrupted != "" {
		t.Fatal("repeated tool events used another step")
	}
	a.harnessNotification(harnessEvent{Type: "tool.started", TurnID: id, ItemID: "second"})
	if h.interrupted != id {
		t.Fatalf("interrupt targeted %q, want %q", h.interrupted, id)
	}
	a.harnessNotification(harnessEvent{Type: "turn.finished", TurnID: id, FinishReason: "interrupted"})
	if finish := a.state.Turns[id].FinishReason; finish != "max_steps" {
		t.Fatalf("finish reason: %s", finish)
	}
	next, err := a.send(Request{RequestID: "after", Input: "continue"})
	if err != nil {
		t.Fatal(err)
	}
	a.harnessNotification(harnessEvent{Type: "turn.finished", TurnID: next.Message.TargetTurn, FinishReason: "done"})
	if finish := a.state.Turns[next.Message.TargetTurn].FinishReason; finish != "done" {
		t.Fatalf("next turn finish reason: %s", finish)
	}
}

func TestBoxdSessionStepLimitDefersClaudeReconfiguration(t *testing.T) {
	a, h := newHarnessFixture(t, "claude", false)
	a.maxSteps, a.cfg.MaxSteps = true, 3
	first, err := a.send(Request{RequestID: "default", Input: "first"})
	if err != nil || len(h.started) != 1 || h.started[0].MaxSteps != 3 {
		t.Fatalf("session cap did not reach the provider: %v %+v", err, h.started)
	}
	id := first.Message.TargetTurn
	a.harnessNotification(harnessEvent{Type: "tool.started", TurnID: id, ItemID: "background", Background: true})
	a.harnessNotification(harnessEvent{Type: "turn.finished", TurnID: id, FinishReason: "done"})
	h.dispatchErr = failure("PROVIDER_BACKGROUND_BUSY", "wait for the background tool")
	req := Request{RequestID: "override", Input: "second", MaxSteps: 1}
	pending, err := a.send(req)
	if err != nil || pending.Message.QueueState != "queued" || pending.Message.TargetTurn != "" || len(a.state.Turns) != 1 {
		t.Fatalf("request was not held in queue: %#v %v", pending.Message, err)
	}
	h.dispatchErr = nil
	a.harnessNotification(harnessEvent{Type: "tool.finished", TurnID: id, ItemID: "background", Background: true})
	accepted, err := a.send(req)
	if err != nil || accepted.Message.Delivery != "started" || accepted.Message.TargetTurn != "turn_2" ||
		len(h.started) != 3 || h.started[2].MaxSteps != 1 {
		t.Fatalf("limit override was not delivered after background completion: %#v %v %+v", accepted.Message, err, h.started)
	}
}

func TestBoxdIdleReclaimUsesAnUnbrokenIdleInterval(t *testing.T) {
	a, _ := newHarnessFixture(t, "claude", false)
	if a.idleTimer != nil {
		t.Fatal("idle reclaim was enabled by default")
	}
	a.cfg.IdleReclaim = true
	if err := a.persist(); err != nil {
		t.Fatal(err)
	}
	prior := a.idleTimer
	if prior == nil {
		t.Fatal("no timer for an opted-in idle session")
	}
	a.harnessNotification(harnessEvent{Type: "tool.started", Background: true, ItemID: "late-background"})
	if a.idleTimer != nil {
		t.Fatal("background work did not cancel idle collection")
	}
	a.reclaimIdle(prior)
	if a.state.Session.State != "idle" {
		t.Fatal("a stale timer reclaimed a background task")
	}
	a.harnessNotification(harnessEvent{Type: "tool.finished", Background: true, ItemID: "late-background"})
	next := a.idleTimer
	if next == nil || next == prior {
		t.Fatal("background completion did not start a new idle interval")
	}
	a.reclaimIdle(prior)
	if a.state.Session.State != "idle" {
		t.Fatal("the earlier interval reclaimed a newly idle Agent")
	}
	a.reclaimIdle(next)
	saved, err := load(a.dir)
	if err != nil || saved.Session.State != "dormant" || saved.Session.ProviderSessionID != "provider" {
		t.Fatalf("idle reclaim did not retain the session and context: %+v %v", saved.Session, err)
	}
}

type fixtureSteeringHarness struct {
	*fixtureHarness
	steerErr error
	steered  string
}

func (h *fixtureSteeringHarness) Steer(_ context.Context, turn, message, _ string) error {
	h.steered = turn + ":" + message
	return h.steerErr
}

func TestBoxdClaudeSteerWaitsForCurrentTurnAcknowledgment(t *testing.T) {
	a, base := newHarnessFixture(t, "claude", false)
	steering := &fixtureSteeringHarness{fixtureHarness: base}
	a.harness, a.midTurn = steering, true
	first, err := a.send(Request{RequestID: "first", Input: "pause"})
	if err != nil {
		t.Fatal(err)
	}
	turn := first.Message.TargetTurn
	inserted, err := a.send(Request{RequestID: "insert", Input: "update", When: "now"})
	if err != nil || inserted.Message.Delivery != "unknown" || inserted.Message.QueueState != "dispatching" ||
		steering.steered != turn+":"+inserted.Message.ID {
		t.Fatalf("early receipt: %+v %v (%s)", inserted.Message, err, steering.steered)
	}
	a.harnessNotification(harnessEvent{TurnID: "previous", Type: "message.joined", ItemID: inserted.Message.ID})
	if message := a.state.Messages["insert"]; message.Delivery != "unknown" {
		t.Fatalf("wrong turn claimed the insertion: %+v", message)
	}
	a.harnessNotification(harnessEvent{TurnID: turn, Type: "message.joined", ItemID: inserted.Message.ID})
	if message := a.state.Messages["insert"]; message.Delivery != "joined" || message.TargetTurn != turn {
		t.Fatalf("missing provider acknowledgement: %+v", message)
	}
	steering.steerErr = failure("NO_STEERING_WINDOW", "continue on the next turn")
	fallback, err := a.send(Request{RequestID: "fallback", Input: "after", When: "now"})
	if err != nil || fallback.Message.Delivery != "queued_fallback" || fallback.Message.TargetTurn != "" {
		t.Fatalf("unsafe steering should wait in the local queue: %+v %v", fallback.Message, err)
	}
	a.harnessNotification(harnessEvent{TurnID: turn, Type: "turn.finished", FinishReason: "done"})
	if message := a.state.Messages["fallback"]; message.Delivery != "started" || message.TargetTurn == turn {
		t.Fatalf("fallback did not execute on its own turn: %+v", message)
	}
}

func TestBoxdDormantEventWaitBlocksAndSeesTheReplacement(t *testing.T) {
	a, _ := fixtureAdapter(t)
	a.state.Session.State = "dormant"
	if err := a.persist(); err != nil {
		t.Fatal(err)
	}
	req := Request{Method: "events", SessionID: a.cfg.SessionID, OwnerEpoch: a.cfg.OwnerEpoch, WaitMillis: 2000}
	type result struct {
		response Response
		err      error
	}
	done := make(chan result, 1)
	go func() {
		response, err := waitOfflineEvents(t.Context(), a.dir, req)
		done <- result{response, err}
	}()
	select {
	case early := <-done:
		t.Fatalf("dormant Agent returned without an event: %+v", early)
	case <-time.After(35 * time.Millisecond):
	}
	a.state.Session.State = "starting"
	if err := a.persist(); err != nil {
		t.Fatal(err)
	}
	select {
	case early := <-done:
		t.Fatalf("replacement startup without a socket interrupted the event wait: %+v", early)
	case <-time.After(35 * time.Millisecond):
	}
	a.state.Session.State = "idle"
	a.record("session.ready", "", nil)
	if err := a.persist(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.err != nil || got.response.EventPage == nil || len(got.response.EventPage.Events) != 1 ||
			got.response.EventPage.Events[0].Type != "session.ready" {
			t.Fatalf("replacement notification: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement event did not wake the blocked dormant reader")
	}
}
