package registry

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type MachineHandoff struct {
	ID            string    `json:"handoff_id"`
	MachineID     string    `json:"machine_id"`
	Direction     string    `json:"direction"`
	RemotePath    string    `json:"remote_path"`
	LocalName     string    `json:"local_name,omitempty"`
	StreamSHA256  string    `json:"stream_sha256,omitempty"`
	FileCount     int       `json:"file_count"`
	TransferBytes int64     `json:"transfer_bytes"`
	GitHead       string    `json:"git_head,omitempty"`
	AncestorGZ    []byte    `json:"-"`
	CreatedBy     string    `json:"created_by,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

func (s *Store) RecordMachineHandoff(ctx context.Context, rec MachineHandoff) (MachineHandoff, error) {
	if rec.ID == "" {
		id, err := NewID("hoff")
		if err != nil {
			return rec, err
		}
		rec.ID = id
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	_, err := s.DB().ExecContext(ctx, `
		INSERT INTO machine_handoffs(
			id, machine_id, direction, remote_path, local_name, stream_sha256,
			file_count, transfer_bytes, git_head, ancestor_gz, created_by, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.MachineID, rec.Direction, rec.RemotePath, rec.LocalName, rec.StreamSHA256,
		rec.FileCount, rec.TransferBytes, rec.GitHead, rec.AncestorGZ, rec.CreatedBy, rec.CreatedAt.UTC().Format(time.RFC3339Nano),
	)
	return rec, err
}

func (s *Store) UpdateMachineHandoffBaseline(ctx context.Context, machineID, remotePath string, ancestorGZ []byte, fileCount int) error {
	var id string
	err := s.ReadDB().QueryRowContext(ctx, `
		SELECT id FROM machine_handoffs
		WHERE machine_id = ? AND remote_path = ?
		ORDER BY created_at DESC LIMIT 1`,
		machineID, remotePath,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = s.RecordMachineHandoff(ctx, MachineHandoff{
			MachineID:  machineID,
			Direction:  "baseline",
			RemotePath: remotePath,
			FileCount:  fileCount,
			AncestorGZ: ancestorGZ,
		})
		return err
	}
	if err != nil {
		return err
	}
	_, err = s.DB().ExecContext(ctx, `
		UPDATE machine_handoffs SET ancestor_gz = ?, file_count = CASE WHEN ? > 0 THEN ? ELSE file_count END
		WHERE id = ?`, ancestorGZ, fileCount, fileCount, id)
	return err
}

func (s *Store) LatestMachineHandoff(ctx context.Context, machineID, remotePath string) (MachineHandoff, bool, error) {
	var row *sql.Row
	if remotePath != "" {
		row = s.ReadDB().QueryRowContext(ctx, `
			SELECT id, machine_id, direction, remote_path, local_name, stream_sha256,
			       file_count, transfer_bytes, git_head, ancestor_gz, created_by, created_at
			FROM machine_handoffs
			WHERE machine_id = ? AND remote_path = ?
			ORDER BY created_at DESC LIMIT 1`, machineID, remotePath)
	} else {
		row = s.ReadDB().QueryRowContext(ctx, `
			SELECT id, machine_id, direction, remote_path, local_name, stream_sha256,
			       file_count, transfer_bytes, git_head, ancestor_gz, created_by, created_at
			FROM machine_handoffs
			WHERE machine_id = ?
			ORDER BY created_at DESC LIMIT 1`, machineID)
	}
	rec, err := scanMachineHandoff(row)
	if errors.Is(err, sql.ErrNoRows) {
		return MachineHandoff{}, false, nil
	}
	if err != nil {
		return MachineHandoff{}, false, err
	}
	return rec, true, nil
}

func (s *Store) LatestMachineHandoffBaseline(ctx context.Context, machineID, remotePath string) ([]byte, bool, error) {
	var raw []byte
	err := s.ReadDB().QueryRowContext(ctx, `
		SELECT ancestor_gz FROM machine_handoffs
		WHERE machine_id = ? AND remote_path = ? AND ancestor_gz IS NOT NULL AND length(ancestor_gz) > 0
		ORDER BY created_at DESC LIMIT 1`, machineID, remotePath).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

func (s *Store) ListMachineHandoffs(ctx context.Context, machineID string, limit int) ([]MachineHandoff, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.ReadDB().QueryContext(ctx, `
		SELECT id, machine_id, direction, remote_path, local_name, stream_sha256,
		       file_count, transfer_bytes, git_head, NULL, created_by, created_at
		FROM machine_handoffs
		WHERE machine_id = ? AND direction IN ('handoff', 'handback')
		ORDER BY created_at DESC LIMIT ?`, machineID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]MachineHandoff, 0)
	for rows.Next() {
		rec, err := scanMachineHandoff(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

type handoffScanner interface {
	Scan(dest ...any) error
}

func scanMachineHandoff(s handoffScanner) (MachineHandoff, error) {
	var rec MachineHandoff
	var createdRaw string
	if err := s.Scan(
		&rec.ID, &rec.MachineID, &rec.Direction, &rec.RemotePath, &rec.LocalName,
		&rec.StreamSHA256, &rec.FileCount, &rec.TransferBytes, &rec.GitHead,
		&rec.AncestorGZ, &rec.CreatedBy, &createdRaw,
	); err != nil {
		return MachineHandoff{}, err
	}
	if parsed, err := time.Parse(time.RFC3339Nano, createdRaw); err == nil {
		rec.CreatedAt = parsed
	}
	return rec, nil
}
