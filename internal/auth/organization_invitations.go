package auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"sandbox-platform/internal/registry"
)

type OrganizationInvitation struct {
	ID         string     `json:"invitation_id"`
	Username   string     `json:"username"`
	Role       string     `json:"role"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	AcceptedAt *time.Time `json:"accepted_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

func validInvitationUsername(username string) bool {
	return username != "" && len(username) <= 128 && strings.TrimSpace(username) == username &&
		!strings.ContainsAny(username, "\x00\r\n")
}

func OrganizationAdminTx(ctx context.Context, tx *sql.Tx, p Principal) (string, error) {
	if err := p.AuthorizeOrganizationAdmin(); err != nil {
		return "", err
	}
	role, err := registry.OrganizationRoleTx(ctx, tx, p.OrganizationID, p.ID)
	if errors.Is(err, registry.ErrNotFound) {
		return "", ErrForbidden
	}
	if err == nil && role != registry.OrganizationOwner && role != registry.OrganizationAdmin {
		return "", ErrForbidden
	}
	return role, err
}

func (s *Service) CreateOrganizationInvitationTx(ctx context.Context, tx *sql.Tx, p Principal, username, role string) (OrganizationInvitation, string, error) {
	inv := OrganizationInvitation{Username: username, Role: role}
	actorRole, err := OrganizationAdminTx(ctx, tx, p)
	if err != nil {
		return inv, "", err
	}
	if !validInvitationUsername(username) || (role != registry.OrganizationAdmin && role != registry.OrganizationMember) {
		return inv, "", registry.ErrInvalid
	}
	if role == registry.OrganizationAdmin && actorRole != registry.OrganizationOwner {
		return inv, "", ErrForbidden
	}
	var alreadyMember bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM organization_members m JOIN principals p ON p.id=m.principal_id
		WHERE m.organization_id=? AND p.username=?)`, p.OrganizationID, username).Scan(&alreadyMember)
	if err != nil {
		return inv, "", err
	}
	if alreadyMember {
		return inv, "", registry.ErrConflict
	}
	inv.ID, err = registry.NewID("inv_")
	if err != nil {
		return inv, "", err
	}
	var secretBytes [32]byte
	if _, err := rand.Read(secretBytes[:]); err != nil {
		return inv, "", err
	}
	secret := base64.RawURLEncoding.EncodeToString(secretBytes[:])
	inv.CreatedAt = time.Now().UTC().Truncate(time.Millisecond)
	inv.ExpiresAt = inv.CreatedAt.Add(7 * 24 * time.Hour)
	_, err = tx.ExecContext(ctx, `INSERT INTO organization_invitations(id,organization_id,username,role,digest,created_at,expires_at)
		VALUES(?,?,?,?,?,?,?)`, inv.ID, p.OrganizationID, inv.Username, inv.Role, credentialDigest(secret),
		inv.CreatedAt.UnixMilli(), inv.ExpiresAt.UnixMilli())
	return inv, secret, err
}

func (s *Service) ListOrganizationInvitations(ctx context.Context, p Principal) ([]OrganizationInvitation, error) {
	if err := p.AuthorizeOrganizationAdmin(); err != nil {
		return nil, err
	}
	rows, err := s.store.ReadDB().QueryContext(ctx, `SELECT id,username,role,created_at,expires_at,accepted_at,revoked_at
		FROM organization_invitations WHERE organization_id=? ORDER BY created_at,id`, p.OrganizationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrganizationInvitation
	for rows.Next() {
		var inv OrganizationInvitation
		var created, expires int64
		var accepted, revoked sql.NullInt64
		if err := rows.Scan(&inv.ID, &inv.Username, &inv.Role, &created, &expires, &accepted, &revoked); err != nil {
			return nil, err
		}
		inv.CreatedAt, inv.ExpiresAt = time.UnixMilli(created).UTC(), time.UnixMilli(expires).UTC()
		if accepted.Valid {
			at := time.UnixMilli(accepted.Int64).UTC()
			inv.AcceptedAt = &at
		}
		if revoked.Valid {
			at := time.UnixMilli(revoked.Int64).UTC()
			inv.RevokedAt = &at
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

func (s *Service) RevokeOrganizationInvitationTx(ctx context.Context, tx *sql.Tx, p Principal, id string) error {
	role, err := OrganizationAdminTx(ctx, tx, p)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE organization_invitations SET revoked_at=? WHERE id=? AND organization_id=?
		AND accepted_at IS NULL AND revoked_at IS NULL AND (role='member' OR ?='owner')`,
		time.Now().UnixMilli(), id, p.OrganizationID, role)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return registry.ErrNotFound
	}
	return err
}

type OrganizationInvitationAcceptance struct {
	OrganizationID string `json:"organization_id"`
	Username       string `json:"username"`
}

// AcceptOrganizationInvitation creates a password identity or authenticates
// the existing identity with the invited username before adding membership.
func (s *Service) AcceptOrganizationInvitation(ctx context.Context, secret, password string) (OrganizationInvitationAcceptance, error) {
	if len(secret) != 43 || len(password) < 1 || len(password) > 1024 {
		return OrganizationInvitationAcceptance{}, registry.ErrInvalid
	}
	digest := credentialDigest(secret)
	const live = `FROM organization_invitations WHERE digest=? AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at>?`
	var username string
	err := s.store.ReadDB().QueryRowContext(ctx, "SELECT username "+live, digest, time.Now().UnixMilli()).Scan(&username)
	if errors.Is(err, sql.ErrNoRows) {
		return OrganizationInvitationAcceptance{}, registry.ErrNotFound
	}
	if err != nil {
		return OrganizationInvitationAcceptance{}, err
	}
	var id, existingHash, newHash string
	var disabled bool
	err = s.store.ReadDB().QueryRowContext(ctx, `SELECT id,COALESCE(password_hash,''),disabled FROM principals WHERE username=?`,
		username).Scan(&id, &existingHash, &disabled)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		newHash, err = hashPassword(password)
		if err != nil {
			return OrganizationInvitationAcceptance{}, err
		}
		id, err = registry.NewID("p_")
		if err != nil {
			return OrganizationInvitationAcceptance{}, err
		}
	case err != nil:
		return OrganizationInvitationAcceptance{}, err
	case disabled || !verifyPassword(existingHash, password):
		return OrganizationInvitationAcceptance{}, ErrUnauthenticated
	}

	organization, err := registry.WriteResult(ctx, s.store, func(tx *sql.Tx) (string, error) {
		now := time.Now().UnixMilli()
		var invID, org, role string
		if err := tx.QueryRowContext(ctx, "SELECT id,organization_id,role "+live, digest, now).Scan(&invID, &org, &role); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return "", registry.ErrNotFound
			}
			return "", err
		}
		if newHash != "" {
			res, err := tx.ExecContext(ctx, `INSERT INTO principals(id,username,password_hash,created_at) VALUES(?,?,?,?)
				ON CONFLICT(username) DO NOTHING`, id, username, newHash, now)
			if err != nil {
				return "", err
			}
			n, err := res.RowsAffected()
			if err != nil || n != 1 {
				return "", errors.Join(registry.ErrConflict, err)
			}
		} else {
			var active bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM principals
				WHERE id=? AND password_hash=? AND disabled=0)`, id, existingHash).Scan(&active); err != nil {
				return "", err
			}
			if !active {
				return "", ErrUnauthenticated
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO organization_members(organization_id,principal_id,role,created_at)
			VALUES(?,?,?,?) ON CONFLICT(organization_id,principal_id) DO NOTHING`, org, id, role, now); err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE organization_invitations SET accepted_at=? WHERE id=?`, now, invID); err != nil {
			return "", err
		}
		return org, registry.AppendEvent(ctx, tx, "auth", "", "", map[string]string{
			"action": "organization_invitation_accepted", "organization_id": org, "principal_id": id,
		}, true)
	})
	if err != nil {
		return OrganizationInvitationAcceptance{}, err
	}
	return OrganizationInvitationAcceptance{OrganizationID: organization, Username: username}, nil
}
