package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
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
