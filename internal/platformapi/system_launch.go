package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/templates"
)

// Both management and delegated Guest creation use the same route checks
// and reserve remote capacity inside the operation acceptance transaction.
func (s *Server) prepareSystemCreate(ctx context.Context, input *lifecycle.Create, accept *registry.AcceptRequest, digest string) error {
	if err := s.preparePlacement(input, accept, digest); err != nil {
		return err
	}
	if len(s.Config.WarmPool) != 0 {
		accept.ClaimWarm = s.ClaimWarmCreate
	}
	accept.PreferKernelCow = input.MemoryForkProfile == "" && !input.LiveComputeGrowth
	if accept.Placement != nil {
		return nil
	}
	if input.RuntimeInstanceID == "" {
		return rt.SystemBootUnavailable(true)
	}
	route, err := s.DB.GetRuntimeRoute(ctx, input.RuntimeInstanceID)
	if errors.Is(err, rt.ErrUnsupported) {
		accept.AdmitRuntime = func(rt.BundleRoute, string) error { return rt.SystemBootUnavailable(false) }
		return nil
	}
	if err != nil {
		return err
	}
	profiles, admission := s.SystemLaunchCapabilities(ctx, route)
	if admission == nil && !profiles.Boot.Supported {
		admission = &rt.CapabilityError{Capability: rt.SystemBootCapability, Status: profiles.Boot}
	}
	accept.PreferKernelCow = accept.PreferKernelCow && profiles.KernelCow.Supported
	if admission == nil && input.MemoryForkProfile == rt.KernelCowProfile && !profiles.KernelCow.Supported {
		admission = &rt.CapabilityError{Capability: rt.KernelCowLaunchCapability, Status: profiles.KernelCow}
	}
	// Check the exact accepted route without I/O inside the writer transaction.
	// The registry returns a matching idempotent replay before consulting this preflight.
	accept.AdmitRuntime = func(accepted rt.BundleRoute, _ string) error {
		if accepted != route {
			return rt.SystemBootUnavailable(false)
		}
		return admission
	}
	return nil
}

// Resolve operator defaults under the registry writer transaction. The
// idempotency check precedes this callback, including on a recovered request.
func (s *Server) createDefaults(input lifecycle.Create, boot templates.Spec, implicitBoot rt.BootMode, managed, useDefaultNetwork bool) func(context.Context, *sql.Tx) (json.RawMessage, json.RawMessage, error) {
	return func(ctx context.Context, tx *sql.Tx) (json.RawMessage, json.RawMessage, error) {
		defaults, err := s.readSettings(ctx, tx)
		if err != nil {
			return nil, nil, err
		}
		if defaults.BootMode == "" {
			defaults.BootMode = implicitBoot
		}
		if implicitBoot != "" && defaults.BootMode != boot.BootMode {
			return nil, nil, errors.Join(registry.ErrInvalid, errors.New("the selected template cannot use the default boot mode"))
		}
		resolved := input
		if input.Environment != nil {
			config := *input.Environment
			if config.Revision != 0 {
				return nil, nil, registry.ErrInvalid
			}
			config.Revision = 1
			if err := config.Validate(); err != nil {
				return nil, nil, environmentError(err)
			}
			resolved.Environment = &config
		}
		resolved.BootMode = boot.BootMode
		idle := lifecycle.IdlePolicy{}
		if boot.BootMode == rt.BootSystem {
			if useDefaultNetwork || input.Network != nil {
				resolved.Network, err = s.systemNetwork(input, defaults)
				if err != nil {
					return nil, nil, errors.Join(registry.ErrInvalid, err)
				}
			}
		} else {
			idle = lifecycle.IdlePolicy{Enabled: managed, Timeout: defaults.IdleSeconds}
		}
		return lifecycle.JSON(resolved), lifecycle.JSON(idle), nil
	}
}

func (s *Server) systemNetwork(input lifecycle.Create, defaults settings) (*rt.LaunchNetwork, error) {
	if input.Placement != nil || s.remoteRuntime(input.RuntimeInstanceID) {
		if input.Network == nil && defaults.NetworkID == "" {
			return nil, nil
		}
		network := rt.LaunchNetwork{NetworkID: defaults.NetworkID, Mode: defaults.NetworkMode}
		if input.Network != nil {
			if input.Network.NetworkID != "" {
				network.NetworkID = input.Network.NetworkID
			}
			if input.Network.Mode != "" {
				network.Mode = input.Network.Mode
			}
		}
		return &network, nil
	}
	for _, route := range s.Config.Runtime.Custom {
		if route.InstanceID != input.RuntimeInstanceID {
			continue
		}
		if defaults.NetworkID != "" {
			route.DefaultNetworkID = defaults.NetworkID
		}
		selection := input.Network
		if defaults.NetworkMode != "" && (selection != nil || route.DefaultNetworkID != "") {
			resolved := rt.LaunchNetwork{Mode: defaults.NetworkMode}
			if selection != nil {
				resolved.NetworkID = selection.NetworkID
				if selection.Mode != "" {
					resolved.Mode = selection.Mode
				}
			}
			selection = &resolved
		}
		return route.ResolvePrivateNetwork(selection)
	}
	if input.Network != nil {
		return nil, registry.ErrInvalid
	}
	return nil, nil
}
