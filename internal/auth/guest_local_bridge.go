package auth

import (
	"context"
	"time"
)

// CheckGuestBridgeGrant verifies the admitted grant and execution on the
// asynchronous device connection. That connection has no Guest bearer.
func (s *Service) CheckGuestBridgeGrant(ctx context.Context, peer AttestedGuestContext, admitted GuestPrincipal) error {
	if !peer.valid() || peer.Generation < 1 || peer.WorkerID == "" ||
		admitted.Action != GuestLocalBridge || admitted.Target != peer.MachineID || admitted.Scope != GuestScopeSelf {
		return ErrForbidden
	}
	fields := append([]any{time.Now().UnixMilli()}, peer.fields()...)
	fields = append(fields, admitted.GrantID, admitted.Revision, admitted.ID, admitted.OwnerID)
	var current bool
	err := s.store.ReadDB().QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1`+automaticGuestGrants+currentAutomaticGuestGrants+`
			AND g.action='local_bridge.read' AND g.scope='self' AND g.id=? AND g.revision=?
			AND i.principal_id=? AND i.owner_principal_id=?)`, fields...).Scan(&current)
	if err != nil {
		return err
	}
	if !current {
		return ErrForbidden
	}
	return nil
}
