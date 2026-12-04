package auth

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// GuestAutomationActor rechecks the grant that installed a self-machine Job.
// The short-lived execution credential is still required for public relay
// requests. A scheduled job or verified runner callback can outlive that token.
func (s *Service) GuestAutomationActor(ctx context.Context, principal, grant, machine string) (Principal, error) {
	if _, err := s.GuestAutomationOwner(ctx, principal, grant, machine); err != nil {
		return Principal{}, err
	}
	return Principal{ID: principal, CredentialID: grant, Scope: Scope{Access: AccessManage, MachineID: machine}}, nil
}

// GuestAutomationOwner identifies the owner whose explicit machine bindings
// may be used by the Guest's authorized automation.
func (s *Service) GuestAutomationOwner(ctx context.Context, principal, grant, machine string) (string, error) {
	var owner string
	err := s.store.ReadDB().QueryRowContext(ctx, `SELECT owner.principal_id FROM guest_grants g
		JOIN guest_identities i ON i.machine_id=g.source_machine_id
		JOIN principals p ON p.id=i.principal_id AND p.disabled=0
		JOIN installation_owner owner ON owner.singleton=1 AND owner.principal_id=i.owner_principal_id
		JOIN principals op ON op.id=owner.principal_id AND op.disabled=0
		JOIN machines m ON m.id=i.machine_id AND m.deleted_at IS NULL
		WHERE g.id=? AND i.principal_id=? AND m.id=? AND g.action=? AND g.scope='self'
		  AND g.automatic=1 AND g.revoked_at IS NULL AND g.expires_at>?`,
		grant, principal, machine, GuestAutomation, time.Now().UnixMilli()).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrForbidden
	}
	return owner, err
}
