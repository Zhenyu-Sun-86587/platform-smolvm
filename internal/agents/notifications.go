package agents

import (
	"context"
	"encoding/json"
)

func (a *adapter) observe() {
	for frame := range a.app.inbox {
		a.mu.Lock()
		if a.fatal == nil {
			a.notification(frame)
		}
		a.mu.Unlock()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.Session.State == "closed" || a.state.Session.State == "dormant" {
		return
	}
	if a.ctx.Err() != nil {
		return
	}
	s := &a.state.Session
	if t := a.state.Turns[s.ActiveTurn]; t != nil {
		a.finish(t, "unknown", "Codex app-server connection was lost")
	}
	s.State, s.Error = "unknown", "Codex app-server connection was lost"
	a.record("session.disconnected", "", nil)
	_ = a.persist()
	a.stop()
}

type notificationFields struct {
	ThreadID      string          `json:"threadId"`
	TurnID        string          `json:"turnId"`
	ItemID        string          `json:"itemId"`
	Turn          providerTurn    `json:"turn"`
	Item          providerItem    `json:"item"`
	RequestID     json.RawMessage `json:"requestId"`
	Delta         string          `json:"delta"`
	Usage         json.RawMessage `json:"tokenUsage"`
	ProcessHandle string          `json:"processHandle"`
}

func (a *adapter) notification(frame wirePacket) {
	s := &a.state.Session
	if s.State == "closed" || !bindingMatches(a.state) {
		return
	}
	var msg notificationFields
	if json.Unmarshal(frame.Params, &msg) != nil {
		return
	}
	if msg.ThreadID != "" && msg.ThreadID != s.ProviderSessionID {
		return
	}
	t := a.state.Turns[s.ActiveTurn]
	if len(frame.ID) > 0 {
		a.providerRequest(frame, t)
		return
	}
	if frame.Method == "serverRequest/resolved" {
		delete(a.approvals, string(msg.RequestID))
		a.record("provider.request_resolved", "", map[string]string{"provider_request_id": string(msg.RequestID)})
		_ = a.persist()
		return
	}
	if frame.Method == "process/exited" {
		if msg.ProcessHandle == "" {
			return
		}
		for id, tool := range a.state.Tools {
			if tool.ProcessID == msg.ProcessHandle {
				delete(a.state.Tools, id)
				a.record("tool.finished", tool.TurnID, map[string]string{"item_id": id})
			}
		}
		_ = a.persist()
		a.checkClose()
		return
	}
	if frame.Method == "item/completed" && trackedTool(msg.Item) && msg.Item.Status != "inProgress" {
		if tool, ok := a.state.Tools[msg.Item.ID]; ok {
			delete(a.state.Tools, msg.Item.ID)
			a.record("tool.finished", tool.TurnID, map[string]string{"item_id": msg.Item.ID, "status": msg.Item.Status})
			_ = a.persist()
			a.checkClose()
		}
	}
	if t == nil || msg.ThreadID == "" {
		return
	}
	turnID := msg.TurnID
	if msg.Turn.ID != "" {
		turnID = msg.Turn.ID
	}
	if turnID == "" || t.ProviderTurnID != "" && turnID != t.ProviderTurnID {
		return
	}

	switch frame.Method {
	case "turn/started":
		if t.ProviderTurnID == "" {
			t.ProviderTurnID = turnID
			s.State, s.Error = "running", ""
			a.record("turn.started", t.ID, map[string]any{"ordinal": t.Ordinal, "provider_turn_id": turnID, "message_ids": t.MessageIDs})
		}
	case "turn/completed":
		if t.ProviderTurnID == "" {
			t.ProviderTurnID = turnID
		}
		a.finishProvider(t, msg.Turn)
	case "item/agentMessage/delta":
		a.record("message.delta", t.ID, map[string]string{"item_id": msg.ItemID, "delta": msg.Delta})
	case "item/reasoning/summaryTextDelta":
		a.record("thinking.delta", t.ID, map[string]string{"delta": msg.Delta})
	case "item/completed":
		if msg.Item.Type == "agentMessage" && msg.Item.Text != "" {
			t.LastReply = msg.Item.Text
			a.record("message.completed", t.ID, map[string]string{"item_id": msg.Item.ID, "text": msg.Item.Text, "phase": msg.Item.Phase})
		}
		a.proveMessages(t, []providerItem{msg.Item})
		if codexToolStep(msg.Item) {
			a.countToolStep(t, msg.Item.ID)
		}
	case "item/started":
		if trackedTool(msg.Item) && msg.Item.ID != "" {
			a.state.Tools[msg.Item.ID] = toolActivity{TurnID: t.ID, ProcessID: msg.Item.ProcessID}
			a.record("tool.started", t.ID, map[string]string{"item_id": msg.Item.ID, "kind": msg.Item.Type})
		}
		if codexToolStep(msg.Item) {
			a.countToolStep(t, msg.Item.ID)
		}
	case "thread/tokenUsage/updated":
		t.Usage = msg.Usage
		a.record("usage", t.ID, msg.Usage)
	case "turn/plan/updated":
		a.record("plan.updated", t.ID, frame.Params)
	case "modelProvider/authRecoveryStarted", "modelProvider/authRecoveryCompleted":
		a.record("provider.auth", t.ID, map[string]string{"method": frame.Method})
	default:
		return
	}
	if err := a.persist(); err != nil {
		return
	}
	if frame.Method == "turn/completed" {
		a.advance()
	}
}

func codexToolStep(item providerItem) bool {
	switch item.Type {
	case "webSearch", "imageGeneration", "collabAgentToolCall":
		return true
	default:
		return trackedTool(item)
	}
}

func trackedTool(item providerItem) bool {
	switch item.Type {
	case "commandExecution", "mcpToolCall", "dynamicToolCall", "fileChange":
		return true
	default:
		return false
	}
}

func (a *adapter) providerRequest(frame wirePacket, t *Turn) {
	var kind string
	switch frame.Method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/permissions/requestApproval":
		kind = "permission"
	case "item/tool/requestUserInput", "mcpServer/elicitation/request":
		kind = "question"
	case "account/chatgptAuthTokens/refresh":
		a.record("provider.auth", "", map[string]string{"state": "refresh_required"})
		_ = a.persist()
		_ = a.app.decline(frame.ID)
		return
	default:
		_ = a.app.decline(frame.ID)
		return
	}
	if t == nil {
		_ = a.app.decline(frame.ID)
		return
	}
	var requestID any
	if json.Unmarshal(frame.ID, &requestID) != nil {
		return
	}
	a.approvals[string(frame.ID)] = frame.ID
	a.record("provider.blocked", t.ID, map[string]any{"kind": kind, "method": frame.Method, "provider_request_id": string(frame.ID), "input": frame.Params})
	_ = a.persist()
}

func (a *adapter) respond(r Request) error {
	id, ok := a.approvals[r.ProviderRequestID]
	if !ok {
		return failure("NOT_FOUND", "provider request is no longer active")
	}
	var object map[string]json.RawMessage
	if len(r.ProviderResponse) > 64<<10 || json.Unmarshal(r.ProviderResponse, &object) != nil || object == nil {
		return failure("INVALID_REQUEST", "provider response must be an object")
	}
	var err error
	if a.harness != nil {
		ctx, cancel := context.WithTimeout(a.ctx, appRequestLimit)
		defer cancel()
		err = a.harness.Respond(ctx, r.ProviderRequestID, r.ProviderResponse)
		if isHarnessRejection(err) {
			return err
		}
	} else {
		err = a.app.respond(id, r.ProviderResponse)
	}
	if err != nil {
		return failure("OUTCOME_UNKNOWN", "provider response delivery is unknown")
	}
	delete(a.approvals, r.ProviderRequestID)
	a.record("provider.response_sent", "", map[string]string{"provider_request_id": r.ProviderRequestID})
	return a.persist()
}
