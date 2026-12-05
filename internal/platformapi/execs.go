package platformapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"sandbox-platform/guest/templates/system-debian"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/execbridge"
	"sandbox-platform/internal/gateway"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

const terminalProtocol = execbridge.TerminalProtocol

type execRequest struct {
	Argv        []string          `json:"argv"`
	Cwd         string            `json:"cwd,omitempty"`
	User        string            `json:"user,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	TTY         bool              `json:"tty,omitempty"`
	Interactive bool              `json:"interactive,omitempty"`
	Cols        uint16            `json:"cols,omitempty"`
	Rows        uint16            `json:"rows,omitempty"`
	Wait        uint64            `json:"wait_seconds,omitempty"`
	Timeout     uint64            `json:"timeout_seconds,omitempty"`
	Foreground  bool              `json:"foreground,omitempty"`
}

type execRecord struct {
	ID                  string          `json:"exec_id"`
	Machine             string          `json:"machine_id"`
	State               string          `json:"state"`
	ExitCode            *int            `json:"exit_code,omitempty"`
	Binding             string          `json:"-"`
	Owner               string          `json:"-"`
	Upstream            string          `json:"-"`
	Runtime             string          `json:"-"`
	Current             string          `json:"-"`
	Bundle              string          `json:"-"`
	BootMode            rt.BootMode     `json:"-"`
	OutputEnd           uint64          `json:"-"`
	EnvironmentRevision json.RawMessage `json:"environment_revision,omitempty"`
	SourceBinding       string          `json:"source_binding"`
	SourceDeviceID      string          `json:"source_device_id,omitempty"`
}

const execColumns = `x.id,x.machine_id,x.state,x.exit_code,x.binding_id,x.principal_id,x.upstream_exec_id,b.runtime_name,
	coalesce(m.current_binding_id,''),coalesce(b.runtime_bundle_id,''),coalesce(json_extract(m.spec_json,'$.boot_mode'),''),x.output_end,x.environment_revision`
const execTables = " FROM exec_sessions x JOIN machines m ON x.machine_id=m.id JOIN runtime_bindings b ON b.id=x.binding_id"

type execScanner interface {
	Scan(...any) error
}

func scanExec(row execScanner) (execRecord, error) {
	var x execRecord
	var revision sql.NullString
	err := row.Scan(&x.ID, &x.Machine, &x.State, &x.ExitCode, &x.Binding, &x.Owner, &x.Upstream, &x.Runtime,
		&x.Current, &x.Bundle, &x.BootMode, &x.OutputEnd, &revision)
	if revision.Valid {
		x.EnvironmentRevision = json.RawMessage(revision.String)
	}
	return x, err
}

func (s *Server) execRoutes() {
	const machine = "/v1/machines/{machine}"
	const session = "/v1/execs/{exec}"
	s.routeMachineToken("GET "+machine+"/execs", s.listExecs)
	s.routeMachineToken("POST "+machine+"/execs", s.startExec)
	s.routeMachineToken("POST "+machine+"/exec", s.startExec)
	register := func(method, suffix string, control bool, handle func(http.ResponseWriter, *http.Request, execRecord) error) {
		s.routeMachineToken(method+" "+session+suffix, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
			foreground := r.Method == http.MethodGet && r.URL.Query().Get("foreground") == "true"
			x, err := s.authorizedExec(r.Context(), p, r.PathValue("exec"), control || foreground)
			if err != nil {
				return err
			}
			if foreground {
				defer func() {
					if r.Context().Err() != nil {
						s.cancelForegroundExec(r.Context(), x)
					}
				}()
			}
			return handle(w, r, x)
		})
	}
	register("GET", "", false, s.getExec)
	register("GET", "/output", false, s.getExec)
	register("POST", "/stdin", true, s.execControl)
	register("POST", "/resize", true, s.execControl)
	register("DELETE", "", true, s.deleteExec)
	register("POST", "/attach-ticket", false, func(w http.ResponseWriter, r *http.Request, x execRecord) error { return s.issueTicket(w, r, x.ID) })
	s.mux.HandleFunc("GET "+session+"/attach", func(w http.ResponseWriter, r *http.Request) {
		if err := s.attachExec(w, r); err != nil {
			fail(w, r, err)
		}
	})
	s.reconcileExecSessions()
}

func (s *Server) reconcileExecSessions() {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	// A platform process owns the direct Agent socket. The Agent reaps the
	// command when that process exits. Never dispatch it again from SQLite.
	_, _ = s.DB.DB().ExecContext(ctx, `UPDATE exec_sessions SET state='lost' WHERE state='reserved' OR
		(state IN ('starting','running') AND binding_id IN (SELECT id FROM runtime_bindings WHERE coalesce(runtime_bundle_id,'')!=''))`)
	rows, err := s.DB.ReadDB().QueryContext(ctx, "SELECT "+execColumns+execTables+" WHERE x.state NOT IN ('failed','exited','done','lost','closed','session_lost')")
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		x, err := scanExec(rows)
		if err == nil {
			s.streamFor(x)
		}
	}
}

func (s *Server) authorizedExec(ctx context.Context, p auth.Principal, id string, write bool) (execRecord, error) {
	x, err := scanExec(s.DB.ReadDB().QueryRowContext(ctx, "SELECT "+execColumns+execTables+" WHERE x.id=?", id))
	if err != nil {
		return x, err
	}
	if write && (p.ID != x.Owner || !p.Allows(auth.ActionExec, x.Machine)) {
		return x, auth.ErrForbidden
	}
	if p.Scope.Access == auth.AccessMachine {
		return x, p.Authorize(auth.ActionExec, x.Machine)
	}
	return x, p.Authorize(auth.ActionRead, x.Machine)
}

func (s *Server) listExecs(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine := r.PathValue("machine")
	if p.Scope.Access == auth.AccessMachine && !p.Allows(auth.ActionExec, machine) {
		return auth.ErrForbidden
	}
	if err := p.Authorize(auth.ActionRead, machine); err != nil {
		return err
	}
	ctx := r.Context()
	if _, err := s.DB.GetMachine(ctx, machine); err != nil {
		return err
	}
	rows, err := s.DB.ReadDB().QueryContext(ctx, "SELECT "+execColumns+execTables+" WHERE x.machine_id=? ORDER BY x.rowid DESC", machine)
	if err != nil {
		return err
	}
	defer rows.Close()
	var result []execRecord
	for rows.Next() {
		x, err := scanExec(rows)
		if err != nil {
			return err
		}
		if x.Binding != x.Current && !execTerminal(x.State) {
			x.State = "session_lost"
		}
		source := s.execBridgeSource(x, execTerminal(x.State))
		x.SourceBinding, x.SourceDeviceID = bridgeSourceBinding(source), source.DeviceID
		result = append(result, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return list(w, r, result, func(x execRecord) string { return x.ID })
}

func (s *Server) startExec(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine := r.PathValue("machine")
	if err := p.Authorize(auth.ActionExec, machine); err != nil {
		return err
	}
	var spec execRequest
	if err := decode(r, &spec); err != nil {
		return err
	}
	if err := environment.ValidateOverrides(spec.Env); err != nil {
		return environmentError(err)
	}
	if len(spec.Argv) == 0 || spec.Argv[0] == "" || len(spec.Argv) > 1024 || spec.Wait > 30 || spec.Timeout > 86400 {
		return registry.ErrInvalid
	}
	for _, arg := range spec.Argv {
		if strings.ContainsRune(arg, 0) {
			return registry.ErrInvalid
		}
	}
	if spec.Cwd != "" && (!path.IsAbs(spec.Cwd) || path.Clean(spec.Cwd) != spec.Cwd || strings.ContainsRune(spec.Cwd, 0)) {
		return registry.ErrInvalid
	}
	ctx := r.Context()
	if spec.Cwd == "" {
		if err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT CASE
			WHEN b.runtime_bundle_id != '' AND json_extract(m.spec_json,'$.boot_mode')=? THEN '/' ELSE '/workspace' END
			FROM machines m LEFT JOIN runtime_bindings b ON b.id=m.current_binding_id WHERE m.id=?`,
			rt.BootSystem, machine).Scan(&spec.Cwd); err != nil {
			return err
		}
	}
	if spec.User == "" || spec.User == "root" {
		spec.User = "0:0"
	}
	if spec.TTY && (spec.Cols == 0 || spec.Rows == 0) {
		spec.Cols, spec.Rows = 80, 24
	}
	env := envelope(r, p, spec)
	var err error
	if r.Header.Get("If-Match") != "" {
		env.ExpectedRevision, err = revision(r)
		if err != nil {
			return err
		}
	}
	// Replays must never wake the old binding or dispatch another command.
	// SQLite first records the exact ID. During a response-loss window
	// callers can separately inspect that ID and its native session.
	id, err := registry.NewID("exec_")
	if err != nil {
		return err
	}
	stream := execbridge.New(0, "starting")
	hash := sha256.Sum256(env.Request)
	raw, replay, err := s.DB.Mutate(ctx, env, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		binding, err := checkAccessRevision(ctx, tx, machine, env.ExpectedRevision, "")
		if err != nil {
			return registry.MutationResult{}, err
		}
		var active int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM exec_sessions WHERE state IN ('reserved','starting','running')").Scan(&active); err != nil {
			return registry.MutationResult{}, err
		}
		if active >= 256 {
			return registry.MutationResult{}, &lifecycle.Failure{Code: "RESOURCE_EXHAUSTED", Message: "too many active native exec sessions"}
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO exec_sessions(id,machine_id,binding_id,upstream_exec_id,principal_id,spec_hash,state) VALUES (?,?,?,?,?,?,?)",
			id, machine, binding, id, p.ID, hex.EncodeToString(hash[:]), "reserved")
		if err == nil {
			s.execStreams.Store(id, stream) // Observable as soon as the reservation commits.
		}
		return registry.MutationResult{Response: lifecycle.JSON(map[string]string{"exec_id": id})}, err
	})
	if err != nil {
		s.execStreams.CompareAndDelete(id, stream)
		return err
	}
	var ref execRecord
	if err := json.Unmarshal(raw, &ref); err != nil {
		return err
	}
	x, err := s.authorizedExec(ctx, p, ref.ID, true)
	if err != nil {
		if !replay {
			s.failExec(id, stream, err)
		}
		return err
	}
	if !replay {
		if spec.Foreground {
			defer func() {
				if ctx.Err() != nil {
					s.cancelForegroundExec(ctx, x)
				}
			}()
		}
		x, err = s.dispatchExec(ctx, p, x, spec, stream)
		if err != nil {
			return err
		}
	}
	w.Header().Set("Location", "/v1/execs/"+x.ID)
	return s.execView(w, r, x, 0, 64<<10)
}

func (s *Server) dispatchExec(ctx context.Context, p auth.Principal, x execRecord, spec execRequest, stream *execbridge.Stream) (_ execRecord, err error) {
	unlock, err := s.lockLeaseDelivery(ctx, "exec:"+x.ID)
	if err != nil {
		return x, err
	}
	defer unlock()
	var release func()
	defer func() {
		if err != nil && stream != nil {
			if release != nil {
				release()
			}
			s.failExec(x.ID, stream, err)
		}
	}()
	if x.Bundle != "" && (x.BootMode != rt.BootSystem || spec.User != "0:0" && spec.User != systemdebian.WorkspaceUser) {
		return x, rt.ErrUnsupported
	}
	b, release, err := s.Access(ctx, p, x.Machine)
	if err != nil {
		return x, err
	}
	if b.ID != x.Binding {
		return x, registry.ErrGeneration
	}
	adapter, err := s.ForBinding(b)
	if err != nil {
		return x, err
	}
	resolved, err := s.resolveEnvironment(ctx, b, spec.Env)
	if err != nil {
		return x, err
	}
	x.EnvironmentRevision = lifecycle.JSON(resolved.Revision)
	if err := execTransition(s.DB.DB().QueryRowContext(ctx, `UPDATE exec_sessions SET state='starting',environment_revision=?
		WHERE id=? AND state='reserved' RETURNING 1`, string(x.EnvironmentRevision), x.ID)); err != nil {
		return x, err
	}
	request := rt.ExecSessionRequest{
		ExecRequest: rt.ExecRequest{Command: spec.Argv, Cwd: spec.Cwd, User: spec.User, Env: resolved.Values, TimeoutSeconds: spec.Timeout},
		ID:          x.Upstream, TTY: spec.TTY, Interactive: spec.Interactive, Cols: spec.Cols, Rows: spec.Rows,
		WaitSeconds: spec.Wait, MaxBytes: 64 << 10,
	}
	if x.Bundle != "" {
		if spec.User == systemdebian.WorkspaceUser {
			// The scoped System Agent starts as root. Switch accounts inside
			// the Guest while keeping argv, the working directory and the stream.
			request.Command = append([]string{"/usr/sbin/runuser", "-u", systemdebian.WorkspaceUser, "--"}, request.Command...)
			request.User = "0:0"
		}
		return x, s.dispatchGuestExec(ctx, p, x, b, adapter, request, stream, release)
	}
	native, err := adapter.StartExec(ctx, x.Runtime, request)
	if err != nil {
		if !errors.Is(err, rt.ErrUncertain) {
			return x, err
		}
		// The native ID was already recorded. Query that ID once the
		// connection is restored even when StartExec lost its response.
		s.runExec(x, stream, nil, release)
		stream = nil // Observation owns the uncertain dispatch and its release.
		return x, &lifecycle.Failure{Code: "OUTCOME_UNKNOWN", Message: "inspect native exec " + x.ID + " before starting another command"}
	}
	s.runExec(x, stream, &native, release)
	x.State = native.State
	return x, nil
}

func (s *Server) failExec(id string, stream *execbridge.Stream, err error) {
	message := err.Error()
	stream.Observe(rt.ExecSession{State: "failed", Done: true, Error: &message})
	s.saveExec(id, stream)
	s.execStreams.CompareAndDelete(id, stream)
}

func execTerminal(state string) bool {
	return state == "closed" || state == "failed" || state == "exited" || state == "done" || state == "lost" || state == "session_lost"
}

func execTransition(row *sql.Row) error {
	err := row.Scan(new(int))
	if errors.Is(err, sql.ErrNoRows) {
		return registry.ErrGeneration
	}
	return err
}

func (s *Server) saveExec(id string, stream *execbridge.Stream) {
	o, _ := stream.Read(0, 0)
	state := o.State
	if state == "session_lost" {
		state = "lost"
	}
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	_, _ = s.DB.DB().ExecContext(ctx, "UPDATE exec_sessions SET state=?,exit_code=?,output_start=?,output_end=?,last_observed_at=? WHERE id=? AND state!='lost'",
		state, o.ExitCode, o.RetainedFrom, o.End, time.Now().UnixMilli(), id)
}

func (s *Server) runExec(x execRecord, stream *execbridge.Stream, initial *rt.ExecSession, release func()) {
	if initial != nil {
		stream.Observe(*initial)
		s.saveExec(x.ID, stream)
	}
	go s.followExec(x, stream, release, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		adapter, err := s.execRuntime(ctx, x)
		cancel()
		if err != nil {
			stream.Lost("native exec session is unavailable")
			return
		}
		stream.Run(context.Background(), func(ctx context.Context, read rt.ExecRead) (rt.ExecSession, error) {
			return adapter.ReadExec(ctx, x.Runtime, x.Upstream, read)
		})
	})
}

func (s *Server) followExec(x execRecord, stream *execbridge.Stream, release func(), run func()) {
	defer release()
	run()
	s.saveExec(x.ID, stream)
	time.AfterFunc(5*time.Minute, func() { s.execStreams.CompareAndDelete(x.ID, stream) })
}

func (s *Server) execRuntime(ctx context.Context, x execRecord) (rt.Adapter, error) {
	b, err := s.DB.GetBinding(ctx, x.Binding)
	if err != nil {
		return nil, err
	}
	if b.MachineID != x.Machine || b.RuntimeName != x.Runtime || b.Status != "current" {
		return nil, registry.ErrStaleObservation
	}
	adapter, err := s.ForBinding(b)
	if err == nil && adapter == nil {
		return nil, rt.ErrUnavailable
	}
	return adapter, err
}

func (s *Server) streamFor(x execRecord) *execbridge.Stream {
	if existing, ok := s.execStreams.Load(x.ID); ok {
		stream := existing.(*execbridge.Stream)
		if x.Bundle != "" && (x.Binding != x.Current || x.State == "lost") {
			if value, ok := s.guestExecs.Load(x.ID); ok {
				value.(*guestExec).session.Close("Guest exec execution is no longer current")
			}
			stream.Lost("Guest exec execution is no longer current")
		}
		return stream
	}
	stream := execbridge.New(x.OutputEnd, x.State)
	if x.Binding != x.Current || x.State == "lost" || x.Bundle != "" && !execTerminal(x.State) {
		stream.Lost("native exec session is unavailable")
		if !execTerminal(x.State) {
			s.saveExec(x.ID, stream)
		}
		return stream
	}
	if execTerminal(x.State) {
		stream.Observe(rt.ExecSession{State: x.State, Done: true, ExitCode: x.ExitCode})
		return stream
	}
	if existing, loaded := s.execStreams.LoadOrStore(x.ID, stream); loaded {
		return existing.(*execbridge.Stream)
	}
	s.runExec(x, stream, nil, func() {})
	return stream
}

func (s *Server) getExec(w http.ResponseWriter, r *http.Request, x execRecord) error {
	if !strings.HasSuffix(r.URL.Path, "/output") {
		return s.execView(w, r, x, 0, 0)
	}
	cursor, limit, err := outputRange(r, "cursor", 512<<10)
	if err != nil {
		return err
	}
	return s.execView(w, r, x, uint64(cursor), limit)
}

type execResponse struct {
	ID                  string          `json:"exec_id"`
	Machine             string          `json:"machine_id"`
	EnvironmentRevision json.RawMessage `json:"environment_revision,omitempty"`
	SourceBinding       string          `json:"source_binding"`
	SourceDeviceID      string          `json:"source_device_id,omitempty"`
	execbridge.Snapshot
}

func (s *Server) execView(w http.ResponseWriter, r *http.Request, x execRecord, cursor uint64, limit int) error {
	stream := s.streamFor(x)
	var view execbridge.Snapshot
	q := r.URL.Query()
	waitOutput := limit > 0 && q.Get("wait") == "true"
	afterState := q.Get("after_state")
	if r.Method == http.MethodGet && (waitOutput || limit == 0 && afterState != "") {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		view = stream.Wait(ctx, cursor, limit, afterState)
		if err := r.Context().Err(); err != nil {
			return err
		}
	} else {
		view, _ = stream.Read(cursor, limit)
	}
	source := s.execBridgeSource(x, view.Done)
	return write(w, 200, execResponse{ID: x.ID, Machine: x.Machine, EnvironmentRevision: x.EnvironmentRevision,
		SourceBinding: bridgeSourceBinding(source), SourceDeviceID: source.DeviceID, Snapshot: view})
}

func (s *Server) execBridgeSource(x execRecord, done bool) bridgeSource {
	if active, ok := s.guestExecs.Load(x.ID); ok && !done && x.Binding == x.Current {
		return active.(*guestExec).source
	}
	return bridgeSource{}
}

type terminalInput = execbridge.TerminalInput

func (s *Server) execControl(w http.ResponseWriter, r *http.Request, x execRecord) error {
	var in terminalInput
	if err := decode(r, &in); err != nil {
		return err
	}
	in.Type = path.Base(r.URL.Path)
	receipt, err := s.applyExecFrame(r.Context(), x, in)
	if err != nil {
		return err
	}
	return write(w, 200, receipt)
}

func (s *Server) applyExecFrame(ctx context.Context, x execRecord, in terminalInput) (any, error) {
	if in.Type != "stdin" && in.Type != "resize" {
		return nil, registry.ErrInvalid
	}
	if x.Binding != x.Current || execTerminal(x.State) {
		return nil, execLost()
	}
	if x.Bundle != "" {
		session, err := s.currentGuestExec(ctx, x)
		if err != nil {
			return nil, err
		}
		reply, err := session.Apply(ctx, in)
		return reply, guestExecError(err)
	}
	adapter, err := s.execRuntime(ctx, x)
	if err != nil {
		return nil, err
	}
	if in.Type == "resize" {
		return map[string]bool{"resized": true}, adapter.ResizeExec(ctx, x.Runtime, x.Upstream, in.Cols, in.Rows)
	}
	seq, err := adapter.WriteExec(ctx, x.Runtime, x.Upstream, in.Seq, in.Data, in.EOF)
	if err == nil {
		s.streamFor(x).Applied(seq)
	}
	return map[string]uint64{"stdin_seq": seq}, err
}

func (s *Server) cancelForegroundExec(parent context.Context, x execRecord) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
	defer cancel()
	if err := s.stopExecSession(ctx, x, "foreground exec cancelled"); err != nil && !errors.Is(err, registry.ErrNotFound) {
		slog.WarnContext(ctx, "Foreground Exec cancellation failed", "exec_id", x.ID, "error", err)
	}
}

// stopExecSession retains the receipt. Explicit dismissal can remove it after a confirmed stop.
func (s *Server) stopExecSession(ctx context.Context, x execRecord, message string) error {
	unlock, err := s.lockLeaseDelivery(ctx, "exec:"+x.ID)
	if err != nil {
		return err
	}
	defer unlock()
	return s.stopExecSessionLocked(ctx, x, message)
}

func (s *Server) stopExecSessionLocked(ctx context.Context, x execRecord, message string) error {
	x, err := scanExec(s.DB.ReadDB().QueryRowContext(ctx, "SELECT "+execColumns+execTables+" WHERE x.id=?", x.ID))
	if err != nil {
		return err
	}
	if value, ok := s.guestExecs.Load(x.ID); ok {
		value.(*guestExec).session.Close(message)
	} else if x.Bundle == "" && x.Binding == x.Current && !execTerminal(x.State) && x.State != "reserved" {
		adapter, err := s.execRuntime(ctx, x)
		if err != nil {
			return err
		}
		if err := adapter.DeleteExec(ctx, x.Runtime, x.Upstream); err != nil && !errors.Is(err, rt.ErrNotFound) {
			return err
		}
	}
	return nil
}

func (s *Server) deleteExec(w http.ResponseWriter, r *http.Request, x execRecord) error {
	ctx := r.Context()
	unlock, err := s.lockLeaseDelivery(ctx, "exec:"+x.ID)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.stopExecSessionLocked(ctx, x, "Guest exec session terminated"); err != nil {
		return err
	}
	if _, err := s.DB.DB().ExecContext(ctx, "DELETE FROM exec_sessions WHERE id=?", x.ID); err != nil {
		return err
	}
	if value, ok := s.execStreams.LoadAndDelete(x.ID); ok {
		value.(*execbridge.Stream).Lost("exec session dismissed")
	}
	return write(w, http.StatusOK, map[string]any{"exec_id": x.ID, "machine_id": x.Machine, "dismissed": true})
}

func (s *Server) attachExec(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("exec")
	p, err := s.streamPrincipal(r, id)
	if err != nil {
		return err
	}
	foreground := r.URL.Query().Get("foreground") == "true"
	x, err := s.authorizedExec(r.Context(), p, id, foreground)
	if err != nil {
		return err
	}
	stream := s.streamFor(x)
	initial, _ := stream.Read(0, 0)
	cursor := uint64(0)
	if r.URL.Query().Has("cursor") {
		cursor, err = strconv.ParseUint(r.URL.Query().Get("cursor"), 10, 63)
		if err != nil || cursor > initial.End {
			return registry.ErrInvalid
		}
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{terminalProtocol}})
	if err != nil {
		return nil
	}
	defer conn.CloseNow()
	if foreground {
		defer s.cancelForegroundExec(r.Context(), x)
	}
	conn.SetReadLimit(96 << 10)
	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	var check func(context.Context) error
	if x.Bundle != "" {
		check = func(ctx context.Context) error { return s.CheckAccessPrincipal(ctx, p, x.Machine) }
	}
	if err := terminalReader(ctx, stop, conn, initial.StdinApplied, check, func(frame terminalInput) error {
		live, err := s.authorizedExec(ctx, p, id, true)
		if err == nil {
			_, err = s.applyExecFrame(ctx, live, frame)
		}
		return err
	}); err != nil {
		return nil
	}
	for {
		view := stream.Wait(ctx, cursor, 64<<10, "")
		if ctx.Err() != nil || check != nil && check(ctx) != nil {
			return nil
		}
		if view.Gap != nil {
			if err := wsjson.Write(ctx, conn, map[string]any{"type": "gap", "from": view.Gap.From, "to": view.Gap.To}); err != nil {
				return nil
			}
		}
		for _, chunk := range view.Output {
			writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := conn.Write(writeCtx, websocket.MessageBinary, chunk.Data)
			cancel()
			if err != nil {
				return nil
			}
		}
		cursor = view.Next
		if cursor < view.End {
			continue
		}
		if view.Done {
			if view.Error != "" {
				_ = wsjson.Write(ctx, conn, map[string]any{"type": "error", "message": view.Error})
			}
			_ = wsjson.Write(ctx, conn, map[string]any{"type": "exit", "exit_code": view.ExitCode, "state": view.State})
			_ = conn.Close(websocket.StatusNormalClosure, "")
			return nil
		}
	}
}

// The terminal reader keeps stdin half-close independent of the output receipt.
func terminalReader(ctx context.Context, stop context.CancelFunc, conn *websocket.Conn, seq uint64, check func(context.Context) error, input func(terminalInput) error) error {
	if err := wsjson.Write(ctx, conn, map[string]any{"type": "ready", "stdin_seq": seq}); err != nil {
		return err
	}
	if check != nil {
		go gateway.RecheckWhileActive(ctx, check, func(error) { stop() })
	}
	go func() {
		defer stop()
		for {
			var frame terminalInput
			if err := wsjson.Read(ctx, conn, &frame); err != nil || check != nil && check(ctx) != nil {
				return
			}
			if err := input(frame); err != nil {
				if err := wsjson.Write(ctx, conn, map[string]any{"type": "error", "message": err.Error()}); err != nil {
					return
				}
			}
		}
	}()
	return nil
}

func checkAccessRevision(ctx context.Context, tx *sql.Tx, machine string, revision int64, expectedBinding string) (string, error) {
	var binding string
	var actual int64
	err := tx.QueryRowContext(ctx, "SELECT coalesce(current_binding_id,''),revision FROM machines WHERE id=? AND deleted_at IS NULL", machine).Scan(&binding, &actual)
	if err != nil {
		return "", err
	}
	if binding == "" {
		return "", registry.ErrNotFound
	}
	if revision != 0 && revision != actual {
		return "", registry.ErrRevision
	}
	if expectedBinding != "" && binding != expectedBinding {
		return "", registry.ErrGeneration
	}
	return binding, nil
}
