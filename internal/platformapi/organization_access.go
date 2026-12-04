package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
)

func (s *Server) applyAccessMutation(r *http.Request, p auth.Principal, input any, fn func(context.Context, *sql.Tx) (registry.MutationResult, error)) (json.RawMessage, error) {
	if p.OrganizationID != "" {
		input = struct {
			Organization string `json:"organization_id"`
			Body         any    `json:"body"`
		}{p.OrganizationID, input}
	}
	return s.applyMutation(r, p, input, fn)
}
