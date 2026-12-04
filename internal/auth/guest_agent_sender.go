package auth

import (
	"context"
	"database/sql"
	"errors"

	"sandbox-platform/internal/registry"
)

// GuestAgentSender checks the exact credential that authorized a queued
// message, including its source execution and the current child network.
func (s *Service) GuestAgentSender(ctx context.Context, principal, credential, target string) (Principal, error) {
	peer, _, err := guestAgentSender(ctx, s.store.ReadDB(), principal, credential, target)
	if err != nil {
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

// AuthorizeGuestAgentRecoveryTx applies the pending message's original
// delegated authority to restarting its established child Agent Session.
func (s *Service) AuthorizeGuestAgentRecoveryTx(ctx context.Context, tx *sql.Tx, op registry.Operation,
	credential string, replay bool) error {
	peer, caller, err := guestAgentSender(ctx, tx, op.PrincipalID, credential, op.MachineID)
	if err != nil {
		return err
	}
	allowed, err := registry.GuestDataNetworkAllowedTx(ctx, tx, peer.MachineID, op.MachineID)
	if err != nil {
		return err
	}
	if !allowed || op.Kind != "task_start" {
		return ErrForbidden
	}
	if replay {
		var grant string
		if err := tx.QueryRowContext(ctx, "SELECT grant_id FROM guest_operation_authority WHERE operation_id=?", op.ID).Scan(&grant); err != nil {
			return err
		}
		if grant != caller.GrantID {
			return ErrForbidden
		}
		return nil
	}
	if err := guestConcurrency(ctx, tx, caller); err != nil {
		return err
	}
	if err := consumeGuestUse(ctx, tx, caller); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO guest_operation_authority VALUES(?,?,?,?)",
		op.ID, caller.CredentialID, caller.GrantID, caller.Revision); err != nil {
		return err
	}
	return registry.AppendEvent(ctx, tx, "auth", op.MachineID, op.ID, map[string]string{
		"action": caller.Action, "grant_id": caller.GrantID,
	}, true)
}

func guestAgentSender(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, principal, credential, target string) (AttestedGuestContext, GuestPrincipal, error) {
	var peer AttestedGuestContext
	var digest string
	err := db.QueryRowContext(ctx, `SELECT c.digest,g.source_machine_id,c.binding_id,c.runtime_instance_id,c.runtime_bundle_id,
        c.runtime_object_id,c.incarnation_id,c.execution_epoch,c.worker_id,c.binding_generation
        FROM guest_credentials c JOIN guest_grants g ON g.id=c.grant_id WHERE c.id=? AND g.action=?`,
		credential, GuestAgentSession).Scan(&digest, &peer.MachineID, &peer.BindingID, &peer.RuntimeInstanceID, &peer.RuntimeBundleID,
		&peer.RuntimeObjectID, &peer.IncarnationID, &peer.ExecutionEpoch, &peer.WorkerID, &peer.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return peer, GuestPrincipal{}, ErrForbidden
	}
	if err != nil {
		return peer, GuestPrincipal{}, err
	}
	caller, err := verifyGuestDigest(ctx, db, peer, digest)
	if err != nil {
		return peer, caller, err
	}
	if caller.ID != principal || caller.ReceiptOperation != "" || caller.Scope != GuestScopeCreated || !caller.Automatic {
		return peer, caller, ErrForbidden
	}
	return peer, caller, guestScopeAllows(ctx, db, peer, caller, target)
}
