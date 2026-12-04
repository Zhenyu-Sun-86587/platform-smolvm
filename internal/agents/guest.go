package agents

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/sys/unix"

	"sandbox-platform/internal/tasks"
)

func GuestCommand(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("expected serve, rpc, terminal or describe")
	}
	switch args[0] {
	case "serve":
		var cfg Config
		if len(args) != 1 || decode(strings.NewReader(os.Getenv(ConfigEnv)), &cfg) != nil {
			return errors.New("invalid Agent Session launch configuration")
		}
		if err := cfg.validate(); err != nil {
			return err
		}
		return serve(ctx, cfg)
	case "rpc":
		if len(args) != 1 {
			return errors.New("unexpected Agent Session RPC options")
		}
		var request Request
		if err := decode(in, &request); err != nil {
			return err
		}
		response, err := guestRPC(ctx, request)
		return json.NewEncoder(out).Encode(withError(response, err))
	case "describe":
		if len(args) != 1 {
			return errors.New("unexpected automation description options")
		}
		return describeAutomation(ctx, out)
	case "terminal":
		if len(args) != 2 || !idPattern.MatchString(args[1]) {
			return errors.New("terminal requires an Agent Session ID")
		}
		return terminal(ctx, args[1], in, out)
	default:
		return errors.New("invalid Agent Session command")
	}
}

func socketPath(id string) string {
	sum := sha256.Sum256([]byte(id))
	return filepath.Join(RuntimeDir, hex.EncodeToString(sum[:16])+".sock")
}

func hold(dir string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Join(dir, "events"), 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(dir, "owner.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		file.Close()
		return nil, errors.New("Agent Session already has a running owner")
	}
	return file, nil
}

func serve(ctx context.Context, cfg Config) error {
	ctx, stopOwner := context.WithCancel(ctx)
	defer stopOwner()
	dir := directory(cfg.SessionID)
	lock, err := hold(dir)
	if err != nil {
		return err
	}
	defer lock.Close()

	a, err := newAdapter(ctx, dir, cfg)
	if err != nil {
		return err
	}
	if err := a.initialize(); err != nil {
		a.state.Session.State, a.state.Session.Error = "failed", "Harness initialization failed"
		var refusal *RPCError
		if errors.As(err, &refusal) {
			a.state.Session.Error = refusal.Message
		}
		a.record("session.failed", "", map[string]string{"message": a.state.Session.Error})
		_ = a.persist()
		a.closeProvider()
		return err
	}
	var workers sync.WaitGroup
	defer func() {
		if a.harness == nil {
			stopOwner()
		}
		a.closeProvider()
		stopOwner()
		workers.Wait()
		// Any in-flight RPC that crossed cancellation finishes before
		// releasing this Session's persistent owner lock.
		a.mu.Lock()
		a.mu.Unlock()
	}()
	if err := os.MkdirAll(RuntimeDir, 0700); err != nil {
		return err
	}
	path := socketPath(cfg.SessionID)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(path, 0600); err != nil {
		return err
	}
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 25 * time.Second}
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request Request
		if r.Method != "POST" || r.URL.Path != "/rpc" || decode(r.Body, &request) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var reply Response
		var err error
		if request.Method == "events" && request.WaitMillis != 0 {
			reply, err = a.waitEvents(r.Context(), request)
		} else {
			reply, err = a.request(request)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(withError(reply, err))
	})
	if a.harness != nil {
		workers.Go(a.observeHarness)
	} else {
		workers.Go(a.observe)
	}
	workers.Go(a.openRex)
	ended := make(chan error, 1)
	go func() { ended <- server.Serve(listener) }()
	select {
	case <-ctx.Done():
	case <-a.done:
	case err := <-ended:
		return err
	}
	shutdown, stopShutdown := context.WithTimeout(context.Background(), 3*time.Second)
	defer stopShutdown()
	return server.Shutdown(shutdown)
}

func (a *adapter) openRex() {
	ctx, cancel := context.WithTimeout(a.ctx, 8*time.Second)
	defer cancel()
	id, block, err := defaultRex().open(ctx, a.cfg)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state.Session.State == "closed" || a.ctx.Err() != nil {
		return
	}
	if err != nil {
		a.state.Session.RexError = err.Error()
		a.record("rex.unavailable", "", map[string]string{"message": err.Error()})
	} else {
		a.state.Session.RexSessionID, a.state.Session.RexBlockID, a.state.Session.RexError = id, block, ""
		a.record("rex.available", "", map[string]string{"session_id": id, "block_id": block})
	}
	_ = a.persist()
}

func withError(response Response, err error) Response {
	if err == nil {
		return response
	}
	var rpc *RPCError
	if !errors.As(err, &rpc) {
		rpc = failure("OUTCOME_UNKNOWN", "Guest Agent Session operation could not be confirmed")
	}
	response.Error = rpc
	return response
}

func guestRPC(ctx context.Context, req Request) (Response, error) {
	if req.Method == "discover" {
		return discover(ctx), nil
	}
	if !idPattern.MatchString(req.SessionID) || !idPattern.MatchString(req.OwnerEpoch) {
		return Response{}, failure("INVALID_REQUEST", "session and owner identity are required")
	}
	dir := directory(req.SessionID)
	if req.Method == "snapshot" {
		return readOffline(dir, req, false)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return Response{}, err
	}
	dialer := &net.Dialer{}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", socketPath(req.SessionID))
	}}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, "POST", "http://agent/rpc", bytes.NewReader(body))
	if err != nil {
		return Response{}, err
	}
	response, err := (&http.Client{Transport: transport, Timeout: 18 * time.Second}).Do(request)
	if err != nil {
		switch req.Method {
		case "events":
			if req.WaitMillis != 0 {
				response, err := waitOfflineEvents(ctx, dir, req)
				if err == nil && response.Session.State == "unknown" && response.EventPage.LastSeq <= req.AfterSeq {
					// A replacement can open its socket without adding an event.
					// Check it once before reporting that the owner is unavailable.
					req.WaitMillis = 0
					return guestRPC(ctx, req)
				}
				return response, err
			}
			return readOffline(dir, req, true)
		case "status", "turn", "request", "summaries":
			return readOffline(dir, req, true)
		case "close":
			return closeDormant(ctx, req)
		case "interrupt":
			status, err := readOffline(dir, Request{Method: "status", SessionID: req.SessionID, OwnerEpoch: req.OwnerEpoch}, true)
			if err == nil && status.Session != nil && status.Session.State == "dormant" {
				if req.TurnID != "" || req.MessageID != "" || req.ExpectedActiveTurn != nil && *req.ExpectedActiveTurn != "" {
					return Response{}, failure("NOT_FOUND", "there is no active turn or queued message")
				}
				return status, nil
			}
			return Response{}, failure("OUTCOME_UNKNOWN", "Guest Agent Session owner is unavailable")
		default:
			return Response{}, failure("OUTCOME_UNKNOWN", "Guest Agent Session owner is unavailable")
		}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return Response{}, failure("OUTCOME_UNKNOWN", "Guest Agent Session reply was rejected")
	}
	var reply Response
	err = decode(response.Body, &reply)
	return reply, err
}

func closeDormant(ctx context.Context, req Request) (Response, error) {
	dir := directory(req.SessionID)
	if _, err := os.Stat(dir); err != nil {
		return Response{}, err
	}
	lock, err := hold(dir)
	if err != nil {
		return Response{}, err
	}
	defer lock.Close()
	state, err := load(dir)
	if err != nil {
		return Response{}, err
	}
	if state.Session.OwnerEpoch != req.OwnerEpoch || !bindingMatches(state) {
		return Response{}, failure("STALE_OWNER", "Agent Session belongs to a different execution")
	}
	if state.Session.State == "closed" {
		return Response{Session: &state.Session}, nil
	}
	if state.Session.State != "dormant" {
		return Response{}, failure("OUTCOME_UNKNOWN", "Guest Agent Session owner is unavailable")
	}
	a := adapter{ctx: ctx, dir: dir, state: state, done: make(chan struct{}), eventsChanged: make(chan struct{})}
	if err := a.markClosed(); err != nil {
		return Response{}, err
	}
	return Response{Session: &a.state.Session}, nil
}

func waitOfflineEvents(ctx context.Context, dir string, req Request) (Response, error) {
	if req.WaitMillis < 1 || req.WaitMillis > 10000 {
		return Response{}, failure("INVALID_REQUEST", "Agent event wait must be between 1 and 10000 milliseconds")
	}
	var response Response
	err := tasks.WaitForJournal(ctx, time.Duration(req.WaitMillis)*time.Millisecond, dir, func() (bool, error) {
		var err error
		response, err = readOffline(dir, req, true)
		if err != nil || response.EventPage.LastSeq > req.AfterSeq {
			return true, err
		}
		state := response.Session.State
		return state != "dormant" && state != "unknown", nil
	})
	if errors.Is(err, os.ErrDeadlineExceeded) {
		err = nil
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return response, err
}

func readOffline(dir string, req Request, markOffline bool) (Response, error) {
	state, err := load(dir)
	if errors.Is(err, os.ErrNotExist) {
		return Response{}, failure("NOT_FOUND", "Agent Session does not exist on the Guest")
	}
	if err != nil {
		return Response{}, err
	}
	if state.Session.OwnerEpoch != req.OwnerEpoch || !bindingMatches(state) {
		return Response{}, failure("STALE_OWNER", "Agent Session belongs to a different execution")
	}
	if markOffline && state.Session.State != "closed" && state.Session.State != "failed" && state.Session.State != "dormant" {
		state.Session.State, state.Session.Error = "unknown", "Agent Session owner is unavailable"
	}
	return state.view(dir, req)
}

func terminal(ctx context.Context, id string, in io.Reader, out io.Writer) error {
	state, err := load(directory(id))
	if err != nil {
		return err
	}
	owner := state.Session.OwnerEpoch
	_, _ = fmt.Fprintln(out, "Agent Session input. Use /interrupt, or /exit to leave the terminal.")
	msgs := make(chan string)
	go func() {
		defer close(msgs)
		scanner := bufio.NewScanner(in)
		scanner.Buffer(make([]byte, 4096), 64<<10)
		for scanner.Scan() {
			select {
			case <-ctx.Done():
				return
			case msgs <- scanner.Text():
			}
		}
	}()
	cursor := uint64(0)
	tick := time.NewTicker(350 * time.Millisecond)
	defer tick.Stop()
	var turn string
	streamed := make(map[string]bool)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			reply, err := guestRPC(ctx, Request{Method: "events", SessionID: id, OwnerEpoch: owner, AfterSeq: cursor, Limit: 64})
			if err != nil {
				return err
			}
			if reply.Error != nil {
				return reply.Error
			}
			for _, event := range reply.Events {
				cursor = event.Seq
				switch event.Type {
				case "turn.started":
					turn = event.TurnID
				case "turn.finished":
					turn = ""
					clear(streamed)
					_, _ = fmt.Fprintln(out)
				case "message.delta":
					var payload struct {
						ItemID string `json:"item_id"`
						Delta  string `json:"delta"`
					}
					if json.Unmarshal(event.Payload, &payload) == nil && payload.Delta != "" {
						streamed[payload.ItemID] = true
						_, _ = fmt.Fprint(out, safeTerminalText(payload.Delta))
					}
				case "message.completed":
					var payload struct {
						ItemID string `json:"item_id"`
						Text   string `json:"text"`
					}
					if json.Unmarshal(event.Payload, &payload) == nil {
						if !streamed[payload.ItemID] && !streamed[""] && payload.Text != "" {
							_, _ = fmt.Fprint(out, safeTerminalText(payload.Text))
						}
						delete(streamed, payload.ItemID)
						delete(streamed, "")
					}
				case "provider.blocked":
					var pending struct {
						Kind string `json:"kind"`
						ID   string `json:"provider_request_id"`
					}
					if json.Unmarshal(event.Payload, &pending) == nil {
						_, _ = fmt.Fprintf(out, "\n%s request. Use /respond %s followed by the provider response JSON.\n",
							safeTerminalText(pending.Kind), safeTerminalText(pending.ID))
					}
				case "session.closed":
					_, _ = fmt.Fprintln(out, "Agent Session closed.")
					return nil
				}
			}
		case line, ok := <-msgs:
			if !ok || line == "/exit" {
				return nil
			}
			if strings.TrimSpace(line) == "" {
				continue
			}
			req := Request{SessionID: id, OwnerEpoch: owner, Method: "send", RequestID: rand.Text(), Input: line, When: "now"}
			if line == "/interrupt" {
				req = Request{SessionID: id, OwnerEpoch: owner, Method: "interrupt", TurnID: turn}
			} else if input, ok := strings.CutPrefix(line, "/respond "); ok {
				pending, body, found := strings.Cut(strings.TrimSpace(input), " ")
				if !found || !json.Valid([]byte(body)) {
					_, _ = fmt.Fprintln(out, "Use /respond ID JSON.")
					continue
				}
				req = Request{SessionID: id, OwnerEpoch: owner, Method: "respond", ProviderRequestID: pending, ProviderResponse: json.RawMessage(body)}
			}
			reply, err := guestRPC(ctx, req)
			if err != nil {
				return err
			}
			if reply.Error != nil {
				_, _ = fmt.Fprintln(out, reply.Error.Message)
			}
		}
	}
}

func safeTerminalText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}
