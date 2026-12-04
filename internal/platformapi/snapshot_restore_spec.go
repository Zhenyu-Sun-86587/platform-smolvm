package platformapi

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/machinespec"
	"sandbox-platform/internal/registry"
)

func (s *Server) mergeRestoreMachineSpec(ctx context.Context, p auth.Principal, input copyRequest,
	template string, captured json.RawMessage, vm bool) (json.RawMessage, error) {
	if len(input.Spec) == 0 {
		return captured, nil
	}
	override, err := machinespec.Decode(input.Spec)
	if err != nil {
		return nil, machineSpecError(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(input.Spec, &fields); err != nil {
		return nil, err
	}
	for field := range fields {
		switch field {
		case "version", "labels", "env", "networks", "isolated":
		default:
			return nil, fmt.Errorf("%w: spec.%s cannot be changed at restore", registry.ErrInvalid, field)
		}
	}
	if fields["networks"] != nil && !vm {
		return nil, fmt.Errorf("%w: spec.networks requires a full VM restore", registry.ErrInvalid)
	}
	if fields["env"] != nil || fields["networks"] != nil {
		if err := p.Authorize(auth.ActionAdmin, ""); err != nil {
			return nil, err
		}
	}
	isolation, err := machinespec.ResolveIsolation(input.Isolated, override.Isolated)
	if err != nil {
		return nil, machineSpecError(err)
	}

	// Keep the captured launch document intact outside the product Spec and
	// its environment projection, including settings this API does not own.
	var launch map[string]json.RawMessage
	if err := json.Unmarshal(captured, &launch); err != nil {
		return nil, err
	}
	product := registry.MachineSpecCapture{Spec: machinespec.Spec{Version: machinespec.Version, Base: template}}
	if raw := launch["product_spec_capture"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &product); err != nil {
			return nil, err
		}
	}
	current := product.Spec
	next := product.Spec
	if len(override.Labels) != 0 {
		next.Labels = make(map[string]string, len(current.Labels)+len(override.Labels))
		maps.Copy(next.Labels, current.Labels)
		maps.Copy(next.Labels, override.Labels)
	}
	if len(override.Env) != 0 {
		next.Env = make(map[string]string, len(current.Env)+len(override.Env))
		next.Secrets = maps.Clone(current.Secrets)
		maps.Copy(next.Env, current.Env)
		maps.Copy(next.Env, override.Env)
		for key := range override.Env {
			delete(next.Secrets, key)
		}
		config, err := environment.FromSpec(captured)
		if err != nil {
			return nil, err
		}
		if config == nil {
			config = &environment.Configuration{Revision: 1}
		}
		updated, err := s.specEnvironment(ctx, p, *config, current, next)
		if err != nil {
			return nil, machineSpecError(err)
		}
		updated.Revision = 1
		launch["environment"], err = json.Marshal(updated)
		if err != nil {
			return nil, err
		}
	}
	if fields["networks"] != nil {
		next.Networks = override.Networks
	}
	if isolation != nil && (next.Isolated == nil || !*next.Isolated) {
		next.Isolated = isolation
	}
	product.Spec = next
	if err := product.Validate(); err != nil {
		return nil, machineSpecError(err)
	}
	launch["product_spec_capture"], err = json.Marshal(product)
	if err != nil {
		return nil, err
	}
	return json.Marshal(launch)
}
