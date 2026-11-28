package agents

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	"sandbox-platform/internal/automationdocs"
)

func describeAutomation(parent context.Context, out io.Writer) error {
	var input automationdocs.Input
	raw := os.Getenv(automationdocs.InputEnv)
	if raw == "" || len(raw) > 3*automationdocs.MaxInput || json.Unmarshal([]byte(raw), &input) != nil || len(input.Files) == 0 {
		return errors.New("invalid automation description input")
	}
	clean := automationdocs.Prepare(input.Entry, input.Files, input.Truncated)
	clean.Previous = input.Previous
	prompt, err := json.Marshal(clean)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 75*time.Second)
	defer cancel()
	cwd, err := os.MkdirTemp("", "sandbox-automation-doc-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(cwd)
	env := childEnvironment()
	version, err := codexVersion(ctx, "codex", env)
	if err != nil || version != codexRelease {
		return errors.New("the configured Codex Harness version is unavailable")
	}
	app, err := openAppServer(ctx, "codex", cwd, env)
	if err != nil {
		return errors.New("could not start the configured Codex Harness")
	}
	defer app.close()
	start, stop := context.WithTimeout(ctx, appRequestLimit)
	defer stop()
	if err := app.initialize(start); err != nil {
		return errors.New("could not initialize the configured Codex Harness")
	}
	var thread struct {
		Thread struct{ ID string } `json:"thread"`
	}
	configuration := map[string]any{
		"cwd": cwd, "ephemeral": true, "approvalPolicy": "never", "sandbox": "read-only",
		"developerInstructions": automationdocs.Instructions, "dynamicTools": []any{},
		"config": map[string]any{
			"features": map[string]bool{"shell_tool": false, "unified_exec": false, "apps": false, "multi_agent": false,
				"view_image": false, "goals": false, "image_generation": false, "default_mode_request_user_input": false},
			"mcp_servers": map[string]any{}, "web_search": "disabled",
		},
	}
	if err := app.rpc(start, "thread/start", configuration, &thread); err != nil || thread.Thread.ID == "" {
		return errors.New("the configured Codex Harness rejected the description session")
	}
	var reply struct {
		Turn providerTurn `json:"turn"`
	}
	if err := app.rpc(start, "turn/start", map[string]any{"threadId": thread.Thread.ID,
		"input": textInput(string(prompt)), "outputSchema": json.RawMessage(automationdocs.OutputSchema)}, &reply); err != nil || reply.Turn.ID == "" {
		return errors.New("the configured Codex Harness rejected the description request")
	}
	return automationDescriptionResult(ctx, app, thread.Thread.ID, reply.Turn.ID, clean.Previous, out)
}

func automationDescriptionResult(ctx context.Context, app *appServer, threadID, turnID string, previous *automationdocs.Guide, out io.Writer) error {
	var text string
	for {
		select {
		case <-ctx.Done():
			return errors.New("description generation timed out")
		case packet, ok := <-app.inbox:
			if !ok {
				return errors.New("the configured Codex Harness ended before completing the description")
			}
			if len(packet.ID) > 0 {
				_ = app.decline(packet.ID)
				continue
			}
			var message notificationFields
			if json.Unmarshal(packet.Params, &message) != nil || message.ThreadID != threadID {
				continue
			}
			if message.TurnID == turnID && (packet.Method == "item/started" || packet.Method == "item/completed") && trackedTool(message.Item) {
				return errors.New("the configured Codex Harness attempted a tool call during description generation")
			}
			if packet.Method == "item/completed" && message.TurnID == turnID && message.Item.Type == "agentMessage" && message.Item.Phase != "commentary" {
				text = message.Item.Text
			}
			if packet.Method != "turn/completed" || message.Turn.ID != turnID {
				continue
			}
			if message.Turn.Status != "completed" {
				return errors.New("the configured Codex Harness did not complete the description")
			}
			if text == "" {
				for _, item := range message.Turn.Items {
					if item.Type == "agentMessage" && item.Phase != "commentary" {
						text = item.Text
					}
				}
			}
			document, err := automationdocs.Parse([]byte(text), previous)
			if err != nil {
				return err
			}
			return json.NewEncoder(out).Encode(document)
		}
	}
}
