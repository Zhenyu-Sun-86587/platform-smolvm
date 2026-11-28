package sealed

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestSealedStoreConcurrentInitializationAndReferenceAuthentication(t *testing.T) {
	state := t.TempDir()
	store := New(state)
	value := []byte("fixture-not-persisted-in-clear")
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			ref, err := store.PutVersion(3, value)
			if err != nil {
				t.Error(err)
				return
			}
			raw, err := New(state).Open(ref)
			if err != nil || !bytes.Equal(raw, value) {
				t.Error("reference failed round trip", err)
			}
			file := filepath.Join(state, "secrets", BlobDir, ref.SecretRef)
			disk, err := os.ReadFile(file)
			if err != nil || bytes.Contains(disk, value) {
				t.Error("blob is not sealed", err)
			}
			ref.Version++
			if _, err := store.Open(ref); !errors.Is(err, ErrIntegrity) {
				t.Error("mismatched version did not fail authentication", err)
			}
		})
	}
	group.Wait()
	first, err := store.Fingerprint(value)
	if err != nil {
		t.Fatal(err)
	}
	repeated, err := New(state).Fingerprint(value)
	if err != nil || repeated != first {
		t.Fatal("fingerprint changed across reopen", err)
	}
	other, err := New(t.TempDir()).Fingerprint(value)
	if err != nil || other == first {
		t.Fatal("fingerprint is not installation-specific", err)
	}
}
