package platformapi

import (
	"net/url"
	"testing"
	"time"

	"sandbox-platform/internal/agentsindex"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
)

func TestBoxdAgentRunHistoryFromHibernatedMachine(t *testing.T) {
	f := newM12StorageFixture(t)
	ctx := t.Context()
	if _, err := f.DB.DB().ExecContext(ctx, "UPDATE runtime_bindings SET power_state='hibernated' WHERE id='m12-binding'"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	since := now.Add(-time.Hour)
	for _, item := range []agentsindex.Summary{
		{ID: "matching", SessionID: "wanted", FinishedAt: since.Add(time.Minute), DurationMS: time.Minute.Milliseconds()},
		{ID: "started-too-early", SessionID: "wanted", FinishedAt: now, DurationMS: (2 * time.Hour).Milliseconds()},
		{ID: "other-session", SessionID: "other", FinishedAt: now},
		{ID: "expired", SessionID: "wanted", FinishedAt: now.Add(-31 * 24 * time.Hour)},
	} {
		item.MachineID = m12TestMachine
		if _, err := f.DB.DB().ExecContext(ctx, `INSERT INTO agent_run_summaries(id,machine_id,finished_at,document) VALUES (?,?,?,?)`,
			item.ID, item.MachineID, item.FinishedAt.UnixMilli(), lifecycle.JSON(item)); err != nil {
			t.Fatal(err)
		}
	}
	var result struct{ Items []agentsindex.Summary }
	const path = "/v1/agent-runs?session_id=wanted"
	f.request("GET", path+"&since="+url.QueryEscape(since.Format(time.RFC3339)), "", "", f.readToken, 0, 200, &result)
	if len(result.Items) != 1 || result.Items[0].ID != "matching" {
		t.Fatalf("unexpected filtered history: %+v", result.Items)
	}
	f.request("GET", path, "", "", f.readToken, 0, 200, &result)
	if len(result.Items) != 2 {
		t.Fatalf("expired or unrelated summary returned: %+v", result.Items)
	}
	f.request("GET", path+"&since=invalid", "", "", f.readToken, 0, 400, nil)
	machine, err := f.DB.GetMachine(ctx, m12TestMachine)
	if err != nil || machine.CurrentBinding == nil || machine.CurrentBinding.PowerState != registry.PowerHibernated {
		t.Fatalf("history changed machine state: %+v, %v", machine.CurrentBinding, err)
	}
	var operations int
	if err := f.DB.ReadDB().QueryRowContext(ctx, "SELECT count(*) FROM operations").Scan(&operations); err != nil || operations != 0 {
		t.Fatalf("history scheduled lifecycle work: %d, %v", operations, err)
	}
}
