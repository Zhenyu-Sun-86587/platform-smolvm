package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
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
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return err
	}
	watchFile := os.NewFile(uintptr(fd), "upgrade-health-inotify")
	if _, err := syscall.InotifyAddWatch(fd, filepath.Dir(h.path), syscall.IN_DELETE|syscall.IN_MOVED_FROM|syscall.IN_DELETE_SELF|syscall.IN_MOVE_SELF); err != nil {
		_ = watchFile.Close()
		return err
	}
	checkGone := func() (bool, error) {
		_, err := os.Stat(h.path)
		if errors.Is(err, os.ErrNotExist) {
			h.pending.Store(false)
			return true, nil
		}
		return false, err
	}
	if gone, err := checkGone(); gone || err != nil {
		_ = watchFile.Close()
		return err
	}

	events := make(chan struct{}, 1)
	readErr := make(chan error, 1)
	done := make(chan struct{})
	defer func() {
		_ = watchFile.Close()
		<-done
	}()
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			n, err := watchFile.Read(buf)
			if n > 0 {
				select {
				case events <- struct{}{}:
				default:
				}
			}
			if err != nil {
				readErr <- err
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-failed:
			return err
		case err := <-readErr:
			if gone, statErr := checkGone(); gone || statErr != nil {
				return statErr
			}
			return err
		case <-events:
			if gone, err := checkGone(); gone || err != nil {
				return err
			}
		}
	}
}
