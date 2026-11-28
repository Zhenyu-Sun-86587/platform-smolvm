package automationdocs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

const pendingDeadline = 3 * time.Minute

type Store struct {
	Read  *sql.DB
	Write *sql.DB
}

func (s Store) Claim(ctx context.Context, id, hash string, truncated bool) (bool, error) {
	result, err := s.Write.ExecContext(ctx, `INSERT INTO automation_descriptions
		(job_id, source_hash, state, truncated, created_at) VALUES (?, ?, 'pending', ?, ?)
		ON CONFLICT(job_id, source_hash) DO NOTHING`, id, hash, truncated, time.Now().UnixMilli())
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (s Store) Finish(ctx context.Context, id, hash, reason string, document *Document) error {
	state := "failed"
	var serialized any
	if document != nil {
		raw, err := json.Marshal(document)
		if err != nil {
			return err
		}
		state, serialized = "ready", string(raw)
	}
	_, err := s.Write.ExecContext(ctx, `UPDATE automation_descriptions SET state=?,reason=?,document_json=?
		WHERE job_id=? AND source_hash=? AND state='pending'`, state, reason, serialized, id, hash)
	return err
}

func (s Store) ReadCurrent(ctx context.Context, id, hash string) (Observation, error) {
	value := Observation{State: "missing", SourceHash: hash, Reason: "No description was accepted for this source revision."}
	var payload string
	var started int64
	err := s.Read.QueryRowContext(ctx, `SELECT COALESCE(d.state,'missing'),COALESCE(d.truncated,0),COALESCE(d.reason,''),
		COALESCE(d.document_json,''),COALESCE(d.created_at,0),COALESCE(n.name,'')
		FROM automation_jobs AS j LEFT JOIN automation_descriptions AS d ON d.job_id=j.id AND d.source_hash=?
		LEFT JOIN automation_display_names AS n ON n.job_id=j.id WHERE j.id=?`, hash, id).
		Scan(&value.State, &value.Truncated, &value.Reason, &payload, &started, &value.Name)
	if err != nil {
		return value, err
	}
	if value.State == "missing" {
		value.Reason = "No description was accepted for this source revision."
	}
	if value.State == "pending" && time.Since(time.UnixMilli(started)) > pendingDeadline {
		value.State, value.Reason = "failed", "Description generation ended without a recorded result."
	}
	if value.State == "ready" {
		var doc Document
		if err := json.Unmarshal([]byte(payload), &doc); err != nil {
			return value, err
		}
		value.Document = &doc
		if value.Name == "" {
			value.Name = doc.Name
		}
	}
	return value, nil
}

func (s Store) Previous(ctx context.Context, id, hash string) (*Guide, error) {
	var raw []byte
	err := s.Read.QueryRowContext(ctx, `SELECT document_json FROM automation_descriptions
		WHERE job_id=? AND source_hash<>? AND state='ready' ORDER BY created_at DESC, rowid DESC LIMIT 1`, id, hash).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc Document
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	return &Guide{Name: doc.Name, Nodes: doc.Nodes}, nil
}

func Copy(ctx context.Context, tx *sql.Tx, source, child, hash string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO automation_descriptions(job_id,source_hash,state,truncated,reason,document_json,created_at)
		SELECT ?,source_hash,state,truncated,reason,document_json,created_at FROM automation_descriptions
		WHERE job_id=? AND source_hash=? AND state IN ('ready','failed')
		ON CONFLICT(job_id,source_hash) DO NOTHING`, child, source, hash); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO automation_display_names(job_id,name)
		SELECT ?,name FROM automation_display_names WHERE job_id=? ON CONFLICT(job_id) DO NOTHING`, child, source)
	return err
}
