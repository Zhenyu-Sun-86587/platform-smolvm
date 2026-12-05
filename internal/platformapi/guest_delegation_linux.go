package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/templates"
)

type guestVerifier func(*http.Request) (string, error)

func guestHandler(verify guestVerifier, run func(http.ResponseWriter, *http.Request, string) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		secret, err := verify(r)
		if err == nil {
			err = run(w, r, secret)
		}
		if err != nil {
			fail(w, r, err)
		}
	}
}

func (s *Server) guestDelegationRoutes(mux *http.ServeMux, peer auth.AttestedGuestContext, verify guestVerifier) {
	mux.HandleFunc("GET /v1/guest/identity", guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		if secret != "" {
			return auth.ErrUnauthenticated
		}
		identity, err := s.Auth.DiscoverGuestIdentity(r.Context(), peer)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, identity)
	}))
	mux.HandleFunc("POST /v1/guest/credential", guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		if secret != "" {
			return auth.ErrUnauthenticated
		}
		var request auth.GuestCredentialRequest
		if err := decode(r, &request); err != nil {
			return err
		}
		credential, err := s.Auth.IssueAutomaticGuestCredential(r.Context(), peer, request)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, credential)
	}))
	mux.HandleFunc("GET /v1/guest/operation", guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		if secret != "" {
			return auth.ErrUnauthenticated
		}
		query := r.URL.Query()
		op, err := s.Auth.ObserveGuestOperationIntent(r.Context(), peer, query.Get("method"), query.Get("path"),
			r.Header.Get("If-Control-Epoch"), r.Header.Get("Idempotency-Key"))
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, op)
	}))
	mux.HandleFunc("GET /v1/control", guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		// Control discovery carries no authority. A supplied credential still
		// must belong to this execution for compatibility with manual clients.
		if secret != "" {
			if _, err := s.Auth.AuthenticateGuestCredential(r.Context(), peer, secret); err != nil {
				return err
			}
		} else if _, err := s.Auth.DiscoverGuestIdentity(r.Context(), peer); err != nil {
			return err
		}
		state, err := s.DB.Control(r.Context())
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, map[string]string{"control_epoch": state.ControlEpoch})
	}))
	mux.HandleFunc("POST /v1/machines", guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		return s.guestCreate(w, r, peer, secret)
	}))
	mux.HandleFunc("POST /v1/machines/{machine}/forks", guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		return s.guestFork(w, r, peer, secret)
	}))
	mux.HandleFunc("POST /v1/machines/{machine}/fork-batches", guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		return s.guestFork(w, r, peer, secret)
	}))
	mux.HandleFunc("DELETE /v1/machines/{machine}", guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		if r.PathValue("machine") == peer.MachineID {
			return auth.ErrForbidden
		}
		return s.guestCleanup(w, r, peer, secret, "delete")
	}))
	mux.HandleFunc("POST /v1/machines/{machine}/stop", guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
		return s.guestCleanup(w, r, peer, secret, "stop")
	}))
	for suffix, condition := range map[string]string{"": "", "/wait": "terminal"} {
		mux.HandleFunc("GET /v1/operations/{operation}"+suffix, guestHandler(verify, func(w http.ResponseWriter, r *http.Request, secret string) error {
			id := r.PathValue("operation")
			return waitSnapshot(w, r, s.DB, id, condition, func(until string, after int64) (any, bool, error) {
				caller, err := s.Auth.AuthenticateGuestCredential(r.Context(), peer, secret)
				if err != nil {
					return nil, false, err
				}
				if caller.ReceiptOperation != "" && caller.ReceiptOperation != id {
					return nil, false, auth.ErrForbidden
				}
				switch caller.Action {
				case auth.GuestCreate, auth.GuestFork, auth.GuestTask, auth.GuestDelete, auth.GuestAgentSession, auth.GuestAutomation:
				default:
					return nil, false, auth.ErrForbidden
				}
				op, err := s.DB.GuestOperation(r.Context(), id, caller.ID, caller.GrantID)
				if err != nil || until == "" {
					return op, true, err
				}
				ready, err := operationReady(op, until, after)
				return op, ready, err
			})
		}))
	}
}

func (s *Server) guestCreate(w http.ResponseWriter, r *http.Request, peer auth.AttestedGuestContext, secret string) error {
	caller, err := s.Auth.AuthenticateGuest(r.Context(), peer, secret, auth.GuestCreate, "")
	if err != nil {
		return err
	}
	var input struct {
		Name string `json:"name"`
	}
	if err := decode(r, &input); err != nil {
		return err
	}
	if !validChildName(input.Name) {
		return registry.ErrInvalid
	}
	limits, err := caller.Limits()
	if err != nil || limits.Create == nil {
		return auth.ErrForbidden
	}
	profile := limits.Create
	template, err := s.DB.GetTemplate(r.Context(), profile.TemplateID)
	if err != nil {
		return err
	}
	boot, err := templates.ReadSpec(template)
	if err != nil {
		return err
	}
	if boot.BootMode != rt.BootSystem {
		return rt.SystemBootUnavailable(false)
	}
	request := lifecycle.Create{Name: input.Name, TemplateID: profile.TemplateID, RuntimeInstanceID: profile.RuntimeInstanceID,
		BootMode: rt.BootSystem, Start: true}
	request.Resources.CPUs, request.Resources.Memory = profile.CPUs, profile.MemoryMiB
	if profile.NetworkID != "" {
		mode := profile.NetworkMode
		if mode == "" {
			mode = rt.NativeNetwork
		}
		request.Network = &rt.LaunchNetwork{NetworkID: profile.NetworkID, Mode: mode}
	}
	if err := request.ValidateSystemCreate(); err != nil {
		return err
	}
	accept := registry.AcceptRequest{Kind: "create", Name: request.Name, TemplateID: request.TemplateID,
		RuntimeInstanceID: request.RuntimeInstanceID, Heavy: true, DesiredPower: "running"}
	if caller.ManagedAccess {
		accept.WarmSize = registry.WarmSizeWithinRequest
	}
	if err := s.prepareSystemCreate(r.Context(), &request, &accept, template, boot); err != nil {
		return err
	}
	accept.ResolveCreateDefaults = s.createDefaults(request, boot, "", true, false)
	accept.AdmitGuest = func(ctx context.Context, tx *sql.Tx, op registry.Operation, replay bool) error {
		var memoryMiB int64
		if !replay {
			var accepted lifecycle.Create
			if err := json.Unmarshal(op.Request, &accepted); err != nil {
				return err
			}
			cpu, memory := accepted.Resources.CPUs, accepted.Resources.Memory
			if cpu > profile.CPUs || memory > profile.MemoryMiB ||
				!caller.ManagedAccess && (cpu != profile.CPUs || memory != profile.MemoryMiB) {
				return auth.ErrForbidden
			}
			memoryMiB = int64(memory)
		}
		return s.Auth.AuthorizeGuestOperation(ctx, tx, peer, secret, caller, op, replay, memoryMiB)
	}
	if err := s.setGuestCreationOwnership(r.Context(), peer, caller, &accept); err != nil {
		return err
	}
	return s.accept(w, r, auth.Principal{ID: caller.ID}, request, accept)
}

func (s *Server) guestFork(w http.ResponseWriter, r *http.Request, peer auth.AttestedGuestContext, secret string) error {
	source := r.PathValue("machine")
	caller, err := s.Auth.AuthenticateGuest(r.Context(), peer, secret, auth.GuestFork, source)
	if err != nil {
		return err
	}
	machine, err := s.DB.GetMachine(r.Context(), source)
	if err != nil {
		return err
	}
	var spec lifecycle.Create
	if err := json.Unmarshal(machine.Spec, &spec); err != nil || spec.Resources.Memory == 0 {
		return registry.ErrStaleObservation
	}
	accept := registry.AcceptRequest{MachineID: source, Heavy: true,
		AdmitGuest: s.guestOperationAdmission(peer, secret, caller, int64(spec.Resources.Memory))}
	if err := s.setGuestCreationOwnership(r.Context(), peer, caller, &accept); err != nil {
		return err
	}
	var request any
	if strings.HasSuffix(r.URL.Path, "/fork-batches") {
		if !caller.Automatic {
			return auth.ErrForbidden
		}
		var input forkBatchRequest
		if err := decode(r, &input); err != nil {
			return err
		}
		if input.ExpectedGeneration < 1 || len(input.Children) == 0 || len(input.Children) > rt.MaxForkChildren ||
			!input.RequireIndependent || !rt.ValidMemoryForkBackend(input.MemoryForkBackend) ||
			(rt.ForkAdmission(input.Admission) != rt.ForkAllOrReject && input.Admission != rt.ForkBestEffort) ||
			(input.VolumePolicy != nil && input.VolumePolicy.Default != "" && input.VolumePolicy.Default != "clone") {
			return registry.ErrInvalid
		}
		seen := make(map[string]bool, len(input.Children))
		for _, child := range input.Children {
			if !validChildName(child.Name) || seen[child.Name] {
				return registry.ErrInvalid
			}
			seen[child.Name] = true
			accept.ForkChildren = append(accept.ForkChildren, child.Name)
		}
		accept.Kind, accept.ExpectedGeneration, accept.MemoryForkBackend = rt.ForkBatch, input.ExpectedGeneration, input.MemoryForkBackend
		request = input
	} else {
		var input struct {
			ChildName          string `json:"child_name"`
			ExpectedGeneration int64  `json:"expected_generation"`
			RequireIndependent *bool  `json:"require_independent,omitempty"`
			ManagedAutomations *bool  `json:"managed_automations,omitempty"`
			MemoryForkBackend  string `json:"memory_fork_backend,omitempty"`
		}
		if err := decode(r, &input); err != nil {
			return err
		}
		if !validChildName(input.ChildName) || input.ExpectedGeneration < 1 ||
			!rt.ValidMemoryForkBackend(input.MemoryForkBackend) {
			return registry.ErrInvalid
		}
		accept.ExpectedGeneration = input.ExpectedGeneration
		if input.RequireIndependent == nil || *input.RequireIndependent {
			accept.Kind, accept.ForkChildren = rt.IndependentFork, []string{input.ChildName}
			accept.MemoryForkBackend = input.MemoryForkBackend
		} else {
			if !caller.Automatic || input.MemoryForkBackend != "" {
				return auth.ErrForbidden
			}
			accept.Kind, accept.Name = "fork", input.ChildName
		}
		request = input
	}
	return s.accept(w, r, auth.Principal{ID: caller.ID}, request, accept)
}

func (s *Server) setGuestCreationOwnership(ctx context.Context, peer auth.AttestedGuestContext, caller auth.GuestPrincipal, request *registry.AcceptRequest) error {
	o, err := s.DB.MachineOwnership(ctx, peer.MachineID)
	if err != nil {
		return err
	}
	if o.OwnerPrincipalID != caller.OwnerID {
		return auth.ErrForbidden
	}
	request.OrganizationID, request.OwnerPrincipalID, request.Visibility = o.OrganizationID, o.OwnerPrincipalID, o.Visibility
	admit := request.AdmitGuest
	request.AdmitGuest = func(ctx context.Context, tx *sql.Tx, op registry.Operation, replay bool) error {
		current, err := registry.MachineOwnershipTx(ctx, tx, peer.MachineID)
		if err != nil {
			return err
		}
		if current != o {
			return registry.ErrRevision
		}
		return admit(ctx, tx, op, replay)
	}
	request.CheckOrganizationMachine = func(ctx context.Context, tx *sql.Tx, machineID string) error {
		target, err := registry.MachineOwnershipTx(ctx, tx, machineID)
		if err != nil {
			return err
		}
		if target.OrganizationID != o.OrganizationID || (o.Visibility == registry.MachineShared && target.Visibility != registry.MachineShared) {
			return auth.ErrForbidden
		}
		return nil
	}
	return nil
}

func (s *Server) guestCleanup(w http.ResponseWriter, r *http.Request, peer auth.AttestedGuestContext, secret, kind string) error {
	target := r.PathValue("machine")
	caller, err := s.Auth.AuthenticateGuest(r.Context(), peer, secret, auth.GuestDelete, target)
	if err != nil {
		return err
	}
	if kind == "stop" && target == peer.MachineID && caller.ManagedAccess {
		return auth.ErrForbidden
	}
	var input struct {
		ExpectedGeneration int64 `json:"expected_generation"`
	}
	if err := decode(r, &input); err != nil {
		return err
	}
	if input.ExpectedGeneration < 1 {
		return registry.ErrInvalid
	}
	return s.accept(w, r, auth.Principal{ID: caller.ID}, input, registry.AcceptRequest{Kind: kind,
		MachineID: target, ExpectedGeneration: input.ExpectedGeneration, AdmitGuest: s.guestOperationAdmission(peer, secret, caller, 0)})
}

func (s *Server) guestOperationAdmission(peer auth.AttestedGuestContext, secret string, caller auth.GuestPrincipal,
	memoryMiB int64) func(context.Context, *sql.Tx, registry.Operation, bool) error {
	return func(ctx context.Context, tx *sql.Tx, op registry.Operation, replay bool) error {
		if (caller.Action == auth.GuestTask || caller.Action == auth.GuestAgentSession) && !replay {
			allowed, err := registry.GuestDataNetworkAllowedTx(ctx, tx, peer.MachineID, op.MachineID)
			if err != nil {
				return err
			}
			if !allowed {
				return auth.ErrForbidden
			}
		}
		return s.Auth.AuthorizeGuestOperation(ctx, tx, peer, secret, caller, op, replay, memoryMiB)
	}
}

func watchGuestAuthority(ctx context.Context, check func(context.Context) error) (context.Context, context.CancelCauseFunc) {
	call, cancel := context.WithCancelCause(ctx)
	go func() {
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-call.Done():
				return
			case <-tick.C:
				if err := check(call); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	return call, cancel
}
