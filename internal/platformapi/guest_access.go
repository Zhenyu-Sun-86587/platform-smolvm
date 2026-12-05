package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

var errMachineGuestAccessUnavailable = errors.Join(registry.ErrInvalid,
	errors.New("Guest access requires a managed System machine without named network isolation"))

func (s *Server) machineGuestAccessRoutes() {
	const path = "/v1/machines/{machine}/guest-access"
	s.route("GET "+path, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		status, err := s.Auth.MachineGuestAccess(r.Context(), p, r.PathValue("machine"))
		if err != nil {
			return err
		}
		return write(w, http.StatusOK, status)
	})
	s.route("POST "+path, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
		if err := p.Authorize(auth.ActionManage, r.PathValue("machine")); err != nil {
			return err
		}
		var input struct {
			Enabled *bool `json:"enabled"`
		}
		if err := decode(r, &input); err != nil {
			return err
		}
		if input.Enabled == nil {
			return registry.ErrInvalid
		}
		machine := r.PathValue("machine")
		return s.mutate(w, r, p, input, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
			var profile *auth.GuestCreateProfile
			if *input.Enabled {
				var err error
				profile, err = machineGuestCreateProfile(ctx, tx, machine, "")
				if err != nil {
					return registry.MutationResult{}, err
				}
			}
			status, err := s.Auth.SetMachineGuestAccessTx(ctx, tx, p, machine, profile, false)
			return registry.MutationResult{Response: lifecycle.JSON(status)}, err
		})
	})
}

func (s *Server) enableCreatedMachineGuestAccess(ctx context.Context, tx *sql.Tx, owner auth.Principal,
	op registry.Operation, defaultOnCreate bool) error {
	profile, err := machineGuestCreateProfile(ctx, tx, op.MachineID, op.RuntimeInstanceID)
	if defaultOnCreate && errors.Is(err, errMachineGuestAccessUnavailable) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = s.Auth.SetMachineGuestAccessTx(ctx, tx, owner, op.MachineID, profile, defaultOnCreate)
	return err
}

func machineGuestCreateProfile(ctx context.Context, tx *sql.Tx, machine, acceptedRuntime string) (*auth.GuestCreateProfile, error) {
	var profile auth.GuestCreateProfile
	var raw, guestRelease string
	var networks int
	var isolated bool
	err := tx.QueryRowContext(ctx, `SELECT m.template_id,m.spec_json,COALESCE(t.guest_release,''),
		COALESCE(json_extract(spec.current_json,'$.isolated'),0),
		COALESCE(b.runtime_instance_id,''),COALESCE(json_array_length(n.networks_json),0)
		FROM machines m JOIN templates t ON t.id=m.template_id
		LEFT JOIN runtime_bindings b ON b.id=m.current_binding_id
		LEFT JOIN machine_network_memberships n ON n.machine_id=m.id
		LEFT JOIN machine_specs spec ON spec.machine_id=m.id
		WHERE m.id=? AND m.deleted_at IS NULL`, machine).Scan(&profile.TemplateID, &raw, &guestRelease, &isolated, &profile.RuntimeInstanceID, &networks)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, registry.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if acceptedRuntime != "" {
		profile.RuntimeInstanceID = acceptedRuntime
	}
	var launch lifecycle.Create
	if err := json.Unmarshal([]byte(raw), &launch); err != nil {
		return nil, err
	}
	if isolated || guestRelease == "" || launch.BootMode != rt.BootSystem || profile.RuntimeInstanceID == "" || networks != 0 {
		return nil, errMachineGuestAccessUnavailable
	}
	profile.CPUs, profile.MemoryMiB = defaultCreateCPUs, defaultCreateMemoryMiB
	if launch.Network != nil && launch.Network.NetworkID != "" {
		profile.NetworkID, profile.NetworkMode = launch.Network.NetworkID, launch.Network.Mode
	}
	return &profile, nil
}
