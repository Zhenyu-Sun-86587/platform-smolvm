package platformapi

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
)

type guestTransportKey struct{}

// GuestRelay serves one host-owned listener associated with a registered VMM.
// The listener is configured by the runtime's host side, outside the public API.
func (s *Server) GuestRelay(workerSocket string, binding registry.Binding) *http.Server {
	worker := workerclient.Client{Socket: workerSocket, Bundle: binding.RuntimeBundleID}
	execution := workerclient.Execution{
		InstanceID: binding.RuntimeInstanceObjectID, IncarnationID: binding.IncarnationID,
		Epoch: binding.ExecutionEpoch,
	}
	peer := guestContext(binding)
	verify := s.verifiedGuestRelay(binding, func(ctx context.Context) error {
		connection, _ := ctx.Value(guestTransportKey{}).(*net.UnixConn)
		if connection == nil {
			return auth.ErrUnauthenticated
		}
		return worker.VerifyGuestTransport(ctx, execution, connection)
	})
	return &http.Server{
		Handler: s.guestRelayHandler(peer, verify), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second,
		MaxHeaderBytes: 32 * 1024,
		ConnContext: func(ctx context.Context, connection net.Conn) context.Context {
			if unix, ok := connection.(*net.UnixConn); ok {
				return context.WithValue(ctx, guestTransportKey{}, unix)
			}
			return ctx
		},
	}
}

// verifiedGuestRelay validates the host-verified stream before accepting
// either a scoped credential or a credential-free identity handshake.
func (s *Server) verifiedGuestRelay(binding registry.Binding, verify func(context.Context) error) guestVerifier {
	return func(r *http.Request) (string, error) {
		ctx := r.Context()
		if err := verify(ctx); err != nil {
			if workerclient.RetryDelivery(err) {
				return "", rt.ErrUnavailable
			}
			return "", auth.ErrUnauthenticated
		}
		machine, err := s.DB.GetMachine(ctx, binding.MachineID)
		if err != nil || machine.DeletedAt != nil || machine.WorkerID != binding.BundleRoute().Owner() {
			return "", auth.ErrUnauthenticated
		}
		current := machine.CurrentBinding
		if current == nil || current.ID != binding.ID || current.Generation != binding.Generation || machine.BindingGeneration != binding.Generation ||
			current.BundleRoute() != binding.BundleRoute() || current.ExecutionRef() != binding.ExecutionRef() ||
			current.PowerState != registry.PowerRunning {
			return "", auth.ErrUnauthenticated
		}
		header := r.Header.Get("Authorization")
		if header == "" {
			return "", nil
		}
		secret, ok := strings.CutPrefix(header, "Bearer ")
		if !ok || secret == "" {
			return "", auth.ErrUnauthenticated
		}
		return secret, nil
	}
}

func (s *Server) guestRelayHandler(peer auth.AttestedGuestContext, verify guestVerifier) http.Handler {
	mux := http.NewServeMux()
	s.guestDelegationRoutes(mux, peer, verify)
	s.guestSelfDeleteRoutes(mux, peer, verify)
	s.guestResourceRoutes(mux, peer, verify)
	s.guestAgentRoutes(mux, peer, verify)
	s.guestLocalBridgeRoutes(mux, peer, verify, s.resolveGuestBridgeSource)
	s.guestAutomationRoutes(mux, peer, verify)
	s.guestGitCredentialRoutes(mux, peer, verify)
	s.guestRawIngressRoutes(mux, peer, verify)
	mux.HandleFunc("/v1/credential-proxies/{proxy}/{route...}", guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		return s.serveCredentialProxy(w, r, peer, secret, verify)
	}))
	for suffix, condition := range map[string]string{"": "", "/wait": "ready"} {
		mux.HandleFunc("GET /v1/machines/{machine}"+suffix, guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
			id := r.PathValue("machine")
			pending := errors.New("machine readiness pending")
			return waitSnapshot(w, r, s.DB, id, condition, func(until string, after int64) (any, bool, error) {
				var view machineView
				err := s.Auth.UseGuestGrant(r.Context(), peer, secret, auth.GuestRead, id, func(_ *sql.Tx, _ auth.GuestPrincipal) error {
					m, err := s.DB.GetMachine(r.Context(), id)
					if err != nil {
						return err
					}
					if m.DeletedAt != nil {
						return registry.ErrNotFound
					}
					view, err = s.viewMachine(r.Context(), m, false)
					if err != nil || until == "" {
						return err
					}
					ready, err := machineReady(view, until, r.URL.Query().Get("capability"), after)
					if err == nil && !ready {
						return pending
					}
					return err
				})
				if err == pending {
					return nil, false, nil
				}
				return view, true, err
			})
		}))
	}
	mux.HandleFunc("POST /v1/machines/{machine}/exec", guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		return s.guestRelayExec(w, r, peer, secret, verify)
	}))
	return mux
}

func (s *Server) guestRelayExec(w http.ResponseWriter, r *http.Request, peer auth.AttestedGuestContext, secret string, verify func(*http.Request) (string, error)) error {
	var request struct {
		Command []string          `json:"command"`
		Env     map[string]string `json:"env,omitempty"`
		Cwd     string            `json:"cwd,omitempty"`
		Stdin   string            `json:"stdin,omitempty"`
		Timeout uint64            `json:"timeout_seconds,omitempty"`
	}
	if err := decode(r, &request); err != nil {
		return err
	}
	if len(request.Command) == 0 || request.Timeout > 120 {
		return registry.ErrInvalid
	}

	ctx := r.Context()
	target := r.PathValue("machine")
	caller, check, release, err := s.beginGuestResourceCall(r, peer, secret, verify, auth.GuestExec, target, 125*time.Second)
	if err != nil {
		return err
	}
	defer release()
	call, cancel := watchGuestAuthority(ctx, check)
	defer cancel(nil)

	machine, err := s.DB.GetMachine(call, target)
	if err != nil {
		return err
	}
	if machine.CurrentBinding == nil || machine.DeletedAt != nil {
		return registry.ErrStaleObservation
	}
	scope := *machine.CurrentBinding
	adapter, err := s.ForBinding(scope)
	if err != nil {
		return err
	}
	if _, supported := lifecycle.PolicyClient(adapter, scope); supported {
		var hold func()
		scope, hold, err = s.AccessGuest(call, caller, target, check)
		if err != nil {
			return err
		}
		defer hold()
		adapter, err = s.ForBinding(scope)
		if err != nil {
			return err
		}
	}
	if scope.PowerState != registry.PowerRunning || scope.ExecutionEpoch < 1 {
		return registry.ErrStaleObservation
	}
	control, ok := adapter.(rt.NativeGuestControl)
	if !ok {
		return rt.ErrUnsupported
	}
	if err := s.RequireGuestTools(call, scope); err != nil {
		return err
	}
	if err := check(call); err != nil {
		return err
	}
	result, err := control.GuestExec(call, scope.ExecutionRef(), rt.ExecRequest{
		Command: request.Command, Env: request.Env, Cwd: request.Cwd, Stdin: request.Stdin, TimeoutSeconds: request.Timeout,
	})
	if cause := context.Cause(call); cause != nil {
		return cause
	}
	if err != nil {
		return err
	}
	if err := check(ctx); err != nil {
		return err
	}
	latest, err := s.DB.GetMachine(ctx, target)
	if err != nil {
		return err
	}
	if current := latest.CurrentBinding; current == nil || current.ID != scope.ID ||
		current.Generation != scope.Generation || current.ExecutionRef() != scope.ExecutionRef() || current.PowerState != registry.PowerRunning {
		return registry.ErrStaleObservation
	}
	return write(w, http.StatusOK, result)
}

func (s *Server) holdGuestRelayActivity(ctx context.Context, binding registry.Binding, grant, reason string) (func(), error) {
	adapter, err := s.ForBinding(binding)
	if err != nil {
		return nil, err
	}
	client, supported := lifecycle.PolicyClient(adapter, binding)
	if !supported {
		return func() {}, nil
	}
	if _, err := s.Engine.ApplyMachinePolicy(ctx, binding, client); err != nil {
		return nil, err
	}
	return s.Engine.HoldConnectionActivity(ctx, binding, client, grant, reason)
}
