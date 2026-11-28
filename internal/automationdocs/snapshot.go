package automationdocs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

type snapshotDescription struct {
	Name      string          `json:"name,omitempty"`
	State     string          `json:"state,omitempty"`
	Truncated bool            `json:"truncated,omitempty"`
	Reason    string          `json:"reason,omitempty"`
	Document  json.RawMessage `json:"document,omitempty"`
	CreatedAt int64           `json:"created_at,omitempty"`
}

// CaptureSnapshotDescription fixes the completed description and display name
// at capture time. An in-progress generation belongs to the source job.
func CaptureSnapshotDescription(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, jobID, sourceHash string) (json.RawMessage, error) {
	var saved snapshotDescription
	var document []byte
	err := db.QueryRowContext(ctx, `SELECT COALESCE(n.name,''),COALESCE(d.state,''),
		COALESCE(d.truncated,0),COALESCE(d.reason,''),d.document_json,COALESCE(d.created_at,0)
		FROM (SELECT ? AS id) AS j
		LEFT JOIN automation_descriptions AS d ON d.job_id=j.id AND d.source_hash=? AND d.state IN ('ready','failed')
		LEFT JOIN automation_display_names AS n ON n.job_id=j.id`, jobID, sourceHash).
		Scan(&saved.Name, &saved.State, &saved.Truncated, &saved.Reason, &document, &saved.CreatedAt)
	if err != nil || saved.State == "" && saved.Name == "" {
		return nil, err
	}
	saved.Document = document
	return json.Marshal(saved)
}

// RestoreSnapshotDescription installs the captured document in the transaction
// that publishes the target job.
func RestoreSnapshotDescription(ctx context.Context, tx *sql.Tx, childID, sourceHash string, data json.RawMessage) error {
	if len(data) == 0 {
		return nil
	}
	var saved snapshotDescription
	if err := json.Unmarshal(data, &saved); err != nil {
		return err
	}
	if saved.State != "" {
		if sourceHash == "" || saved.State != "ready" && saved.State != "failed" ||
			saved.State == "ready" && len(saved.Document) == 0 ||
			saved.State == "failed" && len(saved.Document) != 0 {
			return errors.New("invalid captured automation description")
		}
		var document any
		if len(saved.Document) != 0 {
			document = string(saved.Document)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO automation_descriptions
			(job_id,source_hash,state,truncated,reason,document_json,created_at)
			VALUES (?,?,?,?,?,?,?) ON CONFLICT(job_id,source_hash) DO NOTHING`,
			childID, sourceHash, saved.State, saved.Truncated, saved.Reason, document, saved.CreatedAt); err != nil {
			return err
		}
	}
	if saved.Name == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO automation_display_names(job_id,name)
		VALUES (?,?) ON CONFLICT(job_id) DO NOTHING`, childID, saved.Name)
	return err
}
