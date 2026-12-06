package platformapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/lifecycle"
)

func TestTaskEnvironmentSecretMigratesVerifiedPlaintextAndDetectsTampering(t *testing.T) {
	cfg := config.Defaults()
	cfg.StateDir = t.TempDir()
	server := &Server{Engine: &lifecycle.Engine{Config: cfg}}
	secrets := filepath.Join(cfg.StateDir, "secrets")
	historical := []byte(`{"TOKEN":"historical-fixture-value"}`)
	historicalSum := sha256.Sum256(historical)
	historicalID := hex.EncodeToString(historicalSum[:])
	if err := os.MkdirAll(filepath.Join(secrets, "task-env"), 0700); err != nil {
		t.Fatal(err)
	}
	// Tampered historical blob must be rejected even if digest filename exists.
	if err := os.WriteFile(filepath.Join(secrets, "task-env", historicalID), []byte(`{"TOKEN":"tampered"}`), 0600); err != nil {
		t.Fatal(err)
	}
	request := json.RawMessage(`{"env_digest":"` + historicalID + `"}`)
	if _, err := server.loadTask(request); err == nil {
		t.Fatal("tampered historical plaintext task environment was accepted")
	}
	// Valid historical blob is verified by digest and transparently re-sealed to SAE1.
	if err := os.WriteFile(filepath.Join(secrets, "task-env", historicalID), historical, 0600); err != nil {
		t.Fatal(err)
	}
	decoded, err := server.loadTask(request)
	if err != nil || decoded.Env["TOKEN"] != "historical-fixture-value" {
		t.Fatal(decoded.Env, err)
	}
	path := filepath.Join(secrets, "task-env-v1", historicalID)
	sealed, err := os.ReadFile(path)
	if err != nil || bytes.Contains(sealed, []byte("historical-fixture-value")) {
		t.Fatal("historical environment material was not transparently sealed", err)
	}
	sealed[len(sealed)-1] ^= 1
	if err := os.WriteFile(path, sealed, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := server.loadTask(request); err == nil {
		t.Fatal("tampered encrypted environment was accepted")
	}
	fresh, err := server.storeEnv(map[string]string{"TOKEN": "new-fixture-value"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(secrets, "task-env", fresh)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("new environment left a plaintext file", err)
	}
	key, err := os.Stat(filepath.Join(secrets, "task-env-key-v1"))
	if err != nil || key.Mode().Perm() != 0600 {
		t.Fatal("task environment key permissions", err)
	}
}
