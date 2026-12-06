package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUpgradeAdmissionUntilVerified(t *testing.T) {
	path := filepath.Join(t.TempDir(), "platform.yaml.upgrade-pending")
	if err := os.WriteFile(path, nil, 0644); err != nil {
		t.Fatal(err)
	}
	h, err := newUpgradeHealth(path, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	if err != nil {
		t.Fatal(err)
	}
	check := func(method, path string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		if w.Code != want {
			t.Fatalf("%s %s got %d, want %d", method, path, w.Code, want)
		}
	}
	check("POST", "/v1/auth/login", 200)
	check("GET", "/v1/control", 200)
	check("GET", "/v1/workers/node", 200)
	check("POST", "/v1/machines", 503)
	check("GET", "/v1/workers/node/actions", 503)
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err = h.await(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	check("POST", "/v1/machines", 200)
}

func TestUpgradeAwaitEventDrivenRemovalAndCancel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "platform.yaml.upgrade-pending")
	if err := os.WriteFile(path, nil, 0644); err != nil {
		t.Fatal(err)
	}
	h, err := newUpgradeHealth(path, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- h.await(t.Context(), nil) }()
	time.Sleep(15 * time.Millisecond)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("await returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("await did not wake promptly after sentinel removal")
	}

	if err := os.WriteFile(path, nil, 0644); err != nil {
		t.Fatal(err)
	}
	h2, err := newUpgradeHealth(path, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := h2.await(ctx, nil); err != context.Canceled {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}

func TestUpgradeAwaitReattachesAcrossDirectoryReplacement(t *testing.T) {
	parent := t.TempDir()
	cfgDir := filepath.Join(parent, "cfg")
	if err := os.Mkdir(cfgDir, 0755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(cfgDir, "platform.yaml.upgrade-pending")
	if err := os.WriteFile(marker, nil, 0644); err != nil {
		t.Fatal(err)
	}
	h, err := newUpgradeHealth(marker, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- h.await(t.Context(), nil) }()
	time.Sleep(25 * time.Millisecond)

	// Simulate an atomic config directory replacement where the new directory
	// still carries the pending marker, then remove the marker in the new inode.
	replacement := filepath.Join(parent, "cfg-new")
	if err := os.Mkdir(replacement, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(replacement, "platform.yaml.upgrade-pending"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(cfgDir, filepath.Join(parent, "cfg-old")); err != nil {
		t.Fatal(err)
	}
	// Directory is briefly absent between the two renames; gate MUST remain closed.
	time.Sleep(40 * time.Millisecond)
	if !h.pending.Load() {
		t.Fatal("upgrade gate opened prematurely while config directory was transiently absent")
	}
	if err := os.Rename(replacement, cfgDir); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	if !h.pending.Load() {
		t.Fatal("upgrade gate opened while replacement directory still held marker")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("await returned error after directory swap: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("await stayed stuck after config directory replacement and marker removal")
	}
}
