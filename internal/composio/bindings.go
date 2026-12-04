package composio

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"sandbox-platform/internal/registry"
)

type MachineBinding struct {
	MachineID    string `json:"machine_id"`
	Toolkit      string `json:"toolkit"`
	ConnectionID string `json:"connection_id"`
	Alias        string `json:"alias"`
	Status       string `json:"status"`
}

func (s *Service) ListMachineBindings(ctx context.Context, principal, machine string) ([]MachineBinding, error) {
	if _, err := s.store.GetMachine(ctx, machine); err != nil {
		return nil, err
	}
	rows, err := s.store.ReadDB().QueryContext(ctx, `SELECT b.machine_id,b.toolkit,b.connection_id,c.alias,c.status
	    FROM composio_machine_bindings b JOIN composio_connections c ON c.id=b.connection_id
	    WHERE b.principal_id=? AND b.machine_id=?
		  AND coalesce(c.organization_id,'')=? AND c.shared=0 ORDER BY b.toolkit`,
		principal, machine, currentScope(ctx).organization)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := []MachineBinding{}
	for rows.Next() {
		var value MachineBinding
		if err := rows.Scan(&value.MachineID, &value.Toolkit, &value.ConnectionID, &value.Alias, &value.Status); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// BindMachineTx applies an already resolved personal connection under the
// platform mutation transaction. The status is checked again at commit.
func (s *Service) BindMachineTx(ctx context.Context, tx *sql.Tx, principal, machine string, connection Connection) (MachineBinding, error) {
	if connection.Shared {
		return MachineBinding{}, registry.ErrInvalid
	}
	if connection.OrganizationID != "" {
		owner, err := registry.MachineOwnershipTx(ctx, tx, machine)
		if err != nil {
			return MachineBinding{}, err
		}
		if owner.OrganizationID != connection.OrganizationID || owner.Visibility != registry.MachinePrivate || owner.OwnerPrincipalID != principal {
			return MachineBinding{}, registry.ErrNotFound
		}
	}
	var machineExists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machines WHERE id=? AND deleted_at IS NULL)`, machine).Scan(&machineExists)
	if err != nil {
		return MachineBinding{}, err
	}
	if !machineExists {
		return MachineBinding{}, registry.ErrNotFound
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO composio_machine_bindings (principal_id,machine_id,toolkit,connection_id)
	    SELECT principal_id,?,toolkit,id FROM composio_connections
	    WHERE principal_id=? AND toolkit=? AND id=? AND status='active'
	    ON CONFLICT(principal_id,machine_id,toolkit) DO UPDATE SET connection_id=excluded.connection_id`,
		machine, principal, connection.Toolkit, connection.ID)
	if err != nil {
		return MachineBinding{}, err
	}
	if count, err := res.RowsAffected(); err != nil || count != 1 {
		return MachineBinding{}, errors.Join(ErrConnectionInactive, err)
	}
	return MachineBinding{MachineID: machine, Toolkit: connection.Toolkit, ConnectionID: connection.ID,
		Alias: connection.Alias, Status: "active"}, nil
}

// BindMachineSelectorTx selects a local active personal account during
// creation without making provider calls while the store transaction is held.
func (s *Service) BindMachineSelectorTx(ctx context.Context, tx *sql.Tx, principal, machine, toolkit, selector string) (MachineBinding, error) {
	if !toolkitName.MatchString(toolkit) || !validToken(selector) {
		return MachineBinding{}, registry.ErrInvalid
	}
	field := "alias"
	if strings.HasPrefix(selector, connectionPrefix) {
		field = "id"
	}
	var selected Connection
	err := tx.QueryRowContext(ctx, `SELECT id,toolkit,alias,coalesce(organization_id,''),shared FROM composio_connections
		WHERE `+eligibleConnection+` AND toolkit=? AND status='active' AND connected_account_id<>'' AND `+field+`=?`,
		append(connectionScope(ctx, principal), toolkit, selector)...).Scan(&selected.ID, &selected.Toolkit, &selected.Alias, &selected.OrganizationID, &selected.Shared)
	if errors.Is(err, sql.ErrNoRows) {
		return MachineBinding{}, ErrConnectionInactive
	}
	if err != nil {
		return MachineBinding{}, err
	}
	return s.BindMachineTx(ctx, tx, principal, machine, selected)
}

func (s *Service) ResolveMachineConnection(ctx context.Context, principal, machine, toolkit string) (Connection, error) {
	var id string
	err := s.store.ReadDB().QueryRowContext(ctx, `SELECT b.connection_id FROM composio_machine_bindings b
	    JOIN machines m ON m.id=b.machine_id
	    WHERE b.principal_id=? AND b.machine_id=? AND b.toolkit=? AND m.deleted_at IS NULL`, principal, machine, toolkit).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return Connection{}, registry.ErrNotFound
	}
	if err != nil {
		return Connection{}, err
	}
	return s.ResolveConnection(ctx, principal, toolkit, id)
}

// BindJob pins an exact connected account to one job generation. A caller
// passes the authenticated job owner and the generation committed by M07.
func (s *Service) BindJob(ctx context.Context, principal, job string, generation int64, toolkit, selector string) (Connection, error) {
	return s.BindJobFor(ctx, principal, principal, job, generation, toolkit, selector)
}

func (s *Service) BindJobFor(ctx context.Context, principal, connectionOwner, job string, generation int64, toolkit, selector string) (Connection, error) {
	if !validToken(job) || generation < 1 {
		return Connection{}, registry.ErrInvalid
	}
	value, err := s.ResolveConnection(ctx, connectionOwner, toolkit, selector)
	if err != nil {
		return Connection{}, err
	}
	res, err := s.store.DB().ExecContext(ctx, `INSERT INTO composio_job_bindings
	    (principal_id,job_id,toolkit,job_generation,connection_id)
	    SELECT ?,?,toolkit,?,id FROM composio_connections
	    WHERE toolkit=? AND id=? AND status='active'
	    ON CONFLICT(principal_id,job_id,toolkit) DO UPDATE SET
	      job_generation=excluded.job_generation, connection_id=excluded.connection_id
	    WHERE job_generation<excluded.job_generation
	       OR (job_generation=excluded.job_generation AND connection_id=excluded.connection_id)`,
		principal, job, generation, toolkit, value.ID)
	if err != nil {
		return Connection{}, err
	}
	if count, err := res.RowsAffected(); err != nil || count != 1 {
		return Connection{}, errors.Join(registry.ErrGeneration, err)
	}
	return value, nil
}

func (s *Service) ResolveJobConnection(ctx context.Context, principal, job string, generation int64, toolkit string) (Connection, error) {
	var id, owner string
	var current int64
	err := s.store.ReadDB().QueryRowContext(ctx, `SELECT c.id,c.principal_id,b.job_generation FROM composio_job_bindings b
	    JOIN composio_connections c ON c.id=b.connection_id
	    WHERE b.principal_id=? AND b.job_id=? AND b.toolkit=?`, principal, job, toolkit).Scan(&id, &owner, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return Connection{}, registry.ErrNotFound
	}
	if err != nil {
		return Connection{}, err
	}
	if current != generation {
		return Connection{}, registry.ErrGeneration
	}
	return s.ResolveConnection(ctx, owner, toolkit, id)
}

// RemoveJobGeneration removes future routing for the exact generation. An
// already persisted delivery retains its generation for M07's decision.
func (s *Service) RemoveJobGeneration(ctx context.Context, principal, job string, generation int64) error {
	tx, err := s.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM composio_trigger_bindings
	    WHERE principal_id=? AND job_id=? AND job_generation=?`, principal, job, generation); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM composio_job_bindings
	    WHERE principal_id=? AND job_id=? AND job_generation=?`, principal, job, generation); err != nil {
		return err
	}
	return tx.Commit()
}
