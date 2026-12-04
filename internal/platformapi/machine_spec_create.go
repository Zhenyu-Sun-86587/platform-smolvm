package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"sandbox-platform/internal/agentauth"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/composio"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/machinespec"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/templates"
)

type machineSpecCreateRequest struct {
	lifecycle.Create
	OwnerPrincipalID string          `json:"owner_principal_id,omitempty"`
	Visibility       string          `json:"visibility,omitempty"`
	FromSnapshot     string          `json:"from_snapshot,omitempty"`
	TeamID           string          `json:"team_id,omitempty"`
	ProductSpec      json.RawMessage `json:"spec,omitempty"`
	GuestAccess      *bool           `json:"guest_access,omitempty"`
}

func (s *Server) resolveMachineSpecCreate(p auth.Principal, input *machineSpecCreateRequest) (*machinespec.Spec, error) {
	if len(input.ProductSpec) == 0 {
		return nil, nil
	}
	spec, err := machinespec.Decode(input.ProductSpec)
	if err != nil {
		return nil, machineSpecError(err)
	}
	create := &input.Create
	create.Isolated, err = machinespec.ResolveIsolation(create.Isolated, spec.Isolated)
	if err != nil {
		return nil, machineSpecError(err)
	}
	spec.Isolated = create.Isolated
	conflict := func(field string) error {
		return fmt.Errorf("%w: %s is already managed by spec", registry.ErrInvalid, field)
	}
	if spec.Base != "" {
		if create.TemplateID != "" {
			return nil, conflict("template_id")
		}
		create.TemplateID = spec.Base
	}
	if spec.Size != nil {
		if spec.Size.CPUs != 0 && create.Resources.CPUs != 0 ||
			spec.Size.Memory != 0 && create.Resources.Memory != 0 ||
			spec.Size.Storage != 0 && create.Resources.Storage != 0 ||
			spec.Size.Overlay != 0 && create.Resources.Overlay != 0 {
			return nil, conflict("resources")
		}
		if spec.Size.CPUs != 0 {
			create.Resources.CPUs = spec.Size.CPUs
		}
		if spec.Size.Memory != 0 {
			create.Resources.Memory = spec.Size.Memory
		}
		if spec.Size.Storage != 0 {
			create.Resources.Storage = spec.Size.Storage
		}
		if spec.Size.Overlay != 0 {
			create.Resources.Overlay = spec.Size.Overlay
		}
	}
	if spec.MemoryForkProfile != "" {
		if create.MemoryForkProfile != "" {
			return nil, conflict("memory_fork_profile")
		}
		create.MemoryForkProfile = spec.MemoryForkProfile
	}
	if spec.LiveComputeGrowth != nil {
		if create.LiveComputeGrowth {
			return nil, conflict("live_compute_growth")
		}
		create.LiveComputeGrowth = *spec.LiveComputeGrowth
	}
	if len(spec.Env) != 0 || len(spec.Secrets) != 0 {
		if err := p.Authorize(auth.ActionAdmin, ""); err != nil {
			return nil, err
		}
		if create.Environment != nil {
			return nil, conflict("environment")
		}

	}
	if len(spec.Connections) != 0 || len(spec.Agents) != 0 {
		if err := p.Authorize(auth.ActionManage, ""); err != nil {
			return nil, err
		}
		if spec.Isolated != nil && *spec.Isolated {
			return nil, conflict("isolated machines cannot use personal app connections or agent accounts")
		}
	}
	if len(spec.Networks) != 0 {
		if err := p.Authorize(auth.ActionAdmin, ""); err != nil {
			return nil, err
		}
	}
	if policy := machineSpecLifecyclePatch(machinespec.Spec{}, spec, nil); policy != nil {
		if create.LifecyclePolicy != nil || create.IdlePolicy != nil {
			return nil, conflict("lifecycle_policy")
		}
		create.LifecyclePolicy = policy
	}
	return &spec, nil
}

func completeMachineSpecCreate(input lifecycle.Create, product *machinespec.Spec, boot rt.BootMode, guestRelease string) (json.RawMessage, error) {
	if product == nil {
		return nil, nil
	}
	if len(product.Packages) != 0 && guestRelease == "" {
		return nil, fmt.Errorf("%w: packages require a template with the Guest Task Manager", registry.ErrInvalid)
	}
	if boot != rt.BootSystem && (len(product.Networks) != 0 || product.AutoSuspend != nil || product.AutoHibernate != nil || product.IdleIgnoreOutbound != nil) {
		return nil, fmt.Errorf("%w: Networks and Spec lifecycle options require a managed System machine", registry.ErrInvalid)
	}
	if (len(product.Connections) != 0 || len(product.Agents) != 0) && (boot != rt.BootSystem || guestRelease == "") {
		return nil, fmt.Errorf("%w: Spec app connections and agent accounts require a managed System template", registry.ErrInvalid)
	}
	spec := *product
	spec.Base = input.TemplateID
	spec.Size = &machinespec.Size{CPUs: input.Resources.CPUs, Memory: input.Resources.Memory, Storage: input.Resources.Storage, Overlay: input.Resources.Overlay}
	spec.MemoryForkProfile = input.MemoryForkProfile
	if input.LiveComputeGrowth {
		spec.LiveComputeGrowth = &input.LiveComputeGrowth
	}
	return lifecycle.JSON(spec), nil
}

// Resolve catalog names together with the launch defaults after the existing
// create Operation has checked for a replay.
func (s *Server) createMachineSpecDefaults(p auth.Principal, input lifecycle.Create, boot templates.Spec, implicitBoot rt.BootMode, managed bool, spec *machinespec.Spec) func(context.Context, *sql.Tx) (json.RawMessage, json.RawMessage, error) {
	return func(ctx context.Context, tx *sql.Tx) (json.RawMessage, json.RawMessage, error) {
		resolved := input
		if spec != nil && (len(spec.Env) != 0 || len(spec.Secrets) != 0) {
			config, err := s.specEnvironment(ctx, p, environment.Configuration{}, machinespec.Spec{}, *spec)
			if err != nil {
				return nil, nil, machineSpecError(err)
			}
			resolved.Environment = &config
		}
		return s.createDefaults(resolved, boot, implicitBoot, managed, true, p.OrganizationID)(ctx, tx)
	}
}

// Bind personal dependencies inside create admission so failing one leaves
// neither a machine nor any partial bindings.
func (s *Server) bindMachineSpecAccounts(ctx context.Context, tx *sql.Tx, p auth.Principal, machine string, spec *machinespec.Spec) error {
	for _, toolkit := range slices.Sorted(maps.Keys(spec.Connections)) {
		selector := spec.Connections[toolkit]
		if _, err := s.automation.accounts.BindMachineSelectorTx(composio.WithOrganization(ctx, p.OrganizationID, false), tx, p.ID, machine, toolkit, selector); err != nil {
			return composioError(err)
		}
	}
	for _, provider := range spec.Agents {
		if !slices.Contains(agentauth.Providers, provider) {
			return fmt.Errorf("%w: unsupported agent account %q", registry.ErrInvalid, provider)
		}
		var connected bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_accounts
			WHERE organization_id=? AND principal_id=? AND provider=? AND secret IS NOT NULL AND (expires_at=0 OR expires_at>?))`,
			p.OrganizationID, p.ID, provider, time.Now().Unix()).Scan(&connected)
		if err != nil {
			return err
		}
		if !connected {
			return &lifecycle.Failure{Code: "AGENT_ACCOUNT_UNAVAILABLE", Message: "Connect your " + provider + " agent account before selecting it in this machine Spec"}
		}
	}
	return nil
}
