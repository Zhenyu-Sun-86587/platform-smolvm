package registry

import (
	"context"
	"database/sql"
)

const (
	GuestSelfDeletePath           = "/v1/guest/self-delete"
	GuestSelfDeleteReceiptPending = "guest_receipt_pending"
)

// ConfirmGuestSelfDeleteReceipt makes the accepted operation eligible for
// dispatch after the relay has flushed its complete receipt.
func (s *Store) ConfirmGuestSelfDeleteReceipt(ctx context.Context, id string) error {
	_, err := WriteResult(ctx, s, func(tx *sql.Tx) (Operation, error) {
		op, err := readOperation(ctx, tx, id)
		if err != nil || op.State != Queued || op.Stage != GuestSelfDeleteReceiptPending {
			return op, err
		}
		return s.TransitionTx(ctx, tx, id, TransitionRequest{
			State: Queued, Stage: "accepted", ExpectedVersion: op.Version, confirmGuestSelfDeleteReceipt: true,
		})
	})
	return err
}

// GuestSelfDeleteOperation resolves the original Guest intent for an authorized
// management reader, including after the source machine has been tombstoned.
func (s *Store) GuestSelfDeleteOperation(ctx context.Context, machine, epoch, key string) (Operation, error) {
	if !validateLabel(machine, 256) || !validateLabel(epoch, 256) || !validateLabel(key, 256) {
		return Operation{}, ErrInvalid
	}
	return s.selectedOperation(ctx, `SELECT o.id FROM guest_identities g
		JOIN idempotency alias ON alias.principal_id=g.principal_id
		JOIN operations o ON o.id=alias.operation_id AND o.machine_id=g.machine_id AND o.principal_id=g.principal_id
		JOIN guest_operation_authority a ON a.operation_id=o.id
		WHERE g.machine_id=? AND alias.control_epoch=? AND alias.scope=? AND alias.key=? AND o.kind='delete'`,
		machine, epoch, "POST "+GuestSelfDeletePath, key)
}
