package agentsindex

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sandbox-platform/internal/registry"
)

func TestInboxOrderingReceiptAndSummaryRetention(t *testing.T) {
	ctx := t.Context()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "agent.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var exists int
	if err := db.ReadDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_schema WHERE name='agent_sessions'").Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists == 0 {
		raw, err := os.ReadFile("../../migrations/pending/agent_sessions.sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB().ExecContext(ctx, string(raw)); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := db.DB().ExecContext(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO templates(id,name,version,image_digest,spec_json,capabilities_json) VALUES('tpl','base',1,'image','{}','{}');
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES('m_source','source','tpl',1,7,'running','{}','{}',0),('m_child','child','tpl',1,2,'running','{}','{}',0);
		INSERT INTO runtime_bundles VALUES('bundle','bundle','{}','verified','active',1);
		INSERT INTO runtime_instances(id,lane,runtime_bundle_id,endpoint_key,status,revision,local_instance_id,worker_endpoint_key)
		VALUES('serve','deep','bundle','worker/local-worker/runtime/serve','registered',1,'serve','/run/example.sock');
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,
			runtime_instance_id,runtime_bundle_id,runtime_instance_object_id,incarnation_id,execution_epoch)
		VALUES('b_source','m_source',7,'source','current','source','spec','serve','bundle','vm_source','inc_source',8),
			('b_child','m_child',2,'child','current','child','spec','serve','bundle','vm_child','inc_child',1);
		UPDATE machines SET current_binding_id='b_source' WHERE id='m_source';
		UPDATE machines SET current_binding_id='b_child' WHERE id='m_child';`)
	apply := func(fn func(context.Context, *sql.Tx) error) {
		t.Helper()
		tx, err := db.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := fn(ctx, tx); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	store := Store{DB: db}
	now := time.Now().UTC()
	row := Record{Session: Session{
		ID: "agent_source", MachineID: "m_source", TaskID: "task_source", BindingGeneration: 7,
		ExecutionEpoch: 8, Harness: "codex", State: "running", CreatedAt: now, UpdatedAt: now,
	}, PrincipalID: "actor", BindingID: "b_source", OwnerEpoch: "owner"}
	apply(func(ctx context.Context, tx *sql.Tx) error { return Insert(ctx, tx, row) })
	newInbox := func(request string) Inbox {
		return Inbox{Message: Message{RequestID: request, Delivery: "unknown", QueueState: "pending", AcceptedAt: now},
			SessionID: row.ID, PrincipalID: "actor", CredentialID: "credential", ControlEpoch: "control",
			Ciphertext: []byte("ciphertext"), Fingerprint: request, State: "pending"}
	}
	first, second := newInbox("request-z"), newInbox("request-a")
	apply(func(ctx context.Context, tx *sql.Tx) error {
		for _, input := range []Inbox{first, second, first} {
			if _, err := Reserve(ctx, tx, input); err != nil {
				return err
			}
		}
		conflict := first
		conflict.Fingerprint = "different payload"
		if _, err := Reserve(ctx, tx, conflict); !errors.Is(err, registry.ErrIdempotency) {
			t.Fatalf("duplicate request changed fingerprint: %v", err)
		}
		return nil
	})
	if pending, err := store.Pending(ctx, "m_source"); err != nil || len(pending) != 2 || pending[0].RequestID != first.RequestID {
		t.Fatalf("pending order: %#v, %v", pending, err)
	}
	if claimed, err := store.Claim(ctx, second); claimed || err != nil {
		t.Fatalf("second request claimed early: %v, %v", claimed, err)
	}
	if claimed, err := store.Claim(ctx, first); !claimed || err != nil {
		t.Fatalf("first request claim: %v, %v", claimed, err)
	}
	first.State = "sending"
	if claimed, err := store.Claim(ctx, first); claimed || err != nil {
		t.Fatalf("duplicate claim: %v, %v", claimed, err)
	}
	receipt := Message{ID: "message", RequestID: first.RequestID, Delivery: "started", TargetTurnID: "turn",
		QueueState: "delivered", AcceptedAt: now}
	if err := store.Complete(ctx, first, receipt); err != nil {
		t.Fatal(err)
	}
	if original, err := store.Inbox(ctx, row.ID, first.RequestID); err != nil || original.ID != receipt.ID ||
		original.State != "complete" || len(original.Ciphertext) != 0 {
		t.Fatalf("original receipt: %#v, %v", original, err)
	}
	if claimed, err := store.Claim(ctx, second); !claimed || err != nil {
		t.Fatalf("second request claim: %v, %v", claimed, err)
	}
	second.State = "sending"
	second.ID, second.QueueState, second.Delivery = "second_message", "queued", "queued"
	if err := store.Complete(ctx, second, second.Message); err != nil {
		t.Fatal(err)
	}
	third := newInbox("request-pending-at-clear")
	apply(func(ctx context.Context, tx *sql.Tx) error {
		_, err := Reserve(ctx, tx, third)
		return err
	})
	if err := store.CancelPending(ctx, row.ID); err != nil {
		t.Fatal(err)
	}
	if cancelled, err := store.Inbox(ctx, row.ID, third.RequestID); err != nil || cancelled.QueueState != "cancelled" ||
		cancelled.State != "complete" || len(cancelled.Ciphertext) != 0 {
		t.Fatalf("cancelled pending receipt: %#v, %v", cancelled, err)
	}
	if claimed, err := store.Claim(ctx, third); err != nil || claimed {
		t.Fatalf("cancelled message claimed: %v, %v", claimed, err)
	}
	exec(`INSERT INTO tasks(id,machine_id,binding_generation,task_namespace,guest_task_id,start_token,spec_hash,spec_json,state,observed_at,result_json)
		VALUES('task_inherited','m_child',2,'child','task_inherited','key','hash','{}','running',?,?)`,
		now.UnixMilli(), `{"origin_task_id":"task_source","origin_machine_id":"m_source"}`)
	if copies, err := store.RawCopies(ctx, "m_child", 2); err != nil || len(copies) != 1 ||
		copies[0].TaskID != "task_inherited" || copies[0].State != "not_adopted" {
		t.Fatalf("raw copies: %#v, %v", copies, err)
	}
	summary := Summary{ID: "summary", SessionID: row.ID, MachineID: row.MachineID,
		TurnID: "turn", Harness: "codex", FinishedAt: now, FinishReason: "done"}
	stale := row
	stale.ExecutionEpoch--
	stale.LastSeq = 9
	if err := store.Observe(ctx, stale, []Summary{summary}); err != nil {
		t.Fatal(err)
	}
	if observed, err := store.Get(ctx, row.ID); err != nil || observed.LastSeq != 0 {
		t.Fatalf("stale execution changed index: %#v, %v", observed, err)
	}
	row.LastSeq, row.SummaryOrdinal, row.SummaryPending = 10, 129, true
	row.State = "closed"
	if err := store.Observe(ctx, row, []Summary{summary, {ID: "expired", SessionID: row.ID, MachineID: row.MachineID,
		TurnID: "old", Harness: "codex", FinishedAt: now.Add(-SummaryRetention - time.Hour), FinishReason: "done"}}); err != nil {
		t.Fatal(err)
	}
	if observed, err := store.Get(ctx, row.ID); err != nil || observed.SummaryOrdinal != 129 || !observed.SummaryPending {
		t.Fatalf("summary cursor: %#v, %v", observed, err)
	}
	if machines, err := store.ActiveMachines(ctx, ""); err != nil || len(machines) != 1 || machines[0] != row.MachineID {
		t.Fatalf("closed session still has summary pages: %v, %v", machines, err)
	}
	row.SummaryPending = false
	if err := store.Observe(ctx, row, nil); err != nil {
		t.Fatal(err)
	}
	if machines, err := store.ActiveMachines(ctx, ""); err != nil || len(machines) != 0 {
		t.Fatalf("closed session has no summary pages left: %v, %v", machines, err)
	}
	exec("UPDATE machines SET deleted_at=? WHERE id=?", now.UnixMilli(), row.MachineID)
	if summaries, err := store.Summaries(ctx, SummaryFilter{MachineID: row.MachineID}); err != nil || len(summaries) != 1 || summaries[0].ID != summary.ID {
		t.Fatalf("retained run for deleted machine: %#v, %v", summaries, err)
	}
	if err := store.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.ReadDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM agent_run_summaries").Scan(&exists); err != nil || exists != 1 {
		t.Fatalf("old summaries not deleted: %v, %v", exists, err)
	}
}
