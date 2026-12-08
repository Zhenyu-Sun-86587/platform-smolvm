package agentauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/sealed"
)

type DBReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type Vault struct {
	DB             *registry.Store
	Secrets        *sealed.Store
	OAuth          *OAuth
	organizationID string
}

func New(db *registry.Store, state string) *Vault {
	return &Vault{DB: db, Secrets: sealed.New(state), OAuth: NewOAuth()}
}

func (v *Vault) ForOrganization(id string) *Vault {
	scoped := *v
	scoped.organizationID = id
	return &scoped
}

func (v *Vault) identity(kind, owner, provider string) string {
	return "agent-auth/" + kind + "/" + v.organizationID + "/" + owner + "/" + provider
}

func (v *Vault) accountAAD(owner, provider, accountID string) string {
	return v.identity("credential", owner, provider) + "/" + accountID
}

func (v *Vault) sealWithAAD(aad string, value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return v.Secrets.EncryptRecord(aad, raw)
}

func (v *Vault) openWithAAD(aad string, secret []byte, out any) error {
	raw, err := v.Secrets.DecryptRecord(aad, secret)
	if err != nil {
		return err
	}
	defer clear(raw)
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(out)
}

func newAccountID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "agacct_" + hex.EncodeToString(b[:])
}

func NormalizeLabel(raw string) (string, error) {
	label := strings.TrimSpace(raw)
	if len(label) > 80 || strings.ContainsAny(label, "\x00\r\n") {
		return "", registry.ErrInvalid
	}
	return label, nil
}

func (v *Vault) SaveFlow(ctx context.Context, tx *sql.Tx, owner string, f Flow) error {
	body, err := v.sealWithAAD(v.identity("flow", owner, f.Provider), f)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_account_flows(organization_id,id,principal_id,provider,expires_at,secret) VALUES(?,?,?,?,?,?) ON CONFLICT(organization_id,principal_id,provider) DO UPDATE SET id=excluded.id,expires_at=excluded.expires_at,secret=excluded.secret,next_poll=0`, v.organizationID, f.FlowID, owner, f.Provider, time.Now().Unix()+int64(f.ExpiresIn), body)
	return err
}

func (v *Vault) LoadFlow(ctx context.Context, owner, provider, id string) (Flow, int64, error) {
	var f Flow
	var secret []byte
	var next int64
	err := v.DB.ReadDB().QueryRowContext(ctx, "SELECT secret,next_poll FROM agent_account_flows WHERE organization_id=? AND principal_id=? AND provider=? AND id=? AND expires_at>?", v.organizationID, owner, provider, id, time.Now().Unix()).Scan(&secret, &next)
	if err != nil {
		return f, 0, err
	}
	err = v.openWithAAD(v.identity("flow", owner, provider), secret, &f)
	return f, next, err
}

func (v *Vault) Pending(ctx context.Context, owner string, f Flow) error {
	secret, err := v.sealWithAAD(v.identity("flow", owner, f.Provider), f)
	if err != nil {
		return err
	}
	_, err = v.DB.DB().ExecContext(ctx, "UPDATE agent_account_flows SET next_poll=?,secret=? WHERE id=? AND principal_id=? AND organization_id=?", time.Now().Unix()+int64(f.Interval), secret, f.FlowID, owner, v.organizationID)
	return err
}

type MachineSync struct {
	MachineID    string `json:"machine_id"`
	MachineName  string `json:"machine_name"`
	AccountID    string `json:"account_id,omitempty"`
	AccountLabel string `json:"account_label,omitempty"`
	AccountEmail string `json:"account_email,omitempty"`
	Synced       bool   `json:"synced"`
	Error        string `json:"error,omitempty"`
}

type AccountOption struct {
	AccountID string `json:"account_id"`
	Label     string `json:"label"`
	Email     string `json:"account_email"`
	Plan      string `json:"plan_label"`
	Method    string `json:"auth_method"`
	IsDefault bool   `json:"is_default"`
}

type AccountEntry struct {
	AccountID          string        `json:"account_id"`
	Provider           string        `json:"provider"`
	Label              string        `json:"label"`
	Email              string        `json:"account_email"`
	Plan               string        `json:"plan_label"`
	Method             string        `json:"auth_method"`
	IsDefault          bool          `json:"is_default"`
	Expires            *time.Time    `json:"expires_at"`
	Updated            *time.Time    `json:"updated_at"`
	Last               *time.Time    `json:"last_synced_at"`
	Count              int           `json:"synced_machine_count"`
	AssignedMachineIDs []string      `json:"assigned_machine_ids"`
	Machines           []MachineSync `json:"synced_machines"`
	Errors             []MachineSync `json:"sync_errors"`
}

type Summary struct {
	Provider         string         `json:"provider"`
	Connected        bool           `json:"connected"`
	DefaultAccountID string         `json:"default_account_id"`
	AccountCount     int            `json:"account_count"`
	Email            string         `json:"account_email"`
	Plan             string         `json:"plan_label"`
	Method           string         `json:"auth_method"`
	Auto             bool           `json:"auto_sync"`
	Expires          *time.Time     `json:"expires_at"`
	Updated          *time.Time     `json:"updated_at"`
	Last             *time.Time     `json:"last_synced_at"`
	Count            int            `json:"synced_machine_count"`
	Methods          []string       `json:"supported_methods"`
	Machines         []MachineSync  `json:"synced_machines"`
	Errors           []MachineSync  `json:"sync_errors"`
	Accounts         []AccountEntry `json:"accounts"`
}

type SaveOptions struct {
	Label      string
	AccountID  string
	AutoSync   *bool
	SetDefault *bool
}

func Timestamp(sec int64) *time.Time {
	if sec <= 0 {
		return nil
	}
	t := time.Unix(sec, 0).UTC()
	return &t
}

// ExecutionKey includes the persistent binding as well as the native execution
// epoch, so a restored or restarted machine has to acknowledge its own write.
const ExecutionKey = "json_array(b.id,b.runtime_instance_object_id,b.incarnation_id,b.execution_epoch,b.agent_auth_run)"

func (v *Vault) Summary(ctx context.Context, q DBReader, owner, provider string) (Summary, error) {
	s := Summary{
		Provider: provider,
		Methods:  Methods(provider),
		Machines: []MachineSync{},
		Errors:   []MachineSync{},
		Accounts: []AccountEntry{},
	}
	var autoSync bool
	err := q.QueryRowContext(ctx, `SELECT auto_sync FROM agent_provider_settings WHERE organization_id=? AND principal_id=? AND provider=?`, v.organizationID, owner, provider).Scan(&autoSync)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return s, err
	}
	s.Auto = autoSync

	accRows, err := q.QueryContext(ctx, `SELECT id,label,email,plan,method,is_default,expires_at,updated_at
		FROM agent_accounts
		WHERE organization_id=? AND principal_id=? AND provider=?
		ORDER BY is_default DESC, created_at ASC, id ASC`, v.organizationID, owner, provider)
	if err != nil {
		return s, err
	}
	byID := map[string]int{}
	for accRows.Next() {
		var entry AccountEntry
		var exp, updated int64
		if err := accRows.Scan(&entry.AccountID, &entry.Label, &entry.Email, &entry.Plan, &entry.Method, &entry.IsDefault, &exp, &updated); err != nil {
			accRows.Close()
			return s, err
		}
		entry.Provider = provider
		entry.Expires, entry.Updated = Timestamp(exp), Timestamp(updated)
		entry.AssignedMachineIDs = []string{}
		entry.Machines = []MachineSync{}
		entry.Errors = []MachineSync{}
		byID[entry.AccountID] = len(s.Accounts)
		s.Accounts = append(s.Accounts, entry)
	}
	if err := accRows.Err(); err != nil {
		accRows.Close()
		return s, err
	}
	accRows.Close()

	s.AccountCount = len(s.Accounts)
	if s.AccountCount == 0 {
		return s, nil
	}
	s.Connected = true
	primary := s.Accounts[0]
	for _, entry := range s.Accounts {
		if entry.IsDefault {
			primary = entry
			break
		}
	}
	s.DefaultAccountID = primary.AccountID
	s.Email = primary.Email
	s.Plan = primary.Plan
	s.Method = primary.Method
	s.Expires = primary.Expires
	s.Updated = primary.Updated

	bindRows, err := q.QueryContext(ctx, `SELECT b.account_id,b.machine_id
		FROM agent_machine_bindings b
		JOIN machines m ON m.id=b.machine_id
		JOIN machine_ownership o ON o.machine_id=m.id
		WHERE m.deleted_at IS NULL AND b.organization_id=? AND b.principal_id=? AND b.provider=?
		  AND b.mode='account' AND b.account_id IS NOT NULL
		  AND o.organization_id=b.organization_id AND o.owner_principal_id=b.principal_id AND o.visibility='private'
		ORDER BY m.name,m.id`, v.organizationID, owner, provider)
	if err != nil {
		return s, err
	}
	for bindRows.Next() {
		var acctID, machineID string
		if err := bindRows.Scan(&acctID, &machineID); err != nil {
			bindRows.Close()
			return s, err
		}
		if idx, ok := byID[acctID]; ok {
			s.Accounts[idx].AssignedMachineIDs = append(s.Accounts[idx].AssignedMachineIDs, machineID)
		}
	}
	if err := bindRows.Err(); err != nil {
		bindRows.Close()
		return s, err
	}
	bindRows.Close()

	rows, err := q.QueryContext(ctx, `SELECT m.id,m.name,d.account_id,coalesce(a.label,''),coalesce(a.email,''),d.error,d.synced_at,
		a.id IS NOT NULL AND d.account_id=a.id AND d.version=a.version AND d.execution=`+ExecutionKey+` AND d.error='' AND d.synced_at>0
		FROM agent_account_deliveries d
		LEFT JOIN agent_accounts a ON a.id=d.account_id AND a.organization_id=d.organization_id AND a.principal_id=d.principal_id AND a.provider=d.provider
		JOIN machines m ON m.id=d.machine_id
		JOIN machine_ownership o ON o.machine_id=m.id
		LEFT JOIN runtime_bindings b ON b.id=m.current_binding_id
		WHERE m.deleted_at IS NULL AND d.organization_id=? AND o.organization_id=d.organization_id AND o.owner_principal_id=d.principal_id
		  AND o.visibility='private' AND d.principal_id=? AND d.provider=?
		ORDER BY m.name,m.id`, v.organizationID, owner, provider)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var m MachineSync
		var stamp int64
		if err := rows.Scan(&m.MachineID, &m.MachineName, &m.AccountID, &m.AccountLabel, &m.AccountEmail, &m.Error, &stamp, &m.Synced); err != nil {
			return s, err
		}
		if m.Error != "" {
			s.Errors = append(s.Errors, m)
			if idx, ok := byID[m.AccountID]; ok {
				s.Accounts[idx].Errors = append(s.Accounts[idx].Errors, m)
			}
		}
		if m.Synced {
			s.Machines = append(s.Machines, m)
			s.Count++
			if s.Last == nil || stamp > s.Last.Unix() {
				s.Last = Timestamp(stamp)
			}
			if idx, ok := byID[m.AccountID]; ok {
				s.Accounts[idx].Machines = append(s.Accounts[idx].Machines, m)
				s.Accounts[idx].Count++
				if s.Accounts[idx].Last == nil || stamp > s.Accounts[idx].Last.Unix() {
					s.Accounts[idx].Last = Timestamp(stamp)
				}
			}
		}
	}
	return s, rows.Err()
}

func (v *Vault) AccountOptions(ctx context.Context, q DBReader, owner, provider string) ([]AccountOption, error) {
	rows, err := q.QueryContext(ctx, `SELECT id,label,email,plan,method,is_default
		FROM agent_accounts
		WHERE organization_id=? AND principal_id=? AND provider=?
		ORDER BY is_default DESC, created_at ASC, id ASC`, v.organizationID, owner, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AccountOption{}
	for rows.Next() {
		var opt AccountOption
		if err := rows.Scan(&opt.AccountID, &opt.Label, &opt.Email, &opt.Plan, &opt.Method, &opt.IsDefault); err != nil {
			return nil, err
		}
		out = append(out, opt)
	}
	return out, rows.Err()
}

func (v *Vault) SaveAccount(ctx context.Context, tx *sql.Tx, owner, provider, method string, c Credential, opts SaveOptions) (string, error) {
	label, err := NormalizeLabel(opts.Label)
	if err != nil {
		return "", err
	}
	now := time.Now().Unix()

	var existingCount int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM agent_accounts WHERE organization_id=? AND principal_id=? AND provider=?`, v.organizationID, owner, provider).Scan(&existingCount); err != nil {
		return "", err
	}

	accountID := strings.TrimSpace(opts.AccountID)
	if accountID != "" {
		var existingLabel string
		err := tx.QueryRowContext(ctx, `SELECT label FROM agent_accounts WHERE id=? AND organization_id=? AND principal_id=? AND provider=?`, accountID, v.organizationID, owner, provider).Scan(&existingLabel)
		if err != nil {
			return "", err
		}
		if label == "" {
			if existingLabel != "" {
				label = existingLabel
			} else {
				label = c.Email
			}
		}
		aad := v.accountAAD(owner, provider, accountID)
		secret, err := v.sealWithAAD(aad, c)
		if err != nil {
			return "", err
		}
		if opts.SetDefault != nil && *opts.SetDefault {
			if _, err := tx.ExecContext(ctx, `UPDATE agent_accounts SET is_default=0 WHERE organization_id=? AND principal_id=? AND provider=? AND is_default=1 AND id<>?`, v.organizationID, owner, provider, accountID); err != nil {
				return "", err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE agent_accounts
			SET secret=?,secret_aad=?,method=?,email=?,plan=?,expires_at=?,label=?,
			    is_default=CASE WHEN ?=1 THEN 1 ELSE is_default END,
			    version=version+1,updated_at=?
			WHERE id=? AND organization_id=? AND principal_id=? AND provider=?`,
			secret, aad, method, c.Email, c.Plan, c.Expires, label,
			opts.SetDefault != nil && *opts.SetDefault, now,
			accountID, v.organizationID, owner, provider)
		if err != nil {
			return "", err
		}
	} else {
		accountID = newAccountID()
		if label == "" {
			label = c.Email
		}
		makeDefault := existingCount == 0 || (opts.SetDefault != nil && *opts.SetDefault)
		if makeDefault && existingCount > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE agent_accounts SET is_default=0 WHERE organization_id=? AND principal_id=? AND provider=? AND is_default=1`, v.organizationID, owner, provider); err != nil {
				return "", err
			}
		}
		aad := v.accountAAD(owner, provider, accountID)
		secret, err := v.sealWithAAD(aad, c)
		if err != nil {
			return "", err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO agent_accounts(
			id,organization_id,principal_id,provider,label,is_default,secret,secret_aad,method,email,plan,expires_at,version,created_at,updated_at
		) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,1,?,?)`,
			accountID, v.organizationID, owner, provider, label, makeDefault, secret, aad, method, c.Email, c.Plan, c.Expires, now, now)
		if err != nil {
			return "", err
		}
	}

	if opts.AutoSync != nil {
		_, err = tx.ExecContext(ctx, `INSERT INTO agent_provider_settings(organization_id,principal_id,provider,auto_sync,updated_at) VALUES(?,?,?,?,?)
			ON CONFLICT(organization_id,principal_id,provider) DO UPDATE SET auto_sync=excluded.auto_sync,updated_at=excluded.updated_at`,
			v.organizationID, owner, provider, *opts.AutoSync, now)
	} else if existingCount == 0 {
		_, err = tx.ExecContext(ctx, `INSERT INTO agent_provider_settings(organization_id,principal_id,provider,auto_sync,updated_at) VALUES(?,?,?,1,?)
			ON CONFLICT(organization_id,principal_id,provider) DO UPDATE SET auto_sync=1,updated_at=excluded.updated_at`,
			v.organizationID, owner, provider, now)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO agent_provider_settings(organization_id,principal_id,provider,auto_sync,updated_at) VALUES(?,?,?,1,?)
			ON CONFLICT(organization_id,principal_id,provider) DO UPDATE SET updated_at=excluded.updated_at`,
			v.organizationID, owner, provider, now)
	}
	if err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM agent_account_flows WHERE organization_id=? AND principal_id=? AND provider=?", v.organizationID, owner, provider)
	return accountID, err
}

func (v *Vault) UpdateProviderSettings(ctx context.Context, tx *sql.Tx, owner, provider string, autoSync *bool, defaultAccountID string) error {
	now := time.Now().Unix()
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM agent_accounts WHERE organization_id=? AND principal_id=? AND provider=?`, v.organizationID, owner, provider).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		return sql.ErrNoRows
	}
	if defaultAccountID != "" {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_accounts WHERE id=? AND organization_id=? AND principal_id=? AND provider=?)`, defaultAccountID, v.organizationID, owner, provider).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return sql.ErrNoRows
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agent_accounts SET is_default=0 WHERE organization_id=? AND principal_id=? AND provider=? AND is_default=1 AND id<>?`, v.organizationID, owner, provider, defaultAccountID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agent_accounts SET is_default=1,updated_at=? WHERE id=? AND organization_id=? AND principal_id=? AND provider=?`, now, defaultAccountID, v.organizationID, owner, provider); err != nil {
			return err
		}
	}
	if autoSync != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO agent_provider_settings(organization_id,principal_id,provider,auto_sync,updated_at) VALUES(?,?,?,?,?)
			ON CONFLICT(organization_id,principal_id,provider) DO UPDATE SET auto_sync=excluded.auto_sync,updated_at=excluded.updated_at`,
			v.organizationID, owner, provider, *autoSync, now); err != nil {
			return err
		}
	}
	return nil
}

func (v *Vault) UpdateAccount(ctx context.Context, tx *sql.Tx, owner, provider, accountID string, label *string, setDefault *bool) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_accounts WHERE id=? AND organization_id=? AND principal_id=? AND provider=?)`, accountID, v.organizationID, owner, provider).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return sql.ErrNoRows
	}
	now := time.Now().Unix()
	if label != nil {
		normalized, err := NormalizeLabel(*label)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agent_accounts SET label=?,updated_at=? WHERE id=? AND organization_id=? AND principal_id=? AND provider=?`, normalized, now, accountID, v.organizationID, owner, provider); err != nil {
			return err
		}
	}
	if setDefault != nil && *setDefault {
		if _, err := tx.ExecContext(ctx, `UPDATE agent_accounts SET is_default=0 WHERE organization_id=? AND principal_id=? AND provider=? AND is_default=1 AND id<>?`, v.organizationID, owner, provider, accountID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agent_accounts SET is_default=1,updated_at=? WHERE id=? AND organization_id=? AND principal_id=? AND provider=?`, now, accountID, v.organizationID, owner, provider); err != nil {
			return err
		}
	}
	return nil
}

func (v *Vault) DisconnectAccount(ctx context.Context, tx *sql.Tx, owner, provider, accountID string) error {
	var wasDefault bool
	err := tx.QueryRowContext(ctx, `SELECT is_default FROM agent_accounts WHERE id=? AND organization_id=? AND principal_id=? AND provider=?`, accountID, v.organizationID, owner, provider).Scan(&wasDefault)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE agent_account_deliveries SET cleanup_pending=1 WHERE organization_id=? AND principal_id=? AND provider=? AND account_id=?`, v.organizationID, owner, provider, accountID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM agent_machine_bindings WHERE organization_id=? AND principal_id=? AND provider=? AND account_id=?`, v.organizationID, owner, provider, accountID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM agent_accounts WHERE id=? AND organization_id=? AND principal_id=? AND provider=?`, accountID, v.organizationID, owner, provider); err != nil {
		return err
	}
	now := time.Now().Unix()
	if wasDefault {
		var nextID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM agent_accounts WHERE organization_id=? AND principal_id=? AND provider=? ORDER BY created_at ASC, id ASC LIMIT 1`, v.organizationID, owner, provider).Scan(&nextID)
		if err == nil && nextID != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE agent_accounts SET is_default=1,updated_at=? WHERE id=?`, now, nextID); err != nil {
				return err
			}
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	var remaining int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM agent_accounts WHERE organization_id=? AND principal_id=? AND provider=?`, v.organizationID, owner, provider).Scan(&remaining); err != nil {
		return err
	}
	if remaining == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM agent_account_flows WHERE organization_id=? AND principal_id=? AND provider=?`, v.organizationID, owner, provider); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO agent_provider_settings(organization_id,principal_id,provider,auto_sync,updated_at) VALUES(?,?,?,0,?)
			ON CONFLICT(organization_id,principal_id,provider) DO UPDATE SET auto_sync=0,updated_at=excluded.updated_at`, v.organizationID, owner, provider, now); err != nil {
			return err
		}
	}
	return nil
}

func (v *Vault) DisconnectProvider(ctx context.Context, tx *sql.Tx, owner, provider string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM agent_account_flows WHERE organization_id=? AND principal_id=? AND provider=?`, v.organizationID, owner, provider); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE agent_account_deliveries SET cleanup_pending=1 WHERE organization_id=? AND principal_id=? AND provider=?`, v.organizationID, owner, provider); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM agent_machine_bindings WHERE organization_id=? AND principal_id=? AND provider=?`, v.organizationID, owner, provider); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM agent_accounts WHERE organization_id=? AND principal_id=? AND provider=?`, v.organizationID, owner, provider); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO agent_provider_settings(organization_id,principal_id,provider,auto_sync,updated_at) VALUES(?,?,?,0,?)
		ON CONFLICT(organization_id,principal_id,provider) DO UPDATE SET auto_sync=0,updated_at=excluded.updated_at`, v.organizationID, owner, provider, time.Now().Unix())
	return err
}

func (v *Vault) SetMachineBinding(ctx context.Context, tx *sql.Tx, owner, provider, machineID, mode, accountID string) error {
	now := time.Now().Unix()
	switch mode {
	case "default":
		_, err := tx.ExecContext(ctx, `DELETE FROM agent_machine_bindings WHERE organization_id=? AND principal_id=? AND provider=? AND machine_id=?`, v.organizationID, owner, provider, machineID)
		return err
	case "disabled":
		if _, err := tx.ExecContext(ctx, `INSERT INTO agent_machine_bindings(organization_id,principal_id,provider,machine_id,account_id,mode,updated_at) VALUES(?,?,?,?,NULL,'disabled',?)
			ON CONFLICT(organization_id,principal_id,provider,machine_id) DO UPDATE SET account_id=NULL,mode='disabled',updated_at=excluded.updated_at`,
			v.organizationID, owner, provider, machineID, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE agent_account_deliveries SET cleanup_pending=1 WHERE organization_id=? AND principal_id=? AND provider=? AND machine_id=?`, v.organizationID, owner, provider, machineID)
		return err
	case "account":
		if accountID == "" {
			return registry.ErrInvalid
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_accounts WHERE id=? AND organization_id=? AND principal_id=? AND provider=?)`, accountID, v.organizationID, owner, provider).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return sql.ErrNoRows
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO agent_machine_bindings(organization_id,principal_id,provider,machine_id,account_id,mode,updated_at) VALUES(?,?,?,?,?,'account',?)
			ON CONFLICT(organization_id,principal_id,provider,machine_id) DO UPDATE SET account_id=excluded.account_id,mode='account',updated_at=excluded.updated_at`,
			v.organizationID, owner, provider, machineID, accountID, now)
		return err
	default:
		return registry.ErrInvalid
	}
}

type ResolvedBinding struct {
	AccountID        string
	AccountLabel     string
	AccountEmail     string
	AccountMethod    string
	AccountVersion   int64
	AccountExpires   int64
	AssignmentMode   string // "default", "account", "disabled"
	AssignedID       string
	ProviderAutoSync bool
	ShouldSync       bool
	HasAccount       bool
}

func (v *Vault) ResolveMachineAccount(ctx context.Context, q DBReader, owner, provider, machineID string, inSpecAgents bool) (ResolvedBinding, error) {
	out := ResolvedBinding{AssignmentMode: "default"}
	err := q.QueryRowContext(ctx, `SELECT auto_sync FROM agent_provider_settings WHERE organization_id=? AND principal_id=? AND provider=?`, v.organizationID, owner, provider).Scan(&out.ProviderAutoSync)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}

	var mode string
	var pinned sql.NullString
	err = q.QueryRowContext(ctx, `SELECT mode,account_id FROM agent_machine_bindings WHERE organization_id=? AND principal_id=? AND provider=? AND machine_id=?`, v.organizationID, owner, provider, machineID).Scan(&mode, &pinned)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	if err == nil {
		out.AssignmentMode = mode
		if pinned.Valid {
			out.AssignedID = pinned.String
		}
	}

	if out.AssignmentMode == "disabled" {
		return out, nil
	}

	var row *sql.Row
	if out.AssignmentMode == "account" && out.AssignedID != "" {
		row = q.QueryRowContext(ctx, `SELECT id,label,email,method,version,expires_at FROM agent_accounts WHERE id=? AND organization_id=? AND principal_id=? AND provider=?`, out.AssignedID, v.organizationID, owner, provider)
	} else {
		out.AssignmentMode = "default"
		out.AssignedID = ""
		row = q.QueryRowContext(ctx, `SELECT id,label,email,method,version,expires_at FROM agent_accounts WHERE organization_id=? AND principal_id=? AND provider=? ORDER BY is_default DESC, created_at ASC, id ASC LIMIT 1`, v.organizationID, owner, provider)
	}
	err = row.Scan(&out.AccountID, &out.AccountLabel, &out.AccountEmail, &out.AccountMethod, &out.AccountVersion, &out.AccountExpires)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.HasAccount = true
	if out.AssignmentMode == "account" {
		out.ShouldSync = true
	} else {
		out.ShouldSync = out.ProviderAutoSync || inSpecAgents
	}
	return out, nil
}

func (v *Vault) LoadAccount(ctx context.Context, owner, provider, accountID string) (Credential, string, int64, bool, error) {
	var secret []byte
	var aad, method string
	var version int64
	var c Credential
	err := v.DB.ReadDB().QueryRowContext(ctx, `SELECT secret,secret_aad,method,version FROM agent_accounts WHERE id=? AND organization_id=? AND principal_id=? AND provider=?`, accountID, v.organizationID, owner, provider).Scan(&secret, &aad, &method, &version)
	if errors.Is(err, sql.ErrNoRows) || secret == nil {
		return c, method, version, false, nil
	}
	if err != nil {
		return c, method, version, false, err
	}
	if aad == "" {
		aad = v.accountAAD(owner, provider, accountID)
	}
	if err = v.openWithAAD(aad, secret, &c); err != nil {
		return c, method, version, true, err
	}
	if c.Expires > 0 && c.Expires <= time.Now().Add(5*time.Minute).Unix() {
		if c.Refresh != "" {
			c, err = v.OAuth.Refresh(ctx, provider, c)
			if err != nil {
				return c, method, version, true, err
			}
			newAAD := v.accountAAD(owner, provider, accountID)
			encrypted, err := v.sealWithAAD(newAAD, c)
			if err != nil {
				return c, method, version, true, err
			}
			err = v.DB.DB().QueryRowContext(ctx, `UPDATE agent_accounts SET secret=?,secret_aad=?,email=?,plan=?,expires_at=?,updated_at=?,version=version+1 WHERE id=? AND organization_id=? AND principal_id=? AND provider=? AND version=? RETURNING version`,
				encrypted, newAAD, c.Email, c.Plan, c.Expires, time.Now().Unix(), accountID, v.organizationID, owner, provider, version).Scan(&version)
			if err != nil {
				return c, method, version, true, err
			}
		} else if c.Expires <= time.Now().Unix() {
			return c, method, version, true, ErrProvider
		}
	}
	return c, method, version, true, nil
}
