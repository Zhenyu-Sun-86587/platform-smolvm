package platformapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

type machineTokenTestRuntime struct {
	rt.Adapter
	files map[string]string
}

func (r *machineTokenTestRuntime) Observe(_ context.Context, name string) (rt.Observation, error) {
	return rt.Observation{State: rt.StateRunning, Labels: map[string]string{"platform.binding": "b_" + name},
		Identity: &rt.Identity{PID: json.RawMessage("23"), StartTime: json.RawMessage("42")}}, nil
}

func (r *machineTokenTestRuntime) Ready(context.Context) error { return nil }
func (r *machineTokenTestRuntime) Health(context.Context) (rt.Health, error) {
	return rt.Health{}, nil
}

func (r *machineTokenTestRuntime) StartExec(_ context.Context, name string, request rt.ExecSessionRequest) (rt.ExecSession, error) {
	output := []byte(name + ":" + strings.Join(request.Command, " "))
	exitCode := 0
	return rt.ExecSession{ID: request.ID, State: "exited", Done: true, ExitCode: &exitCode, End: uint64(len(output)),
		Next: uint64(len(output)), Output: []rt.OutputChunk{{Stream: "stdout", Data: output}}}, nil
}

func (r *machineTokenTestRuntime) UploadFileWithOptions(_ context.Context, name, path string, source io.Reader, _ rt.FileOptions) error {
	raw, err := io.ReadAll(source)
	if err == nil {
		r.files[name+path] = string(raw)
	}
	return err
}

func (r *machineTokenTestRuntime) DownloadFile(_ context.Context, name, path string, dest io.Writer) error {
	_, err := io.WriteString(dest, r.files[name+path])
	return err
}

func TestMachineTokenOnlyAllowsSelectedMachinesAndActions(t *testing.T) {
	s, db, owner, ownerToken := newTestAPIServer(t)
	ctx := t.Context()
	cfg := s.Config
	cfg.StateDir = t.TempDir()
	r := &machineTokenTestRuntime{files: make(map[string]string)}
	extra := s.Engine.Extra
	s.Engine = lifecycle.New(db, rt.NewResolver(r, nil), cfg)
	s.Engine.Extra = extra
	ctl, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "template", Name: "test", Version: 1, ImageDigest: "fixture", Spec: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	org, err := db.CurrentOrganization(ctx, owner.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first", "second", "third"} {
		if _, err := db.DB().ExecContext(ctx, `
			INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
			VALUES('m_'||?,?,'template',1,1,'running','{}','{}',0);
			INSERT INTO machine_ownership(machine_id,organization_id,owner_principal_id,visibility)
			VALUES('m_'||?, ?, ?, 'private');
			INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,power_state)
			VALUES('b_'||?,'m_'||?,1,?,'current',?,'test','running');
			UPDATE machines SET current_binding_id='b_'||? WHERE id='m_'||?`,
			name, name, name, org.ID, owner.ID, name, name, name, name, name, name); err != nil {
			t.Fatal(err)
		}
	}
	serial := 0
	call := func(token, method, path, body string, status int) []byte {
		t.Helper()
		serial++
		req := httptest.NewRequestWithContext(ctx, method, s.Config.API.PublicOrigin+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("If-Control-Epoch", ctl.ControlEpoch)
		req.Header.Set("If-Match", `"1"`)
		key, err := registry.NewID("key_")
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s: status %d, want %d (response %d)", method, path, w.Code, status, serial)
		}
		return w.Body.Bytes()
	}
	issue := func(actions string) (receipt struct {
		auth.Token
		Secret string `json:"token"`
	}) {
		t.Helper()
		raw := call(ownerToken, "POST", "/v1/tokens", `{"label":"short","scope":{"access":"machine",
			"machine_ids":["m_first","m_second"],"actions":`+actions+`}}`, 200)
		if err := json.Unmarshal(raw, &receipt); err != nil || receipt.Secret == "" ||
			receipt.ExpiresAt == nil || time.Until(*receipt.ExpiresAt) > time.Hour || time.Until(*receipt.ExpiresAt) < 59*time.Minute {
			t.Fatalf("invalid token receipt: %v", err)
		}
		return receipt
	}
	token := issue(`["exec","files"]`)
	filesOnly := issue(`["files"]`)
	execOnly := issue(`["exec"]`)
	for _, name := range []string{"first", "second"} {
		base := "/v1/machines/m_" + name
		call(token.Secret, "PUT", base+"/files?path=/selected", "contents "+name, 200)
		if got := string(call(token.Secret, "GET", base+"/files?path=/selected", "", 200)); got != "contents "+name {
			t.Fatalf("download = %q", got)
		}
		var command execResponse
		if err := json.Unmarshal(call(token.Secret, "POST", base+"/execs", `{"argv":["echo","hello"]}`, 200), &command); err != nil ||
			command.Machine != "m_"+name || len(command.Output) != 1 || string(command.Output[0].Data) != name+":echo hello" {
			t.Fatalf("exec on %s = %+v (%v)", name, command, err)
		}
		call(filesOnly.Secret, "GET", "/v1/execs/"+command.ID+"/output", "", 403)
	}
	call(token.Secret, "POST", "/v1/machines/m_third/execs", "", 403)
	call(token.Secret, "GET", "/v1/machines/m_third/files?path=/selected", "", 403)
	call(token.Secret, "POST", "/v1/machines", "", 403)
	call(token.Secret, "DELETE", "/v1/machines/m_first", "", 403)
	call(token.Secret, "PUT", "/v1/machines/m_first/networks", "", 403)
	call(token.Secret, "POST", "/v1/tokens", "", 403)
	call(execOnly.Secret, "GET", "/v1/machines/m_first", "", 200)
	call(execOnly.Secret, "GET", "/v1/machines/m_third", "", 403)
	call(execOnly.Secret, "GET", "/v1/machines/m_first/files?path=/selected", "", 403)
	call(execOnly.Secret, "GET", "/v1/machines/m_first/files/v2/stat?path=/selected", "", 403)
	call(execOnly.Secret, "GET", "/v1/machines/m_first/desktop-sessions", "", 403)
	call(execOnly.Secret, "GET", "/v1/system/settings", "", 403)
	call(execOnly.Secret, "GET", "/v1/events", "", 403)
	var control map[string]json.RawMessage
	if err := json.Unmarshal(call(execOnly.Secret, "GET", "/v1/control", "", 200), &control); err != nil ||
		len(control) != 2 || control["control_epoch"] == nil || control["principal"] == nil {
		t.Fatalf("unexpected machine token control response: %v", err)
	}
	call(ownerToken, "PATCH", "/v1/machines/m_first", `{"name":"renamed","expected_generation":1}`, 202)
	runCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		s.Engine.Run(runCtx)
	}()
	defer func() { stop(); <-workerDone }()
	if err := db.Until(runCtx, "m_first", func() (bool, error) {
		m, err := db.GetMachine(runCtx, "m_first")
		return m.Name == "renamed", err
	}); err != nil {
		t.Fatal(err)
	}
	raw := call(token.Secret, "GET", "/v1/machines?view=identity&ref=renamed", "", 200)
	if !strings.Contains(string(raw), `"machine_id":"m_first"`) {
		t.Fatalf("renamed machine no longer resolves to the allowed ID: %s", raw)
	}
	call(token.Secret, "GET", "/v1/machines/m_first/files?path=/selected", "", 200)
	call(ownerToken, "DELETE", "/v1/tokens/"+token.ID, "", 200)
	call(token.Secret, "GET", "/v1/machines/m_first", "", 401)
	if _, err := db.DB().ExecContext(ctx, "UPDATE credentials SET expires_at=? WHERE id=?", time.Now().Add(-time.Second).UnixMilli(), filesOnly.ID); err != nil {
		t.Fatal(err)
	}
	call(filesOnly.Secret, "GET", "/v1/machines/m_second/files?path=/selected", "", 401)

	type issuedToken struct {
		auth.Token
		Secret string `json:"token"`
	}
	parentExpiry := time.Now().Add(20 * time.Minute).UTC().Truncate(time.Second)
	parentRequest := `{"label":"scripting key","scope":{"access":"manage"},"expires_at":"` + parentExpiry.Format(time.RFC3339) + `"}`
	var parent, child issuedToken
	if err := json.Unmarshal(call(ownerToken, "POST", "/v1/tokens", parentRequest, 200), &parent); err != nil {
		t.Fatal(err)
	}
	childRequest := `{"label":"script machine key","scope":{"access":"machine","machine_ids":["m_first"],"actions":["files"]}}`
	if err := json.Unmarshal(call(parent.Secret, "POST", "/v1/tokens", childRequest, 200), &child); err != nil {
		t.Fatal(err)
	}
	if child.ExpiresAt == nil || !child.ExpiresAt.Equal(parentExpiry) {
		t.Fatal("child can outlive issuing API token")
	}
	childPrincipal, err := s.Auth.Authenticate(ctx, child.Secret)
	if err != nil {
		t.Fatal(err)
	}
	call(child.Secret, "GET", "/v1/machines/m_first/files?path=/selected", "", 200)
	call(ownerToken, "DELETE", "/v1/tokens/"+parent.ID, "", 200)
	call(child.Secret, "GET", "/v1/machines/m_first/files?path=/selected", "", 401)
	if err := s.CheckAccessPrincipal(ctx, childPrincipal, "m_first"); err != auth.ErrUnauthenticated {
		t.Fatalf("revoked issuer did not end an admitted child credential: %v", err)
	}
}
