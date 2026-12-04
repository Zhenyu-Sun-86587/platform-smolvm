package platformapi

import (
	"context"
	"database/sql"
	"net/http"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/snapshots"
)

func admitMachineCheckpoint(ctx context.Context, tx *sql.Tx, op registry.Operation) error {
	full, err := snapshots.CheckCheckpointLimit(ctx, tx, op.MachineID)
	if err != nil {
		return err
	}
	if full {
		return &lifecycle.Failure{Code: "CHECKPOINT_LIMIT", Message: "Delete one of this machine's 10 checkpoints before creating another."}
	}
	return nil
}

func (s *Server) machineCheckpointReadRoutes() {
	s.route("GET /v1/machines/{machine}/checkpoints", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		mid := r.PathValue("machine")
		if err := p.Authorize(auth.ActionRead, mid); err != nil {
			return err
		}
		if _, err := s.DB.GetMachine(r.Context(), mid); err != nil {
			return err
		}
		items, err := s.Snapshots.ListCheckpoints(r.Context(), mid)
		if err != nil {
			return err
		}
		return list(w, r, items, func(item snapshots.Snapshot) string { return item.ID })
	})
	s.route("GET /v1/machines/{machine}/checkpoints/{snap}", func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		mid := r.PathValue("machine")
		if err := p.Authorize(auth.ActionRead, mid); err != nil {
			return err
		}
		item, err := s.Snapshots.Get(r.Context(), r.PathValue("snap"))
		if err != nil {
			return err
		}
		if item.MachineID != mid || !item.Checkpoint || item.State == "deleted" {
			return registry.ErrNotFound
		}
		return write(w, http.StatusOK, item)
	})
}
