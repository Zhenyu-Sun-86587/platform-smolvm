package platformapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

// Archive the catalog entry while preserving immutable lineage for existing machines and snapshots.
func (s *Server) archiveTemplate(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize("admin", ""); err != nil {
		return err
	}
	id := r.PathValue("template")
	raw, err := s.applyMutation(r, p, id, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		targets, _, err := s.WarmPoolTargets(ctx, tx)
		if err != nil {
			return registry.MutationResult{}, err
		}
		for _, target := range targets {
			if target.TemplateID == id {
				return registry.MutationResult{}, fmt.Errorf("%w: remove the template's warm pool profile first", registry.ErrConflict)
			}
		}
		var exists int
		if err := tx.QueryRowContext(ctx, "SELECT 1 FROM templates WHERE id=?", id).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				err = registry.ErrNotFound
			}
			return registry.MutationResult{}, err
		}
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO archived_templates(template_id) VALUES(?)", id); err != nil {
			return registry.MutationResult{}, err
		}
		result := map[string]any{"template_id": id, "archived": true}
		return registry.MutationResult{Response: lifecycle.JSON(result)}, registry.AppendEvent(ctx, tx, "maintenance", "", "", result, true)
	})
	if err != nil {
		return err
	}
	return write(w, http.StatusOK, raw)
}
