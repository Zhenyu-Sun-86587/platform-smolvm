package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureLocalVerifiesBeforePublishAndReusesMembers(t *testing.T) {
	ctx := context.Background()
	provider, silo := startSilo(t)
	destination := filepath.Join(t.TempDir(), "destination")
	name := "blocks/disk/data"
	image := make([]byte, 1<<20)
	image[0] = 33
	workerManifest := []byte("worker manifest")
	manifest, err := NewManifest(digest([]byte("bundle")), "reader:fixture", []string{"disk"}, map[string]Member{
		name:               {Bytes: int64(len(image)), Digest: digest(image)},
		WorkerManifestFile: {Bytes: int64(len(workerManifest)), Digest: digest(workerManifest)},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := manifest.encode()
	if err != nil {
		t.Fatal(err)
	}
	ref := manifest.reference(digest(raw))
	key := objectKey(manifest.Members[name].Digest)
	workerKey := objectKey(manifest.Members[WorkerManifestFile].Digest)
	silo.mu.Lock()
	silo.objects[manifestKey(ref.ClosureDigest)] = raw
	silo.objects[workerKey] = workerManifest
	silo.objects[key] = make([]byte, len(image))
	silo.mu.Unlock()
	if _, err := provider.EnsureLocal(ctx, ref, destination, nil, nil); !errors.Is(err, ErrDigest) {
		t.Fatalf("expected digest failure, got %v", err)
	}
	if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unverified stage was published: %v", err)
	}
	silo.mu.Lock()
	silo.objects[key] = image
	silo.mu.Unlock()
	var verified string
	verify := func(directory string) error {
		verified = directory
		data, err := os.ReadFile(filepath.Join(directory, name))
		if err == nil && digest(data) != digest(image) {
			return ErrDigest
		}
		return err
	}
	if _, err := provider.EnsureLocal(ctx, ref, destination, verify, nil); err != nil {
		t.Fatal(err)
	}
	if verified == destination || verified == "" {
		t.Fatalf("reader verification ran outside the unpublished stage: %q", verified)
	}
	silo.mu.Lock()
	delete(silo.objects, key)
	delete(silo.objects, workerKey)
	silo.mu.Unlock()
	if _, err := provider.EnsureLocal(ctx, ref, destination, verify, nil); err != nil {
		t.Fatal(err)
	}
	if verified != destination {
		t.Fatalf("retry failed to verify and reuse the published image: %q", verified)
	}
}
