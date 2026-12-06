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

func TestTaskEnvironmentSecretRejectsLegacyPlaintextAndDetectsTampering(t *testing.T) {
	cfg := config.Defaults()
	cfg.StateDir = t.TempDir()
	server := &Server{Engine: &lifecycle.Engine{Config: cfg}}
	secrets := filepath.Join(cfg.StateDir, "secrets")
	legacy := []byte(`{"TOKEN":"historical-fixture-value"}`)
	legacySum := sha256.Sum256(legacy)
	legacyID := hex.EncodeToString(legacySum[:])
	if err := os.MkdirAll(filepath.Join(secrets, "task-env"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secrets, "task-env", legacyID), legacy, 0600); err != nil {
		t.Fatal(err)
	}
	request := json.RawMessage(`{"env_digest":"` + legacyID + `"}`)
	if _, err := server.loadTask(request); err == nil {
		t.Fatal("legacy plaintext task environment was unexpectedly accepted")
	}
	id, err := server.storeEnv(map[string]string{"TOKEN": "sealed-fixture-value"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(secrets, "task-env-v1", id)
	sealed, err := os.ReadFile(path)
	if err != nil || bytes.Contains(sealed, []byte("sealed-fixture-value")) {
		t.Fatal("new environment material was not encrypted", err)
	}
	decoded, err := server.loadTask(json.RawMessage(`{"env_digest":"` + id + `"}`))
	if err != nil || decoded.Env["TOKEN"] != "sealed-fixture-value" {
		t.Fatal(decoded.Env, err)
	}
	sealed[len(sealed)-1] ^= 1
	if err := os.WriteFile(path, sealed, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := server.loadTask(json.RawMessage(`{"env_digest":"` + id + `"}`)); err == nil {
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
