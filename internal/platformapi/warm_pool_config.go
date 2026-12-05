package platformapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/templates"
)

func (s *Server) putWarmPoolConfig(w http.ResponseWriter, r *http.Request, principal auth.Principal) error {
	if err := principal.Authorize("admin", ""); err != nil {
		return err
	}
	var body struct {
		Profiles []struct {
			config.WarmPoolProfile
			Target *int `json:"target_ready"`
		} `json:"profiles"`
	}
	if err := decode(r, &body); err != nil {
		return err
	}
	if body.Profiles == nil || len(body.Profiles) > 16 {
		return registry.ErrInvalid
	}
	rev, err := revision(r)
	if err != nil {
		return err
	}
	env := envelope(r, principal, body)
	env.ExpectedRevision = rev
	raw, replay, err := s.DB.Mutate(r.Context(), env, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		v, err := s.readSettings(ctx, tx)
		if err != nil {
			return registry.MutationResult{}, err
		}
		if rev != v.Revision {
			return registry.MutationResult{}, registry.ErrRevision
		}
		targets := make([]config.WarmPoolTarget, 0, len(body.Profiles))
		profileKeys := make([]string, 0, len(body.Profiles))
		seen := map[config.WarmPoolProfile]bool{}
		for _, input := range body.Profiles {
			p := input.WarmPoolProfile
			count := 1
			if input.Target != nil {
				count = *input.Target
			}
			if count < 0 || count > 8 || p.CPUCount < 1 || p.MemoryMiB < 128 || p.MemoryForkProfile != "" && p.MemoryForkProfile != rt.KernelCowProfile {
				return registry.MutationResult{}, registry.ErrInvalid
			}
			var t registry.Template
			var spec string
			err := tx.QueryRowContext(ctx, "SELECT image_digest,COALESCE(guest_release,''),spec_json FROM available_templates WHERE id=?", p.TemplateID).Scan(&t.ImageDigest, &t.GuestRelease, &spec)
			if errors.Is(err, sql.ErrNoRows) {
				return registry.MutationResult{}, registry.ErrNotFound
			}
			if err != nil {
				return registry.MutationResult{}, err
			}
			t.Spec = []byte(spec)
			if _, err := templates.ReadWarmSpec(t); err != nil {
				return registry.MutationResult{}, fmt.Errorf("%w: template %q does not support warm preparation", registry.ErrInvalid, p.TemplateID)
			}
			var matches int
			err = tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(min(id),'') FROM runtime_instances WHERE status='registered'
    AND ((?='' AND worker_id=?) OR id=?)`, p.RuntimeInstanceID, rt.LocalWorkerID, p.RuntimeInstanceID).Scan(&matches, &p.RuntimeInstanceID)
			if err != nil {
				return registry.MutationResult{}, err
			}
			if matches != 1 {
				return registry.MutationResult{}, fmt.Errorf("%w: select one registered runtime_instance_id", registry.ErrInvalid)
			}
			if seen[p] {
				return registry.MutationResult{}, fmt.Errorf("%w: duplicate warm pool profile", registry.ErrInvalid)
			}
			seen[p] = true
			targets = append(targets, config.WarmPoolTarget{WarmPoolProfile: p, TargetReady: count})
			profileKeys = append(profileKeys, string(lifecycle.JSON(p)))
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM warm_pool_pauses WHERE profile NOT IN (SELECT value FROM json_each(?))",
			string(lifecycle.JSON(profileKeys))); err != nil {
			return registry.MutationResult{}, err
		}
		v.WarmPool = &targets
		v.Revision++
		if _, err := tx.ExecContext(ctx, "UPDATE meta SET settings_json=? WHERE id=1", string(lifecycle.JSON(v))); err != nil {
			return registry.MutationResult{}, err
		}
		result := map[string]any{"profiles": targets, "revision": v.Revision}
		return registry.MutationResult{Response: lifecycle.JSON(result)}, registry.AppendEvent(ctx, tx, "maintenance", "", "", result, true)
	})
	if err != nil {
		return err
	}
	if !replay {
		s.ApplyWarmPoolConfig()
	}
	return write(w, http.StatusOK, raw)
}
