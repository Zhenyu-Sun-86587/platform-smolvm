// Package platformapi serves the authenticated management plane.
package platformapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"sandbox-platform/internal/accounts"
	"sandbox-platform/internal/agentauth"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/buildinfo"
	"sandbox-platform/internal/gateway"
	"sandbox-platform/internal/guestfiles"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/machinespec"
	"sandbox-platform/internal/placement"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/servicehealth"
	"sandbox-platform/internal/snapshots"
	"sandbox-platform/internal/templates"
	"sandbox-platform/internal/volumes"
)

type Server struct {
	agentVault            *agentauth.Vault
	controlRuntimeCache   controlRuntimeCache
	automation            *automationRuntime
	hostBoundLocks        [32]sync.Mutex
	memoryOptionsMu       sync.Mutex // order worker delivery with settings commits and retries
	bridge                *localBridge
	AutomationDescription func(context.Context, string, string, int64, string, automation.SourceBundle)
	*lifecycle.Engine
	Snapshots         *snapshots.Catalog
	Auth              *auth.Service
	accounts          *accounts.Service
	Web               http.Handler
	publicRPC         http.Handler
	mux               *http.ServeMux
	loginSlots        chan struct{}
	tickets           sync.Map
	execStreams       sync.Map
	guestExecs        sync.Map
	nativeSSH         sync.Map // machine ID -> listening nativeSSHEndpoint
	templateRootBytes sync.Map // verified System image digest -> byte length
	leaseDeliveries   sync.Map
	previewWakes      sync.Map
	uploadSlots       chan struct{}
	serviceHealth     servicehealth.Tracker
	ingress           ingressRuntime
	privateTCPWake    chan struct{}
	vpnWake           chan struct{}
	rawIngressWake    chan struct{}
	agentSessionsWake chan struct{}
}

func signalWake(ch chan struct{}) {
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (s *Server) notifyPrivateTCP() { signalWake(s.privateTCPWake) }
func (s *Server) notifyRawIngress() {
	signalWake(s.rawIngressWake)
	s.DB.Notify("authorization")
}
func (s *Server) notifyVPN() {
	signalWake(s.vpnWake)
	signalWake(s.privateTCPWake)
	signalWake(s.rawIngressWake)
	s.DB.Notify("authorization", "events")
}
func (s *Server) notifyAgentSessions() { signalWake(s.agentSessionsWake) }

func New(e *lifecycle.Engine, catalog *snapshots.Catalog, web http.Handler) *Server {
	s := &Server{
		Engine:            e,
		Snapshots:         catalog,
		Auth:              auth.New(e.DB),
		Web:               web,
		mux:               http.NewServeMux(),
		loginSlots:        make(chan struct{}, 4),
		uploadSlots:       make(chan struct{}, 8),
		privateTCPWake:    make(chan struct{}, 1),
		vpnWake:           make(chan struct{}, 1),
		rawIngressWake:    make(chan struct{}, 1),
		agentSessionsWake: make(chan struct{}, 1),
	}
	s.publicRPC = s.grpcHandler()
	s.agentVault = agentauth.New(e.DB, e.Config.StateDir)
	s.PrepareForkCredentials = s.prepareForkCredentials
	s.accounts = s.NewAccountService()
	s.ReconcileWorkerLeases = s.recoverWorkerLeases
	s.ReleaseDesktopLeases = s.recoverDesktopLeases
	s.ReconcileSpecs = s.ReconcileMachineSpecs
	s.routes()
	return s
}
func (s *Server) withAuthWatch(ctx context.Context) context.Context {
	if s == nil || s.Engine == nil || s.DB == nil {
		return ctx
	}
	return gateway.WithAuthWatch(ctx, func() (<-chan struct{}, func()) {
		return s.DB.Watch("authorization")
	})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(s.withAuthWatch(r.Context()))
	host := requestHostname(r.Host)
	if r.TLS != nil && r.TLS.ServerName != "" && !strings.EqualFold(r.TLS.ServerName, host) {
		w.Header().Set("X-Sandbox-Forwarding", "not_started")
		http.Error(w, "TLS connection belongs to another host", http.StatusMisdirectedRequest)
		return
	}
	if (s.Config.Gateway.AppsDomain != "" && strings.HasSuffix(host, "."+s.Config.Gateway.AppsDomain)) || s.customHTTPSRequest(r, host) {
		s.serviceHTTP(w, r, host)
		return
	}
	if !strings.EqualFold(r.Host, s.ManagementHost()) {
		http.Error(w, "unknown host", http.StatusMisdirectedRequest)
		return
	}
	if s.publicRPC != nil && r.TLS != nil && r.ProtoMajor == 2 &&
		strings.HasPrefix(r.URL.Path, "/deepfork.platform.v1.PlatformService/") &&
		strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
		s.publicRPC.ServeHTTP(w, r)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/v1/") && r.URL.Path != "/v1" {
		s.Web.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	s.mux.ServeHTTP(w, r)
}

type handler func(http.ResponseWriter, *http.Request, auth.Principal) error

func (s *Server) route(path string, h handler) {
	s.registerRoute(path, h, false)
}

func (s *Server) routeMachineToken(path string, h handler) {
	s.registerRoute(path, h, true)
}

type csrfTokenKey struct{}

func (s *Server) registerRoute(path string, h handler, machineTokenAllowed bool) {
	s.mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		p, secret, err := s.authenticate(r)
		if err == nil && p.OrganizationKey && !organizationKeyRoute(r) {
			err = auth.ErrForbidden
		}
		if err == nil && p.Scope.Access == auth.AccessMachine && !machineTokenAllowed {
			err = auth.ErrForbidden
		}
		if err == nil && r.PathValue("machine") != "" && p.Scope.IncludesMachine(r.PathValue("machine")) && p.MachineAccess != nil {
			err = p.MachineAccess(r.PathValue("machine"))
		}
		if err == nil && secret != "" && r.Method != "GET" && r.Method != "HEAD" {
			if r.Header.Get("Origin") != s.Config.API.PublicOrigin || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(csrf(secret))) != 1 {
				err = auth.ErrForbidden
			}
		}
		if err == nil {
			if secret != "" {
				r = r.WithContext(context.WithValue(r.Context(), csrfTokenKey{}, csrf(secret)))
			}
			err = h(w, r, p)
		}
		if err != nil {
			fail(w, r, err)
		}
	})
}
func csrf(secret string) string {
	h := sha256.Sum256([]byte("csrf:" + secret))
	return base64.RawURLEncoding.EncodeToString(h[:])
}
func (s *Server) sessionCookie() *http.Cookie {
	c := &http.Cookie{Name: "__Host-sandbox-session", Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode}
	origin, err := url.Parse(s.Config.API.PublicOrigin)
	if err == nil && origin.Scheme == "http" && net.ParseIP(origin.Hostname()).IsLoopback() {
		c.Name = gateway.LoopbackSessionCookie
		c.Secure = false
		c.Path = "/v1"
	}
	return c
}
func (s *Server) authenticate(r *http.Request) (auth.Principal, string, error) {
	if v := r.Header.Get("Authorization"); v != "" {
		v, ok := strings.CutPrefix(v, "Bearer ")
		if !ok {
			return auth.Principal{}, "", auth.ErrUnauthenticated
		}
		p, err := s.Auth.Authenticate(r.Context(), v)
		if err == nil {
			p, err = s.currentOrganization(r, p)
		}
		return p, "", err
	}
	c, err := r.Cookie(s.sessionCookie().Name)
	if err != nil {
		return auth.Principal{}, "", auth.ErrUnauthenticated
	}
	p, err := s.Auth.AuthenticateSession(r.Context(), c.Value)
	if err == nil {
		p, err = s.currentOrganization(r, p)
	}
	return p, c.Value, err
}

func write(w http.ResponseWriter, status int, v any) error {
	raw, e := json.Marshal(v)
	if e != nil {
		return e
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, e = w.Write(raw)
	return e
}
func fail(w http.ResponseWriter, r *http.Request, err error) {
	code, status := "INTERNAL", 500
	var capability *rt.CapabilityError
	var upstream *rt.Error
	var rejected *placement.Rejections
	var quota *registry.OrganizationMachineQuotaError
	switch {
	case errors.As(err, &capability):
		code, status = "CAPABILITY_UNKNOWN", 409
		if capability.Status.Status == "unsupported" {
			code = "CAPABILITY_UNSUPPORTED"
		}
	case errors.Is(err, rt.ErrUncertain):
		code, status = "OUTCOME_UNKNOWN", 409
	case errors.As(err, &quota):
		code, status = "ORGANIZATION_MACHINE_LIMIT", http.StatusTooManyRequests
	case errors.Is(err, rt.ErrResourcePressure):
		code, status = "RESOURCE_PRESSURE", http.StatusTooManyRequests
	case errors.Is(err, placement.ErrNoCandidate):
		code, status = "NO_ELIGIBLE_WORKER", 409
		if errors.As(err, &rejected) && rejected.Throttled() {
			code, status = "RESOURCE_PRESSURE", http.StatusTooManyRequests
		}
	case errors.Is(err, registry.ErrWorkerMaintenance):
		code, status = "WORKER_MAINTENANCE", 409
	case errors.Is(err, auth.ErrUnauthenticated), errors.Is(err, registry.ErrUnauthorized):
		code, status = "UNAUTHENTICATED", 401
	case errors.Is(err, auth.ErrForbidden):
		code, status = "PERMISSION_DENIED", 403
	case errors.Is(err, auth.ErrGuestQuota), errors.Is(err, errEnrollmentBusy), errors.Is(err, errPairRateLimit):
		code, status = "RESOURCE_LIMIT", http.StatusTooManyRequests
	case errors.As(err, &upstream) && upstream.Code == "UPSTREAM_UNAVAILABLE" && upstream.Status == http.StatusBadGateway:
		code, status = upstream.Code, upstream.Status
	case errors.As(err, &upstream) && upstream.Code == "RESOURCE_LIMIT" &&
		(upstream.Status == http.StatusRequestEntityTooLarge || upstream.Status == http.StatusTooManyRequests):
		code, status = upstream.Code, upstream.Status
	case errors.Is(err, registry.ErrNotFound), errors.Is(err, rt.ErrNotFound), errors.Is(err, sql.ErrNoRows):
		code, status = "NOT_FOUND", 404
	case errors.Is(err, registry.ErrInvalid), errors.Is(err, rt.ErrInvalid):
		code, status = "INVALID_ARGUMENT", 400
	case errors.Is(err, registry.ErrControlEpoch):
		code, status = "CONTROL_EPOCH_CHANGED", 409
	case errors.Is(err, registry.ErrIdempotency):
		code, status = "IDEMPOTENCY_CONFLICT", 409
	case errors.Is(err, registry.ErrRevision):
		code, status = "REVISION_CONFLICT", 409
	case errors.Is(err, registry.ErrGeneration):
		code, status = "GENERATION_CONFLICT", 409
	case errors.Is(err, registry.ErrPowerState):
		code, status = "STATE_CONFLICT", 409
	case errors.Is(err, registry.ErrOperationActive), errors.Is(err, registry.ErrOperationState):
		code, status = "OPERATION_IN_PROGRESS", 409
	case errors.Is(err, registry.ErrConflict):
		code, status = "CONFLICT", 409
	case errors.Is(err, registry.ErrMaintenance):
		code, status = "MAINTENANCE", 503
	case errors.Is(err, registry.ErrCursorExpired):
		code, status = "EVENT_CURSOR_EXPIRED", 410
	case errors.Is(err, rt.ErrUnavailable):
		code, status = "RUNTIME_UNAVAILABLE", 503
	case errors.Is(err, rt.ErrUnsupported):
		code, status = "NOT_SUPPORTED", 409
	default:
		var x *lifecycle.Failure
		if errors.As(err, &x) {
			code = x.Code
			status = 409
			if code == lifecycle.GuestToolsSyncPending {
				status = http.StatusServiceUnavailable
				w.Header().Set("Retry-After", "5")
			}
		}
	}
	msg := err.Error()
	if status == 500 {
		slog.Error("management request failed", "method", r.Method, "error", err)
		msg = "internal error"
	}
	id, _ := registry.NewID("req_")
	detail := map[string]any{"request_id": id, "code": code, "message": msg, "effect": "none", "retry": "after_precondition"}
	if fileCode := guestfiles.PathFailureCode(err); fileCode != "" {
		detail["file_code"] = fileCode
	}
	if errors.As(err, &rejected) {
		detail["candidates"] = rejected.Candidates
	}
	if quota != nil {
		detail["used"], detail["limit"], detail["requested"] = quota.Used, quota.Limit, quota.Requested
	}
	if code == "RESOURCE_PRESSURE" {
		w.Header().Set("Retry-After", "1")
		detail["retry"] = "same_key"
	}
	if capability != nil {
		detail["capability"] = capability.Capability
		detail["reason_code"] = capability.Status.ReasonCode
	}
	if status == 500 {
		detail["effect"] = "unknown"
		detail["retry"] = "client_decision"
	}
	if code == "OUTCOME_UNKNOWN" {
		detail["effect"] = "unknown"
		detail["retry"] = "verify_original_intent"
	}
	var access *servicehealth.Diagnostic
	if errors.As(err, &access) {
		detail["stage"] = access.Observation.Stage
		detail["scope"] = access.Observation.Scope
		detail["reason_code"] = access.Observation.ReasonCode
	}
	var active *registry.ActiveOperationError
	if errors.As(err, &active) {
		detail["operation_id"] = active.OperationID
		detail["retry"] = "poll_operation"
	}
	var retrieval *restoreRetrieval
	if errors.As(err, &retrieval) {
		detail["snapshot_id"] = retrieval.SnapshotID
		detail["operation_id"] = retrieval.OperationID
		detail["retry"] = retrieval.Retry
	}
	_ = write(w, status, map[string]any{"error": detail})
}
func decode(r *http.Request, v any) error {
	b, e := io.ReadAll(io.LimitReader(r.Body, 1<<20+1))
	if e != nil {
		return e
	}
	if len(b) > 1<<20 {
		return registry.ErrInvalid
	}
	if len(b) == 0 {
		b = []byte("{}")
	}
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.DisallowUnknownFields()
	if e = d.Decode(v); e != nil {
		return fmt.Errorf("%w: %s", registry.ErrInvalid, e)
	}
	if e = d.Decode(new(any)); e != io.EOF {
		return registry.ErrInvalid
	}
	return nil
}
func revision(r *http.Request) (int64, error) {
	v := r.Header.Get("If-Match")
	if len(v) < 3 || v[0] != '"' || v[len(v)-1] != '"' {
		return 0, fmt.Errorf("%w: expected If-Match with quoted revision", registry.ErrInvalid)
	}
	n, e := strconv.ParseInt(v[1:len(v)-1], 10, 64)
	if e != nil || n < 1 {
		return 0, registry.ErrInvalid
	}
	return n, nil
}
func envelope(r *http.Request, p auth.Principal, v any) registry.MutationRequest {
	return registry.MutationRequest{OrganizationID: p.OrganizationID, PrincipalID: p.ID, CredentialID: p.CredentialID, Epoch: r.Header.Get("If-Control-Epoch"), Key: r.Header.Get("Idempotency-Key"), Scope: r.Method + " " + r.URL.EscapedPath(), Request: lifecycle.JSON(v)}
}
func (s *Server) accept(w http.ResponseWriter, r *http.Request, p auth.Principal, v any, req registry.AcceptRequest) error {
	env := envelope(r, p, v)
	req.PrincipalID = p.ID
	if req.OrganizationID == "" {
		req.OrganizationID = p.OrganizationID
	}
	req.OrganizationKey = p.OrganizationKey
	req.CredentialID = p.CredentialID
	if p.MachineAccess != nil {
		if p.OrganizationID == "" {
			return auth.ErrForbidden
		}
		req.CheckOrganizationMachine = func(ctx context.Context, tx *sql.Tx, machineID string) error {
			return memberCanSeeOrgMachine(ctx, tx, p, machineID)
		}
	}
	req.Epoch = env.Epoch
	req.Key = env.Key
	req.Scope = env.Scope
	req.IdempotencyOrganizationID = env.OrganizationID
	req.Request = env.Request
	withOrganizationBackupDefaults(&req)
	if req.AdmitRuntime == nil {
		req.AdmitRuntime = s.AdmitRuntime
	}
	req.AdmitNative = s.AdmitNativePower
	if rt.IsNativeFork(req.Kind) || req.Kind == "fork" {
		req.AdmitNative = func(b registry.Binding, kind string) error {
			return s.AdmitNativeForkMemory(b, kind, req.MemoryForkBackend)
		}
	}
	if req.Kind == "delete" {
		req.AdmitNative = s.AdmitNativeDelete
	}
	if req.MachineID != "" {
		rev, err := revision(r)
		if err != nil {
			return err
		}
		req.ExpectedRevision = rev
	}
	if req.Visibility == registry.MachineShared {
		accepted := req.OnAccepted
		req.OnAccepted = func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
			if accepted != nil {
				if err := accepted(ctx, tx, op); err != nil {
					return err
				}
			}
			if len(op.Children) == 0 {
				return s.Auth.EnsureSharedCredentialsTx(ctx, tx, op.MachineID)
			}
			for _, child := range op.Children {
				if err := s.Auth.EnsureSharedCredentialsTx(ctx, tx, child.MachineID); err != nil {
					return err
				}
			}
			return nil
		}
	}
	op, _, err := s.DB.Accept(r.Context(), req)
	var busy *registry.ActiveOperationError
	if req.Kind == "task_start" && errors.As(err, &busy) {
		active, readErr := s.DB.GetOperation(r.Context(), busy.OperationID)
		if readErr != nil {
			return readErr
		}
		if active.Kind == "idle_pause" || active.Kind == "sync_keys" {
			var release func()
			var wakeErr error
			if guest := agentDelegationFrom(r.Context()); guest != nil {
				caller := p
				caller.CredentialID = guest.credential
				_, release, wakeErr = s.AccessGuest(r.Context(), caller, req.MachineID, guest.check)
			} else {
				_, release, wakeErr = s.Access(r.Context(), p, req.MachineID)
			}
			if wakeErr != nil {
				return wakeErr
			}
			defer release()
			op, _, err = s.DB.Accept(r.Context(), req)
		}
	}
	if err != nil {
		return err
	}
	w.Header().Set("Location", "/v1/operations/"+op.ID)
	return write(w, 202, op)
}
func mutationEnvelope(r *http.Request, p auth.Principal, v any) (registry.MutationRequest, error) {
	env := envelope(r, p, v)
	if r.Header.Get("If-Match") != "" {
		rev, err := revision(r)
		if err != nil {
			return env, err
		}
		env.ExpectedRevision = rev
	}
	return env, nil
}

func (s *Server) applyMutation(r *http.Request, p auth.Principal, v any, fn func(context.Context, *sql.Tx) (registry.MutationResult, error)) (json.RawMessage, error) {
	env, err := mutationEnvelope(r, p, v)
	if err != nil {
		return nil, err
	}
	raw, _, err := s.DB.Mutate(r.Context(), env, fn)
	return raw, err
}

func (s *Server) mutate(w http.ResponseWriter, r *http.Request, p auth.Principal, v any, fn func(context.Context, *sql.Tx) (registry.MutationResult, error)) error {
	raw, err := s.applyMutation(r, p, v, fn)
	if err != nil {
		return err
	}
	return write(w, 200, raw)
}

func paginate[T any](r *http.Request, items []T, id func(T) string) ([]T, string, error) {
	q := r.URL.Query()
	limit := 100
	var e error
	if q.Has("limit") {
		limit, e = strconv.Atoi(q.Get("limit"))
		if e != nil || limit < 1 || limit > 500 {
			return nil, "", registry.ErrInvalid
		}
	}
	pos := 0
	if cursor := q.Get("cursor"); cursor != "" {
		for pos < len(items) && id(items[pos]) != cursor {
			pos++
		}
		if pos == len(items) {
			return nil, "", registry.ErrInvalid
		}
		pos++
	}
	end := min(len(items), pos+limit)
	next := ""
	if end < len(items) {
		next = id(items[end-1])
	}
	if items == nil {
		items = []T{}
	}
	return items[pos:end], next, nil
}

func list[T any](w http.ResponseWriter, r *http.Request, items []T, id func(T) string) error {
	page, next, err := paginate(r, items, id)
	if err != nil {
		return err
	}
	return write(w, 200, map[string]any{"items": page, "next_cursor": next})
}
func (s *Server) routes() {
	s.organizationRoutes()
	s.organizationKeyRoutes()
	s.organizationTeamRoutes()
	s.machineSharingRoutes()
	s.deviceAuthorizationRoutes()
	s.personalAccountRoutes()
	s.guestSelfDeleteReceiptRoutes()
	s.localBridgeRoutes()
	s.RegisterAccountRoutes(s.accounts)
	s.organizationGitHubRoutes()
	composioService := s.NewComposioService()
	s.RegisterComposioRoutes(composioService)
	s.agentAuthRoutes()
	composioTools := s.NewComposioToolService(composioService)
	s.RegisterComposioToolRoutes(composioTools)
	s.RegisterAutomationRoutes(composioService, composioTools)
	s.RegisterAutomationDescriptionRoutes()
	s.environmentRoutes()
	s.workerRoutes()
	s.backupRoutes()
	s.machineBackupRoutes()
	s.bucketStorageRoutes()
	s.mux.HandleFunc("POST /v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && origin != s.Config.API.PublicOrigin {
			fail(w, r, auth.ErrForbidden)
			return
		}
		select {
		case s.loginSlots <- struct{}{}:
			defer func() { <-s.loginSlots }()
		default:
			http.Error(w, "login busy", 429)
			return
		}
		var v struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := decode(r, &v); err != nil {
			fail(w, r, err)
			return
		}
		p, err := s.Auth.Login(r.Context(), v.Username, v.Password)
		if err != nil {
			fail(w, r, err)
			return
		}
		secret, err := s.Auth.Session(r.Context(), p)
		if err != nil {
			fail(w, r, err)
			return
		}
		c := s.sessionCookie()
		c.Value, c.MaxAge = secret, 43200
		http.SetCookie(w, c)
		_ = write(w, 200, map[string]any{"principal": p, "csrf_token": csrf(secret)})
	})
	s.route("POST /v1/auth/logout", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		err := s.DB.Write(r.Context(), func(tx *sql.Tx) error { return s.Auth.RevokeTx(r.Context(), tx, p, p.CredentialID, "web_session", 0) })
		if err != nil {
			return err
		}
		c := s.sessionCookie()
		c.MaxAge = -1
		http.SetCookie(w, c)
		return write(w, 200, map[string]bool{"logged_out": true})
	})
	s.routeMachineToken("GET /v1/control", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		c, err := s.DB.Control(r.Context())
		if err != nil {
			return err
		}
		if p.Scope.Access == auth.AccessMachine || p.OrganizationKey {
			return write(w, http.StatusOK, map[string]any{"control_epoch": c.ControlEpoch, "principal": p})
		}
		defaults, err := s.settings(r.Context())
		if err != nil {
			return err
		}
		status, err := s.runtimeStatus(r.Context())
		if err != nil {
			return err
		}
		v := map[string]any{"control_epoch": c.ControlEpoch, "installation_id": c.InstallationID, "build": buildinfo.Version, "runtime_version": status.Health.Version, "runtime_ready": status.Ready, "maintenance": c.Maintenance, "capabilities": status.Capabilities, "principal": p}
		v["default_boot_mode"] = defaults.BootMode
		if token, _ := r.Context().Value(csrfTokenKey{}).(string); token != "" {
			v["csrf_token"] = token
		}
		return write(w, 200, v)
	})
	s.route("GET /v1/runtime-profiles", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize("read", ""); err != nil {
			return err
		}
		profiles, err := s.DB.ListRuntimeProfiles(r.Context())
		if err != nil {
			return err
		}
		page, next, err := paginate(r, profiles, func(profile registry.RuntimeProfile) string { return profile.RuntimeInstanceID })
		if err != nil {
			return err
		}
		status, err := s.runtimeStatus(r.Context())
		if err != nil {
			return err
		}
		sem := make(chan struct{}, 8)
		var wg sync.WaitGroup
		for i := range page {
			profile := page[i]
			route := rt.BundleRoute{WorkerID: profile.WorkerID, LocalInstanceID: profile.LocalInstanceID,
				InstanceID: profile.RuntimeInstanceID, BundleID: profile.RuntimeBundleID}
			observed := status.Profiles[route]
			maps.Copy(profile.Capabilities, observed)
			if observed != nil && route.Owner() != rt.LocalWorkerID {
				select {
				case sem <- struct{}{}:
				case <-r.Context().Done():
					wg.Wait()
					return r.Context().Err()
				}
				wg.Add(1)
				go func(prof registry.RuntimeProfile, rRoute rt.BundleRoute, obs map[string]rt.Capability) {
					defer wg.Done()
					defer func() { <-sem }()
					probeCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
					defer cancel()
					// Worker samples list supported names. Preserve the exact launch
					// contract versions and profiles exposed by the remote adapter.
					if launch, err := s.SystemLaunchCapabilities(probeCtx, rRoute); err == nil {
						for name, c := range map[string]rt.Capability{rt.SystemBootCapability: launch.Boot,
							rt.LiveComputeGrowthCapability: launch.Growth, rt.KernelCowLaunchCapability: launch.KernelCow} {
							if c.Status != "unknown" || !obs[name].Supported {
								prof.Capabilities[name] = c
							}
						}
					}
				}(profile, route, observed)
			}
		}
		wg.Wait()
		return write(w, 200, map[string]any{"items": page, "next_cursor": next})
	})
	s.route("GET /v1/tokens", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		tokens, err := s.Auth.ListTokens(r.Context(), p)
		if err != nil {
			return err
		}
		return list(w, r, tokens, func(t auth.Token) string { return t.ID })
	})
	s.route("POST /v1/tokens", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize(auth.ActionTokens, ""); err != nil {
			return err
		}
		var v struct {
			Label     string     `json:"label"`
			Scope     auth.Scope `json:"scope"`
			ExpiresAt *time.Time `json:"expires_at"`
		}
		if err := decode(r, &v); err != nil {
			return err
		}
		type issueReceipt struct {
			auth.Token
			Secret string `json:"token,omitempty"`
		}
		raw, err := s.applyMutation(r, p, v, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			t, secret, err := s.Auth.IssueTokenTx(ctx, tx, p, v.Label, v.Scope, v.ExpiresAt)
			return registry.MutationResult{
				Response:      lifecycle.JSON(issueReceipt{Token: t, Secret: secret}),
				RetryResponse: lifecycle.JSON(t),
			}, err
		})
		if err != nil {
			return err
		}
		var receipt issueReceipt
		if err := json.Unmarshal(raw, &receipt); err != nil {
			return err
		}
		if receipt.Revision == 0 {
			receipt.Revision = 1
		}
		return write(w, http.StatusOK, receipt)
	})
	s.route("DELETE /v1/tokens/{token}", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize(auth.ActionTokens, ""); err != nil {
			return err
		}
		return s.revokeCredential(w, r, p, r.PathValue("token"), "api_token", "token_id")
	})
	s.clientCertRoutes()
	s.settingsRoutes()
	s.previewRoutes()
	s.leaseRoutes()
	s.desktopRoutes()
	s.computerRoutes()
	s.serviceRoutes()
	s.organizationDefaultRoutes()
	s.machineIngressRoutes()
	s.registerMachineNetworkPolicyRoutes()
	s.snapshotRoutes()
	s.volumeRoutes()
	s.fullStateRoutes()
	s.artifactRoutes()
	s.taskRoutes()
	s.agentSessionsRoutes()
	s.execRoutes()
	s.fileRoutes()
	s.fileV2Routes()
	s.machineHandoffRoutes()
	s.egressAllowlistRoutes()
	s.machineRoutes()
	s.registerMachineSpecRoutes()
	s.registerMachineSpecYAMLRoutes()
	s.networkRoutes()
	s.guestGrantRoutes()
	s.machineGuestAccessRoutes()
	s.operationsRoutes()
	s.migrationRoutes()
	s.eventRoutes()
}
func (s *Server) machineRoutes() {
	s.routeMachineToken("GET /v1/machines", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		q := r.URL.Query()
		if q.Get("view") == "identity" {
			if q.Get("ref") == "" || q.Has("label") {
				return registry.ErrInvalid
			}
			items, err := s.DB.MachineIdentitiesForRef(r.Context(), q.Get("ref"))
			if err != nil {
				return err
			}
			visible := make([]registry.MachineIdentity, 0, len(items))
			for _, m := range items {
				if p.Allows("read", m.ID) {
					visible = append(visible, m)
				}
			}
			return list(w, r, visible, func(m registry.MachineIdentity) string { return m.ID })
		}
		selectors, err := machinespec.ParseLabelSelectors(q["label"])
		if err != nil {
			return machineSpecError(err)
		}
		metadata, err := s.DB.MachineSpecListMetadata(r.Context())
		if err != nil {
			return err
		}
		viewer := p.ID
		if p.OrganizationKey {
			viewer = ""
		}
		ms, err := s.DB.ListOrganizationMachines(r.Context(), p.OrganizationID, viewer)
		scope := p
		scope.MachineAccess = nil
		if err != nil {
			return err
		}
		matched := make([]registry.Machine, 0, len(ms))
		for _, m := range ms {
			if scope.Allows("read", m.ID) && machinespec.MatchLabels(metadata[m.ID].Labels, selectors) {
				matched = append(matched, m)
			}
		}
		page, next, err := paginate(r, matched, func(m registry.Machine) string { return m.ID })
		if err != nil {
			return err
		}
		visible := make([]machineView, 0, len(page))
		for _, m := range page {
			v, err := s.viewMachine(r.Context(), m, false)
			if err != nil {
				return err
			}
			v.projectManagedSSHPrincipal(p)
			v.Labels, v.DeleteAt = metadata[m.ID].Labels, metadata[m.ID].DeleteAt
			visible = append(visible, v)
		}
		return write(w, 200, map[string]any{"items": visible, "next_cursor": next})
	})
	s.waitRoutes("machines", "machine", "ready", s.machineSnapshot)
	s.route("GET /v1/machines/suggest-name", s.suggestMachineName)
	s.route("GET /v1/machines/{machine}/console", s.machineConsole)
	s.route("POST /v1/machines", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize("manage", ""); err != nil {
			return err
		}
		var input machineSpecCreateRequest
		if err := decode(r, &input); err != nil {
			return err
		}
		if input.FromSnapshot != "" || input.TemplateID == "" && len(input.ProductSpec) == 0 {
			return s.createFromOrganizationSnapshot(w, r, p, input)
		}
		product, err := s.resolveMachineSpecCreate(p, &input)
		if err != nil {
			return err
		}
		v := input.Create
		if v.TemplateID == "" {
			return s.createFromOrganizationSnapshot(w, r, p, input)
		}
		if v.Name == "" || input.TeamID != "" {
			return registry.ErrInvalid
		}
		if v.Network != nil && (v.Network.CIDR != "" || v.Network.RouteDomainID != "") {
			return registry.ErrInvalid
		}
		tpl, err := s.DB.GetTemplate(r.Context(), v.TemplateID)
		if err != nil {
			return err
		}
		boot, err := templates.ReadSpec(tpl)
		if err != nil {
			return err
		}
		if v.LifecyclePolicy != nil && v.IdlePolicy != nil {
			return registry.ErrInvalid
		}
		if v.BootMode != "" && v.BootMode != boot.BootMode {
			return fmt.Errorf("%w: boot mode differs from the selected template", registry.ErrInvalid)
		}
		useDefaultBoot := v.BootMode == "" && !boot.BootModeExplicit
		req := registry.AcceptRequest{Kind: "create", Name: v.Name, TemplateID: v.TemplateID, Heavy: true, RuntimeInstanceID: v.RuntimeInstanceID,
			OwnerPrincipalID: input.OwnerPrincipalID, Visibility: input.Visibility}
		assigned := input.OwnerPrincipalID != "" && input.OwnerPrincipalID != p.ID
		if assigned && p.AuthorizeOrganizationAdmin() != nil {
			return auth.ErrForbidden
		}
		if (assigned || req.Visibility == registry.MachineShared) && product != nil && (len(product.Connections) != 0 || len(product.Agents) != 0) {
			return fmt.Errorf("%w: personal connections and Agent accounts require a private machine you own", registry.ErrInvalid)
		}
		requestedRuntime := v.RuntimeInstanceID
		var volumeRoute rt.VolumeRoute
		if len(v.VolumeAttachments) != 0 {
			if boot.BootMode != rt.BootSystem {
				return fmt.Errorf("%w: data volumes require a System template", registry.ErrInvalid)
			}
			if err := volumes.NormalizeCreateAttachments(v.VolumeAttachments); err != nil {
				return err
			}
			var worker string
			volumeRoute, worker, err = volumes.CreateRoute(r.Context(), s.DB.ReadDB(), p.ID, v.VolumeAttachments)
			if err != nil {
				return err
			}
			if requestedRuntime != "" && requestedRuntime != volumeRoute.RuntimeInstanceID ||
				v.Placement != nil && v.Placement.WorkerID != "" && v.Placement.WorkerID != worker {
				return fmt.Errorf("%w: the supplied placement is different from the selected volumes' Worker", registry.ErrConflict)
			}
			v.RuntimeInstanceID = volumeRoute.RuntimeInstanceID
			req.UseCreateRuntime = true
		}
		if boot.BootMode == rt.BootSystem {
			req.UseRuntimeDefaultNetwork = true
			if product == nil && v.Resources.CPUs == 0 && v.Resources.Memory == 0 {
				req.WarmSize = registry.WarmSizeIfUnconfigured
			}
			if err = s.prepareSystemCreate(r.Context(), &v, &req, tpl, boot); err != nil {
				return err
			}
			v.BootMode = rt.BootSystem
			if err := v.ValidateSystemCreate(); err != nil {
				return err
			}
			if req.UseCreateRuntime {
				req.ClaimWarm = nil
				if req.Placement != nil {
					req.Placement.RuntimeInstanceID = requestedRuntime
				}
				prior := req.OnAccepted
				req.OnAccepted = func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
					if prior != nil {
						if err := prior(ctx, tx, op); err != nil {
							return err
						}
					}
					return volumes.ClaimForCreate(ctx, s.DB, tx, op, v.VolumeAttachments)
				}
			}
			req.DesiredPower = "stopped"
			if v.Start {
				req.DesiredPower = "running"
			}
		} else {
			if v.Isolated != nil && *v.Isolated {
				return fmt.Errorf("%w: isolation requires a managed System template", registry.ErrInvalid)
			}
			if v.MemoryForkProfile != "" {
				return fmt.Errorf("%w: memory_fork_profile requires a System template", registry.ErrInvalid)
			}
			if v.Placement != nil || s.remoteRuntime(v.RuntimeInstanceID) {
				return rt.ErrUnsupported
			}
			if v.LiveComputeGrowth {
				return fmt.Errorf("%w: live compute growth requires a System template", registry.ErrInvalid)
			}
			if v.Network != nil {
				return registry.ErrInvalid
			}
			v.BootMode = ""
			if v.Resources.Storage == 0 {
				v.Resources.Storage = 2
			}
			if v.Resources.Overlay == 0 {
				v.Resources.Overlay = 2
			}
		}
		var implicitBoot rt.BootMode
		if useDefaultBoot {
			defaults, err := s.settings(r.Context())
			if err != nil {
				return err
			}
			implicitBoot = defaults.BootMode
		}
		req.ResolveCreateDefaults = s.createMachineSpecDefaults(p, v, boot, implicitBoot, tpl.GuestRelease != "", product)
		if req.UseCreateRuntime {
			v.RuntimeInstanceID = requestedRuntime
		}
		if v.IdlePolicy != nil {
			if v.IdlePolicy.Enabled && v.IdlePolicy.Timeout < 1 {
				return registry.ErrInvalid
			}
			req.IdlePolicy = lifecycle.JSON(v.IdlePolicy)
		}
		raw, err := completeMachineSpecCreate(v, product, boot.BootMode, tpl.GuestRelease)
		if err != nil {
			return err
		}
		if product != nil && (len(product.Connections) != 0 || len(product.Agents) != 0) {
			previous := req.OnAccepted
			req.OnAccepted = func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
				if previous != nil {
					if err := previous(ctx, tx, op); err != nil {
						return err
					}
				}
				return s.bindMachineSpecAccounts(ctx, tx, p, op.MachineID, product)
			}
		}
		if (input.GuestAccess == nil || *input.GuestAccess) && !assigned {
			previous := req.OnAccepted
			req.OnAccepted = func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
				if previous != nil {
					if err := previous(ctx, tx, op); err != nil {
						return err
					}
				}
				return s.enableCreatedMachineGuestAccess(ctx, tx, p, op, input.GuestAccess == nil)
			}
		}
		if raw != nil || input.GuestAccess != nil {
			return s.accept(w, r, p, machineSpecCreateRequest{Create: v, ProductSpec: raw, GuestAccess: input.GuestAccess, OwnerPrincipalID: input.OwnerPrincipalID, Visibility: input.Visibility}, req)
		}
		return s.accept(w, r, p, v, req)
	})
	for _, kind := range []string{"start", "stop", "reboot", "resume", "wake", "pause", "delete", "fork"} {
		path := "POST /v1/machines/{machine}/" + kind
		if kind == "delete" {
			path = "DELETE /v1/machines/{machine}"
		}
		if kind == "fork" {
			path = "POST /v1/machines/{machine}/forks"
		}
		s.route(path, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
			id := r.PathValue("machine")
			if err := p.Authorize("manage", id); err != nil {
				return err
			}
			req := registry.AcceptRequest{Kind: kind, MachineID: id, Heavy: kind != "delete" && kind != "stop"}
			if kind == "fork" {
				if p.Scope.MachineID != "" {
					return auth.ErrForbidden
				}
				var v struct {
					LifecyclePolicy    json.RawMessage          `json:"lifecycle_policy,omitempty"`
					ChildName          string                   `json:"child_name"`
					DeleteAfter        *machinespec.DeleteAfter `json:"delete_after,omitempty"`
					Labels             map[string]string        `json:"labels,omitempty"`
					ExpectedGeneration int64                    `json:"expected_generation"`
					RequireIndependent bool                     `json:"require_independent,omitempty"`
					MemoryForkBackend  string                   `json:"memory_fork_backend,omitempty"`
					Isolated           *bool                    `json:"isolated,omitempty"`
					ManagedAutomations *bool                    `json:"managed_automations,omitempty"`
					Visibility         string                   `json:"visibility,omitempty"`
				}
				if err := decode(r, &v); err != nil {
					return err
				}
				if !rt.ValidMemoryForkBackend(v.MemoryForkBackend) || (v.MemoryForkBackend != "" && !v.RequireIndependent) {
					return registry.ErrInvalid
				}
				if v.DeleteAfter != nil {
					if _, err := v.DeleteAfter.Deadline(time.Now()); err != nil {
						return machineSpecError(err)
					}
				}
				req.Name, req.Visibility = v.ChildName, v.Visibility
				req.ExpectedGeneration = v.ExpectedGeneration
				if v.RequireIndependent {
					if v.ExpectedGeneration < 1 || !validChildName(v.ChildName) {
						return registry.ErrInvalid
					}
					req.Kind = rt.IndependentFork
					req.MemoryForkBackend = v.MemoryForkBackend
					req.ForkChildren = []string{v.ChildName}
				}
				return s.accept(w, r, p, v, req)
			}
			var v lifecycle.Action
			if err := decode(r, &v); err != nil {
				return err
			}
			if kind == "reboot" && (v.ExpectedGeneration < 1 || v.AllowActive || v.CancelTasks) {
				return registry.ErrInvalid
			}
			if v.ExpectedPowerState != "" {
				allowed := kind == "start" && (v.ExpectedPowerState == registry.PowerStopped || v.ExpectedPowerState == registry.PowerHibernated) ||
					kind == rt.Wake && v.ExpectedPowerState == registry.PowerStandby
				if !allowed || v.ExpectedGeneration < 1 {
					return registry.ErrInvalid
				}
			}
			req.ExpectedGeneration, req.ExpectedPowerState = v.ExpectedGeneration, v.ExpectedPowerState
			return s.accept(w, r, p, v, req)
		})
	}
	s.route("GET /v1/templates", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize("read", ""); err != nil {
			return err
		}
		ts, err := s.DB.ListTemplates(r.Context())
		if err != nil {
			return err
		}
		for i, tpl := range ts {
			if tpl.RootDiskBytes != 0 {
				continue
			}
			if boot, err := templates.ReadSpec(tpl); err == nil && boot.BootMode == rt.BootSystem {
				ts[i].RootDiskBytes, err = s.templateDiskBytes(r.Context(), nil, tpl.ImageDigest, boot.RootGenerationID)
				if err != nil {
					return err
				}
			}
		}
		return list(w, r, ts, func(t registry.Template) string { return t.ID })
	})
	s.route("DELETE /v1/templates/{template}", s.archiveTemplate)
	s.registerWarmPoolRoutes()
	s.waitRoutes("operations", "op", "terminal", func(r *http.Request, p auth.Principal, until string, after int64) (any, bool, error) {
		op, err := s.DB.GetOperation(r.Context(), r.PathValue("op"))
		if err == nil {
			err = s.authorizeOperation(r.Context(), p, op, auth.ActionRead)
		}
		if err != nil || until == "" {
			return op, true, err
		}
		ok, err := operationReady(op, until, after)
		return op, ok, err
	})
	s.metricsRoutes()
}
func (s *Server) eventRoutes() {
	s.route("GET /v1/events", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if p.Scope.Access == auth.AccessTunnel {
			return auth.ErrForbidden
		}
		cursor := r.Header.Get("Last-Event-ID")
		started := false
		err := s.DB.Until(r.Context(), "events", func() (bool, error) {
			for {
				if started {
					current, _, err := s.authenticate(r)
					if err != nil {
						return true, err
					}
					p = current
				}
				events, next, err := s.DB.Events(r.Context(), cursor, 200)
				if err != nil {
					return true, err
				}
				if !started {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, ": connected\n\n")
					started = true
				}
				for _, ev := range events {
					permitted := permitsEvent(p, ev)
					if ev.Type == "operation" && ev.MachineID == "" && ev.OperationID != "" {
						op, err := s.DB.GetOperation(r.Context(), ev.OperationID)
						permitted = err == nil && s.authorizeOperation(r.Context(), p, op, auth.ActionRead) == nil
					}
					if permitted {
						if _, err = fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", ev.ID, ev.Type, lifecycle.JSON(ev)); err != nil {
							return true, err
						}
					}
				}
				if err = http.NewResponseController(w).Flush(); err != nil {
					return true, err
				}
				cursor = next
				if len(events) < 200 {
					return false, nil
				}
			}
		})
		if started {
			return nil
		}
		return err
	})
}

func permitsEvent(p auth.Principal, event registry.Event) bool {
	switch event.Audience {
	case "admin":
		return p.Allows(auth.ActionAdmin, "")
	case "owner":
		return p.ID == event.AudienceOwner && p.Allows(auth.ActionRead, event.MachineID)
	case "legacy":
		if event.Type == "auth" || event.Type == "maintenance" || (event.MachineID == "" && event.Type == "operation") {
			return p.Allows(auth.ActionAdmin, "")
		}
		return p.Allows(auth.ActionRead, event.MachineID)
	case "read":
		return p.Allows(auth.ActionRead, event.MachineID)
	default:
		// Fail closed on unrecognized event audiences.
		return p.Allows(auth.ActionAdmin, "")
	}
}
func (s *Server) ManagementHost() string { u, _ := url.Parse(s.Config.API.PublicOrigin); return u.Host }
