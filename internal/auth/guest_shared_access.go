package auth

import (
	"context"
	"database/sql"
	"time"

	"sandbox-platform/internal/registry"
)

// EnsureSharedCredentialsTx authorizes only this guest's use of organization
// connections. Visibility and account selection are checked on every call.
func (s *Service) EnsureSharedCredentialsTx(ctx context.Context, tx *sql.Tx, machine string) error {
	owner, err := registry.MachineOwnershipTx(ctx, tx, machine)
	if err != nil {
		return err
	}
	var permitted bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machines m JOIN templates t ON t.id=m.template_id
		LEFT JOIN machine_specs spec ON spec.machine_id=m.id WHERE m.id=? AND m.deleted_at IS NULL
		AND t.guest_release IS NOT NULL AND t.guest_release<>'' AND coalesce(json_extract(spec.current_json,'$.isolated'),0)=0
		AND json_extract(m.spec_json,'$.boot_mode')='system')`, machine).Scan(&permitted)
	if err != nil || !permitted {
		return err
	}
	for _, action := range []string{GuestGitCredentials, GuestAutomation} {
		var active bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM organization_shared_credential_grants x
			JOIN guest_grants g ON g.id=x.grant_id WHERE x.machine_id=? AND g.action=? AND g.revoked_at IS NULL
			AND g.expires_at>unixepoch()*1000 AND g.used_count<g.maximum_uses)`, machine, action).Scan(&active)
		if err != nil {
			return err
		}
		if active {
			continue
		}
		id, err := s.createGuestGrantTx(ctx, tx, Principal{ID: owner.OwnerPrincipalID, OrganizationID: owner.OrganizationID}, GuestGrantSpec{
			SourceMachineID: machine, Action: action, Automatic: true, Scope: GuestScopeSelf,
			ExpiresAt: time.Now().Add(guestAccessLifetime), MaximumUses: 8192,
		}, false)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO organization_shared_credential_grants(grant_id,machine_id) VALUES(?,?)", id, machine); err != nil {
			return err
		}
	}
	return nil
}
