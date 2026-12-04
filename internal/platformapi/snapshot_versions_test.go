package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/environment"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/machinespec"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
	"sandbox-platform/migrations"
)

func installSnapshotStorageTestSchema(t *testing.T, ctx context.Context, db *registry.Store) {
	t.Helper()
	var present bool
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='snapshot_names')`).Scan(&present); err != nil {
		t.Fatal(err)
	}
	if present {
		return
	}
	// Main assigns the migration number in the integration branch. Apply the
	// same DDL to this fixture when running on the isolated Task branch.
	files, err := fs.Glob(migrations.Files, "*_snapshot_versions_and_archive.sql")
	if err != nil || len(files) != 1 {
		t.Fatalf("locate Snapshot migration: %v, %v", files, err)
	}
	ddl, err := migrations.Files.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, string(ddl)); err != nil {
		t.Fatal(err)
	}
}

func TestNamedSnapshotPublicationAndFixedRestore(t *testing.T) {
	ctx := context.Background()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	installSnapshotStorageTestSchema(t, ctx, db)
	ctl, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "fixture", Name: "Fixture", Version: 1,
		ImageDigest: "sha256:" + strings.Repeat("a", 64), Spec: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"source-a", "source-b", "source-c", "source-d", "source-e", "source-f", "source-g"} {
		if _, err := db.DB().ExecContext(ctx, `INSERT INTO machines
			(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running,last_user_activity_at)
			VALUES(?,?,'fixture',1,0,'stopped','{}','{}',0,0)`, id, id); err != nil {
			t.Fatal(err)
		}
	}

	conf := config.Defaults()
	conf.API.PublicOrigin = "https://platform.test"
	catalog := &snapshots.Catalog{DB: db}
	server := New(lifecycle.New(db, rt.NewResolver(nil, nil), conf), catalog, nil)
	p, err := server.Auth.Bootstrap(ctx, "owner", "isolated-test-password")
	if err != nil {
		t.Fatal(err)
	}
	org := ownOrganizationTestMachines(t, server, p, "source-a", "source-b", "source-c", "source-d", "source-e", "source-f", "source-g")
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := server.Auth.IssueTokenTx(ctx, tx, p, "snapshot-test", auth.Scope{Access: auth.AccessManage}, nil)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	selectedOrg := org
	request := func(method, path, body, key string, expected int64, code int, result any) {
		t.Helper()
		r := httptest.NewRequest(method, conf.API.PublicOrigin+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set(OrganizationHeader, selectedOrg)
		r.Header.Set("If-Control-Epoch", ctl.ControlEpoch)
		r.Header.Set("Idempotency-Key", key)
		if expected > 0 {
			r.Header.Set("If-Match", fmt.Sprintf("%q", fmt.Sprint(expected)))
		}
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, code, w.Body.String())
		}
		if result != nil {
			if err := json.Unmarshal(w.Body.Bytes(), result); err != nil {
				t.Fatal(err)
			}
		}
	}
	save := func(machine string, staged bool) registry.Operation {
		t.Helper()
		var op registry.Operation
		request("POST", "/v1/machines/"+machine+"/snapshots",
			fmt.Sprintf(`{"name":"base","purpose":"clone","staged":%t}`, staged), "capture-"+machine, 1, http.StatusAccepted, &op)
		return op
	}
	// These catalog writes stand in for the external capture runtime. Admission,
	// listing, alias promotion and the restore pin all use their HTTP paths.
	publish := func(op registry.Operation, id, publication string) {
		t.Helper()
		_, err := db.Transition(ctx, op.ID, registry.TransitionRequest{State: registry.Dispatching, Stage: "capture", Dispatch: json.RawMessage(`{}`), MaxHeavy: 16})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Transition(ctx, op.ID, registry.TransitionRequest{State: registry.Observing, Stage: "verify"}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Transition(ctx, op.ID, registry.TransitionRequest{State: registry.Succeeded, Stage: "completed", Effect: registry.EffectApplied,
			Apply: func(ctx context.Context, tx *sql.Tx) error {
				manifest := snapshots.Manifest{
					TemplateID:  "fixture",
					Environment: &environment.Configuration{Revision: 8, Env: map[string]string{"SAVED": "base", "INHERITED": "setting"}},
					Product: &registry.MachineSpecCapture{Spec: machinespec.Spec{Version: 1,
						Labels: map[string]string{"team": "original", "keep": "value"}, Env: map[string]string{"SAVED": "base"}}},
				}
				if id == "snap_v1" {
					manifest.DefaultHTTPS = &registry.DefaultHTTPSPolicy{
						Public: true, BotProtection: "sleep_only", Mode: "manual", Port: 18081, Protocol: "http",
					}
				} else if id == "snap_v2" {
					manifest.DefaultHTTPS = &registry.DefaultHTTPSPolicy{BotProtection: "on"}
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO snapshots
					(id,source_machine_id,purpose,task_content,state,relative_path,provenance,manifest_json,created_at)
					VALUES(?,?,'clone','clean','ready',?,'local_record',?,1)`, id, op.MachineID, id, string(lifecycle.JSON(manifest))); err != nil {
					return err
				}
				return snapshots.CompleteVersion(ctx, tx, op.ID, id, op.MachineID)
			}}); err != nil {
			t.Fatal(err)
		}
		item, err := catalog.Get(ctx, id)
		if err != nil || item.Version == nil || item.Version.Publication != publication {
			t.Fatalf("saved %s version = %+v, %v", id, item.Version, err)
		}
	}
	const listPath = "/v1/snapshot-names/base/versions"
	current := func(id string, count int) snapshots.Versions {
		t.Helper()
		var result snapshots.Versions
		request("GET", listPath, "", "", 0, http.StatusOK, &result)
		if result.CurrentID != id || len(result.Items) != count {
			t.Fatalf("versions = %+v, want current %s with %d versions", result, id, count)
		}
		return result
	}
	publish(save("source-a", false), "snap_v1", "published")
	staged := save("source-b", true)
	concurrent := save("source-c", false)
	canceled := save("source-d", false)
	request("POST", "/v1/operations/"+canceled.ID+"/cancel", `{}`, "cancel", 0, http.StatusOK, nil)
	before := current("snap_v1", 1)
	var resolved registry.Operation
	const restore = `{"from_snapshot":"base","name":"new-machine"}`
	request("POST", "/v1/restores", restore, "restore", 0, http.StatusAccepted, &resolved)
	assertFixed := func(op registry.Operation, id string) {
		t.Helper()
		op, err := db.GetOperation(ctx, op.ID)
		if err != nil {
			t.Fatal(err)
		}
		var body copyRequest
		if err := json.Unmarshal(op.Request, &body); err != nil || body.SnapshotID != id {
			t.Fatalf("restore request = %s, want snapshot %s (%v)", op.Request, id, err)
		}
		var pinned string
		err = db.ReadDB().QueryRowContext(ctx, `SELECT snapshot_id FROM snapshot_pins
			WHERE owner_kind='operation' AND owner_id=?`, op.ID).Scan(&pinned)
		if err != nil || pinned != id {
			t.Fatalf("restore pin = %s, want %s (%v)", pinned, id, err)
		}
	}
	assertFixed(resolved, "snap_v1")
	publish(staged, "snap_v2", "staged")
	current("snap_v1", 2)
	request("POST", "/v1/snapshot-names/base/current", `{"snapshot_version":"snap_v2"}`, "stale-promote", before.Revision-1, http.StatusConflict, nil)
	var promote snapshots.Promotion
	request("POST", "/v1/snapshot-names/base/current", `{"snapshot_version":"snap_v2"}`, "promote", before.Revision, http.StatusOK, &promote)
	if !promote.Changed || promote.CurrentID != "snap_v2" {
		t.Fatalf("promotion = %+v", promote)
	}
	request("POST", "/v1/snapshot-names/base/current", `{"snapshot_version":"snap_v2"}`, "promote-noop", promote.Revision, http.StatusOK, &promote)
	if promote.Changed {
		t.Fatalf("repeat promotion = %+v", promote)
	}
	publish(concurrent, "snap_v3", "revision_conflict")
	current("snap_v2", 3)
	var replay registry.Operation
	request("POST", "/v1/restores", restore, "restore", 0, http.StatusAccepted, &replay)
	if replay.ID != resolved.ID {
		t.Fatalf("replayed restore %s, want %s", replay.ID, resolved.ID)
	}
	assertFixed(replay, "snap_v1")
	var historical registry.Operation
	request("POST", "/v1/restores", `{"snapshot_name":"base","snapshot_version":"snap_v1","name":"from-history"}`, "fixed", 0, http.StatusAccepted, &historical)
	assertFixed(historical, "snap_v1")
	assertPolicy := func(op registry.Operation, want registry.DefaultHTTPSPolicy) {
		t.Helper()
		policy, err := db.DefaultHTTPSPolicy(ctx, op.MachineID)
		if err != nil || policy != want {
			t.Fatalf("restore %s lost the fixed snapshot's HTTPS policy: %+v %v", op.ID, policy, err)
		}
	}
	want := registry.DefaultHTTPSPolicy{Public: true, BotProtection: "sleep_only", Mode: "manual", Port: 18081, Protocol: "http"}
	assertPolicy(resolved, want)
	assertPolicy(historical, want)
	baseline, err := catalog.Get(ctx, "snap_v1")
	if err != nil {
		t.Fatal(err)
	}
	for i, selector := range []string{`"snapshot_id":"snap_v1"`, `"from_snapshot":"base@snap_v1"`} {
		name := fmt.Sprintf("with-spec-%d", i)
		body := fmt.Sprintf(`{%s,"name":%q,"spec":{"version":1,"env":{"SAVED":%q},"labels":{"team":%q}}}`, selector, name, name, name)
		var op registry.Operation
		request("POST", "/v1/restores", body, name, 0, http.StatusAccepted, &op)
		assertFixed(op, "snap_v1")
		assertPolicy(op, want)
		product, err := db.GetMachineSpec(ctx, op.MachineID)
		if err != nil || product.Current.Env["SAVED"] != name || product.Current.Labels["team"] != name || product.Current.Labels["keep"] != "value" {
			t.Fatal(product, err)
		}
		machine, err := db.GetMachine(ctx, op.MachineID)
		if err != nil {
			t.Fatal(err)
		}
		config, err := environment.FromSpec(machine.Spec)
		if err != nil || config == nil || config.Env["SAVED"] != name || config.Env["INHERITED"] != "setting" {
			t.Fatal(config, err)
		}
	}
	unchanged, err := catalog.Get(ctx, baseline.ID)
	if err != nil || string(unchanged.Manifest) != string(baseline.Manifest) {
		t.Fatalf("original capture changed: %s, %v", unchanged.Manifest, err)
	}
	var team struct {
		ID string `json:"team_id"`
	}
	request("POST", "/v1/organizations/"+org+"/teams", `{"name":"Engineering"}`, "team", 0, http.StatusOK, &team)
	request("PUT", "/v1/organizations/"+org+"/teams/"+team.ID+"/default-snapshot",
		`{"snapshot_name":"base"}`, "private-team-default", 0, http.StatusConflict, nil)
	// The saved versions keep the scope they had at capture time.
	if _, err := db.DB().ExecContext(ctx, "UPDATE machine_ownership SET visibility='shared' WHERE machine_id='source-e'"); err != nil {
		t.Fatal(err)
	}
	publish(save("source-e", false), "snap_team", "published")
	request("PUT", "/v1/organizations/"+org+"/teams/"+team.ID+"/members/"+p.ID,
		`{"role":"member"}`, "team-member", 0, http.StatusOK, nil)
	request("PUT", "/v1/organizations/"+org+"/teams/"+team.ID+"/default-snapshot",
		`{"snapshot_name":"base"}`, "shared-team-default", 0, http.StatusOK, nil)
	var teamRestore, explicitRestore registry.Operation
	request("POST", "/v1/machines", `{"name":"team-default-create"}`, "team-default", 0, http.StatusAccepted, &teamRestore)
	request("POST", "/v1/machines", `{"name":"explicit-snapshot-create","from_snapshot":"base@snap_v2"}`, "explicit-snap", 0, http.StatusAccepted, &explicitRestore)
	assertFixed(teamRestore, "snap_team")
	assertFixed(explicitRestore, "snap_v2")
	var private registry.Operation
	request("POST", "/v1/restores", `{"from_snapshot":"base@snap_v2","name":"restore-private",
		"spec":{"version":1,"env":{"SAVED":"changed-private"}}}`, "restore-private", 0, http.StatusAccepted, &private)
	assertPolicy(private, registry.DefaultHTTPSPolicy{BotProtection: "on", Mode: "auto"})

	var other registry.Organization
	request("POST", "/v1/organizations", `{"name":"Other"}`, "other", 0, http.StatusOK, &other)
	if _, err := db.DB().ExecContext(ctx, "UPDATE machine_ownership SET organization_id=? WHERE machine_id IN ('source-f','source-g')", other.ID); err != nil {
		t.Fatal(err)
	}
	selectedOrg = other.ID
	publish(save("source-f", false), "snap_other_v1", "published")
	publish(save("source-g", false), "snap_other_v2", "published")
	current("snap_other_v2", 2)
	request("GET", "/v1/snapshots/snap_v1", "", "", 0, http.StatusNotFound, nil)
	selectedOrg = org
	request("PATCH", "/v1/organizations/"+org+"/defaults", `{"keep_snapshot_versions":2}`, "keep-2", 0, http.StatusOK, nil)
	current("snap_team", 4)
	if _, err := db.DB().ExecContext(ctx, `UPDATE snapshots SET created_at = CASE id
		WHEN 'snap_v1' THEN 1 WHEN 'snap_v2' THEN 2 WHEN 'snap_v3' THEN 3 WHEN 'snap_team' THEN 4
		WHEN 'snap_other_v1' THEN 1 ELSE 2 END`); err != nil {
		t.Fatal(err)
	}
	rows, err := db.ReadDB().QueryContext(ctx, organizationSnapshotRetentionCTE+" SELECT id FROM excess_versions ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	var excess []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		excess = append(excess, id)
	}
	if err := rows.Close(); err != nil || strings.Join(excess, ",") != "snap_other_v1,snap_v1" {
		t.Fatalf("retention should keep a promoted predecessor and both current versions: %v (%v)", excess, err)
	}
}
