package platformapi

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/backups"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
)

func ownOrganizationTestMachines(t *testing.T, s *Server, p auth.Principal, ids ...string) string {
	t.Helper()
	org, err := s.DB.CurrentOrganization(t.Context(), p.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		_, err := s.DB.DB().ExecContext(t.Context(), `INSERT INTO machine_ownership
			(machine_id,organization_id,owner_principal_id,visibility) VALUES(?,?,?,'private')`, id, org.ID, p.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	return org.ID
}

func TestOrganizationDefaultsAndQuotaThroughHTTP(t *testing.T) {
	ctx := t.Context()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "org-template", Name: "Fixture", Version: 1,
		ImageDigest: "sha256:" + strings.Repeat("f", 64), Spec: json.RawMessage(`{"boot_mode":"oci"}`)}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.API.PublicOrigin = "https://platform.test"
	cfg.Gateway.AppsDomain = "apps.test"
	s := New(lifecycle.New(db, rt.NewResolver(nil, nil), cfg), &snapshots.Catalog{DB: db}, nil)
	s.ingress.botVerifier = &botVerifier{}
	owner, err := s.Auth.Bootstrap(ctx, "org-owner", "password-for-org-test")
	if err != nil {
		t.Fatal(err)
	}
	token := func(p auth.Principal) string {
		t.Helper()
		var value string
		err := db.Write(ctx, func(tx *sql.Tx) error {
			var err error
			_, value, err = s.Auth.IssueTokenTx(ctx, tx, p, "test", p.Scope, nil)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	ownerToken := token(owner)
	primary := ownOrganizationTestMachines(t, s, owner)
	ctl, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, org, token, key, body string, rev int64) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, cfg.API.PublicOrigin+"/v1/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("If-Control-Epoch", ctl.ControlEpoch)
		req.Header.Set("Idempotency-Key", key)
		if org != "" {
			req.Header.Set(OrganizationHeader, org)
		}
		if rev != 0 {
			req.Header.Set("If-Match", fmt.Sprintf("%q", fmt.Sprint(rev)))
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w
	}
	check := func(w *httptest.ResponseRecorder, code int, out any) {
		t.Helper()
		if w.Code != code {
			t.Fatalf("HTTP %d, want %d: %s", w.Code, code, w.Body.String())
		}
		if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}
	var secondary registry.Organization
	check(request("POST", "organizations", "", ownerToken, "second-org", `{"name":"Second"}`, 0), 200, &secondary)

	// Establish the second identity and its two memberships through the public
	// invitations API, just as an installed control plane would.
	const username, password = "org-member", "password-for-org-member"
	for _, org := range []string{primary, secondary.ID} {
		var invitation struct{ Token string }
		check(request("POST", "organizations/"+org+"/invitations", org, ownerToken, "invite-"+org,
			`{"username":"org-member","role":"member"}`, 0), 200, &invitation)
		body := lifecycle.JSON(map[string]string{"token": invitation.Token, "password": password})
		req := httptest.NewRequest("POST", cfg.API.PublicOrigin+"/v1/auth/organization-invitations/accept", strings.NewReader(string(body)))
		req.Header.Set("Origin", cfg.API.PublicOrigin)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		check(w, 200, nil)
	}
	member, err := s.Auth.Login(ctx, username, password)
	if err != nil {
		t.Fatal(err)
	}
	memberToken := token(member)
	policyPath := "organizations/" + primary + "/defaults"
	check(request("PATCH", policyPath, primary, memberToken, "forbidden-change", `{"cpu_count":3}`, 0), 403, nil)
	check(request("PATCH", policyPath, primary, ownerToken, "set-defaults",
		`{"cpu_count":3,"memory_mib":1536,"bot_protection":"on","idle_ignore_outbound":true,
		   "backup_schedule":{"interval_seconds":2,"retention_seconds":120},"keep_snapshot_versions":2}`, 0), 200, nil)
	create := func(name, org, resource string) registry.Operation {
		t.Helper()
		var op registry.Operation
		check(request("POST", "machines", org, memberToken, name,
			fmt.Sprintf(`{"template_id":"org-template","name":%q%s}`, name, resource), 0), 202, &op)
		return op
	}
	inherited := create("inherited", primary, `,"visibility":"shared"`)
	override := create("explicit", primary, `,"visibility":"shared","resources":{"cpu_count":2,"memory_mib":1024},
		"lifecycle_policy":{"activity":{"protect_outbound_connections":true}}`)
	other := create("other", secondary.ID, "")
	for _, fixture := range []struct {
		op       registry.Operation
		cpu      uint8
		memory   uint32
		outbound bool
		bot      string
	}{
		{inherited, 3, 1536, false, "on"}, {override, 2, 1024, true, "on"}, {other, 2, 4096, true, "off"},
	} {
		m, err := db.GetMachine(ctx, fixture.op.MachineID)
		if err != nil {
			t.Fatal(err)
		}
		var spec lifecycle.Create
		if err := json.Unmarshal(m.Spec, &spec); err != nil || spec.Resources.CPUs != fixture.cpu || spec.Resources.Memory != fixture.memory {
			t.Fatalf("resources %+v, want %d/%d (%v)", spec.Resources, fixture.cpu, fixture.memory, err)
		}
		desired, err := db.LifecyclePolicy(ctx, m.ID)
		if err != nil || desired.Desired.Activity.Outbound != fixture.outbound {
			t.Fatalf("outbound policy for %s: %+v %v", m.ID, desired.Desired.Activity, err)
		}
		https, err := db.DefaultHTTPSPolicy(ctx, m.ID)
		if err != nil || https.BotProtection != fixture.bot {
			t.Fatalf("browser check for %s: %v %v", m.ID, https, err)
		}
	}
	var schedule backups.MachineSchedule
	schedulePath := func(id string) string { return "machines/" + id + "/backups/schedule" }
	check(request("GET", schedulePath(inherited.MachineID), primary, memberToken, "", "", 0), 200, &schedule)
	if !schedule.Enabled || schedule.IntervalSeconds != 2 {
		t.Fatal(schedule)
	}
	check(request("PUT", schedulePath(override.MachineID), primary, memberToken, "override-backup",
		`{"interval_seconds":4,"retention_seconds":120}`, 0), 200, nil)
	check(request("DELETE", schedulePath(inherited.MachineID), primary, memberToken, "disable-backup", `{}`, 0), 200, nil)
	check(request("PUT", "machines/"+override.MachineID+"/ingress/settings", primary, memberToken, "bot-override",
		`{"bot_protection":"off"}`, 1), 200, nil)
	check(request("PUT", "machines/"+inherited.MachineID+"/ingress/settings", primary, memberToken, "manual-upstream",
		`{"https_mode":"manual","https_port":8080,"https_protocol":"http","ssh_enabled":false}`, 1), 200, nil)
	checkBot := func(machine, mode string) ingressSettings {
		t.Helper()
		settings, err := readIngress(ctx, db.ReadDB(), machine)
		if err != nil || settings.BotProtection != mode {
			t.Fatalf("browser check for %s: %+v %v, want %s", machine, settings, err, mode)
		}
		return settings
	}
	check(request("PATCH", policyPath, primary, ownerToken, "clear-bot-default", `{"bot_protection":null}`, 0), 200, nil)
	checkBot(inherited.MachineID, "off")
	check(request("PATCH", policyPath, primary, ownerToken, "new-machines-only",
		`{"bot_protection":"on","new_machines_only":true}`, 0), 200, nil)
	checkBot(inherited.MachineID, "off")
	check(request("PATCH", policyPath, primary, ownerToken, "change-defaults",
		`{"cpu_count":4,"idle_ignore_outbound":false,"bot_protection":"sleep_only",
		   "backup_schedule":{"interval_seconds":6,"retention_seconds":180}}`, 0), 200, nil)
	settings := checkBot(inherited.MachineID, "sleep_only")
	if !settings.HTTPSPublic || settings.Mode != "manual" || settings.Port != 8080 || settings.Protocol != "http" ||
		settings.SSHEnabled || settings.SSHRevision != 2 || settings.Revision != 4 {
		t.Fatalf("organization change modified the machine's ingress settings: %+v", settings)
	}
	check(request("GET", schedulePath(inherited.MachineID), primary, memberToken, "", "", 0), 200, &schedule)
	if schedule.Enabled {
		t.Fatal(schedule)
	}
	check(request("GET", schedulePath(override.MachineID), primary, memberToken, "", "", 0), 200, &schedule)
	if !schedule.Enabled || schedule.IntervalSeconds != 4 {
		t.Fatal(schedule)
	}
	fresh := create("after-change", primary, "")
	var newlyStored lifecycle.Create
	created, err := db.GetMachine(ctx, fresh.MachineID)
	if err != nil || json.Unmarshal(created.Spec, &newlyStored) != nil || newlyStored.Resources.CPUs != 4 {
		t.Fatalf("new defaults %+v %v", created, err)
	}
	before, err := db.GetMachine(ctx, inherited.MachineID)
	if err != nil || json.Unmarshal(before.Spec, &newlyStored) != nil || newlyStored.Resources.CPUs != 3 {
		t.Fatalf("updated existing resources %+v %v", before, err)
	}
	policy, err := db.LifecyclePolicy(ctx, inherited.MachineID)
	if err != nil || !policy.Desired.Activity.Outbound {
		t.Fatalf("updated existing standby policy %+v %v", policy, err)
	}
	// A restore without a captured ingress policy leaves an implicit default.
	if _, err := db.DB().ExecContext(ctx, "DELETE FROM machine_ingress WHERE machine_id=?", inherited.MachineID); err != nil {
		t.Fatal(err)
	}
	check(request("PATCH", policyPath, primary, ownerToken, "include-implicit-ingress", `{"bot_protection":"on"}`, 0), 200, nil)
	settings = checkBot(inherited.MachineID, "on")
	if settings.HTTPSPublic || settings.Mode != "auto" || !settings.SSHEnabled || settings.SSHRevision != 1 || settings.Revision != 2 {
		t.Fatalf("implicit ingress defaults were not preserved: %+v", settings)
	}
	checkBot(override.MachineID, "off")
	checkBot(fresh.MachineID, "sleep_only")
	checkBot(other.MachineID, "off")
	// Set a small tenant cap in the fixture. Concurrent requests still go
	// through the normal create endpoint and writer admission.
	if _, err := db.DB().ExecContext(ctx, "UPDATE organization_defaults SET machine_limit=4 WHERE organization_id=?", primary); err != nil {
		t.Fatal(err)
	}
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, name := range []string{"race-a", "race-b"} {
		go func() {
			results <- request("POST", "machines", primary, memberToken, name,
				fmt.Sprintf(`{"template_id":"org-template","name":%q}`, name), 0)
		}()
	}
	var winner registry.Operation
	accepted, rejected := 0, 0
	for range 2 {
		w := <-results
		switch w.Code {
		case 202:
			accepted++
			check(w, 202, &winner)
		case 429:
			rejected++
			if !strings.Contains(w.Body.String(), `"limit":4`) || !strings.Contains(w.Body.String(), `"used":4`) {
				t.Fatal(w.Body.String())
			}
		default:
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if accepted != 1 || rejected != 1 {
		t.Fatal(accepted, rejected)
	}
	// Model successful Worker deletion at the registry's normal transition
	// boundary, then verify the released slot at HTTP admission again.
	if _, err := db.Transition(ctx, winner.ID, registry.TransitionRequest{State: registry.Dispatching, Stage: "create", Dispatch: json.RawMessage(`{}`), MaxHeavy: 16}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Transition(ctx, winner.ID, registry.TransitionRequest{State: registry.Observing, Stage: "verify"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Transition(ctx, winner.ID, registry.TransitionRequest{State: registry.Succeeded, Stage: "completed", Effect: registry.EffectApplied, PromoteBinding: true}); err != nil {
		t.Fatal(err)
	}
	machine, err := db.GetMachine(ctx, winner.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	var remove registry.Operation
	check(request("DELETE", "machines/"+machine.ID, primary, memberToken, "delete", `{}`, machine.Revision), 202, &remove)
	if _, err := db.Transition(ctx, remove.ID, registry.TransitionRequest{State: registry.Dispatching, Stage: "delete", Dispatch: json.RawMessage(`{}`), MaxHeavy: 16}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Transition(ctx, remove.ID, registry.TransitionRequest{State: registry.Observing, Stage: "verify"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Transition(ctx, remove.ID, registry.TransitionRequest{State: registry.Succeeded, Stage: "completed", Effect: registry.EffectApplied, MarkDeleted: true}); err != nil {
		t.Fatal(err)
	}
	create("released-slot", primary, "")
	var quota registry.OrganizationMachineQuota
	quotaPath := "organizations/" + primary + "/machine-quota"
	check(request("GET", quotaPath, primary, memberToken, "", "", 0), 200, &quota)
	if quota.Used != 4 || quota.Limit != 4 {
		t.Fatal(quota)
	}
	var increase registry.OrganizationQuotaRequest
	check(request("POST", quotaPath+"/requests", primary, ownerToken, "request-quota", `{"requested_limit":5}`, 0), 200, &increase)
	approval := "operator/" + quotaPath + "/requests/" + increase.ID + "/decision"
	check(request("POST", approval, primary, memberToken, "forbidden-approval", `{"approve":true}`, 0), 403, nil)
	check(request("POST", approval, "", ownerToken, "approve-quota", `{"approve":true}`, 0), 200, nil)
	create("approved-slot", primary, "")
	check(request("GET", quotaPath, primary, memberToken, "", "", 0), 200, &quota)
	if quota.Used != 5 || quota.Limit != 5 {
		t.Fatal(quota)
	}
	check(request("GET", "organizations/"+secondary.ID+"/machine-quota", secondary.ID, memberToken, "", "", 0), 200, &quota)
	if quota.Used != 1 || quota.Limit != registry.DefaultOrganizationMachineLimit {
		t.Fatal(quota)
	}
	if err := s.ReconcileMachineBackups(ctx, time.Now().Add(time.Hour), true); err != nil {
		t.Fatal(err)
	}
}
