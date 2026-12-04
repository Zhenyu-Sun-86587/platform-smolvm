package platformapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/automationdocs"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/snapshots"
)

func TestManagedAutomationPolicyFollowsFixedSnapshotVersion(t *testing.T) {
	f := newM12StorageFixture(t)
	ctx := t.Context()
	owner, err := f.Auth.Login(ctx, "owner", "storage-test-fixture")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, token, err := f.Auth.IssueTokenTx(ctx, tx, owner, "managed-snapshot", auth.Scope{Access: auth.AccessManage}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	path := "/v1/machines/" + m12TestMachine
	var op registry.Operation
	f.request("POST", path+"/snapshots", `{"purpose":"clone","managed_automations":true}`, "mode-mismatch", token, 1, http.StatusConflict, nil)
	save := func(id string, managed, staged bool) {
		t.Helper()
		machine, err := f.DB.GetMachine(ctx, m12TestMachine)
		if err != nil {
			t.Fatal(err)
		}
		options := map[string]any{"name": "policy", "capture_mode": "vm", "purpose": "clone", "staged": staged, "expected_generation": 1}
		if managed {
			options["managed_automations"] = true
		}
		f.request("POST", path+"/snapshots", string(lifecycle.JSON(options)), id, token, machine.Revision, http.StatusAccepted, &op)
		op, err = f.DB.GetOperation(ctx, op.ID)
		if err != nil {
			t.Fatal(err)
		}
		if managed != strings.Contains(string(op.Request), `"managed_automations":true`) {
			t.Fatalf("capture intent = %s", op.Request)
		}
		f.finishCapture(op, id, "capture-"+id)
		tx, err := f.DB.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if managed {
			if _, err := tx.ExecContext(ctx, `UPDATE snapshots SET manifest_json=json_set(manifest_json,
				'$.managed_automations',json('true'),'$.captured_automations',0) WHERE id=?`, id); err != nil {
				t.Fatal(err)
			}
		}
		if err := snapshots.CompleteVersion(ctx, tx, op.ID, id, m12TestMachine); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	save("snap_managed", true, false)
	save("snap_plain", false, true)
	const versionsPath = "/v1/snapshot-names/policy/versions"
	var listed snapshots.Versions
	f.request("GET", versionsPath, "", "", token, 0, http.StatusOK, &listed)
	if listed.CurrentID != "snap_managed" || len(listed.Items) != 2 {
		t.Fatalf("versions = %+v", listed)
	}
	for _, item := range listed.Items {
		switch item.ID {
		case "snap_managed":
			if !item.ManagedAutomations || item.CapturedAutomations == nil || *item.CapturedAutomations != 0 {
				t.Fatalf("explicit managed zero = %+v", item)
			}
		case "snap_plain":
			if item.ManagedAutomations || item.CapturedAutomations != nil {
				t.Fatalf("plain snapshot = %+v", item)
			}
		}
	}
	assertFixed := func(restored registry.Operation, id string, managed bool) {
		t.Helper()
		restored, err := f.DB.GetOperation(ctx, restored.ID)
		if err != nil {
			t.Fatal(err)
		}
		var request copyRequest
		if err := json.Unmarshal(restored.Request, &request); err != nil || request.SnapshotID != id || request.includesAutomations() != managed {
			t.Fatalf("fixed restore intent = %s, want %s managed=%t (%v)", restored.Request, id, managed, err)
		}
		var pin string
		err = f.DB.ReadDB().QueryRowContext(ctx, `SELECT snapshot_id FROM snapshot_pins
			WHERE owner_kind='operation' AND owner_id=?`, restored.ID).Scan(&pin)
		if err != nil || pin != id {
			t.Fatalf("fixed restore pin = %s, want %s (%v)", pin, id, err)
		}
	}
	var first, replay, plain, fixed registry.Operation
	const fromAlias = `{"from_snapshot":"policy","name":"source-alias"}`
	f.request("POST", "/v1/restores", fromAlias, "from-alias", token, 0, http.StatusAccepted, &first)
	assertFixed(first, "snap_managed", true)
	f.request("POST", "/v1/snapshot-names/policy/current", `{"snapshot_version":"snap_plain"}`, "promote-plain",
		token, listed.Revision, http.StatusOK, nil)
	f.request("POST", "/v1/restores", fromAlias, "from-alias", token, 0, http.StatusAccepted, &replay)
	if replay.ID != first.ID {
		t.Fatalf("replayed operation = %s, want %s", replay.ID, first.ID)
	}
	assertFixed(replay, "snap_managed", true)
	f.request("POST", "/v1/restores", `{"from_snapshot":"policy","name":"plain-restore"}`, "plain", token, 0, http.StatusAccepted, &plain)
	assertFixed(plain, "snap_plain", false)
	f.request("POST", "/v1/restores", `{"from_snapshot":"policy@snap_managed","name":"fixed-restore","managed_automations":true}`,
		"fixed-managed", token, 0, http.StatusAccepted, &fixed)
	assertFixed(fixed, "snap_managed", true)
	rec := f.request("POST", "/v1/restores", `{"snapshot_id":"snap_plain","name":"mismatch","managed_automations":true}`,
		"plain-managed", token, 0, http.StatusConflict, nil)
	if !strings.Contains(rec.Body.String(), "MANAGED_AUTOMATION_POLICY_MISMATCH") {
		t.Fatal(rec.Body.String())
	}
}

func TestManagedSnapshotDescriptionUsesSavedSource(t *testing.T) {
	f := newM12StorageFixture(t)
	ctx := t.Context()
	db := f.DB.DB()
	if _, err := db.ExecContext(ctx, `INSERT INTO automation_jobs(id,machine_id,entry_path,generation,state,run_id,body)
		VALUES('source','m_storage','/root/source',2,'background','run','{}'),
		      ('target','m_storage','/root/target',2,'paused','','{}');
		INSERT INTO automation_display_names(job_id,name) VALUES('source','Saved name')`); err != nil {
		t.Fatal(err)
	}
	store := automationdocs.Store{Read: f.DB.ReadDB(), Write: db}
	if _, err := store.Claim(ctx, "source", "saved-source-hash", true); err != nil {
		t.Fatal(err)
	}
	if err := store.Finish(ctx, "source", "saved-source-hash", "", &automationdocs.Document{Name: "Original", Summary: "Saved summary"}); err != nil {
		t.Fatal(err)
	}
	saved, err := automationdocs.CaptureSnapshotDescription(ctx, f.DB.ReadDB(), "source", "saved-source-hash")
	if err != nil || len(saved) == 0 {
		t.Fatalf("capture description = %s, %v", saved, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM automation_jobs WHERE id='source'`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for range 2 {
		if err := automationdocs.RestoreSnapshotDescription(ctx, tx, "target", "saved-source-hash", saved); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	observed, err := store.ReadCurrent(ctx, "target", "saved-source-hash")
	if err != nil || observed.State != "ready" || observed.Name != "Saved name" || !observed.Truncated ||
		observed.Document == nil || observed.Document.Summary != "Saved summary" {
		t.Fatalf("restored description = %+v, %v", observed, err)
	}
}
