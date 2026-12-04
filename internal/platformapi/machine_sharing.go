package platformapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

func (s *Server) machineSharingRoutes() {
	s.route("PATCH /v1/machines/{machine}/visibility", s.changeMachineVisibility)
}

func (s *Server) changeMachineVisibility(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	id := r.PathValue("machine")
	if err := p.Authorize(auth.ActionManage, id); err != nil {
		return err
	}
	o, err := s.DB.MachineOwnership(r.Context(), id)
	if err != nil {
		return err
	}
	if o.OwnerPrincipalID != p.ID {
		return auth.ErrForbidden
	}
	var input struct {
		Visibility string `json:"visibility"`
	}
	if err := decode(r, &input); err != nil {
		return err
	}
	if input.Visibility != registry.MachinePrivate && input.Visibility != registry.MachineShared {
		return registry.ErrInvalid
	}
	publish := func(check func(context.Context, *sql.Tx) error) error {
		return s.mutate(w, r, p, input, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			if err := memberCanSeeOrgMachine(ctx, tx, p, id); err != nil {
				return registry.MutationResult{}, err
			}
			current, err := registry.MachineOwnershipTx(ctx, tx, id)
			if err != nil {
				return registry.MutationResult{}, err
			}
			if current.OwnerPrincipalID != p.ID {
				return registry.MutationResult{}, auth.ErrForbidden
			}
			if current.Visibility == input.Visibility {
				return registry.MutationResult{Response: lifecycle.JSON(current)}, nil
			}
			if input.Visibility == registry.MachineShared {
				if check == nil {
					return registry.MutationResult{}, registry.ErrRevision
				}
				if err := check(ctx, tx); err != nil {
					return registry.MutationResult{}, err
				}
			}
			var blocked bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM operation_locks WHERE machine_id=?)
				OR EXISTS(SELECT 1 FROM machines WHERE id=? AND deleted_at IS NOT NULL)`, id, id).Scan(&blocked); err != nil {
				return registry.MutationResult{}, err
			}
			if blocked {
				return registry.MutationResult{}, registry.ErrConflict
			}
			_, err = tx.ExecContext(ctx, `UPDATE machine_ownership SET visibility=? WHERE machine_id=?`, input.Visibility, id)
			if err != nil {
				return registry.MutationResult{}, err
			}
			current.Visibility = input.Visibility
			err = registry.AppendResourceEvent(ctx, tx, "machine", id, "",
				registry.ResourceEvent{Kind: "machine", ID: id, Name: "machine.visibility_changed", Audience: "read"},
				lifecycle.JSON(current), true)
			return registry.MutationResult{Response: lifecycle.JSON(current)}, err
		})
	}
	if input.Visibility == registry.MachineShared && o.Visibility != registry.MachineShared {
		env, err := mutationEnvelope(r, p, input)
		if err != nil {
			return err
		}
		raw, replay, err := s.DB.CheckMutation(r.Context(), env)
		if err != nil {
			return err
		}
		if replay {
			return write(w, http.StatusOK, raw)
		}
		return s.WithPersonalCredentialsCleared(r.Context(), p, id, publish)
	}
	return publish(nil)
}

// A delegated creator can observe their own create receipt in the same
// organization. Access to the machine and subsequent operations is separate.
func (s *Server) authorizeOperation(ctx context.Context, p auth.Principal, op registry.Operation, action string) error {
	if op.MachineID == "" {
		if op.OrganizationID == "" {
			return p.Authorize(auth.ActionAdmin, "")
		}
		if op.OrganizationID != p.OrganizationID || op.PrincipalID != p.ID {
			return registry.ErrNotFound
		}
		return p.Authorize(action, "")
	}
	err := p.Authorize(action, op.MachineID)
	if err == nil || !errors.Is(err, registry.ErrNotFound) || action != auth.ActionRead || op.Kind != "create" || op.PrincipalID != p.ID {
		return err
	}
	o, err := s.DB.MachineOwnership(ctx, op.MachineID)
	if err != nil {
		return err
	}
	if o.OrganizationID != p.OrganizationID {
		return registry.ErrNotFound
	}
	return nil
}
