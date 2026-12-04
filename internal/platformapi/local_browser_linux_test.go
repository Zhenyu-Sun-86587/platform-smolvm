package platformapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/localbrowser"
	"sandbox-platform/internal/registry"
)

func TestGuestLocalBrowserSelectsAuthorizedDeviceAndRevokesStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f := newM12StorageFixture(t, &guestBridgeTestRuntime{})
	if _, err := f.DB.DB().ExecContext(ctx, "UPDATE runtime_bindings SET power_state='running' WHERE id='m12-binding'"); err != nil {
		t.Fatal(err)
	}
	binding, err := f.DB.GetBinding(ctx, "m12-binding")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := f.Auth.Bootstrap(ctx, "owner", "storage-test-fixture")
	if err != nil {
		t.Fatal(err)
	}
	session, err := f.Auth.Session(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	browser, err := f.Auth.AuthenticateSession(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	alpha := registerBridgeDevice(t, f.Server, browser, "approved-browser", 41)
	beta := registerBridgeDevice(t, f.Server, browser, "files-only", 42)
	peer := guestContext(binding)
	grant, err := f.Auth.CreateGuestGrant(ctx, owner, auth.GuestGrantSpec{SourceMachineID: binding.MachineID,
		Action: auth.GuestLocalBridge, Scope: auth.GuestScopeSelf, Automatic: true, MaximumUses: 4, ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	credential, err := f.Auth.IssueAutomaticGuestCredential(ctx, peer, auth.GuestCredentialRequest{Action: auth.GuestLocalBridge, GrantID: grant})
	if err != nil {
		t.Fatal(err)
	}
	f.bridge.mu.Lock()
	f.bridge.presence[bridgeDeviceKey{owner.ID, alpha.Device.ID}] = &bridgePresence{
		credential: alpha.Device.CredentialID, capabilities: []string{localbrowser.Capability}, seen: time.Now(),
	}
	f.bridge.presence[bridgeDeviceKey{owner.ID, beta.Device.ID}] = &bridgePresence{
		credential: beta.Device.CredentialID, capabilities: []string{"files"}, seen: time.Now(),
	}
	f.bridge.mu.Unlock()
	// A real Guest verifier can only use the attested Unix connection on
	// this request. The separate device long poll carries no such context.
	proof := new(int)
	verify := f.verifiedGuestRelay(binding, func(ctx context.Context) error {
		if ctx.Value(guestTransportKey{}) != proof {
			return auth.ErrUnauthenticated
		}
		return nil
	})
	guest := httptest.NewUnstartedServer(f.guestRelayHandler(peer, verify))
	guest.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
		return context.WithValue(ctx, guestTransportKey{}, proof)
	}
	guest.Start()
	defer guest.Close()
	device := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = f.ManagementHost()
		f.ServeHTTP(w, r)
	}))
	defer device.Close()
	dial := func(server, path, token string) (*websocket.Conn, *http.Response, error) {
		return websocket.Dial(ctx, "ws"+strings.TrimPrefix(server, "http")+path, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
		})
	}
	expectDenied := func(server, path, token string, status int) {
		t.Helper()
		conn, response, err := dial(server, path, token)
		if conn != nil {
			conn.CloseNow()
		}
		if err == nil || response == nil || response.StatusCode != status {
			t.Fatalf("expected HTTP %d for %s, got %v (%v)", status, path, response, err)
		}
		response.Body.Close()
	}
	expectDenied(guest.URL, guestBridgePath+"/browser/"+beta.Device.ID, credential.Token, 409)
	expectDenied(guest.URL, guestBridgePath+"/browser/"+alpha.Device.ID, beta.Credential, 401)

	type socketResult struct {
		conn *websocket.Conn
		err  error
	}
	guestResult := make(chan socketResult, 1)
	go func() {
		conn, _, err := dial(guest.URL, guestBridgePath+"/browser/"+alpha.Device.ID, credential.Token)
		guestResult <- socketResult{conn, err}
	}()
	req, err := http.NewRequestWithContext(ctx, "POST", device.URL+localBridgePath+"/connect",
		strings.NewReader(`{"capabilities":["browser_cdp"]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+alpha.Credential)
	req.Header.Set("Content-Type", "application/json")
	reply, err := device.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var delivery bridgeDelivery
	decodeErr := json.NewDecoder(reply.Body).Decode(&delivery)
	reply.Body.Close()
	if decodeErr != nil || delivery.DeviceID != alpha.Device.ID || delivery.Type != localbrowser.Capability {
		t.Fatalf("expected browser delivery for selected device: %+v (%v)", delivery, decodeErr)
	}
	path := localBridgePath + "/requests/" + delivery.RequestID + "/browser"
	expectDenied(device.URL, path, beta.Credential, 403)
	approved, _, err := dial(device.URL, path, alpha.Credential)
	if err != nil {
		t.Fatal(err)
	}
	defer approved.CloseNow()
	result := <-guestResult
	if result.err != nil {
		t.Fatal(result.err)
	}
	client := result.conn
	defer client.CloseNow()
	message := func(from, to *websocket.Conn, raw string) {
		t.Helper()
		if err := from.Write(ctx, websocket.MessageText, []byte(raw)); err != nil {
			t.Fatal(err)
		}
		kind, message, err := to.Read(ctx)
		if kind != websocket.MessageText || string(message) != raw || err != nil {
			t.Fatalf("unexpected relayed CDP message %q: %v", message, err)
		}
	}
	message(client, approved, `{"id":1,"method":"Browser.getVersion"}`)
	message(approved, client, `{"id":1,"result":{"product":"Fixture Chrome"}}`)
	_, err = registry.WriteResult(ctx, f.DB, func(tx *sql.Tx) (registry.Device, error) {
		return f.Auth.RevokeDeviceTx(ctx, tx, owner, alpha.Device.ID, alpha.Device.Revision)
	})
	if err != nil {
		t.Fatal(err)
	}
	closed, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	if _, _, err := client.Read(closed); err == nil || closed.Err() != nil {
		t.Fatalf("revocation did not close the Guest stream: %v", err)
	}
	if _, _, err := approved.Read(closed); err == nil || closed.Err() != nil {
		t.Fatalf("revocation did not close the device stream: %v", err)
	}
	if _, err := f.DB.DB().ExecContext(ctx, `UPDATE runtime_bindings SET execution_epoch=2,incarnation_id='new-incarnation'
		WHERE id='m12-binding'`); err != nil {
		t.Fatal(err)
	}
	expectDenied(guest.URL, guestBridgePath+"/browser/"+alpha.Device.ID, credential.Token, 401)
}
