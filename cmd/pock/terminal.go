package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/spf13/cobra"
	"golang.org/x/term"
	"sandbox-platform/internal/execbridge"
)

const terminalProtocol = execbridge.TerminalProtocol

type terminalFrame struct {
	Type     string `json:"type"`
	StdinSeq uint64 `json:"stdin_seq,omitempty"`
	From     uint64 `json:"from,omitempty"`
	To       uint64 `json:"to,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Data     []byte `json:"data_base64,omitempty"`
	Message  string `json:"message,omitempty"`
	Code     string `json:"code,omitempty"`
}

type terminalInput = execbridge.TerminalInput

func terminalSize(input io.Reader) (uint16, uint16) {
	if file, ok := input.(*os.File); ok {
		w, h, err := term.GetSize(int(file.Fd()))
		if err == nil && w > 0 && w <= 65535 && h > 0 && h <= 65535 {
			return uint16(w), uint16(h)
		}
	}
	return 80, 24
}

func (c *client) attachTerminal(cmd *cobra.Command, output execOutput) error {
	id := output.ID
	path := res("execs", id) + "/attach?foreground=true&cursor=" + strconv.FormatUint(output.Next, 10)
	ws, seq, err := c.dialTerminal(cmd.Context(), path, id, nil, 15*time.Second)
	if err != nil {
		return err
	}
	return c.runTerminal(cmd, ws, seq, output, true)
}

func (c *client) dialTerminal(ctx context.Context, path, id string, request any, budget time.Duration) (*websocket.Conn, uint64, error) {
	ws, err := c.dialStream(ctx, path, terminalProtocol, nil, budget)
	if err != nil {
		return nil, 0, fmt.Errorf("attach terminal %s: %w", id, err)
	}
	ws.SetReadLimit(1 << 20)
	ready, cancelReady := context.WithTimeout(ctx, 15*time.Second)
	defer cancelReady()
	var initial terminalFrame
	if request != nil {
		err = wsjson.Write(ready, ws, request)
	}
	if err == nil {
		err = wsjson.Read(ready, ws, &initial)
	}
	if err != nil {
		ws.CloseNow()
		return nil, 0, fmt.Errorf("native exec %s did not establish a terminal: %w", id, err)
	}
	if initial.Type != "ready" {
		ws.CloseNow()
		if initial.Type == "error" {
			return nil, 0, &apiError{Detail: apiErrorDetail{Code: initial.Code, Message: initial.Message}}
		}
		return nil, 0, fmt.Errorf("native exec %s did not establish a terminal", id)
	}
	return ws, initial.StdinSeq, nil
}

func (c *client) runTerminal(cmd *cobra.Command, ws *websocket.Conn, seq uint64, output execOutput, tty bool) error {
	id := output.ID
	defer ws.CloseNow()
	ctx, cancel := context.WithCancelCause(cmd.Context())
	defer cancel(nil)
	if err := c.writeExecOutput(cmd, output); err != nil {
		return err
	}
	input := cmd.InOrStdin()
	if file, ok := input.(*os.File); tty && ok && term.IsTerminal(int(file.Fd())) {
		fd := int(file.Fd())
		state, err := term.MakeRaw(fd)
		if err != nil {
			return err
		}
		defer term.Restore(fd, state)
		resize := make(chan os.Signal, 1)
		signal.Notify(resize, syscall.SIGWINCH)
		defer signal.Stop(resize)
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-resize:
					w, h := terminalSize(input)
					if err := wsjson.Write(ctx, ws, terminalInput{Type: "resize", Cols: w, Rows: h}); err != nil {
						return
					}
				}
			}
		}()
	}
	go func() {
		reader := input
		if file, ok := input.(*os.File); ok {
			reader = terminalInputReader{ctx: ctx, file: file}
		}
		if err := sendTerminalInput(ctx, ws, reader, seq); err != nil {
			cancel(err)
		}
	}()
	for {
		kind, data, err := ws.Read(ctx)
		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				err = cause
			}
			return fmt.Errorf("terminal %s ended without a Guest exit receipt: %w", id, err)
		}
		if kind == websocket.MessageBinary {
			if _, err := cmd.OutOrStdout().Write(data); err != nil {
				return err
			}
			continue
		}
		var frame terminalFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			return fmt.Errorf("invalid terminal frame for native exec %s: %w", id, err)
		}
		switch frame.Type {
		case "exit":
			if frame.ExitCode == nil {
				return fmt.Errorf("terminal %s ended without a Guest exit status", id)
			}
			return execExit(execOutput{Exit: frame.ExitCode})
		case "stderr":
			if _, err := cmd.ErrOrStderr().Write(frame.Data); err != nil {
				return err
			}
		case "gap":
			if !c.jsonOutput {
				fmt.Fprintf(cmd.ErrOrStderr(), "Native output gap from byte %d to %d\n", frame.From, frame.To)
			}
		case "error":
			return fmt.Errorf("terminal %s: %s", id, frame.Message)
		default:
			return fmt.Errorf("unexpected terminal frame for native exec %s", id)
		}
	}
}

func sendTerminalInput(ctx context.Context, ws *websocket.Conn, input io.Reader, seq uint64) error {
	buffer := make([]byte, 32<<10)
	for ctx.Err() == nil {
		n, readErr := input.Read(buffer)
		if n > 0 || readErr == io.EOF {
			seq++
			if err := wsjson.Write(ctx, ws, terminalInput{Type: "stdin", Seq: seq, Data: buffer[:n], EOF: readErr == io.EOF}); err != nil {
				// The read loop owns the exit receipt, even when the last
				// input write races with Guest exit.
				return nil
			}
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
	return ctx.Err()
}
