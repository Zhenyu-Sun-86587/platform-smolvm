package platformapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
	"sandbox-platform/migrations"
)

type guestBridgeTestRuntime struct {
	rt.Adapter
	stale atomic.Bool
}

func (rtx *guestBridgeTestRuntime) NativeInventory(_ context.Context, ref rt.ExecutionRef) (rt.NativeInventory, error) {
	var view rt.NativeInventory
	view.Execution.ExecutionRef = ref
	view.Execution.Phase = "registered"
	view.Inventory.SourceDisposition = "RUNNING"
	if rtx.stale.Load() {
		view.Execution.ExecutionEpoch++
	}
	return view, nil
}

func TestGuestLocalBridgeScopedReceipt(t *testing.T) {
	ctx := t.Context()
	cfg := config.Defaults()
	cfg.StateDir = t.TempDir()
	db, err := registry.Open(ctx, filepath.Join(cfg.StateDir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var registered bool
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='guest_local_bridge_receipts')`).Scan(&registered); err != nil {
		t.Fatal(err)
	}
	if !registered {
		ddl, err := migrations.Files.ReadFile("local_bridge_guest_pending.sql")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB().ExecContext(ctx, string(ddl)); err != nil {
			t.Fatal(err)
		}
	}
	route := rt.BundleRoute{InstanceID: "serve", BundleID: "bundle"}
	if err := db.RegisterRuntime(ctx, route, "/tmp/guest-bridge-test", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTemplate(ctx, registry.Template{ID: "t_bridge", Name: "bridge", Version: 1, ImageDigest: "image"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, `
		INSERT INTO machines(id,name,template_id,revision,binding_generation,desired_power,spec_json,idle_policy_json,keep_running)
		VALUES('m_bridge','bridge','t_bridge',1,1,'running','{}','{}',0);
		INSERT INTO runtime_bindings(id,machine_id,generation,runtime_name,status,task_namespace,spec_hash,runtime_instance_id,
			runtime_bundle_id,runtime_instance_object_id,incarnation_id,execution_epoch,power_state)
		VALUES('bridge-bind','m_bridge',1,'bridge','current','bridge-task','digest','serve','bundle','bridge-vm','bridge-1',1,'running');
		UPDATE machines SET current_binding_id='bridge-bind' WHERE id='m_bridge';`); err != nil {
		t.Fatal(err)
	}
	binding, err := db.GetBinding(ctx, "bridge-bind")
	if err != nil {
		t.Fatal(err)
	}
	peer := guestContext(binding)
	rtx := &guestBridgeTestRuntime{}
	newServer := func() *Server {
		return New(lifecycle.New(db, rt.NewResolver(nil, map[rt.BundleRoute]rt.Adapter{route: rtx}), cfg), &snapshots.Catalog{DB: db}, nil)
	}
	s := newServer()
	owner, err := s.Auth.Bootstrap(ctx, "owner", "synthetic-bridge-password")
	if err != nil {
		t.Fatal(err)
	}
	session, err := s.Auth.Session(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	browser, err := s.Auth.AuthenticateSession(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	alpha := registerBridgeDevice(t, s, browser, "alpha", 31)
	beta := registerBridgeDevice(t, s, browser, "beta", 32)
	grant, err := s.Auth.CreateGuestGrant(ctx, owner, auth.GuestGrantSpec{SourceMachineID: peer.MachineID,
		Action: auth.GuestLocalBridge, Scope: auth.GuestScopeSelf, Automatic: true, MaximumUses: 3,
		ExpiresAt: time.Now().Add(time.Hour), Limits: auth.GuestLimits{BridgeResultBytes: 4}})
	if err != nil {
		t.Fatal(err)
	}
	makeRelay := func(server *Server, proofErr error) http.Handler {
		mux := http.NewServeMux()
		verify := server.verifiedGuestRelay(binding, func(context.Context) error { return proofErr })
		resolve := func(r *http.Request, _ auth.AttestedGuestContext) (bridgeSource, func(context.Context) error, error) {
			switch r.Header.Get(guestBridgeProofHeader) {
			case "":
				return bridgeSource{}, nil, nil
			case "ssh.synthetic-source-A", "synthetic-separate-session":
				return bridgeSource{DeviceID: alpha.Device.ID, CredentialID: alpha.Device.CredentialID}, nil, nil
			default:
				return bridgeSource{}, nil, auth.ErrForbidden
			}
		}
		server.guestDelegationRoutes(mux, peer, verify)
		server.guestLocalBridgeRoutes(mux, peer, verify, resolve)
		return mux
	}
	request := func(handler http.Handler, method, path, body, token, proof string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, method, cfg.API.PublicOrigin+path, strings.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		if proof != "" {
			r.Header.Set(guestBridgeProofHeader, proof)
		}
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, r)
		return out
	}
	expect := func(out *httptest.ResponseRecorder, status int, matching string) {
		t.Helper()
		if out.Code != status || !strings.Contains(out.Body.String(), matching) {
			t.Fatalf("got %d %s, want %d and %q", out.Code, out.Body, status, matching)
		}
	}
	relay := makeRelay(s, nil)
	mint := func() string {
		t.Helper()
		out := request(relay, "POST", "/v1/guest/credential", `{"action":"local_bridge.read","grant_id":"`+grant+`"}`, "", "")
		expect(out, 200, grant)
		var credential auth.GuestCredential
		if err := json.Unmarshal(out.Body.Bytes(), &credential); err != nil || credential.Token == "" {
			t.Fatalf("Guest credential was not issued: %v", err)
		}
		return credential.Token
	}
	credential := mint()
	const proof = "ssh.synthetic-source-A"
	setPresence := func(device auth.DeviceExchange, seen time.Time) {
		s.bridge.mu.Lock()
		defer s.bridge.mu.Unlock()
		s.bridge.presence[bridgeDeviceKey{owner.ID, device.Device.ID}] = &bridgePresence{
			credential: device.Device.CredentialID, capabilities: []string{"files", "clipboard_png"}, seen: seen,
		}
	}
	setPresence(alpha, time.Now().Add(-time.Second))
	setPresence(beta, time.Now())
	requests := guestBridgePath + "/requests"
	devices := guestBridgePath + "/devices"
	expect(request(relay, "GET", devices, "", credential, ""), 200, `"default_device_id":"`+beta.Device.ID+`"`)
	expect(request(relay, "GET", devices, "", credential, proof), 200, `"source_device_id":"`+alpha.Device.ID+`"`)
	expect(request(relay, "GET", devices, "", credential, beta.Device.ID), 403, "PERMISSION_DENIED")
	expect(request(makeRelay(s, auth.ErrUnauthenticated), "GET", devices, "", credential, proof), 401, "UNAUTHENTICATED")
	expect(request(s, "GET", devices, "", alpha.Credential, ""), 404, "404 page not found")
	input := bridgeInput{RequestID: "br_" + strings.Repeat("e", 32), Type: "file_read", Share: "approved", ExpiresAt: time.Now().UTC().Add(time.Minute)}
	encode := func(value bridgeInput) string {
		return string(lifecycle.JSON(value))
	}
	post := func(value bridgeInput) *httptest.ResponseRecorder {
		return request(relay, "POST", requests, encode(value), credential, proof)
	}
	expect(request(relay, "POST", requests, strings.TrimSuffix(encode(input), "}")+`,"source_device_id":"forged"}`, credential, proof),
		400, "INVALID_ARGUMENT")
	offline := input
	offline.Device = beta.Device.ID
	setPresence(beta, time.Now().Add(-2*bridgePresenceTime))
	expect(post(offline), 409, "BRIDGE_DEVICE_OFFLINE")
	setPresence(beta, time.Now())
	expect(post(input), 202, `"device_id":"`+alpha.Device.ID+`"`)
	expect(post(input), 202, grant)
	changed := input
	changed.Share = "changed"
	expect(post(changed), 409, "IDEMPOTENCY_CONFLICT")
	receive := func(device auth.DeviceExchange) bridgeDelivery {
		t.Helper()
		out := request(s, "POST", localBridgePath+"/connect", `{"capabilities":["files","clipboard_png"]}`, device.Credential, "")
		expect(out, 200, `"device_id":"`+device.Device.ID+`"`)
		var delivery bridgeDelivery
		if err := json.Unmarshal(out.Body.Bytes(), &delivery); err != nil || !bridgeIDPattern.MatchString(delivery.RequestID) {
			t.Fatalf("invalid device delivery: %s", out.Body)
		}
		return delivery
	}
	put := func(device auth.DeviceExchange, delivery bridgeDelivery, data string) *httptest.ResponseRecorder {
		return request(s, "PUT", localBridgePath+"/requests/"+delivery.RequestID+"/result", data, device.Credential, "")
	}
	delivery := receive(alpha)
	if delivery.RequestID == input.RequestID {
		t.Fatal("Guest and device request identifiers share a scope")
	}
	expect(put(beta, delivery, "bad"), 404, "NOT_FOUND")
	expect(put(alpha, delivery, "read"), 204, "")
	ab := requests + "/" + input.RequestID
	fresh := mint()
	expect(request(relay, "GET", ab, "", fresh, "synthetic-separate-session"), 404, "NOT_FOUND")
	out := request(relay, "GET", ab, "", fresh, proof)
	expect(out, 200, "read")
	if !bytes.Equal(out.Body.Bytes(), []byte("read")) || out.Header().Get("X-Sandbox-Bridge-Device-ID") != alpha.Device.ID {
		t.Fatalf("wrong bridge result: %s %s", out.Body, out.Header())
	}
	expect(request(relay, "GET", ab+"/receipt", "", credential, proof), 200, `"state":"complete"`)
	oversize := input
	oversize.RequestID = "br_" + strings.Repeat("f", 32)
	oversize.Device = "beta"
	expect(post(oversize), 202, `"device_id":"`+beta.Device.ID+`"`)
	expect(put(beta, receive(beta), "five!"), 204, "")
	expect(request(relay, "GET", requests+"/"+oversize.RequestID, "", credential, proof), 409, "BRIDGE_RESULT_TOO_LARGE")
	stale := input
	stale.RequestID = "br_" + strings.Repeat("b", 32)
	expect(post(stale), 202, alpha.Device.ID)
	staleDelivery := receive(alpha)
	rtx.stale.Store(true)
	expect(put(alpha, staleDelivery, "leak"), 409, "BRIDGE_EXECUTION_CHANGED")
	rtx.stale.Store(false)
	also := input
	also.RequestID = "br_" + strings.Repeat("c", 32)
	expect(post(also), 403, "PERMISSION_DENIED")
	expect(request(relay, "GET", ab, "", mint(), proof), 200, "read")
	restarted := makeRelay(newServer(), nil)
	expect(request(restarted, "GET", ab+"/receipt", "", fresh, proof), 200, `"last_known_state":"complete"`)
	expect(request(restarted, "GET", ab, "", fresh, proof), 409, "BRIDGE_RESULT_UNAVAILABLE")
	expect(request(restarted, "POST", requests, encode(input), fresh, proof), 202, `"state":"unavailable"`)
	if err := s.Auth.RevokeGuestGrant(ctx, owner, grant, 1); err != nil {
		t.Fatal(err)
	}
	expect(request(relay, "GET", ab, "", fresh, proof), 401, "UNAUTHENTICATED")
	expect(put(alpha, staleDelivery, "bad"), 403, "PERMISSION_DENIED")

	grant, err = s.Auth.CreateGuestGrant(ctx, owner, auth.GuestGrantSpec{SourceMachineID: peer.MachineID,
		Action: auth.GuestLocalBridge, Scope: auth.GuestScopeSelf, Automatic: true, MaximumUses: 3,
		ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	credential = mint()
	s.bridge.mu.Lock()
	for _, device := range []auth.DeviceExchange{alpha, beta} {
		presence := s.bridge.presence[bridgeDeviceKey{owner.ID, device.Device.ID}]
		presence.capabilities = append(presence.capabilities, bridgeCurrentPNG)
	}
	s.bridge.mu.Unlock()
	live := bridgeInput{RequestID: "br_" + strings.Repeat("9", 32), Type: bridgeCurrentPNG, ExpiresAt: time.Now().Add(time.Minute)}
	expect(request(relay, "POST", requests, encode(live), credential, ""), 403, "PERMISSION_DENIED")
	expect(request(relay, "POST", requests, encode(live), credential, "synthetic-separate-session"), 403, "PERMISSION_DENIED")
	wrong := live
	wrong.Device = beta.Device.ID
	expect(post(wrong), 403, "PERMISSION_DENIED")
	expect(post(live), 202, alpha.Device.ID)
	deliveryResponse := request(s, "POST", localBridgePath+"/connect",
		`{"capabilities":["files","clipboard_png","clipboard_current_png"]}`, alpha.Credential, "")
	expect(deliveryResponse, 200, bridgeCurrentPNG)
	var liveDelivery bridgeDelivery
	if err := json.Unmarshal(deliveryResponse.Body.Bytes(), &liveDelivery); err != nil || liveDelivery.DeviceID != alpha.Device.ID {
		t.Fatalf("unexpected live clipboard delivery: %+v %v", liveDelivery, err)
	}
	picture := image.NewRGBA(image.Rect(0, 0, 2, 2))
	picture.Set(1, 1, color.RGBA{R: 173, G: 70, B: 99, A: 255})
	var pngBytes bytes.Buffer
	if err := png.Encode(&pngBytes, picture); err != nil {
		t.Fatal(err)
	}
	expect(put(beta, liveDelivery, pngBytes.String()), 404, "NOT_FOUND")
	expect(put(alpha, liveDelivery, pngBytes.String()), 204, "")
	livePath := requests + "/" + live.RequestID
	current := request(relay, "GET", livePath, "", credential, proof)
	if current.Code != 200 || current.Header().Get("Content-Type") != "image/png" ||
		!bytes.Equal(current.Body.Bytes(), pngBytes.Bytes()) {
		t.Fatalf("current PNG changed in transit: %d %v", current.Code, current.Header())
	}
	if _, err := registry.WriteResult(ctx, db, func(tx *sql.Tx) (registry.Device, error) {
		return s.Auth.RevokeDeviceTx(ctx, tx, owner, alpha.Device.ID, alpha.Device.Revision)
	}); err != nil {
		t.Fatal(err)
	}
	expect(request(relay, "GET", livePath, "", credential, proof), 409, "BRIDGE_SOURCE_DEVICE_INACTIVE")
	live.RequestID = "br_" + strings.Repeat("0", 32)
	expect(post(live), 409, "BRIDGE_SOURCE_DEVICE_INACTIVE")
}
