package platformapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/clientpair"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
)

func TestDeviceAuthorizationLifecycle(t *testing.T) {
	ctx := context.Background()
	db, err := registry.Open(ctx, filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	control, err := db.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	server := New(lifecycle.New(db, rt.NewResolver(nil, nil), cfg), &snapshots.Catalog{DB: db}, nil)
	owner, err := server.Auth.Bootstrap(ctx, "owner", "owner-test-password")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, bearer, err := server.Auth.IssueTokenTx(ctx, tx, owner, "manual", owner.Scope, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	call := func(method, path string, v any, headers map[string]string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(v)
		r := httptest.NewRequest(method, cfg.API.PublicOrigin+path, bytes.NewReader(raw))
		for key, value := range headers {
			r.Header.Set(key, value)
		}
		out := httptest.NewRecorder()
		server.ServeHTTP(out, r)
		return out
	}
	expect := func(out *httptest.ResponseRecorder, status int, dest any) {
		t.Helper()
		if out.Code != status {
			t.Fatalf("got %d, want %d: %s", out.Code, status, out.Body)
		}
		if dest != nil {
			if err := json.Unmarshal(out.Body.Bytes(), dest); err != nil {
				t.Fatal(err)
			}
		}
	}
	start := func(proof, previous string) auth.DeviceAuthorizationStart {
		t.Helper()
		digest := sha256.Sum256([]byte(proof))
		var started struct {
			auth.DeviceAuthorizationStart
			URI      string `json:"verification_uri"`
			Interval int    `json:"poll_interval_seconds"`
		}
		headers := map[string]string{}
		if previous != "" {
			headers["Authorization"] = "Bearer " + previous
		}
		expect(call("POST", deviceAuthorizationPath, map[string]string{
			"platform": "linux/amd64", "label": "test device", "client_version": "test",
			"exchange_challenge": hex.EncodeToString(digest[:]),
		}, headers), http.StatusCreated, &started)
		if started.State != "pending" || started.UserCode == "" || started.Interval < 1 ||
			started.URI != cfg.API.PublicOrigin+"/#/authorize-device/"+started.ID+"?code="+started.UserCode ||
			strings.Contains(started.URI, proof) || time.Until(started.ExpiresAt) < 9*time.Minute+55*time.Second {
			t.Fatalf("invalid start result: %+v", started)
		}
		return started.DeviceAuthorizationStart
	}
	proof := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{11}, 32))
	wrongProof := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{12}, 32))
	var login struct {
		CSRF string `json:"csrf_token"`
	}
	loginResponse := call("POST", "/v1/auth/login", map[string]string{
		"username": "owner", "password": "owner-test-password",
	}, nil)
	expect(loginResponse, http.StatusOK, &login)
	cookie := loginResponse.Result().Cookies()[0]
	session := map[string]string{
		"Cookie": cookie.Name + "=" + cookie.Value, "X-CSRF-Token": login.CSRF, "Origin": cfg.API.PublicOrigin,
		"If-Control-Epoch": control.ControlEpoch, "Idempotency-Key": "review",
	}
	decision := func(a auth.DeviceAuthorizationStart, decision, key string) *httptest.ResponseRecorder {
		headers := make(map[string]string)
		for k, v := range session {
			headers[k] = v
		}
		headers["Idempotency-Key"] = key
		return call("POST", deviceAuthorizationPath+"/"+a.ID+"/decision", map[string]string{
			"decision": decision, "user_code": a.UserCode,
		}, headers)
	}
	action := func(a auth.DeviceAuthorizationStart, action, proof string) *httptest.ResponseRecorder {
		return call("POST", deviceAuthorizationPath+"/"+a.ID+"/"+action, map[string]string{"exchange_proof": proof}, nil)
	}

	a := start(proof, "")
	reviewPath := deviceAuthorizationPath + "/" + a.ID + "/review"
	decisionPath := deviceAuthorizationPath + "/" + a.ID + "/decision"
	reviewBody := map[string]string{"user_code": a.UserCode}
	approveBody := map[string]string{"user_code": a.UserCode, "decision": "approved"}
	expect(action(a, "exchange", a.UserCode), http.StatusUnauthorized, nil)
	expect(action(a, "exchange", wrongProof), http.StatusUnauthorized, nil)
	expect(action(a, "exchange", proof), http.StatusConflict, nil)
	expect(call("POST", reviewPath, reviewBody, nil), http.StatusUnauthorized, nil)
	expect(call("POST", decisionPath, approveBody, map[string]string{
		"Authorization": "Bearer " + bearer, "Idempotency-Key": "review", "If-Control-Epoch": control.ControlEpoch,
	}), http.StatusForbidden, nil)
	expect(call("POST", decisionPath, approveBody, map[string]string{
		"Cookie": session["Cookie"], "Origin": cfg.API.PublicOrigin, "Idempotency-Key": "review", "If-Control-Epoch": control.ControlEpoch,
	}), http.StatusForbidden, nil)
	expect(call("POST", decisionPath, approveBody, map[string]string{
		"Cookie": session["Cookie"], "Origin": "https://foreign.example.test", "X-CSRF-Token": login.CSRF,
		"Idempotency-Key": "review", "If-Control-Epoch": control.ControlEpoch,
	}), http.StatusForbidden, nil)
	expect(call("POST", reviewPath, map[string]string{"user_code": "AAAAA-AAAAA"}, session), http.StatusNotFound, nil)
	if _, err := db.DB().ExecContext(ctx, "INSERT INTO principals (id, username, created_at) VALUES ('other', 'other', 1)"); err != nil {
		t.Fatal(err)
	}
	nonOwner, err := server.Auth.Session(ctx, auth.Principal{ID: "other", Scope: owner.Scope})
	if err != nil {
		t.Fatal(err)
	}
	expect(call("POST", reviewPath, reviewBody, map[string]string{
		"Cookie": cookie.Name + "=" + nonOwner, "Origin": cfg.API.PublicOrigin, "X-CSRF-Token": csrf(nonOwner),
	}), http.StatusForbidden, nil)
	expect(call("POST", reviewPath, reviewBody, session), http.StatusOK, nil)
	expect(decision(a, "approved", "approve"), http.StatusOK, nil)
	expect(decision(a, "approved", "approve"), http.StatusOK, nil)

	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { results <- action(a, "exchange", proof) }()
	}
	var exchange auth.DeviceExchange
	success, conflict := 0, 0
	for range 2 {
		result := <-results
		switch result.Code {
		case http.StatusOK:
			expect(result, http.StatusOK, &exchange)
			success++
		case http.StatusConflict:
			conflict++
		default:
			t.Fatalf("exchange returned %d: %s", result.Code, result.Body)
		}
	}
	if success != 1 || conflict != 1 || exchange.Credential == "" || exchange.Device.ID == "" {
		t.Fatalf("success=%d conflict=%d device=%s", success, conflict, exchange.Device.ID)
	}
	var state registry.DeviceAuthorization
	status := action(a, "status", proof)
	expect(status, http.StatusOK, &state)
	if state.State != "consumed" || state.DeviceID != exchange.Device.ID || strings.Contains(status.Body.String(), "credential") ||
		strings.Contains(status.Body.String(), exchange.Credential) {
		t.Fatalf("unexpected status: %s", status.Body)
	}
	p, err := server.Auth.Authenticate(ctx, exchange.Credential)
	if err != nil || p.ID != owner.ID || p.DeviceID != exchange.Device.ID {
		t.Fatalf("device bearer: %+v %v", p, err)
	}
	if _, err := server.Auth.AuthenticateSession(ctx, exchange.Credential); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatal("device credential accepted as Web session")
	}
	if _, err := server.Auth.Authenticate(ctx, cookie.Value); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatal("Web session accepted as device bearer")
	}
	listResponse := call("GET", "/v1/devices", nil, map[string]string{"Authorization": "Bearer " + exchange.Credential})
	var listed struct {
		Items []registry.Device `json:"items"`
	}
	expect(listResponse, http.StatusOK, &listed)
	if len(listed.Items) != 1 || listed.Items[0].ID != exchange.Device.ID || strings.Contains(listResponse.Body.String(), exchange.Credential) {
		t.Fatalf("unexpected device discovery: %s", listResponse.Body)
	}

	rotation := start(proof, exchange.Credential)
	expect(decision(rotation, "approved", "approve-rotation"), http.StatusOK, nil)
	var rotated auth.DeviceExchange
	expect(action(rotation, "exchange", proof), http.StatusOK, &rotated)
	if rotated.Device.ID != exchange.Device.ID || rotated.Device.CredentialID == exchange.Device.CredentialID || rotated.Device.Revision != 2 {
		t.Fatalf("unexpected rotated device: %+v", rotated.Device)
	}
	if _, err := server.Auth.Authenticate(ctx, exchange.Credential); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatal("rotated credential still authenticates")
	}
	pendingRotation := start(proof, rotated.Credential)
	expect(decision(pendingRotation, "approved", "approve-pending-rotation"), http.StatusOK, nil)
	revoke := func(revision, key string) *httptest.ResponseRecorder {
		return call("DELETE", "/v1/devices/"+rotated.Device.ID, nil, map[string]string{
			"Authorization": "Bearer " + bearer, "If-Match": revision,
			"If-Control-Epoch": control.ControlEpoch, "Idempotency-Key": key,
		})
	}
	expect(revoke(`"1"`, "stale"), http.StatusConflict, nil)
	var revoked registry.Device
	expect(revoke(`"2"`, "revoke"), http.StatusOK, &revoked)
	expect(revoke(`"2"`, "revoke"), http.StatusOK, nil)
	if revoked.State != "revoked" || revoked.Enabled || revoked.Revision != 3 || revoked.RevokedAt == nil {
		t.Fatalf("unexpected revoked device: %+v", revoked)
	}
	expect(action(pendingRotation, "exchange", proof), http.StatusConflict, nil)
	expect(call("GET", "/v1/devices", nil, map[string]string{"Authorization": "Bearer " + rotated.Credential}), http.StatusUnauthorized, nil)

	for _, terminal := range []string{"expired", "denied", "cancelled"} {
		req := start(proof, "")
		switch terminal {
		case "expired":
			expect(decision(req, "approved", "approve-expiring"), http.StatusOK, nil)
			now := time.Now()
			if _, err := db.DB().ExecContext(ctx, "UPDATE device_authorizations SET created_at=?,expires_at=? WHERE id=?",
				now.Add(-6*time.Minute).UnixMilli(), now.Add(-time.Second).UnixMilli(), req.ID); err != nil {
				t.Fatal(err)
			}
		case "denied":
			expect(decision(req, "denied", "deny"), http.StatusOK, nil)
		case "cancelled":
			expect(decision(req, "approved", "approve-cancelling"), http.StatusOK, nil)
			expect(action(req, "cancel", wrongProof), http.StatusUnauthorized, nil)
			expect(action(req, "cancel", proof), http.StatusOK, nil)
		}
		expect(action(req, "status", proof), http.StatusOK, &state)
		expect(action(req, "exchange", proof), http.StatusConflict, nil)
		expect(decision(req, "approved", "approve-terminal"), http.StatusConflict, nil)
		if state.State != terminal {
			t.Fatalf("terminal authorization state got %s, want %s", state.State, terminal)
		}
	}
	t.Run("pair code session security and concurrent redemption", func(t *testing.T) {
		path := clientpair.Path
		expect(call("POST", path, nil, nil), http.StatusUnauthorized, nil)
		expect(call("POST", path, nil, map[string]string{"Cookie": session["Cookie"], "Origin": cfg.API.PublicOrigin}), http.StatusForbidden, nil)
		expect(call("POST", path, nil, map[string]string{"Cookie": session["Cookie"], "Origin": "https://other.test", "X-CSRF-Token": login.CSRF}), http.StatusForbidden, nil)
		expect(call("POST", path, nil, map[string]string{
			"Cookie": cookie.Name + "=" + nonOwner, "Origin": cfg.API.PublicOrigin, "X-CSRF-Token": csrf(nonOwner),
		}), http.StatusForbidden, nil)
		var result struct {
			Code string `json:"pair_code"`
		}
		expect(call("POST", path, nil, session), http.StatusCreated, &result)
		code, err := clientpair.Decode(result.Code)
		if err != nil || code.CertSHA256 != "" || code.Token == "" {
			t.Fatal("incorrect code for CA-verified origin")
		}
		var stored int
		if err := db.DB().QueryRow(`SELECT count(*) FROM device_authorizations WHERE id LIKE ? OR exchange_challenge = ? OR user_code_digest = ?`,
			"%"+code.Token+"%", code.Token, code.Token).Scan(&stored); err != nil || stored != 0 {
			t.Fatal("pair secret stored in cleartext", err)
		}
		body := map[string]string{"pair_token": code.Token, "label": "test", "client_version": "v1", "platform": "test"}
		expect(call("POST", path+"/redeem", body, map[string]string{"Origin": "https://other.test"}), http.StatusForbidden, nil)
		responses := make(chan *httptest.ResponseRecorder, 2)
		for range 2 {
			go func() { responses <- call("POST", path+"/redeem", body, nil) }()
		}
		var ok, rejected int
		for range 2 {
			switch (<-responses).Code {
			case http.StatusOK:
				ok++
			case http.StatusUnauthorized:
				rejected++
			}
		}
		if ok != 1 || rejected != 1 {
			t.Errorf("concurrent pair redemptions: %d accepted, %d rejected", ok, rejected)
		}
		for i := 2; i < 60; i++ {
			expect(call("POST", path+"/redeem", body, nil), http.StatusUnauthorized, nil)
		}
		expect(call("POST", path+"/redeem", body, nil), http.StatusTooManyRequests, nil)
	})

}
