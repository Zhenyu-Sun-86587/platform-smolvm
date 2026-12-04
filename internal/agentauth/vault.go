package agentauth

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	if v.organizationID != "" {
		owner = v.organizationID + "/" + owner
	}
	return "agent-auth/" + kind + "/" + owner + "/" + provider
}
func (v *Vault) seal(kind, owner, provider string, value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return v.Secrets.EncryptRecord(v.identity(kind, owner, provider), raw)
}
func (v *Vault) open(kind, owner, provider string, secret []byte, out any) error {
	raw, err := v.Secrets.DecryptRecord(v.identity(kind, owner, provider), secret)
	if err != nil {
		return err
	}
	defer clear(raw)
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(out)
}

func (v *Vault) SaveFlow(ctx context.Context, tx *sql.Tx, owner string, f Flow) error {
	body, err := v.seal("flow", owner, f.Provider, f)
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
	err = v.open("flow", owner, provider, secret, &f)
	return f, next, err
}
func (v *Vault) Pending(ctx context.Context, owner string, f Flow) error {
	secret, err := v.seal("flow", owner, f.Provider, f)
	if err != nil {
		return err
	}
	_, err = v.DB.DB().ExecContext(ctx, "UPDATE agent_account_flows SET next_poll=?,secret=? WHERE id=? AND principal_id=? AND organization_id=?", time.Now().Unix()+int64(f.Interval), secret, f.FlowID, owner, v.organizationID)
	return err
}

type MachineSync struct {
	MachineID   string `json:"machine_id"`
	MachineName string `json:"machine_name"`
	Synced      bool   `json:"synced"`
	Error       string `json:"error,omitempty"`
}
type Summary struct {
	Provider  string        `json:"provider"`
	Connected bool          `json:"connected"`
	Email     string        `json:"account_email"`
	Plan      string        `json:"plan_label"`
	Method    string        `json:"auth_method"`
	Auto      bool          `json:"auto_sync"`
	Expires   *time.Time    `json:"expires_at"`
	Updated   *time.Time    `json:"updated_at"`
	Last      *time.Time    `json:"last_synced_at"`
	Count     int           `json:"synced_machine_count"`
	Methods   []string      `json:"supported_methods"`
	Machines  []MachineSync `json:"synced_machines"`
	Errors    []MachineSync `json:"sync_errors"`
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
	s := Summary{Provider: provider, Methods: Methods(provider), Machines: []MachineSync{}, Errors: []MachineSync{}}
	var exp, updated int64
	err := q.QueryRowContext(ctx, `SELECT secret IS NOT NULL,email,plan,method,auto_sync,expires_at,updated_at FROM agent_accounts WHERE organization_id=? AND principal_id=? AND provider=?`, v.organizationID, owner, provider).Scan(&s.Connected, &s.Email, &s.Plan, &s.Method, &s.Auto, &exp, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	s.Expires, s.Updated = Timestamp(exp), Timestamp(updated)
	rows, err := q.QueryContext(ctx, `SELECT m.id,m.name,d.error,d.synced_at,a.secret IS NOT NULL AND d.version=a.version AND d.execution=`+ExecutionKey+` AND d.error='' AND d.synced_at>0 FROM agent_account_deliveries d JOIN agent_accounts a USING(organization_id,principal_id,provider) JOIN machines m ON m.id=d.machine_id LEFT JOIN machine_ownership o ON o.machine_id=m.id LEFT JOIN runtime_bindings b ON b.id=m.current_binding_id WHERE m.deleted_at IS NULL AND d.organization_id=? AND (
		(o.organization_id=d.organization_id AND o.owner_principal_id=d.principal_id AND o.visibility='private') OR
		(o.machine_id IS NULL AND d.organization_id='' AND m.creator_principal_id=d.principal_id)
	) AND d.principal_id=? AND d.provider=? ORDER BY m.name,m.id`, v.organizationID, owner, provider)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var m MachineSync
		var stamp int64
		if err := rows.Scan(&m.MachineID, &m.MachineName, &m.Error, &stamp, &m.Synced); err != nil {
			return s, err
		}
		if m.Error != "" {
			s.Errors = append(s.Errors, m)
		}
		if m.Synced {
			s.Machines = append(s.Machines, m)
			s.Count++
			if s.Last == nil || stamp > s.Last.Unix() {
				s.Last = Timestamp(stamp)
			}
		}
	}
	return s, rows.Err()
}
func (v *Vault) Save(ctx context.Context, tx *sql.Tx, owner, provider, method string, c Credential, auto *bool) error {
	secret, err := v.seal("credential", owner, provider, c)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_accounts(organization_id,principal_id,provider,secret,method,email,plan,expires_at,auto_sync,version,updated_at) VALUES(?,?,?,?,?,?,?,?,coalesce(?,1),1,?) ON CONFLICT(organization_id,principal_id,provider) DO UPDATE SET secret=excluded.secret,method=excluded.method,email=excluded.email,plan=excluded.plan,expires_at=excluded.expires_at,auto_sync=coalesce(?,CASE WHEN agent_accounts.secret IS NULL THEN 1 ELSE agent_accounts.auto_sync END),version=agent_accounts.version+1,updated_at=excluded.updated_at`, v.organizationID, owner, provider, secret, method, c.Email, c.Plan, c.Expires, auto, time.Now().Unix(), auto)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM agent_account_flows WHERE organization_id=? AND principal_id=? AND provider=?", v.organizationID, owner, provider)
	return err
}

func (v *Vault) Disconnect(ctx context.Context, tx *sql.Tx, owner, provider string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM agent_account_flows WHERE organization_id=? AND principal_id=? AND provider=?`, v.organizationID, owner, provider); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE agent_account_deliveries SET cleanup_pending=1 WHERE organization_id=? AND principal_id=? AND provider=?", v.organizationID, owner, provider); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE agent_accounts SET secret=NULL,method='',email='',plan='',expires_at=0,auto_sync=0,version=version+1,updated_at=? WHERE organization_id=? AND principal_id=? AND provider=? AND secret IS NOT NULL`, time.Now().Unix(), v.organizationID, owner, provider)
	return err
}
func (v *Vault) Load(ctx context.Context, owner, provider string) (Credential, int64, bool, error) {
	var secret []byte
	var version int64
	var c Credential
	err := v.DB.ReadDB().QueryRowContext(ctx, "SELECT secret,version FROM agent_accounts WHERE organization_id=? AND principal_id=? AND provider=?", v.organizationID, owner, provider).Scan(&secret, &version)
	if err != nil || secret == nil {
		return c, version, false, err
	}
	if err = v.open("credential", owner, provider, secret, &c); err != nil {
		return c, version, true, err
	}
	if c.Expires > 0 && c.Expires <= time.Now().Add(5*time.Minute).Unix() {
		if c.Refresh != "" {
			c, err = v.OAuth.Refresh(ctx, provider, c)
			if err != nil {
				return c, version, true, err
			}
			encrypted, err := v.seal("credential", owner, provider, c)
			if err != nil {
				return c, version, true, err
			}
			err = v.DB.DB().QueryRowContext(ctx, `UPDATE agent_accounts SET secret=?,email=?,plan=?,expires_at=?,updated_at=?,version=version+1 WHERE organization_id=? AND principal_id=? AND provider=? AND version=? RETURNING version`, encrypted, c.Email, c.Plan, c.Expires, time.Now().Unix(), v.organizationID, owner, provider, version).Scan(&version)
			if err != nil {
				return c, version, true, err
			}
		} else if c.Expires <= time.Now().Unix() {
			return c, version, true, ErrProvider
		}
	}
	return c, version, true, nil
}
