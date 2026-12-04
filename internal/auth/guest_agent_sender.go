package auth

import (
	"context"
	"database/sql"
	"errors"
)

// GuestAgentSender checks the exact credential that authorized a queued
// message, including its source execution and the current child network.
func (s *Service) GuestAgentSender(ctx context.Context, principal, credential, target string) (Principal, error) {
	db := s.store.ReadDB()
	var peer AttestedGuestContext
	var digest string
	err := db.QueryRowContext(ctx, `SELECT c.digest,g.source_machine_id,c.binding_id,c.runtime_instance_id,c.runtime_bundle_id,
        c.runtime_object_id,c.incarnation_id,c.execution_epoch,c.worker_id,c.binding_generation
        FROM guest_credentials c JOIN guest_grants g ON g.id=c.grant_id WHERE c.id=? AND g.action=?`,
		credential, GuestAgentSession).Scan(&digest, &peer.MachineID, &peer.BindingID, &peer.RuntimeInstanceID, &peer.RuntimeBundleID,
		&peer.RuntimeObjectID, &peer.IncarnationID, &peer.ExecutionEpoch, &peer.WorkerID, &peer.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, ErrForbidden
	}
	if err != nil {
		return Principal{}, err
	}
	caller, err := verifyGuestDigest(ctx, db, peer, digest)
	if err != nil {
		return Principal{}, err
	}
	if caller.ID != principal || caller.ReceiptOperation != "" || caller.Scope != GuestScopeCreated || !caller.Automatic {
		return Principal{}, ErrForbidden
	}
	if err := guestScopeAllows(ctx, db, peer, caller, target); err != nil {
		return Principal{}, err
	}
	allowed, err := s.store.GuestDataNetworkAllowed(ctx, peer.MachineID, target)
	if err != nil {
		return Principal{}, err
	}
	if !allowed {
		return Principal{}, ErrForbidden
	}
	return Principal{ID: principal, CredentialID: credential, Scope: Scope{Access: AccessManage, MachineID: target}}, nil
}
