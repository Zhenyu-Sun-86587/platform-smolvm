package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	systemdebian "sandbox-platform/guest/templates/system-debian"
	"sandbox-platform/internal/agentauth"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type agentTarget struct {
	ID, Name, Execution, Power string
	Run                        int64
	SpecAgents                 []string
}

const agentTargetQuery = `SELECT m.id,m.name,` + agentauth.ExecutionKey + `,coalesce(b.power_state,''),coalesce(b.agent_auth_run,0),coalesce(json_extract(spec.current_json,'$.agents'),'[]') FROM machines m JOIN machine_ownership o ON o.machine_id=m.id LEFT JOIN machine_specs spec ON spec.machine_id=m.id LEFT JOIN runtime_bindings b ON b.id=m.current_binding_id WHERE m.deleted_at IS NULL AND o.organization_id=? AND o.owner_principal_id=? AND o.visibility='private'`

func (s *Server) agentTargets(ctx context.Context, org, owner string, ids []string) ([]agentTarget, error) {
	query := agentTargetQuery
	args := []any{org, owner}
	if len(ids) > 0 {
		placeholders := make([]string, len(ids))
		for i, id := range ids {
			placeholders[i] = "?"
			args = append(args, id)
		}
		query += " AND m.id IN (" + strings.Join(placeholders, ",") + ")"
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
	if len(ids) > 0 && len(targets) != len(ids) {
		return nil, registry.ErrNotFound
	}
	return targets, nil
}

type agentMachineStatus struct {
	Provider          string                    `json:"provider"`
	Connected         bool                      `json:"account_connected"`
	AccountID         string                    `json:"account_id,omitempty"`
	AccountLabel      string                    `json:"account_label,omitempty"`
	Email             string                    `json:"account_email"`
	AssignmentMode    string                    `json:"assignment_mode"`
	AssignedAccountID string                    `json:"assigned_account_id,omitempty"`
	Synced            bool                      `json:"synced"`
	SyncedAt          *time.Time                `json:"synced_at"`
	Error             string                    `json:"last_error"`
	Paths             []string                  `json:"target_paths"`
	AvailableAccounts []agentauth.AccountOption `json:"available_accounts"`
}

func (s *Server) agentMachineStatuses(ctx context.Context, org, owner string, t agentTarget) ([]agentMachineStatus, error) {
	return s.agentMachineStatusesWithReader(ctx, s.DB.ReadDB(), org, owner, t)
}

func (s *Server) agentMachineStatusesWithReader(ctx context.Context, q agentauth.DBReader, org, owner string, t agentTarget) ([]agentMachineStatus, error) {
	vault := s.agentVault.ForOrganization(org)
	list := []agentMachineStatus{}
	for _, provider := range agentauth.Providers {
		options, err := vault.AccountOptions(ctx, q, owner, provider)
		if err != nil {
			return nil, err
		}
		resolved, err := vault.ResolveMachineAccount(ctx, q, owner, provider, t.ID, slices.Contains(t.SpecAgents, provider))
		if err != nil {
			return nil, err
		}
		item := agentMachineStatus{
			Provider:          provider,
			Connected:         len(options) > 0,
			AccountID:         resolved.AccountID,
			AccountLabel:      resolved.AccountLabel,
			Email:             resolved.AccountEmail,
			AssignmentMode:    resolved.AssignmentMode,
			AssignedAccountID: resolved.AssignedID,
			Paths:             agentauth.Paths(provider),
			AvailableAccounts: options,
		}
		var dAccountID, dExec, dErr string
		var dVersion, dSyncedAt int64
		err = q.QueryRowContext(ctx, `SELECT account_id,execution,version,synced_at,error
			FROM agent_account_deliveries
			WHERE organization_id=? AND principal_id=? AND provider=? AND machine_id=?`,
			org, owner, provider, t.ID).Scan(&dAccountID, &dExec, &dVersion, &dSyncedAt, &dErr)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			item.Error = dErr
			if resolved.HasAccount && dAccountID == resolved.AccountID && dVersion == resolved.AccountVersion && dExec == t.Execution && dErr == "" && dSyncedAt > 0 {
				item.SyncedAt = agentauth.Timestamp(dSyncedAt)
				item.Synced = true
			}
		}
		list = append(list, item)
	}
	return list, nil
}

func (s *Server) deliverAgent(ctx context.Context, target agentTarget, payload agentauth.GuestDelivery) error {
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
	return s.deliverAgentToBinding(ctx, *b, payload)
}

func (s *Server) deliverAgentToBinding(ctx context.Context, b registry.Binding, payload agentauth.GuestDelivery) error {
	adapter, err := s.ForBinding(b)
	if err != nil {
		return err
	}
	guest, ok := adapter.(rt.NativeGuestControl)
	if !ok {
		return rt.ErrUnsupported
	}
	return payload.Apply(ctx, guest, b.ExecutionRef())
}

type loadedAgentCredential struct {
	cred      agentauth.Credential
	method    string
	version   int64
	connected bool
	err       error
}

// All callers serialize by principal across account rotation, guest writes and disconnect.
func (s *Server) syncAgent(ctx context.Context, org, owner, provider string, machineIDs []string, filterAccountID string, automatic bool) ([]agentauth.MachineSync, error) {
	targets, err := s.agentTargets(ctx, org, owner, machineIDs)
	if err != nil {
		return nil, err
	}
	results := []agentauth.MachineSync{}
	if len(targets) == 0 {
		return results, nil
	}
	var member bool
	err = s.DB.ReadDB().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM organization_members m
		JOIN principals p ON p.id=m.principal_id AND p.disabled=0 WHERE m.organization_id=? AND m.principal_id=?)`, org, owner).Scan(&member)
	if err != nil {
		return nil, err
	}
	vault := s.agentVault.ForOrganization(org)
	loaded := map[string]loadedAgentCredential{}
	for _, t := range targets {
		resolved, err := vault.ResolveMachineAccount(ctx, s.DB.ReadDB(), owner, provider, t.ID, slices.Contains(t.SpecAgents, provider))
		if err != nil {
			return nil, err
		}
		if filterAccountID != "" && resolved.AccountID != filterAccountID {
			continue
		}
		var prevAccountID, exec, msg string
		var prevVersion, attempt, syncedAt int64
		var pending bool
		err = s.DB.ReadDB().QueryRowContext(ctx, `SELECT account_id,version,execution,error,attempted_at,synced_at,cleanup_pending
			FROM agent_account_deliveries
			WHERE organization_id=? AND principal_id=? AND provider=? AND machine_id=?`,
			org, owner, provider, t.ID).Scan(&prevAccountID, &prevVersion, &exec, &msg, &attempt, &syncedAt, &pending)
		hasDelivery := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}

		clean := !member || !resolved.HasAccount || resolved.AssignmentMode == "disabled"
		if automatic {
			if !clean && !resolved.ShouldSync {
				if !pending {
					continue
				}
				clean = true
			}
			if clean && !pending && !hasDelivery {
				continue
			}
			if clean && !pending && prevAccountID == "" && syncedAt == 0 && msg == "" {
				continue
			}
			nearExpiry := !clean && resolved.AccountExpires > 0 && resolved.AccountExpires <= time.Now().Add(5*time.Minute).Unix()
			sameAccount := (clean && prevAccountID == "") || (!clean && prevAccountID == resolved.AccountID)
			delivered := msg == "" && !pending && sameAccount && (clean && syncedAt == 0 || !clean && prevVersion == resolved.AccountVersion && exec == t.Execution && syncedAt > 0 && !nearExpiry)
			retryLater := (msg != "" || nearExpiry) && attempt > time.Now().Unix()-15 && sameAccount
			if delivered || retryLater {
				continue
			}
		}

		var entry loadedAgentCredential
		if !clean {
			cached, ok := loaded[resolved.AccountID]
			if !ok {
				c, method, version, connected, loadErr := vault.LoadAccount(ctx, owner, provider, resolved.AccountID)
				cached = loadedAgentCredential{cred: c, method: method, version: version, connected: connected, err: loadErr}
				loaded[resolved.AccountID] = cached
			}
			entry = cached
			if !entry.connected && entry.err == nil {
				clean = true
			}
		}

		row := agentauth.MachineSync{
			MachineID:    t.ID,
			MachineName:  t.Name,
			AccountID:    resolved.AccountID,
			AccountLabel: resolved.AccountLabel,
			AccountEmail: resolved.AccountEmail,
		}
		if clean {
			row.AccountID, row.AccountLabel, row.AccountEmail = "", "", ""
		}
		payload := agentauth.GuestDelivery{Provider: provider, Clean: clean}
		if !clean {
			payload.Credential = entry.cred.File(provider)
			payload.Email = entry.cred.Email
			payload.AccountID = entry.cred.AccountID
			payload.Setup = entry.method == "setup_token"
		}
		switch {
		case !clean && entry.err != nil:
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
		storedAccountID := resolved.AccountID
		storedVersion := entry.version
		if row.Synced {
			at = now
		} else if clean {
			if row.Error == "" {
				storedAccountID = ""
				storedVersion = 0
			} else {
				storedAccountID = prevAccountID
				storedVersion = prevVersion
			}
		} else {
			storedVersion = resolved.AccountVersion
		}
		_, err = s.DB.DB().ExecContext(ctx, `INSERT INTO agent_account_deliveries(
			organization_id,principal_id,provider,machine_id,account_id,execution,version,synced_at,error,attempted_at,cleanup_pending
		) VALUES(?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(organization_id,principal_id,provider,machine_id) DO UPDATE SET
			account_id=excluded.account_id,
			execution=excluded.execution,
			version=excluded.version,
			synced_at=excluded.synced_at,
			error=excluded.error,
			attempted_at=excluded.attempted_at,
			cleanup_pending=excluded.cleanup_pending`,
			org, owner, provider, t.ID, storedAccountID, t.Execution, storedVersion, at, row.Error, now, clean && row.Error != "")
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
	rows, err := s.DB.ReadDB().QueryContext(ctx, `SELECT organization_id,principal_id,provider FROM agent_accounts
		UNION SELECT organization_id,principal_id,provider FROM agent_provider_settings
		UNION SELECT organization_id,principal_id,provider FROM agent_machine_bindings
		UNION SELECT organization_id,principal_id,provider FROM agent_account_deliveries`)
	if err != nil {
		return
	}
	var scopes [][3]string
	for rows.Next() {
		var a [3]string
		if rows.Scan(&a[0], &a[1], &a[2]) != nil {
			rows.Close()
			return
		}
		scopes = append(scopes, a)
	}
	rows.Close()
	for _, a := range scopes {
		unlock, err := s.lockLeaseDelivery(ctx, "agent-auth:"+a[1])
		if err != nil {
			return
		}
		_, _ = s.syncAgent(ctx, a[0], a[1], a[2], nil, "", true)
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
	ownership, err := s.DB.MachineOwnership(ctx, b.MachineID)
	if errors.Is(err, registry.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if ownership.Visibility != registry.MachinePrivate || ownership.OwnerPrincipalID != owner {
		return nil
	}
	org := ownership.OrganizationID
	if _, err := s.DB.CurrentOrganization(ctx, owner, "", org); err != nil {
		if errors.Is(err, registry.ErrNotFound) {
			return nil
		}
		return err
	}
	unlock, err := s.lockLeaseDelivery(ctx, "agent-auth:"+owner)
	if err != nil {
		return err
	}
	defer unlock()
	targets, err := s.agentTargets(ctx, org, owner, []string{b.MachineID})
	if err != nil {
		return err
	}
	vault := s.agentVault.ForOrganization(org)
	resolved, err := vault.ResolveMachineAccount(ctx, s.DB.ReadDB(), owner, provider, b.MachineID, slices.Contains(targets[0].SpecAgents, provider))
	if err != nil {
		return err
	}
	if !resolved.HasAccount {
		return nil
	}
	if resolved.ShouldSync {
		if _, err := s.syncAgent(ctx, org, owner, provider, []string{b.MachineID}, "", true); err != nil {
			return err
		}
	}
	items, err := s.agentMachineStatuses(ctx, org, owner, targets[0])
	if err != nil {
		return err
	}
	for _, item := range items {
		if item.Provider != provider {
			continue
		}
		if !item.Synced {
			if resolved.ShouldSync && item.Connected {
				return rt.ErrUnavailable
			}
			return nil
		}
		switch provider {
		case agentauth.Codex:
			if env["CODEX_HOME"] == "" {
				env["CODEX_HOME"] = systemdebian.WorkspaceHome + "/.codex"
			}
		case agentauth.Claude:
			if env["CLAUDE_CONFIG_DIR"] == "" {
				env["CLAUDE_CONFIG_DIR"] = systemdebian.WorkspaceHome + "/.claude"
			}
		case agentauth.Google:
			if env["HOME"] == "" {
				env["HOME"] = systemdebian.WorkspaceHome
			}
		}
	}
	return nil
}
