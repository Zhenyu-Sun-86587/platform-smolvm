package platformapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"sandbox-platform/internal/agentauth"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	rt "sandbox-platform/internal/runtime"
)

// Run the production guest materializer against a private, disposable home.
type agentGuest struct {
	m12TestAdapter
	rt.NativeGuestControl
	home    string
	writes  int
	offline bool
}

func (g *agentGuest) GuestExec(ctx context.Context, ref rt.ExecutionRef, req rt.ExecRequest) (rt.ExecResult, error) {
	if g.offline {
		return rt.ExecResult{}, rt.ErrUnavailable
	}
	if ref.InstanceID != "worker-object" || len(req.Command) != 9 || strings.Join(req.Command[:7], " ") != "/usr/sbin/runuser -u pock -- /usr/bin/python3 -I -c" || req.Command[8] != "/home/pock" {
		return rt.ExecResult{}, fmt.Errorf("invalid guest target")
	}
	cmd := exec.CommandContext(ctx, "python3", "-I", "-c", req.Command[7], g.home)
	if os.Geteuid() == 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 1000, Gid: 1000}}
	}
	cmd.Stdin = strings.NewReader(req.Stdin)
	if out, err := cmd.CombinedOutput(); err != nil {
		return rt.ExecResult{}, fmt.Errorf("guest materializer: %s: %w", out, err)
	}
	g.writes++
	return rt.ExecResult{}, nil
}
func agentFixture(t *testing.T) (m12StorageFixture, *agentGuest, string) {
	t.Helper()
	home, err := os.MkdirTemp("", "agent-auth-home-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	if os.Geteuid() == 0 {
		if err := os.Chown(home, 1000, 1000); err != nil {
			t.Fatal(err)
		}
	}
	g := &agentGuest{home: home}
	f := newM12StorageFixture(t, g)
	cfg := f.Config
	cfg.StateDir = t.TempDir()
	f.Server = New(lifecycle.New(f.DB, rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{{InstanceID: "m12-serve", BundleID: "m12-bundle"}: g}), cfg), f.Snapshots, nil)
	owner, err := f.Auth.Bootstrap(t.Context(), "owner", "storage-test-fixture")
	if err != nil {
		t.Fatal(err)
	}
	token := issueScopedToken(t, f.Server, f.DB, owner, "agent-auth", auth.Scope{Access: auth.AccessManage})
	if _, err = f.DB.DB().Exec("UPDATE runtime_bindings SET power_state='running' WHERE id='m12-binding'"); err != nil {
		t.Fatal(err)
	}
	return f, g, token
}

func TestAgentAccountDistribution(t *testing.T) {
	f, g, token := agentFixture(t)
	const base = "/v1/agent-accounts"
	const machine = "/v1/machines/m_storage/agent-auth"
	var list struct{ Items []agentauth.Summary }
	f.request("GET", base, "", "", token, 0, 200, &list)
	if len(list.Items) != 3 {
		t.Fatal(list)
	}
	if err := os.WriteFile(filepath.Join(g.home, ".claude.json"), []byte(`{"theme":"dark"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(filepath.Join(g.home, ".claude.json"), 1000, 1000); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct{ id, body, secret string }{
		{agentauth.Codex, `{"method":"import","credentials_json":{"tokens":{"id_token":"id","access_token":"private-codex-access","refresh_token":"private-codex-refresh","account_id":"acct"}}}`, "private-codex"},
		{agentauth.Claude, `{"method":"setup_token","setup_token":"sk-ant-oat01-private-setup","account_email":"test@example.test"}`, "sk-ant-oat01-private"},
		{agentauth.Google, `{"method":"import","credentials_json":"{\"access_token\":\"private-google-access\",\"refresh_token\":\"private-google-refresh\",\"token_type\":\"Bearer\"}"}`, "private-google"},
	}
	for _, tc := range tests {
		t.Run(tc.id, func(t *testing.T) {
			url := base + "/" + tc.id
			f.request("POST", url+"/complete", tc.body, "connect", f.manageToken, 0, 403, nil)
			var summary agentauth.Summary
			f.request("POST", url+"/complete", tc.body, "connect", token, 0, 200, &summary)
			if !summary.Connected || !summary.Auto || summary.Count != 1 {
				t.Fatalf("missing delivery: %+v", summary)
			}
			initial := g.writes
			f.request("POST", url+"/complete", tc.body, "connect", token, 0, 200, nil)
			if g.writes != initial {
				t.Fatal("replay redispatched")
			}
			status := f.request("GET", base, "", "", token, 0, 200, nil)
			if bytes.Contains(status.Body.Bytes(), []byte(tc.secret)) {
				t.Fatal("credential in API")
			}
			for _, query := range []string{"SELECT secret FROM agent_accounts WHERE provider=?", "SELECT response_json FROM idempotency WHERE scope GLOB ('POST /v1/agent-accounts/'||?||'/complete#org_*')"} {
				var blob []byte
				if err := f.DB.ReadDB().QueryRow(query, tc.id).Scan(&blob); err != nil || bytes.Contains(blob, []byte(tc.secret)) {
					t.Fatal("credential storage", err)
				}
			}
			for _, path := range agentauth.Paths(tc.id) {
				name := filepath.Join(g.home, strings.TrimPrefix(path, "/home/pock/"))
				st, err := os.Stat(name)
				if err != nil || st.Mode().Perm() != 0600 {
					t.Fatal(path, err)
				}
				if sys := st.Sys().(*syscall.Stat_t); os.Geteuid() == 0 && (sys.Uid != 1000 || sys.Gid != 1000) {
					t.Fatal("guest ownership", path)
				}
				if name != filepath.Join(g.home, ".claude.json") {
					parent, _ := os.Stat(filepath.Dir(name))
					if parent.Mode().Perm() != 0700 {
						t.Fatal("directory mode", path)
					}
				}
			}
			if data, err := os.ReadFile(filepath.Join(g.home, strings.TrimPrefix(agentauth.Paths(tc.id)[0], "/home/pock/"))); err != nil || !bytes.Contains(data, []byte(tc.secret)) {
				t.Fatal("wrong guest credential", err)
			}
			f.request("POST", url+"/sync", `{"machine_id":"unknown"}`, "wrong-target", token, 0, 404, nil)
			f.request("POST", machine+"/sync", `{"provider":"`+tc.id+`"}`, "sync-"+tc.id, token, 0, 200, nil)
			f.request("PATCH", url, `{"auto_sync":false}`, "disable", token, 0, 200, &summary)
			if summary.Auto {
				t.Fatal("auto still enabled")
			}
		})
	}
	var statuses struct{ Items []agentMachineStatus }
	f.request("GET", machine, "", "", f.readToken, 0, 200, &statuses)
	for _, item := range statuses.Items {
		if !item.Synced || !item.Connected {
			t.Fatal(item)
		}
	}
	if _, err := f.DB.DB().Exec("UPDATE runtime_bindings SET execution_epoch=2"); err != nil {
		t.Fatal(err)
	}
	f.request("GET", machine, "", "", f.readToken, 0, 200, &statuses)
	if statuses.Items[0].Synced {
		t.Fatal("stale execution reported synced")
	}
	f.request("PATCH", base+"/codex", `{"auto_sync":true}`, "enable", token, 0, 200, nil)
	previous := g.writes
	if _, err := f.DB.DB().Exec("UPDATE runtime_bindings SET execution_epoch=3"); err != nil {
		t.Fatal(err)
	}
	f.reconcileAgentAuth(t.Context())
	if g.writes != previous+1 {
		t.Fatal("lifecycle dispatch", previous, g.writes)
	}
	if _, err := f.DB.DB().Exec("UPDATE runtime_bindings SET power_state='stopped'; UPDATE runtime_bindings SET power_state='running'"); err != nil {
		t.Fatal(err)
	}
	f.reconcileAgentAuth(t.Context())
	if g.writes != previous+2 {
		t.Fatal("wake reused a stale receipt")
	}
	for _, tc := range tests {
		var receipt struct {
			Cleaned []string `json:"cleaned_machines"`
		}
		f.request("DELETE", base+"/"+tc.id, "{}", "disconnect", token, 0, 200, &receipt)
		if len(receipt.Cleaned) != 1 {
			t.Fatal(receipt)
		}
		if _, err := os.Stat(filepath.Join(g.home, strings.TrimPrefix(agentauth.Paths(tc.id)[0], "/home/pock/"))); !os.IsNotExist(err) {
			t.Fatal("credential survived disconnect")
		}
	}
	prefs, err := os.ReadFile(filepath.Join(g.home, ".claude.json"))
	if err != nil || !bytes.Contains(prefs, []byte("dark")) || bytes.Contains(prefs, []byte("test@example.test")) {
		t.Fatal(string(prefs), err)
	}
}

func TestAgentAccountRefreshAndDeferredCleanup(t *testing.T) {
	f, g, token := agentFixture(t)
	const url = "/v1/agent-accounts/codex"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q map[string]string
		json.NewDecoder(r.Body).Decode(&q)
		if q["grant_type"] != "refresh_token" || q["refresh_token"] != "old" {
			t.Error("unexpected refresh")
		}
		fmt.Fprint(w, `{"access_token":"new-access","refresh_token":"rotated","expires_in":3600}`)
	}))
	defer upstream.Close()
	c := f.agentVault.OAuth.Clients[agentauth.Codex]
	c.Token = upstream.URL
	f.agentVault.OAuth.Clients[agentauth.Codex] = c
	g.offline = true
	var account agentauth.Summary
	f.request("POST", url+"/complete", fmt.Sprintf(`{"method":"import","credentials_json":{"access_token":"expiring","refresh_token":"old","expires_at":%d}}`, time.Now().Add(time.Minute).Unix()), "connect", token, 0, 200, &account)
	if len(account.Errors) != 1 || account.Count != 0 {
		t.Fatal(account)
	}
	g.offline = false
	f.request("POST", url+"/sync", "{}", "retry", token, 0, 200, nil)
	data, err := os.ReadFile(filepath.Join(g.home, ".codex/auth.json"))
	if err != nil || !bytes.Contains(data, []byte("rotated")) {
		t.Fatal("rotated credential missing", err)
	}
	if _, err = f.DB.DB().Exec("UPDATE runtime_bindings SET power_state='stopped'"); err != nil {
		t.Fatal(err)
	}
	f.request("DELETE", url, "{}", "disconnect", token, 0, 200, nil)
	f.request("POST", url+"/complete", `{"auto_sync":false,"credentials_json":{"access_token":"replacement"}}`, "reconnect", token, 0, 200, nil)
	if _, err = f.DB.DB().Exec("UPDATE runtime_bindings SET power_state='running',execution_epoch=2"); err != nil {
		t.Fatal(err)
	}
	f.reconcileAgentAuth(t.Context())
	if _, err = os.Stat(filepath.Join(g.home, ".codex/auth.json")); !os.IsNotExist(err) {
		t.Fatal("cleanup not retried")
	}
}

func TestComposioProjectSelfHost(t *testing.T) {
	t.Setenv("COMPOSIO_API_KEY", "")
	worker := filepath.Join(t.TempDir(), "worker.py")
	if err := os.WriteFile(worker, []byte(`import json,sys
req=json.load(sys.stdin)
assert req["apiKey"]=="test-composio-secret" and req["baseURL"]=="https://composio.example.test" and req["operation"]=="project.usage"
print(json.dumps({"result":{"instant_charge_usd":"1.23"}}))
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SANDBOX_COMPOSIO_NODE", "python3")
	t.Setenv("SANDBOX_COMPOSIO_WORKER", worker)
	f, _, token := agentFixture(t)
	const url = "/v1/integrations/composio/project"
	before := f.request("GET", url, "", "", token, 0, 200, nil)
	if !strings.Contains(before.Body.String(), `"configured":false`) {
		t.Fatal(before.Body.String())
	}
	const input = `{"api_key":"test-composio-secret","webhook_secret":"test-webhook-secret","base_url":"https://composio.example.test"}`
	after := f.request("PUT", url, input, "config", token, 0, 200, nil)
	if strings.Contains(after.Body.String(), "test-composio-secret") || strings.Contains(after.Body.String(), "test-webhook-secret") || !strings.Contains(after.Body.String(), `"configured":true`) {
		t.Fatal(after.Body.String())
	}
	usage := f.request("GET", url+"/usage", "", "", token, 0, 200, nil)
	if !strings.Contains(usage.Body.String(), "1.23") {
		t.Fatal(usage.Body.String())
	}
	// New service reads the same persisted project on its first request.
	s := f.NewComposioService()
	project, err := s.Project(t.Context())
	if err != nil || !project.Configured || !project.WebhookSecretConfigured || project.BaseURL != "https://composio.example.test" {
		t.Fatal(project, err)
	}
}

func TestAgentAccountDeviceFlowHTTP(t *testing.T) {
	f, guest, token := agentFixture(t)
	const url = "/v1/agent-accounts/codex"
	var poll atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			fmt.Fprint(w, `{"device_auth_id":"private-device","user_code":"PK-H2"}`)
		case "/api/accounts/deviceauth/token":
			if poll.Add(1) == 1 {
				w.WriteHeader(403)
				return
			}
			fmt.Fprint(w, `{"authorization_code":"approved","code_verifier":"verifier"}`)
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"private-access","refresh_token":"private-refresh","expires_in":3600}`)
		default:
			t.Error("unexpected remote path", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer remote.Close()
	config := f.agentVault.OAuth.Clients[agentauth.Codex]
	config.DeviceBase, config.Token = remote.URL, remote.URL+"/oauth/token"
	f.agentVault.OAuth.Clients[agentauth.Codex] = config
	f.request("POST", url+"/start", `{"method":"device_code"}`, "", token, 0, 400, nil)
	var start agentauth.Start
	f.request("POST", url+"/start", `{"method":"device_code"}`, "start", token, 0, 200, &start)
	if start.UserCode != "PK-H2" || start.FlowID == "" {
		t.Fatal("missing device challenge")
	}
	var encrypted []byte
	if err := f.DB.ReadDB().QueryRow("SELECT secret FROM agent_account_flows WHERE id=?", start.FlowID).Scan(&encrypted); err != nil || bytes.Contains(encrypted, []byte("private-device")) {
		t.Fatal("flow storage", err)
	}
	body := fmt.Sprintf(`{"flow_id":%q}`, start.FlowID)
	f.request("POST", url+"/poll", body, "poll", token, 0, 202, nil)
	f.request("POST", url+"/poll", body, "poll", token, 0, 202, nil)
	if poll.Load() != 1 {
		t.Fatal("poll interval ignored")
	}
	if _, err := f.DB.DB().Exec("UPDATE agent_account_flows SET next_poll=0 WHERE id=?", start.FlowID); err != nil {
		t.Fatal(err)
	}
	var account agentauth.Summary
	f.request("POST", url+"/poll", body, "poll", token, 0, 200, &account)
	if !account.Connected || account.Method != "device_code" || guest.writes != 1 {
		t.Fatal(account)
	}
	f.request("POST", url+"/poll", body, "poll", token, 0, 200, nil)
	f.request("POST", url+"/poll", body, "new-attempt", token, 0, 404, nil)
	if poll.Load() != 2 || guest.writes != 1 {
		t.Fatal("device flow redeemed twice")
	}
	if _, err := f.DB.DB().Exec("UPDATE machine_ownership SET visibility='shared' WHERE machine_id='m_storage'"); err != nil {
		t.Fatal(err)
	}
	f.request("GET", "/v1/machines/m_storage/agent-auth", "", "", token, 0, 404, nil)
	f.request("POST", url+"/sync", `{"machine_id":"m_storage"}`, "foreign", token, 0, 404, nil)
}

func TestAgentMultiAccountAndMachineReplacement(t *testing.T) {
	f, g, token := agentFixture(t)
	const base = "/v1/agent-accounts/codex"
	const machine = "/v1/machines/m_storage/agent-auth"
	authFile := filepath.Join(g.home, ".codex/auth.json")

	// 1. Add first Codex account (becomes default, auto-syncs to m_storage).
	var sum agentauth.Summary
	f.request("POST", base+"/complete",
		`{"method":"import","label":"Personal","credentials_json":{"tokens":{"id_token":"id-a","access_token":"codex-token-A","refresh_token":"ref-a","account_id":"acct-a","email":"a@example.test"}}}`,
		"add-a", token, 0, 200, &sum)
	if sum.AccountCount != 1 || len(sum.Accounts) != 1 || sum.DefaultAccountID == "" {
		t.Fatalf("expected 1 account with default: %+v", sum)
	}
	acctA := sum.Accounts[0].AccountID
	if sum.Accounts[0].Label != "Personal" || !sum.Accounts[0].IsDefault {
		t.Fatalf("unexpected account A: %+v", sum.Accounts[0])
	}
	data, err := os.ReadFile(authFile)
	if err != nil || !bytes.Contains(data, []byte("codex-token-A")) {
		t.Fatalf("expected token A in guest, got %q (%v)", string(data), err)
	}

	// 2. Add second Codex account without replacing default.
	f.request("POST", base+"/complete",
		`{"method":"import","label":"Work","credentials_json":{"tokens":{"id_token":"id-b","access_token":"codex-token-B","refresh_token":"ref-b","account_id":"acct-b","email":"b@example.test"}}}`,
		"add-b", token, 0, 200, &sum)
	if sum.AccountCount != 2 || len(sum.Accounts) != 2 || sum.DefaultAccountID != acctA {
		t.Fatalf("expected 2 accounts keeping A default: %+v", sum)
	}
	var acctB string
	for _, item := range sum.Accounts {
		if item.AccountID != acctA {
			acctB = item.AccountID
		}
	}
	if acctB == "" {
		t.Fatal("missing account B")
	}
	// Guest should still have default account A.
	data, err = os.ReadFile(authFile)
	if err != nil || !bytes.Contains(data, []byte("codex-token-A")) {
		t.Fatalf("adding B should not overwrite default A on machine: %q (%v)", string(data), err)
	}

	// 3. Machine-side swap: pin m_storage to account B -> immediately replaces credential on guest.
	var mResp struct {
		Items []agentMachineStatus `json:"items"`
	}
	f.request("PUT", machine+"/codex", fmt.Sprintf(`{"mode":"account","account_id":%q}`, acctB), "pin-b", token, 0, 200, &mResp)
	data, err = os.ReadFile(authFile)
	if err != nil || !bytes.Contains(data, []byte("codex-token-B")) {
		t.Fatalf("expected token B after machine swap, got %q (%v)", string(data), err)
	}
	var codexStatus agentMachineStatus
	for _, item := range mResp.Items {
		if item.Provider == agentauth.Codex {
			codexStatus = item
		}
	}
	if codexStatus.AssignmentMode != "account" || codexStatus.AssignedAccountID != acctB || !codexStatus.Synced || len(codexStatus.AvailableAccounts) != 2 {
		t.Fatalf("unexpected machine status after pin B: %+v", codexStatus)
	}

	// 4. Account-side push: push account A to m_storage -> binds and replaces credential back to A.
	f.request("POST", base+"/"+acctA+"/sync", `{"machine_ids":["m_storage"]}`, "push-a", token, 0, 200, nil)
	data, err = os.ReadFile(authFile)
	if err != nil || !bytes.Contains(data, []byte("codex-token-A")) {
		t.Fatalf("expected token A after account push, got %q (%v)", string(data), err)
	}

	// 5. Replace account A credential in-place -> keeps acctA ID and updates guest.
	f.request("POST", base+"/complete",
		fmt.Sprintf(`{"method":"import","account_id":%q,"credentials_json":{"tokens":{"id_token":"id-a2","access_token":"codex-token-A2","refresh_token":"ref-a2","account_id":"acct-a"}}}`, acctA),
		"rotate-a", token, 0, 200, &sum)
	if sum.AccountCount != 2 {
		t.Fatalf("in-place replace should keep 2 accounts, got %d", sum.AccountCount)
	}
	data, err = os.ReadFile(authFile)
	if err != nil || !bytes.Contains(data, []byte("codex-token-A2")) {
		t.Fatalf("expected rotated token A2 on guest, got %q (%v)", string(data), err)
	}

	// 6. Reset machine to inherit default, then switch default to B -> machine rotates to B.
	f.request("PUT", machine+"/codex", `{"mode":"default"}`, "reset-default", token, 0, 200, nil)
	f.request("PATCH", base+"/"+acctB, `{"label":"Work Pro","is_default":true}`, "set-default-b", token, 0, 200, &sum)
	if sum.DefaultAccountID != acctB {
		t.Fatalf("expected default to switch to B: %+v", sum)
	}
	data, err = os.ReadFile(authFile)
	if err != nil || !bytes.Contains(data, []byte("codex-token-B")) {
		t.Fatalf("expected guest to rotate to new default B, got %q (%v)", string(data), err)
	}

	// 7. Disable Codex on machine -> cleans credential even while auto_sync=true.
	f.request("PUT", machine+"/codex", `{"mode":"disabled"}`, "disable-m", token, 0, 200, nil)
	if _, err := os.Stat(authFile); !os.IsNotExist(err) {
		t.Fatalf("expected credential wiped when disabled on machine, stat err=%v", err)
	}

	// 8. Delete single account B -> promotes A back to default, keeping A intact.
	var delResp struct {
		AccountID string            `json:"account_id"`
		Summary   agentauth.Summary `json:"summary"`
	}
	f.request("DELETE", base+"/"+acctB, `{}`, "delete-b", token, 0, 200, &delResp)
	if delResp.AccountID != acctB || delResp.Summary.AccountCount != 1 || delResp.Summary.DefaultAccountID != acctA {
		t.Fatalf("unexpected single-account delete receipt: %+v", delResp)
	}
}
