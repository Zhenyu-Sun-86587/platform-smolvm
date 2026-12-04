package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"sandbox-platform/internal/agentauth"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type agentTarget struct {
	ID, Name, Execution, Power string
	Run                        int64
	SpecAgents                 []string
}

const agentTargetQuery = `SELECT m.id,m.name,` + agentauth.ExecutionKey + `,coalesce(b.power_state,''),coalesce(b.agent_auth_run,0),coalesce(json_extract(spec.current_json,'$.agents'),'[]') FROM machines m LEFT JOIN machine_specs spec ON spec.machine_id=m.id LEFT JOIN runtime_bindings b ON b.id=m.current_binding_id WHERE m.creator_principal_id=? AND m.deleted_at IS NULL`

func (s *Server) agentTargets(ctx context.Context, owner, id string) ([]agentTarget, error) {
	query := agentTargetQuery
	args := []any{owner}
	if id != "" {
		query += " AND m.id=?"
		args = append(args, id)
	} else {
		query += " AND b.power_state='running' AND b.runtime_instance_object_id<>''"
	}
	rows, err := s.DB.ReadDB().QueryContext(ctx, query+" ORDER BY m.id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	targets := []agentTarget{}
	for rows.Next() {
		var t agentTarget
		var agents string
		if err := rows.Scan(&t.ID, &t.Name, &t.Execution, &t.Power, &t.Run, &agents); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(agents), &t.SpecAgents); err != nil {
			return nil, err
		}
		targets = append(targets, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if id != "" && len(targets) == 0 {
		return nil, registry.ErrNotFound
	}
	return targets, nil
}

type agentMachineStatus struct {
	Provider  string     `json:"provider"`
	Connected bool       `json:"account_connected"`
	Synced    bool       `json:"synced"`
	SyncedAt  *time.Time `json:"synced_at"`
	Error     string     `json:"last_error"`
	Email     string     `json:"account_email"`
	Paths     []string   `json:"target_paths"`
}

func (s *Server) agentMachineStatuses(ctx context.Context, owner string, t agentTarget) ([]agentMachineStatus, error) {
	list := []agentMachineStatus{}
	for _, provider := range agentauth.Providers {
		item := agentMachineStatus{Provider: provider, Paths: agentauth.Paths(provider)}
		var at int64
		err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT a.secret IS NOT NULL,a.email,coalesce(d.error,''),CASE WHEN a.secret IS NOT NULL AND d.version=a.version AND d.execution=? AND d.error='' THEN d.synced_at ELSE 0 END FROM agent_accounts a LEFT JOIN agent_account_deliveries d ON d.principal_id=a.principal_id AND d.provider=a.provider AND d.machine_id=? WHERE a.principal_id=? AND a.provider=?`, t.Execution, t.ID, owner, provider).Scan(&item.Connected, &item.Email, &item.Error, &at)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		item.SyncedAt = agentauth.Timestamp(at)
		item.Synced = at > 0
		list = append(list, item)
	}
	return list, nil
}

type delivery struct {
	Provider   string         `json:"provider"`
	Clean      bool           `json:"clean"`
	Credential map[string]any `json:"credential,omitempty"`
	Setup      bool           `json:"setup,omitempty"`
	Email      string         `json:"email,omitempty"`
	AccountID  string         `json:"account_id,omitempty"`
}

func (s *Server) deliverAgent(ctx context.Context, target agentTarget, payload delivery) error {
	m, err := s.DB.GetMachine(ctx, target.ID)
	if err != nil {
		return err
	}
	b := m.CurrentBinding
	if b == nil || b.PowerState != registry.PowerRunning || b.RuntimeInstanceObjectID == "" {
		return rt.ErrUnavailable
	}
	ref := b.ExecutionRef()
	key, _ := json.Marshal([]any{b.ID, ref.InstanceID, ref.IncarnationID, ref.ExecutionEpoch, target.Run})
	if string(key) != target.Execution {
		return registry.ErrGeneration
	}
	adapter, err := s.ForBinding(*b)
	if err != nil {
		return err
	}
	guest, ok := adapter.(rt.NativeGuestControl)
	if !ok {
		return rt.ErrUnsupported
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	result, err := guest.GuestExec(ctx, ref, rt.ExecRequest{Command: []string{"/usr/sbin/runuser", "-u", "sandbox", "--", "/usr/bin/python3", "-I", "-c", agentauth.GuestScript, "/home/sandbox"}, Stdin: string(raw), TimeoutSeconds: 10})
	if err != nil || result.ExitCode != 0 {
		return rt.ErrUnavailable
	}
	return nil
}

// All callers serialize by principal across account rotation, guest writes and disconnect.
func (s *Server) syncAgent(ctx context.Context, owner, provider, id string, automatic bool) ([]agentauth.MachineSync, error) {
	targets, err := s.agentTargets(ctx, owner, id)
	if err != nil {
		return nil, err
	}
	results := []agentauth.MachineSync{}
	if len(targets) == 0 {
		return results, nil
	}
	var connected, auto bool
	var version, expiry int64
	var method string
	err = s.DB.ReadDB().QueryRowContext(ctx, "SELECT secret IS NOT NULL,auto_sync,version,expires_at,method FROM agent_accounts WHERE principal_id=? AND provider=?", owner, provider).Scan(&connected, &auto, &version, &expiry, &method)
	if errors.Is(err, sql.ErrNoRows) {
		return results, nil
	}
	if err != nil {
		return nil, err
	}
	var c agentauth.Credential
	var loadErr error
	loaded := false
	for _, t := range targets {
		clean := !connected
		if automatic {
			var prevVersion, attempt, syncedAt int64
			var pending bool
			var exec, msg string
			err := s.DB.ReadDB().QueryRowContext(ctx, "SELECT version,execution,error,attempted_at,synced_at,cleanup_pending FROM agent_account_deliveries WHERE principal_id=? AND provider=? AND machine_id=?", owner, provider, t.ID).Scan(&prevVersion, &exec, &msg, &attempt, &syncedAt, &pending)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			if connected && !auto && !slices.Contains(t.SpecAgents, provider) {
				if !pending {
					continue
				}
				clean = true
			}
			nearExpiry := !clean && expiry > 0 && expiry <= time.Now().Add(5*time.Minute).Unix()
			delivered := msg == "" && !pending && (clean || syncedAt > 0 && !nearExpiry)
			retryLater := (msg != "" || nearExpiry) && attempt > time.Now().Unix()-15
			if prevVersion == version && exec == t.Execution && (delivered || retryLater) {
				continue
			}
		}
		if !clean && !loaded {
			c, version, connected, loadErr = s.agentVault.Load(ctx, owner, provider)
			loaded = true
		}
		row := agentauth.MachineSync{MachineID: t.ID, MachineName: t.Name}
		payload := delivery{Provider: provider, Clean: clean}
		if !clean {
			payload.Credential = c.File(provider)
			payload.Email = c.Email
			payload.AccountID = c.AccountID
			payload.Setup = method == "setup_token"
		}
		switch {
		case !clean && loadErr != nil:
			row.Error = "credential unavailable or refresh failed"
		case t.Power != "running":
			row.Error = "machine is not running"
		case s.deliverAgent(ctx, t, payload) != nil:
			row.Error = "guest credential delivery failed"
		default:
			row.Synced = !clean
		}
		now := time.Now().Unix()
		var at int64
		if row.Synced {
			at = now
		}
		_, err := s.DB.DB().ExecContext(ctx, `INSERT INTO agent_account_deliveries(principal_id,provider,machine_id,execution,version,synced_at,error,attempted_at,cleanup_pending) VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(principal_id,provider,machine_id) DO UPDATE SET execution=excluded.execution,version=excluded.version,synced_at=excluded.synced_at,error=excluded.error,attempted_at=excluded.attempted_at,cleanup_pending=excluded.cleanup_pending`, owner, provider, t.ID, t.Execution, version, at, row.Error, now, clean && row.Error != "")
		if err != nil {
			return nil, err
		}
		results = append(results, row)
	}
	return results, nil
}

// Watch committed lifecycle observations. The timer retries guests whose agent
// was still starting when their execution first became current.
func (s *Server) RunAgentAuth(ctx context.Context) {
	for ctx.Err() == nil {
		changed, release := s.DB.Watch("events")
		s.reconcileAgentAuth(ctx)
		select {
		case <-changed:
		case <-time.After(20 * time.Second):
		case <-ctx.Done():
		}
		release()
	}
}
func (s *Server) reconcileAgentAuth(ctx context.Context) {
	control, err := s.DB.Control(ctx)
	if err != nil || control.Maintenance {
		return
	}
	rows, err := s.DB.ReadDB().QueryContext(ctx, `SELECT a.principal_id,a.provider FROM agent_accounts a JOIN principals p ON p.id=a.principal_id
		WHERE ((a.auto_sync=1 OR EXISTS (
		        SELECT 1 FROM machines m JOIN machine_specs spec ON spec.machine_id=m.id
		        JOIN json_each(spec.current_json,'$.agents') selected ON selected.value=a.provider
		        WHERE m.creator_principal_id=a.principal_id AND m.deleted_at IS NULL
		    )) AND p.disabled=0) OR a.secret IS NULL OR (p.disabled=0 AND EXISTS(SELECT 1 FROM agent_account_deliveries d WHERE d.principal_id=a.principal_id AND d.provider=a.provider AND d.cleanup_pending=1))`)
	if err != nil {
		return
	}
	var accounts [][2]string
	for rows.Next() {
		var a [2]string
		if rows.Scan(&a[0], &a[1]) != nil {
			rows.Close()
			return
		}
		accounts = append(accounts, a)
	}
	rows.Close()
	for _, a := range accounts {
		unlock, err := s.lockLeaseDelivery(ctx, "agent-auth:"+a[0])
		if err != nil {
			return
		}
		_, _ = s.syncAgent(ctx, a[0], a[1], "", true)
		unlock()
	}
}

// Use the materialized guest profile for an owner launching a managed harness.
// Explicit environment and model account choices keep their existing precedence.
func (s *Server) useAgentSubscription(ctx context.Context, owner string, b registry.Binding, harness string, env map[string]string) error {
	provider := harness
	if harness == "claude" {
		provider = agentauth.Claude
	}
	var auto bool
	err := s.DB.ReadDB().QueryRowContext(ctx, `SELECT a.auto_sync FROM agent_accounts a JOIN machines m ON m.creator_principal_id=a.principal_id WHERE a.secret IS NOT NULL AND a.provider=? AND a.principal_id=? AND m.id=? AND m.current_binding_id=? AND m.deleted_at IS NULL`, provider, owner, b.MachineID, b.ID).Scan(&auto)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	unlock, err := s.lockLeaseDelivery(ctx, "agent-auth:"+owner)
	if err != nil {
		return err
	}
	defer unlock()
	targets, err := s.agentTargets(ctx, owner, b.MachineID)
	if err != nil {
		return err
	}
	auto = auto || slices.Contains(targets[0].SpecAgents, provider)
	if auto {
		if _, err := s.syncAgent(ctx, owner, provider, b.MachineID, true); err != nil {
			return err
		}
	}
	items, err := s.agentMachineStatuses(ctx, owner, targets[0])
	if err != nil {
		return err
	}
	for _, item := range items {
		if item.Provider != provider {
			continue
		}
		if !item.Synced {
			if auto && item.Connected {
				return rt.ErrUnavailable
			}
			return nil
		}
		switch provider {
		case agentauth.Codex:
			if env["CODEX_HOME"] == "" {
				env["CODEX_HOME"] = "/home/sandbox/.codex"
			}
		case agentauth.Claude:
			if env["CLAUDE_CONFIG_DIR"] == "" {
				env["CLAUDE_CONFIG_DIR"] = "/home/sandbox/.claude"
			}
		case agentauth.Google:
			if env["HOME"] == "" {
				env["HOME"] = "/home/sandbox"
			}
		}
	}
	return nil
}
