// Package environment stores public environment metadata and resolves values for
// process launches. Machine configuration lives in the inherited product Spec.
package environment

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/sealed"
)

const (
	Global     = "global"
	Unattached = "unattached"
	Env        = "env"
	Secret     = "secret"
	MaxValue   = 32 << 10
)

var (
	namePattern           = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	ErrReserved           = errors.New("reserved environment variable")
	ErrMissing            = errors.New("environment binding reference is missing")
	ErrUnavailable        = errors.New("sealed environment value is unavailable")
	ErrHostBoundTransport = errors.New("the host-bound secret delivery capability is unavailable")
)

type Store struct {
	DB             *registry.Store
	Secrets        *sealed.Store
	OrganizationID string
}

func New(db *registry.Store, stateDir string) Store {
	return Store{DB: db, Secrets: sealed.New(stateDir)}
}

// Revision compares the machine configuration and installation catalog
// separately. Catalog changes may affect the next process on any machine.
type Revision struct {
	Catalog int64 `json:"catalog"`
	Machine int64 `json:"machine"`
}

type Entry struct {
	*HostBoundOptions
	Kind        string    `json:"kind"`
	Name        string    `json:"name"`
	Scope       string    `json:"scope"`
	Value       *string   `json:"value,omitempty"`
	SecretRef   string    `json:"secret_ref,omitempty"`
	Version     int64     `json:"version"`
	Status      string    `json:"status"`
	UpdatedAt   time.Time `json:"updated_at"`
	placeholder string
}

type Catalog struct {
	Revision int64   `json:"revision"`
	Items    []Entry `json:"items"`
}

type Reference struct {
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Scope string `json:"scope"`
}

type Configuration struct {
	Revision int64                `json:"revision"`
	Env      map[string]string    `json:"env,omitempty"`
	Bindings map[string]Reference `json:"bindings,omitempty"`
}

type BindingStatus struct {
	Reference
	Variable string `json:"variable"`
	Status   string `json:"status"`
	Version  int64  `json:"version,omitempty"`
	Delivery string `json:"delivery,omitempty"`
}

type MachineView struct {
	MachineID     string          `json:"machine_id"`
	Revision      Revision        `json:"revision"`
	Configuration Configuration   `json:"configuration"`
	Effective     []BindingStatus `json:"effective"`
	AppliesTo     string          `json:"applies_to"`
	Consumers     []string        `json:"consumers"`
}

// Resolved is used only at the process boundary. Values are excluded even
// when the result is marshalled for diagnostics.
type Resolved struct {
	Revision  Revision             `json:"revision"`
	Values    map[string]string    `json:"-"`
	HostBound []HostBoundReference `json:"-"`
}

func ValidKind(kind string) bool   { return kind == Env || kind == Secret }
func ValidScope(scope string) bool { return scope == Global || scope == Unattached }
func ValidName(name string) bool   { return namePattern.MatchString(name) }

func validValue(value string) bool { return len(value) <= MaxValue && !strings.ContainsRune(value, 0) }

func configuredName(name string) error {
	if !ValidName(name) {
		return registry.ErrInvalid
	}
	if protectedBridgeName(name) || strings.HasPrefix(name, "SSH_") {
		return fmt.Errorf("%w: %s", ErrReserved, name)
	}
	switch name {
	case "HOME", "USER", "LOGNAME", "PWD", "SHELL":
		return fmt.Errorf("%w: %s", ErrReserved, name)
	}
	return nil
}

func protectedBridgeName(name string) bool {
	return strings.HasPrefix(name, "SANDBOX_GUEST_") ||
		name == "SANDBOX_GIT_RELAY_SOCKET" || name == "SANDBOX_GIT_RELAY_TOKEN_FILE"
}

// ValidateOverrides preserves existing per-call ownership of process defaults.
func ValidateOverrides(overrides map[string]string) error {
	for key := range overrides {
		if protectedBridgeName(key) {
			return fmt.Errorf("%w: %s", ErrReserved, key)
		}
	}
	return nil
}

func ValidateEntry(ref Reference, value string) error {
	if !ValidKind(ref.Kind) || !ValidScope(ref.Scope) || !validValue(value) {
		return registry.ErrInvalid
	}
	return configuredName(ref.Name)
}

func (config Configuration) Validate() error {
	if len(config.Env)+len(config.Bindings) > 256 || config.Revision < 0 {
		return registry.ErrInvalid
	}
	for key, value := range config.Env {
		if err := configuredName(key); err != nil {
			return err
		}
		if !validValue(value) {
			return registry.ErrInvalid
		}
		if _, ok := config.Bindings[key]; ok {
			return fmt.Errorf("%w: %s has both a value and a reference", registry.ErrConflict, key)
		}
	}
	for key, ref := range config.Bindings {
		if err := configuredName(key); err != nil {
			return err
		}
		if !ValidKind(ref.Kind) || !ValidScope(ref.Scope) || !ValidName(ref.Name) {
			return registry.ErrInvalid
		}
	}
	return nil
}

func readCatalog(ctx context.Context, tx *sql.Tx, organizationID, machine, visibility string) (Catalog, error) {
	result := Catalog{Items: []Entry{}}
	if err := tx.QueryRowContext(ctx, "SELECT coalesce((SELECT revision FROM environment_catalog WHERE organization_id=?),1)", organizationID).Scan(&result.Revision); err != nil {
		return result, err
	}
	hasHostBound, err := HostBoundSchemaAvailable(ctx, tx)
	if err != nil {
		return result, err
	}
	query := "SELECT e.kind,e.name,e.scope,e.value,coalesce(e.secret_ref,''),e.version,e.updated_at"
	if hasHostBound {
		query += `,h.placeholder,h.domains_json,h.parts_json FROM environment_entries e
			LEFT JOIN host_bound_secret_options h ON e.organization_id=h.organization_id AND e.scope=h.scope AND e.name=h.name`
	} else {
		query += " FROM environment_entries e"
	}
	query += " WHERE e.organization_id=?"
	args := []any{organizationID}
	if machine != "" {
		query += ` AND ((e.scope='global' AND ?='shared') OR EXISTS (
			SELECT 1 FROM environment_machine_grants g WHERE g.organization_id=e.organization_id
				AND g.scope=e.scope AND g.name=e.name AND g.machine_id=?
		))`
		args = append(args, visibility, machine)
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY e.scope,e.name", args...)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var entry Entry
		var updatedAt int64
		var placeholder, domains, parts sql.NullString
		fields := []any{&entry.Kind, &entry.Name, &entry.Scope, &entry.Value, &entry.SecretRef, &entry.Version, &updatedAt}
		if hasHostBound {
			fields = append(fields, &placeholder, &domains, &parts)
		}
		if err := rows.Scan(fields...); err != nil {
			return result, err
		}
		if placeholder.Valid {
			var options HostBoundOptions
			if err := json.Unmarshal([]byte(domains.String), &options.Domains); err != nil {
				return result, err
			}
			if err := json.Unmarshal([]byte(parts.String), &options.ReplaceIn); err != nil {
				return result, err
			}
			entry.HostBoundOptions, entry.placeholder = &options, placeholder.String
		}
		entry.UpdatedAt = time.UnixMilli(updatedAt).UTC()
		entry.Status = "active"
		result.Items = append(result.Items, entry)
	}
	return result, rows.Err()
}

func (s Store) Catalog(ctx context.Context) (Catalog, error) {
	tx, err := s.DB.ReadDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Catalog{}, err
	}
	defer tx.Rollback()
	if s.OrganizationID == "" {
		return Catalog{}, registry.ErrNotFound
	}
	return readCatalog(ctx, tx, s.OrganizationID, "", "")
}

// FromSpec returns the symbolic environment captured in a product Spec.
func FromSpec(raw json.RawMessage) (*Configuration, error) {
	var spec struct {
		Environment *Configuration `json:"environment"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		return nil, err
	}
	if spec.Environment == nil {
		return nil, nil
	}
	if spec.Environment.Revision == 0 {
		spec.Environment.Revision = 1
	}
	return spec.Environment, spec.Environment.Validate()
}

func readConfiguration(ctx context.Context, tx *sql.Tx, machine string) (Configuration, error) {
	var raw []byte
	if err := tx.QueryRowContext(ctx, "SELECT spec_json FROM machines WHERE id=? AND deleted_at IS NULL", machine).Scan(&raw); err != nil {
		return Configuration{}, err
	}
	config, err := FromSpec(raw)
	if err != nil {
		return Configuration{}, err
	}
	if config == nil {
		return Configuration{Revision: 1}, nil
	}
	return *config, nil
}

// RestoreConfiguration applies captured bindings at binding promotion with a
// new local revision, allowing the next launch to resolve their current values.
func RestoreConfiguration(ctx context.Context, tx *sql.Tx, machine string, captured Configuration) error {
	current, err := readConfiguration(ctx, tx, machine)
	if err != nil {
		return err
	}
	captured.Revision = current.Revision + 1
	if err := captured.Validate(); err != nil {
		return err
	}
	return writeConfiguration(ctx, tx, machine, captured)
}

func writeConfiguration(ctx context.Context, tx *sql.Tx, machine string, config Configuration) error {
	raw, err := json.Marshal(config)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE machines SET spec_json=json_set(spec_json,'$.environment',json(?)) WHERE id=?", string(raw), machine)
	return err
}

// Configure requires the independent machine configuration revision. Symbolic
// references may be unresolved, allowing restore to report a deleted binding.
func (s Store) Configure(ctx context.Context, tx *sql.Tx, machine string, expected int64, config Configuration) (MachineView, error) {
	current, err := readConfiguration(ctx, tx, machine)
	if err != nil {
		return MachineView{}, err
	}
	if expected != current.Revision {
		return MachineView{}, registry.ErrRevision
	}
	config.Revision = expected + 1
	if err = config.Validate(); err != nil {
		return MachineView{}, err
	}
	if err = writeConfiguration(ctx, tx, machine, config); err != nil {
		return MachineView{}, err
	}
	catalog, err := s.catalogForMachine(ctx, tx, machine)
	if err != nil {
		return MachineView{}, err
	}
	return machineView(machine, catalog, config), nil
}

func (s Store) readMachine(ctx context.Context, machine string) (Catalog, Configuration, error) {
	tx, err := s.DB.ReadDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Catalog{}, Configuration{}, err
	}
	defer tx.Rollback()
	config, err := readConfiguration(ctx, tx, machine)
	if err != nil {
		return Catalog{}, config, err
	}
	catalog, err := s.catalogForMachine(ctx, tx, machine)
	return catalog, config, err
}

func (s Store) catalogForMachine(ctx context.Context, tx *sql.Tx, machine string) (Catalog, error) {
	ownership, err := registry.MachineOwnershipTx(ctx, tx, machine)
	if errors.Is(err, registry.ErrNotFound) && s.OrganizationID == "" {
		// Runtime records can be inspected before a machine is admitted.
		// Such a record has no organization environment.
		return Catalog{Revision: 1, Items: []Entry{}}, nil
	}
	if err != nil {
		return Catalog{}, err
	}
	if s.OrganizationID != "" && s.OrganizationID != ownership.OrganizationID {
		return Catalog{}, registry.ErrNotFound
	}
	return readCatalog(ctx, tx, ownership.OrganizationID, machine, ownership.Visibility)
}

// AuthorizeBindings replaces grants for the exact machine. Spec changes and
// Fork carry symbolic references without granting access to their values.
func (s Store) AuthorizeBindings(ctx context.Context, tx *sql.Tx, machine string, config Configuration) error {
	owner, err := registry.MachineOwnershipTx(ctx, tx, machine)
	if err != nil {
		return err
	}
	if owner.OrganizationID != s.OrganizationID {
		return registry.ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM environment_machine_grants WHERE organization_id=? AND machine_id=?`, s.OrganizationID, machine); err != nil {
		return err
	}
	for _, ref := range config.Bindings {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO environment_machine_grants
			SELECT organization_id,scope,name,? FROM environment_entries WHERE organization_id=? AND scope=? AND name=? AND kind=?`,
			machine, s.OrganizationID, ref.Scope, ref.Name, ref.Kind); err != nil {
			return err
		}
	}
	return nil
}

func (s Store) Machine(ctx context.Context, machine string) (MachineView, error) {
	catalog, config, err := s.readMachine(ctx, machine)
	if err != nil {
		return MachineView{}, err
	}
	return machineView(machine, catalog, config), nil
}
