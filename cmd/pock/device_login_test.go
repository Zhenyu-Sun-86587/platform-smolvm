package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandbox-platform/internal/clientpair"
)

const testAuthorizationID = "da_12345678901234567890123456789012"
const testDeviceCode = "AAAAA-AAAAA"
const testDeviceToken = "test-device-token"
const testDeviceURI = "/#/authorize-device/" + testAuthorizationID + "?code=" + testDeviceCode

func TestDeviceLoginSavesProfile(t *testing.T) {
	expiry := time.Now().UTC().Add(90 * 24 * time.Hour).Truncate(time.Second)
	var challenge string
	var base string
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("unexpected browser cookie or credential")
		}
		var input map[string]string
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if r.URL.Path == deviceLoginPath {
			challenge = input["exchange_challenge"]
			if len(challenge) != 64 || input["exchange_proof"] != "" || input["label"] == "" {
				t.Error("invalid authorization start")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"authorization_id": testAuthorizationID, "user_code": testDeviceCode,
				"verification_uri": base + testDeviceURI, "poll_interval_seconds": 1,
			})
			return
		}
		proof := input["exchange_proof"]
		hash := sha256.Sum256([]byte(proof))
		if proof == testDeviceCode || challenge != hex.EncodeToString(hash[:]) {
			t.Error("client proof does not match start challenge")
		}
		switch r.URL.Path {
		case deviceLoginPath + "/" + testAuthorizationID + "/status":
			_ = json.NewEncoder(w).Encode(map[string]string{"state": "approved"})
		case deviceLoginPath + "/" + testAuthorizationID + "/exchange":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device":     loginDevice{ID: "dev_test", CredentialID: "cred_test", ExpiresAt: expiry},
				"credential": testDeviceToken,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	base = api.URL

	t.Setenv("SANDBOX_TOKEN", "")
	t.Setenv("SANDBOX_CA_FILE", "")
	dir := filepath.Join(t.TempDir(), "config")
	var output, instructions bytes.Buffer
	command, cli := rootCommand()
	command.SetOut(&output)
	command.SetErr(&instructions)
	pin := fmt.Sprintf("%x", sha256.Sum256(api.Certificate().Raw))
	command.SetArgs([]string{"--json", "--cert-sha256", pin, "--profile", "device", "--config-dir", dir,
		"login", api.URL, "--browser", "--no-open", "--no-ssh-config"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	profile, err := cli.readProfile()
	if err != nil {
		t.Fatal(err)
	}
	if profile.Origin != api.URL || profile.Token != testDeviceToken {
		t.Fatal("profile origin or token mismatch")
	}
	file := filepath.Join(dir, "profiles", "device", "profile.json")
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("profile permissions %s", info.Mode().Perm())
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var metadata deviceProfile
	if err := json.Unmarshal(raw, &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata.DeviceID != "dev_test" || metadata.CredentialID != "cred_test" ||
		metadata.CredentialExpiresAt == nil || !metadata.CredentialExpiresAt.Equal(expiry) {
		t.Fatal("profile omitted device identity or credential expiry")
	}
	if !strings.Contains(instructions.String(), api.URL+testDeviceURI) || !strings.Contains(output.String(), "dev_test") ||
		strings.Contains(output.String(), testDeviceToken) || strings.Contains(instructions.String(), testDeviceToken) {
		t.Fatal("unexpected login output")
	}
	code, err := (clientpair.Code{Origin: api.URL, CertSHA256: pin}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	root, cli := rootCommand()
	root.SetOut(&output)
	root.SetErr(&instructions)
	root.SetArgs([]string{"--config-dir", dir, "--profile", "server-only", "auth", "pair", code, "--no-ssh-config", "--json"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	paired, err := cli.readProfile()
	if err != nil || paired.CertSHA256 != pin || paired.DeviceID != metadata.DeviceID {
		t.Fatal("server-only pair failed", err)
	}

}

func TestDeviceLoginCancelsOnInterrupt(t *testing.T) {
	cancelled := make(chan struct{}, 1)
	var base string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case deviceLoginPath:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"authorization_id": testAuthorizationID, "user_code": testDeviceCode,
				"verification_uri": base + testDeviceURI, "poll_interval_seconds": 1,
			})
		case deviceLoginPath + "/" + testAuthorizationID + "/cancel":
			cancelled <- struct{}{}
			_ = json.NewEncoder(w).Encode(map[string]string{"state": "cancelled"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	base = api.URL
	origin, err := platformOrigin(base)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, _, err = (deviceLoginTransport{origin, api.Client()}).exchange(ctx, "test", "", func(_, _ string) { cancel() })
	if err == nil || err.Error() != "device authorization cancelled" {
		t.Fatalf("got %v", err)
	}
	select {
	case <-cancelled:
	default:
		t.Fatal("client did not cancel the request at the platform")
	}
}
