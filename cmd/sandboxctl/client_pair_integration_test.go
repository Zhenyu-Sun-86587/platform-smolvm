//go:build linux && cgo

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"sandbox-platform/internal/auth"
	"sandbox-platform/internal/clientpair"
	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
	"sandbox-platform/internal/platformapi"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/snapshots"
)

func TestPairCodeOverTLS(t *testing.T) {
	ctx := t.Context()
	for _, key := range []string{"SANDBOX_URL", "SANDBOX_TOKEN", "SANDBOX_CA_FILE", "SANDBOX_PROFILE"} {
		t.Setenv(key, "")
	}
	dir := t.TempDir()
	mux := http.NewServeMux()
	host := httptest.NewTLSServer(mux)
	defer host.Close()
	cfg := config.Defaults()
	cfg.API.PublicOrigin = host.URL
	cfg.API.TLSCert = filepath.Join(dir, "server.pem")
	if err := os.WriteFile(cfg.API.TLSCert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: host.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := registry.Open(ctx, filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := platformapi.New(lifecycle.New(db, rt.NewResolver(nil, nil), cfg), &snapshots.Catalog{DB: db}, nil)
	mux.Handle("/", server)
	mux.HandleFunc("/v1/test-stream", func(w http.ResponseWriter, r *http.Request) {
		if _, err := server.Auth.Authenticate(r.Context(), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")); err != nil {
			t.Error(err)
			return
		}
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{tunnelProtocol}})
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.CloseNow()
		ws.CloseRead(r.Context())
	})
	owner, err := server.Auth.Bootstrap(ctx, "owner", "test password")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	_, bearer, err := server.Auth.IssueTokenTx(ctx, tx, owner, "issuer", owner.Scope, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	fingerprint := fmt.Sprintf("%x", sha256.Sum256(host.Certificate().Raw))
	issue := func(expectedPin string) (string, string) {
		t.Helper()
		req, err := http.NewRequest("POST", host.URL+clientpair.Path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		res, err := host.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var result struct {
			Code      string    `json:"pair_code"`
			Command   string    `json:"command"`
			Origin    string    `json:"origin"`
			Cert      string    `json:"cert_sha256"`
			ExpiresAt time.Time `json:"expires_at"`
		}
		if res.StatusCode != http.StatusCreated || json.NewDecoder(res.Body).Decode(&result) != nil {
			t.Fatal("could not issue pair code", res.Status)
		}
		code, err := clientpair.Decode(result.Code)
		if err != nil || code.Origin != host.URL || code.CertSHA256 != expectedPin || code.Token == "" ||
			result.Command != "pock pair "+result.Code || result.Cert != expectedPin || result.Origin != host.URL {
			t.Fatal("incorrect pairing envelope")
		}
		legacy, err := clientpair.Decode("sandboxctl pair " + result.Code)
		if err != nil || legacy != code {
			t.Fatal("old copied command did not decode to the same code")
		}
		if ttl := time.Until(result.ExpiresAt); ttl < 4*time.Minute+50*time.Second || ttl > 5*time.Minute {
			t.Fatalf("pair code TTL %s", ttl)
		}
		return result.Code, result.Command
	}
	run := func(args ...string) (*client, string, error) {
		root, cli := rootCommand()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs(append([]string{"--config-dir", filepath.Join(dir, "client")}, args...))
		err := root.ExecuteContext(ctx)
		return cli, out.String(), err
	}
	code, copied := issue(fingerprint)
	cli, out, err := run("pair", " \n "+copied+" \t", "--no-ssh-config")
	if err != nil || !strings.Contains(out, "✓ Signed in to "+host.URL+" as owner") {
		t.Fatalf("CLI pair: %v", err)
	}
	profile, err := cli.readProfile()
	if err != nil || profile.Origin != host.URL || profile.CertSHA256 != fingerprint || profile.Username != "owner" ||
		profile.DeviceID == "" || profile.CredentialID == "" || profile.CredentialExpiresAt == nil || !validPlatformToken(profile.Token) {
		t.Fatal("invalid saved device profile", err)
	}
	for _, args := range [][]string{{"profile", "show"}, {"profile"}, {"auth", "status"}} {
		_, out, err := run(append(args, "--json")...)
		if err != nil || !strings.Contains(out, `"cert_pinned":true`) || !strings.Contains(out, `"username":"owner"`) || strings.Contains(out, profile.Token) {
			t.Fatal("invalid profile status", err)
		}
	}
	_, proxy, err := run("ssh-config", "m_test")
	if err != nil || !strings.Contains(proxy, "--cert-sha256") || !strings.Contains(proxy, fingerprint) || !strings.Contains(proxy, host.URL) {
		t.Fatal("missing trust settings in SSH proxy command", err)
	}
	api, out, err := run("account", "get", "--json")
	if err != nil || !strings.Contains(out, profile.DeviceID) {
		t.Fatal("account request", err)
	}
	defer api.http.CloseIdleConnections()
	ws, err := api.dialStream(ctx, "test-stream", tunnelProtocol, nil, time.Second*5)
	if err != nil {
		t.Fatal(err)
	}
	ws.CloseNow()
	expired, _ := issue(fingerprint)
	for _, candidate := range []string{code, expired} {
		if candidate != code {
			_, err := db.DB().ExecContext(ctx, `UPDATE device_authorizations SET created_at=?, expires_at=? WHERE state='approved'`,
				time.Now().Add(-6*time.Minute).UnixMilli(), time.Now().Add(-time.Second).UnixMilli())
			if err != nil {
				t.Fatal(err)
			}
		}
		_, _, err := run("auth", "pair", candidate, "--no-ssh-config")
		var failure *apiError
		if !errors.As(err, &failure) || failure.Status != http.StatusUnauthorized {
			t.Fatalf("replay/expiry accepted: %v", err)
		}
	}

	// Redirect the TCP connection for the *same* origin to a different leaf.
	// Neither a bearer nor a WebSocket upgrade may reach its HTTP handler.
	other := differentCertificateServer(t)
	defer other.Close()
	api.http.CloseIdleConnections()
	wire := api.http.Transport.(*http.Transport).Clone()
	wire.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, other.Listener.Addr().String())
	}
	api.http.Transport = wire
	if err := api.get(ctx, "account", &struct{}{}); err == nil || !strings.Contains(err.Error(), "pinned SHA-256") {
		t.Fatalf("HTTP certificate substitution: %v", err)
	}
	if _, err := api.dialStream(ctx, "test-stream", tunnelProtocol, nil, time.Second*5); err == nil || !strings.Contains(err.Error(), "pinned SHA-256") {
		t.Fatalf("WebSocket certificate substitution: %v", err)
	}

	if _, _, err := run("auth", "logout"); err != nil {
		t.Fatal(err)
	}
	if _, err := server.Auth.Authenticate(ctx, profile.Token); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatal("logout did not revoke the device")
	}
	if _, err := cli.readProfile(); !os.IsNotExist(err) {
		t.Fatal("logout did not remove profile")
	}
	newCode, _ := issue(fingerprint)
	cli, _, err = run("auth", "login", "--pair", newCode, "--no-ssh-config")
	if err != nil {
		t.Fatal(err)
	}
	profile, err = cli.readProfile()
	if err != nil {
		t.Fatal(err)
	}
	profileDir, err := cli.profileDirectory()
	if err != nil {
		t.Fatal(err)
	}
	profile.CertSHA256 = strings.Repeat("0", 64)
	if err := writePrivateJSON(filepath.Join(profileDir, "profile.json"), profile); err != nil {
		t.Fatal(err)
	}
	if _, _, err := run("auth", "logout"); err == nil || !strings.Contains(err.Error(), "pinned SHA-256") {
		t.Fatalf("default logout with a stale pin should fail: %v", err)
	}
	if _, _, err := run("auth", "logout", "--local-only"); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.readProfile(); !os.IsNotExist(err) {
		t.Fatal("local-only logout did not remove the profile")
	}
	if _, err := server.Auth.Authenticate(ctx, profile.Token); err != nil {
		t.Fatal("local-only logout unexpectedly revoked the device", err)
	}

	// A proxy-backed deployment deliberately leaves certificate verification to
	// PKI. An unknown issuer still fails, and the same code works with a trusted CA.
	server.Config.API.PairCodeUseSystemTrust = true
	proxyCode, _ := issue("")
	if _, _, err := run("pair", proxyCode, "--no-ssh-config"); err == nil || !strings.Contains(err.Error(), "unknown authority") {
		t.Fatalf("untrusted proxy certificate: %v", err)
	}
	cli, _, err = run("pair", proxyCode, "--ca-file", cfg.API.TLSCert, "--no-ssh-config")
	if err != nil {
		t.Fatal(err)
	}
	profile, err = cli.readProfile()
	if err != nil || profile.CertSHA256 != "" {
		t.Fatal("proxy-backed profile should not save a leaf pin", err)
	}
}

func differentCertificateServer(t *testing.T) *httptest.Server {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(3), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected HTTP request after certificate substitution")
	}))
	s.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	s.StartTLS()
	return s
}
