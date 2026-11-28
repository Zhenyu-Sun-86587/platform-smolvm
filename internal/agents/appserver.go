package agents

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	codexProtocol = "app-server-v2"
	codexRelease  = "0.172.0"
)

type wirePacket struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *wireError      `json:"error,omitempty"`
}

type wireError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *wireError) Error() string { return fmt.Sprintf("Codex app-server RPC error %d", e.Code) }

type appServer struct {
	cmd     *exec.Cmd
	in      io.WriteCloser
	writeMu sync.Mutex
	mu      sync.Mutex
	pending map[string]chan wirePacket
	inbox   chan wirePacket
	done    chan struct{}
	seq     atomic.Uint64
}

func openAppServer(ctx context.Context, binary, cwd string, env []string) (*appServer, error) {
	cmd := exec.CommandContext(ctx, binary, "app-server", "--listen", "stdio://")
	cmd.Dir, cmd.Env = cwd, env
	cmd.Stderr = io.Discard
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		in.Close()
		out.Close()
		return nil, err
	}
	client := &appServer{cmd: cmd, in: in, pending: map[string]chan wirePacket{},
		inbox: make(chan wirePacket, 1024), done: make(chan struct{})}
	go client.read(out)
	return client, nil
}

func (c *appServer) read(out io.Reader) {
	defer close(c.done)
	defer close(c.inbox)
	defer c.cmd.Wait()
	scanner := bufio.NewScanner(out)
	scanner.Buffer(make([]byte, 32<<10), maxDocument)
	for scanner.Scan() {
		var frame wirePacket
		if json.Unmarshal(scanner.Bytes(), &frame) != nil {
			_ = c.cmd.Process.Kill()
			return
		}
		if frame.Method == "" && len(frame.ID) > 0 {
			c.mu.Lock()
			state := c.pending[string(frame.ID)]
			c.mu.Unlock()
			if state != nil {
				select {
				case state <- frame:
				default:
				}
			}
			continue
		}
		select {
		case c.inbox <- frame:
		default:
			// Lost protocol events leave delivery unconfirmed. End this process
			// instead of silently producing an incomplete conversation.
			_ = c.cmd.Process.Kill()
			return
		}
	}
	// EOF is also a transport failure if the process closes stdout first.
	_ = c.cmd.Process.Kill()
}

func (c *appServer) write(value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.in.Write(append(body, '\n'))
	return err
}

func (c *appServer) rpc(ctx context.Context, method string, params any, dest any) error {
	id := c.seq.Add(1)
	rawID := fmt.Sprint(id)
	state := make(chan wirePacket, 1)
	c.mu.Lock()
	c.pending[rawID] = state
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, rawID)
		c.mu.Unlock()
	}()
	if err := c.write(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return errors.New("Codex app-server disconnected")
	case reply := <-state:
		if reply.Error != nil {
			return reply.Error
		}
		if len(reply.Result) == 0 {
			return errors.New("Codex app-server returned no result")
		}
		if dest != nil {
			return json.Unmarshal(reply.Result, dest)
		}
		return nil
	}
}

func (c *appServer) initialize(ctx context.Context) error {
	var reply struct {
		UserAgent string `json:"userAgent"`
	}
	err := c.rpc(ctx, "initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "sandbox-agent-session", "version": "1.0.0"},
		"capabilities": map[string]any{"experimentalApi": true, "requestAttestation": false},
	}, &reply)
	if err != nil {
		return err
	}
	if reply.UserAgent == "" {
		return errors.New("Codex app-server did not identify itself")
	}
	return c.write(map[string]string{"method": "initialized"})
}

func (c *appServer) respond(id json.RawMessage, result json.RawMessage) error {
	return c.write(wirePacket{ID: id, Result: result})
}

func (c *appServer) decline(id json.RawMessage) error {
	return c.write(wirePacket{ID: id, Error: &wireError{Code: -32601, Message: "Request is unavailable in the managed client"}})
}

func (c *appServer) close() {
	_ = c.in.Close()
	_ = c.cmd.Process.Kill()
}

func codexVersion(ctx context.Context, binary string, env []string) (string, error) {
	command := exec.CommandContext(ctx, binary, "--version")
	command.Env = env
	raw, err := command.Output()
	if err != nil {
		return "", err
	}
	value := strings.TrimSpace(string(raw))
	if value, ok := strings.CutPrefix(value, "codex-cli "); ok && len(value) <= 96 {
		return value, nil
	}
	return "", errors.New("binary does not identify as Codex CLI")
}

func (c *appServer) descriptor(ctx context.Context, version string) (HarnessDescriptor, error) {
	result := HarnessDescriptor{Harness: "codex", InstalledVersion: version, ProtocolRevision: codexProtocol,
		AuthModes: []string{"api_key", "guest_login"}, MidTurnInput: true, ForkBoundaryCapability: true,
		RootPermissionMode: "provider_policy"}
	var account struct {
		Account struct {
			Type string `json:"type"`
		} `json:"account"`
		RequiresAuth bool `json:"requiresOpenaiAuth"`
	}
	if err := c.rpc(ctx, "account/read", map[string]bool{"refreshToken": false}, &account); err != nil {
		return result, err
	}
	result.AuthState = account.Account.Type
	if result.AuthState == "" {
		result.AuthState = "provider_configuration"
		if account.RequiresAuth {
			result.AuthState = "auth_required"
		}
	}
	var cursor string
	for page := 0; page < 16; page++ {
		var models struct {
			Data []struct {
				ID            string `json:"id"`
				Model         string `json:"model"`
				Default       bool   `json:"isDefault"`
				DefaultEffort string `json:"defaultReasoningEffort"`
				Efforts       []struct {
					Effort string `json:"reasoningEffort"`
				} `json:"supportedReasoningEfforts"`
			} `json:"data"`
			Next string `json:"nextCursor"`
		}
		params := map[string]any{"limit": 100}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if err := c.rpc(ctx, "model/list", params, &models); err != nil {
			return result, err
		}
		for _, src := range models.Data {
			model := Model{ID: src.Model, Default: src.Default, DefaultEffort: src.DefaultEffort}
			if model.ID == "" {
				model.ID = src.ID
			}
			for _, effort := range src.Efforts {
				model.Efforts = append(model.Efforts, effort.Effort)
			}
			if model.ID != "" {
				result.Models = append(result.Models, model)
			}
		}
		if models.Next == "" {
			result.Available = true
			return result, nil
		}
		if models.Next == cursor {
			break
		}
		cursor = models.Next
	}
	return result, errors.New("Codex model listing did not complete")
}

func discover(ctx context.Context) Response {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	reply := Response{Harnesses: []HarnessDescriptor{{Harness: "codex"}, {
		Harness: "claude", Reason: "Official Agent SDK bridge is unavailable",
	}, {Harness: "antigravity", Reason: "ACP bridge is unavailable"}}}
	rex := defaultRex()
	if info, err := rex.probe(ctx); err == nil {
		reply.Rex = &info
	}
	version, err := codexVersion(ctx, "codex", os.Environ())
	reply.Harnesses[0].InstalledVersion = version
	if err == nil && version != codexRelease {
		reply.Harnesses[0].Reason = "installed Codex release has no verified managed app-server schema"
		return reply
	}
	if err == nil {
		var app *appServer
		app, err = openAppServer(ctx, "codex", "", os.Environ())
		if err == nil {
			defer app.close()
			if err = app.initialize(ctx); err == nil {
				reply.Harnesses[0], err = app.descriptor(ctx, version)
			}
		}
	}
	if err != nil {
		reply.Harnesses[0].Reason = "Codex CLI or its app-server capability is unavailable"
	}
	return reply
}
