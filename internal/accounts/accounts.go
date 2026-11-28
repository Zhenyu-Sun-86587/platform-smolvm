// Package accounts stores provider credential references and selects credentials
// for explicit execution boundaries. Account metadata is safe for management APIs.
package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/sealed"
)

const (
	Model = "model"
	Git   = "git"

	ModeInherit = "inherit"
	ModeGuest   = "guest"
	ModeAccount = "account"

	APIKey        = "api_key"
	PersonalToken = "personal_token"
	OAuth         = "oauth"
)

var (
	ErrReauth       = errors.New("account requires reauthorization")
	ErrUnavailable  = errors.New("account credential is currently unavailable")
	ErrPrerequisite = errors.New("GitHub OAuth requires a client ID, a client secret file and a public HTTPS callback")
	ErrUnsupported  = errors.New("this provider authentication method is unavailable")
)

type Metadata struct {
	Kind        string   `json:"kind"`
	Provider    string   `json:"provider"`
	ID          string   `json:"account_id"`
	AuthType    string   `json:"auth_type"`
	Alias       string   `json:"alias"`
	Identity    string   `json:"identity,omitempty"`
	Subject     string   `json:"-"`
	Scopes      []string `json:"scopes"`
	CommitName  string   `json:"commit_name,omitempty"`
	CommitEmail string   `json:"commit_email,omitempty"`
	sealed.Ref
	Revision  int64      `json:"revision"`
	Status    string     `json:"status"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	UpdatedAt time.Time  `json:"updated_at"`
}

type Mutation struct {
	Alias       string     `json:"alias"`
	CommitName  string     `json:"commit_name,omitempty"`
	CommitEmail string     `json:"commit_email,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	Token       string     `json:"token,omitempty"`
}

// Credential is for a particular provider consumer only.
type Credential struct {
	Token string `json:"-"`
}

type sealedCredential struct {
	Token            string     `json:"token"`
	RefreshToken     string     `json:"refresh_token,omitempty"`
	RefreshExpiresAt *time.Time `json:"refresh_expires_at,omitempty"`
}

type Selection struct {
	Mode      string `json:"mode"`
	AccountID string `json:"account_id,omitempty"`
	Revision  int64  `json:"revision"`
}

type Choice struct {
	Kind, Provider, MachineID string
	// Set AccountID for an explicit session choice, or Guest for a session
	// using its independent login. Unset choices inherit the machine policy.
	AccountID string
	Guest     bool
}

type Resolved struct {
	Account *Metadata `json:"account,omitempty"`
	Source  string    `json:"source"`
}

type Service struct {
	db         *registry.Store
	sealed     *sealed.Store
	github     GitHub
	mu         sync.Mutex
	refreshing map[string]*refreshCall
	logins     map[string]*pendingLogin
}

func New(db *registry.Store, store *sealed.Store, github GitHub) *Service {
	return &Service{db: db, sealed: store, github: github, refreshing: make(map[string]*refreshCall), logins: make(map[string]*pendingLogin)}
}

func ValidProvider(kind, provider string) bool {
	switch kind {
	case Model:
		return provider == "codex" || provider == "claude" || provider == "antigravity"
	case Git:
		return provider == "github"
	default:
		return false
	}
}

type Capabilities struct {
	Kind         string   `json:"kind"`
	Provider     string   `json:"provider"`
	AuthTypes    []string `json:"auth_types"`
	GuestLogin   string   `json:"guest_login"`
	BrowserLogin string   `json:"browser_login"`
	Refresh      string   `json:"refresh"`
}

func (s *Service) Capabilities(kind, provider string) (Capabilities, error) {
	if !ValidProvider(kind, provider) {
		return Capabilities{}, registry.ErrInvalid
	}
	out := Capabilities{Kind: kind, Provider: provider, GuestLogin: "native", BrowserLogin: "guest", Refresh: "reauthenticate"}
	if kind == Model {
		out.AuthTypes = []string{APIKey}
		return out, nil
	}
	out.AuthTypes = []string{PersonalToken}
	out.BrowserLogin = "configuration_required"
	if s.github != nil {
		if _, err := s.github.start("", ""); err == nil {
			out.AuthTypes = append(out.AuthTypes, OAuth)
			out.BrowserLogin = "configured"
			out.Refresh = "provider_issued_refresh_token"
		}
	}
	return out, nil
}

func validLine(value string, maximum int) bool {
	return len(value) <= maximum && !strings.ContainsAny(value, "\x00\r\n") && strings.TrimSpace(value) == value
}

func (m Mutation) validate(kind string, needsToken bool) error {
	if !validLine(m.Alias, 128) || m.Alias == "" ||
		!validLine(m.CommitName, 256) || !validLine(m.CommitEmail, 320) ||
		(kind != Git && (m.CommitName != "" || m.CommitEmail != "")) ||
		!validLine(m.Token, 8192) || (needsToken && m.Token == "") ||
		(m.ExpiresAt != nil && m.ExpiresAt.IsZero()) {
		return registry.ErrInvalid
	}
	return nil
}

const columns = "id,kind,provider,auth_type,alias,identity,subject,scopes_json,commit_name,commit_email,secret_ref,version,revision,status,expires_at,updated_at"

type scanner interface {
	Scan(...any) error
}

type queries interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func scanAccount(row scanner) (Metadata, error) {
	var m Metadata
	var scopes string
	var expiry sql.NullInt64
	var updated int64
	err := row.Scan(&m.ID, &m.Kind, &m.Provider, &m.AuthType, &m.Alias, &m.Identity, &m.Subject, &scopes, &m.CommitName,
		&m.CommitEmail, &m.SecretRef, &m.Version, &m.Revision, &m.Status, &expiry, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Metadata{}, registry.ErrNotFound
	}
	if err != nil {
		return Metadata{}, err
	}
	if err := json.Unmarshal([]byte(scopes), &m.Scopes); err != nil {
		return Metadata{}, err
	}
	m.UpdatedAt = time.UnixMilli(updated).UTC()
	if expiry.Valid {
		v := time.UnixMilli(expiry.Int64).UTC()
		m.ExpiresAt = &v
	}
	return m, nil
}

func readAccount(ctx context.Context, q queries, kind, provider, id string) (Metadata, error) {
	return scanAccount(q.QueryRowContext(ctx, "SELECT "+columns+" FROM credential_accounts WHERE kind=? AND provider=? AND id=?", kind, provider, id))
}

func effectiveStatus(m Metadata) Metadata {
	if m.Status != "reauth_required" && m.ExpiresAt != nil && !m.ExpiresAt.After(time.Now()) {
		m.Status = "expired"
	}
	return m
}

func (s *Service) Get(ctx context.Context, kind, provider, id string) (Metadata, error) {
	m, err := readAccount(ctx, s.db.ReadDB(), kind, provider, id)
	return effectiveStatus(m), err
}

func (s *Service) List(ctx context.Context, kind, provider string) ([]Metadata, error) {
	if !ValidProvider(kind, provider) {
		return nil, registry.ErrInvalid
	}
	rows, err := s.db.ReadDB().QueryContext(ctx, "SELECT "+columns+" FROM credential_accounts WHERE kind=? AND provider=? ORDER BY alias,id", kind, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Metadata{}
	for rows.Next() {
		m, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, effectiveStatus(m))
	}
	return out, rows.Err()
}

func (s *Service) SaveManualTx(ctx context.Context, tx *sql.Tx, kind, provider, id string, expected int64, in Mutation) (Metadata, error) {
	if !ValidProvider(kind, provider) || in.validate(kind, id == "") != nil {
		return Metadata{}, registry.ErrInvalid
	}
	authType := APIKey
	if kind == Git {
		authType = PersonalToken
	}
	return s.saveTx(ctx, tx, kind, provider, id, authType, expected, in, nil)
}

func (s *Service) saveTx(ctx context.Context, tx *sql.Tx, kind, provider, id, authType string, expected int64, in Mutation, oauth *oauthGrant) (Metadata, error) {
	creating := id == ""
	if (creating && expected != 0) || (!creating && expected < 1) {
		return Metadata{}, registry.ErrRevision
	}
	var err error
	now := time.Now().UTC()
	m := Metadata{Kind: kind, Provider: provider, ID: id, AuthType: authType, Status: "configured", Scopes: []string{}, Revision: 1}
	if creating {
		m.ID, err = registry.NewID("acct_")
	} else {
		m, err = readAccount(ctx, tx, kind, provider, id)
	}
	if err != nil {
		return Metadata{}, err
	}
	if !creating {
		if m.Revision != expected {
			return Metadata{}, registry.ErrRevision
		}
		if m.AuthType != authType {
			return Metadata{}, ErrUnsupported
		}
		m.Revision++
	}
	var duplicate bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM credential_accounts WHERE kind=? AND provider=? AND alias=? AND id<>?)`,
		kind, provider, in.Alias, m.ID).Scan(&duplicate); err != nil {
		return Metadata{}, err
	}
	if duplicate {
		return Metadata{}, registry.ErrConflict
	}

	m.Alias, m.CommitName, m.CommitEmail, m.UpdatedAt = in.Alias, in.CommitName, in.CommitEmail, now
	credential := sealedCredential{Token: in.Token}
	switch {
	case oauth != nil:
		if m.Subject != "" && m.Subject != oauth.identity {
			return Metadata{}, fmt.Errorf("%w: authenticate the same GitHub account or create another account", registry.ErrConflict)
		}
		m.Identity, m.Subject, m.Scopes, m.ExpiresAt, m.Status = oauth.login, oauth.identity, oauth.scopes, oauth.expiry, "ready"
		credential = oauth.credential
	case in.Token != "":
		m.ExpiresAt, m.Status = in.ExpiresAt, "configured"
	case in.ExpiresAt != nil:
		return Metadata{}, registry.ErrInvalid
	}
	if credential.Token != "" {
		m.Ref, err = s.putCredential(m.Version+1, credential)
		if err != nil {
			return Metadata{}, err
		}
	}
	scopes, err := json.Marshal(m.Scopes)
	if err != nil {
		return Metadata{}, err
	}
	var expiry any
	if m.ExpiresAt != nil {
		expiry = m.ExpiresAt.UnixMilli()
	}
	if creating {
		_, err = tx.ExecContext(ctx, `INSERT INTO credential_accounts (`+columns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			m.ID, kind, provider, authType, m.Alias, m.Identity, m.Subject, string(scopes), m.CommitName, m.CommitEmail, m.SecretRef,
			m.Version, m.Revision, m.Status, expiry, now.UnixMilli())
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE credential_accounts SET alias=?,identity=?,subject=?,scopes_json=?,commit_name=?,commit_email=?,
			secret_ref=?,version=?,revision=?,status=?,expires_at=?,updated_at=? WHERE id=?`,
			m.Alias, m.Identity, m.Subject, string(scopes), m.CommitName, m.CommitEmail, m.SecretRef, m.Version, m.Revision, m.Status, expiry, now.UnixMilli(), m.ID)
	}
	if err != nil {
		return Metadata{}, err
	}
	return effectiveStatus(m), nil
}

func (s *Service) DeleteTx(ctx context.Context, tx *sql.Tx, kind, provider, id string, expected int64) error {
	m, err := readAccount(ctx, tx, kind, provider, id)
	if err != nil {
		return err
	}
	if m.Revision != expected {
		return registry.ErrRevision
	}
	// A machine explicitly bound to a deleted account must not silently
	// change authentication identities by falling back to the default.
	if _, err := tx.ExecContext(ctx, `UPDATE credential_account_selections
		SET account_id=NULL,mode=CASE WHEN scope='' THEN 'inherit' ELSE 'guest' END,revision=revision+1 WHERE account_id=?`, id); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM credential_accounts WHERE id=?", id)
	return err
}

func (s *Service) putCredential(version int64, c sealedCredential) (sealed.Ref, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return sealed.Ref{}, err
	}
	defer clear(raw)
	return s.sealed.PutVersion(version, raw)
}

func (s *Service) openCredential(m Metadata) (sealedCredential, error) {
	var c sealedCredential
	raw, err := s.sealed.Open(m.Ref)
	if err != nil {
		return c, ErrUnavailable
	}
	defer clear(raw)
	if err := json.Unmarshal(raw, &c); err != nil || c.Token == "" {
		return sealedCredential{}, ErrUnavailable
	}
	return c, nil
}
