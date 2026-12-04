package environment

import (
	"context"
	"fmt"
	"sort"

	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/sealed"
)

// resolveReferences overlays machine literals and explicit bindings on global
// defaults. Reading this plan never opens sealed material.
func resolveReferences(catalog Catalog, config Configuration) map[string]Entry {
	references := make(map[Reference]Entry, len(catalog.Items))
	effective := make(map[string]Entry)
	for _, entry := range catalog.Items {
		references[Reference{Kind: entry.Kind, Name: entry.Name, Scope: entry.Scope}] = entry
		if entry.Scope == Global {
			effective[entry.Name] = entry
		}
	}
	for key, value := range config.Env {
		effective[key] = Entry{Kind: Env, Name: key, Scope: "machine", Value: &value, Version: config.Revision, Status: "active"}
	}
	for key, ref := range config.Bindings {
		entry, found := references[ref]
		if !found {
			entry = Entry{Kind: ref.Kind, Name: ref.Name, Scope: ref.Scope, Status: "missing"}
		}
		effective[key] = entry
	}
	return effective
}

func machineView(machine string, catalog Catalog, config Configuration) MachineView {
	result := MachineView{
		MachineID: machine, Revision: Revision{Catalog: catalog.Revision, Machine: config.Revision},
		Configuration: config, Effective: []BindingStatus{}, AppliesTo: "new_processes",
		Consumers: []string{"boot", "exec", "task", "managed_ssh", "desktop"},
	}
	for key, entry := range resolveReferences(catalog, config) {
		delivery := ""
		if entry.HostBoundOptions != nil {
			delivery = "host_bound"
		}
		result.Effective = append(result.Effective, BindingStatus{
			Reference: Reference{Kind: entry.Kind, Name: entry.Name, Scope: entry.Scope},
			Variable:  key, Status: entry.Status, Version: entry.Version, Delivery: delivery,
		})
	}
	sort.Slice(result.Effective, func(i, j int) bool { return result.Effective[i].Variable < result.Effective[j].Variable })
	return result
}

// Resolve honors the existing Exec/Task override map after the inherited Spec.
// It opens only selected sealed values, outside the catalog read transaction.
func (s Store) Resolve(ctx context.Context, machine string, overrides map[string]string) (Resolved, error) {
	if err := ValidateOverrides(overrides); err != nil {
		return Resolved{}, err
	}
	catalog, config, err := s.readMachine(ctx, machine)
	if err != nil {
		return Resolved{}, err
	}
	effective := resolveReferences(catalog, config)
	var result Resolved
	if len(effective) > 0 || len(overrides) > 0 {
		result.Values = make(map[string]string, len(effective)+len(overrides))
	}
	result.Revision = Revision{Catalog: catalog.Revision, Machine: config.Revision}
	result.HostBound = hostBoundReferences(effective)
	for key, value := range overrides {
		delete(effective, key)
		result.Values[key] = value
	}
	for key, entry := range effective {
		if entry.Status == "missing" {
			if catalog.organizationScoped {
				continue
			}
			return Resolved{}, fmt.Errorf("%w: %s (%s %s/%s)", ErrMissing, key, entry.Kind, entry.Scope, entry.Name)
		}
		if entry.Kind == Env && entry.Value != nil {
			result.Values[key] = *entry.Value
			continue
		}
		if entry.HostBoundOptions != nil {
			result.Values[key] = entry.placeholder
			continue
		}
		raw, err := s.Secrets.Open(sealed.Ref{SecretRef: entry.SecretRef, Version: entry.Version})
		if err != nil {
			return Resolved{}, fmt.Errorf("%w: %s (%s/%s)", ErrUnavailable, key, entry.Scope, entry.Name)
		}
		result.Values[key] = string(raw)
		clear(raw)
	}
	if len(effective) > 0 {
		var total int
		for key, value := range result.Values {
			total += len(key) + len(value) + 2
		}
		if total > 256<<10 {
			return Resolved{}, fmt.Errorf("%w: effective environment exceeds 256 KiB", registry.ErrInvalid)
		}
	}
	return result, nil
}

// HostBoundPlan reads the current versioned references without decrypting the
// rest of the environment or binding them to a process override map.
func (s Store) HostBoundPlan(ctx context.Context, machine string) (Revision, []HostBoundReference, error) {
	catalog, config, err := s.readMachine(ctx, machine)
	if err != nil {
		return Revision{}, nil, err
	}
	return Revision{Catalog: catalog.Revision, Machine: config.Revision}, hostBoundReferences(resolveReferences(catalog, config)), nil
}

func hostBoundReferences(effective map[string]Entry) []HostBoundReference {
	var bindings []HostBoundReference
	seen := make(map[string]bool)
	for _, entry := range effective {
		if entry.HostBoundOptions == nil || seen[entry.placeholder] {
			continue
		}
		seen[entry.placeholder] = true
		bindings = append(bindings, HostBoundReference{
			Ref: sealed.Ref{SecretRef: entry.SecretRef, Version: entry.Version}, Placeholder: entry.placeholder,
			HostBoundOptions: *entry.HostBoundOptions,
		})
	}
	sort.Slice(bindings, func(i, j int) bool { return bindings[i].Placeholder < bindings[j].Placeholder })
	return bindings
}
