package platformapi

import (
	"fmt"
	"net/http"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/machinespec"
	"sandbox-platform/internal/registry"
)

func (s *Server) registerMachineSpecYAMLRoutes() {
	s.route("POST /v1/machine-spec/yaml", s.validateMachineSpecYAML)
	s.route("GET /v1/machines/{machine}/spec/yaml", s.exportMachineSpecYAML)
}

func (s *Server) validateMachineSpecYAML(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	if err := p.Authorize(auth.ActionRead, p.Scope.MachineID); err != nil {
		return err
	}
	mode := r.URL.Query().Get("mode")
	if mode != "" && mode != "spec" && mode != "patch" {
		return fmt.Errorf("%w: YAML mode must be spec or patch", registry.ErrInvalid)
	}
	raw, err := machinespec.DecodeYAML(r.Body)
	if err != nil {
		return fmt.Errorf("%w: %s", registry.ErrInvalid, err)
	}
	if mode == "patch" {
		if err := machinespec.ValidatePatch(raw); err != nil {
			return fmt.Errorf("%w: %s", registry.ErrInvalid, err)
		}
	} else if _, err := machinespec.Decode(raw); err != nil {
		return fmt.Errorf("%w: %s", registry.ErrInvalid, err)
	}
	return write(w, http.StatusOK, raw)
}

func (s *Server) exportMachineSpecYAML(w http.ResponseWriter, r *http.Request, p auth.Principal) error {
	machine := r.PathValue("machine")
	if err := p.Authorize(auth.ActionRead, machine); err != nil {
		return err
	}
	version := r.URL.Query().Get("view")
	if version != "" && version != "current" && version != "created" {
		return fmt.Errorf("%w: Spec view must be current or created", registry.ErrInvalid)
	}
	view, err := s.DB.GetMachineSpec(r.Context(), machine)
	if err != nil {
		return err
	}
	spec := view.Current
	if version == "created" {
		if view.Created == nil {
			return fmt.Errorf("%w: machine has no recorded creation Spec", registry.ErrNotFound)
		}
		spec = *view.Created
	}
	body, err := machinespec.ExportYAML(spec)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("Content-Disposition", "attachment; filename=machine-spec.yaml")
	_, err = w.Write(body)
	return err
}
