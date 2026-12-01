package registry

import (
	"context"
	"database/sql"
)

// WriteResult returns the value produced by a committed write.
func WriteResult[T any](ctx context.Context, s *Store, write func(*sql.Tx) (T, error)) (T, error) {
	var result T
	err := s.Write(ctx, func(tx *sql.Tx) error {
		var err error
		result, err = write(tx)
		return err
	})
	if err != nil {
		var zero T
		return zero, err
	}
	return result, nil
}
