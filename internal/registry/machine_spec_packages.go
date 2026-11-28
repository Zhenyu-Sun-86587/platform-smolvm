package registry

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

type MachineSpecPackage struct {
	Index       int             `json:"index"`
	Command     string          `json:"command"`
	State       string          `json:"state"`
	Attempts    int             `json:"attempts"`
	Selected    bool            `json:"selected"`
	StartedAt   *time.Time      `json:"started_at,omitempty"`
	OperationID string          `json:"operation_id,omitempty"`
	TaskID      string          `json:"task_id,omitempty"`
	Execution   json.RawMessage `json:"execution,omitempty"`
	Stdout      *string         `json:"stdout,omitempty"`
	Stderr      *string         `json:"stderr,omitempty"`
	Error       string          `json:"error,omitempty"`
}

const specPackageColumns = `ordinal,command,state,attempts,selected,started_at,
	COALESCE(operation_id,''),COALESCE(task_id,''),COALESCE(execution_json,''),
	stdout,stderr,COALESCE(error,'')`

func readSpecPackages(ctx context.Context, q queryer, machine, condition string) ([]MachineSpecPackage, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+specPackageColumns+" FROM machine_spec_packages WHERE machine_id=? "+condition+
		" ORDER BY selected DESC,ordinal,command", machine)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []MachineSpecPackage{}
	for rows.Next() {
		var item MachineSpecPackage
		var started sql.NullInt64
		var execution string
		if err := rows.Scan(&item.Index, &item.Command, &item.State, &item.Attempts, &item.Selected,
			&started, &item.OperationID, &item.TaskID, &execution, &item.Stdout, &item.Stderr, &item.Error); err != nil {
			return nil, err
		}
		if started.Valid {
			t := time.UnixMilli(started.Int64).UTC()
			item.StartedAt = &t
		}
		item.Execution = json.RawMessage(execution)
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *Store) MachineSpecPackages(ctx context.Context, machine string) ([]MachineSpecPackage, error) {
	return readSpecPackages(ctx, s.reader, machine, "")
}

func capturedSpecPackages(ctx context.Context, q queryer, machine string) ([]MachineSpecPackage, error) {
	items, err := readSpecPackages(ctx, q, machine, "AND state='done' AND selected=1")
	for i := range items {
		// Retain the Task and execution provenance in snapshots. Stream output
		// remains in the source record and out of portable capture metadata.
		items[i].Stdout, items[i].Stderr = nil, nil
	}
	return items, err
}

func capturedRunningSpecPackage(ctx context.Context, q queryer, machine string) (*MachineSpecPackage, error) {
	items, err := readSpecPackages(ctx, q, machine, "AND state='running'")
	if err != nil || len(items) == 0 {
		return nil, err
	}
	item := items[0]
	item.Stdout, item.Stderr = nil, nil
	var taskState string
	if item.OperationID != "" {
		err = q.QueryRowContext(ctx, `SELECT COALESCE(t.id,''),COALESCE(t.state,'') FROM operations o
			LEFT JOIN tasks t ON t.id=json_extract(o.result_json,'$.task_id') AND t.machine_id=o.machine_id
			WHERE o.id=? AND o.machine_id=?`, item.OperationID, machine).Scan(&item.TaskID, &taskState)
	} else {
		err = q.QueryRowContext(ctx, `SELECT t.id,t.state FROM tasks t JOIN machines m ON m.id=t.machine_id
			JOIN runtime_bindings b ON b.id=m.current_binding_id AND b.task_namespace=t.task_namespace
			WHERE t.machine_id=? AND json_extract(t.result_json,'$.origin_task_id')=?
			AND json_extract(t.result_json,'$.origin_machine_id')=json_extract(?,'$.origin_machine_id')`, machine, item.TaskID, string(item.Execution)).
			Scan(&item.TaskID, &taskState)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if errors.Is(err, sql.ErrNoRows) {
		item.TaskID = ""
	}
	if taskState == "succeeded" {
		item.State = "done"
	}
	return &item, nil
}

func restoreCompletedSpecPackages(ctx context.Context, tx *sql.Tx, machine string, packages []MachineSpecPackage) error {
	for _, p := range packages {
		if p.State != "done" {
			return ErrInvalid
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO machine_spec_packages
			(machine_id,command,ordinal,state,attempts,selected,operation_id,task_id,execution_json,stdout,stderr)
			VALUES(?,?,?,'done',?,0,?,?,?,?,?) ON CONFLICT(machine_id,command) DO UPDATE SET
			state='done',attempts=excluded.attempts,operation_id=excluded.operation_id,task_id=excluded.task_id,
			execution_json=excluded.execution_json,stdout=excluded.stdout,stderr=excluded.stderr`,
			machine, p.Command, p.Index, p.Attempts, nullable(p.OperationID), nullable(p.TaskID), nullable(string(p.Execution)), p.Stdout, p.Stderr)
		if err != nil {
			return err
		}
	}
	return nil
}

func replaceMachineSpecPackages(ctx context.Context, tx *sql.Tx, machine string, commands []string) error {
	items, err := readSpecPackages(ctx, tx, machine, "AND state='running'")
	if err != nil {
		return err
	}
	for _, item := range items {
		if !slices.Contains(commands, item.Command) {
			return ErrConflict
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE machine_spec_packages SET selected=0 WHERE machine_id=?", machine); err != nil {
		return err
	}
	for i, command := range commands {
		if _, err := tx.ExecContext(ctx, `INSERT INTO machine_spec_packages(machine_id,command,ordinal,state)
			VALUES(?,?,?,'pending') ON CONFLICT(machine_id,command) DO UPDATE SET
			ordinal=excluded.ordinal,selected=1,
			state=CASE WHEN state='skipped' AND COALESCE(error,'')<>'inherited_live_execution' THEN 'pending' ELSE state END`,
			machine, command, i); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE machine_spec_packages SET state='skipped',error='removed_from_spec'
		WHERE machine_id=? AND selected=0 AND state IN ('pending','failed')`, machine)
	return err
}

func (s *Store) RetryMachineSpecPackageTx(ctx context.Context, tx *sql.Tx, machine string, index int, principal, credential string) error {
	var command string
	if err := tx.QueryRowContext(ctx, `SELECT p.command FROM machine_spec_packages p JOIN machines m ON m.id=p.machine_id
		WHERE p.machine_id=? AND p.selected=1 AND p.ordinal=? AND p.state='failed' AND m.deleted_at IS NULL`,
		machine, index).Scan(&command); err != nil {
		return notFound(err)
	}
	_, err := tx.ExecContext(ctx, `UPDATE machine_spec_packages SET state='pending',error=NULL
		WHERE machine_id=? AND command=?`, machine, command)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE machine_specs SET package_principal_id=?,package_credential_id=? WHERE machine_id=?`,
		principal, credential, machine)
	return err
}

type MachineSpecWork struct {
	MachineID   string
	Revision    int64
	Configure   json.RawMessage
	OperationID string
}

func readMachineSpecWork(ctx context.Context, q queryer, machine string) (MachineSpecWork, error) {
	var result MachineSpecWork
	var configure string
	err := q.QueryRowContext(ctx, `SELECT machine_id,revision,COALESCE(configure_json,''),COALESCE(operation_id,'')
		FROM machine_spec_applications WHERE machine_id=?`, machine).
		Scan(&result.MachineID, &result.Revision, &configure, &result.OperationID)
	result.Configure = json.RawMessage(configure)
	if errors.Is(err, sql.ErrNoRows) {
		return MachineSpecWork{}, nil
	}
	return result, err
}

func (s *Store) MachineSpecWork(ctx context.Context, machine string) (MachineSpecWork, error) {
	return readMachineSpecWork(ctx, s.reader, machine)
}

func (s *Store) CheckMachineSpecWorkTx(ctx context.Context, tx *sql.Tx, machine string) error {
	work, err := readMachineSpecWork(ctx, tx, machine)
	if err != nil || work.Revision == 0 {
		return err
	}
	if work.OperationID == "" {
		return ErrConflict
	}
	op, err := readOperation(ctx, tx, work.OperationID)
	if err != nil {
		return err
	}
	if !op.Terminal() {
		return ErrConflict
	}
	return nil
}

func (s *Store) MachineSpecJobs(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT m.id FROM machine_specs s JOIN machines m ON m.id=s.machine_id
		WHERE m.deleted_at IS NULL AND (
			s.delete_at IS NOT NULL AND s.delete_at <= ? OR
			EXISTS(SELECT 1 FROM machine_spec_packages p WHERE p.machine_id=m.id AND p.state IN ('pending','running')) OR
			EXISTS(SELECT 1 FROM machine_spec_applications a WHERE a.machine_id=m.id AND a.operation_id IS NULL) OR
			EXISTS(SELECT 1 FROM machine_network_memberships n WHERE n.machine_id=m.id
				AND (n.applied_revision<>n.policy_revision OR n.applied_binding_id IS NOT m.current_binding_id)))
		ORDER BY m.id`, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		result = append(result, id)
	}
	return result, rows.Err()
}
