package environment

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"sandbox-platform/internal/registry"
)

type Change struct {
	Reference
	Action            string
	Target            string
	Value             string
	Version           int64
	CreateOnly        bool
	HostBound         *HostBoundOptions
	PreserveHostBound bool
}

type ChangeResult struct {
	Revision int64  `json:"revision"`
	Name     string `json:"name"`
	Scope    string `json:"scope"`
	From     string `json:"from_scope,omitempty"`
	Kind     string `json:"kind"`
	Version  int64  `json:"version"`
	Updated  int    `json:"updated_machine_bindings,omitempty"`
	Status   string `json:"status"`
}

func (s Store) Change(ctx context.Context, tx *sql.Tx, expected int64, change Change) (ChangeResult, error) {
	var current int64
	if err := tx.QueryRowContext(ctx, "SELECT coalesce((SELECT revision FROM environment_catalog WHERE organization_id=?),1)", s.OrganizationID).Scan(&current); err != nil {
		return ChangeResult{}, err
	}
	if current != expected {
		return ChangeResult{}, registry.ErrRevision
	}
	if !ValidName(change.Name) || !ValidKind(change.Kind) || !ValidScope(change.Scope) || change.Version < 0 {
		return ChangeResult{}, registry.ErrInvalid
	}
	oldKind, oldVersion, err := readEntryIdentity(ctx, tx, s.OrganizationID, change.Scope, change.Name)
	if err != nil {
		return ChangeResult{}, err
	}
	if oldKind != "" && oldKind != change.Kind {
		return ChangeResult{}, registry.ErrConflict
	}
	if change.CreateOnly && oldKind != "" {
		return ChangeResult{}, registry.ErrConflict
	}
	if change.Version != 0 && change.Version != oldVersion {
		return ChangeResult{}, registry.ErrRevision
	}
	if change.PreserveHostBound {
		if change.Kind != Secret || change.Action != "set" {
			return ChangeResult{}, registry.ErrInvalid
		}
		change.HostBound, err = inheritHostBound(ctx, tx, s.OrganizationID, change.Reference, change.HostBound)
		if err != nil {
			return ChangeResult{}, err
		}
	}
	if change.HostBound != nil {
		if change.Kind != Secret || change.Action != "set" {
			return ChangeResult{}, registry.ErrInvalid
		}
		options, err := CanonicalHostBoundOptions(change.HostBound.Domains, change.HostBound.ReplaceIn)
		if err != nil {
			return ChangeResult{}, err
		}
		if len(options.Domains) != 0 {
			if change.Value == "" {
				return ChangeResult{}, registry.ErrInvalid
			}
			available, err := HostBoundSchemaAvailable(ctx, tx)
			if err != nil {
				return ChangeResult{}, err
			}
			if !available {
				return ChangeResult{}, ErrHostBoundTransport
			}
		}
		change.HostBound = &options
	}
	next := current + 1
	result := ChangeResult{Revision: next, Kind: change.Kind, Name: change.Name, Scope: change.Scope, Version: oldVersion, Status: "active"}
	switch change.Action {
	case "set":
		if err := ValidateEntry(change.Reference, change.Value); err != nil {
			return ChangeResult{}, err
		}
		var value, ref any
		if change.Kind == Secret {
			raw := []byte(change.Value)
			sealedRef, err := s.Secrets.PutVersion(next, raw)
			clear(raw)
			if err != nil {
				return ChangeResult{}, fmt.Errorf("%w: could not seal value", ErrUnavailable)
			}
			ref = sealedRef.SecretRef
		} else {
			value = change.Value
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO environment_entries(organization_id,scope,name,kind,value,secret_ref,version,updated_at)
			VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(organization_id,scope,name) DO UPDATE SET value=excluded.value,
			secret_ref=excluded.secret_ref,version=excluded.version,updated_at=excluded.updated_at`,
			s.OrganizationID, change.Scope, change.Name, change.Kind, value, ref, next, time.Now().UTC().UnixMilli())
		if err == nil && change.Kind == Secret {
			err = writeHostBound(ctx, tx, s.OrganizationID, change.Reference, change.HostBound)
		}
		result.Version = next
	case "remove":
		if oldKind == "" {
			return ChangeResult{}, registry.ErrNotFound
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM environment_entries WHERE organization_id=? AND scope=? AND name=?", s.OrganizationID, change.Scope, change.Name)
		result.Status = "removed"
	case "move":
		if !ValidScope(change.Target) || change.Target == change.Scope {
			return ChangeResult{}, registry.ErrInvalid
		}
		if oldKind == "" {
			return ChangeResult{}, registry.ErrNotFound
		}
		target, _, err := readEntryIdentity(ctx, tx, s.OrganizationID, change.Target, change.Name)
		if err != nil {
			return ChangeResult{}, err
		}
		if target != "" {
			return ChangeResult{}, registry.ErrConflict
		}
		if _, err = tx.ExecContext(ctx, "UPDATE environment_entries SET scope=?,updated_at=? WHERE organization_id=? AND scope=? AND name=?",
			change.Target, time.Now().UTC().UnixMilli(), s.OrganizationID, change.Scope, change.Name); err != nil {
			return ChangeResult{}, err
		}
		count, err := moveBindings(ctx, tx, s.OrganizationID, change.Reference, change.Target)
		if err != nil {
			return ChangeResult{}, err
		}
		result.From, result.Scope, result.Updated = change.Scope, change.Target, count
	default:
		return ChangeResult{}, registry.ErrInvalid
	}
	if err != nil {
		return ChangeResult{}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO environment_catalog(organization_id,revision) VALUES(?,?) ON CONFLICT(organization_id) DO UPDATE SET revision=excluded.revision`, s.OrganizationID, next)
	return result, err
}

func readEntryIdentity(ctx context.Context, tx *sql.Tx, organizationID, scope, name string) (string, int64, error) {
	var kind string
	var version int64
	err := tx.QueryRowContext(ctx, "SELECT kind,version FROM environment_entries WHERE organization_id=? AND scope=? AND name=?", organizationID, scope, name).Scan(&kind, &version)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return kind, version, err
}

func moveBindings(ctx context.Context, tx *sql.Tx, organizationID string, ref Reference, target string) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT m.id,json_extract(m.spec_json,'$.environment') FROM machines m
		LEFT JOIN machine_ownership o ON o.machine_id=m.id
		WHERE coalesce(o.organization_id,'')=? AND m.deleted_at IS NULL AND EXISTS (SELECT 1 FROM json_each(spec_json,'$.environment.bindings')
		WHERE json_extract(value,'$.name')=? AND json_extract(value,'$.kind')=? AND json_extract(value,'$.scope')=?)`,
		organizationID, ref.Name, ref.Kind, ref.Scope)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	pending := map[string]Configuration{}
	count := 0
	for rows.Next() {
		var id string
		var raw []byte
		var config Configuration
		if err := rows.Scan(&id, &raw); err != nil {
			return 0, err
		}
		if err := json.Unmarshal(raw, &config); err != nil {
			return 0, err
		}
		for key, binding := range config.Bindings {
			if binding == ref {
				binding.Scope = target
				config.Bindings[key] = binding
				count++
			}
		}
		config.Revision = max(1, config.Revision) + 1
		pending[id] = config
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for id, config := range pending {
		if err := writeConfiguration(ctx, tx, id, config); err != nil {
			return 0, err
		}
	}
	return count, nil
}
