package auth

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"sandbox-platform/internal/registry"
)

const automaticGuestCredentialTTL = 5 * time.Minute

type GuestCredential struct {
	GrantID   string    `json:"grant_id"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

type GuestIdentity struct {
	Version           int       `json:"version"`
	MachineID         string    `json:"machine_id"`
	WorkerID          string    `json:"worker_id"`
	BindingID         string    `json:"binding_id"`
	BindingGeneration int64     `json:"binding_generation"`
	IncarnationID     string    `json:"incarnation_id"`
	ExecutionEpoch    int64     `json:"execution_epoch"`
	ExpiresAt         time.Time `json:"expires_at"`
	Actions           []string  `json:"actions"`
}

type GuestCredentialRequest struct {
	Action      string `json:"action,omitempty"`
	Target      string `json:"target_machine_id,omitempty"`
	OperationID string `json:"operation_id,omitempty"`
	SessionID   string `json:"session_id,omitempty"`
	GrantID     string `json:"grant_id,omitempty"`
}

const liveGuestTarget = ` AND (g.target_machine_id IS NULL OR EXISTS (
	SELECT 1 FROM machines target WHERE target.id=g.target_machine_id AND target.deleted_at IS NULL))`

const automaticGuestGrants = ` FROM guest_grants g
	JOIN guest_identities i ON i.machine_id=g.source_machine_id
	JOIN principals p ON p.id=i.principal_id AND p.disabled=0
	JOIN machines m ON m.id=i.machine_id
	JOIN runtime_bindings b ON b.id=m.current_binding_id AND b.machine_id=m.id`

const currentAutomaticGuestGrants = ` WHERE g.automatic=1 AND g.revoked_at IS NULL AND g.expires_at>? AND (` + registry.GuestOwnerCurrent + `) AND ` + currentGuest

func (s *Service) DiscoverGuestIdentity(ctx context.Context, peer AttestedGuestContext) (GuestIdentity, error) {
	if !peer.valid() || peer.Generation < 1 || peer.WorkerID == "" {
		return GuestIdentity{}, ErrUnauthenticated
	}
	now := time.Now()
	fields := append([]any{now.UnixMilli()}, peer.fields()...)
	rows, err := s.store.ReadDB().QueryContext(ctx, `SELECT g.action,MAX(g.expires_at)`+automaticGuestGrants+currentAutomaticGuestGrants+liveGuestTarget+
		` AND (g.used_count<g.maximum_uses OR g.action='local_bridge.read') GROUP BY g.action ORDER BY g.action`, fields...)
	if err != nil {
		return GuestIdentity{}, err
	}
	defer rows.Close()
	identity := GuestIdentity{Version: 1, MachineID: peer.MachineID, WorkerID: peer.WorkerID,
		BindingID: peer.BindingID, BindingGeneration: peer.Generation, IncarnationID: peer.IncarnationID,
		ExecutionEpoch: peer.ExecutionEpoch}
	var lastExpiry time.Time
	for rows.Next() {
		var action string
		var expires int64
		if err := rows.Scan(&action, &expires); err != nil {
			return GuestIdentity{}, err
		}
		identity.Actions = append(identity.Actions, action)
		if expiry := time.UnixMilli(expires); expiry.After(lastExpiry) {
			lastExpiry = expiry
		}
	}
	if err := rows.Err(); err != nil {
		return GuestIdentity{}, err
	}
	if len(identity.Actions) == 0 {
		return GuestIdentity{}, ErrForbidden
	}
	identity.ExpiresAt = now.Add(automaticGuestCredentialTTL).UTC()
	if lastExpiry.Before(identity.ExpiresAt) {
		identity.ExpiresAt = lastExpiry.UTC()
	}
	return identity, nil
}

// IssueAutomaticGuestCredential takes the source solely from the attested
// stream. An exhausted grant can only issue an observation credential for a
// receipt already owned by that same source and grant.
func (s *Service) IssueAutomaticGuestCredential(ctx context.Context, peer AttestedGuestContext, request GuestCredentialRequest) (GuestCredential, error) {
	if !peer.valid() || peer.Generation < 1 || peer.WorkerID == "" {
		return GuestCredential{}, ErrUnauthenticated
	}
	if request.SessionID != "" {
		if request.Action != GuestAgentSession || request.Target != "" || request.OperationID != "" || request.GrantID != "" || len(request.SessionID) > 128 {
			return GuestCredential{}, registry.ErrInvalid
		}
		err := s.store.ReadDB().QueryRowContext(ctx, `SELECT s.machine_id FROM agent_sessions s JOIN guest_identities i
            ON i.principal_id=s.principal_id WHERE i.machine_id=? AND s.id=?`, peer.MachineID, request.SessionID).Scan(&request.Target)
		if errors.Is(err, sql.ErrNoRows) {
			return GuestCredential{}, ErrForbidden
		}
		if err != nil {
			return GuestCredential{}, err
		}
	}
	if request.GrantID != "" && (request.Action != GuestLocalBridge && request.Action != GuestAutomation || request.OperationID != "" || len(request.GrantID) > 128) {
		return GuestCredential{}, registry.ErrInvalid
	}
	if request.OperationID == "" && (request.Action == GuestGitCredentials || request.Action == GuestLocalBridge || request.Action == GuestAutomation || request.Action == GuestPublishIngress) {
		if request.Target != "" && request.Target != peer.MachineID {
			return GuestCredential{}, ErrForbidden
		}
		request.Target = peer.MachineID
	}
	if request.OperationID != "" {
		if request.Action != "" || request.Target != "" || len(request.OperationID) > 128 {
			return GuestCredential{}, registry.ErrInvalid
		}
	} else if !guestTarget(request.Action, request.Target) {
		return GuestCredential{}, registry.ErrInvalid
	}
	return registry.WriteResult(ctx, s.store, func(tx *sql.Tx) (GuestCredential, error) {
		fields := append([]any{time.Now().UnixMilli()}, peer.fields()...)
		filter := ` AND EXISTS(SELECT 1 FROM guest_operation_authority a JOIN operations o ON o.id=a.operation_id
		WHERE o.id=? AND a.grant_id=g.id AND o.principal_id=i.principal_id)`
		fields = append(fields, request.OperationID)
		if request.OperationID == "" {
			filter = liveGuestTarget + ` AND g.action=? AND (g.used_count<g.maximum_uses OR g.action='local_bridge.read') AND (
			(g.scope='target' AND COALESCE(g.target_machine_id,g.proxy_id,'')=?) OR
			(g.action='machine.list') OR
			(g.scope IN ('self','self_and_created') AND m.id=?) OR
			(g.scope IN ('created','self_and_created') AND EXISTS (
				SELECT 1 FROM guest_created_machines c JOIN machines cm ON cm.id=c.machine_id
				WHERE c.machine_id=? AND c.creator_principal_id=i.principal_id AND c.owner_principal_id=i.owner_principal_id
				AND cm.deleted_at IS NULL)) OR
			(g.managed_access=1 AND g.action IN ('machine.read','machine.exec','machine.task','machine.files') AND
			  ` + registry.GuestSharedTargetSQL("m.id", "?") + `))`
			fields[len(fields)-1] = request.Action
			fields = append(fields, request.Target, request.Target, request.Target, request.Target)
			if request.GrantID != "" {
				filter += ` AND g.id=?`
				fields = append(fields, request.GrantID)
			} else {
				// Prefer an available action grant to a fully spent receipt-only grant.
				filter += ` ORDER BY (g.used_count<g.maximum_uses) DESC,(g.scope='target') DESC,g.expires_at DESC,g.id LIMIT 1`
			}
		}
		if request.OperationID != "" || request.GrantID != "" {
			filter += ` ORDER BY (g.scope='target') DESC,g.expires_at DESC,g.id LIMIT 1`
		}
		var id, owner string
		err := tx.QueryRowContext(ctx, `SELECT g.id,i.owner_principal_id`+automaticGuestGrants+currentAutomaticGuestGrants+filter, fields...).Scan(&id, &owner)
		if errors.Is(err, sql.ErrNoRows) {
			return GuestCredential{}, ErrForbidden
		}
		if err != nil {
			return GuestCredential{}, err
		}
		if err := guestOrganizationTarget(ctx, tx, peer.MachineID, request.Action, request.Target); err != nil {
			return GuestCredential{}, err
		}
		if request.Action == GuestAgentSession {
			allowed, err := registry.GuestDataNetworkAllowedTx(ctx, tx, peer.MachineID, request.Target)
			if err != nil {
				return GuestCredential{}, err
			}
			if peer.MachineID == request.Target || !allowed {
				return GuestCredential{}, ErrForbidden
			}
		}
		return mintGuestCredential(ctx, tx, peer, id, owner, request.OperationID, automaticGuestCredentialTTL)
	})
}

func guestScopeAllows(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, peer AttestedGuestContext, principal GuestPrincipal, target string) error {
	if err := guestOrganizationTarget(ctx, db, peer.MachineID, principal.Action, target); err != nil {
		return err
	}
	if principal.ManagedAccess && sharedGuestAction(principal.Action) {
		allowed, err := registry.GuestSharedTarget(ctx, db, peer.MachineID, target)
		if err != nil {
			return err
		}
		if allowed {
			return nil
		}
	}
	if principal.Scope == GuestScopeTarget && principal.Target == target ||
		principal.Action == GuestList && target == "" ||
		(principal.Scope == GuestScopeSelf || principal.Scope == GuestScopeBoth) && peer.MachineID == target {
		return nil
	}
	if principal.Scope == GuestScopeCreated || principal.Scope == GuestScopeBoth {
		var allowed bool
		err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM guest_created_machines
			WHERE machine_id=? AND creator_principal_id=? AND owner_principal_id=?)`, target, principal.ID, principal.OwnerID).Scan(&allowed)
		if err != nil {
			return err
		}
		if allowed {
			return nil
		}
	}
	return ErrForbidden
}

// ObserveGuestOperationIntent finds an accepted operation for this attested
// source by its original write intent without submitting the operation again.
func (s *Service) ObserveGuestOperationIntent(ctx context.Context, peer AttestedGuestContext, method, path, epoch, key string) (registry.Operation, error) {
	if !peer.valid() || peer.Generation < 1 || peer.WorkerID == "" {
		return registry.Operation{}, ErrUnauthenticated
	}
	if (method != "POST" && method != "DELETE") || !strings.HasPrefix(path, "/v1/") || len(path) > 1000 ||
		strings.ContainsAny(path, " ?#") || epoch == "" || len(epoch) > 256 || key == "" || len(key) > 256 {
		return registry.Operation{}, registry.ErrInvalid
	}
	var operation, principal, grant string
	fields := append([]any{time.Now().UnixMilli()}, peer.fields()...)
	fields = append(fields, epoch, method+" "+path, key)
	err := s.store.ReadDB().QueryRowContext(ctx, `SELECT alias.operation_id,i.principal_id,g.id`+automaticGuestGrants+
		` JOIN idempotency alias ON alias.principal_id=i.principal_id`+currentAutomaticGuestGrants+`
		AND EXISTS (
			SELECT 1 FROM guest_operation_authority a
			WHERE a.operation_id=alias.operation_id AND a.grant_id=g.id AND a.grant_revision=g.revision
		) AND alias.control_epoch=? AND alias.scope=? AND alias.key=?`,
		fields...).Scan(&operation, &principal, &grant)
	if errors.Is(err, sql.ErrNoRows) {
		return registry.Operation{}, registry.ErrNotFound
	}
	if err != nil {
		return registry.Operation{}, err
	}
	return s.store.GuestOperation(ctx, operation, principal, grant)
}

func sharedGuestAction(action string) bool {
	switch action {
	case GuestRead, GuestExec, GuestTask, GuestFiles:
		return true
	}
	return false
}

func guestOrganizationTarget(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, source, action, target string) error {
	if target == "" || target == source || action == GuestProxy {
		return nil
	}
	var allowed bool
	err := db.QueryRowContext(ctx, `SELECT COALESCE((
		SELECT EXISTS(SELECT 1 FROM machine_ownership dst
			WHERE dst.machine_id=? AND dst.organization_id=src.organization_id
			AND (src.visibility='private' OR dst.visibility='shared'))
		FROM machine_ownership src WHERE src.machine_id=?),
		NOT EXISTS(SELECT 1 FROM machine_ownership WHERE machine_id=?))`, target, source, target).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrForbidden
	}
	return nil
}
