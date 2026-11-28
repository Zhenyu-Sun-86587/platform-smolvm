package maintenance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// VerifyDeployCatalog checks the activated role's schema without running
// migrations. The service that owns the catalog performs its normal migration.
func VerifyDeployCatalog(ctx context.Context, path string, want int) error {
	db, err := openBackupDB(path)
	if err != nil {
		return err
	}
	defer db.Close()
	return verifyDeployCatalogDB(ctx, db, want)
}

func verifyDeployCatalogDB(ctx context.Context, db *sql.DB, want int) error {
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version != want {
		return fmt.Errorf("catalog schema is %d; expected %d", version, want)
	}
	return nil
}

// BackupDeployCatalog publishes a separate, private SQLite snapshot after the
// role has stopped and before a new binary can migrate its schema. Retrying
// validates the already-published snapshot, leaving the original intact.
func BackupDeployCatalog(ctx context.Context, path, output string, version int) error {
	backupFile := "catalog.sqlite"
	verify := func(path string) error {
		db, err := openStandaloneDB(path)
		if err != nil {
			return err
		}
		defer db.Close()
		if err := verifyDeployCatalogDB(ctx, db, version); err != nil {
			return err
		}
		var result string
		if err := db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&result); err != nil {
			return err
		}
		if result != "ok" {
			return errors.New("backup catalog failed SQLite quick_check")
		}
		return nil
	}
	if info, err := os.Lstat(output); err == nil {
		if !info.IsDir() || info.Mode().Perm() != 0o700 {
			return errors.New("catalog backup path contains a foreign entry")
		}
		return verify(filepath.Join(output, backupFile))
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	src, err := openBackupDB(path)
	if err != nil {
		return err
	}
	defer src.Close()
	if err := verifyDeployCatalogDB(ctx, src, version); err != nil {
		return err
	}
	parent := filepath.Dir(output)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".catalog-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	dest := filepath.Join(stage, backupFile)
	if err := onlineCopy(ctx, dest, src); err != nil {
		return err
	}
	if err := verify(dest); err != nil {
		return err
	}
	if err := syncDeployBackup(stage); err != nil {
		return err
	}
	if err := os.Rename(stage, output); err != nil {
		return err
	}
	return syncDeployBackup(parent)
}

func syncDeployBackup(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
