package platformapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/automation"
	"sandbox-platform/internal/composio"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/sealed"
	"sandbox-platform/internal/snapshots"
)

func automationFixture(t *testing.T) (*Server, automation.RunRecord, *time.Time) {
	t.Helper()
	ctx := context.Background()
	state := t.TempDir()
	db, err := registry.Open(ctx, filepath.Join(state, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	// The module's functional tests also run before shared migration
	// registration is merged.
	var exists bool
	if err := db.ReadDB().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='automation_jobs')").Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if !exists {
		migration, err := os.ReadFile("../../migrations/pending/automation.sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB().ExecContext(ctx, string(migration)); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "template", Name: "test", Version: 1, ImageDigest: "sha256:fixture"}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.StateDir = state
	s := New(lifecycle.New(db, rt.NewResolver(nil, nil), cfg), &snapshots.Catalog{DB: db}, nil)
	owner, err := s.Auth.Bootstrap(ctx, "owner", "test password for automation")
	if err != nil {
		t.Fatal(err)
	}
	ctl, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.November, 28, 1, 0, 0, 0, time.UTC)
	s.automation.now = func() time.Time { return now }
	if _, err := db.DB().ExecContext(ctx, `INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
        VALUES('fixture','fixture','template',1,0,'running','{}','{}',0);
        INSERT INTO operations(id,control_epoch,principal_id,machine_id,binding_generation,kind,state,stage,request_json,effect,created_at,updated_at,heavy)
        VALUES('op_fixture',?,?,'fixture',0,'task_start','succeeded','done','{}','applied',0,0,0)`, ctl.ControlEpoch, owner.ID); err != nil {
		t.Fatal(err)
	}
	fixtureOwnsMachines(t, db, "fixture")
	run := automation.RunRecord{Run: automation.Run{ID: "arun_fixture", MachineID: "fixture", EntryPath: "/workspace/test.run.ts", Generation: 1,
		State: "background", OperationID: "op_fixture", TaskID: "task_fixture", SourceHash: "hash"},
		JobKey: automation.JobID("fixture", "/workspace/test.run.ts"), PrincipalID: owner.ID, Attempt: 1, Settled: true}
	run.JobID = run.JobKey
	writeAutomationFixture(t, s, run, nil)
	return s, run, &now
}

func writeAutomationFixture(t *testing.T, s *Server, run automation.RunRecord, registrations []automation.Registration) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := automation.SaveRun(ctx, tx, run); err != nil {
		t.Fatal(err)
	}
	if run.JobID != "" {
		if err := s.saveAutomationJob(ctx, tx, run, registrations, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestAutomationReconciliationReachesRunsBeyondItsBatchLimit(t *testing.T) {
	s, tail, now := automationFixture(t)
	ctx := t.Context()
	tx, err := s.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM automation_jobs WHERE id = ?;
		DELETE FROM automation_runs WHERE id = ?;
		UPDATE operations SET state='observing' WHERE id='op_fixture';
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash)
		  VALUES('bind_scan','fixture',1,'runtime-scan','current','scan-tasks','test-spec');
		UPDATE machines SET current_binding_id='bind_scan',binding_generation=1 WHERE id='fixture'
	`, tail.JobID, tail.ID); err != nil {
		t.Fatal(err)
	}
	for i := range 128 {
		active := tail
		active.ID = fmt.Sprintf("arun_active_%03d", i)
		active.JobID = ""
		active.JobKey = active.ID
		active.BindingID = "bind_scan"
		active.State = "running"
		if err := automation.SaveRun(ctx, tx, active); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	writeAutomationFixture(t, s, tail, nil)
	for _, want := range []string{"background", "exited"} {
		if err := s.reconcileAutomationRuns(ctx, *now); err != nil {
			t.Fatal(err)
		}
		got, err := automation.GetRun(ctx, s.DB.ReadDB(), tail.ID)
		if err != nil || got.State != want {
			t.Fatalf("tail run after reconciliation: got %q, want %q: %v", got.State, want, err)
		}
	}
	var active int
	if err := s.DB.ReadDB().QueryRowContext(ctx, "SELECT count(*) FROM automation_runs WHERE state='running'").Scan(&active); err != nil || active != 128 {
		t.Fatalf("long-running runs changed: %d, %v", active, err)
	}
}

func TestAutomationRetriesOnlyRegisteredJobsWithControlledClock(t *testing.T) {
	s, run, clock := automationFixture(t)
	ctx := context.Background()
	code := 37
	delays := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}
	for attempt := 1; attempt <= automation.MaxAttempts; attempt++ {
		run.ID = fmt.Sprintf("arun_fixture_%d", attempt)
		run.Attempt = attempt
		writeAutomationFixture(t, s, run, nil)
		s.finishAutomationRun(ctx, run, *clock, &code, "runner failed", false)
		out, err := automation.GetJob(ctx, s.DB.ReadDB(), run.JobKey)
		if err != nil {
			t.Fatal(err)
		}
		if attempt == automation.MaxAttempts {
			if out.State != "failed" || out.NextAttemptAt != nil {
				t.Fatalf("final attempt: %+v", out.Job)
			}
		} else if out.State != "retrying" || out.NextAttemptAt == nil || out.NextAttemptAt.Sub(*clock) != delays[attempt-1] {
			t.Fatalf("attempt %d: %+v", attempt, out.Job)
		}
		*clock = clock.Add(30 * time.Second)
	}

	one := run
	one.EntryPath = "/workspace/one.run.ts"
	one.ID, one.JobID, one.JobKey, one.State = "arun_one", "", automation.JobID(run.MachineID, one.EntryPath), "running"
	writeAutomationFixture(t, s, one, nil)
	s.finishAutomationRun(ctx, one, *clock, &code, "one shot process exit", false)
	result, err := automation.GetRun(ctx, s.DB.ReadDB(), one.ID)
	if err != nil || result.State != "failed" || result.ExitCode == nil || *result.ExitCode != code || result.JobID != "" {
		t.Fatalf("one shot receipt: %+v, %v", result, err)
	}
	var jobs int
	if err := s.DB.ReadDB().QueryRowContext(ctx, "SELECT count(*) FROM automation_jobs WHERE id=?", one.JobKey).Scan(&jobs); err != nil || jobs != 0 {
		t.Fatalf("one shot Job count: %d, %v", jobs, err)
	}
}

type automationTestProvider struct{}

func (automationTestProvider) Invoke(_ context.Context, _ []byte, op string, input, result any) error {
	if op != "trigger_schema" {
		return fmt.Errorf("unexpected M06 provider operation %s for %v", op, input)
	}
	*result.(*composio.TriggerSchema) = composio.TriggerSchema{Slug: "GITHUB_EVENT", Toolkit: "github",
		Payload: json.RawMessage(`{"type":"object","required":["number"],"properties":{"number":{"type":"integer"}}}`)}
	return nil
}

func TestAutomationM06DeliveryLifecycleAndTTL(t *testing.T) {
	s, run, clock := automationFixture(t)
	ctx := context.Background()
	service := composio.New(s.DB, sealed.New(s.Config.StateDir), automationTestProvider{})
	if _, err := service.ConfigureProject(ctx, composio.ProjectConfig{APIKey: "fixture-key"}); err != nil {
		t.Fatal(err)
	}
	s.automation.accounts = service
	run.Bindings = []automation.Dependency{{Toolkit: "github", Alias: "qa", ConnectionID: "appconn_qa"}}
	schema, err := service.ResolveTriggerSchema(ctx, "github", "GITHUB_EVENT", "")
	if err != nil {
		t.Fatal(err)
	}
	registrations := []automation.Registration{{ID: "reg_1", Kind: "trigger", Toolkit: "github", Alias: "qa", Slug: "GITHUB_EVENT", SchemaHash: schema.Hash, ProviderID: "trigger_qa"}}
	writeAutomationFixture(t, s, run, registrations)
	route := automationRouteID(run, "github", "qa")
	if _, err := s.DB.DB().ExecContext(ctx, `INSERT INTO automation_routes(route_id,generation,run_id) VALUES(?,1,?);
        INSERT INTO composio_connections(id,principal_id,provider_user_id,toolkit,alias,status,connected_account_id,authorize_key,authorize_request,expires_at,updated_at)
            VALUES('appconn_qa',?,'personal','github','qa','active','account','authorize','{}',0,0);
        INSERT INTO composio_provider_triggers(id,connection_id,slug,request_key,config_json,kind,fallback_reason,created_at)
            VALUES('trigger_qa','appconn_qa','GITHUB_EVENT','fixture','{}','webhook','',0)`, route, run.ID, run.PrincipalID); err != nil {
		t.Fatal(err)
	}

	seed := func(id string, received time.Time, payload string) {
		t.Helper()
		if _, err := s.DB.DB().ExecContext(ctx, `INSERT INTO composio_event_inbox(provider,event_id,webhook_id,event_type,event_time,trigger_id,trigger_slug,
            connected_account_id,auth_config_id,provider_user_id,provider_log_id,body,received_at)
            VALUES('composio',?,'webhook','composio.trigger.message','now','trigger_qa','GITHUB_EVENT','account','auth','personal','provider-log',?,?);
            INSERT INTO composio_event_deliveries(id,provider,event_id,trigger_id,connection_id,principal_id,job_id,job_generation)
            VALUES(?,'composio',?,'trigger_qa','appconn_qa',?,?,1)`, id, payload, received.UnixMilli(), id, id, run.PrincipalID, route); err != nil {
			t.Fatal(err)
		}
	}
	seed("event_expired", clock.Add(-automation.EventTTL), `{"data":{"number":1}}`)
	seed("event_ready", clock.Add(-time.Second), `{"data":{"number":2}}`)
	seed("event_malformed", *clock, `{"data":{"number":"not an integer"}}`)
	if err := s.ingestAutomationDeliveries(ctx, *clock); err != nil {
		t.Fatal(err)
	}
	if pending, err := service.PendingDeliveries(ctx, 20); err != nil || len(pending) != 0 {
		t.Fatalf("M06 pending: %+v, %v", pending, err)
	}

	current := func(id, wantState, wantReason string) {
		t.Helper()
		var state, reason string
		if err := s.DB.ReadDB().QueryRowContext(ctx, "SELECT state,reason FROM automation_deliveries WHERE id=?", id).Scan(&state, &reason); err != nil || state != wantState || reason != wantReason {
			t.Fatalf("%s = %s/%s, %v", id, state, reason, err)
		}
	}
	current("event_expired", "dropped", "delivery_expired")
	current("event_malformed", "dropped", "invalid_event_payload")
	call := httptest.NewRequest(http.MethodPost, "/v1/guest/automation/any/pending", nil)
	out := httptest.NewRecorder()
	if err := s.claimAutomationDeliveries(out, call, run, 10); err != nil {
		t.Fatal(err)
	}
	var response struct {
		Items []automation.Delivery `json:"items"`
	}
	if err := json.Unmarshal(out.Body.Bytes(), &response); err != nil || len(response.Items) != 1 || response.Items[0].ID != "event_ready" {
		t.Fatalf("claim: %v %s", err, out.Body.String())
	}
	current("event_ready", "claimed", "")
	if err := s.finishAutomationDelivery(httptest.NewRecorder(), call, run, "event_ready", "handler_failed"); err != nil {
		t.Fatal(err)
	}
	current("event_ready", "completed", "handler_failed")
	again := httptest.NewRecorder()
	if err := s.claimAutomationDeliveries(again, call, run, 10); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(again.Body.Bytes(), &response); err != nil || len(response.Items) != 0 {
		t.Fatalf("second claim: %s, %v", again.Body.String(), err)
	}

	seed("event_replaced", *clock, `{"data":{"number":3}}`)
	replacement := run
	replacement.Generation++
	replacement.ID += "_new"
	writeAutomationFixture(t, s, replacement, registrations)
	if err := s.ingestAutomationDeliveries(ctx, *clock); err != nil {
		t.Fatal(err)
	}
	current("event_replaced", "dropped", "generation_replaced")
	if err := s.claimAutomationDeliveries(httptest.NewRecorder(), call, run, 10); err == nil {
		t.Fatal("stale runner claimed a delivery")
	}
}

func TestAutomationSchedulerQueriesCurrentBindingPower(t *testing.T) {
	s, _, clock := automationFixture(t)
	ctx := context.Background()
	if err := s.automationTick(ctx, ctx, *clock); err != nil {
		t.Fatal(err)
	}
}

type automationProviderFunc func(context.Context, []byte, string, any, any) error

func (fn automationProviderFunc) Invoke(ctx context.Context, key []byte, op string, input, output any) error {
	return fn(ctx, key, op, input, output)
}

func TestAutomationScopedAuthorizationAndUnchangedTriggerReuse(t *testing.T) {
	s, base, _ := automationFixture(t)
	ctx := context.Background()
	source := strings.Repeat("a", 64)
	authorizations, upserts := 0, 0
	remoteStatus := "INITIATED"
	provider := automationProviderFunc(func(_ context.Context, key []byte, op string, input, output any) error {
		if string(key) != "fixture-key" {
			return fmt.Errorf("missing fixture project key")
		}
		switch op {
		case "connection.authorize":
			args := input.(map[string]string)
			if args["alias"] != "second" || args["toolkit"] != "github" {
				return fmt.Errorf("wrong authorization selector: %v", args)
			}
			authorizations++
			return json.Unmarshal([]byte(`{"id":"ca_second","redirectURL":"https://oauth.example.invalid/github/second"}`), output)
		case "connection.get":
			value := map[string]string{"id": "ca_second", "toolkit": "github", "authConfigId": "ac_fixture", "status": remoteStatus}
			return json.Unmarshal(lifecycle.JSON(value), output)
		case "trigger_schema":
			*output.(*composio.TriggerSchema) = composio.TriggerSchema{Slug: "GITHUB_EVENT", Toolkit: "github", Config: json.RawMessage(`{"type":"object"}`)}
		case "trigger.upsert":
			var spec map[string]any
			if err := json.Unmarshal(lifecycle.JSON(input), &spec); err != nil {
				return err
			}
			if spec["connectedAccountID"] != "ca_second" {
				return fmt.Errorf("wrong trigger account: %v", spec["connectedAccountID"])
			}
			upserts++
			*output.(*composio.ProviderTrigger) = composio.ProviderTrigger{ID: "tr_shared", Type: "webhook"}
		default:
			return fmt.Errorf("unexpected provider action %s", op)
		}
		return nil
	})
	s.automation.accounts = composio.New(s.DB, sealed.New(s.Config.StateDir), provider)
	if _, err := s.automation.accounts.ConfigureProject(ctx, composio.ProjectConfig{APIKey: "fixture-key"}); err != nil {
		t.Fatal(err)
	}
	run := base
	run.EntryPath = "/workspace/nested.run.ts"
	run.ID, run.JobKey, run.JobID = "arun_scoped", automation.JobID(run.MachineID, run.EntryPath), ""
	run.State, run.SourceHash, run.Settled = "running", "", false
	writeAutomationFixture(t, s, run, nil)
	request := httptest.NewRequest(http.MethodPost, "/v1/guest/automation/fixture/preflight", nil)
	preflight := automation.Preflight{SourceHash: source, Bindings: []automation.Dependency{{Toolkit: "github", Alias: "second"}}}
	if err := s.preflightAutomation(httptest.NewRecorder(), request, run, preflight); err != nil {
		t.Fatal(err)
	}
	job, err := automation.GetJob(ctx, s.DB.ReadDB(), run.JobKey)
	if err != nil || job.State != "blocked" || len(job.Bindings) != 1 || job.Bindings[0].Alias != "second" ||
		job.Bindings[0].AuthorizationURL != "https://oauth.example.invalid/github/second" {
		t.Fatalf("wrong blocked job: %+v, %v", job.Job, err)
	}
	remoteStatus = "ACTIVE"
	schema, err := s.automation.accounts.ResolveTriggerSchema(ctx, "github", "GITHUB_EVENT", "")
	if err != nil {
		t.Fatal(err)
	}
	reg := automation.Registration{ID: "reg_1", Kind: "trigger", Toolkit: "github", Alias: "second", Slug: "GITHUB_EVENT", SchemaHash: schema.Hash, Config: json.RawMessage(`{}`)}
	for generation := int64(1); generation <= 2; generation++ {
		start := run
		start.ID = fmt.Sprintf("arun_scoped_gen_%d", generation)
		start.JobID, start.Generation, start.SourceHash = run.JobKey, generation, source
		writeAutomationFixture(t, s, start, nil)
		if err := s.preflightAutomation(httptest.NewRecorder(), request, start, preflight); err != nil {
			t.Fatal(err)
		}
		start, err = automation.GetRun(ctx, s.DB.ReadDB(), start.ID)
		if err != nil || len(start.Bindings) != 1 || start.Bindings[0].ConnectionID == "" {
			t.Fatalf("unbound: %+v %v", start, err)
		}
		if err := s.settleAutomation(httptest.NewRecorder(), request, start, []automation.Registration{reg}, automation.SourceBundle{}); err != nil {
			t.Fatal(err)
		}
		job, err = automation.GetJob(ctx, s.DB.ReadDB(), run.JobKey)
		if err != nil || job.State != "background" || job.Generation != generation || len(job.Registrations) != 1 || job.Registrations[0].ProviderID != "tr_shared" {
			t.Fatalf("wrong settled job: %+v, %v", job.Job, err)
		}
	}
	if authorizations != 1 || upserts != 1 {
		t.Fatalf("provider operations: %d authorizations, %d trigger creates", authorizations, upserts)
	}
}
