package maintenance

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/sealed"
)

func TestPlannedBackupRecoversComposioProjectSecrets(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	cfg := config.Defaults()
	cfg.StateDir = root
	cfg.Database.Path = filepath.Join(root, databaseName)
	cfg.Storage.KeyFile = filepath.Join(root, "secrets", "snapshot-signer")
	configPath := filepath.Join(root, "live.yaml")
	if err := os.WriteFile(configPath, []byte("version: 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(root, "backup-key")
	if err := os.WriteFile(keyPath, make([]byte, 32), 0600); err != nil {
		t.Fatal(err)
	}

	store, err := registry.Open(ctx, cfg.Database.Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.DB().ExecContext(ctx, `CREATE TABLE IF NOT EXISTS composio_project_secrets (
		name TEXT PRIMARY KEY, secret_ref TEXT NOT NULL, version INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	secrets := sealed.New(root)
	want := map[string]string{"api_key": "fixture-project-key", "webhook_secret": "fixture-signing-secret"}
	for name, value := range want {
		ref, err := secrets.PutVersion(2, []byte(value))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.DB().ExecContext(ctx,
			`INSERT INTO composio_project_secrets(name, secret_ref, version) VALUES (?, ?, ?)`,
			name, ref.SecretRef, ref.Version); err != nil {
			t.Fatal(err)
		}
	}
	dangling, err := secrets.PutVersion(1, []byte("unreferenced-fixture"))
	if err != nil {
		t.Fatal(err)
	}

	plan := BackupPlan{ID: "backup_composio", Scope: config.BackupPortable, RecoveryKeyFile: keyPath}
	archive := filepath.Join(root, plan.ID)
	if _, err := CreatePlannedBackup(ctx, cfg, configPath, archive, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyPlannedBackup(ctx, cfg, archive, keyPath); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := SetMaintenance(ctx, cfg, true, "Composio recovery fixture"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "secrets"), filepath.Join(root, "former-secrets")); err != nil {
		t.Fatal(err)
	}
	if _, err := RestorePlannedBackup(ctx, cfg, configPath, archive, filepath.Join(root, "rollback"), keyPath); err != nil {
		t.Fatal(err)
	}

	restored, err := registry.Open(ctx, cfg.Database.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	for name, value := range want {
		var ref sealed.Ref
		if err := restored.ReadDB().QueryRowContext(ctx,
			`SELECT secret_ref, version FROM composio_project_secrets WHERE name = ?`, name).
			Scan(&ref.SecretRef, &ref.Version); err != nil {
			t.Fatal(err)
		}
		raw, err := secrets.Open(ref)
		if err != nil || string(raw) != value {
			t.Fatalf("credential %s was not recovered: %v", name, err)
		}
	}
	if _, err := secrets.Open(dangling); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unreferenced credential was included in backup: %v", err)
	}
}
