package storage

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"sandbox-platform/internal/runtime/workerclient"
)

// RecoverBucketDisks reconstructs the exact last remote disk set in a fresh
// Worker catalog. The resulting immutable roots are pinned under attempt.
func (p *Provider) RecoverBucketDisks(ctx context.Context, ref Ref, target BucketWorker, attempt string) (workerclient.DiskClosureReceipt, error) {
	if !validID(attempt) || target.Client.Bundle != ref.BundleDigest || target.Reader != ref.ReaderID ||
		target.LoadManifest == nil || len(ref.DiskGenerations) == 0 {
		return workerclient.DiskClosureReceipt{}, ErrInvalid
	}
	bundle, err := target.LoadManifest()
	if err != nil {
		return workerclient.DiskClosureReceipt{}, err
	}
	parent, err := os.MkdirTemp(p.stageDir, ".bucket-recovery-")
	if err != nil {
		return workerclient.DiskClosureReceipt{}, err
	}
	defer os.RemoveAll(parent)
	destination := filepath.Join(parent, "closure")
	manifest, err := p.EnsureLocal(ctx, ref, destination, nil, nil)
	if err != nil {
		return workerclient.DiskClosureReceipt{}, err
	}
	native, found := manifest.Members[WorkerManifestFile]
	if !found {
		return workerclient.DiskClosureReceipt{}, ErrMissing
	}
	for name := range manifest.Members {
		if name == WorkerManifestFile {
			continue
		}
		id, prefix := strings.CutPrefix(name, "blocks/")
		id, suffix := strings.CutSuffix(id, "/data")
		if !prefix || !suffix || !validID(id) {
			return workerclient.DiskClosureReceipt{}, ErrIncompatible
		}
	}
	directory, err := os.Open(destination)
	if err != nil {
		return workerclient.DiskClosureReceipt{}, err
	}
	defer directory.Close()
	return target.Client.ImportImmutableClosure(ctx, workerclient.DiskClosureImport{
		ID: attempt, ClosureDigest: ref.ClosureDigest, ReaderID: ref.ReaderID, GenerationIDs: ref.DiskGenerations,
		WorkerManifestDigest: native.Digest, BundleManifest: bundle,
	}, directory)
}
