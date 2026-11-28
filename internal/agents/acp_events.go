package agents

import (
	"context"
	"encoding/json"
	"strings"
)

type acpContent struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type acpPrompt struct {
	id              string
	messageID       string
	reply           strings.Builder
	breakReply      bool
	cancelRequested bool
}

type acpProviderRequest struct {
	id      json.RawMessage
	method  string
	turnID  string
	options map[string]struct{}
}

type acpSessionUpdate struct {
	SessionID string          `json:"sessionId"`
	Update    json.RawMessage `json:"update"`
}

type acpUpdate struct {
	Type      string          `json:"sessionUpdate"`
	Status    string          `json:"status"`
	ToolID    string          `json:"toolCallId"`
	MessageID string          `json:"messageId"`
	Content   json.RawMessage `json:"content"`
}

func (h *acpHarness) Start(ctx context.Context, input harnessPrompt) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case h.sessionID == "" || h.exited:
		return "", failure("SESSION_UNAVAILABLE", "Antigravity ACP session is unavailable")
	case h.prompt != nil:
		return "", failure("CONFLICT", "Antigravity ACP already has an active turn")
	case input.MaxSteps != 0:
		return "", failure("CAPABILITY_UNSUPPORTED", "Antigravity ACP has no per-turn max steps limit")
	case input.ID == "":
		return "", failure("INVALID_REQUEST", "Antigravity ACP requires a turn correlation ID")
	}
	prompt := &acpPrompt{id: input.ID}
	h.prompt = prompt
	// ACP v1 answers session/prompt at completion. A successful pipe write
	// leaves the prompt in flight until the original response arrives.
	_, err := h.transport.sendRequest(ctx, "session/prompt", map[string]any{
		"sessionId": h.sessionID, "prompt": []acpContent{{Type: "text", Text: input.Input}},
	}, func(frame acpFrame) { h.finishPrompt(prompt, frame) })
	if err != nil {
		h.prompt = nil
		return "", err
	}
	return prompt.id, nil
}

func (h *acpHarness) Interrupt(ctx context.Context, turnID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.prompt == nil || h.prompt.id != turnID {
		return failure("CONFLICT", "Antigravity ACP turn is no longer active")
	}
	if h.prompt.cancelRequested {
		return nil
	}
	if err := h.transport.write(ctx, acpFrame{Method: "session/cancel", Params: acpJSON(map[string]string{
		"sessionId": h.sessionID,
	})}); err != nil {
		return err
	}
	h.prompt.cancelRequested = true
	return h.cancelRequests(ctx, turnID)
}

func (h *acpHarness) Respond(ctx context.Context, requestID string, raw json.RawMessage) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	request, ok := h.requests[requestID]
	if !ok {
		return failure("NOT_FOUND", "Antigravity ACP request is no longer active")
	}
	if len(raw) > 64<<10 || !request.valid(raw) {
		return failure("INVALID_REQUEST", "Antigravity ACP response does not match the provider request")
	}
	return h.resolveRequest(ctx, requestID, request, raw)
}

func (request acpProviderRequest) valid(raw json.RawMessage) bool {
	if request.method == "session/request_permission" {
		var response struct {
			Outcome struct {
				State  string `json:"outcome"`
				Option string `json:"optionId"`
			} `json:"outcome"`
		}
		if json.Unmarshal(raw, &response) != nil {
			return false
		}
		_, found := request.options[response.Outcome.Option]
		return response.Outcome.State == "selected" && found || response.Outcome.State == "cancelled" && response.Outcome.Option == ""
	}
	var response struct {
		Action  string                     `json:"action"`
		Content map[string]json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &response) != nil {
		return false
	}
	switch response.Action {
	case "accept", "decline", "cancel":
		return true
	}
	return false
}

func (h *acpHarness) resolveRequest(ctx context.Context, id string, request acpProviderRequest, raw json.RawMessage) error {
	if err := h.transport.write(ctx, acpFrame{ID: request.id, Result: raw}); err != nil {
		return err
	}
	delete(h.requests, id)
	h.emit(harnessEvent{Type: "provider.request_resolved", TurnID: request.turnID, RequestID: id})
	return nil
}

func acpCancelResponse(method string) json.RawMessage {
	if method == "session/request_permission" {
		return json.RawMessage(`{"outcome":{"outcome":"cancelled"}}`)
	}
	return json.RawMessage(`{"action":"cancel"}`)
}

func (h *acpHarness) cancelRequests(ctx context.Context, turnID string) error {
	for id, request := range h.requests {
		if request.turnID == turnID {
			if err := h.resolveRequest(ctx, id, request, acpCancelResponse(request.method)); err != nil {
				return err
			}
		}
	}
	return nil
}

func acpJSON(payload any) json.RawMessage {
	wire, _ := json.Marshal(payload)
	return wire
}

// The transport invokes both notifications and prompt responses in stream order.
func (h *acpHarness) receive(frame acpFrame) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(frame.ID) > 0 && string(frame.ID) != "null" {
		h.receiveRequest(frame)
		return
	}
	if frame.Method != "session/update" || h.sessionID == "" {
		return
	}
	var envelope acpSessionUpdate
	if json.Unmarshal(frame.Params, &envelope) != nil || envelope.SessionID != h.sessionID {
		return
	}
	var fields acpUpdate
	if json.Unmarshal(envelope.Update, &fields) != nil {
		return
	}
	event := harnessEvent{ItemID: fields.MessageID}
	if h.prompt != nil {
		event.TurnID = h.prompt.id
	}
	switch fields.Type {
	case "agent_message_chunk", "agent_thought_chunk":
		var content acpContent
		if h.prompt == nil || json.Unmarshal(fields.Content, &content) != nil || content.Type != "text" || content.Text == "" {
			return
		}
		event.Text = content.Text
		if fields.Type == "agent_message_chunk" {
			h.appendReply(fields.MessageID, content.Text)
			event.Type = "message.delta"
		} else {
			event.Type, event.Payload = "thinking.delta", acpJSON(map[string]string{"item_id": fields.MessageID, "delta": content.Text})
		}
	case "tool_call", "tool_call_update":
		h.toolUpdate(fields, envelope.Update)
		return
	case "plan", "plan_update":
		event.Type, event.Payload = "plan.updated", envelope.Update
	case "usage_update":
		event.Type = "usage"
		event.Payload = acpJSON(map[string]any{"scope": "session_context", "provider": envelope.Update})
	default:
		return
	}
	h.emit(event)
}

func (h *acpHarness) appendReply(messageID, text string) {
	prompt := h.prompt
	if prompt.breakReply || (messageID != "" && prompt.messageID != "" && messageID != prompt.messageID) {
		prompt.reply.Reset()
	}
	prompt.breakReply = false
	prompt.messageID = messageID
	// Keep the committed reply within the existing Agent Session document limit.
	if remaining := maxDocument/16 - prompt.reply.Len(); remaining > 0 {
		if len(text) > remaining {
			text = text[:remaining]
		}
		prompt.reply.WriteString(text)
	}
}

func (h *acpHarness) toolUpdate(fields acpUpdate, raw json.RawMessage) {
	if fields.ToolID == "" {
		return
	}
	event := harnessEvent{ItemID: fields.ToolID, Payload: raw}
	turnID, exists := h.tools[fields.ToolID]
	switch fields.Status {
	case "completed", "failed", "cancelled":
		if !exists {
			return
		}
		delete(h.tools, fields.ToolID)
		event.Type, event.TurnID = "tool.finished", turnID
	case "", "pending", "in_progress":
		if exists || h.prompt == nil || (fields.Status == "" && fields.Type != "tool_call") {
			return
		}
		h.tools[fields.ToolID] = h.prompt.id
		h.prompt.breakReply = true
		event.Type, event.TurnID = "tool.started", h.prompt.id
	default:
		return
	}
	h.emit(event)
}

func (h *acpHarness) receiveRequest(frame acpFrame) {
	ctx, cancel := context.WithTimeout(h.transport.ctx, appRequestLimit)
	defer cancel()
	var params struct {
		SessionID string `json:"sessionId"`
		Mode      string `json:"mode"`
		Options   []struct {
			ID string `json:"optionId"`
		} `json:"options"`
	}
	kind := ""
	switch frame.Method {
	case "session/request_permission":
		kind = "permission"
	case "elicitation/create":
		kind = "question"
	}
	if kind == "" || h.sessionID == "" || json.Unmarshal(frame.Params, &params) != nil || params.SessionID != h.sessionID ||
		(kind == "question" && params.Mode != "form") {
		_ = h.transport.write(ctx, acpFrame{ID: frame.ID, Error: &acpRPCError{Code: -32601, Message: "Request is unavailable in the managed client"}})
		return
	}
	if h.prompt == nil || h.prompt.cancelRequested {
		_ = h.transport.write(ctx, acpFrame{ID: frame.ID, Result: acpCancelResponse(frame.Method)})
		return
	}

	id := string(frame.ID)
	if _, exists := h.requests[id]; exists {
		return
	}
	request := acpProviderRequest{id: frame.ID, method: frame.Method, turnID: h.prompt.id, options: map[string]struct{}{}}
	for _, option := range params.Options {
		if option.ID != "" {
			request.options[option.ID] = struct{}{}
		}
	}
	h.requests[id] = request
	h.emit(harnessEvent{Type: "provider.blocked", TurnID: request.turnID, RequestID: id,
		Payload: acpJSON(map[string]any{"kind": kind, "method": frame.Method, "input": frame.Params})})
}

func (h *acpHarness) finishPrompt(prompt *acpPrompt, frame acpFrame) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.prompt != prompt {
		return
	}
	event := harnessEvent{Type: "turn.finished", TurnID: prompt.id, FinishReason: "unknown"}
	var result struct {
		StopReason string `json:"stopReason"`
	}
	switch {
	case frame.Error != nil:
		event.FinishReason, event.Error = "failed", frame.Error.Error()
		if frame.Error.Code == -32000 {
			h.emit(harnessEvent{Type: "provider.auth", TurnID: prompt.id,
				Payload: json.RawMessage(`{"state":"auth_required"}`)})
			event.Error = "Antigravity ACP requires authentication"
		}
	case json.Unmarshal(frame.Result, &result) == nil:
		event.FinishReason = acpFinishReason(result.StopReason)
	}

	for id, request := range h.requests {
		if request.turnID == prompt.id {
			delete(h.requests, id)
			h.emit(harnessEvent{Type: "provider.request_resolved", TurnID: prompt.id, RequestID: id})
		}
	}
	if event.FinishReason == "interrupted" {
		// A confirmed prompt cancellation has stopped all of its tool calls.
		for id, turnID := range h.tools {
			if turnID == prompt.id {
				delete(h.tools, id)
				h.emit(harnessEvent{Type: "tool.finished", TurnID: turnID, ItemID: id,
					Payload: json.RawMessage(`{"status":"cancelled"}`)})
			}
		}
	}
	if prompt.reply.Len() > 0 {
		h.emit(harnessEvent{Type: "message.completed", TurnID: prompt.id, ItemID: prompt.messageID, Text: prompt.reply.String()})
	}
	h.prompt = nil
	h.emit(event)
}

func acpFinishReason(provider string) string {
	switch provider {
	case "end_turn":
		return "done"
	case "cancelled":
		return "interrupted"
	case "max_tokens":
		return "max_tokens"
	case "max_turn_requests":
		return "max_steps"
	case "refusal":
		return "refused"
	default:
		return "unknown"
	}
}

// The adapter can be called while the Session holds its own lock. The ACP
// reader must never wait for the Session to consume events during an RPC.
func (h *acpHarness) emit(event harnessEvent) {
	if h.exited {
		return
	}
	select {
	case h.events <- event:
	default:
		h.transport.stop()
	}
}
