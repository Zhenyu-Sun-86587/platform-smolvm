package agents

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const claudeBridgeDir = "/opt/sandbox-agent-session-claude"

type claudeBridgeEvent struct {
	TurnID            string          `json:"turn_id"`
	Type              string          `json:"type"`
	ItemID            string          `json:"item_id"`
	Text              string          `json:"text"`
	FinishReason      string          `json:"finish_reason"`
	Error             string          `json:"error"`
	BoundaryID        string          `json:"boundary_id"`
	ProviderSessionID string          `json:"provider_session_id"`
	RequestID         string          `json:"request_id"`
	Payload           json.RawMessage `json:"payload"`
	Background        bool            `json:"background"`
	TurnUsage         bool            `json:"turn_usage"`
}

type claudeBridgePacket struct {
	ID     uint64             `json:"id"`
	Result json.RawMessage    `json:"result"`
	Error  *RPCError          `json:"error"`
	Event  *claudeBridgeEvent `json:"event"`
}

type claudeHarness struct {
	cfg     Config
	process *exec.Cmd
	stdin   io.WriteCloser
	cancel  context.CancelFunc
	events  chan harnessEvent
	done    chan struct{}

	writeMu   sync.Mutex
	mu        sync.Mutex
	pending   map[uint64]chan claudeBridgePacket
	requestID uint64
	close     sync.Once
}

func openClaudeHarness(ctx context.Context, cfg Config, env []string) (managedHarness, error) {
	return launchClaudeHarness(ctx, cfg, env, claudeBridgeDir+"/bin/node", claudeBridgeDir+"/bridge.mjs")
}

func launchClaudeHarness(parent context.Context, cfg Config, env []string, node, bridge string) (*claudeHarness, error) {
	ctx, cancel := context.WithCancel(parent)
	cmd := exec.CommandContext(ctx, node, bridge, "serve")
	cmd.Dir, cmd.Env, cmd.Stderr = cfg.Cwd, claudeEnvironment(env), io.Discard
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, failure("CAPABILITY_UNSUPPORTED", "Claude Agent SDK bridge is unavailable in this Guest")
	}
	h := &claudeHarness{cfg: cfg, process: cmd, stdin: stdin, cancel: cancel,
		pending: map[uint64]chan claudeBridgePacket{}, events: make(chan harnessEvent, 1024), done: make(chan struct{})}
	go h.read(stdout)
	return h, nil
}

func claudeEnvironment(env []string) []string {
	claudeEnv := make([]string, 0, len(env)+3)
	for _, pair := range env {
		name, _, _ := strings.Cut(pair, "=")
		switch name {
		case "DISABLE_TELEMETRY", "DISABLE_ERROR_REPORTING", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", "CLAUDE_CODE_RESUME_INTERRUPTED_TURN":
			continue
		}
		claudeEnv = append(claudeEnv, pair)
	}
	return append(claudeEnv, "DISABLE_TELEMETRY=1", "DISABLE_ERROR_REPORTING=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1")
}

func (h *claudeHarness) read(stdout io.Reader) {
	defer close(h.done)
	defer close(h.events)
	defer h.process.Wait()
	defer h.cancel()
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 32<<10), maxDocument)
	for scanner.Scan() {
		var packet claudeBridgePacket
		if err := json.Unmarshal(scanner.Bytes(), &packet); err != nil {
			return
		}
		if packet.ID != 0 {
			h.mu.Lock()
			response := h.pending[packet.ID]
			h.mu.Unlock()
			if response != nil {
				select {
				case response <- packet:
				default:
				}
			}
			continue
		}
		event := packet.Event
		if event == nil || event.Type == "" {
			return
		}
		select {
		case h.events <- harnessEvent{
			TurnID: event.TurnID, Type: event.Type, ItemID: event.ItemID, Text: event.Text,
			FinishReason: event.FinishReason, Error: event.Error, BoundaryID: event.BoundaryID,
			ProviderSessionID: event.ProviderSessionID, RequestID: event.RequestID, Payload: event.Payload,
			Background: event.Background, TurnUsage: event.TurnUsage,
		}:
		default:
			// Reconcile through the shared session's disconnect path if events cannot be delivered.
			return
		}
	}
}

func (h *claudeHarness) rpc(ctx context.Context, method string, params any, result any) error {
	response := make(chan claudeBridgePacket, 1)
	h.mu.Lock()
	h.requestID++
	id := h.requestID
	h.pending[id] = response
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.pending, id)
		h.mu.Unlock()
	}()
	packet := struct {
		ID     uint64 `json:"id"`
		Method string `json:"method"`
		Params any    `json:"params"`
	}{id, method, params}
	if err := h.write(ctx, packet); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-h.done:
		select {
		case reply := <-response:
			return claudeReply(reply, result)
		default:
			return errors.New("Claude Agent SDK bridge disconnected")
		}
	case reply := <-response:
		return claudeReply(reply, result)
	}
}

func (h *claudeHarness) write(ctx context.Context, packet any) error {
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(appRequestLimit)
	}
	if file, ok := h.stdin.(*os.File); ok {
		_ = file.SetWriteDeadline(deadline)
	}
	return json.NewEncoder(h.stdin).Encode(packet)
}

func claudeReply(reply claudeBridgePacket, result any) error {
	if reply.Error != nil {
		return reply.Error
	}
	if len(reply.Result) == 0 {
		return errors.New("Claude Agent SDK bridge returned no result")
	}
	if result != nil {
		return json.Unmarshal(reply.Result, result)
	}
	return nil
}

func (h *claudeHarness) initialize(ctx context.Context, saved string, probe bool) (harnessSession, error) {
	request := struct {
		Cwd          string    `json:"cwd"`
		Saved        string    `json:"provider_session_id"`
		Boundary     *Boundary `json:"boundary,omitempty"`
		Instructions string    `json:"instructions,omitempty"`
		Model        string    `json:"model,omitempty"`
		Effort       string    `json:"effort,omitempty"`
		Probe        bool      `json:"probe,omitempty"`
		MaxSteps     int       `json:"max_steps,omitempty"`
	}{h.cfg.Cwd, saved, h.cfg.Boundary, h.cfg.Instructions, h.cfg.Model, h.cfg.Effort, probe, h.cfg.MaxSteps}
	var reply struct {
		Descriptor        HarnessDescriptor `json:"descriptor"`
		ProviderSessionID string            `json:"provider_session_id"`
		Model             string            `json:"model"`
		Effort            string            `json:"effort"`
		BoundaryID        string            `json:"boundary_id"`
		MaxStepsSupported bool              `json:"max_steps_supported"`
	}
	if err := h.rpc(ctx, "initialize", request, &reply); err != nil {
		return harnessSession{}, err
	}
	if !reply.Descriptor.Available || reply.ProviderSessionID == "" || (!probe && reply.Model == "") {
		return harnessSession{}, failure("CAPABILITY_UNSUPPORTED", "Claude Agent SDK did not identify the managed session")
	}
	return harnessSession{Descriptor: reply.Descriptor, ProviderSessionID: reply.ProviderSessionID,
		Model: reply.Model, Effort: reply.Effort, BoundaryID: reply.BoundaryID, MaxSteps: reply.MaxStepsSupported}, nil
}

func (h *claudeHarness) Initialize(ctx context.Context, saved string) (harnessSession, error) {
	return h.initialize(ctx, saved, false)
}

func (h *claudeHarness) Start(ctx context.Context, prompt harnessPrompt) (string, error) {
	params := struct {
		TurnID   string `json:"turn_id"`
		Input    string `json:"input"`
		MaxSteps int    `json:"max_steps,omitempty"`
	}{prompt.ID, prompt.Input, prompt.MaxSteps}
	var reply struct {
		TurnID string `json:"turn_id"`
	}
	if err := h.rpc(ctx, "start", params, &reply); err != nil {
		return "", err
	}
	if reply.TurnID != prompt.ID {
		return "", errors.New("Claude Agent SDK bridge accepted an unexpected turn identity")
	}
	return reply.TurnID, nil
}

func (h *claudeHarness) Steer(ctx context.Context, turn, message, text string) error {
	return h.rpc(ctx, "steer", map[string]string{"turn_id": turn, "message_id": message, "input": text}, nil)
}

func (h *claudeHarness) Interrupt(ctx context.Context, turnID string) error {
	return h.rpc(ctx, "interrupt", map[string]string{"turn_id": turnID}, nil)
}

func (h *claudeHarness) Respond(ctx context.Context, requestID string, response json.RawMessage) error {
	return h.rpc(ctx, "respond", map[string]any{"request_id": requestID, "response": response}, nil)
}

func (h *claudeHarness) Events() <-chan harnessEvent { return h.events }

func (h *claudeHarness) Close() {
	h.close.Do(func() {
		_ = h.stdin.Close()
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		select {
		case <-h.done:
		case <-timer.C:
			h.cancel()
		}
	})
}

func discoverClaudeHarness(ctx context.Context, env []string) HarnessDescriptor {
	descriptor := HarnessDescriptor{Harness: "claude", Reason: "Claude Agent SDK bridge is unavailable in this Guest"}
	cwd, err := os.Getwd()
	if err != nil {
		return descriptor
	}
	h, err := launchClaudeHarness(ctx, Config{Cwd: cwd}, env, claudeBridgeDir+"/bin/node", claudeBridgeDir+"/bridge.mjs")
	if err != nil {
		return descriptor
	}
	defer h.Close()
	info, err := h.initialize(ctx, "", true)
	if err != nil {
		descriptor.Reason = "Claude Agent SDK capability discovery failed"
		return descriptor
	}
	return info.Descriptor
}
