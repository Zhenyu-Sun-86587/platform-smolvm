package automation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"sandbox-platform/internal/registry"
)

type Queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func load[T any](ctx context.Context, q Queryer, query string, id string) (T, error) {
	var value T
	var raw []byte
	err := q.QueryRowContext(ctx, query, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		err = registry.ErrNotFound
	}
	if err != nil {
		return value, err
	}
	return value, json.Unmarshal(raw, &value)
}

func GetRun(ctx context.Context, q Queryer, id string) (RunRecord, error) {
	return load[RunRecord](ctx, q, `SELECT body FROM automation_runs WHERE id=?`, id)
}

func GetJob(ctx context.Context, q Queryer, id string) (JobRecord, error) {
	return load[JobRecord](ctx, q, `SELECT body FROM automation_jobs WHERE id=?`, id)
}

func SaveRun(ctx context.Context, tx *sql.Tx, run RunRecord) error {
	raw, err := json.Marshal(run)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO automation_runs(id,machine_id,job_key,generation,operation_id,state,body)
        VALUES(?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET generation=excluded.generation,state=excluded.state,body=excluded.body`,
		run.ID, run.MachineID, run.JobKey, run.Generation, run.OperationID, run.State, string(raw))
	return err
}

func SaveJob(ctx context.Context, tx *sql.Tx, job JobRecord) error {
	if job.Bindings == nil {
		job.Bindings = []Dependency{}
	}
	if job.Registrations == nil {
		job.Registrations = []Registration{}
	}
	raw, err := json.Marshal(job)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO automation_jobs(id,machine_id,entry_path,generation,state,run_id,next_attempt_at,next_wake_at,body)
        VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET generation=excluded.generation,state=excluded.state,
        run_id=excluded.run_id,next_attempt_at=excluded.next_attempt_at,next_wake_at=excluded.next_wake_at,body=excluded.body`,
		job.ID, job.MachineID, job.EntryPath, job.Generation, job.State, job.RunID, Millis(job.NextAttemptAt), Millis(job.NextWake()), string(raw))
	return err
}

func Millis(t *time.Time) *int64 {
	if t == nil {
		return nil
	}
	v := t.UnixMilli()
	return &v
}

func ReadJobs(rows *sql.Rows) ([]JobRecord, error) {
	defer rows.Close()
	var result []JobRecord
	for rows.Next() {
		var j JobRecord
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &j); err != nil {
			return nil, err
		}
		result = append(result, j)
	}
	return result, rows.Err()
}

func ReadRuns(rows *sql.Rows) ([]RunRecord, error) {
	defer rows.Close()
	var result []RunRecord
	for rows.Next() {
		var run RunRecord
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &run); err != nil {
			return nil, err
		}
		result = append(result, run)
	}
	return result, rows.Err()
}
