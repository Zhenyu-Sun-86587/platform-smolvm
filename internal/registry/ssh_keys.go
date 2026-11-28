package registry

import (
	"context"
	"database/sql"
	"time"
)

func (s *Store) SSHKeyRevision(ctx context.Context) (int64, error) {
	return readSSHKeyRevision(ctx, s.reader)
}

// Advance the key-set revision even when two SSH key writes share a clock tick.
func NextSSHKeyRevision(ctx context.Context, tx *sql.Tx) (int64, error) {
	latest, err := readSSHKeyRevision(ctx, tx)
	return max(time.Now().UnixMilli(), latest+1), err
}

func readSSHKeyRevision(ctx context.Context, q queryer) (int64, error) {
	var revision int64
	err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(MAX(created_at,COALESCE(revoked_at,0))),0)
		FROM credentials WHERE kind='ssh_public_key'`).Scan(&revision)
	return revision, err
}
