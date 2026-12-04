package platformapi

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/composio"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/sealed"
)

const composioPath = "/v1/integrations/composio"

// NewComposioService configures the control-plane SDK worker shared by
// connection, catalogue, and trigger entry points.
func (s *Server) NewComposioService() *composio.Service {
	script := os.Getenv("SANDBOX_COMPOSIO_WORKER")
	if script == "" {
		script = "/opt/sandbox-platform/current/composio/worker.mjs"
	}
	provider := composio.SDKProvider{
		Node:    os.Getenv("SANDBOX_COMPOSIO_NODE"),
		Script:  script,
		BaseURL: os.Getenv("SANDBOX_COMPOSIO_API_BASE_URL"),
	}
	return composio.New(s.DB, sealed.New(s.Config.StateDir), provider)
}

func (s *Server) composioRoute(pattern, action string, run handler) {
	s.route(pattern, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize(action, r.PathValue("machine")); err != nil {
			return err
		}
		if p.OrganizationID == "" {
			return auth.ErrForbidden
		}
		scope := r.URL.Query().Get("scope")
		if scope != "" && scope != "personal" && scope != "shared" {
			return registry.ErrInvalid
		}
		ctx := composio.WithOrganization(r.Context(), p.OrganizationID, scope == "shared")
		return composioError(run(w, r.WithContext(ctx), p))
	})
}

func composioError(err error) error {
	var upstream *composio.ProviderError
	var code string
	switch {
	case errors.Is(err, composio.ErrProjectUnconfigured):
		code = "COMPOSIO_CONFIGURATION_REQUIRED"
	case errors.Is(err, composio.ErrConnectionInactive):
		code = "COMPOSIO_REAUTH_REQUIRED"
	case errors.Is(err, composio.ErrProviderUnavailable):
		code = "COMPOSIO_WORKER_UNAVAILABLE"
	case errors.Is(err, composio.ErrOutcomeUnknown):
		code = "COMPOSIO_OUTCOME_UNKNOWN"
	case errors.As(err, &upstream) && upstream.Status == 429:
		code = "COMPOSIO_RATE_LIMITED"
	case errors.As(err, &upstream):
		code = "COMPOSIO_PROVIDER_ERROR"
	default:
		return err
	}
	return &lifecycle.Failure{Code: code, Message: err.Error()}
}

func (s *Server) composioMutationAllowed(r *http.Request) error {
	control, err := s.DB.Control(r.Context())
	if err != nil {
		return err
	}
	if r.Header.Get("If-Control-Epoch") != control.ControlEpoch {
		return registry.ErrControlEpoch
	}
	if control.Maintenance {
		return registry.ErrMaintenance
	}
	return nil
}

// RegisterComposioRoutes mounts personal connections and the one project-level
// callback on the platform management host.
func (s *Server) RegisterComposioRoutes(service *composio.Service) {
	const connections = composioPath + "/connections"
	const connection = connections + "/{connection}"
	s.composioRoute("GET "+connections, auth.ActionRead, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		values, err := service.ListConnections(r.Context(), p.ID, r.URL.Query().Get("toolkit"))
		if err != nil {
			return err
		}
		for i := range values {
			values[i].RedirectURL = ""
		}
		return list(w, r, values, func(c composio.Connection) string { return c.ID })
	})
	s.composioRoute("POST "+connections, auth.ActionManage, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := s.composioMutationAllowed(r); err != nil {
			return err
		}
		var request composio.Authorization
		if err := decode(r, &request); err != nil {
			return err
		}
		if origin := strings.TrimRight(s.Config.API.PublicOrigin, "/"); origin != "" {
			callback := origin + "/"
			if request.CallbackURL != "" && request.CallbackURL != callback {
				return registry.ErrInvalid
			}
			request.CallbackURL = callback
		} else if request.CallbackURL != "" {
			return registry.ErrInvalid
		}
		value, err := service.StartAuthorization(r.Context(), p.ID, r.Header.Get("Idempotency-Key"), request)
		if err != nil {
			return err
		}
		w.Header().Set("Location", connections+"/"+value.ID)
		return write(w, http.StatusAccepted, value)
	})
	s.composioRoute("GET "+connection, auth.ActionRead, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		value, err := service.RefreshConnection(r.Context(), p.ID, r.PathValue("connection"))
		if err != nil {
			return err
		}
		if !p.Allows(auth.ActionManage, "") {
			value.RedirectURL = ""
		}
		return write(w, http.StatusOK, value)
	})
	s.composioRoute("POST "+connection+"/cancel", auth.ActionManage, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := s.composioMutationAllowed(r); err != nil {
			return err
		}
		if r.URL.Query().Get("scope") == "shared" {
			if err := p.AuthorizeOrganizationAdmin(); err != nil {
				return err
			}
		}
		value, err := service.CancelConnection(r.Context(), p.ID, r.PathValue("connection"))
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, value)
	})
	s.registerComposioBindingRoutes(service)
	s.registerComposioProjectRoutes(service)
	s.mux.HandleFunc("POST "+composio.WebhookPath, func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, composio.MaxWebhookBody))
		if err != nil {
			var size *http.MaxBytesError
			if errors.As(err, &size) {
				_ = write(w, http.StatusRequestEntityTooLarge, map[string]any{"error": map[string]string{
					"code": "RESOURCE_LIMIT", "message": "Composio webhook body exceeded the configured size"}})
				return
			}
			fail(w, r, registry.ErrInvalid)
			return
		}
		receipt, err := service.ReceiveWebhook(r.Context(), r.Header, raw)
		var status int
		var code string
		switch {
		case err == nil:
			_ = write(w, http.StatusOK, receipt)
			return
		case errors.Is(err, composio.ErrWebhookSignature):
			status, code = http.StatusUnauthorized, "WEBHOOK_SIGNATURE_INVALID"
		case errors.Is(err, composio.ErrWebhookTimestamp):
			status, code = http.StatusUnauthorized, "WEBHOOK_TIMESTAMP_INVALID"
		case errors.Is(err, composio.ErrProjectUnconfigured):
			status, code = http.StatusServiceUnavailable, "COMPOSIO_CONFIGURATION_REQUIRED"
		default:
			fail(w, r, err)
			return
		}
		_ = write(w, status, map[string]any{"error": map[string]string{"code": code, "message": err.Error()}})
	})
}

func (s *Server) registerComposioBindingRoutes(service *composio.Service) {
	const bindings = composioPath + "/machines/{machine}/bindings"
	s.composioRoute("GET "+bindings, auth.ActionRead, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		values, err := service.ListMachineBindings(r.Context(), p.ID, r.PathValue("machine"))
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, map[string]any{"items": values})
	})
	s.composioRoute("PUT "+bindings+"/{toolkit}", auth.ActionManage, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize(auth.ActionManage, ""); err != nil {
			return err
		}
		var request struct {
			Connection string `json:"connection"`
		}
		if err := decode(r, &request); err != nil {
			return err
		}
		if err := s.composioMutationAllowed(r); err != nil {
			return err
		}
		value, err := service.ResolveConnection(r.Context(), p.ID, r.PathValue("toolkit"), request.Connection)
		if err != nil {
			return err
		}
		raw, err := s.applyAccessMutation(r, p, request, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			binding, err := service.BindMachineTx(ctx, tx, p.ID, r.PathValue("machine"), value)
			return registry.MutationResult{Response: lifecycle.JSON(binding)}, err
		})
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, raw)
	})
}

func (s *Server) registerComposioProjectRoutes(service *composio.Service) {
	const project = composioPath + "/project"
	s.composioRoute("GET "+project, auth.ActionAdmin, func(w http.ResponseWriter, r *http.Request, _ auth.Principal) error {
		value, err := service.Project(r.Context())
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, value)
	})
	s.composioRoute("GET "+project+"/usage", auth.ActionAdmin, func(w http.ResponseWriter, r *http.Request, _ auth.Principal) error {
		value, err := service.Usage(r.Context())
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, value)
	})
	s.composioRoute("PUT "+project, auth.ActionAdmin, func(w http.ResponseWriter, r *http.Request, _ auth.Principal) error {
		if err := s.composioMutationAllowed(r); err != nil {
			return err
		}
		var request composio.ProjectConfig
		if err := decode(r, &request); err != nil {
			return registry.ErrInvalid
		}
		value, err := service.ConfigureProject(r.Context(), request)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, value)
	})
	s.composioRoute("PUT "+project+"/webhook", auth.ActionAdmin, func(w http.ResponseWriter, r *http.Request, _ auth.Principal) error {
		if err := s.composioMutationAllowed(r); err != nil {
			return err
		}
		var request struct {
			URL string `json:"url"`
		}
		if err := decode(r, &request); err != nil {
			return err
		}
		value, err := service.SetWebhook(r.Context(), request.URL)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, value)
	})
}
