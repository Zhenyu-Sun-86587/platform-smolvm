package snapshots

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"sandbox-platform/internal/storage"
)

const StandaloneReaderID = "standalone:1.37.1:amd64:v1"

func StandaloneBundleDigest() string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(StandaloneReaderID)))
}

func (c *Catalog) verifyPortableDirectory(ctx context.Context, item Snapshot, dir string) error {
	artifact, err := verifyDirectory(ctx, dir, c.Trust)
	if errors.Is(err, os.ErrNotExist) {
		return errors.Join(storage.ErrMissing, err)
	}
	if err != nil {
		return errors.Join(storage.ErrDigest, err)
	}
	if artifact.Manifest.Digest != item.Hash || artifact.Manifest.Size != item.Size || !bytes.Equal(artifact.Raw, item.Manifest) {
		return storage.ErrConflict
	}
	return nil
}

func (c *Catalog) ArchivePortable(ctx context.Context, item Snapshot, progress storage.Progress) (storage.Commit, error) {
	dir := filepath.Join(c.Root, item.ID)
	if err := c.verifyPortableDirectory(ctx, item, dir); err != nil {
		return storage.Commit{}, err
	}
	members, err := storage.ScanMembers(ctx, dir, []string{ManifestFile, SignatureFile, CheckpointFile})
	if err != nil {
		return storage.Commit{}, err
	}
	manifest, err := storage.NewManifest(StandaloneBundleDigest(), StandaloneReaderID, nil, members)
	if err != nil {
		return storage.Commit{}, err
	}
	return c.ArchiveProvider.UploadClosure(ctx, manifest, storage.DirectorySource(dir), progress)
}

func (c *Catalog) EnsurePortableLocal(ctx context.Context, item Snapshot, destination string, progress storage.Progress) error {
	if item.ReaderID != StandaloneReaderID || item.BundleDigest != StandaloneBundleDigest() {
		return storage.ErrIncompatible
	}
	_, err := c.ArchiveProvider.EnsureLocal(ctx, item.Ref, destination, func(dir string) error {
		return c.verifyPortableDirectory(ctx, item, dir)
	}, progress)
	return err
}
