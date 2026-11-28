package registry

import (
	"context"
	"database/sql"
	"errors"
)

const GuestSelfDeletePath = "/v1/guest/self-delete"

// GuestSelfDeleteOperation resolves the original Guest intent for an authorized
// management reader, including after the source machine has been tombstoned.
func (s *Store) GuestSelfDeleteOperation(ctx context.Context, machine, epoch, key string) (Operation, error) {
	if !validateLabel(machine, 256) || !validateLabel(epoch, 256) || !validateLabel(key, 256) {
		return Operation{}, ErrInvalid
	}
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Operation{}, err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRowContext(ctx, `SELECT o.id FROM guest_identities g
		JOIN idempotency alias ON alias.principal_id=g.principal_id
		JOIN operations o ON o.id=alias.operation_id AND o.machine_id=g.machine_id AND o.principal_id=g.principal_id
		JOIN guest_operation_authority a ON a.operation_id=o.id
		WHERE g.machine_id=? AND alias.control_epoch=? AND alias.scope=? AND alias.key=? AND o.kind='delete'`,
		machine, epoch, "POST "+GuestSelfDeletePath, key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return Operation{}, ErrNotFound
	}
	if err != nil {
		return Operation{}, err
	}
	return readOperation(ctx, tx, id)
}
