package platformapi

import (
	"context"
	"database/sql"
	"net/http"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func (s *Server) migrationRoutes() {
	s.route("POST /v1/machines/{machine}/migrations", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		machine := r.PathValue("machine")
		if err := p.Authorize("manage", machine); err != nil {
			return err
		}
		var input registry.MigrationInput
		if err := decode(r, &input); err != nil {
			return err
		}
		return s.accept(w, r, p, input, registry.AcceptRequest{MachineID: machine, Kind: rt.MigrateMachine,
			AdmitRuntime: s.AdmitMigrationRoute,
			OnAccepted: func(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
				return s.DB.SeedMigrationTx(ctx, tx, op, input)
			}})
	})
	s.route("GET /v1/machines/{machine}/migrations/{migration}", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		machine := r.PathValue("machine")
		if err := p.Authorize("read", machine); err != nil {
			return err
		}
		status, err := s.DB.GetMigrationStatus(r.Context(), r.PathValue("migration"), machine)
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, status)
	})
}

func (s *Server) migrationAction(ctx context.Context, tx *sql.Tx, op registry.Operation, action string, expected int64) (registry.MutationResult, error) {
	updated, err := s.DB.RequestMigrationActionTx(ctx, tx, op.ID, op.Version, action, expected)
	if err != nil {
		return registry.MutationResult{}, err
	}
	return registry.MutationResult{OperationChanged: true, Response: lifecycle.JSON(updated)}, nil
}
