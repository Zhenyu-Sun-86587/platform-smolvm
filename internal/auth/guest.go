package auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/registry"
)

const (
	GuestCreate         = "machine.create"
	GuestFork           = "machine.fork"
	GuestExec           = "machine.exec"
	GuestRead           = "machine.read"
	GuestProxy          = "credential_proxy.use"
	GuestList           = "machine.list"
	GuestTask           = "machine.task"
	GuestFiles          = "machine.files"
	GuestDelete         = "machine.delete"
	GuestAgentSession   = "agent.session"
	GuestAutomation     = "automation.run"
	GuestGitCredentials = "git.credentials.use"
	GuestLocalBridge    = "local_bridge.read"
	GuestPublishIngress = "machine.ingress.publish"

	GuestScopeTarget  = "target"
	GuestScopeSelf    = "self"
	GuestScopeCreated = "created"
	GuestScopeBoth    = "self_and_created"
)

// AttestedGuestContext is supplied by the host side of the verified transport.
// It cannot be populated by decoding a Guest request body.
type AttestedGuestContext struct {
	MachineID         string `json:"-"`
	BindingID         string `json:"-"`
	RuntimeInstanceID string `json:"-"`
	RuntimeBundleID   string `json:"-"`
	RuntimeObjectID   string `json:"-"`
	IncarnationID     string `json:"-"`
	ExecutionEpoch    int64  `json:"-"`
	WorkerID          string `json:"-"`
	Generation        int64  `json:"-"`
}

type GuestGrantSpec struct {
	SourceMachineID   string      `json:"source_machine_id"`
	Action            string      `json:"action"`
	TargetMachineID   string      `json:"target_machine_id,omitempty"`
	ExpiresAt         time.Time   `json:"expires_at"`
	MaximumUses       int64       `json:"maximum_uses"`
	MaximumConcurrent int64       `json:"maximum_concurrent,omitempty"`
	ProxyID           string      `json:"proxy_id,omitempty"`
	Limits            GuestLimits `json:"limits,omitempty"`
	Automatic         bool        `json:"automatic,omitempty"`
	Scope             string      `json:"scope,omitempty"`
}

type GuestLimits struct {
	MaximumChildren   int64               `json:"max_children,omitempty"`
	MaximumMemoryMiB  int64               `json:"max_total_memory_mib,omitempty"`
	Create            *GuestCreateProfile `json:"create,omitempty"`
	ChildIdentityUses int64               `json:"child_identity_uses,omitempty"`
	BridgeResultBytes int64               `json:"max_bridge_result_bytes,omitempty"`
}

type GuestCreateProfile struct {
	TemplateID        string `json:"template_id"`
	RuntimeInstanceID string `json:"runtime_instance_id"`
	CPUs              uint8  `json:"cpu_count"`
	MemoryMiB         uint32 `json:"memory_mib"`
	NetworkID         string `json:"network_id,omitempty"`
	NetworkMode       string `json:"network_mode,omitempty"`
}

type GuestPrincipal struct {
	ID, OwnerID, GrantID, CredentialID string
	Action, Target, LimitsJSON         string
	Scope, ReceiptOperation            string
	Automatic                          bool
	ManagedAccess                      bool
	Revision, MaximumConcurrent        int64
}

func guestTarget(action, target string) bool {
	switch action {
	case GuestCreate, GuestList:
		return target == ""
	case GuestFork, GuestExec, GuestRead, GuestTask, GuestFiles, GuestDelete, GuestAgentSession, GuestAutomation, GuestGitCredentials, GuestLocalBridge, GuestPublishIngress:
		return validMachineID(target)
	case GuestProxy:
		return config.ValidCredentialProxyID(target)
	default:
		return false
	}
}

func requireGrantOwner(ctx context.Context, tx interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, owner Principal) error {
	if err := owner.Authorize(ActionTokens, ""); err != nil {
		return err
	}
	var current bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM installation_owner i
		JOIN principals p ON p.id=i.principal_id
		WHERE i.singleton=1 AND p.disabled=0 AND p.id=?
		AND (?='' OR EXISTS(SELECT 1 FROM credentials c
			WHERE c.id=? AND c.principal_id=p.id AND c.kind IN ('api_token','web_session')
			AND c.revoked_at IS NULL AND (c.expires_at IS NULL OR c.expires_at>?))))`,
		owner.ID, owner.CredentialID, owner.CredentialID, time.Now().UnixMilli()).Scan(&current)
	if err != nil {
		return err
	}
	if !current {
		return ErrForbidden
	}
	return nil
}

func (s *Service) CreateGuestGrant(ctx context.Context, owner Principal, grant GuestGrantSpec) (string, error) {
	return registry.WriteResult(ctx, s.store, func(tx *sql.Tx) (string, error) {
		return s.CreateGuestGrantTx(ctx, tx, owner, grant)
	})
}

func (s *Service) CreateGuestGrantTx(ctx context.Context, tx *sql.Tx, owner Principal, grant GuestGrantSpec) (string, error) {
	if err := requireGrantOwner(ctx, tx, owner); err != nil {
		return "", err
	}
	if owner.OrganizationID != "" {
		for _, machine := range []string{grant.SourceMachineID, grant.TargetMachineID} {
			if machine == "" {
				continue
			}
			o, err := registry.MachineOwnershipTx(ctx, tx, machine)
			if err != nil {
				return "", err
			}
			if !o.VisibleTo(owner.OrganizationID, owner.ID) ||
				(machine == grant.SourceMachineID && o.OwnerPrincipalID != owner.ID) {
				return "", registry.ErrNotFound
			}
		}
	}
	return s.createGuestGrantTx(ctx, tx, owner, grant, false)
}

func (s *Service) createGuestGrantTx(ctx context.Context, tx *sql.Tx, owner Principal, grant GuestGrantSpec, managed bool) (string, error) {
	targetID := grant.TargetMachineID
	if grant.Action == GuestProxy {
		targetID = grant.ProxyID
	}
	if grant.Scope == "" {
		grant.Scope = GuestScopeTarget
	}
	validTarget := guestTarget(grant.Action, targetID)
	if grant.Scope != GuestScopeTarget {
		validTarget = grant.Automatic && targetID == "" &&
			(grant.Scope == GuestScopeSelf || grant.Scope == GuestScopeCreated || grant.Scope == GuestScopeBoth) &&
			(guestTarget(grant.Action, grant.SourceMachineID) || grant.Action == GuestList)
	}
	if grant.Action == GuestList && (!grant.Automatic || grant.Scope == GuestScopeTarget) {
		validTarget = false
	}
	if grant.Action == GuestAgentSession && grant.Scope != GuestScopeCreated {
		validTarget = false
	}
	if grant.Action == GuestGitCredentials {
		validTarget = validTarget && (grant.Scope == GuestScopeSelf ||
			grant.Scope == GuestScopeTarget && grant.TargetMachineID == grant.SourceMachineID)
	}
	if grant.Action == GuestAutomation {
		validTarget = validTarget && grant.Automatic && grant.Scope == GuestScopeSelf
	}
	if grant.Action == GuestLocalBridge {
		validTarget = validTarget && grant.Scope == GuestScopeSelf &&
			grant.MaximumUses <= 256 && grant.ExpiresAt.Before(time.Now().Add(24*time.Hour))
	}
	if grant.Action == GuestPublishIngress {
		validTarget = validTarget && grant.Scope == GuestScopeSelf
	}
	if grant.MaximumConcurrent == 0 {
		grant.MaximumConcurrent = 4
	}
	if !validMachineID(grant.SourceMachineID) || !validTarget ||
		(grant.Action == GuestProxy && grant.TargetMachineID != "") || (grant.Action != GuestProxy && grant.ProxyID != "") ||
		grant.MaximumUses < 1 || grant.MaximumConcurrent < 1 || grant.MaximumConcurrent > 64 || !grant.ExpiresAt.After(time.Now()) {
		return "", registry.ErrInvalid
	}
	if err := grant.validateLimits(); err != nil {
		return "", err
	}
	if create := grant.Limits.Create; create != nil {
		var known bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM templates WHERE id=?) AND
			EXISTS(SELECT 1 FROM runtime_instances WHERE id=?)`, create.TemplateID, create.RuntimeInstanceID).Scan(&known); err != nil {
			return "", err
		}
		if !known {
			return "", registry.ErrInvalid
		}
	}
	var source string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM machines WHERE id=? AND deleted_at IS NULL`, grant.SourceMachineID).Scan(&source); err != nil {
		return "", err
	}
	var target any
	if grant.TargetMachineID != "" {
		var machine string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM machines WHERE id=? AND deleted_at IS NULL`, grant.TargetMachineID).Scan(&machine); err != nil {
			return "", err
		}
		target = machine
	}
	var principal string
	err := tx.QueryRowContext(ctx, `SELECT principal_id FROM guest_identities WHERE machine_id=?`, source).Scan(&principal)
	if errors.Is(err, sql.ErrNoRows) {
		if principal, err = registry.NewID("gp_"); err != nil {
			return "", err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO principals(id,username,created_at) VALUES(?,?,?)`,
			principal, principal, time.Now().UnixMilli()); err != nil {
			return "", err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO guest_identities VALUES(?,?,?)`, source, principal, owner.ID); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	id, err := registry.NewID("gg_")
	if err != nil {
		return "", err
	}
	limits, err := json.Marshal(grant.Limits)
	if err != nil {
		return "", err
	}
	var proxy any
	if grant.ProxyID != "" {
		proxy = grant.ProxyID
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO guest_grants
		(id,source_machine_id,action,target_machine_id,expires_at,maximum_uses,revision,proxy_id,maximum_concurrent,limits_json,automatic,scope,managed_access)
		VALUES(?,?,?,?,?,?,1,?,?,?,?,?,?)`, id, source, grant.Action, target, grant.ExpiresAt.UnixMilli(), grant.MaximumUses,
		proxy, grant.MaximumConcurrent, string(limits), grant.Automatic, grant.Scope, managed); err != nil {
		return "", err
	}
	if err = registry.AppendEvent(ctx, tx, "auth", source, "", map[string]string{"action": "guest_grant_created", "grant_id": id}, true); err != nil {
		return "", err
	}
	return id, nil
}

const currentGuest = `m.id=? AND b.id=? AND b.runtime_instance_id=? AND b.runtime_bundle_id=?
	AND b.runtime_instance_object_id=? AND b.incarnation_id=? AND b.execution_epoch=?
	AND m.deleted_at IS NULL AND b.status='current' AND b.power_state='running' AND b.generation=m.binding_generation
	AND (?=0 OR b.generation=?) AND (?='' OR (b.worker_id=? AND m.worker_id=?))`

func (peer AttestedGuestContext) fields() []any {
	return []any{peer.MachineID, peer.BindingID, peer.RuntimeInstanceID, peer.RuntimeBundleID,
		peer.RuntimeObjectID, peer.IncarnationID, peer.ExecutionEpoch, peer.Generation, peer.Generation, peer.WorkerID, peer.WorkerID, peer.WorkerID}
}

func (peer AttestedGuestContext) valid() bool {
	return validMachineID(peer.MachineID) && peer.BindingID != "" && peer.RuntimeInstanceID != "" &&
		peer.RuntimeBundleID != "" && peer.RuntimeObjectID != "" && peer.IncarnationID != "" && peer.ExecutionEpoch > 0
}

func (s *Service) IssueGuestCredential(ctx context.Context, owner Principal, peer AttestedGuestContext, grantID string, ttl time.Duration) (string, error) {
	return registry.WriteResult(ctx, s.store, func(tx *sql.Tx) (string, error) {
		return s.IssueGuestCredentialTx(ctx, tx, owner, peer, grantID, ttl)
	})
}

func (s *Service) IssueGuestCredentialTx(ctx context.Context, tx *sql.Tx, owner Principal, peer AttestedGuestContext, grantID string, ttl time.Duration) (string, error) {
	if !peer.valid() || grantID == "" || ttl < time.Second || ttl > 10*time.Minute {
		return "", registry.ErrInvalid
	}
	if err := requireGrantOwner(ctx, tx, owner); err != nil {
		return "", err
	}
	result, err := mintGuestCredential(ctx, tx, peer, grantID, owner.ID, "", ttl)
	return result.Token, err
}

func mintGuestCredential(ctx context.Context, tx *sql.Tx, peer AttestedGuestContext, grantID, ownerID, operation string, ttl time.Duration) (GuestCredential, error) {
	var result GuestCredential
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return result, err
	}
	secret := "sbg_" + base64.RawURLEncoding.EncodeToString(random[:])
	id, err := registry.NewID("gc_")
	if err != nil {
		return result, err
	}
	now := time.Now()
	var expires int64
	fields := append([]any{id, credentialDigest(secret), operation, now.Add(ttl).UnixMilli(), grantID, ownerID, now.UnixMilli(), operation}, peer.fields()...)
	err = tx.QueryRowContext(ctx, `INSERT INTO guest_credentials
		(id,digest,grant_id,binding_id,runtime_instance_id,runtime_bundle_id,runtime_object_id,incarnation_id,execution_epoch,
			binding_generation,worker_id,receipt_operation_id,expires_at)
		SELECT ?,?,g.id,b.id,b.runtime_instance_id,b.runtime_bundle_id,b.runtime_instance_object_id,
			b.incarnation_id,b.execution_epoch,b.generation,b.worker_id,NULLIF(?,''),MIN(?,g.expires_at)
		FROM guest_grants g JOIN guest_identities i ON i.machine_id=g.source_machine_id
		JOIN principals p ON p.id=i.principal_id JOIN machines m ON m.id=i.machine_id
		JOIN runtime_bindings b ON b.id=m.current_binding_id AND b.machine_id=m.id
		WHERE g.id=? AND i.owner_principal_id=? AND g.expires_at>? AND g.revoked_at IS NULL
			AND p.disabled=0 AND (g.used_count<g.maximum_uses OR ?<>'' OR (g.automatic=1 AND g.action='local_bridge.read')) AND `+currentGuest+`
		RETURNING expires_at`, fields...).Scan(&expires)
	if errors.Is(err, sql.ErrNoRows) {
		return result, ErrForbidden
	}
	if err != nil {
		return result, err
	}
	if err := registry.AppendEvent(ctx, tx, "auth", peer.MachineID, "", map[string]string{"action": "guest_credential_issued", "grant_id": grantID, "credential_id": id}, true); err != nil {
		return result, err
	}
	return GuestCredential{GrantID: grantID, Token: secret, ExpiresAt: time.UnixMilli(expires).UTC()}, nil
}

func (s *Service) RevokeGuestGrant(ctx context.Context, owner Principal, id string, revision int64) error {
	return s.store.Write(ctx, func(tx *sql.Tx) error {
		return s.RevokeGuestGrantTx(ctx, tx, owner, id, revision)
	})
}

func (s *Service) RevokeGuestGrantTx(ctx context.Context, tx *sql.Tx, owner Principal, id string, revision int64) error {
	if err := requireGrantOwner(ctx, tx, owner); err != nil {
		return err
	}
	var machine string
	err := tx.QueryRowContext(ctx, `UPDATE guest_grants SET revoked_at=?,revision=revision+1
		WHERE id=? AND revision=? AND revoked_at IS NULL AND source_machine_id IN (
			SELECT machine_id FROM guest_identities WHERE owner_principal_id=?
		) RETURNING source_machine_id`, time.Now().UnixMilli(), id, revision, owner.ID).Scan(&machine)
	if errors.Is(err, sql.ErrNoRows) {
		return registry.ErrRevision
	}
	if err != nil {
		return err
	}
	return registry.AppendEvent(ctx, tx, "auth", machine, "", map[string]string{"action": "guest_grant_revoked", "grant_id": id}, true)
}

// UseGuestGrant checks a request against its host identity, current execution
// and exact grant. The callback records the admitted action in the same transaction.
func (s *Service) UseGuestGrant(ctx context.Context, peer AttestedGuestContext, secret, action, target string, accept func(*sql.Tx, GuestPrincipal) error) error {
	if accept == nil {
		return ErrForbidden
	}
	return s.store.Write(ctx, func(tx *sql.Tx) error {
		p, err := verifyGuestGrant(ctx, tx, peer, secret, action, target)
		if err != nil {
			return err
		}
		if err := consumeGuestUse(ctx, tx, p); err != nil {
			if errors.Is(err, ErrGuestQuota) {
				return errors.Join(ErrForbidden, err)
			}
			return err
		}
		return accept(tx, p)
	})
}

// CheckGuestGrant rechecks a previously admitted use without acquiring a second use.
func (s *Service) CheckGuestGrant(ctx context.Context, peer AttestedGuestContext, secret string, admitted GuestPrincipal) error {
	current, err := verifyGuestGrant(ctx, s.store.ReadDB(), peer, secret, admitted.Action, admitted.Target)
	if err != nil {
		return err
	}
	if current != admitted {
		return ErrForbidden
	}
	return nil
}

func verifyGuestGrant(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, peer AttestedGuestContext, secret, action, target string) (GuestPrincipal, error) {
	if !guestTarget(action, target) {
		return GuestPrincipal{}, ErrForbidden
	}
	p, err := verifyGuestCredential(ctx, db, peer, secret)
	if err != nil {
		return p, err
	}
	if p.Action != action || p.ReceiptOperation != "" {
		return GuestPrincipal{}, ErrForbidden
	}
	if err := guestScopeAllows(ctx, db, peer, p, target); err != nil {
		return GuestPrincipal{}, err
	}
	p.Target = target
	return p, nil
}

func verifyGuestCredential(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, peer AttestedGuestContext, secret string) (GuestPrincipal, error) {
	var p GuestPrincipal
	if !peer.valid() || len(secret) != 47 || !strings.HasPrefix(secret, "sbg_") {
		return p, ErrUnauthenticated
	}
	return verifyGuestDigest(ctx, db, peer, credentialDigest(secret))
}

func verifyGuestDigest(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, peer AttestedGuestContext, digest string) (GuestPrincipal, error) {
	var p GuestPrincipal
	now := time.Now().UnixMilli()
	fields := append([]any{digest, now, now}, peer.fields()...)
	err := db.QueryRowContext(ctx, `SELECT i.principal_id,i.owner_principal_id,g.id,c.id,g.action,
		COALESCE(g.target_machine_id,g.proxy_id,''),g.revision,g.maximum_concurrent,g.limits_json,g.scope,g.automatic,g.managed_access,COALESCE(c.receipt_operation_id,'')
		FROM guest_credentials c JOIN guest_grants g ON g.id=c.grant_id
		JOIN guest_identities i ON i.machine_id=g.source_machine_id
		JOIN principals p ON p.id=i.principal_id JOIN machines m ON m.id=i.machine_id
		JOIN runtime_bindings b ON b.id=m.current_binding_id AND b.machine_id=m.id
		WHERE c.digest=? AND c.expires_at>? AND g.expires_at>? AND g.revoked_at IS NULL AND p.disabled=0
			AND (`+registry.GuestOwnerCurrent+`)
			AND c.binding_id=b.id AND c.runtime_instance_id=b.runtime_instance_id
			AND c.runtime_bundle_id=b.runtime_bundle_id AND c.runtime_object_id=b.runtime_instance_object_id
			AND c.incarnation_id=b.incarnation_id AND c.execution_epoch=b.execution_epoch
			AND (c.binding_generation=0 OR c.binding_generation=b.generation)
			AND (c.worker_id='' OR c.worker_id=b.worker_id) AND `+currentGuest,
		fields...).Scan(&p.ID, &p.OwnerID, &p.GrantID, &p.CredentialID, &p.Action, &p.Target,
		&p.Revision, &p.MaximumConcurrent, &p.LimitsJSON, &p.Scope, &p.Automatic, &p.ManagedAccess, &p.ReceiptOperation)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrUnauthenticated
	}
	if err != nil {
		return p, err
	}
	return p, nil
}

func (grant GuestGrantSpec) validateLimits() error {
	limits := grant.Limits
	if limits.BridgeResultBytes < 0 || limits.BridgeResultBytes > 100<<20 ||
		(limits.BridgeResultBytes != 0 && grant.Action != GuestLocalBridge) {
		return registry.ErrInvalid
	}
	if limits.ChildIdentityUses < 0 || (limits.ChildIdentityUses > 0 &&
		(!grant.Automatic || grant.Action != GuestCreate && grant.Action != GuestFork)) {
		return registry.ErrInvalid
	}
	if grant.Action == GuestCreate || grant.Action == GuestFork {
		if limits.MaximumChildren < 1 || limits.MaximumMemoryMiB < 1 {
			return registry.ErrInvalid
		}
	} else if limits.MaximumChildren != 0 || limits.MaximumMemoryMiB != 0 {
		return registry.ErrInvalid
	}
	if grant.Action == GuestCreate {
		create := limits.Create
		if create == nil || create.TemplateID == "" || create.RuntimeInstanceID == "" ||
			create.CPUs == 0 || create.MemoryMiB == 0 || int64(create.MemoryMiB) > limits.MaximumMemoryMiB ||
			(create.NetworkMode != "" && (create.NetworkID == "" || create.NetworkMode != "native" && create.NetworkMode != "fixed_internal")) {
			return registry.ErrInvalid
		}
	} else if limits.Create != nil {
		return registry.ErrInvalid
	}
	return nil
}
