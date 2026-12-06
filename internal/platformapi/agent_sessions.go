package platformapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sandbox-platform/internal/agents"
	"sandbox-platform/internal/agentsindex"
	"sandbox-platform/internal/apitypes"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/gateway"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/sealed"
	"sandbox-platform/internal/tasks"
)

func (s *Server) agentSessionsRoutes() {
	s.registerAgentRoutes(s.route)
}

func (s *Server) registerAgentRoutes(register func(string, handler)) {
	register("POST /v1/machines/{machine}/agents", s.agentStart)
	register("GET /v1/machines/{machine}/agents", s.agentList)
	register("GET /v1/machines/{machine}/agents/by-request/{request}", s.agentStartReceipt)
	register("GET /v1/machines/{machine}/agent-harnesses", s.agentHarnesses)
	register("GET /v1/agents/{session}", s.agentStatus)
	register("GET /v1/agents/{session}/requests/{request}", s.agentMessageReceipt)
	register("GET /v1/agents/{session}/turns/{turn}", s.agentTurn)
	register("GET /v1/agents/{session}/events", s.agentEvents)
	register("POST /v1/agents/{session}/messages", s.agentSend)
	register("POST /v1/agents/{session}/interrupt", s.agentInterrupt)
	register("POST /v1/agents/{session}/close", s.agentClose)
	register("POST /v1/agents/{session}/respond", s.agentRespond)
	register("GET /v1/agent-runs", s.agentRuns)
}

func (s *Server) agentIndex() agentsindex.Store { return agentsindex.Store{DB: s.DB} }

type agentStartInput struct {
	Harness            string            `json:"harness"`
	Model              string            `json:"model,omitempty"`
	Effort             string            `json:"effort,omitempty"`
	Cwd                string            `json:"cwd,omitempty"`
	AccountID          string            `json:"account_id,omitempty"`
	GuestAccount       bool              `json:"guest_account,omitempty"`
	Instructions       string            `json:"instructions,omitempty"`
	MaxSteps           int               `json:"max_steps,omitempty"`
	IdleReclaim        bool              `json:"idle_reclaim,omitempty"`
	Env                map[string]string `json:"env,omitempty"`
	RequestID          string            `json:"request_id,omitempty"`
	ExpectedGeneration int64             `json:"expected_generation"`
	ForkOperationID    string            `json:"fork_operation_id,omitempty"`
	SourceSessionID    string            `json:"source_session_id,omitempty"`
}

func validAgentRequestID(id string) bool {
	return id != "" && len(id) <= 256 && strings.TrimSpace(id) == id &&
		strings.IndexFunc(id, func(r rune) bool { return r < 33 || r == 127 || strings.ContainsRune("/?#", r) }) == -1
}

func agentSessionID(machine, principal, request string) string {
	key := sha256.Sum256(lifecycle.JSON([3]string{machine, principal, request}))
	return "agent_" + hex.EncodeToString(key[:20])
}

func (s *Server) agentStart(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine := r.PathValue("machine")
	if err := p.Authorize(auth.ActionManage, machine); err != nil {
		return err
	}
	var input agentStartInput
	if err := decode(r, &input); err != nil {
		return err
	}
	if input.Harness == "claude-code" {
		input.Harness = "claude"
	}
	delegated := agentDelegationFrom(r.Context())
	if delegated != nil {
		if input.AccountID != "" || input.SourceSessionID != "" || input.ForkOperationID != "" {
			return auth.ErrForbidden
		}
		input.GuestAccount = true
	}
	if input.RequestID == "" {
		input.RequestID = r.Header.Get("Idempotency-Key")
	}
	if !validAgentRequestID(input.RequestID) || !validAgentRequestID(r.Header.Get("Idempotency-Key")) ||
		input.ExpectedGeneration < 1 || input.MaxSteps < 0 || (input.ForkOperationID == "") != (input.SourceSessionID == "") ||
		input.GuestAccount && input.AccountID != "" ||
		len(input.Model) > 128 || len(input.Effort) > 128 || len(input.AccountID) > 128 {
		return registry.ErrInvalid
	}
	if _, err := revision(r); err != nil {
		return err
	}
	if err := environment.ValidateOverrides(input.Env); err != nil {
		return environmentError(err)
	}
	for key := range input.Env {
		if strings.HasPrefix(key, "SANDBOX_AGENT_") {
			return registry.ErrInvalid
		}
	}
	ctx := r.Context()
	id := agentSessionID(machine, p.ID, input.RequestID)
	fingerprint, err := sealed.New(s.Config.StateDir).Fingerprint(lifecycle.JSON([2]any{id, input}))
	if err != nil {
		return err
	}
	control, err := s.DB.Control(ctx)
	if err != nil {
		return err
	}
	if control.ControlEpoch != r.Header.Get("If-Control-Epoch") {
		return registry.ErrControlEpoch
	}
	replay := func() (bool, error) {
		prior, err := s.agentIndex().Get(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if prior.Fingerprint != fingerprint {
			return false, registry.ErrIdempotency
		}
		var original sql.NullString
		err = s.DB.ReadDB().QueryRowContext(ctx, `SELECT operation_id FROM idempotency
			WHERE control_epoch=? AND principal_id=? AND scope=? AND key=?`, control.ControlEpoch,
			p.ID, envelope(r, p, nil).StorageScope(), r.Header.Get("Idempotency-Key")).Scan(&original)
		if err == nil && original.String != prior.OperationID {
			return false, registry.ErrIdempotency
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		op, err := s.DB.GetOperation(ctx, prior.OperationID)
		if err != nil {
			return false, err
		}
		w.Header().Set("Location", "/v1/operations/"+op.ID)
		return true, write(w, http.StatusAccepted, op)
	}
	if found, err := replay(); found || err != nil {
		return err
	}
	m, err := s.DB.GetMachine(ctx, machine)
	if err != nil {
		return err
	}
	if m.CurrentBinding == nil || m.CurrentBinding.RuntimeInstanceObjectID == "" {
		return rt.ErrUnsupported
	}
	ownerEpoch := "agent_owner_" + fingerprint[:40]
	cfg := agents.Config{
		SessionID: id, RequestID: input.RequestID, MachineID: machine, OwnerEpoch: ownerEpoch,
		Harness: input.Harness, Model: input.Model, Effort: input.Effort, Cwd: input.Cwd,
		AccountID: input.AccountID, GuestAccount: input.GuestAccount, Instructions: input.Instructions, MaxSteps: input.MaxSteps, IdleReclaim: input.IdleReclaim, Env: input.Env,
	}
	branch, err := s.agentBranchStart(ctx, p, *m.CurrentBinding, input, &cfg)
	if err != nil {
		return err
	}
	spec, err := agents.TaskSpec(cfg)
	if err != nil {
		return registry.ErrInvalid
	}
	if _, err := tasks.HashSpec(spec); err != nil {
		return registry.ErrInvalid
	}
	digest, err := s.storeEnv(spec.Env)
	if err != nil {
		return err
	}
	spec.Env = nil
	request := storedTask{
		taskRequest: taskRequest{Spec: spec, TaskKey: id, ExpectedGeneration: input.ExpectedGeneration},
		EnvDigest:   digest, ManagedAgent: true,
	}
	source := principalBridgeSource(p)
	accept := registry.AcceptRequest{
		Kind: "task_start", MachineID: machine, ExpectedGeneration: input.ExpectedGeneration,
		OnAccepted: func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
			return agentsindex.Insert(ctx, tx, agentsindex.Record{
				Session: agentsindex.Session{
					ID: id, RequestID: input.RequestID, MachineID: machine, OperationID: op.ID,
					BindingGeneration: op.BindingGeneration, TaskID: "task_" + strings.TrimPrefix(op.ID, "op_"),
					Harness: cfg.Harness, Model: cfg.Model, Effort: cfg.Effort, Cwd: spec.Cwd,
					AccountID: cfg.AccountID, State: "unknown", CreatedAt: op.CreatedAt, UpdatedAt: op.CreatedAt,
					SourceDeviceID: source.DeviceID, SourceBinding: bridgeSourceBinding(source),
					ForkOperationID: input.ForkOperationID, SourceSessionID: input.SourceSessionID,
					SourceMachineID: branch.sourceMachine, VMCaptureID: branch.captureID, VMCapturedAt: branch.capturedAt, Boundary: branch.boundary,
				},
				PrincipalID: p.ID, Fingerprint: fingerprint, BindingID: op.BindingID, OwnerEpoch: ownerEpoch,
				SourceCredentialID: source.CredentialID,
			})
		},
	}
	if delegated != nil {
		accept.AdmitGuest = delegated.admitStart
	}
	err = s.accept(w, r, p, request, accept)
	if err == nil {
		s.notifyAgentSessions()
	}
	if errors.Is(err, registry.ErrIdempotency) || errors.Is(err, registry.ErrRevision) || errors.Is(err, registry.ErrOperationActive) {
		if found, lookupErr := replay(); found || lookupErr != nil {
			return lookupErr
		}
	}
	return err
}

func (s *Server) agentStartReceipt(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine, request := r.PathValue("machine"), r.PathValue("request")
	if err := p.Authorize(auth.ActionRead, machine); err != nil {
		return err
	}
	row, err := s.agentIndex().Get(r.Context(), agentSessionID(machine, p.ID, request))
	if err != nil {
		return err
	}
	return s.writeAgentStatus(w, r.Context(), row)
}

func (s *Server) agentRecord(r *http.Request, p auth.Principal, action string) (agentsindex.Record, error) {
	row, err := s.agentIndex().Get(r.Context(), r.PathValue("session"))
	if err == nil {
		err = p.Authorize(action, row.MachineID)
	}
	return row, err
}

func (s *Server) agentList(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	id := r.PathValue("machine")
	if err := p.Authorize(auth.ActionRead, id); err != nil {
		return err
	}
	machine, err := s.DB.GetMachine(r.Context(), id)
	if err != nil {
		return err
	}
	rows, err := s.agentIndex().List(r.Context(), id)
	if err != nil {
		return err
	}
	items := make([]agentsindex.Session, 0, len(rows))
	for _, row := range rows {
		if agentDelegationFrom(r.Context()) == nil || row.PrincipalID == p.ID {
			items = append(items, currentAgentIndex(row, machine))
		}
	}
	if agentDelegationFrom(r.Context()) != nil {
		return list(w, r, items, func(item agentsindex.Session) string { return item.ID })
	}
	inherited, err := s.agentIndex().RawCopies(r.Context(), id, machine.BindingGeneration)
	if err != nil {
		return err
	}
	items = append(items, inherited...)
	return list(w, r, items, func(item agentsindex.Session) string { return item.ID })
}

func currentAgentIndex(row agentsindex.Record, m registry.Machine) agentsindex.Session {
	item := row.Session
	if item.State != "closed" && item.State != "failed" &&
		(m.DeletedAt != nil || m.CurrentBinding == nil || !sameAgentBinding(row, *m.CurrentBinding)) {
		item.State, item.ActiveTurnID, item.ErrorCode = "unknown", "", "AGENT_EXECUTION_CHANGED"
	}
	return item
}

func agentBindingIdentity(row agentsindex.Record, b registry.Binding) bool {
	return b.MachineID == row.MachineID && b.ID == row.BindingID && b.Generation == row.BindingGeneration
}

func sameAgentBinding(row agentsindex.Record, b registry.Binding) bool {
	return agentBindingIdentity(row, b) &&
		(row.ExecutionEpoch == 0 || b.ExecutionEpoch == row.ExecutionEpoch)
}

func (s *Server) runningAgentBinding(ctx context.Context, row agentsindex.Record) (registry.Binding, error) {
	m, err := s.DB.GetMachine(ctx, row.MachineID)
	if err != nil {
		return registry.Binding{}, err
	}
	b := m.CurrentBinding
	if m.DeletedAt != nil || b == nil || !sameAgentBinding(row, *b) {
		return registry.Binding{}, agentFailure("AGENT_EXECUTION_CHANGED", "Session belongs to a different machine execution")
	}
	if b.PowerState != registry.PowerRunning || b.ExecutionEpoch < 1 {
		return registry.Binding{}, agentFailure("SERVICE_NOT_READY", "The Agent Session execution is unavailable")
	}
	return *b, nil
}

func agentFailure(code, message string) *lifecycle.Failure {
	return &lifecycle.Failure{Code: code, Message: message}
}

func agentRPCFailure(err error) error {
	var rpc *agents.RPCError
	if !errors.As(err, &rpc) {
		return err
	}
	switch rpc.Code {
	case "INVALID_ARGUMENT", "INVALID_REQUEST":
		return fmt.Errorf("%w: %s", registry.ErrInvalid, rpc.Message)
	case "NOT_FOUND", "REQUEST_NOT_FOUND", "TURN_NOT_FOUND", "SESSION_NOT_FOUND":
		return registry.ErrNotFound
	case "OUTCOME_UNKNOWN":
		return fmt.Errorf("%w: %s", rt.ErrUncertain, rpc.Message)
	default:
		return agentFailure(rpc.Code, rpc.Message)
	}
}

func (s *Server) agentRPC(ctx context.Context, b registry.Binding, input agents.Request) (agents.Response, error) {
	adapter, err := s.ForBinding(b)
	if err != nil {
		return agents.Response{}, err
	}
	guest, ok := adapter.(rt.NativeGuestControl)
	if !ok || b.RuntimeInstanceObjectID == "" || b.IncarnationID == "" || b.ExecutionEpoch < 1 {
		return agents.Response{}, rt.ErrUnsupported
	}
	return agents.Call(ctx, func(ctx context.Context, argv []string, stdin []byte) ([]byte, error) {
		result, err := guest.GuestExec(ctx, b.ExecutionRef(), rt.ExecRequest{
			Command: argv, Stdin: string(stdin), TimeoutSeconds: 15,
		})
		if err != nil {
			return nil, err
		}
		if result.ExitCode != 0 {
			return nil, agentFailure("SERVICE_NOT_READY", "The Guest Agent Session adapter is unavailable")
		}
		return result.Stdout, nil
	}, input)
}

func (s *Server) sessionRPC(ctx context.Context, row agentsindex.Record, b registry.Binding, input agents.Request) (agents.Response, error) {
	if !sameAgentBinding(row, b) {
		return agents.Response{}, registry.ErrGeneration
	}
	input.SessionID, input.OwnerEpoch = row.ID, row.OwnerEpoch
	res, err := s.agentRPC(ctx, b, input)
	if err != nil {
		return res, err
	}
	if g := res.Session; g != nil && (g.ID != row.ID || g.MachineID != row.MachineID ||
		g.OwnerEpoch != row.OwnerEpoch || g.ExecutionEpoch != b.ExecutionEpoch) {
		return agents.Response{}, registry.ErrStaleObservation
	}
	return res, nil
}

func (s *Server) agentHarnesses(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	id := r.PathValue("machine")
	if err := p.Authorize(auth.ActionRead, id); err != nil {
		return err
	}
	m, err := s.DB.GetMachine(r.Context(), id)
	if err != nil {
		return err
	}
	if m.DeletedAt != nil || m.CurrentBinding == nil || m.CurrentBinding.PowerState != registry.PowerRunning {
		return agentFailure("SERVICE_NOT_READY", "Harness discovery requires a running machine")
	}
	res, err := s.agentRPC(r.Context(), *m.CurrentBinding, agents.Request{Method: "discover"})
	if err != nil {
		return agentRPCFailure(err)
	}
	items := res.Harnesses
	if items == nil {
		items = []agents.HarnessDescriptor{}
	}
	return write(w, http.StatusOK, map[string]any{"items": items, "rex": res.Rex})
}

func (s *Server) agentStatus(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	row, err := s.agentRecord(r, p, auth.ActionRead)
	if err != nil {
		return err
	}
	return s.writeAgentStatus(w, r.Context(), row)
}

func (s *Server) writeAgentStatus(w http.ResponseWriter, ctx context.Context, row agentsindex.Record) error {
	if b, err := s.runningAgentBinding(ctx, row); err == nil {
		row = s.refreshAgentStatus(ctx, row, b)
	} else {
		if m, err := s.DB.GetMachine(ctx, row.MachineID); err == nil {
			row.Session = currentAgentIndex(row, m)
		}
	}
	return write(w, http.StatusOK, row.Session)
}

func (s *Server) refreshAgentStatus(ctx context.Context, row agentsindex.Record, b registry.Binding) agentsindex.Record {
	// The Guest socket is keyed by Session ID and can already answer for a
	// replacement. Only the recovery operation may change the owning Task.
	if agentReplacementPending(row, b) {
		return row
	}
	res, err := s.sessionRPC(ctx, row, b, agents.Request{Method: "status"})
	if err == nil && res.Session != nil {
		observed, _ := s.observeAgentStatus(ctx, row, b, res.Session)
		return observed
	}
	if row.OperationID != "" && row.State == "unknown" {
		op, err := s.DB.GetOperation(ctx, row.OperationID)
		if err == nil && op.Terminal() && op.State != registry.Succeeded && op.Effect == registry.EffectNone {
			row.State, row.ErrorCode, row.UpdatedAt = "failed", "AGENT_START_FAILED", op.UpdatedAt
			_ = s.agentIndex().Observe(ctx, row, nil)
		}
	}
	return row
}

func (s *Server) observeAgentStatus(ctx context.Context, row agentsindex.Record, b registry.Binding,
	g *agents.Session) (agentsindex.Record, error) {
	row.ExecutionEpoch, row.ProviderSessionID = g.ExecutionEpoch, g.ProviderSessionID
	row.HarnessVersion, row.Model, row.Effort, row.AccountID = g.HarnessVersion, g.Model, g.Effort, g.AccountID
	row.State, row.ActiveTurnID, row.Queued = g.State, g.ActiveTurn, g.Queued
	row.LastSeq, row.BackgroundCount, row.CloseWhenDone = g.LastSeq, g.BackgroundCount, g.CloseWhenDone
	row.RexSessionID, row.RexBlockID = g.RexSessionID, g.RexBlockID
	row.RexError, row.ErrorCode = "", ""
	if g.RexError != "" {
		row.RexError = "REX_UNAVAILABLE"
	}
	if g.Error != "" {
		row.ErrorCode = "AGENT_ADAPTER_ERROR"
	}
	row.UpdatedAt = g.UpdatedAt
	// A branch keeps the source boundary recorded by its Fork receipt.
	// The Guest's evolving boundary belongs to the child's own provider thread.
	if row.SourceSessionID == "" && g.Boundary != nil {
		row.Boundary = lifecycle.JSON(g.Boundary)
	}
	summaries, cursor, pending, summaryErr := s.readAgentSummaries(ctx, row, b)
	if summaryErr == nil {
		row.SummaryOrdinal, row.SummaryPending = cursor, pending
	} else {
		row.SummaryPending = true
	}
	return row, s.agentIndex().Observe(ctx, row, summaries)
}

func (s *Server) readAgentSummaries(ctx context.Context, row agentsindex.Record, b registry.Binding) ([]agentsindex.Summary, uint64, bool, error) {
	const limit = 128
	page, err := s.sessionRPC(ctx, row, b, agents.Request{Method: "summaries", AfterSeq: row.SummaryOrdinal, Limit: limit})
	if err != nil {
		return nil, 0, false, err
	}
	cursor := row.SummaryOrdinal
	oldest := time.Now().Add(-agentsindex.SummaryRetention)
	summaries := make([]agentsindex.Summary, 0, len(page.Summaries))
	for _, v := range page.Summaries {
		ordinal := v.Ordinal
		if ordinal == 0 {
			// Preview adapters used the turn ordinal in their generated ID.
			ordinal, _ = strconv.ParseUint(strings.TrimPrefix(v.TurnID, "turn_"), 10, 64)
		}
		if ordinal <= cursor || v.TurnID == "" || v.SessionID != row.ID || v.MachineID != row.MachineID {
			return nil, 0, false, registry.ErrStaleObservation
		}
		cursor = ordinal
		if v.FinishedAt.Before(oldest) {
			continue
		}
		var usage map[string]uint64
		if json.Unmarshal(v.Usage, &usage) != nil {
			usage = nil
		}
		summaries = append(summaries, agentsindex.Summary{ID: row.ID + ":" + v.TurnID,
			SessionID: row.ID, MachineID: row.MachineID, TurnID: v.TurnID, Harness: row.Harness,
			Model: row.Model, FinishedAt: v.FinishedAt, FinishReason: v.FinishReason,
			DurationMS: v.DurationMS, Usage: usage, HasError: v.HasError})
	}
	return summaries, cursor, len(page.Summaries) >= limit, nil
}

func (s *Server) agentRuns(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	query := r.URL.Query()
	machine := query.Get("machine_id")
	if machine == "" {
		machine = p.Scope.MachineID
	}
	if err := p.Authorize(auth.ActionRead, machine); err != nil {
		return err
	}
	filter := agentsindex.SummaryFilter{MachineID: machine, SessionID: query.Get("session_id")}
	if query.Has("since") {
		since, err := time.Parse(time.RFC3339, query.Get("since"))
		if err != nil || since.IsZero() {
			return registry.ErrInvalid
		}
		filter.Since = since
	}
	if agentDelegationFrom(r.Context()) != nil {
		filter.PrincipalID = p.ID
	}
	out, err := s.agentIndex().Summaries(r.Context(), filter)
	if err != nil {
		return err
	}
	return list(w, r, out, func(item agentsindex.Summary) string { return item.ID })
}

type agentTurnView struct {
	ID string `json:"turn_id"`
	agents.Turn
}

func (s *Server) agentTurn(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	row, err := s.agentRecord(r, p, auth.ActionRead)
	if err != nil {
		return err
	}
	ctx := r.Context()
	b, err := s.runningAgentBinding(ctx, row)
	if err != nil {
		return err
	}
	res, err := s.sessionRPC(ctx, row, b, agents.Request{Method: "turn", TurnID: r.PathValue("turn")})
	if err != nil {
		return agentRPCFailure(err)
	}
	if res.Turn == nil || res.Turn.ID != r.PathValue("turn") {
		return registry.ErrNotFound
	}
	if res.Turn.FinishedAt != nil {
		s.refreshAgentStatus(ctx, row, b)
	}
	return write(w, http.StatusOK, agentTurnView{res.Turn.ID, *res.Turn})
}

func (s *Server) agentEvents(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	row, err := s.agentRecord(r, p, auth.ActionRead)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	limit := 100
	if q.Has("limit") {
		limit, err = strconv.Atoi(q.Get("limit"))
		if err != nil || limit < 1 || limit > 100 {
			return registry.ErrInvalid
		}
	}
	var after uint64
	if q.Has("after_seq") {
		after, err = strconv.ParseUint(q.Get("after_seq"), 10, 53)
		if err != nil {
			return registry.ErrInvalid
		}
	}
	if r.Header.Get("Accept") == agentEventStreamType {
		return s.streamAgentEvents(w, r, p, row, after, limit)
	}
	page, err := s.readAgentEventPage(r.Context(), row, after, limit, 0)
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, page)
}

const agentEventStreamType = "application/x-ndjson"

type agentEventPage struct {
	Items    []agents.Event         `json:"items"`
	Next     uint64                 `json:"next_after_seq"`
	Gap      bool                   `json:"gap"`
	Resume   uint64                 `json:"resume_after_seq"`
	Complete bool                   `json:"complete"`
	Error    *agentEventStreamError `json:"error,omitempty"`
}

func (s *Server) readAgentEventPage(ctx context.Context, row agentsindex.Record, after uint64, limit, waitMillis int) (agentEventPage, error) {
	b, err := s.runningAgentBinding(ctx, row)
	if err != nil {
		return agentEventPage{}, err
	}
	res, err := s.sessionRPC(ctx, row, b, agents.Request{Method: "events", AfterSeq: after, Limit: limit, WaitMillis: waitMillis})
	if err != nil {
		return agentEventPage{}, agentRPCFailure(err)
	}
	if res.EventPage == nil {
		return agentEventPage{}, agentFailure("SERVICE_NOT_READY", "The Guest did not provide an event page")
	}
	guest := res.EventPage
	page := agentEventPage{Items: guest.Events, Next: after, Resume: guest.ResumeAfter, Gap: guest.Gap}
	if page.Gap {
		if guest.RetainedFrom == 0 {
			return agentEventPage{}, agentFailure("SERVICE_NOT_READY", "The Guest returned an invalid Agent event retention cursor")
		}
		page.Resume = guest.RetainedFrom - 1
		page.Next = page.Resume
	}
	if page.Items == nil {
		page.Items = []agents.Event{}
	}
	for _, item := range page.Items {
		page.Next = max(page.Next, item.Seq)
	}
	if waitMillis > 0 && page.Next == after && res.Session != nil && res.Session.State == "unknown" {
		return agentEventPage{}, agentFailure("SERVICE_NOT_READY", "The Guest Agent Session owner is unavailable")
	}
	page.Complete = res.Session != nil && (res.Session.State == "closed" || res.Session.State == "failed") && page.Next >= guest.LastSeq
	return page, nil
}

type agentEventStreamError struct {
	Status  int    `json:"status"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func agentEventReadError(err error) *agentEventStreamError {
	switch {
	case errors.Is(err, auth.ErrUnauthenticated), errors.Is(err, registry.ErrUnauthorized):
		return &agentEventStreamError{http.StatusUnauthorized, "UNAUTHENTICATED", err.Error()}
	case errors.Is(err, auth.ErrForbidden):
		return &agentEventStreamError{http.StatusForbidden, "PERMISSION_DENIED", err.Error()}
	}
	var failure *lifecycle.Failure
	if errors.As(err, &failure) {
		return &agentEventStreamError{http.StatusConflict, failure.Code, failure.Message}
	}
	return &agentEventStreamError{http.StatusServiceUnavailable, "AGENT_EVENT_READ_FAILED", "Could not read events from the Agent Session execution"}
}

func (s *Server) streamAgentEvents(w http.ResponseWriter, r *http.Request, p auth.Principal, row agentsindex.Record, after uint64, limit int) error {
	ctx, cancel := context.WithCancelCause(s.withAuthWatch(r.Context()))
	defer cancel(nil)
	check := func(checkCtx context.Context) error {
		if delegated := agentDelegationFrom(checkCtx); delegated != nil {
			return delegated.check(checkCtx)
		}
		current, _, err := s.authenticate(r.WithContext(checkCtx))
		if err != nil {
			return err
		}
		if current.ID != p.ID || current.CredentialID != p.CredentialID {
			return auth.ErrForbidden
		}
		return current.Authorize(auth.ActionRead, row.MachineID)
	}
	page, err := s.readAgentEventPage(ctx, row, after, limit, 0)
	if err != nil {
		return err
	}
	if err := check(ctx); err != nil {
		return err
	}
	w.Header().Add("Vary", "Accept")
	w.Header().Set("Content-Type", agentEventStreamType)
	w.Header().Set("X-Accel-Buffering", "no")
	encoder, controller := json.NewEncoder(w), http.NewResponseController(w)
	var (
		writeMu      sync.Mutex
		streamClosed bool
		inWrite      bool
	)
	stopWrite := context.AfterFunc(ctx, func() {
		writeMu.Lock()
		if !streamClosed && inWrite {
			_ = controller.SetWriteDeadline(time.Now())
		}
		writeMu.Unlock()
	})
	defer func() {
		stopWrite()
		writeMu.Lock()
		streamClosed = true
		writeMu.Unlock()
	}()
	writePage := func(page agentEventPage, timeout time.Duration, interruptible bool) bool {
		writeMu.Lock()
		if streamClosed || (interruptible && ctx.Err() != nil) {
			writeMu.Unlock()
			return false
		}
		_ = controller.SetWriteDeadline(time.Now().Add(timeout))
		inWrite = interruptible
		writeMu.Unlock()
		ok := encoder.Encode(page) == nil && controller.Flush() == nil
		writeMu.Lock()
		inWrite = false
		writeMu.Unlock()
		return ok
	}
	flush := func(page agentEventPage) bool {
		return writePage(page, 15*time.Second, true)
	}
	failStream := func(err error) error {
		writePage(agentEventPage{Next: after, Error: agentEventReadError(err)}, 2*time.Second, false)
		return nil
	}
	var recheckErr atomic.Pointer[error]
	go gateway.RecheckWhileActive(ctx, check, func(err error) {
		recheckErr.CompareAndSwap(nil, &err)
		cancel(err)
	})
	if !flush(page) {
		if ptr := recheckErr.Load(); ptr != nil && *ptr != nil {
			return failStream(*ptr)
		}
		return nil
	}
	if page.Complete {
		return nil
	}
	after = page.Next
	heartbeat := time.NewTicker(5 * time.Second)
	defer heartbeat.Stop()

	type readResult struct {
		page agentEventPage
		err  error
	}
	readNext := func(cursor uint64) <-chan readResult {
		result := make(chan readResult, 1)
		go func() {
			page, err := s.readAgentEventPage(ctx, row, cursor, limit, 10000)
			result <- readResult{page, err}
		}()
		return result
	}
	pending := readNext(after)
	for {
		select {
		case <-ctx.Done():
			if ptr := recheckErr.Load(); ptr != nil && *ptr != nil {
				return failStream(*ptr)
			}
			return nil
		case <-heartbeat.C:
			if !flush(agentEventPage{Items: []agents.Event{}, Next: after}) {
				return nil
			}
		case result := <-pending:
			if ctx.Err() != nil {
				// Let the cancellation case report the delegated authority failure.
				pending = nil
				continue
			}
			if err := check(ctx); err != nil {
				return failStream(err)
			}
			if result.err != nil {
				return failStream(result.err)
			}
			page := result.page
			if page.Next != after || page.Complete || page.Gap {
				if !flush(page) || page.Complete {
					return nil
				}
				after = page.Next
			}
			pending = readNext(after)
		}
	}
}

type agentSendInput struct {
	RequestID   string `json:"request_id,omitempty"`
	Input       string `json:"input"`
	When        string `json:"when,omitempty"`
	TimeoutSecs int    `json:"timeout_secs,omitempty"`
	MaxSteps    int    `json:"max_steps,omitempty"`
}

func (s *Server) agentSend(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	row, err := s.agentRecord(r, p, auth.ActionManage)
	if err != nil {
		return err
	}
	var input agentSendInput
	if err := decode(r, &input); err != nil {
		return err
	}
	if input.RequestID == "" {
		input.RequestID = r.Header.Get("Idempotency-Key")
	}
	if input.When == "" {
		input.When = "next"
	}
	if !validAgentRequestID(input.RequestID) || strings.TrimSpace(input.Input) == "" || len(input.Input) > 64<<10 ||
		input.When != "next" && input.When != "now" || input.TimeoutSecs < 0 || input.TimeoutSecs > 86400 || input.MaxSteps < 0 {
		return registry.ErrInvalid
	}
	payload := lifecycle.JSON(input)
	defer clear(payload)
	fingerprint, err := sealed.New(s.Config.StateDir).Fingerprint(payload)
	if err != nil {
		return err
	}
	in := agentsindex.Inbox{
		Message:   agentsindex.Message{RequestID: input.RequestID, AcceptedAt: time.Now().UTC(), Delivery: "unknown", QueueState: "pending"},
		SessionID: row.ID, PrincipalID: p.ID, CredentialID: p.CredentialID,
		ControlEpoch: r.Header.Get("If-Control-Epoch"), Fingerprint: fingerprint,
	}
	delegated := agentDelegationFrom(r.Context())
	if delegated != nil {
		in.CredentialID = delegated.credential
	}
	cipher, err := s.taskEnvCipher(true)
	if err != nil {
		return err
	}
	nonce := make([]byte, cipher.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	in.Ciphertext = cipher.Seal(nonce, nonce, payload, agentInboxAAD(in))
	_, err = s.applyMutation(r, p, map[string]string{"request_id": input.RequestID, "fingerprint": fingerprint},
		func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			if delegated != nil {
				if err := delegated.admitMutation(ctx, tx); err != nil {
					return registry.MutationResult{}, err
				}
			}
			message, err := agentsindex.Reserve(ctx, tx, in)
			return registry.MutationResult{Response: lifecycle.JSON(message)}, err
		})
	if err != nil {
		return err
	}
	ctx := r.Context()
	in, err = s.agentIndex().Inbox(ctx, row.ID, input.RequestID)
	if err != nil {
		return err
	}
	message := s.reconcileAgentMessage(ctx, row, in, true)
	status := http.StatusOK
	if message.QueueState == "pending" || message.QueueState == "sending" {
		status = http.StatusAccepted
		s.notifyAgentSessions()
	}
	return write(w, status, message)
}

func agentInboxAAD(in agentsindex.Inbox) []byte {
	return lifecycle.JSON([4]string{"sandbox-agent-inbox-v1", in.SessionID, in.RequestID, in.Fingerprint})
}

func (s *Server) agentMessageReceipt(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	row, err := s.agentRecord(r, p, auth.ActionRead)
	if err != nil {
		return err
	}
	ctx := r.Context()
	in, err := s.agentIndex().Inbox(ctx, row.ID, r.PathValue("request"))
	if err != nil {
		return err
	}
	message := s.reconcileAgentMessage(ctx, row, in, false)
	return write(w, http.StatusOK, message)
}

func (s *Server) agentInboxPrincipal(ctx context.Context, in agentsindex.Inbox, machine string) (auth.Principal, error) {
	if strings.HasPrefix(in.CredentialID, "gc_") {
		return s.Auth.GuestAgentSender(ctx, in.PrincipalID, in.CredentialID, machine)
	}
	p := auth.Principal{ID: in.PrincipalID, CredentialID: in.CredentialID}
	var scope []byte
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT p.username,c.scope_json FROM principals p
		JOIN credentials c ON c.principal_id=p.id JOIN meta m ON m.id=1
		WHERE p.id=? AND c.id=? AND m.control_epoch=? AND m.maintenance=0 AND p.disabled=0 AND
			c.kind IN ('api_token','web_session') AND c.revoked_at IS NULL AND (c.expires_at IS NULL OR c.expires_at>?)`,
		p.ID, p.CredentialID, in.ControlEpoch, time.Now().UnixMilli()).Scan(&p.Username, &scope)
	if err != nil {
		return p, err
	}
	return p, json.Unmarshal(scope, &p.Scope)
}

func agentMessage(in agentsindex.Inbox, msg *agents.Message) agentsindex.Message {
	message := in.Message
	message.ID, message.Delivery, message.QueueState, message.ErrorCode = msg.ID, msg.Delivery, msg.QueueState, msg.ErrorCode
	message.TargetTurnID = msg.TargetTurn
	if msg.QueueState == "dispatching" {
		// A provider hint is not a confirmed target for wait or run.
		message.TargetTurnID = ""
	}
	return message
}

func (s *Server) reconcileAgentMessage(ctx context.Context, row agentsindex.Record, in agentsindex.Inbox, deliver bool) agentsindex.Message {
	result := in.Message
	if in.State == "complete" && (result.TargetTurnID != "" || result.ErrorCode != "" ||
		result.QueueState == "discarded" || result.QueueState == "cancelled") {
		return result
	}
	finish := func(code string) agentsindex.Message {
		if code == "AGENT_DELIVERY_UNKNOWN" {
			result.Delivery = "unknown"
		}
		result.QueueState, result.ErrorCode = "rejected", code
		if err := s.agentIndex().Complete(ctx, in, result); err != nil {
			if prior, lookupErr := s.agentIndex().Inbox(ctx, in.SessionID, in.RequestID); lookupErr == nil {
				return prior.Message
			}
		}
		return result
	}
	var b registry.Binding
	var err error
	if in.State == "pending" {
		if !deliver {
			return result
		}
		unlock, err := s.lockLeaseDelivery(ctx, "agent-inbox:"+row.ID)
		if err != nil {
			return result
		}
		defer unlock()
		in, err = s.agentIndex().Inbox(ctx, row.ID, in.RequestID)
		if err != nil || in.State != "pending" {
			return in.Message
		}
		control, err := s.DB.Control(ctx)
		if err != nil || control.Maintenance {
			return result
		}
		if control.ControlEpoch != in.ControlEpoch {
			return finish("AGENT_CONTROL_EPOCH_CHANGED")
		}
		p, err := s.agentInboxPrincipal(ctx, in, row.MachineID)
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, auth.ErrForbidden) || errors.Is(err, auth.ErrUnauthenticated) || err == nil && !p.Allows(auth.ActionManage, row.MachineID) {
			return finish("AGENT_SENDER_UNAUTHORIZED")
		}
		if err != nil {
			return result
		}
		if row.State == "closed" || row.State == "failed" {
			return finish("AGENT_SESSION_UNAVAILABLE")
		}
		m, err := s.DB.GetMachine(ctx, row.MachineID)
		if err != nil {
			return result
		}
		if m.DeletedAt != nil || m.CurrentBinding == nil || !agentBindingIdentity(row, *m.CurrentBinding) ||
			m.CurrentBinding.ExecutionEpoch < row.ExecutionEpoch {
			return finish("AGENT_EXECUTION_CHANGED")
		}
		var release func()
		if strings.HasPrefix(in.CredentialID, "gc_") {
			recheck := func(checkCtx context.Context) error {
				_, err := s.agentInboxPrincipal(checkCtx, in, row.MachineID)
				return err
			}
			b, release, err = s.AccessGuest(ctx, p, row.MachineID, recheck)
		} else {
			b, release, err = s.Access(ctx, p, row.MachineID)
		}
		if err != nil {
			return result
		}
		defer release()
		row, err = s.agentIndex().Get(ctx, row.ID)
		if err != nil {
			return result
		}
		if !agentBindingIdentity(row, b) || b.ExecutionEpoch < row.ExecutionEpoch {
			return finish("AGENT_EXECUTION_CHANGED")
		}
		if !sameAgentBinding(row, b) || row.State == "dormant" || agentReplacementPending(row, b) {
			resumed, err := s.resumeAgentExecution(ctx, row, b, p, in)
			if errors.Is(err, errAgentResumeProtocol) {
				return finish("AGENT_RESUME_PROTOCOL_ERROR")
			}
			if errors.Is(err, errAgentResumeFailed) {
				return finish("AGENT_RESUME_FAILED")
			}
			if err != nil || !sameAgentBinding(resumed, b) || resumed.State == "dormant" {
				return result
			}
			row = resumed
		}
		// Status proves the adapter is ready before claiming the only dispatch.
		if res, err := s.sessionRPC(ctx, row, b, agents.Request{Method: "status"}); err != nil || res.Session == nil {
			return result
		} else {
			switch res.Session.State {
			case "idle", "running":
				// The live adapter is ready to accept a message.
			case "closed", "failed":
				return finish("AGENT_SESSION_UNAVAILABLE")
			default:
				// An offline status record can be read while the harness starts.
				// Leave the original request pending until the live owner responds.
				return result
			}
		}
		cipher, err := s.taskEnvCipher(false)
		if err != nil || len(in.Ciphertext) < cipher.NonceSize() {
			return finish("AGENT_INBOX_UNAVAILABLE")
		}
		n := cipher.NonceSize()
		raw, err := cipher.Open(nil, in.Ciphertext[:n], in.Ciphertext[n:], agentInboxAAD(in))
		if err != nil {
			return finish("AGENT_INBOX_UNAVAILABLE")
		}
		defer clear(raw)
		var input agentSendInput
		if err := json.Unmarshal(raw, &input); err != nil {
			return finish("AGENT_INBOX_UNAVAILABLE")
		}
		claimed, err := s.agentIndex().Claim(ctx, in)
		if err != nil || !claimed {
			return result
		}
		in.State = "sending"
		res, err := s.sessionRPC(ctx, row, b, agents.Request{Method: "send", RequestID: in.RequestID,
			Input: input.Input, When: input.When, TimeoutSecs: input.TimeoutSecs, MaxSteps: input.MaxSteps})
		var rpc *agents.RPCError
		switch {
		case err == nil && res.Message != nil && res.Message.RequestID == in.RequestID:
			result = agentMessage(in, res.Message)
			if s.agentIndex().Complete(ctx, in, result) == nil {
				return result
			}
		case errors.As(err, &rpc) && rpc.Code != "OUTCOME_UNKNOWN":
			return finish(rpc.Code)
		}
		result.QueueState = "sending"
		return result
	}
	if in.State == "sending" {
		result.QueueState = "sending"
	}
	b, err = s.runningAgentBinding(ctx, row)
	if err != nil {
		var failure *lifecycle.Failure
		if in.State == "sending" && errors.As(err, &failure) && failure.Code == "AGENT_EXECUTION_CHANGED" {
			m, lookup := s.DB.GetMachine(ctx, row.MachineID)
			if lookup == nil && m.DeletedAt == nil && m.CurrentBinding != nil &&
				agentBindingIdentity(row, *m.CurrentBinding) && m.CurrentBinding.ExecutionEpoch > row.ExecutionEpoch {
				// A recoverable copy may still contain the original receipt.
				if m.CurrentBinding.PowerState == registry.PowerRunning {
					if receipt, err := s.recoverAgentDelivery(ctx, row, *m.CurrentBinding, in); err == nil {
						return receipt
					}
				}
				return result
			}
			return finish("AGENT_DELIVERY_UNKNOWN")
		}
		return result
	}
	res, err := s.sessionRPC(ctx, row, b, agents.Request{Method: "request", RequestID: in.RequestID})
	if err != nil {
		if in.State == "sending" && time.Since(in.AcceptedAt) >= 30*time.Second &&
			errors.Is(agentRPCFailure(err), registry.ErrNotFound) {
			_ = s.agentIndex().Requeue(ctx, in)
		}
		return result
	}
	if res.Message == nil || res.Message.RequestID != in.RequestID {
		return result
	}
	result = agentMessage(in, res.Message)
	_ = s.agentIndex().Complete(ctx, in, result)
	return result
}

func (s *Server) agentInterrupt(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	row, err := s.agentRecord(r, p, auth.ActionManage)
	if err != nil {
		return err
	}
	var body apitypes.AgentInterrupt
	if err := decode(r, &body); err != nil {
		return err
	}
	if body.TurnID != "" && body.MessageID != "" || body.ClearQueue && (body.TurnID != "" || body.MessageID != "") {
		return registry.ErrInvalid
	}
	ctx := r.Context()
	if body.ClearQueue {
		if row.PrincipalID != p.ID {
			return auth.ErrForbidden
		}
		unlock, err := s.lockLeaseDelivery(ctx, "agent-inbox:"+row.ID)
		if err != nil {
			return err
		}
		defer unlock()
	}
	b, err := s.runningAgentBinding(ctx, row)
	if err != nil {
		return err
	}
	return s.changeAgent(w, r, p, row, b, agents.Request{
		Method: "interrupt", TurnID: body.TurnID, MessageID: body.MessageID, ClearQueue: body.ClearQueue,
	})
}

func (s *Server) prepareAgentInterrupt(ctx context.Context, p auth.Principal, row agentsindex.Record, b registry.Binding, request *agents.Request) error {
	turnID, messageID := request.TurnID, request.MessageID
	if turnID == "" && messageID == "" {
		res, err := s.sessionRPC(ctx, row, b, agents.Request{Method: "status"})
		if err != nil {
			return agentRPCFailure(err)
		}
		if res.Session == nil {
			return agentFailure("SERVICE_NOT_READY", "The Guest did not provide Agent Session status")
		}
		turnID = res.Session.ActiveTurn
		request.ExpectedActiveTurn = &turnID
	}
	if turnID != "" {
		res, err := s.sessionRPC(ctx, row, b, agents.Request{Method: "turn", TurnID: turnID})
		if err != nil {
			return agentRPCFailure(err)
		}
		if res.Turn == nil || res.Turn.ID != turnID || len(res.Turn.MessageIDs) == 0 {
			return registry.ErrNotFound
		}
		messageID = res.Turn.MessageIDs[0]
	}
	if messageID != "" {
		in, err := s.agentIndex().MessageByID(ctx, row.ID, messageID)
		if err != nil {
			return err
		}
		if in.PrincipalID != p.ID || (agentDelegationFrom(ctx) == nil && in.CredentialID != p.CredentialID) || in.Delivery == "joined" {
			return auth.ErrForbidden
		}
	}
	if request.ClearQueue {
		return s.agentIndex().CheckClearQueue(ctx, row.ID)
	}
	return nil
}

func (s *Server) agentClose(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	row, err := s.agentRecord(r, p, auth.ActionManage)
	if err != nil {
		return err
	}
	var body struct {
		WhenDone bool `json:"when_done,omitempty"`
	}
	if err := decode(r, &body); err != nil {
		return err
	}
	ctx := r.Context()
	request := agents.Request{Method: "close", WhenDone: body.WhenDone}
	if row.State == "closed" {
		return s.changeAgent(w, r, p, row, registry.Binding{}, request)
	}
	var b registry.Binding
	var release func()
	if delegated := agentDelegationFrom(ctx); delegated != nil {
		p.CredentialID = delegated.credential
		b, release, err = s.AccessGuest(ctx, p, row.MachineID, delegated.check)
		p.CredentialID = ""
	} else {
		b, release, err = s.Access(ctx, p, row.MachineID)
	}
	if err != nil {
		return err
	}
	defer release()
	if !sameAgentBinding(row, b) {
		return registry.ErrGeneration
	}
	return s.changeAgent(w, r, p, row, b, request)
}

func (s *Server) agentRespond(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	row, err := s.agentRecord(r, p, auth.ActionManage)
	if err != nil {
		return err
	}
	var body struct {
		ProviderRequestID string          `json:"provider_request_id"`
		Response          json.RawMessage `json:"response"`
	}
	if err := decode(r, &body); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if !validAgentRequestID(body.ProviderRequestID) || len(body.Response) > 64<<10 ||
		json.Unmarshal(body.Response, &fields) != nil || fields == nil {
		return registry.ErrInvalid
	}
	b, err := s.runningAgentBinding(r.Context(), row)
	if err != nil {
		return err
	}
	return s.changeAgent(w, r, p, row, b, agents.Request{Method: "respond",
		ProviderRequestID: body.ProviderRequestID, ProviderResponse: body.Response})
}

type agentActionReceipt struct {
	Session   *agentsindex.Session `json:"session,omitempty"`
	ErrorCode string               `json:"error_code,omitempty"`
}

func (s *Server) changeAgent(w http.ResponseWriter, r *http.Request, p auth.Principal, row agentsindex.Record, b registry.Binding, request agents.Request) error {
	ctx := r.Context()
	mutation := envelope(r, p, request)
	if request.Method == "respond" {
		fingerprint, err := sealed.New(s.Config.StateDir).Fingerprint(mutation.Request)
		clear(mutation.Request)
		if err != nil {
			return err
		}
		mutation.Request = lifecycle.JSON(map[string]string{"fingerprint": fingerprint})
	}
	reservation := lifecycle.JSON(agentActionReceipt{})
	start := false
	raw, _, err := s.DB.Mutate(ctx, mutation, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		if delegated := agentDelegationFrom(ctx); delegated != nil {
			if err := delegated.admitMutation(ctx, tx); err != nil {
				return registry.MutationResult{}, err
			}
		}
		start = true
		return registry.MutationResult{Response: reservation}, nil
	})
	if err != nil {
		return err
	}
	if !start {
		var receipt agentActionReceipt
		if err := json.Unmarshal(raw, &receipt); err != nil {
			return err
		}
		if receipt.Session != nil {
			return write(w, http.StatusOK, receipt.Session)
		}
		if receipt.ErrorCode != "" {
			message := "The Guest rejected the original Agent Session change"
			if request.Method == "interrupt" {
				switch receipt.ErrorCode {
				case "FORBIDDEN":
					return auth.ErrForbidden
				case "AGENT_QUEUE_BUSY":
					return registry.ErrConflict
				default:
					return agentRPCFailure(&agents.RPCError{Code: receipt.ErrorCode, Message: message})
				}
			}
			return agentFailure(receipt.ErrorCode, message)
		}
		if request.Method == "close" {
			seen := row
			if row.State != "closed" {
				seen = s.refreshAgentStatus(ctx, row, b)
			}
			if seen.State == "closed" || request.WhenDone && seen.CloseWhenDone {
				return write(w, http.StatusOK, seen.Session)
			}
		}
		return fmt.Errorf("%w: check the original Session and turn before proceeding", rt.ErrUncertain)
	}
	if row.State == "closed" && request.Method == "close" {
		receipt := agentActionReceipt{Session: &row.Session}
		if err := s.DB.CompleteMutation(ctx, mutation, reservation, lifecycle.JSON(receipt)); err != nil {
			return err
		}
		return write(w, http.StatusOK, row.Session)
	}
	if request.Method == "interrupt" {
		if err := s.prepareAgentInterrupt(ctx, p, row, b, &request); err != nil {
			var code string
			switch {
			case errors.Is(err, auth.ErrForbidden):
				code = "FORBIDDEN"
			case errors.Is(err, registry.ErrNotFound), errors.Is(err, sql.ErrNoRows):
				code = "NOT_FOUND"
			case errors.Is(err, registry.ErrConflict):
				code = "AGENT_QUEUE_BUSY"
			default:
				return err
			}
			if save := s.DB.CompleteMutation(ctx, mutation, reservation, lifecycle.JSON(agentActionReceipt{ErrorCode: code})); save != nil {
				return save
			}
			return err
		}
	}
	_, err = s.sessionRPC(ctx, row, b, request)
	if err != nil {
		var rpc *agents.RPCError
		if errors.As(err, &rpc) && rpc.Code != "OUTCOME_UNKNOWN" {
			receipt := agentActionReceipt{ErrorCode: rpc.Code}
			if save := s.DB.CompleteMutation(ctx, mutation, reservation, lifecycle.JSON(receipt)); save != nil {
				return save
			}
			return agentRPCFailure(err)
		}
		return fmt.Errorf("%w: check the original Session and turn before proceeding", rt.ErrUncertain)
	}
	if request.ClearQueue {
		final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.agentIndex().CancelPending(final, row.ID); err != nil {
			return err
		}
	}
	row = s.refreshAgentStatus(ctx, row, b)
	receipt := agentActionReceipt{Session: &row.Session}
	if err := s.DB.CompleteMutation(ctx, mutation, reservation, lifecycle.JSON(receipt)); err != nil {
		return err
	}
	return write(w, http.StatusOK, row.Session)
}

// RunAgentSessions projects compact Guest observations and dispatches accepted
// inbox requests with their original authority. It never wakes for observation.
func (s *Server) RunAgentSessions(ctx context.Context) {
	var cursor string
	var lastPrune time.Time
	for ctx.Err() == nil {
		changed, release := s.DB.Watch("events")
		active := false
		control, err := s.DB.Control(ctx)
		if err == nil && !control.Maintenance {
			ids, err := s.agentIndex().ActiveMachines(ctx, cursor)
			if err == nil && len(ids) == 0 && cursor != "" {
				cursor = ""
				ids, err = s.agentIndex().ActiveMachines(ctx, "")
			}
			if err == nil {
				active = len(ids) > 0
				for _, id := range ids {
					if ctx.Err() != nil {
						break
					}
					s.reconcileAgentMachine(ctx, id)
				}
				if len(ids) == 0 {
					cursor = ""
				} else {
					cursor = ids[len(ids)-1]
				}
			}
			if time.Since(lastPrune) >= time.Hour && s.agentIndex().Prune(ctx) == nil {
				lastPrune = time.Now()
			}
		}
		wait := 30 * time.Second
		if active {
			wait = 2 * time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			release()
			return
		case <-s.agentSessionsWake:
			timer.Stop()
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
		release()
	}
}

func (s *Server) reconcileAgentMachine(parent context.Context, id string) {
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	rows, err := s.agentIndex().List(ctx, id)
	if err != nil {
		return
	}
	byID := make(map[string]agentsindex.Record, len(rows))
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		if row.State != "closed" && row.State != "failed" || row.SummaryPending {
			if b, err := s.runningAgentBinding(ctx, row); err == nil {
				row = s.refreshAgentStatus(ctx, row, b)
			}
		}
		byID[row.ID] = row
	}
	pending, err := s.agentIndex().Pending(ctx, id)
	if err != nil {
		return
	}
	for _, in := range pending {
		if ctx.Err() != nil {
			return
		}
		if row, found := byID[in.SessionID]; found {
			s.reconcileAgentMessage(ctx, row, in, true)
		}
	}
}
