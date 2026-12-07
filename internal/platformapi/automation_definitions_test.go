package platformapi

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/automation"
	rt "sandbox-platform/internal/runtime"
)

type scaffoldGuest struct {
	m12TestAdapter
	rt.NativeGuestControl
	writes []rt.ExecRequest
}

func (g *scaffoldGuest) GuestExec(_ context.Context, _ rt.ExecutionRef, r rt.ExecRequest) (rt.ExecResult, error) {
	g.writes = append(g.writes, r)
	return rt.ExecResult{}, nil
}

func TestAutomationDefinitionLifecycle(t *testing.T) {
	g := &scaffoldGuest{}
	f := newM12StorageFixture(t, g)
	const root = "/v1/automations"
	const body = `{"machine_id":"storage","name":"nightly-healthcheck","description":"test","schedule":"*/15 * * * *","command":"echo ok"}`
	var job automation.Job
	for _, bad := range []string{strings.Replace(body, "*/15 * * * *", "invalid", 1), strings.Replace(body, "echo ok", "", 1), strings.Replace(body, "nightly-healthcheck", "../escape", 1)} {
		f.request("POST", root, bad, "invalid", f.manageToken, 0, 400, nil)
	}
	f.request("POST", root, body, "create", f.readToken, 0, 403, nil)
	f.request("POST", root, body, "create", f.manageToken, 0, 201, &job)
	if job.MachineID != m12TestMachine || job.Enabled == nil || !*job.Enabled || job.NextScheduledAt == nil || job.NextScheduledAt.Minute()%15 != 0 || len(g.writes) != 0 {
		t.Fatal(job, g.writes)
	}
	f.request("POST", root, body, "create", f.manageToken, 0, 201, nil)
	f.request("POST", root, body, "collision", f.manageToken, 0, 409, nil)
	for _, url := range []string{root, "/v1/machines/" + job.MachineID + "/automations"} {
		var page struct{ Items []automation.Job }
		f.request("GET", url, "", "", f.readToken, 0, 200, &page)
		if len(page.Items) != 1 || page.Items[0].ID != job.ID || page.Items[0].Description != "test" {
			t.Fatal(page)
		}
	}
	url := root + "/" + job.ID
	job = automation.Job{}
	f.request("PATCH", url, `{"enabled":false}`, "disable", f.manageToken, 0, 200, &job)
	if *job.Enabled || job.NextScheduledAt != nil {
		t.Fatal(job)
	}
	if _, err := f.DB.DB().Exec("UPDATE runtime_bindings SET power_state='running' WHERE id='m12-binding'"); err != nil {
		t.Fatal(err)
	}
	f.request("POST", url+"/run", "{}", "disabled-run", f.manageToken, 1, 409, nil)
	f.request("PATCH", url, `{"enabled":true}`, "enable", f.manageToken, 0, 200, &job)
	var run automation.Run
	f.request("POST", url+"/run", "{}", "run", f.manageToken, 1, 202, &run)
	if run.JobID != job.ID || run.State != "running" || run.OperationID == "" {
		t.Fatal(run)
	}
	m, err := f.DB.GetMachine(t.Context(), job.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.prepareManagedAutomationTask(t.Context(), *m.CurrentBinding, run.ID, map[string]string{}, nil); err != nil {
		t.Fatal(err)
	}
	if len(g.writes) != 1 || !strings.Contains(g.writes[0].Stdin, "echo ok") || len(g.writes[0].Command) != 10 ||
		!strings.HasPrefix(job.EntryPath, "/home/pock/workspace/.automations/") ||
		g.writes[0].Command[2] != "pock" || g.writes[0].Command[7] != job.EntryPath || g.writes[0].Command[8] != "/home/pock/workspace" || g.writes[0].Command[9] != "1" {
		t.Fatal(g.writes)
	}
	// A command-only run registers no guest handlers. Settling and exiting it
	// must leave its controller definition available for the next tick.
	row, err := automation.GetRun(t.Context(), f.DB.ReadDB(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(t.Context(), "POST", "/", nil)
	if err = f.preflightAutomation(httptest.NewRecorder(), req, row, automation.Preflight{SourceHash: strings.Repeat("a", 64)}); err != nil {
		t.Fatal(err)
	}
	row, err = automation.GetRun(t.Context(), f.DB.ReadDB(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.settleAutomation(httptest.NewRecorder(), req, row, nil, automation.SourceBundle{}); err != nil {
		t.Fatal(err)
	}
	zero := 0
	f.finishAutomationRun(t.Context(), row, f.automation.now(), &zero, "", false)
	persisted, err := automation.GetJob(t.Context(), f.DB.ReadDB(), job.ID)
	if err != nil || persisted.State != "exited" || persisted.ScriptContent != g.writes[0].Stdin || persisted.Schedule != job.Schedule || persisted.NextScheduledAt == nil {
		t.Fatal(persisted, err)
	}
	f.request("DELETE", url, "{}", "delete", f.manageToken, 0, 200, nil)
	f.request("GET", url, "", "", f.readToken, 0, 404, nil)
	var page struct{ Items []automation.Job }
	f.request("GET", root, "", "", f.readToken, 0, 200, &page)
	if len(page.Items) != 0 {
		t.Fatal(page)
	}
}

func TestAutomationCronAdmission(t *testing.T) {
	g := &scaffoldGuest{}
	f := newM12StorageFixture(t, g)
	if _, err := f.DB.DB().Exec("UPDATE runtime_bindings SET power_state='running' WHERE id='m12-binding'"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Minute)
	f.automation.now = func() time.Time { return now }
	var job automation.Job
	f.request("POST", "/v1/automations", `{"machine_id":"m_storage","name":"minute","schedule":"* * * * *","script_content":"console.log(42)"}`, "create", f.manageToken, 0, 201, &job)
	if len(g.writes) != 1 || g.writes[0].Stdin != "console.log(42)" {
		t.Fatal(g.writes)
	}
	now = now.Add(time.Minute)
	if err := f.automationTick(t.Context(), t.Context(), now); err != nil {
		t.Fatal(err)
	}
	f.automation.wakes.Wait()
	row, err := automation.GetJob(t.Context(), f.DB.ReadDB(), job.ID)
	if err != nil || row.State != "running" || row.Generation != 1 || !row.NextScheduledAt.Equal(now.Add(time.Minute)) {
		t.Fatal(row, err)
	}
}
