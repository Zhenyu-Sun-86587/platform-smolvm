package platformapi

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

func (s *Server) organizationKeyRoutes() {
	const keys = "/v1/organizations/{organization}/keys"
	s.organizationRoute("GET "+keys, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		keys, err := s.Auth.OrganizationKeys(r.Context(), p)
		if err != nil {
			return err
		}
		return list(w, r, keys, func(key auth.Token) string { return key.ID })
	})
	s.organizationRoute("POST "+keys, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.AuthorizeOrganizationAdmin(); err != nil {
			return err
		}
		var input struct {
			Label     string     `json:"label"`
			Access    string     `json:"access"`
			ExpiresAt *time.Time `json:"expires_at,omitempty"`
		}
		if err := decode(r, &input); err != nil {
			return err
		}
		type response struct {
			auth.Token
			Secret string `json:"token,omitempty"`
		}
		return s.mutate(w, r, p, input, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			key, secret, err := s.Auth.IssueOrganizationKeyTx(ctx, tx, p, input.Label, input.Access, input.ExpiresAt)
			return registry.MutationResult{Response: lifecycle.JSON(response{key, secret}), RetryResponse: lifecycle.JSON(key)}, err
		})
	})
	s.organizationRoute("DELETE "+keys+"/{key}", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.AuthorizeOrganizationAdmin(); err != nil {
			return err
		}
		return s.mutate(w, r, p, struct{}{}, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			err := s.Auth.RevokeOrganizationKeyTx(ctx, tx, p, r.PathValue("key"))
			return registry.MutationResult{Response: lifecycle.JSON(map[string]bool{"revoked": true})}, err
		})
	})
}

func organizationKeyRoute(r *http.Request) bool {
	if r.PathValue("machine") != "" || r.PathValue("op") != "" ||
		strings.HasPrefix(r.Pattern, "GET /v1/execs/{exec}") || r.Pattern == "DELETE /v1/execs/{exec}" {
		// Keys can operate on an existing shared machine and read its
		// operation receipt. Fork and visibility require a member identity.
		switch r.Pattern {
		case "POST /v1/machines/{machine}/forks", "POST /v1/machines/{machine}/fork-batches",
			"PATCH /v1/machines/{machine}/visibility":
			return false
		}
		return true
	}
	return r.Pattern == "GET /v1/machines" || r.Pattern == "GET /v1/control"
}
