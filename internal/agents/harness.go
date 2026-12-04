package agents

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

type managedHarness interface {
	// Initialize resumes the saved provider session, branches at cfg.Boundary,
	// or prepares a new session. A branch must be verified before it is returned.
	Initialize(context.Context, string) (harnessSession, error)
	// Start returns when the prompt is dispatched, independently of its result.
	Start(context.Context, harnessPrompt) (string, error)
	Interrupt(context.Context, string) error
	Respond(context.Context, string, json.RawMessage) error
	Events() <-chan harnessEvent
	Close()
}

type steeringHarness interface {
	Steer(context.Context, string, string, string) error
}

type harnessSession struct {
	Descriptor        HarnessDescriptor
	ProviderSessionID string
	Model             string
	Effort            string
	BoundaryID        string
	MaxSteps          bool
}

type harnessPrompt struct {
	ID       string
	Input    string
	MaxSteps int
}

type harnessEvent struct {
	TurnID            string
	Type              string
	ItemID            string
	Text              string
	FinishReason      string
	Error             string
	BoundaryID        string
	ProviderSessionID string
	RequestID         string
	Payload           json.RawMessage
	Background        bool
	TurnUsage         bool
}

func discover(parent context.Context) Response {
	ctx, cancel := context.WithTimeout(parent, 11*time.Second)
	defer cancel()
	reply := Response{Harnesses: make([]HarnessDescriptor, 3)}
	env := harnessEnvironment()
	var probes sync.WaitGroup
	probes.Go(func() { reply.Harnesses[0] = discoverCodex(ctx) })
	probes.Go(func() { reply.Harnesses[1] = discoverClaudeHarness(ctx, env) })
	probes.Go(func() { reply.Harnesses[2] = discoverACPHarness(ctx, env) })
	probes.Go(func() {
		rex := defaultRex()
		if info, err := rex.probe(ctx); err == nil {
			reply.Rex = &info
		}
	})
	probes.Wait()
	return reply
}

// Managed Debian guests offer the pinned provider installer. Provision only
// the explicitly selected provider, inside the target VM, on its first use.
func ensureHarnessInstalled(ctx context.Context, harness, installer string) error {
	var binary string
	switch harness {
	case "codex":
		binary = "codex"
	case "claude":
		binary = filepath.Join(claudeBridgeDir, "bin", "node")
	case "antigravity":
		binary = "agy"
	default:
		return nil
	}
	if _, err := exec.LookPath(binary); err == nil {
		return nil
	}
	if _, err := os.Stat(installer); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	setup, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(setup, installer, harness)
	cmd.Dir = "/"
	// Model accounts and per-session overrides are unnecessary for downloading
	// publicly distributed provider binaries.
	cmd.Env = []string{"HOME=/root", "PATH=/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C"}
	if err := cmd.Run(); err != nil {
		return failure("CAPABILITY_UNSUPPORTED", "Could not install "+harness+" in the target machine. Run sudo sandboxctl-install-agent "+harness+" there to see the installer output.")
	}
	return nil
}

func (a *adapter) initialize() error {
	if err := ensureHarnessInstalled(a.ctx, a.cfg.Harness, "/usr/local/sbin/sandboxctl-install-agent"); err != nil {
		return err
	}
	if a.cfg.Harness == "codex" {
		return a.initializeCodex()
	}
	if a.state.Session.HarnessVersion != "" {
		a.cfg.Instructions = a.state.Instructions
	} else if id := a.cfg.BranchSourceSessionID; id != "" {
		source, err := load(directory(id))
		if err != nil || source.Session.ID != id || source.Session.Harness != a.cfg.Harness {
			return failure("BRANCH_BOUNDARY_MISMATCH", "saved source Agent Session was not available in the child")
		}
		a.cfg.Instructions = source.Instructions
	}
	a.state.Instructions = a.cfg.Instructions
	var err error
	switch a.cfg.Harness {
	case "claude":
		a.harness, err = openClaudeHarness(a.ctx, a.cfg, harnessEnvironment())
	case "antigravity":
		a.harness, err = openACPHarness(a.ctx, a.cfg, harnessEnvironment())
	default:
		return failure("CAPABILITY_UNSUPPORTED", "managed Harness is unavailable in this Guest")
	}
	if err != nil {
		return err
	}
	return a.initializeHarness()
}

func (a *adapter) initializeHarness() error {
	s := &a.state.Session
	providerID := s.ProviderSessionID
	ctx, cancel := context.WithTimeout(a.ctx, appRequestLimit)
	defer cancel()
	session, err := a.harness.Initialize(ctx, providerID)
	if err != nil {
		return err
	}
	d := session.Descriptor
	if d.Harness != a.cfg.Harness || !d.Available || d.InstalledVersion == "" ||
		providerID != "" && (session.ProviderSessionID != providerID || session.Model != s.Model || session.Effort != s.Effort) {
		return failure("SESSION_CONFIG_MISMATCH", "Harness returned a different session configuration")
	}
	if source := a.cfg.Boundary; providerID == "" && source != nil &&
		(!d.ForkBoundaryCapability || session.BoundaryID == "" || session.ProviderSessionID == "" ||
			session.ProviderSessionID == source.ProviderSessionID) {
		return failure("BRANCH_BOUNDARY_MISMATCH", "Harness did not prove the completed boundary in a distinct child session")
	}
	a.maxSteps, a.midTurn, a.forkBoundary = session.MaxSteps, d.MidTurnInput, d.ForkBoundaryCapability
	s.ProviderSessionID, s.HarnessVersion = session.ProviderSessionID, d.InstalledVersion
	s.Model, s.Effort, s.State, s.Error = session.Model, session.Effort, "idle", ""
	s.GuestAccount = a.cfg.GuestAccount
	// A restarted provider cannot report the outcome of tools or a prompt that
	// belonged to its previous transport. Preserve the receipt without replay.
	a.releaseHarnessTools("", true)
	if active := a.state.Turns[s.ActiveTurn]; active != nil {
		a.finishHarnessTurn(active, "unknown", "previous execution ended without a confirmed provider result", "")
	}
	if providerID != "" {
		a.record("session.resumed", "", nil)
	} else {
		a.record("session.started", "", map[string]string{"harness_version": d.InstalledVersion, "model": s.Model, "effort": s.Effort})
		if a.cfg.BranchSourceSessionID != "" {
			a.record("session.branched", "", map[string]any{"source_session_id": a.cfg.BranchSourceSessionID, "source_boundary": a.cfg.Boundary})
			if source := a.cfg.Boundary; source != nil {
				s.OriginBoundary = source
				a.saveBoundary(session.BoundaryID, source.CompletedAt)
			}
		}
	}
	return a.persist()
}

func (a *adapter) closeProvider() {
	if a.harness != nil {
		a.harness.Close()
	} else if a.app != nil {
		a.app.close()
	}
}

func (a *adapter) startHarnessTurn(t *Turn, m *Message) (string, error) {
	ctx, cancel := context.WithTimeout(a.ctx, appRequestLimit)
	defer cancel()
	return a.harness.Start(ctx, harnessPrompt{ID: t.ID, Input: m.Input, MaxSteps: a.messageStepLimit(m)})
}

func (a *adapter) observeHarness() {
	for event := range a.harness.Events() {
		a.mu.Lock()
		if a.fatal == nil {
			a.harnessNotification(event)
		}
		a.mu.Unlock()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.Session.State != "closed" && a.state.Session.State != "dormant" && a.ctx.Err() == nil {
		a.harnessDisconnected("Harness connection was lost")
	}
}

func (a *adapter) harnessDisconnected(message string) {
	s := &a.state.Session
	a.releaseHarnessTools("", true)
	if t := a.state.Turns[s.ActiveTurn]; t != nil {
		a.finishHarnessTurn(t, "unknown", message, "")
	}
	s.State, s.Error = "unknown", message
	a.record("session.disconnected", "", nil)
	_ = a.persist()
	a.stop()
}

func (a *adapter) harnessNotification(e harnessEvent) {
	s := &a.state.Session
	if s.State == "closed" || a.ctx.Err() != nil || !bindingMatches(a.state) {
		return
	}
	t := a.state.Turns[s.ActiveTurn]
	if e.Type == "tool.started" && e.Background && e.ItemID != "" {
		turnID := ""
		for _, turn := range a.state.Turns {
			if turn.ProviderTurnID == e.TurnID && e.TurnID != "" {
				turnID = turn.ID
				break
			}
		}
		a.state.Tools[e.ItemID] = toolActivity{TurnID: turnID, Background: true}
		a.record(e.Type, turnID, harnessToolPayload(e))
		_ = a.persist()
		return
	}
	if e.Type == "tool.finished" {
		if tool, ok := a.state.Tools[e.ItemID]; ok {
			delete(a.state.Tools, e.ItemID)
			a.record("tool.finished", tool.TurnID, harnessToolPayload(e))
			_ = a.persist()
		}
		a.advance()
		return
	}
	if e.Type == "provider.auth" {
		a.record(e.Type, "", e.Payload)
		_ = a.persist()
		return
	}
	if e.Type == "provider.request_resolved" {
		if _, ok := a.approvals[e.RequestID]; ok {
			delete(a.approvals, e.RequestID)
			a.record(e.Type, "", map[string]string{"provider_request_id": e.RequestID})
			_ = a.persist()
		}
		return
	}
	switch e.Type {
	case "task.started", "task.updated", "task.progress", "task.completed":
		// A background task may continue reporting after the creating
		// turn finished, including while another prompt is active.
		turnID := ""
		if e.TurnID != "" {
			for _, turn := range a.state.Turns {
				if turn.ProviderTurnID == e.TurnID {
					turnID = turn.ID
					break
				}
			}
		}
		a.record(e.Type, turnID, e.Payload)
		_ = a.persist()
		return
	}
	if t == nil || e.TurnID == "" {
		return
	}
	if t.ProviderTurnID == "" && e.TurnID == t.ID {
		// A provider event can confirm an otherwise ambiguous dispatch only
		// when it carries the correlation ID given to the original prompt.
		for _, msg := range a.state.Messages {
			if msg.TargetTurn == t.ID && msg.QueueState == "dispatching" {
				a.confirmTurnStart(t, msg, e.TurnID)
				break
			}
		}
	}
	if e.TurnID != t.ProviderTurnID {
		return
	}
	if e.ProviderSessionID != "" && e.ProviderSessionID != s.ProviderSessionID {
		if s.ProviderSessionID != "" {
			a.harnessDisconnected("Harness returned a different provider session")
			return
		}
		s.ProviderSessionID = e.ProviderSessionID
		a.record("session.provider_bound", "", map[string]string{"provider_session_id": s.ProviderSessionID})
	}
	switch e.Type {
	case "session.provider_bound":
	case "message.joined", "message.steer_unknown":
		for _, message := range a.state.Messages {
			if message.ID != e.ItemID || message.TargetTurn != t.ID || message.QueueState != "dispatching" {
				continue
			}
			if e.Type == "message.joined" {
				a.confirmMessage(t, message, "joined")
			} else {
				message.QueueState, message.ErrorCode = "failed", "AGENT_DELIVERY_UNKNOWN"
			}
			a.record("message.delivery", t.ID, messageReceipt(message).Message)
			break
		}
	case "message.delta":
		a.record(e.Type, t.ID, map[string]string{"item_id": e.ItemID, "delta": e.Text})
	case "message.completed":
		t.LastReply = e.Text
		a.record(e.Type, t.ID, map[string]string{"item_id": e.ItemID, "text": e.Text})
	case "tool.started":
		if e.ItemID == "" {
			return
		}
		a.state.Tools[e.ItemID] = toolActivity{TurnID: t.ID, Background: e.Background}
		a.record(e.Type, t.ID, harnessToolPayload(e))
		a.countToolStep(t, e.ItemID)
	case "usage":
		if e.TurnUsage {
			t.Usage = e.Payload
		}
		a.record(e.Type, t.ID, e.Payload)
	case "plan.updated":
		a.record(e.Type, t.ID, e.Payload)
	case "thinking.delta":
		if len(e.Payload) == 0 {
			a.record(e.Type, t.ID, map[string]string{"delta": e.Text})
		} else {
			a.record(e.Type, t.ID, e.Payload)
		}
	case "provider.blocked":
		var payload map[string]any
		if e.RequestID == "" || json.Unmarshal(e.Payload, &payload) != nil || payload == nil {
			return
		}
		payload["provider_request_id"] = e.RequestID
		a.approvals[e.RequestID] = nil
		a.record(e.Type, t.ID, payload)
	case "turn.finished":
		reason := e.FinishReason
		if reason == "interrupted" && a.state.InterruptReason != "" {
			reason = a.state.InterruptReason
		}
		a.releaseHarnessTools(t.ID, false)
		for requestID := range a.approvals {
			delete(a.approvals, requestID)
			a.record("provider.request_resolved", t.ID, map[string]string{"provider_request_id": requestID})
		}
		a.finishHarnessTurn(t, reason, e.Error, e.BoundaryID)
	default:
		return
	}
	if err := a.persist(); err == nil && e.Type == "turn.finished" {
		a.advance()
	}
}

func harnessToolPayload(e harnessEvent) map[string]any {
	payload := make(map[string]any)
	if len(e.Payload) != 0 {
		_ = json.Unmarshal(e.Payload, &payload)
		if payload == nil {
			payload = make(map[string]any)
		}
	}
	payload["item_id"] = e.ItemID
	return payload
}

func (a *adapter) releaseHarnessTools(turnID string, all bool) {
	for id, tool := range a.state.Tools {
		if all || tool.TurnID == turnID && !tool.Background {
			delete(a.state.Tools, id)
			a.record("tool.finished", tool.TurnID, map[string]string{"item_id": id, "status": "unknown"})
		}
	}
}

func (a *adapter) finishHarnessTurn(t *Turn, reason, message, boundary string) {
	switch reason {
	case "done", "interrupted", "timeout", "max_steps", "max_tokens", "refused", "failed", "unknown":
	default:
		reason = "unknown"
	}
	if reason == "done" {
		if !a.forkBoundary || a.state.Session.ProviderSessionID == "" {
			boundary = ""
		}
		a.state.UnverifiedBranch = boundary == ""
	}
	a.finishWithBoundary(t, reason, message, boundary)
}

func isHarnessRejection(err error) bool {
	var rejection *RPCError
	return errors.As(err, &rejection) && rejection.Code != "OUTCOME_UNKNOWN"
}
