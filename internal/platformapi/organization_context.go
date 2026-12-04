package platformapi

import (
	"errors"
	"net/http"
	"strings"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
)

const OrganizationHeader = "X-Sandbox-Organization"

func (s *Server) currentOrganization(r *http.Request, p auth.Principal) (auth.Principal, error) {
	requested := r.Header.Values(OrganizationHeader)
	if len(requested) > 1 || len(requested) == 1 && (requested[0] == "" || strings.TrimSpace(requested[0]) != requested[0]) {
		return p, registry.ErrInvalid
	}
	var id string
	if len(requested) == 1 {
		id = requested[0]
	}
	ctx := r.Context()
	if p.OrganizationKey {
		if id != "" && id != p.OrganizationID {
			return p, auth.ErrForbidden
		}
	} else {
		org, err := s.DB.CurrentOrganization(ctx, p.ID, p.CredentialID, id)
		if errors.Is(err, registry.ErrNotFound) && id != "" {
			return p, auth.ErrForbidden
		}
		if err != nil && !errors.Is(err, registry.ErrNotFound) {
			return p, err
		}
		p.OrganizationID, p.OrganizationRole = org.ID, org.Role
	}
	viewer := p.ID
	if p.OrganizationKey {
		viewer = ""
	}
	organizationID := p.OrganizationID
	p.MachineAccess = func(machineID string) error {
		visible, err := s.DB.MachineVisible(ctx, machineID, organizationID, viewer)
		if err != nil {
			return err
		}
		if !visible {
			return registry.ErrNotFound
		}
		return nil
	}
	return p, nil
}
