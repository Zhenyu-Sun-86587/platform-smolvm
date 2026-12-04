package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const (
	OrganizationOwner  = "owner"
	OrganizationAdmin  = "admin"
	OrganizationMember = "member"
	MachinePrivate     = "private"
	MachineShared      = "shared"
)

type Organization struct {
	ID        string    `json:"organization_id"`
	Name      string    `json:"name"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"created_at"`
}

func scanOrganization(row scanner) (Organization, error) {
	var org Organization
	var at int64
	err := row.Scan(&org.ID, &org.Name, &org.Role, &at)
	org.CreatedAt = time.UnixMilli(at).UTC()
	return org, notFound(err)
}

func (s *Store) ListOrganizations(ctx context.Context, principalID string) ([]Organization, error) {
	return queryRows(ctx, s.reader, `SELECT o.id,o.name,m.role,o.created_at FROM organization_members m
		JOIN organizations o ON o.id=m.organization_id WHERE m.principal_id=?
		ORDER BY m.created_at,o.id`, scanOrganization, principalID)
}

func (s *Store) CurrentOrganization(ctx context.Context, principalID, credentialID, requestedID string) (Organization, error) {
	return scanOrganization(s.reader.QueryRowContext(ctx, `SELECT o.id,o.name,m.role,o.created_at FROM organization_members m
		JOIN organizations o ON o.id=m.organization_id
		LEFT JOIN credential_organization_selections sel ON sel.credential_id=?
		WHERE m.principal_id=? AND (?='' OR o.id=?)
		ORDER BY CASE WHEN sel.organization_id=o.id THEN 0 ELSE 1 END,m.created_at,o.id LIMIT 1`,
		credentialID, principalID, requestedID, requestedID))
}

func OrganizationRoleTx(ctx context.Context, tx *sql.Tx, organizationID, principalID string) (string, error) {
	var role string
	err := tx.QueryRowContext(ctx, `SELECT m.role FROM organization_members m JOIN principals p ON p.id=m.principal_id
		WHERE m.organization_id=? AND m.principal_id=? AND p.disabled=0`, organizationID, principalID).Scan(&role)
	return role, notFound(err)
}

func CreateOrganizationTx(ctx context.Context, tx *sql.Tx, name, ownerID string) (Organization, error) {
	if !validateLabel(name, 128) {
		return Organization{}, fmt.Errorf("%w: organization name must have 1 to 128 bytes", ErrInvalid)
	}
	id, err := NewID("org_")
	if err != nil {
		return Organization{}, err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err = tx.ExecContext(ctx, `INSERT INTO organizations(id,name,created_at) VALUES(?,?,?)`, id, name, now.UnixMilli()); err != nil {
		return Organization{}, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO organization_members(organization_id,principal_id,role,created_at)
		VALUES(?,?,'owner',?)`, id, ownerID, now.UnixMilli()); err != nil {
		return Organization{}, err
	}
	return Organization{ID: id, Name: name, Role: OrganizationOwner, CreatedAt: now}, nil
}

type MachineOwnership struct {
	OrganizationID   string `json:"organization_id"`
	OwnerPrincipalID string `json:"owner_principal_id"`
	Visibility       string `json:"visibility"`
}

func (o MachineOwnership) VisibleTo(organizationID, principalID string) bool {
	return organizationID != "" && o.OrganizationID == organizationID &&
		(o.Visibility == MachineShared || (principalID != "" && o.OwnerPrincipalID == principalID))
}

func readMachineOwnership(ctx context.Context, q queryer, id string) (MachineOwnership, error) {
	var o MachineOwnership
	err := q.QueryRowContext(ctx, `SELECT organization_id,owner_principal_id,visibility FROM machine_ownership
		WHERE machine_id=?`, id).Scan(&o.OrganizationID, &o.OwnerPrincipalID, &o.Visibility)
	return o, notFound(err)
}

func (s *Store) MachineOwnership(ctx context.Context, id string) (MachineOwnership, error) {
	return readMachineOwnership(ctx, s.reader, id)
}

func MachineOwnershipTx(ctx context.Context, tx *sql.Tx, id string) (MachineOwnership, error) {
	return readMachineOwnership(ctx, tx, id)
}

func (s *Store) MachineVisible(ctx context.Context, id, organizationID, principalID string) (bool, error) {
	o, err := s.MachineOwnership(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return o.VisibleTo(organizationID, principalID), err
}
