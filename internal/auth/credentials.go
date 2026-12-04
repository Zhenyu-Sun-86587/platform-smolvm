package auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"sandbox-platform/internal/registry"
)

func (s *Service) IssueTokenTx(ctx context.Context, tx *sql.Tx, p Principal, label string, scope Scope, expiry *time.Time) (Token, string, error) {
	if err := p.Authorize(ActionTokens, ""); err != nil {
		return Token{}, "", err
	}
	now := time.Now()
	machines := scope.MachineIDs
	var issuer string
	if scope.Access == AccessMachine {
		if expiry == nil {
			at := now.Add(time.Hour)
			expiry = &at
		}
		if expiry.After(now.Add(24 * time.Hour)) {
			return Token{}, "", registry.ErrInvalid
		}
		if p.CredentialID != "" {
			var kind string
			var expires sql.NullInt64
			err := tx.QueryRowContext(ctx, `SELECT kind,expires_at FROM credentials WHERE id=? AND principal_id=?
				AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at>?)`, p.CredentialID, p.ID, now.UnixMilli()).Scan(&kind, &expires)
			if errors.Is(err, sql.ErrNoRows) {
				return Token{}, "", ErrUnauthenticated
			}
			if err != nil {
				return Token{}, "", err
			}
			if kind == kindAPIToken {
				issuer = p.CredentialID
				if expires.Valid && expiry.UnixMilli() > expires.Int64 {
					at := time.UnixMilli(expires.Int64).UTC()
					expiry = &at
				}
			}
		}
	}
	if !validScope(scope) || len(label) > 120 || (expiry != nil && !expiry.After(now)) {
		return Token{}, "", registry.ErrInvalid
	}
	if scope.MachineID != "" {
		machines = []string{scope.MachineID}
	}
	for _, machine := range machines {
		if p.OrganizationID != "" {
			owner, err := registry.MachineOwnershipTx(ctx, tx, machine)
			if err != nil {
				return Token{}, "", err
			}
			if !owner.VisibleTo(p.OrganizationID, p.ID) {
				return Token{}, "", registry.ErrNotFound
			}
		}
		var id string
		if err := tx.QueryRowContext(ctx, "SELECT id FROM machines WHERE id=? AND deleted_at IS NULL", machine).Scan(&id); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				err = registry.ErrNotFound
			}
			return Token{}, "", err
		}
	}
	return issue(ctx, tx, p, label, scope, expiry, kindAPIToken, issuer)
}
func issue(ctx context.Context, tx *sql.Tx, p Principal, label string, scope Scope, expiry *time.Time, kind, issuer string) (Token, string, error) {
	var t Token
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return t, "", err
	}
	id, err := registry.NewID("cred_")
	if err != nil {
		return t, "", err
	}
	secret := base64.RawURLEncoding.EncodeToString(random[:])
	t = Token{ID: id, Revision: 1, Label: label, Scope: scope, ExpiresAt: expiry, CreatedAt: time.Now().UTC()}
	var exp any
	if expiry != nil {
		exp = expiry.UnixMilli()
	}
	raw, err := json.Marshal(struct {
		Scope
		IssuerCredentialID string `json:"issuer_credential_id,omitempty"`
	}{scope, issuer})
	if err != nil {
		return t, "", err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO credentials(id,principal_id,kind,digest,label,scope_json,created_at,expires_at) VALUES(?,?,?,?,?,?,?,?)`, id, p.ID, kind, credentialDigest(secret), label, string(raw), t.CreatedAt.UnixMilli(), exp)
	if err == nil {
		err = registry.AppendEvent(ctx, tx, "auth", "", "", map[string]string{"action": "credential_issued", "credential_id": id}, true)
	}
	return t, secret, err
}
func (s *Service) Session(ctx context.Context, p Principal) (string, error) {
	return registry.WriteResult(ctx, s.store, func(tx *sql.Tx) (string, error) {
		exp := time.Now().Add(12 * time.Hour)
		_, secret, err := issue(ctx, tx, p, "browser", p.Scope, &exp, kindWebSession, "")
		return secret, err
	})
}
func (s *Service) RevokeTx(ctx context.Context, tx *sql.Tx, p Principal, id, kind string, expectedRevision int64) error {
	if kind == kindWebSession {
		if id != p.CredentialID {
			return ErrForbidden
		}
	} else {
		if err := p.Authorize(ActionTokens, ""); err != nil {
			return err
		}
		var actualRevision int64
		err := tx.QueryRowContext(ctx, "SELECT CASE WHEN revoked_at IS NULL THEN 1 ELSE 2 END FROM credentials WHERE id=? AND principal_id=? AND kind=?", id, p.ID, kind).Scan(&actualRevision)
		if errors.Is(err, sql.ErrNoRows) {
			return registry.ErrNotFound
		}
		if err != nil {
			return err
		}
		if actualRevision != expectedRevision {
			return registry.ErrRevision
		}
		if actualRevision == 2 {
			return registry.ErrConflict
		}
	}
	revoked := time.Now().UnixMilli()
	if kind == "ssh_public_key" {
		var err error
		revoked, err = registry.NextSSHKeyRevision(ctx, tx)
		if err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(ctx, "UPDATE credentials SET revoked_at=? WHERE id=? AND principal_id=? AND kind=? AND revoked_at IS NULL", revoked, id, p.ID, kind)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return registry.ErrNotFound
	}
	return registry.AppendEvent(ctx, tx, "auth", "", "", map[string]string{"action": "credential_revoked", "credential_id": id}, true)
}
func (s *Service) ListTokens(ctx context.Context, p Principal) ([]Token, error) {
	if err := p.Authorize(ActionTokens, ""); err != nil {
		return nil, err
	}
	rows, err := s.store.ReadDB().QueryContext(ctx, "SELECT id,label,scope_json,created_at,expires_at,revoked_at FROM credentials WHERE principal_id=? AND kind='api_token' ORDER BY id", p.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Token{}
	for rows.Next() {
		var t Token
		var raw string
		var at int64
		var exp, rev sql.NullInt64
		if err = rows.Scan(&t.ID, &t.Label, &raw, &at, &exp, &rev); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(raw), &t.Scope); err != nil {
			return nil, err
		}
		t.Revision = 1
		t.CreatedAt = time.UnixMilli(at).UTC()
		if exp.Valid {
			x := time.UnixMilli(exp.Int64).UTC()
			t.ExpiresAt = &x
		}
		if rev.Valid {
			t.Revision = 2
			x := time.UnixMilli(rev.Int64).UTC()
			t.RevokedAt = &x
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
