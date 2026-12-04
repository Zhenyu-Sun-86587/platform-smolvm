package platformapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/snapshots"
)

// This adapter makes admissions possible without dispatching Worker work.
type selfDeleteAdmissionRuntime struct {
	rt.Adapter
	rt.NativeLauncher
	workerclient.LifecycleControl
}

func (*selfDeleteAdmissionRuntime) NativeStopContract() bool { return true }
func (*selfDeleteAdmissionRuntime) Admit(string) error       { return nil }

type blockedGuestReceipt struct {
	*httptest.ResponseRecorder
	started chan struct{}
	release chan error
}

func (w *blockedGuestReceipt) FlushError() error {
	close(w.started)
	return <-w.release
}

func TestGuestSelfDeleteAdmissionAndReceipt(t *testing.T) {
	ctx := t.Context()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "platform.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	route := rt.BundleRoute{InstanceID: "serve", BundleID: "bundle"}
	if err := db.RegisterRuntime(ctx, route, "/run/self-delete-test", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "t_system", Name: "system", Version: 1, ImageDigest: "image"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, `
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES ('m_source','m_source','t_system',1,1,'running','{"boot_mode":"system"}','{}',0),
			('m_other','m_other','t_system',1,1,'running','{"boot_mode":"system"}','{}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,
			runtime_bundle_id,runtime_instance_object_id,incarnation_id,execution_epoch,power_state,capability_profile_id,health_json,observed_at)
		VALUES ('source-binding','m_source',1,'m_source','current','source-ns','digest','serve','bundle','object','source-1',1,'running',
			'profile','{"native_stop_barrier":true}',unixepoch()*1000);
		UPDATE machines SET current_binding_id='source-binding' WHERE id='m_source'`); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	resolver := rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{route: &selfDeleteAdmissionRuntime{}})
	server := New(lifecycle.New(db, resolver, cfg), &snapshots.Catalog{DB: db}, nil)
	owner, err := server.Auth.Bootstrap(ctx, "owner", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	fixtureOwnsMachines(t, db, "m_source", "m_other")
	expiry := time.Now().Add(time.Hour)
	grant, err := server.Auth.CreateGuestGrant(ctx, owner, auth.GuestGrantSpec{
		SourceMachineID: "m_source", Automatic: true, Action: auth.GuestDelete, Scope: auth.GuestScopeSelf, MaximumUses: 2, ExpiresAt: expiry,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.Auth.CreateGuestGrant(ctx, owner, auth.GuestGrantSpec{
		SourceMachineID: "m_source", Automatic: true, Action: auth.GuestDelete, Scope: auth.GuestScopeTarget,
		TargetMachineID: "m_other", MaximumUses: 1, ExpiresAt: expiry,
	}); err != nil {
		t.Fatal(err)
	}
	control, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mintGuest := func(binding registry.Binding, target string) string {
		t.Helper()
		credential, err := server.Auth.IssueAutomaticGuestCredential(ctx, guestContext(binding), auth.GuestCredentialRequest{
			Action: auth.GuestDelete, Target: target,
		})
		if err != nil {
			t.Fatal(err)
		}
		return credential.Token
	}
	mintOperator := func(target string) string {
		t.Helper()
		tx, err := db.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		_, token, err := server.Auth.IssueTokenTx(ctx, tx, owner, "test", auth.Scope{Access: auth.AccessRead, MachineID: target}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return token
	}
	source, err := db.GetBinding(ctx, "source-binding")
	if err != nil {
		t.Fatal(err)
	}
	attested := func(binding registry.Binding, proof error) http.Handler {
		return server.guestRelayHandler(guestContext(binding), server.verifiedGuestRelay(binding, func(context.Context) error { return proof }))
	}
	call := func(handler http.Handler, method, path, body, token, key, target string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("If-Control-Epoch", control.ControlEpoch)
		r.Header.Set("Idempotency-Key", key)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		if target != "" {
			r.Header.Set("X-Guest-Target-Machine", target)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s returned %d, expected %d: %s", method, path, w.Code, status, w.Body)
		}
		return w
	}
	requireOperation := func(w *httptest.ResponseRecorder) registry.Operation {
		t.Helper()
		var op registry.Operation
		if err := json.Unmarshal(w.Body.Bytes(), &op); err != nil || op.ID == "" || op.Kind != "delete" ||
			op.MachineID != "m_source" || op.BindingID != source.ID || w.Header().Get("Location") != "/v1/operations/"+op.ID {
			t.Fatalf("invalid self-delete receipt %+v (%v)", op, err)
		}
		return op
	}

	const key = "caller-original-intent"
	const confirmed = `{"confirm":"m_source"}`
	const path = registry.GuestSelfDeletePath
	relay := attested(source, nil)
	token := mintGuest(source, "m_source")
	foreign := mintGuest(source, "m_other")
	operator := mintOperator("m_source")
	otherOperator := mintOperator("m_other")
	call(attested(source, auth.ErrUnauthenticated), "POST", path, confirmed, token, key, "", 401)
	call(server.mux, "POST", path, confirmed, operator, key, "", 404)
	call(relay, "POST", path, confirmed, "", key, "", 401)
	call(relay, "POST", path, confirmed, foreign, key, "", 403)
	call(relay, "POST", path, `{"confirm":"m_other"}`, token, key, "", 400)
	call(relay, "POST", path, `{"confirm":"m_source","machine_id":"m_other"}`, token, key, "", 400)
	call(relay, "POST", path+"?machine_id=m_other", confirmed, token, key, "", 400)
	call(relay, "POST", path, confirmed, token, key, "m_other", 400)
	call(relay, "POST", path, confirmed, token, "", "", 400)
	call(relay, "DELETE", "/v1/machines/m_source", confirmed, token, key, "", 403)

	writer := &blockedGuestReceipt{httptest.NewRecorder(), make(chan struct{}), make(chan error, 1)}
	defer close(writer.release)
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(confirmed))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("If-Control-Epoch", control.ControlEpoch)
	request.Header.Set("Idempotency-Key", key)
	done := make(chan struct{})
	go func() {
		defer close(done)
		relay.ServeHTTP(writer, request)
	}()
	select {
	case <-writer.started:
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not reach receipt flush")
	}
	accepted := requireOperation(writer.ResponseRecorder)
	pending := func() registry.Operation {
		op, err := db.GetOperation(ctx, accepted.ID)
		if err != nil || op.Stage != registry.GuestSelfDeleteReceiptPending || op.State != registry.Queued {
			t.Fatalf("receipt advanced while it was unconfirmed: %+v (%v)", op, err)
		}
		return op
	}
	waiting := pending()
	if _, err := db.Transition(ctx, waiting.ID, registry.TransitionRequest{
		State: registry.Dispatching, Stage: "should-not-dispatch", Dispatch: json.RawMessage(`{}`),
	}); !errors.Is(err, registry.ErrOperationState) {
		t.Fatalf("dispatch latch returned %v", err)
	}
	writer.release <- io.ErrUnexpectedEOF
	<-done
	pending()
	const recovering = "/v1/machines/m_source/guest-self-delete-operation"
	gotPending := requireOperation(call(server.mux, "GET", recovering, "", operator, key, "", 200))
	if gotPending.ID != accepted.ID || gotPending.Stage != registry.GuestSelfDeleteReceiptPending {
		t.Fatal(gotPending, accepted)
	}
	replay := requireOperation(call(relay, "POST", path, confirmed, token, key, "", 202))
	if released, err := db.GetOperation(ctx, replay.ID); err != nil || released.Stage != "accepted" {
		t.Fatal(released, err)
	}
	if accepted.ID != replay.ID || accepted.ControlEpoch != control.ControlEpoch {
		t.Fatal(accepted, replay)
	}
	var used int
	if err := db.ReadDB().QueryRowContext(ctx, "SELECT used_count FROM guest_grants WHERE id=?", grant).Scan(&used); err != nil || used != 1 {
		t.Fatalf("original operation did not use precisely one grant unit: %d, %v", used, err)
	}
	const lookup = "/v1/machines/m_source/guest-self-delete-operation"
	call(server.mux, "GET", lookup, "", token, key, "", 401)
	call(server.mux, "GET", lookup, "", otherOperator, key, "", 403)
	call(server.mux, "GET", lookup, "", operator, "unknown", "", 404)
	got := requireOperation(call(server.mux, "GET", lookup, "", operator, key, "", 200))
	if got.ID != accepted.ID {
		t.Fatal(accepted, got)
	}

	if _, err := db.DB().ExecContext(ctx, `UPDATE runtime_bindings
		SET execution_epoch=2,incarnation_id='source-2' WHERE id='source-binding'`); err != nil {
		t.Fatal(err)
	}
	newSource, err := db.GetBinding(ctx, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	call(relay, "POST", path, confirmed, token, key, "", 401)
	call(attested(newSource, nil), "POST", path, confirmed, token, key, "", 401)
	call(attested(newSource, nil), "POST", path, confirmed, mintGuest(newSource, "m_source"), key, "", 409)
	got = requireOperation(call(server.mux, "GET", lookup, "", operator, key, "", 200))
	if got.ID != accepted.ID {
		t.Fatal(accepted, got)
	}
}
