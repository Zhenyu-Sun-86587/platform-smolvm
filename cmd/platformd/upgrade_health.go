package main

import (
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	upgradeWatchMask      = syscall.IN_DELETE | syscall.IN_MOVED_FROM | syscall.IN_DELETE_SELF | syscall.IN_MOVE_SELF
	upgradeInvalidateMask = syscall.IN_DELETE_SELF | syscall.IN_MOVE_SELF | syscall.IN_IGNORED | syscall.IN_UNMOUNT | syscall.IN_Q_OVERFLOW
	upgradeRecheckWatch   = 2 * time.Second
	upgradeRecheckDegrade = 250 * time.Millisecond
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

func inotifyHasInvalidation(buf []byte) bool {
	const headerSize = 16
	for off := 0; off+headerSize <= len(buf); {
		mask := binary.NativeEndian.Uint32(buf[off+4 : off+8])
		nameLen := int(binary.NativeEndian.Uint32(buf[off+12 : off+16]))
		if mask&upgradeInvalidateMask != 0 {
			return true
		}
		step := headerSize + nameLen
		if step <= 0 || off+step > len(buf) {
			return true
		}
		off += step
	}
	return false
}

func (h *upgradeHealth) await(ctx context.Context, failed <-chan error) error {
	if !h.pending.Load() {
		return nil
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
		return err
	}

	dir := filepath.Dir(h.path)
	var (
		watchFile      *os.File
		watchFD        = -1
		watchWD        = -1
		events         <-chan struct{}
		readErr        <-chan error
		reattachNeeded atomic.Bool
		done           chan struct{}
	)
	reattach := func() bool {
		if watchFD < 0 {
			return false
		}
		if watchWD >= 0 {
			_, _ = syscall.InotifyRmWatch(watchFD, uint32(watchWD))
			watchWD = -1
		}
		wd, err := syscall.InotifyAddWatch(watchFD, dir, upgradeWatchMask)
		if err != nil {
			return false
		}
		watchWD = wd
		return true
	}

	if fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK); err == nil {
		watchFD = fd
		watchFile = os.NewFile(uintptr(fd), "upgrade-health-inotify")
		evCh := make(chan struct{}, 1)
		errCh := make(chan error, 1)
		done = make(chan struct{})
		events = evCh
		readErr = errCh
		reattach()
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
					if inotifyHasInvalidation(buf[:n]) {
						reattachNeeded.Store(true)
					}
					select {
					case evCh <- struct{}{}:
					default:
					}
				}
				if err != nil {
					errCh <- err
					return
				}
			}
		}()
	}

	// Re-stat after establishing the watch so removals racing setup are never missed.
	if gone, err := checkGone(); gone || err != nil {
		return err
	}

	nextInterval := func() time.Duration {
		if watchFD >= 0 && watchWD >= 0 {
			return upgradeRecheckWatch
		}
		return upgradeRecheckDegrade
	}
	recheck := time.NewTimer(nextInterval())
	defer recheck.Stop()
	resetRecheck := func() {
		if !recheck.Stop() {
			select {
			case <-recheck.C:
			default:
			}
		}
		recheck.Reset(nextInterval())
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-failed:
			return err
		case <-readErr:
			// Switch to bounded re-stat checks rather than aborting startup on watcher failure.
			watchFD = -1
			watchWD = -1
			events = nil
			readErr = nil
			if gone, err := checkGone(); gone || err != nil {
				return err
			}
			resetRecheck()
		case <-events:
			if reattachNeeded.Swap(false) || watchWD < 0 {
				reattach()
			}
			if gone, err := checkGone(); gone || err != nil {
				return err
			}
			resetRecheck()
		case <-recheck.C:
			if watchFD >= 0 && (watchWD < 0 || reattachNeeded.Swap(false)) {
				reattach()
			}
			if gone, err := checkGone(); gone || err != nil {
				return err
			}
			resetRecheck()
		}
	}
}
