package main

import (
	"crypto/sha256"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sandbox-platform/internal/clientpair"
)

func TestPlatformTLSTrust(t *testing.T) {
	host := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") }))
	defer host.Close()
	base, _ := platformOrigin(host.URL)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: host.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	pin := fmt.Sprintf("%x", sha256.Sum256(host.Certificate().Raw))
	for _, tc := range []struct {
		name, file, pin string
		allowed         bool
	}{
		{"system", "", "", false}, {"additional CA", ca, "", true}, {"exact leaf", "", pin, true},
		{"pin supersedes CA", ca, strings.Repeat("1", 64), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			httpClient, err := platformHTTPClient(base, tc.file, tc.pin)
			if err != nil {
				t.Fatal(err)
			}
			defer httpClient.CloseIdleConnections()
			resp, err := httpClient.Get(host.URL)
			if resp != nil {
				resp.Body.Close()
			}
			if (err == nil) != tc.allowed {
				t.Fatal(err)
			}
		})
	}
	for _, malformed := range []string{strings.ToUpper(pin), pin[:63], strings.Repeat("g", 64)} {
		if _, err := platformHTTPClient(base, "", malformed); err == nil {
			t.Fatal("accepted invalid pin")
		}
	}
	plain, _ := platformOrigin("http://127.0.0.1")
	if _, err := platformHTTPClient(plain, "", pin); err == nil {
		t.Fatal("accepted a pin over plaintext")
	}
}

func TestUntrustedLoginShowsFingerprintWithoutSaving(t *testing.T) {
	for _, name := range []string{"SANDBOX_TOKEN", "SANDBOX_CA_FILE", "SANDBOX_PROFILE"} {
		t.Setenv(name, "")
	}
	host := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected application data") }))
	defer host.Close()
	root, cli := rootCommand()
	root.SetOut(io.Discard)
	root.SetArgs([]string{"--config-dir", t.TempDir(), "auth", "login", host.URL, "--json", "--browser"})
	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%x", sha256.Sum256(host.Certificate().Raw))) || !strings.Contains(err.Error(), "sandboxctl pair") {
		t.Fatalf("missing TLS guidance: %v", err)
	}
	if cli.certSHA256 != "" {
		t.Fatal("noninteractive login trusted a certificate")
	}
	if _, err := cli.readProfile(); !os.IsNotExist(err) {
		t.Fatal("untrusted profile saved")
	}
}

func TestPairInputValidation(t *testing.T) {
	for _, code := range []clientpair.Code{
		{Origin: "http://foreign.example", Token: "secret"}, {Origin: "https://host/path"},
		{Origin: "https://host", CertSHA256: "ABC"}, {Origin: "https://host", Token: "bad token"},
	} {
		raw, err := code.Encode()
		if err != nil {
			t.Fatal(err)
		}
		root, _ := rootCommand()
		root.SetArgs([]string{"--config-dir", t.TempDir(), "pair", raw})
		if err := root.Execute(); err == nil || strings.Contains(err.Error(), raw) {
			t.Fatal("invalid pair input accepted or disclosed")
		}
	}
}
