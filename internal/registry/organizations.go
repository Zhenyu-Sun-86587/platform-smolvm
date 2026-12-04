package registry

import (
	"context"
	"database/sql"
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
	OrganizationID   string `json:"organization_id,omitempty"`
	OwnerPrincipalID string `json:"owner_principal_id,omitempty"`
	Visibility       string `json:"visibility,omitempty"`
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
	var visible bool
	err := s.reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machine_ownership o WHERE o.machine_id=? AND o.organization_id=?
		AND (o.visibility='shared' OR o.owner_principal_id=?)
		AND (?='' OR EXISTS(SELECT 1 FROM organization_members om JOIN principals p ON p.id=om.principal_id
			WHERE om.organization_id=o.organization_id AND om.principal_id=? AND p.disabled=0)))`,
		id, organizationID, principalID, principalID, principalID).Scan(&visible)
	return visible, err
}

func prepareMachineOwnership(ctx context.Context, tx *sql.Tx, r *AcceptRequest) error {
	if r.OrganizationID == "" {
		// A registry may be initialized before the installation owner exists.
		// Once installed, every new machine must have an explicit organization.
		var installed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM installation_owner)`).Scan(&installed); err != nil {
			return err
		}
		if installed || r.CheckOrganizationMachine != nil || r.Visibility != "" || r.OwnerPrincipalID != "" {
			return ErrNotFound
		}
		return nil
	}
	if r.OwnerPrincipalID == "" {
		r.OwnerPrincipalID = r.PrincipalID
	}
	if r.Visibility == "" {
		r.Visibility = MachinePrivate
	}
	if r.Visibility != MachinePrivate && r.Visibility != MachineShared {
		return ErrInvalid
	}
	if _, err := OrganizationRoleTx(ctx, tx, r.OrganizationID, r.OwnerPrincipalID); err != nil {
		return err
	}
	if r.MachineID != "" {
		source, err := MachineOwnershipTx(ctx, tx, r.MachineID)
		if err != nil {
			return err
		}
		if source.OrganizationID != r.OrganizationID {
			return ErrNotFound
		}
		if r.Visibility == MachineShared && source.Visibility != MachineShared {
			return fmt.Errorf("%w: a shared Fork requires a shared source", ErrConflict)
		}
	}
	return nil
}

func insertMachineOwnership(ctx context.Context, tx *sql.Tx, id string, r AcceptRequest) error {
	if r.OrganizationID == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO machine_ownership(machine_id,organization_id,owner_principal_id,visibility)
		VALUES(?,?,?,?)`, id, r.OrganizationID, r.OwnerPrincipalID, r.Visibility)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO machine_network_memberships(machine_id,policy_revision,networks_json,applied_revision)
		VALUES(?,2,'[]',1)`, id)
	return err
}
