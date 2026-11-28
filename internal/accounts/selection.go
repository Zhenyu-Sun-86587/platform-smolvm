package accounts

import (
	"context"
	"database/sql"
	"errors"

	"sandbox-platform/internal/registry"
)

func readSelection(ctx context.Context, db queries, kind, provider, machine string) (Selection, error) {
	var s Selection
	err := db.QueryRowContext(ctx, `SELECT mode,COALESCE(account_id,''),revision FROM credential_account_selections
		WHERE kind=? AND provider=? AND scope=?`, kind, provider, machine).Scan(&s.Mode, &s.AccountID, &s.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return Selection{Mode: ModeInherit}, nil
	}
	return s, err
}

func machineExists(ctx context.Context, db queries, machine string) error {
	if machine == "" {
		return nil
	}
	var exists bool
	err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM machines WHERE id=? AND deleted_at IS NULL)", machine).Scan(&exists)
	if err == nil && !exists {
		return registry.ErrNotFound
	}
	return err
}

func (s *Service) Selection(ctx context.Context, choice Choice) (Selection, error) {
	if !ValidProvider(choice.Kind, choice.Provider) {
		return Selection{}, registry.ErrInvalid
	}
	if err := machineExists(ctx, s.db.ReadDB(), choice.MachineID); err != nil {
		return Selection{}, err
	}
	return readSelection(ctx, s.db.ReadDB(), choice.Kind, choice.Provider, choice.MachineID)
}

func (s *Service) SetSelectionTx(ctx context.Context, tx *sql.Tx, choice Choice, next Selection) (Selection, error) {
	if !ValidProvider(choice.Kind, choice.Provider) || next.Revision < 0 ||
		(next.Mode != ModeInherit && next.Mode != ModeAccount && next.Mode != ModeGuest) ||
		(next.Mode == ModeGuest && choice.MachineID == "") ||
		(next.Mode == ModeAccount) != (next.AccountID != "") {
		return Selection{}, registry.ErrInvalid
	}
	if err := machineExists(ctx, tx, choice.MachineID); err != nil {
		return Selection{}, err
	}
	if next.AccountID != "" {
		if _, err := readAccount(ctx, tx, choice.Kind, choice.Provider, next.AccountID); err != nil {
			return Selection{}, err
		}
	}
	current, err := readSelection(ctx, tx, choice.Kind, choice.Provider, choice.MachineID)
	if err != nil {
		return Selection{}, err
	}
	if next.Revision != current.Revision {
		return Selection{}, registry.ErrRevision
	}
	next.Revision++
	if _, err := tx.ExecContext(ctx, `INSERT INTO credential_account_selections(kind,provider,scope,machine_id,mode,account_id,revision)
		VALUES (?,?,?,NULLIF(?,''),?,NULLIF(?,''),?) ON CONFLICT (kind,provider,scope) DO UPDATE SET
		mode=excluded.mode,account_id=excluded.account_id,revision=excluded.revision`, choice.Kind, choice.Provider,
		choice.MachineID, choice.MachineID, next.Mode, next.AccountID, next.Revision); err != nil {
		return Selection{}, err
	}
	return next, nil
}

type SelectionView struct {
	Selection
	Effective Resolved `json:"effective"`
}

func (s *Service) SelectionView(ctx context.Context, c Choice) (SelectionView, error) {
	return withSelection(ctx, s.db, c, func(tx *sql.Tx) (SelectionView, error) {
		saved, err := readSelection(ctx, tx, c.Kind, c.Provider, c.MachineID)
		if err != nil {
			return SelectionView{}, err
		}
		effective, err := resolveSelection(ctx, tx, c)
		return SelectionView{Selection: saved, Effective: effective}, err
	})
}

func (s *Service) Resolve(ctx context.Context, c Choice) (Resolved, error) {
	return withSelection(ctx, s.db, c, func(tx *sql.Tx) (Resolved, error) {
		return resolveSelection(ctx, tx, c)
	})
}

func withSelection[T any](ctx context.Context, db *registry.Store, c Choice, read func(*sql.Tx) (T, error)) (T, error) {
	var zero T
	if !ValidProvider(c.Kind, c.Provider) || (c.Guest && c.AccountID != "") {
		return zero, registry.ErrInvalid
	}
	tx, err := db.ReadDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	if err := machineExists(ctx, tx, c.MachineID); err != nil {
		return zero, err
	}
	return read(tx)
}

func resolveSelection(ctx context.Context, tx *sql.Tx, c Choice) (Resolved, error) {
	if c.Guest {
		return Resolved{Source: "guest"}, nil
	}
	source, id := "session", c.AccountID
	if id == "" && c.MachineID != "" {
		selection, err := readSelection(ctx, tx, c.Kind, c.Provider, c.MachineID)
		if err != nil {
			return Resolved{}, err
		}
		if selection.Mode == ModeGuest {
			return Resolved{Source: "guest"}, nil
		}
		source, id = "machine", selection.AccountID
	}
	if id == "" {
		selection, err := readSelection(ctx, tx, c.Kind, c.Provider, "")
		if err != nil {
			return Resolved{}, err
		}
		source, id = "default", selection.AccountID
	}
	if id == "" {
		return Resolved{Source: "guest"}, nil
	}
	account, err := readAccount(ctx, tx, c.Kind, c.Provider, id)
	if err != nil {
		return Resolved{}, err
	}
	account = effectiveStatus(account)
	return Resolved{Account: &account, Source: source}, nil
}
