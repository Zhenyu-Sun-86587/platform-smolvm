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

const (
	defaultCreateCPUs      = 2
	defaultCreateMemoryMiB = 4096
)

// Both management and delegated Guest creation use the same route checks
// and reserve remote capacity inside the operation acceptance transaction.
func (s *Server) prepareSystemCreate(ctx context.Context, input *lifecycle.Create, accept *registry.AcceptRequest, tpl registry.Template, boot templates.Spec) error {
	if err := s.preparePlacement(input, accept, tpl.ImageDigest); err != nil {
		return err
	}
	accept.ClaimWarm = s.ClaimWarmCreate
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
	if route.Owner() == rt.LocalWorkerID && tpl.RootDiskBytes == 0 {
		binding := registry.Binding{WorkerID: route.Owner(), RuntimeInstanceID: route.InstanceID, RuntimeBundleID: route.BundleID}
		size, err := s.templateDiskBytes(ctx, &binding, tpl.ImageDigest, boot.RootGenerationID)
		if err != nil {
			return err
		}
		if size > 0 {
			accept.OnAccepted = func(ctx context.Context, tx *sql.Tx, _ registry.Operation) error {
				_, err := tx.ExecContext(ctx, "UPDATE templates SET root_disk_bytes=? WHERE id=? AND image_digest=? AND root_disk_bytes IS NULL", size, tpl.ID, tpl.ImageDigest)
				return err
			}
		}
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
func (s *Server) createDefaults(input lifecycle.Create, boot templates.Spec, implicitBoot rt.BootMode, managed, useDefaultNetwork bool, organization ...string) func(context.Context, *sql.Tx) (json.RawMessage, json.RawMessage, error) {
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
		var org registry.OrganizationDefaults
		if len(organization) != 0 {
			org, err = registry.OrganizationDefaultsTx(ctx, tx, organization[0])
			if err != nil {
				return nil, nil, err
			}
		}
		if resolved.Resources.CPUs == 0 {
			resolved.Resources.CPUs = defaultCreateCPUs
			if org.CPUCount != nil {
				resolved.Resources.CPUs = *org.CPUCount
			}
		}
		if resolved.Resources.Memory == 0 {
			resolved.Resources.Memory = defaultCreateMemoryMiB
			if org.MemoryMiB != nil {
				resolved.Resources.Memory = *org.MemoryMiB
			}
		}
		if boot.BootMode == rt.BootSystem {
			if err := resolved.ValidateSystemCreate(); err != nil {
				return nil, nil, err
			}
		}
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
				resolved.Network, err = s.systemNetwork(input, defaults, templates.HasDesktop(boot.DesktopProfile))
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

func (s *Server) systemNetwork(input lifecycle.Create, defaults settings, desktop bool) (*rt.LaunchNetwork, error) {
	if input.Placement != nil || s.remoteRuntime(input.RuntimeInstanceID) {
		if input.Network == nil && defaults.NetworkID == "" && defaults.NetworkMode == "" {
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
	return s.LocalSystemNetwork(input.RuntimeInstanceID, input.Network, defaults.NetworkID, defaults.NetworkMode, desktop)
}
