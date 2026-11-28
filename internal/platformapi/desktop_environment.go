package platformapi

import (
	"context"

	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

// desktopEnvironment is a private, one-process Guest request. Desktop results
// and receipts have a separate field containing only the acknowledged revision.
type desktopEnvironment struct {
	Values   map[string]string    `json:"values"`
	Revision environment.Revision `json:"revision"`
}

func (s *Server) desktopLaunchEnvironment(ctx context.Context, binding registry.Binding, supported bool) (*desktopEnvironment, error) {
	resolved, err := s.resolveEnvironment(ctx, binding, nil)
	if err != nil {
		return nil, err
	}
	if !supported {
		if len(resolved.Values) > 0 {
			return nil, &lifecycle.Failure{Code: "DESKTOP_ENVIRONMENT_UNSUPPORTED", Message: "The Guest desktop helper does not support process environment delivery"}
		}
		return nil, nil
	}
	return &desktopEnvironment{Values: resolved.Values, Revision: resolved.Revision}, nil
}

func desktopEnvironmentConfirmed(request *desktopEnvironment, response *environment.Revision) bool {
	return request == nil || response != nil && *response == request.Revision
}
