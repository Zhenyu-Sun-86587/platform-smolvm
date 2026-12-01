package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"testing"

	"sandbox-platform/internal/runtime/workerclient"
)

type pinnedWorker struct {
	id        string
	manifest  []byte
	members   map[string][]byte
	releaseID string
}

func (w *pinnedWorker) BackupManifest(_ context.Context, selection workerclient.BackupSelection) (io.ReadCloser, string, error) {
	if selection.ID != w.id || !selection.RequireMemberDigests {
		return nil, "", ErrConflict
	}
	return io.NopCloser(bytes.NewReader(w.manifest)), digest(w.manifest), nil
}

func (w *pinnedWorker) BackupMember(_ context.Context, id, name string) (io.ReadCloser, int64, error) {
	if id != w.id || w.releaseID == id {
		return nil, 0, ErrConflict
	}
	data, exists := w.members[name]
	if !exists {
		return nil, 0, ErrMissing
	}
	return io.NopCloser(bytes.NewReader(data)), int64(len(data)), nil
}

func (w *pinnedWorker) ReleaseBackup(_ context.Context, id string) error {
	w.releaseID = id
	return nil
}

func TestPinClosureUsesVerifiedWorkerReceipt(t *testing.T) {
	ctx := context.Background()
	bundle := digest([]byte("runtime bundle"))
	capture := digest([]byte("capture manifest"))
	selection := workerclient.BackupSelection{
		ID: "native-transfer", Reader: "reader:runtime",
		Captures: []workerclient.BackupCapture{{CaptureID: "capture", OperationID: "commit", ManifestDigest: capture}},
	}
	worker := &pinnedWorker{
		id: selection.ID, members: map[string][]byte{
			"blocks/root/data":       []byte("root"),
			"blocks/volume/data":     []byte("volume"),
			"statepoints/point/ram":  []byte("ram"),
			"statepoints/point/meta": []byte("point"),
		},
	}
	sizes := make(map[string]int64)
	digests := make(map[string]string)
	for name, content := range worker.members {
		sizes[name], digests[name] = int64(len(content)), digest(content)
	}
	receipt := map[string]any{
		"schema": "NativeBackupClosure/1", "backup_id": selection.ID,
		"bundle_digest": bundle, "state_reader_id": selection.Reader,
		"members": sizes,
		"captures": []any{map[string]any{
			"point": map[string]any{
				"capture_id": "capture", "representation_id": "point", "disk_generations": []string{"volume", "root"},
			},
			"commit_id": "commit", "manifest_digest": capture,
		}},
	}
	closure, _ := json.Marshal(receipt)
	worker.manifest, _ = json.Marshal(transferManifest{Schema: "NativeBackupTransfer/1", Closure: string(closure), Digests: digests})
	pinned, err := PinClosure(ctx, worker, selection, bundle)
	if err != nil {
		t.Fatal(err)
	}
	if pinned.WorkerManifestDigest != digest(closure) ||
		!reflect.DeepEqual(pinned.Manifest.DiskGenerations, []string{"root", "volume"}) {
		t.Fatalf("pin = %+v", pinned)
	}
	in, err := pinned.OpenMember(ctx, "statepoints/point/ram")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(in)
	if err := errors.Join(err, in.Close()); err != nil || string(data) != "ram" {
		t.Fatalf("RAM = %q, %v", data, err)
	}
	if err := pinned.ReleasePin(ctx); err != nil || worker.releaseID != selection.ID {
		t.Fatalf("Worker pin release = %q, %v", worker.releaseID, err)
	}

	changed := selection
	changed.Reader = "changed-reader"
	if _, err := PinClosure(ctx, worker, changed, bundle); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("Worker reader mismatch = %v", err)
	}
	// A held cut has one authenticated document, and the backup and Live
	// readers must each reject the other document even when its SHA is valid.
	backup := worker.manifest
	receipt["schema"] = "LiveMigrationCut/1"
	receipt["member_digests"] = digests
	cut, _ := json.Marshal(receipt)
	openCut := func(data []byte, sha string) (*WorkerClosure, error) {
		return ReadWorkerClosure(ctx, io.NopCloser(bytes.NewReader(data)), sha, selection, bundle, "LiveMigrationCut/1", nil)
	}
	if got, err := openCut(cut, digest(cut)); err != nil || got.WorkerManifestDigest != digest(cut) {
		t.Fatalf("held cut = %v, %v", got, err)
	}
	if _, err := openCut(backup, digest(backup)); err == nil {
		t.Fatal("held cut accepted backup envelope")
	}
	if _, err := openCut(cut, digest(backup)); !errors.Is(err, ErrDigest) {
		t.Fatalf("held cut accepted wrong SHA: %v", err)
	}
	worker.manifest = cut
	if _, err := PinClosure(ctx, worker, selection, bundle); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("backup accepted held Live cut: %v", err)
	}
	worker.manifest = closure
	if _, err := PinClosure(ctx, worker, selection, bundle); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("legacy Worker without digest set = %v", err)
	}
}
