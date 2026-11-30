package managedoverlay

import (
	"context"
	"slices"
	"sync"
	"time"
)

const maxConsecutiveTransfers = 3

type publicationWaiter struct {
	ready    chan struct{}
	enqueued time.Time
	transfer bool
}

// The scheduler gives a waiting transfer priority over ordinary refreshes.
// A waiting refresh advances after three transfers or one refresh interval.
type publicationScheduler struct {
	mu            sync.Mutex
	active        bool
	transferBurst int
	waiters       []*publicationWaiter
}

func (s *publicationScheduler) lock(ctx context.Context, transfer bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	waiter := &publicationWaiter{ready: make(chan struct{}), enqueued: time.Now(), transfer: transfer}
	s.mu.Lock()
	s.waiters = append(s.waiters, waiter)
	s.schedule()
	s.mu.Unlock()
	select {
	case <-waiter.ready:
		if err := ctx.Err(); err != nil {
			s.unlock()
			return err
		}
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		select {
		case <-waiter.ready:
			s.active = false
		default:
			s.waiters = slices.DeleteFunc(s.waiters, func(w *publicationWaiter) bool { return w == waiter })
		}
		s.schedule()
		s.mu.Unlock()
		return ctx.Err()
	}
}

func (s *publicationScheduler) unlock() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = false
	s.schedule()
}

func (s *publicationScheduler) schedule() {
	if s.active || len(s.waiters) == 0 {
		return
	}
	transfer := slices.IndexFunc(s.waiters, func(w *publicationWaiter) bool { return w.transfer })
	refresh := slices.IndexFunc(s.waiters, func(w *publicationWaiter) bool { return !w.transfer })
	i := refresh
	if transfer >= 0 && (refresh < 0 || s.transferBurst < maxConsecutiveTransfers &&
		time.Since(s.waiters[refresh].enqueued) < refreshInterval) {
		i = transfer
	}
	next := s.waiters[i]
	s.waiters = slices.Delete(s.waiters, i, i+1)
	s.active = true
	if next.transfer {
		s.transferBurst = min(s.transferBurst+1, maxConsecutiveTransfers)
	} else {
		s.transferBurst = 0
	}
	close(next.ready)
}
