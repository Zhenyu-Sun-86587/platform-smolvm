package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func (s *Server) environmentStore() environment.Store {
	return environment.New(s.DB, s.Config.StateDir)
}

func (s *Server) organizationEnvironmentStore(p auth.Principal) environment.Store {
	store := s.environmentStore()
	store.OrganizationID = p.OrganizationID
	return store
}

func environmentAdministrator(p auth.Principal) error {
	if p.OrganizationID != "" {
		return p.AuthorizeOrganizationAdmin()
	}
	return p.Authorize(auth.ActionAdmin, "")
}

func environmentAdministratorTx(ctx context.Context, tx *sql.Tx, p auth.Principal) error {
	if p.OrganizationID == "" {
		return environmentAdministrator(p)
	}
	_, err := auth.OrganizationAdminTx(ctx, tx, p)
	return err
}

func (s *Server) environmentRoutes() {
	s.route("GET /v1/environment", s.getEnvironmentCatalog)
	for pattern, action := range map[string]string{
		"PUT /v1/environment/{kind}/{scope}/{name}":       "set",
		"DELETE /v1/environment/{kind}/{scope}/{name}":    "remove",
		"POST /v1/environment/{kind}/{scope}/{name}/move": "move",
	} {
		s.route(pattern, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
			return s.changeEnvironment(w, r, p, action)
		})
	}
	s.route("GET /v1/machines/{machine}/environment", s.getMachineEnvironment)
	s.route("PUT /v1/machines/{machine}/environment", s.putMachineEnvironment)
	s.hostBoundEnvironmentRoutes()
}

func (s *Server) getEnvironmentCatalog(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := environmentAdministrator(p); err != nil {
		return err
	}
	catalog, err := s.organizationEnvironmentStore(p).Catalog(r.Context())
	if err != nil {
		return err
	}
	w.Header().Set("ETag", strconv.Quote(strconv.FormatInt(catalog.Revision, 10)))
	return write(w, http.StatusOK, catalog)
}

func (s *Server) changeEnvironment(w http.ResponseWriter, r *http.Request, p auth.Principal, action string) error {
	if err := environmentAdministrator(p); err != nil {
		return err
	}
	expected, err := revision(r)
	if err != nil {
		return err
	}
	var input struct {
		Value             *string         `json:"value,omitempty"`
		Scope             string          `json:"scope,omitempty"`
		Version           int64           `json:"version,omitempty"`
		Domains           json.RawMessage `json:"domains,omitempty"`
		ReplaceIn         json.RawMessage `json:"replace_in,omitempty"`
		PreserveHostBound bool            `json:"preserve_host_bound,omitempty"`
	}
	if err := decode(r, &input); err != nil {
		return err
	}
	if (input.Value != nil) != (action == "set") || (input.Scope != "") != (action == "move") {
		return registry.ErrInvalid
	}
	change := environment.Change{
		Reference: environment.Reference{Kind: r.PathValue("kind"), Scope: environmentScope(r.PathValue("scope")), Name: r.PathValue("name")},
		Action:    action, Target: environmentScope(input.Scope), Version: input.Version,
	}
	if len(input.Domains) != 0 || len(input.ReplaceIn) != 0 || input.PreserveHostBound {
		if action != "set" || change.Kind != environment.Secret {
			return registry.ErrInvalid
		}
		var options environment.HostBoundOptions
		if len(input.Domains) != 0 && json.Unmarshal(input.Domains, &options.Domains) != nil ||
			len(input.ReplaceIn) != 0 && json.Unmarshal(input.ReplaceIn, &options.ReplaceIn) != nil {
			return registry.ErrInvalid
		}
		change.HostBound, change.PreserveHostBound = &options, input.PreserveHostBound
	}
	var fingerprintInput any = input
	if input.Value != nil {
		change.Value = *input.Value
		if err := environment.ValidateEntry(change.Reference, change.Value); err != nil {
			return environmentError(err)
		}
		if change.Kind == environment.Secret {
			raw := lifecycle.JSON(input)
			fingerprint, err := s.environmentStore().Secrets.Fingerprint(raw)
			clear(raw)
			if err != nil {
				return environmentError(environment.ErrUnavailable)
			}
			fingerprintInput = struct {
				Fingerprint string `json:"fingerprint"`
			}{fingerprint}
		}
	}
	raw, err := s.applyAccessMutation(r, p, fingerprintInput, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		if err := environmentAdministratorTx(ctx, tx, p); err != nil {
			return registry.MutationResult{}, err
		}
		result, err := s.organizationEnvironmentStore(p).Change(ctx, tx, expected, change)
		return registry.MutationResult{Response: lifecycle.JSON(result)}, environmentError(err)
	})
	if err != nil {
		return err
	}
	return s.writeHostBoundEnvironmentMutation(w, r, raw, "")
}

func (s *Server) getMachineEnvironment(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine := r.PathValue("machine")
	if err := p.Authorize(auth.ActionRead, machine); err != nil {
		return err
	}
	view, err := s.organizationEnvironmentStore(p).Machine(r.Context(), machine)
	if err != nil {
		return err
	}
	w.Header().Set("ETag", strconv.Quote(strconv.FormatInt(view.Revision.Machine, 10)))
	return write(w, http.StatusOK, view)
}

func (s *Server) putMachineEnvironment(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	// Binding an unattached secret makes it available to commands on this
	// machine. A machine-scoped token may consume but cannot attach it.
	if err := environmentAdministrator(p); err != nil {
		return err
	}
	expected, err := revision(r)
	if err != nil {
		return err
	}
	var input struct {
		Env      map[string]string                `json:"env,omitempty"`
		Bindings map[string]environment.Reference `json:"bindings,omitempty"`
	}
	if err := decode(r, &input); err != nil {
		return err
	}
	machine := r.PathValue("machine")
	if err := p.Authorize(auth.ActionRead, machine); err != nil {
		return err
	}
	store := s.organizationEnvironmentStore(p)
	for name, ref := range input.Bindings {
		ref.Scope = environmentScope(ref.Scope)
		input.Bindings[name] = ref
	}
	raw, err := s.applyAccessMutation(r, p, input, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		if err := environmentAdministratorTx(ctx, tx, p); err != nil {
			return registry.MutationResult{}, err
		}
		config := environment.Configuration{Env: input.Env, Bindings: input.Bindings}
		if err := store.AuthorizeBindings(ctx, tx, machine, config); err != nil {
			return registry.MutationResult{}, environmentError(err)
		}
		result, err := store.Configure(ctx, tx, machine, expected, config)
		return registry.MutationResult{Response: lifecycle.JSON(result)}, environmentError(err)
	})
	if err != nil {
		return err
	}
	return s.writeHostBoundEnvironmentMutation(w, r, raw, machine)
}

func environmentScope(scope string) string {
	if scope == "shared" {
		return environment.Global
	}
	return scope
}

func (s *Server) resolveEnvironment(ctx context.Context, binding registry.Binding, overrides map[string]string) (environment.Resolved, error) {
	result, err := s.environmentStore().Resolve(ctx, binding.MachineID, overrides)
	if err != nil {
		return environment.Resolved{}, environmentError(err)
	}
	if len(result.HostBound) != 0 {
		if _, err := s.reconcileHostBoundEnvironment(ctx, binding, result.Revision, result.HostBound, false, false); err != nil {
			return environment.Resolved{}, err
		}
	}
	return result, nil
}

func environmentError(err error) error {
	switch {
	case errors.Is(err, environment.ErrReserved):
		return &lifecycle.Failure{Code: "ENVIRONMENT_RESERVED", Message: err.Error()}
	case errors.Is(err, environment.ErrMissing):
		return &lifecycle.Failure{Code: "ENVIRONMENT_REFERENCE_MISSING", Message: err.Error()}
	case errors.Is(err, environment.ErrUnavailable):
		return &lifecycle.Failure{Code: "ENVIRONMENT_SECRET_UNAVAILABLE", Message: err.Error()}
	case errors.Is(err, environment.ErrHostBoundTransport):
		return &rt.CapabilityError{Capability: "host_bound_secrets", Status: rt.Capability{
			Status: "unsupported", ReasonCode: "HOST_BOUND_SECRET_TRANSPORT_REQUIRED", Message: err.Error(),
		}}
	default:
		return err
	}
}
