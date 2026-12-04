package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"sandbox-platform/internal/automationdocs"
)

const appRequestLimit = 12 * time.Second

type adapter struct {
	mu            sync.Mutex
	ctx           context.Context
	dir           string
	cfg           Config
	state         diskState
	app           *appServer
	harness       managedHarness
	midTurn       bool
	maxSteps      bool
	forkBoundary  bool
	pending       []Event
	eventsChanged chan struct{}
	approvals     map[string]json.RawMessage
	fatal         error
	done          chan struct{}
	stopOnce      sync.Once
	timer         *time.Timer
	idleTimer     *time.Timer
	toolBudget    int
	countedTools  map[string]struct{}
}

func (a *adapter) stop() { a.stopOnce.Do(func() { close(a.done) }) }

func (a *adapter) rpc(method string, args any, result any) error {
	ctx, cancel := context.WithTimeout(a.ctx, appRequestLimit)
	defer cancel()
	return a.app.rpc(ctx, method, args, result)
}

func (a *adapter) initializeCodex() error {
	env := childEnvironment()
	ctx, cancel := context.WithTimeout(a.ctx, appRequestLimit)
	defer cancel()
	version, err := codexVersion(ctx, "codex", env)
	if err != nil {
		return failure("CAPABILITY_UNSUPPORTED", "Codex CLI is unavailable")
	}
	if version != codexRelease {
		return failure("CAPABILITY_UNSUPPORTED", "installed Codex release has no verified managed app-server schema")
	}
	app, err := openAppServer(a.ctx, "codex", a.cfg.Cwd, env)
	if err != nil {
		return err
	}
	a.app = app
	if err := app.initialize(ctx); err != nil {
		return err
	}
	descriptor, err := app.descriptor(ctx, version)
	if err != nil {
		return err
	}
	model, effort, err := selectModel(descriptor, a.cfg.Model, a.cfg.Effort)
	if err != nil {
		return err
	}
	if a.state.Session.Model != "" && a.state.Session.ProviderSessionID != "" && (model != a.state.Session.Model || effort != a.state.Session.Effort) {
		return failure("SESSION_CONFIG_MISMATCH", "saved session configuration changed")
	}
	a.midTurn, a.maxSteps = descriptor.MidTurnInput, true
	params := map[string]any{"cwd": a.cfg.Cwd, "model": model, "modelProvider": nil}
	if effort != "" {
		params["config"] = map[string]string{"model_reasoning_effort": effort}
	}
	if a.cfg.Instructions != "" {
		params["developerInstructions"] = a.cfg.Instructions
	}
	method := "thread/start"
	providerID := a.state.Session.ProviderSessionID
	switch {
	case providerID != "":
		method = "thread/resume"
		params["threadId"] = providerID
		params["excludeTurns"] = true
	case a.cfg.Boundary != nil:
		method = "thread/fork"
		params["threadId"] = a.cfg.Boundary.ProviderSessionID
		params["lastTurnId"] = a.cfg.Boundary.ProviderTurnID
		params["attachToSource"] = false
		params["excludeTurns"] = true
		params["deferGoalContinuation"] = true
	}
	var response struct {
		Thread struct {
			ID         string `json:"id"`
			ForkedFrom string `json:"forkedFromId"`
		} `json:"thread"`
		Model string `json:"model"`
	}
	if err := a.rpc(method, params, &response); err != nil {
		return err
	}
	if response.Thread.ID == "" || response.Model != model ||
		(providerID != "" && response.Thread.ID != providerID) ||
		(method == "thread/fork" && (response.Thread.ID == a.cfg.Boundary.ProviderSessionID ||
			response.Thread.ForkedFrom != a.cfg.Boundary.ProviderSessionID)) {
		return errors.New("Codex returned a different session configuration")
	}
	s := &a.state.Session
	s.ProviderSessionID, s.HarnessVersion, s.Model, s.Effort = response.Thread.ID, version, model, effort
	s.State, s.Error = "idle", ""
	if active := a.state.Turns[s.ActiveTurn]; active != nil {
		if err := a.reconcile(active); err != nil {
			s.State, s.Error = "unknown", "interrupted execution could not be reconciled"
		}
	}
	if providerID == "" {
		a.record("session.started", "", map[string]any{"harness_version": version, "model": model, "effort": effort})
		if method == "thread/fork" {
			if err := a.verifyForkBoundary(); err != nil {
				return err
			}
		} else if a.cfg.BranchSourceSessionID != "" {
			a.record("session.branched", "", map[string]string{"source_session_id": a.cfg.BranchSourceSessionID})
		}
	} else {
		a.record("session.resumed", "", nil)
	}
	return a.persist()
}

func (a *adapter) verifyForkBoundary() error {
	s := &a.state.Session
	source := a.cfg.Boundary
	var reply struct {
		Turns []providerTurn `json:"data"`
	}
	if err := a.rpc("thread/turns/list", map[string]any{"threadId": s.ProviderSessionID, "limit": 1,
		"sortDirection": "desc", "itemsView": "notLoaded"}, &reply); err != nil {
		return err
	}
	if len(reply.Turns) != 1 || reply.Turns[0].ID != source.ProviderTurnID || reply.Turns[0].Status != "completed" {
		return failure("BRANCH_BOUNDARY_MISMATCH", "Codex did not prove the requested completed boundary in the child")
	}
	a.record("session.branched", "", map[string]any{"source_session_id": a.cfg.BranchSourceSessionID, "source_boundary": source})
	s.OriginBoundary = source
	s.Boundary = &Boundary{ProviderSessionID: s.ProviderSessionID, ProviderTurnID: reply.Turns[0].ID,
		Seq: s.LastSeq, CompletedAt: source.CompletedAt, SourceMachineID: s.MachineID, SourceExecutionEpoch: s.ExecutionEpoch}
	return nil
}

func harnessEnvironment() []string {
	var env []string
	for _, pair := range os.Environ() {
		name, _, _ := strings.Cut(pair, "=")
		switch name {
		case ConfigEnv, ModelKeyEnv, rexServerEnv, automationdocs.InputEnv:
			continue
		}
		env = append(env, pair)
	}
	return env
}

func childEnvironment() []string {
	env := harnessEnvironment()
	if key := os.Getenv(ModelKeyEnv); key != "" {
		for i, pair := range env {
			if strings.HasPrefix(pair, "OPENAI_API_KEY=") {
				env[i] = "OPENAI_API_KEY=" + key
				return env
			}
		}
		env = append(env, "OPENAI_API_KEY="+key)
	}
	return env
}

func selectModel(d HarnessDescriptor, wanted, effort string) (string, string, error) {
	if len(d.Models) == 0 {
		return "", "", failure("CAPABILITY_UNSUPPORTED", "Codex returned no models")
	}
	for _, model := range d.Models {
		if model.ID != wanted && (wanted != "" || !model.Default) {
			continue
		}
		if effort == "" {
			return model.ID, model.DefaultEffort, nil
		}
		for _, supported := range model.Efforts {
			if supported == effort {
				return model.ID, effort, nil
			}
		}
		return "", "", failure("INVALID_REQUEST", "model does not support the requested reasoning effort")
	}
	return "", "", failure("INVALID_REQUEST", "Codex model is not in the installed model catalog")
}

func newAdapter(ctx context.Context, dir string, cfg Config) (*adapter, error) {
	a := &adapter{ctx: ctx, dir: dir, cfg: cfg, done: make(chan struct{}), eventsChanged: make(chan struct{}), approvals: map[string]json.RawMessage{}}
	var err error
	a.state, err = load(dir)
	if errors.Is(err, os.ErrNotExist) {
		a.state = diskState{Session: Session{ID: cfg.SessionID, RequestID: cfg.RequestID, MachineID: cfg.MachineID,
			OwnerEpoch: cfg.OwnerEpoch, ExecutionEpoch: cfg.ExecutionEpoch, Harness: cfg.Harness, Model: cfg.Model, Effort: cfg.Effort,
			Cwd: cfg.Cwd, AccountID: cfg.AccountID, State: "starting", CreatedAt: time.Now().UTC()},
			BindingNonce: cfg.BindingNonce, Messages: map[string]*Message{}, Turns: map[string]*Turn{}, Tools: map[string]toolActivity{}}
	} else if err != nil {
		return nil, err
	} else {
		s := &a.state.Session
		if s.ID != cfg.SessionID || s.RequestID != cfg.RequestID || s.MachineID != cfg.MachineID || s.OwnerEpoch != cfg.OwnerEpoch ||
			s.Harness != cfg.Harness || s.Cwd != cfg.Cwd || s.State == "closed" || a.state.BindingNonce != cfg.BindingNonce || s.ExecutionEpoch > cfg.ExecutionEpoch {
			return nil, errors.New("saved Agent Session belongs to a different or closed owner")
		}
		if cfg.Model == "" {
			a.cfg.Model = s.Model
		}
		if cfg.Effort == "" {
			a.cfg.Effort = s.Effort
		}
		s.ExecutionEpoch = cfg.ExecutionEpoch
		s.State = "starting"
	}
	return a, a.persist()
}

type providerItem struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Phase     string `json:"phase"`
	Text      string `json:"text"`
	Status    string `json:"status"`
	ProcessID string `json:"processId"`
	ClientID  string `json:"clientId"`
}

type providerTurn struct {
	ID     string         `json:"id"`
	Status string         `json:"status"`
	Items  []providerItem `json:"items"`
	Error  *struct {
		Info json.RawMessage `json:"codexErrorInfo"`
	} `json:"error"`
}

func textInput(input string) []map[string]any {
	return []map[string]any{{"type": "text", "text": input, "text_elements": []any{}}}
}

func (a *adapter) checkRequest(r Request) error {
	if a.ctx.Err() != nil {
		return failure("OUTCOME_UNKNOWN", "Agent Session owner is shutting down")
	}
	if r.OwnerEpoch != a.cfg.OwnerEpoch || r.SessionID != a.cfg.SessionID || !bindingMatches(a.state) {
		return failure("STALE_OWNER", "Agent Session belongs to a different execution")
	}
	if a.fatal != nil {
		return failure("OUTCOME_UNKNOWN", "Agent Session storage is unavailable")
	}
	return nil
}

func (a *adapter) waitEvents(ctx context.Context, r Request) (Response, error) {
	if r.WaitMillis < 1 || r.WaitMillis > 10000 {
		return Response{}, failure("INVALID_REQUEST", "Agent event wait must be between 1 and 10000 milliseconds")
	}
	a.mu.Lock()
	if err := a.checkRequest(r); err != nil {
		a.mu.Unlock()
		return Response{}, err
	}
	session := a.state.Session
	if session.LastSeq > r.AfterSeq || session.State == "closed" || session.State == "failed" {
		response, err := a.state.events(a.dir, r)
		a.mu.Unlock()
		return response, err
	}
	changed := a.eventsChanged
	a.mu.Unlock()
	timer := time.NewTimer(time.Duration(r.WaitMillis) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return Response{}, ctx.Err()
	case <-a.ctx.Done():
		return Response{}, a.ctx.Err()
	case <-a.done:
	case <-changed:
	case <-timer.C:
	}
	return a.request(r)
}

func (a *adapter) request(r Request) (Response, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.checkRequest(r); err != nil {
		return Response{}, err
	}
	var reply Response
	var err error
	switch r.Method {
	case "send":
		reply, err = a.send(r)
	case "interrupt":
		err = a.interrupt(r)
	case "close":
		err = a.closeSession(r.WhenDone)
	case "respond":
		err = a.respond(r)
	default:
		return a.state.view(a.dir, r)
	}
	if err != nil {
		return reply, err
	}
	if reply.Session == nil {
		session := a.state.Session
		reply.Session = &session
	}
	return reply, nil
}

func (a *adapter) send(r Request) (Response, error) {
	if r.When == "" {
		r.When = "next"
	}
	if r.RequestID == "" || len(r.RequestID) > 512 || strings.TrimSpace(r.Input) == "" || len(r.Input) > 64<<10 ||
		(r.When != "now" && r.When != "next") || r.TimeoutSecs < 0 || r.TimeoutSecs > 86400 || r.MaxSteps < 0 {
		return Response{}, failure("INVALID_REQUEST", "message, delivery or limits are invalid")
	}
	if old := a.state.Messages[r.RequestID]; old != nil {
		if old.Input != r.Input || old.When != r.When || old.TimeoutSecs != r.TimeoutSecs || old.MaxSteps != r.MaxSteps {
			return Response{}, failure("IDEMPOTENCY_CONFLICT", "request ID already identifies another message")
		}
		return messageReceipt(old), nil
	}
	if a.state.Session.State != "idle" && a.state.Session.State != "running" {
		return Response{}, failure("SESSION_UNAVAILABLE", "Agent Session cannot accept a new message")
	}
	if (r.MaxSteps > 0 || a.cfg.MaxSteps > 0) && !a.maxSteps {
		return Response{}, failure("CAPABILITY_UNSUPPORTED", a.harnessName()+" has no per-turn max steps limit")
	}
	active := a.state.Turns[a.state.Session.ActiveTurn]
	_, managedSteering := a.harness.(steeringHarness)
	if !managedSteering && (r.TimeoutSecs > 0 || r.MaxSteps > 0) && r.When == "now" &&
		active != nil && a.midTurn && active.ProviderTurnID != "" {
		return Response{}, failure("CAPABILITY_UNSUPPORTED", "A message joining the current turn cannot set independent limits")
	}
	if len(a.state.Queue) >= 256 {
		return Response{}, failure("QUEUE_FULL", "Agent Session queue is full")
	}
	msg := &Message{ID: fmt.Sprintf("msg_%d", len(a.state.Messages)+1), RequestID: r.RequestID,
		Input: r.Input, When: r.When, AcceptedAt: time.Now().UTC(), Delivery: "queued", QueueState: "queued",
		TimeoutSecs: r.TimeoutSecs, MaxSteps: r.MaxSteps}
	a.state.Messages[r.RequestID] = msg
	switch {
	case active != nil && r.When == "now" && a.midTurn && active.ProviderTurnID != "" && r.TimeoutSecs == 0 && r.MaxSteps == 0:
		a.record("message.accepted", active.ID, map[string]string{"message_id": msg.ID, "request_id": msg.RequestID})
		err := a.steer(active, msg)
		return messageReceipt(msg), err
	case active != nil && r.When == "now":
		msg.Delivery = "queued_fallback"
	}
	a.state.Queue = append(a.state.Queue, r.RequestID)
	a.record("message.accepted", "", map[string]string{"message_id": msg.ID, "request_id": msg.RequestID})
	if err := a.persist(); err != nil {
		return Response{}, err
	}
	if active == nil {
		a.advance()
	}
	if a.fatal != nil {
		return messageReceipt(msg), failure("OUTCOME_UNKNOWN", "message delivery could not be persisted")
	}
	return messageReceipt(msg), nil
}

func messageReceipt(message *Message) Response {
	copy := *message
	copy.Input = ""
	return Response{Message: &copy}
}

func (a *adapter) steer(turn *Turn, msg *Message) error {
	msg.Delivery, msg.QueueState, msg.TargetTurn = "unknown", "dispatching", turn.ID
	if err := a.persist(); err != nil {
		return err
	}
	if h, ok := a.harness.(steeringHarness); ok {
		ctx, cancel := context.WithTimeout(a.ctx, appRequestLimit)
		defer cancel()
		err := h.Steer(ctx, turn.ProviderTurnID, msg.ID, msg.Input)
		var provider *RPCError
		if errors.As(err, &provider) && provider.Code == "NO_STEERING_WINDOW" {
			msg.Delivery, msg.QueueState, msg.TargetTurn = "queued_fallback", "queued", ""
			a.state.Queue = append(a.state.Queue, msg.RequestID)
		} else if isHarnessRejection(err) {
			msg.QueueState, msg.ErrorCode = "failed", provider.Code
		}
		a.record("message.delivery", msg.TargetTurn, messageReceipt(msg).Message)
		return a.persist()
	}
	var reply struct {
		TurnID string `json:"turnId"`
	}
	err := a.rpc("turn/steer", map[string]any{"threadId": a.state.Session.ProviderSessionID,
		"expectedTurnId": turn.ProviderTurnID, "clientUserMessageId": msg.ID, "input": textInput(msg.Input)}, &reply)
	if err == nil && reply.TurnID == turn.ProviderTurnID {
		a.confirmMessage(turn, msg, "joined")
	} else if knownRejection(err) {
		msg.QueueState = "failed"
	}
	a.record("message.delivery", msg.TargetTurn, messageReceipt(msg).Message)
	if err := a.persist(); err != nil {
		return err
	}
	if msg.QueueState == "failed" {
		return failure("DELIVERY_REJECTED", "Codex rejected steering for the specified active turn")
	}
	return nil
}

func knownRejection(err error) bool { var rpcErr *wireError; return errors.As(err, &rpcErr) }

func (a *adapter) confirmMessage(turn *Turn, msg *Message, delivery string) {
	msg.Delivery, msg.QueueState, msg.TargetTurn = delivery, "delivered", turn.ID
	for _, id := range turn.MessageIDs {
		if id == msg.ID {
			return
		}
	}
	turn.MessageIDs = append(turn.MessageIDs, msg.ID)
}

func (a *adapter) advance() {
	s := &a.state.Session
	for s.State == "idle" && s.ActiveTurn == "" && len(a.state.Queue) > 0 && a.fatal == nil {
		id := a.state.Queue[0]
		a.state.Queue = a.state.Queue[1:]
		msg := a.state.Messages[id]
		if msg == nil || msg.QueueState != "queued" {
			continue
		}
		queuedDelivery := msg.Delivery
		ordinal := len(a.state.Turns) + 1
		t := &Turn{ID: fmt.Sprintf("turn_%d", ordinal), Ordinal: ordinal, StartedAt: time.Now().UTC(), MessageIDs: []string{msg.ID}}
		a.state.Turns[t.ID] = t
		msg.Delivery, msg.QueueState, msg.TargetTurn = "unknown", "dispatching", t.ID
		s.ActiveTurn, s.State = t.ID, "running"
		if a.cfg.Harness == "codex" || a.cfg.Harness == "antigravity" {
			a.toolBudget = a.messageStepLimit(msg)
			if a.toolBudget > 0 {
				a.countedTools = make(map[string]struct{})
			}
		}
		if a.persist() != nil {
			return
		}
		providerTurnID, err := a.startTurn(t, msg)
		if err != nil || providerTurnID == "" {
			var rpcErr *RPCError
			if errors.As(err, &rpcErr) && rpcErr.Code == "PROVIDER_BACKGROUND_BUSY" {
				delete(a.state.Turns, t.ID)
				s.ActiveTurn, s.State = "", "idle"
				msg.Delivery, msg.QueueState, msg.TargetTurn = queuedDelivery, "queued", ""
				a.state.Queue = append([]string{id}, a.state.Queue...)
				_ = a.persist()
				return
			}
			if knownRejection(err) || a.harness != nil && isHarnessRejection(err) {
				msg.QueueState = "failed"
				a.finish(t, "failed", a.harnessName()+" rejected turn start")
			} else {
				s.State, s.Error = "unknown", a.harnessName()+" turn start receipt is unknown"
				a.record("message.delivery", t.ID, messageReceipt(msg).Message)
			}
			_ = a.persist()
			continue
		}
		a.confirmTurnStart(t, msg, providerTurnID)
		if a.persist() != nil {
			return
		}
	}
	a.checkClose()
}

func (a *adapter) confirmTurnStart(t *Turn, msg *Message, providerTurnID string) {
	t.ProviderTurnID = providerTurnID
	a.state.Session.State, a.state.Session.Error = "running", ""
	a.confirmMessage(t, msg, "started")
	a.record("turn.started", t.ID, map[string]any{"ordinal": t.Ordinal, "provider_turn_id": t.ProviderTurnID, "message_ids": t.MessageIDs})
	a.record("message.delivery", t.ID, messageReceipt(msg).Message)
	if msg.TimeoutSecs > 0 {
		deadline := t.StartedAt.Add(time.Duration(msg.TimeoutSecs) * time.Second)
		a.timer = time.AfterFunc(time.Until(deadline), func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.state.Session.ActiveTurn == t.ID {
				_ = a.interruptActive(t, "timeout")
			}
		})
	}
}

func (a *adapter) harnessName() string {
	if a.harness == nil {
		return "Codex app-server"
	}
	return "Harness"
}

func (a *adapter) messageStepLimit(msg *Message) int {
	if msg.MaxSteps > 0 {
		return msg.MaxSteps
	}
	return a.cfg.MaxSteps
}

func (a *adapter) startTurn(t *Turn, msg *Message) (string, error) {
	if a.harness != nil {
		return a.startHarnessTurn(t, msg)
	}
	s := &a.state.Session
	var reply struct {
		Turn providerTurn `json:"turn"`
	}
	params := map[string]any{"threadId": s.ProviderSessionID, "clientUserMessageId": msg.ID, "input": textInput(msg.Input)}
	if s.Effort != "" {
		params["effort"] = s.Effort
	}
	err := a.rpc("turn/start", params, &reply)
	return reply.Turn.ID, err
}

func (a *adapter) interrupt(r Request) error {
	if r.TurnID != "" && r.MessageID != "" || r.ClearQueue && (r.TurnID != "" || r.MessageID != "") {
		return failure("INVALID_REQUEST", "select one interrupt target, or clear the queue with the current turn")
	}
	if r.MessageID != "" {
		for i, id := range a.state.Queue {
			msg := a.state.Messages[id]
			if msg != nil && msg.ID == r.MessageID {
				a.state.Queue = append(a.state.Queue[:i], a.state.Queue[i+1:]...)
				msg.QueueState = "cancelled"
				a.record("message.cancelled", "", map[string]string{"message_id": msg.ID})
				if err := a.persist(); err != nil {
					return err
				}
				a.checkClose()
				return nil
			}
		}
		return failure("NOT_FOUND", "queued message is unavailable")
	}
	active := a.state.Session.ActiveTurn
	if r.TurnID != "" && r.TurnID != active || r.ExpectedActiveTurn != nil && *r.ExpectedActiveTurn != active {
		return failure("NOT_FOUND", "specified turn is not active")
	}
	if t := a.state.Turns[active]; t != nil {
		if err := a.interruptActive(t, "interrupted"); err != nil {
			return err
		}
	}
	if r.ClearQueue {
		a.clearQueue()
		if err := a.persist(); err != nil {
			return err
		}
		a.checkClose()
	}
	return nil
}

func (a *adapter) interruptActive(t *Turn, reason string) error {
	if t.ProviderTurnID == "" {
		return failure("OUTCOME_UNKNOWN", "active turn has no confirmed provider ID")
	}
	if a.state.InterruptReason != "" {
		return nil
	}
	a.state.InterruptReason = reason
	a.record("turn.interrupt_requested", t.ID, map[string]string{"reason": reason})
	if err := a.persist(); err != nil {
		return err
	}
	err := a.interruptTurn(t)
	if err != nil {
		if knownRejection(err) || a.harness != nil && isHarnessRejection(err) {
			a.state.InterruptReason = ""
			_ = a.persist()
			return failure("TURN_NOT_INTERRUPTED", a.harnessName()+" rejected the targeted interruption")
		}
		return failure("OUTCOME_UNKNOWN", a.harnessName()+" interrupt receipt is unknown")
	}
	return nil
}

// A tool can send several updates or finish before a duplicate start arrives.
func (a *adapter) countToolStep(t *Turn, id string) {
	if len(a.countedTools) >= a.toolBudget || id == "" {
		return
	}
	if _, seen := a.countedTools[id]; seen {
		return
	}
	a.countedTools[id] = struct{}{}
	if len(a.countedTools) == a.toolBudget {
		if err := a.interruptActive(t, "max_steps"); err != nil {
			var rpc *RPCError
			if errors.As(err, &rpc) {
				a.record("turn.interrupt_failed", t.ID, map[string]string{"reason": "max_steps", "error_code": rpc.Code})
			}
		}
	}
}

func (a *adapter) interruptTurn(t *Turn) error {
	if a.harness != nil {
		ctx, cancel := context.WithTimeout(a.ctx, appRequestLimit)
		defer cancel()
		return a.harness.Interrupt(ctx, t.ProviderTurnID)
	}
	return a.rpc("turn/interrupt", map[string]string{"threadId": a.state.Session.ProviderSessionID, "turnId": t.ProviderTurnID}, nil)
}

func (a *adapter) closeSession(whenDone bool) error {
	s := &a.state.Session
	if s.State == "closed" {
		return nil
	}
	if whenDone && (s.ActiveTurn != "" || len(a.state.Queue) > 0 || len(a.state.Tools) > 0) {
		s.CloseWhenDone = true
		a.record("session.close_pending", "", nil)
		return a.persist()
	}
	a.clearQueue()
	if t := a.state.Turns[s.ActiveTurn]; t != nil {
		_ = a.interruptActive(t, "interrupted")
		a.finish(t, "interrupted", "")
	}
	return a.markClosed()
}

func (a *adapter) clearQueue() {
	for _, id := range a.state.Queue {
		msg := a.state.Messages[id]
		msg.QueueState = "cancelled"
		a.record("message.cancelled", "", map[string]string{"message_id": msg.ID})
	}
	a.state.Queue = nil
}

func (a *adapter) checkClose() {
	s := &a.state.Session
	if s.CloseWhenDone && s.ActiveTurn == "" && len(a.state.Queue) == 0 && len(a.state.Tools) == 0 {
		_ = a.markClosed()
	}
}

func (a *adapter) canReclaimIdle() bool {
	s := &a.state.Session
	return a.cfg.IdleReclaim && s.State == "idle" && s.ActiveTurn == "" &&
		len(a.state.Queue) == 0 && len(a.state.Tools) == 0 && a.fatal == nil
}

func (a *adapter) maintainIdleTimer() {
	if !a.canReclaimIdle() {
		if a.idleTimer != nil {
			a.idleTimer.Stop()
			a.idleTimer = nil
		}
		return
	}
	if a.idleTimer == nil {
		var timer *time.Timer
		timer = time.AfterFunc(60*time.Second, func() { a.reclaimIdle(timer) })
		a.idleTimer = timer
	}
}

func (a *adapter) reclaimIdle(timer *time.Timer) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.idleTimer != timer || !a.canReclaimIdle() || a.ctx.Err() != nil || !bindingMatches(a.state) {
		return
	}
	a.state.Session.State = "dormant"
	a.record("session.idle_reclaimed", "", nil)
	_ = a.persist()
	a.stop()
}

func (a *adapter) markClosed() error {
	s := &a.state.Session
	s.State, s.CloseWhenDone, s.Error = "closed", false, ""
	clear(a.state.Tools)
	a.record("session.closed", "", nil)
	if err := a.persist(); err != nil {
		return err
	}
	a.stop()
	return nil
}

func (a *adapter) finish(t *Turn, reason, message string) {
	a.finishWithBoundary(t, reason, message, t.ProviderTurnID)
}

func (a *adapter) finishWithBoundary(t *Turn, reason, message, boundaryID string) {
	if t.FinishedAt != nil {
		return
	}
	if a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
	a.toolBudget, a.countedTools = 0, nil
	now := time.Now().UTC()
	t.FinishedAt, t.FinishReason, t.Error = &now, reason, message
	t.BackgroundCount = len(a.state.Tools)
	s := &a.state.Session
	s.State, s.ActiveTurn, s.Error = "idle", "", ""
	a.state.InterruptReason = ""
	a.record("turn.finished", t.ID, map[string]any{"turn_id": t.ID, "finish_reason": reason, "usage": t.Usage})
	if reason == "done" && boundaryID != "" {
		a.saveBoundary(boundaryID, now)
	}
}

func (a *adapter) saveBoundary(boundaryID string, completed time.Time) {
	s := &a.state.Session
	s.Boundary = &Boundary{ProviderSessionID: s.ProviderSessionID, ProviderTurnID: boundaryID,
		Seq: s.LastSeq, CompletedAt: completed, SourceMachineID: s.MachineID, SourceExecutionEpoch: s.ExecutionEpoch}
}

func (a *adapter) reconcile(t *Turn) error {
	var reply struct {
		Thread struct {
			Turns []providerTurn `json:"turns"`
		} `json:"thread"`
	}
	err := a.rpc("thread/read", map[string]any{"threadId": a.state.Session.ProviderSessionID, "includeTurns": true}, &reply)
	if err != nil {
		return err
	}
	for _, candidate := range reply.Thread.Turns {
		match := candidate.ID == t.ProviderTurnID
		if !match && t.ProviderTurnID == "" && len(t.MessageIDs) > 0 {
			for _, item := range candidate.Items {
				if item.ClientID == t.MessageIDs[0] {
					match = true
				}
			}
		}
		if !match {
			continue
		}
		t.ProviderTurnID = candidate.ID
		a.proveMessages(t, candidate.Items)
		if candidate.Status != "inProgress" {
			a.finishProvider(t, candidate)
			return nil
		}
		break
	}
	// A previous app-server lifetime no longer owns a running turn. Preserve
	// its receipt and require explicit user input to continue.
	a.finish(t, "unknown", "previous execution ended without a completed provider turn")
	return nil
}

func (a *adapter) proveMessages(t *Turn, items []providerItem) {
	for _, item := range items {
		if item.Type != "userMessage" || item.ClientID == "" {
			continue
		}
		for _, msg := range a.state.Messages {
			if msg.ID == item.ClientID && msg.QueueState == "dispatching" {
				delivery := "joined"
				if len(t.MessageIDs) > 0 && t.MessageIDs[0] == msg.ID {
					delivery = "started"
				}
				a.confirmMessage(t, msg, delivery)
				a.record("message.delivery", t.ID, messageReceipt(msg).Message)
				break
			}
		}
	}
}

func (a *adapter) finishProvider(t *Turn, turn providerTurn) {
	a.proveMessages(t, turn.Items)
	for _, item := range turn.Items {
		if item.Type == "agentMessage" && item.Text != "" {
			t.LastReply = item.Text
		}
	}
	switch turn.Status {
	case "completed":
		a.finish(t, "done", "")
	case "interrupted":
		reason := a.state.InterruptReason
		if reason == "" {
			reason = "interrupted"
		}
		a.finish(t, reason, "")
	case "failed":
		reason := "failed"
		if turn.Error != nil {
			switch strings.Trim(string(turn.Error.Info), "\"") {
			case "contextWindowExceeded":
				reason = "max_tokens"
			case "sandboxError":
				reason = "refused"
			}
		}
		a.finish(t, reason, "Codex reported turn failure")
	default:
		a.finish(t, "unknown", "Codex returned an unrecognized turn status")
	}
}

func bindingMatches(state diskState) bool {
	if state.BindingNonce == "" {
		return true
	}
	var current struct {
		MachineID string `json:"machine_id"`
		Nonce     string `json:"nonce"`
	}
	err := readJSON(filepath.Join("/var/lib/sandbox-taskd", "binding.json"), &current)
	return err == nil && current.MachineID == state.Session.MachineID && current.Nonce == state.BindingNonce
}
