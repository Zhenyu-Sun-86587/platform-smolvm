package platformapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func (s *Server) waitRoutes(resource, key, defaultUntil string, read func(*http.Request, auth.Principal, string, int64) (any, bool, error)) {
	register := s.route
	if resource == "machines" {
		register = s.routeMachineToken
	}
	for suffix, mode := range map[string]string{"": "", "/wait": defaultUntil} {
		register("GET /v1/"+resource+"/{"+key+"}"+suffix, func(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
			first := true
			return waitSnapshot(w, r, s.DB, r.PathValue(key), mode, func(until string, after int64) (any, bool, error) {
				if !first {
					var err error
					p, _, err = s.authenticate(r)
					if err != nil {
						return nil, false, err
					}
				}
				first = false
				return read(r, p, until, after)
			})
		})
	}
}

func (s *Server) machineSnapshot(r *http.Request, p auth.Principal, until string, after int64) (any, bool, error) {
	id, ctx := r.PathValue("machine"), r.Context()
	if err := p.Authorize("read", id); err != nil {
		return nil, false, err
	}
	m, err := s.DB.GetMachine(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if until == "" && r.URL.Query().Get("view") == "identity" {
		return registry.MachineIdentity{ID: m.ID, Name: m.Name}, true, nil
	}
	if until == "" && r.URL.Query().Get("view") == "ssh" {
		if p.Scope.Access == auth.AccessMachine {
			return nil, false, auth.ErrForbidden
		}
		v, err := s.sshMachineView(ctx, m, p)
		return v, true, err
	}
	if b := m.CurrentBinding; b != nil && b.RuntimeInstanceObjectID != "" && m.DeletedAt == nil && m.ActiveOperationID == "" &&
		(m.ObservedAt == nil || time.Since(*m.ObservedAt) > time.Duration(s.Config.Lifecycle.StatusStale)*time.Second) && s.RefreshNativePower(ctx, *b) {
		m, err = s.DB.GetMachine(ctx, id)
		if err != nil {
			return nil, false, err
		}
	}
	v, err := s.viewMachine(ctx, m, true)
	if err != nil {
		return nil, false, err
	}
	v.projectManagedSSHPrincipal(p)
	if p.OrganizationID != "" {
		v.MachineOwnership, err = s.DB.MachineOwnership(ctx, id)
		if err != nil {
			return nil, false, err
		}
	}
	if m.DeletedAt == nil {
		product, err := s.DB.GetMachineSpec(ctx, id)
		if err == nil {
			v.Labels, v.DeleteAt = product.Current.Labels, product.DeleteAt
		} else if !errors.Is(err, registry.ErrNotFound) {
			return nil, false, err
		}
	}
	if until == "" {
		return v, true, nil
	}
	ok, err := machineReady(v, until, r.URL.Query().Get("capability"), after)
	return v, ok, err
}

func waitSnapshot(w http.ResponseWriter, r *http.Request, db *registry.Store, id, defaultUntil string, read func(string, int64) (any, bool, error)) error {
	if defaultUntil == "" {
		v, _, err := read("", 0)
		if err != nil {
			return err
		}
		return write(w, 200, v)
	}
	query := r.URL.Query()
	until := query.Get("until")
	if until == "" {
		until = defaultUntil
	}
	var after int64
	if query.Has("after_revision") {
		var err error
		after, err = strconv.ParseInt(query.Get("after_revision"), 10, 64)
		if err != nil || after < 0 {
			return registry.ErrInvalid
		}
	}
	return db.Until(r.Context(), id, func() (bool, error) {
		v, ready, err := read(until, after)
		if ready && err == nil {
			err = write(w, 200, v)
		}
		return ready, err
	})
}

func operationReady(op registry.Operation, until string, after int64) (bool, error) {
	done := op.Terminal() || op.State == registry.RecoveryRequired
	switch until {
	case "change":
		return op.Version > after || done, nil
	case "terminal":
		return done, nil
	case "target_available":
		if op.Kind != rt.MigrateMachine {
			return false, registry.ErrInvalid
		}
		var result registry.MigrationStatus
		if len(op.Result) > 0 {
			if err := json.Unmarshal(op.Result, &result); err != nil {
				return false, err
			}
		}
		return done || result.TargetAvailable, nil
	}
	return false, registry.ErrInvalid
}

func machineReady(v machineView, until, capability string, after int64) (bool, error) {
	b := v.Binding
	current := b != nil && b.Status == "current" && b.Generation == v.BindingGeneration && v.DeletedAt == nil
	switch until {
	case "change":
		return v.ReadinessRevision > after, nil
	case "running", "standby", "hibernated", "stopped":
		return current && string(v.PowerState) == until, nil
	case "capability":
		if capability == "" {
			return false, registry.ErrInvalid
		}
		return current && v.PowerState != registry.PowerUnknown && v.Capabilities[capability].Supported, nil
	case "ready":
		return v.Ready, nil
	case "exec":
		return v.execReady, nil
	case "ssh":
		return v.sshReady, nil
	}
	return false, registry.ErrInvalid
}
