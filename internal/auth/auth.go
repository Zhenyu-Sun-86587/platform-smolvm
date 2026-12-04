package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"

	"sandbox-platform/internal/registry"
)

var (
	ErrUnauthenticated = errors.New("authentication required")
	ErrForbidden       = errors.New("permission denied")
)

// MachineTokenIssuerActive applies to credential alias c. Only machine tokens
// issued by an API credential carry an issuer ID.
const MachineTokenIssuerActive = `(
	COALESCE(json_extract(c.scope_json,'$.issuer_credential_id'),'') = '' OR EXISTS (
		SELECT 1 FROM credentials issuer WHERE issuer.id=json_extract(c.scope_json,'$.issuer_credential_id')
		AND issuer.kind='api_token' AND issuer.principal_id=c.principal_id AND issuer.revoked_at IS NULL
		AND (issuer.expires_at IS NULL OR issuer.expires_at > CAST(unixepoch('subsec') * 1000 AS INTEGER))
	))`

const (
	AccessRead     = "read"
	AccessManage   = "manage"
	AccessTunnel   = "tunnel"
	AccessMachine  = "machine"
	ActionRead     = "read"
	ActionManage   = "manage"
	ActionTunnel   = "tunnel"
	ActionTokens   = "tokens"
	ActionAdmin    = "admin"
	ActionExec     = "exec"
	ActionFiles    = "files"
	kindAPIToken   = "api_token"
	kindWebSession = "web_session"
)

type Scope struct {
	Access     string   `json:"access"`
	MachineID  string   `json:"machine_id,omitempty"`
	MachineIDs []string `json:"machine_ids,omitempty"`
	Actions    []string `json:"actions,omitempty"`
}

func (s Scope) IncludesMachine(id string) bool {
	if s.Access == AccessMachine {
		return slices.Contains(s.MachineIDs, id)
	}
	return s.MachineID == "" || s.MachineID == id
}

func (s Scope) Equal(other Scope) bool {
	return s.Access == other.Access && s.MachineID == other.MachineID &&
		slices.Equal(s.MachineIDs, other.MachineIDs) && slices.Equal(s.Actions, other.Actions)
}

type Principal struct {
	ID                string             `json:"principal_id"`
	Username          string             `json:"username"`
	DeviceID          string             `json:"device_id,omitempty"`
	CredentialID      string             `json:"-"`
	OrganizationID    string             `json:"organization_id,omitempty"`
	OrganizationRole  string             `json:"organization_role,omitempty"`
	OrganizationKey   bool               `json:"organization_key,omitempty"`
	InstallationOwner bool               `json:"installation_owner,omitempty"`
	MachineAccess     func(string) error `json:"-"`
	Scope             Scope              `json:"scope"`
}

func (p Principal) Equal(other Principal) bool {
	return p.ID == other.ID && p.Username == other.Username && p.DeviceID == other.DeviceID &&
		p.CredentialID == other.CredentialID && p.OrganizationID == other.OrganizationID &&
		p.OrganizationRole == other.OrganizationRole && p.OrganizationKey == other.OrganizationKey && p.InstallationOwner == other.InstallationOwner &&
		p.Scope.Equal(other.Scope)
}

func (p Principal) allowsScope(action, machineID string) bool {
	if p.ID == "" || !p.Scope.IncludesMachine(machineID) || (p.OrganizationKey && (action == ActionTokens || action == ActionAdmin)) {
		return false
	}
	switch p.Scope.Access {
	case AccessManage:
		return action == ActionRead || action == ActionManage || action == ActionTunnel || action == ActionExec || action == ActionFiles ||
			(p.Scope.MachineID == "" && (action == ActionTokens || (action == ActionAdmin && p.InstallationOwner)))
	case AccessRead:
		return action == ActionRead
	case AccessTunnel:
		return p.Scope.MachineID != "" && action == ActionTunnel
	case AccessMachine:
		return action == ActionRead || slices.Contains(p.Scope.Actions, action)
	default:
		return false
	}
}

func (p Principal) Allows(action, machineID string) bool {
	return p.Authorize(action, machineID) == nil
}

func (p Principal) AuthorizeOrganizationAdmin() error {
	if p.ID == "" {
		return ErrUnauthenticated
	}
	if !p.allowsScope(ActionTokens, "") ||
		(p.OrganizationRole != registry.OrganizationOwner && p.OrganizationRole != registry.OrganizationAdmin) {
		return ErrForbidden
	}
	return nil
}

func (p Principal) Authorize(action, machineID string) error {
	if p.ID == "" {
		return ErrUnauthenticated
	}
	if !p.allowsScope(action, machineID) {
		return ErrForbidden
	}
	if machineID != "" && p.MachineAccess != nil {
		return p.MachineAccess(machineID)
	}
	return nil
}

type Token struct {
	ID        string     `json:"token_id"`
	Revision  int64      `json:"revision"`
	Label     string     `json:"label"`
	Scope     Scope      `json:"scope"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

type Service struct {
	store *registry.Store
}

func New(store *registry.Store) *Service { return &Service{store: store} }

const selectOwner = `SELECT p.id, p.username FROM installation_owner i
	JOIN principals p ON p.id = i.principal_id WHERE i.singleton = 1`

func (s *Service) Bootstrap(ctx context.Context, username, password string) (Principal, error) {
	if username == "" || len(username) > 128 || strings.TrimSpace(username) != username || strings.ContainsAny(username, "\x00\r\n") {
		return Principal{}, fmt.Errorf("%w: invalid owner username", registry.ErrInvalid)
	}
	if len(password) < 1 || len(password) > 1024 {
		return Principal{}, fmt.Errorf("%w: owner password is required", registry.ErrInvalid)
	}
	var existing Principal
	err := s.store.ReadDB().QueryRowContext(ctx, selectOwner).Scan(&existing.ID, &existing.Username)
	if err == nil {
		if existing.Username != username {
			return Principal{}, fmt.Errorf("%w: installation owner %q already exists", registry.ErrConflict, existing.Username)
		}
		existing.Scope = Scope{Access: AccessManage}
		existing.InstallationOwner = true
		return existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Principal{}, err
	}
	passwordHash, err := hashPassword(password)
	if err != nil {
		return Principal{}, err
	}
	id, err := registry.NewID("p_")
	if err != nil {
		return Principal{}, err
	}
	return registry.WriteResult(ctx, s.store, func(tx *sql.Tx) (Principal, error) {
		err := tx.QueryRowContext(ctx, selectOwner).Scan(&id, &existing.Username)
		switch {
		case err == nil:
			if existing.Username != username {
				return Principal{}, fmt.Errorf("%w: installation owner %q already exists", registry.ErrConflict, existing.Username)
			}
		case errors.Is(err, sql.ErrNoRows):
			var historicalOwner bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM principals WHERE password_hash IS NOT NULL)
			OR EXISTS (SELECT 1 FROM events WHERE type = 'auth' AND audit = 1
				AND json_extract(payload_json, '$.action') = 'owner_created')`).Scan(&historicalOwner); err != nil {
				return Principal{}, err
			}
			if historicalOwner {
				return Principal{}, registry.ErrOwnerUnverified
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO principals (id, username, password_hash, created_at)
			VALUES (?, ?, ?, ?)`, id, username, passwordHash, time.Now().UnixMilli()); err != nil {
				return Principal{}, err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO installation_owner VALUES (1, ?)`, id); err != nil {
				return Principal{}, err
			}
			if _, err := registry.CreateOrganizationTx(ctx, tx, "Default", id); err != nil {
				return Principal{}, err
			}
			if err := registry.AppendEvent(ctx, tx, "auth", "", "", map[string]string{"action": "owner_created", "principal_id": id}, true); err != nil {
				return Principal{}, err
			}
		default:
			return Principal{}, err
		}
		return Principal{ID: id, Username: username, InstallationOwner: true, Scope: Scope{Access: AccessManage}}, nil
	})
}

const passwordTime, passwordMemory, passwordParallelism, passwordKeyLength = 3, 64 * 1024, 1, 32

func hashPassword(password string) (string, error) {
	var salt [16]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return "", err
	}
	hash := argon2.IDKey([]byte(password), salt[:], passwordTime, passwordMemory, passwordParallelism, passwordKeyLength)
	codec := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s", passwordMemory, passwordTime, passwordParallelism,
		codec.EncodeToString(salt[:]), codec.EncodeToString(hash)), nil
}

func verifyPassword(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	parameters := fmt.Sprintf("m=%d,t=%d,p=%d", passwordMemory, passwordTime, passwordParallelism)
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != "v=19" || parts[3] != parameters {
		return false
	}
	codec := base64.RawStdEncoding
	salt, err := codec.DecodeString(parts[4])
	if err != nil || len(salt) != 16 {
		return false
	}
	expected, err := codec.DecodeString(parts[5])
	if err != nil || len(expected) != passwordKeyLength {
		return false
	}
	hash := argon2.IDKey([]byte(password), salt, passwordTime, passwordMemory, passwordParallelism, passwordKeyLength)
	return subtle.ConstantTimeCompare(hash, expected) == 1
}

func (s *Service) Login(ctx context.Context, username, password string) (Principal, error) {
	if len(username) > 128 || len(password) > 1024 || password == "" {
		return Principal{}, ErrUnauthenticated
	}
	var p Principal
	var hash string
	var disabled bool
	err := s.store.ReadDB().QueryRowContext(ctx, `SELECT p.id, p.username, COALESCE(p.password_hash, ''), p.disabled,
		EXISTS(SELECT 1 FROM installation_owner WHERE principal_id=p.id) FROM principals p WHERE p.username=?`, username).
		Scan(&p.ID, &p.Username, &hash, &disabled, &p.InstallationOwner)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Principal{}, err
	}
	valid := verifyPassword(hash, password)
	if hash == "" {
		// Give unknown usernames comparable password verification cost.
		argon2.IDKey([]byte(password), make([]byte, 16), passwordTime, passwordMemory, passwordParallelism, passwordKeyLength)
	}
	if !valid || disabled {
		return Principal{}, ErrUnauthenticated
	}
	p.Scope = Scope{Access: AccessManage}
	return p, nil
}

func credentialDigest(secret string) string {
	digest := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(digest[:])
}

func (s *Service) Authenticate(ctx context.Context, secret string) (Principal, error) {
	return s.authenticate(ctx, secret, kindAPIToken)
}

func (s *Service) AuthenticateSession(ctx context.Context, secret string) (Principal, error) {
	return s.authenticate(ctx, secret, kindWebSession)
}

func (s *Service) authenticate(ctx context.Context, secret, kind string) (Principal, error) {
	if secret == "" || len(secret) > 256 || strings.HasPrefix(secret, "sbg_") {
		return Principal{}, ErrUnauthenticated
	}
	var p Principal
	var scope string
	err := s.store.ReadDB().QueryRowContext(ctx, `SELECT p.id, p.username, c.id, c.scope_json, COALESCE(d.id, ''),
		EXISTS(SELECT 1 FROM installation_owner WHERE principal_id=p.id),COALESCE(k.organization_id,'')
		FROM credentials c JOIN principals p ON p.id = c.principal_id
		LEFT JOIN organization_keys k ON k.credential_id=c.id
		LEFT JOIN devices d ON d.credential_id = c.id AND d.principal_id = p.id
		WHERE c.kind = ? AND c.digest = ? AND p.disabled = 0 AND c.revoked_at IS NULL
		AND (c.expires_at IS NULL OR c.expires_at > ?) AND `+MachineTokenIssuerActive, kind, credentialDigest(secret), time.Now().UnixMilli()).
		Scan(&p.ID, &p.Username, &p.CredentialID, &scope, &p.DeviceID, &p.InstallationOwner, &p.OrganizationID)
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, ErrUnauthenticated
	}
	if err != nil {
		return Principal{}, err
	}
	if err := json.Unmarshal([]byte(scope), &p.Scope); err != nil {
		return Principal{}, err
	}
	p.OrganizationKey = p.OrganizationID != ""
	if !validScope(p.Scope) {
		return Principal{}, ErrUnauthenticated
	}
	return p, nil
}

func validScope(scope Scope) bool {
	if scope.Access == AccessMachine {
		if scope.MachineID != "" || len(scope.MachineIDs) == 0 ||
			len(scope.Actions) == 0 || len(scope.Actions) > 2 {
			return false
		}
		ids := make(map[string]bool, len(scope.MachineIDs))
		for _, id := range scope.MachineIDs {
			if !validMachineID(id) || ids[id] {
				return false
			}
			ids[id] = true
		}
		for _, action := range scope.Actions {
			if action != ActionExec && action != ActionFiles {
				return false
			}
		}
		return len(scope.Actions) == 1 || scope.Actions[0] != scope.Actions[1]
	}
	if len(scope.MachineIDs) != 0 || len(scope.Actions) != 0 {
		return false
	}
	switch scope.Access {
	case AccessRead, AccessManage:
		return scope.MachineID == "" || validMachineID(scope.MachineID)
	case AccessTunnel:
		return validMachineID(scope.MachineID)
	default:
		return false
	}
}

func validMachineID(id string) bool {
	if !strings.HasPrefix(id, "m_") || len(id) <= 2 || len(id) > 64 {
		return false
	}
	for _, r := range id[2:] {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}
