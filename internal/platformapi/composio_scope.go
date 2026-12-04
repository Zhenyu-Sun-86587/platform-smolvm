package platformapi

import (
	"context"
	"errors"

	"sandbox-platform/internal/composio"
	"sandbox-platform/internal/registry"
)

func (s *Server) machineComposioScope(ctx context.Context, machine string) (context.Context, registry.MachineOwnership, error) {
	ownership, err := s.DB.MachineOwnership(ctx, machine)
	if errors.Is(err, registry.ErrNotFound) {
		return composio.WithOrganization(ctx, "", false), ownership, nil
	}
	if err != nil {
		return ctx, ownership, err
	}
	return composio.WithOrganization(ctx, ownership.OrganizationID, ownership.Visibility == registry.MachineShared), ownership, nil
}
