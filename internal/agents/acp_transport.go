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
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

type acpFrame struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *acpRPCError    `json:"error,omitempty"`
}

type acpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *acpRPCError) Error() string { return fmt.Sprintf("Antigravity ACP error %d", e.Code) }

func acpErrorCode(err error, code int) bool {
	var rpc *acpRPCError
	return errors.As(err, &rpc) && rpc.Code == code
}

type acpTransport struct {
	ctx     context.Context
	stop    context.CancelFunc
	stdin   *os.File
	done    chan struct{}
	nextID  atomic.Uint64
	writeMu sync.Mutex
	mu      sync.Mutex
	pending map[string]func(acpFrame)
}

func openACPTransport(ctx context.Context, binary, cwd string, env []string, onFrame func(acpFrame), onExit func()) (*acpTransport, error) {
	ctx, stop := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, binary, "acp", "--stdio", "--disable-telemetry")
	cmd.Dir, cmd.Env, cmd.Stderr = cwd, env, io.Discard
	in, err := cmd.StdinPipe()
	if err != nil {
		stop()
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		stop()
		_ = in.Close()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		stop()
		_ = in.Close()
		_ = out.Close()
		return nil, err
	}
	transport := &acpTransport{ctx: ctx, stop: stop, stdin: in.(*os.File), done: make(chan struct{}),
		pending: make(map[string]func(acpFrame))}
	go func() {
		transport.read(out, onFrame)
		stop()
		_ = cmd.Wait()
		close(transport.done)
		onExit()
	}()
	return transport, nil
}

func (c *acpTransport) read(out io.Reader, onFrame func(acpFrame)) {
	scanner := bufio.NewScanner(out)
	scanner.Buffer(make([]byte, 32<<10), maxDocument)
	for scanner.Scan() {
		var frame acpFrame
		if json.Unmarshal(scanner.Bytes(), &frame) != nil || frame.Version != "2.0" {
			return
		}
		if frame.Method != "" {
			onFrame(frame)
			continue
		}
		id := string(frame.ID)
		c.mu.Lock()
		receive := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if receive != nil {
			receive(frame)
		}
	}
}

func (c *acpTransport) write(ctx context.Context, frame acpFrame) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.ctx.Err(); err != nil {
		return err
	}
	frame.Version = "2.0"
	wire, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(appRequestLimit)
	}
	_ = c.stdin.SetWriteDeadline(deadline)
	_, err = c.stdin.Write(append(wire, '\n'))
	if err != nil {
		// A partial line leaves the RPC stream unusable.
		c.stop()
	}
	return err
}

func (c *acpTransport) sendRequest(ctx context.Context, method string, params any, receive func(acpFrame)) (func(), error) {
	body, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	id := strconv.FormatUint(c.nextID.Add(1), 10)
	c.mu.Lock()
	c.pending[id] = receive
	c.mu.Unlock()
	discard := func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}
	if err := c.write(ctx, acpFrame{ID: json.RawMessage(id), Method: method, Params: body}); err != nil {
		discard()
		return nil, err
	}
	return discard, nil
}

func (c *acpTransport) request(ctx context.Context, method string, params, dest any) error {
	received := make(chan acpFrame, 1)
	discard, err := c.sendRequest(ctx, method, params, func(frame acpFrame) { received <- frame })
	if err != nil {
		return err
	}
	defer discard()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return errors.New("Antigravity ACP disconnected")
	case frame := <-received:
		if frame.Error != nil {
			return frame.Error
		}
		if len(frame.Result) == 0 {
			return errors.New("Antigravity ACP returned no result")
		}
		if dest != nil {
			return json.Unmarshal(frame.Result, dest)
		}
		return nil
	}
}
