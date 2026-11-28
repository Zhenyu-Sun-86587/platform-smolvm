package platformapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/png"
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
	"sandbox-platform/internal/snapshots"
)

func TestLocalBridgeDeviceFlow(t *testing.T) {
	ctx := t.Context()
	cfg := config.Defaults()
	cfg.StateDir = t.TempDir()
	db, err := registry.Open(ctx, filepath.Join(cfg.StateDir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s := New(lifecycle.New(db, rt.NewResolver(nil, nil), cfg), &snapshots.Catalog{DB: db}, nil)
	// Register the isolated domain until Main adds the aggregate registration.
	if _, pattern := s.mux.Handler(httptest.NewRequest(http.MethodGet, localBridgePath+"/devices", nil)); pattern == "" {
		s.localBridgeRoutes()
	}
	owner, err := s.Auth.Bootstrap(ctx, "owner", "owner-test-password")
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
	desktop := registerBridgeDevice(t, s, browser, "workstation", 1)
	laptop := registerBridgeDevice(t, s, browser, "workbench", 2)
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	_, legacy, err := s.Auth.IssueTokenTx(ctx, tx, owner, "legacy", owner.Scope, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	call := func(ctx context.Context, method, path, bearer string, body io.Reader, code string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, method, cfg.API.PublicOrigin+localBridgePath+path, body)
		r.Header.Set("Authorization", "Bearer "+bearer)
		if code != "" {
			r.Header.Set("X-Sandbox-Bridge-Error", code)
		}
		out := httptest.NewRecorder()
		s.ServeHTTP(out, r)
		return out
	}
	expect := func(out *httptest.ResponseRecorder, status int, code string, dest any) {
		t.Helper()
		if out.Code != status {
			t.Fatalf("got %d want %d: %s", out.Code, status, out.Body)
		}
		if code != "" {
			var problem struct{ Error struct{ Code string } }
			if err := json.Unmarshal(out.Body.Bytes(), &problem); err != nil || problem.Error.Code != code {
				t.Fatalf("got %s want %s", out.Body, code)
			}
		}
		if dest != nil {
			if err := json.Unmarshal(out.Body.Bytes(), dest); err != nil {
				t.Fatal(err)
			}
		}
	}
	encode := func(value any) io.Reader {
		p, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return bytes.NewReader(p)
	}
	collect := func(device auth.DeviceExchange) (context.CancelFunc, <-chan *httptest.ResponseRecorder) {
		poll, cancel := context.WithCancel(ctx)
		finished := make(chan *httptest.ResponseRecorder, 1)
		t.Cleanup(cancel)
		go func() {
			finished <- call(poll, http.MethodPost, "/connect", device.Credential,
				strings.NewReader(`{"capabilities":["files","clipboard_png"]}`), "")
		}()
		return cancel, finished
	}
	inventory := func(bearer string) ([]registry.Device, string) {
		var got struct {
			Devices []registry.Device `json:"devices"`
			Default string            `json:"default_device_id"`
		}
		expect(call(ctx, http.MethodGet, "/devices", bearer, nil, ""), http.StatusOK, "", &got)
		return got.Devices, got.Default
	}
	waitConnected := func(id string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			devices, _ := inventory(legacy)
			for _, device := range devices {
				if device.ID == id && device.Connected && len(device.Capabilities) == 2 {
					return
				}
			}
		}
		t.Fatal("device did not publish presence")
	}
	receive := func(finished <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		t.Helper()
		select {
		case out := <-finished:
			return out
		case <-time.After(5 * time.Second):
			t.Fatal("device did not receive request")
			return nil
		}
	}
	disable := func(device auth.DeviceExchange) {
		expect(call(ctx, http.MethodPost, "/connect", device.Credential,
			strings.NewReader(`{"capabilities":[]}`), ""), http.StatusNoContent, "", nil)
	}

	expect(call(ctx, http.MethodPost, "/connect", legacy,
		strings.NewReader(`{"capabilities":["files"]}`), ""), http.StatusForbidden, "PERMISSION_DENIED", nil)
	_, toDesktop := collect(desktop)
	waitConnected(desktop.Device.ID)
	expires := time.Now().UTC().Add(time.Minute)
	read := bridgeInput{RequestID: "br_" + strings.Repeat("1", 32), Type: "file_read", Share: "notes.txt", Tail: 2, ExpiresAt: expires}
	submit := func(bearer string, input bridgeInput) *httptest.ResponseRecorder {
		return call(ctx, http.MethodPost, "/requests", bearer, encode(input), "")
	}
	toRequest := func(bearer string, method, id string, raw []byte, failure string) *httptest.ResponseRecorder {
		route := "/requests/" + id
		if method == http.MethodPut {
			route += "/result"
		}
		return call(ctx, method, route, bearer, bytes.NewReader(raw), failure)
	}
	expect(submit(laptop.Credential, read), http.StatusConflict, "BRIDGE_DEVICE_OFFLINE", nil)
	var offline bridgeInput = read
	offline.Device = laptop.Device.ID
	expect(submit(desktop.Credential, offline), http.StatusConflict, "BRIDGE_DEVICE_OFFLINE", nil)
	_, toLaptop := collect(laptop)
	waitConnected(laptop.Device.ID)
	_, defaultLegacy := inventory(legacy)
	_, defaultDesktop := inventory(desktop.Credential)
	if defaultLegacy != laptop.Device.ID || defaultDesktop != desktop.Device.ID {
		t.Fatalf("default legacy=%q, device=%q", defaultLegacy, defaultDesktop)
	}
	ambiguous := read
	ambiguous.Device = "work"
	expect(submit(desktop.Credential, ambiguous), http.StatusConflict, "BRIDGE_DEVICE_AMBIGUOUS", nil)
	forged, err := json.Marshal(read)
	if err != nil {
		t.Fatal(err)
	}
	forged = append(forged[:len(forged)-1], []byte(`,"source_device_id":"device-forged"}`)...)
	expect(call(ctx, http.MethodPost, "/requests", desktop.Credential, bytes.NewReader(forged), ""),
		http.StatusBadRequest, "INVALID_ARGUMENT", nil)

	var accepted bridgeStatus
	expect(submit(laptop.Credential, read), http.StatusAccepted, "", &accepted)
	if accepted.DeviceID != laptop.Device.ID || accepted.SourceDeviceID != laptop.Device.ID {
		t.Fatalf("incorrect automatic source binding: %+v", accepted)
	}
	var delivery bridgeDelivery
	expect(receive(toLaptop), http.StatusOK, "", &delivery)
	if delivery.RequestID != read.RequestID || delivery.Share != "notes.txt" || delivery.Tail != 2 || delivery.SourceDeviceID != laptop.Device.ID {
		t.Fatalf("unexpected delivery: %+v", delivery)
	}
	expect(submit(laptop.Credential, read), http.StatusAccepted, "", nil)
	conflict := read
	conflict.Share = "another-file"
	expect(submit(laptop.Credential, conflict), http.StatusConflict, "IDEMPOTENCY_CONFLICT", nil)
	expect(toRequest(desktop.Credential, http.MethodPut, read.RequestID, []byte("other"), ""), http.StatusNotFound, "NOT_FOUND", nil)
	expect(toRequest(legacy, http.MethodGet, read.RequestID, nil, ""), http.StatusNotFound, "NOT_FOUND", nil)
	result := []byte("the approved file\n")
	expect(toRequest(laptop.Credential, http.MethodPut, read.RequestID, result, ""), http.StatusNoContent, "", nil)
	expect(toRequest(laptop.Credential, http.MethodPut, read.RequestID, []byte("replacement"), ""), http.StatusNoContent, "", nil)
	out := toRequest(laptop.Credential, http.MethodGet, read.RequestID, nil, "")
	expect(out, http.StatusOK, "", nil)
	if !bytes.Equal(out.Body.Bytes(), result) || out.Header().Get("X-Sandbox-Bridge-Device-ID") != laptop.Device.ID {
		t.Fatalf("wrong file receipt: %s", out.Body)
	}

	clipboard := bridgeInput{RequestID: "br_" + strings.Repeat("2", 32), Device: "workstation", Type: "clipboard_png", ExpiresAt: expires}
	expect(submit(laptop.Credential, clipboard), http.StatusAccepted, "", &accepted)
	if accepted.DeviceID != desktop.Device.ID || accepted.SourceDeviceID != laptop.Device.ID {
		t.Fatalf("explicit device was not honored: %+v", accepted)
	}
	expect(receive(toDesktop), http.StatusOK, "", &delivery)
	expect(toRequest(desktop.Credential, http.MethodPut, clipboard.RequestID, []byte("text"), ""), http.StatusBadRequest, "INVALID_ARGUMENT", nil)
	var imageData bytes.Buffer
	if err := png.Encode(&imageData, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	expect(toRequest(desktop.Credential, http.MethodPut, clipboard.RequestID, imageData.Bytes(), ""), http.StatusNoContent, "", nil)
	out = toRequest(laptop.Credential, http.MethodGet, clipboard.RequestID, nil, "")
	expect(out, http.StatusOK, "", nil)
	if out.Header().Get("Content-Type") != "image/png" || !bytes.Equal(out.Body.Bytes(), imageData.Bytes()) {
		t.Fatal("clipboard image was not preserved")
	}

	_, toDesktop = collect(desktop)
	badShare := bridgeInput{RequestID: "br_" + strings.Repeat("3", 32), Device: desktop.Device.ID, Type: "file_read", Share: "private.txt", ExpiresAt: expires}
	expect(submit(laptop.Credential, badShare), http.StatusAccepted, "", nil)
	expect(receive(toDesktop), http.StatusOK, "", nil)
	expect(toRequest(desktop.Credential, http.MethodPut, badShare.RequestID, nil, "BRIDGE_SHARE_NOT_FOUND"), http.StatusNoContent, "", nil)
	expect(toRequest(laptop.Credential, http.MethodGet, badShare.RequestID, nil, ""), http.StatusConflict, "BRIDGE_SHARE_NOT_FOUND", nil)
	disable(desktop)
	clipboard.RequestID = "br_" + strings.Repeat("4", 32)
	expect(submit(laptop.Credential, clipboard), http.StatusConflict, "BRIDGE_CAPABILITY_DISABLED", nil)
	clipboard.ExpiresAt = time.Now().UTC().Add(-time.Second)
	expect(submit(laptop.Credential, clipboard), http.StatusConflict, "BRIDGE_REQUEST_EXPIRED", nil)
}

func registerBridgeDevice(t *testing.T, s *Server, browser auth.Principal, label string, byteValue byte) auth.DeviceExchange {
	t.Helper()
	ctx := t.Context()
	proof := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{byteValue}, 32))
	challenge := sha256.Sum256([]byte(proof))
	start, err := s.Auth.StartDeviceAuthorization(ctx,
		registry.DeviceMetadata{Label: label, Platform: "linux/amd64", ClientVersion: "test"},
		hex.EncodeToString(challenge[:]), auth.Principal{})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.DB.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := s.Auth.DecideDeviceAuthorizationTx(ctx, tx, browser, start.ID, start.UserCode, registry.DeviceApproved); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	exchange, err := s.Auth.ExchangeDeviceAuthorization(ctx, start.ID, proof)
	if err != nil {
		t.Fatal(err)
	}
	return exchange
}
