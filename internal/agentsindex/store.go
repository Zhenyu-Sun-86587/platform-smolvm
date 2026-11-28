// Package agentsindex keeps compact platform observations for Guest Agent Sessions.
package agentsindex

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"sandbox-platform/internal/registry"
)

const SummaryRetention = 30 * 24 * time.Hour

type Session struct {
	ID                string          `json:"session_id"`
	RequestID         string          `json:"request_id"`
	OperationID       string          `json:"operation_id,omitempty"`
	MachineID         string          `json:"machine_id"`
	BindingGeneration int64           `json:"binding_generation"`
	ExecutionEpoch    int64           `json:"execution_epoch,omitempty"`
	TaskID            string          `json:"task_id,omitempty"`
	Harness           string          `json:"harness"`
	HarnessVersion    string          `json:"harness_version,omitempty"`
	ProviderSessionID string          `json:"provider_session_id,omitempty"`
	Model             string          `json:"model,omitempty"`
	Effort            string          `json:"effort,omitempty"`
	Cwd               string          `json:"cwd,omitempty"`
	AccountID         string          `json:"account_id,omitempty"`
	State             string          `json:"state"`
	ActiveTurnID      string          `json:"active_turn_id,omitempty"`
	Queued            int             `json:"queued"`
	LastSeq           uint64          `json:"last_seq"`
	BackgroundCount   int             `json:"background_count"`
	CloseWhenDone     bool            `json:"close_when_done"`
	RexSessionID      string          `json:"rex_session_id,omitempty"`
	RexBlockID        string          `json:"rex_block_id,omitempty"`
	RexError          string          `json:"rex_error,omitempty"`
	ErrorCode         string          `json:"error_code,omitempty"`
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
	Boundary          json.RawMessage `json:"boundary,omitempty"`
	ForkOperationID   string          `json:"fork_operation_id,omitempty"`
	SourceSessionID   string          `json:"source_session_id,omitempty"`
	SourceMachineID   string          `json:"source_machine_id,omitempty"`
	VMCaptureID       string          `json:"vm_capture_id,omitempty"`
	VMCapturedAt      *time.Time      `json:"vm_captured_at,omitempty"`
}

type Record struct {
	Session
	PrincipalID    string
	Fingerprint    string
	BindingID      string
	OwnerEpoch     string
	SummaryOrdinal uint64
	SummaryPending bool
}

type storedSession struct {
	Session
	SummaryOrdinal uint64 `json:"_summary_ordinal,omitempty"`
	SummaryPending bool   `json:"_summary_pending,omitempty"`
}

func sessionDocument(r Record) ([]byte, error) {
	return json.Marshal(storedSession{r.Session, r.SummaryOrdinal, r.SummaryPending})
}

type Summary struct {
	ID           string            `json:"summary_id"`
	SessionID    string            `json:"session_id"`
	MachineID    string            `json:"machine_id"`
	TurnID       string            `json:"turn_id"`
	Harness      string            `json:"harness"`
	Model        string            `json:"model,omitempty"`
	FinishedAt   time.Time         `json:"finished_at"`
	FinishReason string            `json:"finish_reason"`
	DurationMS   int64             `json:"duration_ms"`
	Usage        map[string]uint64 `json:"usage,omitempty"`
	HasError     bool              `json:"has_error,omitempty"`
}

type Message struct {
	ID           string    `json:"message_id,omitempty"`
	RequestID    string    `json:"request_id"`
	Delivery     string    `json:"delivery"`
	TargetTurnID string    `json:"target_turn_id,omitempty"`
	QueueState   string    `json:"queue_state"`
	AcceptedAt   time.Time `json:"accepted_at"`
	ErrorCode    string    `json:"error_code,omitempty"`
}

type Inbox struct {
	Message
	SessionID    string
	PrincipalID  string
	CredentialID string
	ControlEpoch string
	Fingerprint  string
	State        string
	Ciphertext   []byte
}

type Store struct{ DB *registry.Store }

type scanner interface{ Scan(...any) error }
type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func Insert(ctx context.Context, tx *sql.Tx, r Record) error {
	raw, err := sessionDocument(r)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO agent_sessions
		(id,machine_id,principal_id,request_id,fingerprint,operation_id,binding_id,binding_generation,
		owner_epoch,updated_at,last_seq,document,fork_operation_id,source_session_id)
		VALUES (?,?,?,?,?,NULLIF(?,''),?,?,?,?,?,?,NULLIF(?,''),NULLIF(?,'')) ON CONFLICT DO NOTHING`,
		r.ID, r.MachineID, r.PrincipalID, r.RequestID, r.Fingerprint,
		r.OperationID, r.BindingID, r.BindingGeneration, r.OwnerEpoch, r.UpdatedAt.UnixMilli(), r.LastSeq, raw,
		r.ForkOperationID, r.SourceSessionID)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil {
		return err
	} else if changed == 0 {
		return registry.ErrIdempotency
	}
	return nil
}

const recordFields = "principal_id,fingerprint,binding_id,owner_epoch,document"

func scanRecord(row scanner) (r Record, err error) {
	var raw []byte
	err = row.Scan(&r.PrincipalID, &r.Fingerprint, &r.BindingID, &r.OwnerEpoch, &raw)
	if err == nil {
		var document storedSession
		err = json.Unmarshal(raw, &document)
		r.Session, r.SummaryOrdinal, r.SummaryPending = document.Session, document.SummaryOrdinal, document.SummaryPending
	}
	return r, err
}

func (s Store) Get(ctx context.Context, id string) (Record, error) {
	return scanRecord(s.DB.ReadDB().QueryRowContext(ctx, "SELECT "+recordFields+" FROM agent_sessions WHERE id=?", id))
}

func (s Store) List(ctx context.Context, machine string) ([]Record, error) {
	rows, err := s.DB.ReadDB().QueryContext(ctx, "SELECT "+recordFields+" FROM agent_sessions WHERE machine_id=? ORDER BY id", machine)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s Store) ActiveMachines(ctx context.Context, after string) ([]string, error) {
	rows, err := s.DB.ReadDB().QueryContext(ctx, `SELECT DISTINCT a.machine_id
		FROM agent_sessions a JOIN machines m ON m.id=a.machine_id
		WHERE a.machine_id>? AND ((m.deleted_at IS NULL AND m.current_binding_id=a.binding_id
		    AND (json_extract(a.document,'$.state') NOT IN ('closed','failed')
		      OR json_extract(a.document,'$._summary_pending')=1))
		    OR EXISTS(SELECT 1 FROM agent_inbox i WHERE i.session_id=a.id AND i.state IN ('pending','sending')))
		ORDER BY a.machine_id LIMIT 32`, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Observe advances a session and its summaries in one transaction. A replaced
// binding or an older Guest observation cannot overwrite the current record.
func (s Store) Observe(ctx context.Context, r Record, summaries []Summary) error {
	raw, err := sessionDocument(r)
	if err != nil {
		return err
	}
	tx, err := s.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE agent_sessions SET document=?,updated_at=?,last_seq=?
		WHERE id=? AND binding_id=? AND binding_generation=? AND owner_epoch=? AND updated_at<=? AND last_seq<=?
		AND COALESCE(json_extract(document,'$._summary_ordinal'),0)<=?
		AND EXISTS(SELECT 1 FROM machines m JOIN runtime_bindings b ON b.id=m.current_binding_id
			WHERE m.id=? AND m.current_binding_id=? AND m.deleted_at IS NULL AND (?=0 OR b.execution_epoch=?))`,
		raw, r.UpdatedAt.UnixMilli(), r.LastSeq, r.ID, r.BindingID, r.BindingGeneration, r.OwnerEpoch,
		r.UpdatedAt.UnixMilli(), r.LastSeq, r.SummaryOrdinal, r.MachineID, r.BindingID, r.ExecutionEpoch, r.ExecutionEpoch)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	for _, summary := range summaries {
		raw, err := json.Marshal(summary)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO agent_run_summaries(id,machine_id,finished_at,document)
			VALUES (?,?,?,?) ON CONFLICT(id) DO NOTHING`, summary.ID, summary.MachineID, summary.FinishedAt.UnixMilli(), raw); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s Store) Summaries(ctx context.Context, machine string) ([]Summary, error) {
	rows, err := s.DB.ReadDB().QueryContext(ctx, `SELECT document FROM agent_run_summaries
		WHERE finished_at>=? AND (?='' OR machine_id=?) ORDER BY finished_at DESC,id`,
		time.Now().Add(-SummaryRetention).UnixMilli(), machine, machine)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []Summary
	for rows.Next() {
		var raw []byte
		var item Summary
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s Store) Prune(ctx context.Context) error {
	_, err := s.DB.DB().ExecContext(ctx, "DELETE FROM agent_run_summaries WHERE finished_at<?",
		time.Now().Add(-SummaryRetention).UnixMilli())
	return err
}

const inboxFields = "session_id,principal_id,credential_id,control_epoch,fingerprint,state,ciphertext,receipt"

func scanInbox(row scanner) (in Inbox, err error) {
	var raw []byte
	err = row.Scan(&in.SessionID, &in.PrincipalID, &in.CredentialID, &in.ControlEpoch,
		&in.Fingerprint, &in.State, &in.Ciphertext, &raw)
	if err == nil {
		err = json.Unmarshal(raw, &in.Message)
	}
	return in, err
}

func getInbox(ctx context.Context, q queryer, session, request string) (Inbox, error) {
	return scanInbox(q.QueryRowContext(ctx, "SELECT "+inboxFields+" FROM agent_inbox WHERE session_id=? AND request_id=?", session, request))
}

func (s Store) Inbox(ctx context.Context, session, request string) (Inbox, error) {
	return getInbox(ctx, s.DB.ReadDB(), session, request)
}

func (s Store) MessageByID(ctx context.Context, session, message string) (Inbox, error) {
	return scanInbox(s.DB.ReadDB().QueryRowContext(ctx, "SELECT "+inboxFields+
		" FROM agent_inbox WHERE session_id=? AND json_extract(receipt,'$.message_id')=?", session, message))
}

func Reserve(ctx context.Context, tx *sql.Tx, in Inbox) (Message, error) {
	prior, err := getInbox(ctx, tx, in.SessionID, in.RequestID)
	if err == nil {
		if prior.PrincipalID != in.PrincipalID || prior.Fingerprint != in.Fingerprint {
			return Message{}, registry.ErrIdempotency
		}
		return prior.Message, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Message{}, err
	}
	raw, err := json.Marshal(in.Message)
	if err != nil {
		return Message{}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_inbox(session_id,request_id,principal_id,credential_id,control_epoch,
		fingerprint,state,ciphertext,accepted_at,receipt) VALUES (?,?,?,?,?,?,'pending',?,?,?)`,
		in.SessionID, in.RequestID, in.PrincipalID, in.CredentialID, in.ControlEpoch, in.Fingerprint,
		in.Ciphertext, in.AcceptedAt.UnixMilli(), raw)
	return in.Message, err
}

func (s Store) Claim(ctx context.Context, in Inbox) (bool, error) {
	result, err := s.DB.DB().ExecContext(ctx, `UPDATE agent_inbox SET state='sending'
		WHERE session_id=? AND request_id=? AND state='pending' AND NOT EXISTS(
			SELECT 1 FROM agent_inbox older WHERE older.session_id=agent_inbox.session_id
			AND older.rowid<agent_inbox.rowid AND older.state IN ('pending','sending'))`, in.SessionID, in.RequestID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (s Store) Complete(ctx context.Context, in Inbox, message Message) error {
	raw, err := json.Marshal(message)
	if err != nil {
		return err
	}
	result, err := s.DB.DB().ExecContext(ctx, `UPDATE agent_inbox SET state='complete',receipt=?,ciphertext=NULL
		WHERE session_id=? AND request_id=? AND state=?`, raw, in.SessionID, in.RequestID, in.State)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil {
		return err
	} else if changed != 1 {
		return registry.ErrConflict
	}
	return nil
}

// Requeue is used only after the exact Guest execution proved it has no
// record of the delivery. The message still carries its original request ID.
func (s Store) Requeue(ctx context.Context, in Inbox) error {
	_, err := s.DB.DB().ExecContext(ctx, `UPDATE agent_inbox SET state='pending'
		WHERE session_id=? AND request_id=? AND state='sending'`, in.SessionID, in.RequestID)
	return err
}

func (s Store) Pending(ctx context.Context, machine string) ([]Inbox, error) {
	rows, err := s.DB.ReadDB().QueryContext(ctx, "SELECT "+inboxFields+" FROM agent_inbox WHERE session_id IN (SELECT id FROM agent_sessions WHERE machine_id=?) "+
		"AND state IN ('pending','sending') ORDER BY rowid LIMIT 32", machine)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []Inbox
	for rows.Next() {
		in, err := scanInbox(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, in)
	}
	return items, rows.Err()
}

// RawCopies projects actual inherited Task receipts without creating Agent
// control identities or granting access to the parent transcript.
func (s Store) RawCopies(ctx context.Context, machine string, generation int64) ([]Session, error) {
	rows, err := s.DB.ReadDB().QueryContext(ctx, `SELECT t.id,t.result_json,a.document
		FROM tasks t JOIN agent_sessions a ON
			a.machine_id=json_extract(t.result_json,'$.origin_machine_id') AND
			json_extract(a.document,'$.task_id')=json_extract(t.result_json,'$.origin_task_id')
		WHERE t.machine_id=? AND t.binding_generation=? ORDER BY t.id`, machine, generation)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var taskID string
		var raw, source []byte
		if err := rows.Scan(&taskID, &raw, &source); err != nil {
			return nil, err
		}
		var parent Session
		if err := json.Unmarshal(source, &parent); err != nil {
			return nil, err
		}
		var task struct {
			CreatedAt  time.Time `json:"created_at"`
			ObservedAt time.Time `json:"observed_at"`
		}
		if err := json.Unmarshal(raw, &task); err != nil {
			return nil, err
		}
		out = append(out, Session{ID: "copy_" + taskID, MachineID: machine, TaskID: taskID,
			BindingGeneration: generation, Harness: parent.Harness, Model: parent.Model, Effort: parent.Effort,
			State: "not_adopted", SourceMachineID: parent.MachineID, SourceSessionID: parent.ID,
			CreatedAt: task.CreatedAt, UpdatedAt: task.ObservedAt})
	}
	return out, rows.Err()
}
