package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"sandbox-platform/internal/registry"
)

func (s *Service) IssueOrganizationKeyTx(ctx context.Context, tx *sql.Tx, p Principal, label, access string, expiry *time.Time) (Token, string, error) {
	if _, err := OrganizationAdminTx(ctx, tx, p); err != nil {
		return Token{}, "", err
	}
	if len(label) > 120 || (access != AccessRead && access != AccessManage) ||
		(expiry != nil && !expiry.After(time.Now())) {
		return Token{}, "", registry.ErrInvalid
	}
	id := "key_" + p.OrganizationID
	if _, err := tx.ExecContext(ctx, `INSERT INTO principals(id,username,created_at) VALUES(?,?,?)
		ON CONFLICT(id) DO NOTHING`, id, id, time.Now().UnixMilli()); err != nil {
		return Token{}, "", err
	}
	t, secret, err := issue(ctx, tx, Principal{ID: id}, label, Scope{Access: access}, expiry, kindAPIToken, "")
	if err != nil {
		return Token{}, "", err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO organization_keys(credential_id,organization_id) VALUES(?,?)`, t.ID, p.OrganizationID)
	return t, secret, err
}

func (s *Service) OrganizationKeys(ctx context.Context, p Principal) ([]Token, error) {
	if err := p.AuthorizeOrganizationAdmin(); err != nil {
		return nil, err
	}
	rows, err := s.store.ReadDB().QueryContext(ctx, `SELECT c.id,c.label,c.scope_json,c.created_at,c.expires_at,c.revoked_at
		FROM organization_keys k JOIN credentials c ON c.id=k.credential_id
		WHERE k.organization_id=? ORDER BY c.created_at,c.id`, p.OrganizationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []Token
	for rows.Next() {
		var key Token
		var scope string
		var created int64
		var expiry, revoked sql.NullInt64
		if err := rows.Scan(&key.ID, &key.Label, &scope, &created, &expiry, &revoked); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(scope), &key.Scope); err != nil {
			return nil, err
		}
		key.Revision, key.CreatedAt = 1, time.UnixMilli(created).UTC()
		if expiry.Valid {
			at := time.UnixMilli(expiry.Int64).UTC()
			key.ExpiresAt = &at
		}
		if revoked.Valid {
			at := time.UnixMilli(revoked.Int64).UTC()
			key.RevokedAt, key.Revision = &at, 2
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

func (s *Service) RevokeOrganizationKeyTx(ctx context.Context, tx *sql.Tx, p Principal, id string) error {
	if _, err := OrganizationAdminTx(ctx, tx, p); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE credentials SET revoked_at=? WHERE id=? AND revoked_at IS NULL
		AND EXISTS(SELECT 1 FROM organization_keys WHERE credential_id=credentials.id AND organization_id=?)`,
		time.Now().UnixMilli(), id, p.OrganizationID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return registry.ErrNotFound
	}
	if err != nil {
		return err
	}
	return registry.AppendEvent(ctx, tx, "auth", "", "", map[string]string{
		"action": "organization_key_revoked", "credential_id": id, "organization_id": p.OrganizationID,
	}, true)
}
