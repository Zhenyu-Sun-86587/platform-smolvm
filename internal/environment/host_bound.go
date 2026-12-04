package environment

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	"sandbox-platform/internal/hostbound"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/sealed"
)

type HostBoundOptions struct {
	Domains   []string `json:"domains"`
	ReplaceIn []string `json:"replace_in"`
}

// HostBoundReference is resolved only by the execution-scoped network
// delivery path. The regular environment carries its opaque placeholder.
type HostBoundReference struct {
	Ref         sealed.Ref
	Placeholder string
	HostBoundOptions
}

func CanonicalHostBoundOptions(domains, parts []string) (HostBoundOptions, error) {
	if len(domains) > 32 || len(parts) > 3 || len(domains) == 0 && len(parts) != 0 {
		return HostBoundOptions{}, registry.ErrInvalid
	}
	result := HostBoundOptions{Domains: make([]string, 0, len(domains))}
	for _, input := range domains {
		for _, c := range input {
			if c > 127 {
				return HostBoundOptions{}, registry.ErrInvalid
			}
		}
		host := strings.ToLower(strings.TrimSuffix(input, "."))
		if !hostbound.ValidHostPattern(host) {
			return HostBoundOptions{}, registry.ErrInvalid
		}
		result.Domains = append(result.Domains, host)
	}
	slices.Sort(result.Domains)
	result.Domains = slices.Compact(result.Domains)
	if len(result.Domains) == 0 {
		return result, nil
	}
	if len(parts) == 0 {
		parts = []string{"body", "headers", "url"}
	}
	for _, part := range parts {
		switch part {
		case "body", "headers", "url":
			result.ReplaceIn = append(result.ReplaceIn, part)
		default:
			return HostBoundOptions{}, registry.ErrInvalid
		}
	}
	slices.Sort(result.ReplaceIn)
	result.ReplaceIn = slices.Compact(result.ReplaceIn)
	return result, nil
}

type hostBoundQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// HostBoundSchemaAvailable lets earlier product schemas continue to resolve
// ordinary environment entries while Main registers this domain migration.
func HostBoundSchemaAvailable(ctx context.Context, db hostBoundQuery) (bool, error) {
	var present bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema
		WHERE type='table' AND name='host_bound_secret_options')`).Scan(&present)
	return present, err
}

func writeHostBound(ctx context.Context, tx *sql.Tx, organizationID string, ref Reference, options *HostBoundOptions) error {
	present, err := HostBoundSchemaAvailable(ctx, tx)
	if err != nil {
		return err
	}
	if !present {
		if options != nil && len(options.Domains) != 0 {
			return ErrHostBoundTransport
		}
		return nil
	}
	if options == nil || len(options.Domains) == 0 {
		_, err = tx.ExecContext(ctx, `DELETE FROM host_bound_secret_options WHERE organization_id=? AND scope=? AND name=?`, organizationID, ref.Scope, ref.Name)
		return err
	}
	var id [32]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	domains, err := json.Marshal(options.Domains)
	if err != nil {
		return err
	}
	parts, err := json.Marshal(options.ReplaceIn)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO host_bound_secret_options(organization_id,scope,name,placeholder,domains_json,parts_json)
		VALUES(?,?,?,?,?,?) ON CONFLICT(organization_id,scope,name) DO UPDATE SET domains_json=excluded.domains_json,parts_json=excluded.parts_json`,
		organizationID, ref.Scope, ref.Name, "SMOLVM_SECRET_"+hex.EncodeToString(id[:]), string(domains), string(parts))
	return err
}

// inheritHostBound merges rotation options in the catalog transaction. A nil
// field inherits while an explicit empty list resets that field.
func inheritHostBound(ctx context.Context, tx *sql.Tx, organizationID string, ref Reference, options *HostBoundOptions) (*HostBoundOptions, error) {
	var next HostBoundOptions
	if options != nil {
		next = *options
	}
	if next.Domains != nil && len(next.Domains) == 0 {
		return &next, nil
	}
	present, err := HostBoundSchemaAvailable(ctx, tx)
	if err != nil {
		return nil, err
	}
	var domains, parts string
	if present {
		err = tx.QueryRowContext(ctx, `SELECT domains_json,parts_json FROM host_bound_secret_options WHERE organization_id=? AND scope=? AND name=?`,
			organizationID, ref.Scope, ref.Name).Scan(&domains, &parts)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
	}
	if domains != "" && next.Domains == nil {
		if err := json.Unmarshal([]byte(domains), &next.Domains); err != nil {
			return nil, err
		}
	}
	if parts != "" && next.ReplaceIn == nil {
		if err := json.Unmarshal([]byte(parts), &next.ReplaceIn); err != nil {
			return nil, err
		}
	}
	return &next, nil
}
