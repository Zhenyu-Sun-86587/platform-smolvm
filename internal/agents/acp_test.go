package agents

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func acpFixture(t *testing.T, mode string) []string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "agy")
	version := acpRelease
	if mode == "auth-current" || mode == "auth-mismatch" {
		version = acpCurrentRelease
	}
	entry := fmt.Sprintf(`#!/bin/sh
if [ "$1" = --version ]; then
	printf '%%s\n' '%s'
	exit
fi
exec "$ACP_TEST_BINARY" -test.run '^TestACPFixtureProcess$' -- "$@"
`, version)
	if err := os.WriteFile(binary, []byte(entry), 0700); err != nil {
		t.Fatal(err)
	}
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "XDG_CONFIG_HOME=" + t.TempDir(), "XDG_CACHE_HOME=" + t.TempDir(),
		"XDG_DATA_HOME=" + t.TempDir(), "XDG_STATE_HOME=" + t.TempDir(), "XDG_RUNTIME_DIR=" + t.TempDir(), "TMPDIR=" + t.TempDir(),
		acpBinaryEnv + "=" + binary, "ACP_TEST_BINARY=" + testBinary, "ACP_TEST_MODE=" + mode}
}

func TestACPManagedLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := Config{Cwd: t.TempDir(), Instructions: "fixture instructions", Model: "gemini-b", Effort: "high"}
	h, err := openACPHarness(ctx, cfg, acpFixture(t, "lifecycle"))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	session, err := h.Initialize(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if d := session.Descriptor; !d.Available || d.ProtocolRevision != "acp-v1" || d.MidTurnInput || d.ForkBoundaryCapability ||
		!slices.Equal(d.AuthModes, []string{"oauth-personal", "gemini-api-key"}) || !session.MaxSteps ||
		session.Model != cfg.Model || session.Effort != cfg.Effort || session.ProviderSessionID != "fixture-session" {
		t.Fatalf("unexpected session %#v", session)
	}
	id, err := h.Start(ctx, harnessPrompt{ID: "first", Input: "complete"})
	if err != nil || id != "first" {
		t.Fatalf("start %q %v", id, err)
	}
	if _, err := h.Start(ctx, harnessPrompt{ID: "second", Input: "would duplicate"}); err == nil {
		t.Fatal("concurrent prompt accepted")
	}
	next := func(kind string) harnessEvent {
		t.Helper()
		select {
		case event, ok := <-h.Events():
			if !ok || event.Type != kind {
				t.Fatalf("expected %s, got %#v (open=%v)", kind, event, ok)
			}
			return event
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return harnessEvent{}
		}
	}
	if event := next("message.delta"); event.Text != "first draft" {
		t.Fatalf("message %#v", event)
	}
	if event := next("thinking.delta"); !strings.Contains(string(event.Payload), "provider thought") {
		t.Fatalf("thinking %#v", event)
	}
	if event := next("tool.started"); event.ItemID != "cmd-1" || event.TurnID != "first" {
		t.Fatalf("tool %#v", event)
	}
	permission := next("provider.blocked")
	if permission.RequestID != "100" {
		t.Fatalf("permission %#v", permission)
	}
	if err := h.Respond(ctx, permission.RequestID, json.RawMessage(`{"outcome":{"outcome":"selected","optionId":"invented"}}`)); err == nil {
		t.Fatal("unadvertised option accepted")
	}
	if err := h.Respond(ctx, permission.RequestID, json.RawMessage(`{"outcome":{"outcome":"selected","optionId":"allow-once"}}`)); err != nil {
		t.Fatal(err)
	}
	next("provider.request_resolved")
	if event := next("tool.finished"); event.ItemID != "cmd-1" || !strings.Contains(string(event.Payload), "fixture output") {
		t.Fatalf("tool completion %#v", event)
	}
	next("plan.updated")
	if event := next("usage"); event.TurnUsage || !strings.Contains(string(event.Payload), "session_context") {
		t.Fatalf("usage %#v", event)
	}
	next("message.delta")
	next("message.delta")
	if event := next("message.completed"); event.Text != "answer complete" {
		t.Fatalf("reply %#v", event)
	}
	if event := next("turn.finished"); event.FinishReason != "done" || event.BoundaryID != "" {
		t.Fatalf("finish %#v", event)
	}

	if _, err := h.Start(ctx, harnessPrompt{ID: "second", Input: "cancel"}); err != nil {
		t.Fatal(err)
	}
	next("tool.started")
	next("provider.blocked")
	if err := h.Interrupt(ctx, "first"); err == nil {
		t.Fatal("stale cancellation accepted")
	}
	if err := h.Interrupt(ctx, "second"); err != nil {
		t.Fatal(err)
	}
	next("provider.request_resolved")
	next("tool.finished")
	if event := next("turn.finished"); event.FinishReason != "interrupted" || event.TurnID != "second" {
		t.Fatalf("cancel %#v", event)
	}

	if _, err := h.Start(ctx, harnessPrompt{ID: "third", Input: "late tool update"}); err != nil {
		t.Fatal(err)
	}
	next("tool.started")
	next("turn.finished")
	if event := next("tool.finished"); event.TurnID != "third" || event.ItemID != "late-tool" {
		t.Fatalf("late tool completion %#v", event)
	}

	h.Close()
	if _, ok := <-h.Events(); ok {
		t.Fatal("provider events remained open")
	}
}

func TestACPRecoveryAndDiscovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, mode := range []string{"resume-only", "load-only", "resume-fallback", "resume-not-found"} {
		t.Run(mode, func(t *testing.T) {
			h, err := openACPHarness(ctx, Config{Cwd: t.TempDir()}, acpFixture(t, mode))
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			result, err := h.Initialize(ctx, "saved-session")
			if mode == "resume-not-found" {
				var refusal *RPCError
				if !errors.As(err, &refusal) || refusal.Code != "NOT_FOUND" {
					t.Fatalf("wanted definitive not found, got %v", err)
				}
				return
			}
			if err != nil || result.ProviderSessionID != "saved-session" {
				t.Fatalf("restore %#v: %v", result, err)
			}
			select {
			case event := <-h.Events():
				t.Fatalf("provider replay leaked into the managed event history: %#v", event)
			default:
			}
		})
	}
	descriptor := discoverACPHarness(ctx, acpFixture(t, "auth"))
	if descriptor.Available || descriptor.AuthState != "auth_required" || descriptor.ProtocolRevision != "acp-v1" ||
		descriptor.InstalledVersion != acpRelease || len(descriptor.Models) != 0 || len(descriptor.AuthModes) != 2 {
		t.Fatalf("no-auth descriptor %#v", descriptor)
	}
	current := discoverACPHarness(ctx, acpFixture(t, "auth-current"))
	if current.AuthState != "auth_required" || current.ProtocolRevision != "acp-v1" || current.InstalledVersion != acpCurrentRelease {
		t.Fatalf("current release no-auth descriptor %#v", current)
	}
	mismatch := discoverACPHarness(ctx, acpFixture(t, "auth-mismatch"))
	if mismatch.Available || mismatch.AuthState != "" || mismatch.ProtocolRevision != "" {
		t.Fatalf("accepted mismatched ACP version %#v", mismatch)
	}
	if _, err := openACPHarness(ctx, Config{Boundary: &Boundary{ProviderTurnID: "completed"}}, nil); err == nil {
		t.Fatal("unverified history fork accepted")
	}
}

func TestACPPrivateProfile(t *testing.T) {
	profile := t.TempDir()
	env := []string{ACPProfileEnv + "=" + profile, "HOME=" + profile, "GEMINI_API_KEY=fixture-only"}
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			if err := setupACPProfile(env); err != nil {
				t.Error(err)
			}
		})
	}
	workers.Wait()
	path := filepath.Join(profile, ".gemini", "antigravity-cli", "settings.json")
	raw, err := os.ReadFile(path)
	info, infoErr := os.Stat(path)
	if err != nil || infoErr != nil || string(raw) != "{\"modelProvider\":\"gemini\"}\n" || info.Mode().Perm() != 0600 {
		t.Fatalf("private settings %q, %v, %v", raw, err, infoErr)
	}
	custom := []byte(`{"modelProvider":"gemini","fixture":true}`)
	if err := os.WriteFile(path, custom, 0600); err != nil {
		t.Fatal(err)
	}
	if err := setupACPProfile(env); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != string(custom) {
		t.Fatalf("existing settings changed: %q %v", raw, err)
	}
}

// TestACPFixtureProcess serves only the synthetic stdio protocol used above.
func TestACPFixtureProcess(t *testing.T) {
	mode := os.Getenv("ACP_TEST_MODE")
	if mode == "" {
		return
	}
	if !slices.Equal(os.Args[len(os.Args)-3:], []string{"acp", "--stdio", "--disable-telemetry"}) {
		os.Exit(2)
	}
	out := json.NewEncoder(os.Stdout)
	send := func(frame acpFrame) {
		frame.Version = "2.0"
		if out.Encode(frame) != nil {
			os.Exit(2)
		}
	}
	read := bufio.NewScanner(os.Stdin)
	session, model, thought := "fixture-session", "gemini-a", "low"
	promptID := json.RawMessage(nil)
	cancelled := false
	fail := func(frame acpFrame, code int) {
		send(acpFrame{ID: frame.ID, Error: &acpRPCError{Code: code, Message: "fixture"}})
	}
	reply := func(id json.RawMessage, data any) {
		send(acpFrame{ID: id, Result: acpJSON(data)})
	}
	update := func(kind string, params map[string]any) {
		params["sessionUpdate"] = kind
		send(acpFrame{Method: "session/update", Params: acpJSON(map[string]any{"sessionId": session, "update": params})})
	}
	chunk := func(kind, id, text string) {
		update(kind, map[string]any{"messageId": id, "content": acpContent{Type: "text", Text: text}})
	}
	permission := func(id, tool string) {
		send(acpFrame{ID: json.RawMessage(id), Method: "session/request_permission", Params: acpJSON(map[string]any{
			"sessionId": session, "toolCall": map[string]string{"toolCallId": tool},
			"options": []map[string]string{{"optionId": "allow-once", "kind": "allow_once"}},
		})})
	}
	options := func() []map[string]any {
		return []map[string]any{
			{"id": "model", "category": "model", "type": "select", "currentValue": model, "options": []map[string]string{
				{"value": "gemini-a"}, {"value": "gemini-b"},
			}},
			{"id": "thought_level", "category": "thought_level", "type": "select", "currentValue": thought, "options": []map[string]string{
				{"value": "low"}, {"value": "high"},
			}},
		}
	}
	for read.Scan() {
		var frame acpFrame
		if json.Unmarshal(read.Bytes(), &frame) != nil || frame.Version != "2.0" {
			os.Exit(2)
		}
		switch frame.Method {
		case "initialize":
			if !strings.Contains(string(frame.Params), `"protocolVersion":1`) {
				os.Exit(2)
			}
			capabilities := map[string]any{"close": struct{}{}}
			if mode != "load-only" {
				capabilities["resume"] = struct{}{}
			}
			version := acpRelease
			if mode == "auth-current" {
				version = acpCurrentRelease
			}
			reply(frame.ID, map[string]any{
				"protocolVersion": 1, "agentInfo": map[string]string{"name": "Antigravity ACP Server", "version": version},
				"agentCapabilities": map[string]any{"loadSession": mode != "resume-only", "sessionCapabilities": capabilities,
					"_meta": map[string]any{"antigravity": map[string]any{"systemPrompt": map[string]bool{"append": true}}}},
				"authMethods": []map[string]string{{"id": "oauth-personal"}, {"id": "gemini-api-key"}},
			})
		case "session/new":
			if mode == "auth" || mode == "auth-current" {
				fail(frame, -32000)
				continue
			}
			if mode != "lifecycle" || !strings.Contains(string(frame.Params), `"append":"fixture instructions"`) {
				os.Exit(2)
			}
			reply(frame.ID, map[string]any{"sessionId": session, "configOptions": options()})
		case "session/resume", "session/load":
			if mode == "resume-not-found" && frame.Method == "session/resume" {
				fail(frame, -32002)
				continue
			}
			if mode == "resume-fallback" && frame.Method == "session/resume" {
				fail(frame, -32601)
				continue
			}
			if !strings.Contains(string(frame.Params), `"sessionId":"saved-session"`) ||
				mode == "resume-only" && frame.Method != "session/resume" || mode == "load-only" && frame.Method != "session/load" ||
				mode == "resume-not-found" {
				os.Exit(2)
			}
			session = "saved-session"
			if frame.Method == "session/load" {
				chunk("agent_message_chunk", "old", "previous provider history")
			}
			// The ACP standard permits omitting the known ID on reopen.
			reply(frame.ID, map[string]any{"configOptions": options()})
		case "session/set_config_option":
			var request struct {
				Key   string `json:"configId"`
				Value string `json:"value"`
			}
			if json.Unmarshal(frame.Params, &request) != nil {
				os.Exit(2)
			}
			switch request.Key {
			case "model":
				model = request.Value
			case "thought_level":
				thought = request.Value
			default:
				os.Exit(2)
			}
			reply(frame.ID, map[string]any{"configOptions": options()})
		case "session/prompt":
			if mode != "lifecycle" || promptID != nil {
				os.Exit(2)
			}
			promptID = frame.ID
			switch {
			case strings.Contains(string(frame.Params), `"text":"complete"`):
				chunk("agent_message_chunk", "draft", "first draft")
				chunk("agent_thought_chunk", "thought", "provider thought")
				update("tool_call", map[string]any{"toolCallId": "cmd-1", "status": "pending", "title": "fixture"})
				permission("100", "cmd-1")
			case strings.Contains(string(frame.Params), `"text":"cancel"`):
				update("tool_call", map[string]any{"toolCallId": "cmd-2", "status": "in_progress"})
				permission("101", "cmd-2")
			case strings.Contains(string(frame.Params), `"text":"late tool update"`):
				update("tool_call", map[string]any{"toolCallId": "late-tool", "status": "in_progress"})
				reply(promptID, map[string]string{"stopReason": "end_turn"})
				promptID = nil
				update("tool_call_update", map[string]any{"toolCallId": "late-tool", "status": "completed"})
			default:
				os.Exit(2)
			}
		case "session/cancel":
			if len(frame.ID) != 0 || promptID == nil {
				os.Exit(2)
			}
			cancelled = true
		case "":
			switch string(frame.ID) {
			case "100":
				if !strings.Contains(string(frame.Result), `"optionId":"allow-once"`) {
					os.Exit(2)
				}
				update("tool_call_update", map[string]any{"toolCallId": "cmd-1", "status": "completed", "content": []map[string]any{
					{"type": "content", "content": acpContent{Type: "text", Text: "fixture output"}},
				}})
				update("plan", map[string]any{"entries": []any{}})
				update("usage_update", map[string]any{"used": 91, "size": 5000})
				chunk("agent_message_chunk", "answer", "answer ")
				chunk("agent_message_chunk", "answer", "complete")
				reply(promptID, map[string]string{"stopReason": "end_turn"})
				promptID = nil
			case "101":
				if !cancelled || !strings.Contains(string(frame.Result), `"outcome":"cancelled"`) {
					os.Exit(2)
				}
				reply(promptID, map[string]string{"stopReason": "cancelled"})
				promptID = nil
			default:
				os.Exit(2)
			}
		case "session/close":
			reply(frame.ID, struct{}{})
			os.Exit(0)
		default:
			fmt.Fprintln(os.Stderr, "unexpected fixture method", frame.Method)
			os.Exit(2)
		}
	}
	os.Exit(0)
}
