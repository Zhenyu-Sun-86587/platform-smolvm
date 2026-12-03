package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// During rollback-capable verification only login and controller/Worker health
// reads are served. Reconciliation and warm launches start after commit.
type upgradeHealth struct {
	path    string
	pending atomic.Bool
	next    http.Handler
}

func newUpgradeHealth(path string, next http.Handler) (*upgradeHealth, error) {
	h := &upgradeHealth{path: path, next: next}
	_, err := os.Stat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	h.pending.Store(err == nil)
	return h, nil
}

func (h *upgradeHealth) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	worker, workerPath := strings.CutPrefix(r.URL.Path, "/v1/workers/")
	login := r.Method == http.MethodPost && r.URL.Path == "/v1/auth/login"
	status := r.Method == http.MethodGet && (r.URL.Path == "/v1/control" ||
		(workerPath && worker != "" && !strings.Contains(worker, "/")))
	if h.pending.Load() && !login && !status {
		http.Error(w, "verifying runtime upgrade", http.StatusServiceUnavailable)
		return
	}
	h.next.ServeHTTP(w, r)
}

func (h *upgradeHealth) await(ctx context.Context, failed <-chan error) error {
	if !h.pending.Load() {
		return nil
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-failed:
			return err
		case <-ticker.C:
			_, err := os.Stat(h.path)
			if errors.Is(err, os.ErrNotExist) {
				h.pending.Store(false)
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
}
