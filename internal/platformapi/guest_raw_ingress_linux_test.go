package platformapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
)

func TestGuestRawIngressRequiresExplicitSelfGrant(t *testing.T) {
	ctx := t.Context()
	s, db, owner, _ := newTestAPIServer(t)
	s.Config.Gateway.RawPublicHost = "127.0.0.1"
	s.Config.Gateway.RawPortRange = []int{45680, 45721}
	if err := db.RegisterRuntime(ctx, rt.BundleRoute{InstanceID: "serve", BundleID: "bundle"}, "/run/test-worker", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "t", Name: "fixture", Version: 1, ImageDigest: "sha256:x"}); err != nil {
		t.Fatal(err)
	}
	handler := func(id string) http.Handler {
		t.Helper()
		_, err := db.DB().ExecContext(ctx, `INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
			VALUES(?,?,'t',1,1,'running','{}','{}',0);
			INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,runtime_bundle_id,runtime_instance_object_id,incarnation_id,execution_epoch,power_state)
			VALUES(?,?,1,?,'current',?,'digest','serve','bundle',?,?,1,'running');
			UPDATE machines SET current_binding_id=? WHERE id=?`,
			id, id, id+"-binding", id, id, id, id+"-object", id+"-inc", id+"-binding", id)
		if err != nil {
			t.Fatal(err)
		}
		m, err := db.GetMachine(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		b := *m.CurrentBinding
		return s.guestRelayHandler(guestContext(b), s.verifiedGuestRelay(b, func(context.Context) error { return nil }))
	}
	source, other := handler("m_source"), handler("m_other")
	ctl, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	call := func(h http.Handler, method, path, body, token string, status int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, "http://guest-relay"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("If-Control-Epoch", ctl.ControlEpoch)
		r.Header.Set("Idempotency-Key", "publish-1")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: %d want %d, %s", method, path, w.Code, status, w.Body)
		}
		return w.Body.Bytes()
	}
	const path = "/v1/guest/ingress/raw/18081"
	const body = `{"protocols":["tcp","udp"]}`
	const credential = `{"action":"machine.ingress.publish"}`
	call(source, "POST", "/v1/guest/credential", credential, "", http.StatusForbidden)
	call(source, "PUT", path, body, "", http.StatusUnauthorized)
	grant, err := s.Auth.CreateGuestGrant(ctx, owner, auth.GuestGrantSpec{SourceMachineID: "m_source", Action: auth.GuestPublishIngress,
		Automatic: true, Scope: auth.GuestScopeSelf, MaximumUses: 1, ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	call(source, "POST", "/v1/guest/credential", `{"action":"machine.ingress.publish","target_machine_id":"m_other"}`, "", http.StatusForbidden)
	var mint auth.GuestCredential
	if err := json.Unmarshal(call(source, "POST", "/v1/guest/credential", credential, "", http.StatusOK), &mint); err != nil {
		t.Fatal(err)
	}
	call(other, "PUT", path, body, mint.Token, http.StatusUnauthorized)
	call(source, "PUT", path, `{"machine_id":"m_other","protocols":["tcp"]}`, mint.Token, http.StatusBadRequest)
	first := call(source, "PUT", path, body, mint.Token, http.StatusOK)
	second := call(source, "PUT", path, body, mint.Token, http.StatusOK)
	if string(first) != string(second) || !strings.Contains(string(first), `"public_endpoint":"127.0.0.1:`) {
		t.Fatalf("unexpected publish/replay %s / %s", first, second)
	}
	var mid string
	var protocols int
	if err := db.ReadDB().QueryRowContext(ctx, "SELECT machine_id,protocols FROM machine_raw_ports").Scan(&mid, &protocols); err != nil ||
		mid != "m_source" || protocols != rawTCP|rawUDP {
		t.Fatalf("publication machine=%q protocols=%d: %v", mid, protocols, err)
	}
	if err := s.Auth.RevokeGuestGrant(ctx, owner, grant, 1); err != nil {
		t.Fatal(err)
	}
	call(source, "PUT", path, body, mint.Token, http.StatusUnauthorized)
}
