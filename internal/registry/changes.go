package registry

import "context"

type topic struct {
	done chan struct{}
	refs int
}

// Watch precedes the durable read. The last departing reader releases the key.
func (s *Store) Watch(key string) (<-chan struct{}, func()) {
	s.mu.Lock()
	t := s.topics[key]
	if t == nil {
		t = &topic{done: make(chan struct{})}
		s.topics[key] = t
	}
	t.refs++
	s.mu.Unlock()
	return t.done, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		t.refs--
		if t.refs == 0 && s.topics[key] == t {
			delete(s.topics, key)
		}
	}
}

func (s *Store) Until(ctx context.Context, key string, read func() (bool, error)) error {
	return s.until(ctx, key, false, read)
}

// UntilAuthorized also repeats a management read when credential or
// membership authority changes, even if the resource itself is still idle.
func (s *Store) UntilAuthorized(ctx context.Context, key string, read func() (bool, error)) error {
	return s.until(ctx, key, true, read)
}

func (s *Store) until(ctx context.Context, key string, authorization bool, read func() (bool, error)) error {
	for {
		changed, release := s.Watch(key)
		var authChanged <-chan struct{}
		var releaseAuth func()
		if authorization {
			authChanged, releaseAuth = s.Watch("authorization")
		}
		done, err := read()
		if !done && err == nil {
			select {
			case <-ctx.Done():
				err = ctx.Err()
			case <-changed:
			case <-authChanged:
			}
		}
		release()
		if releaseAuth != nil {
			releaseAuth()
		}
		if done || err != nil {
			return err
		}
	}
}

func (s *Store) signal(key string) {
	if t := s.topics[key]; t != nil {
		close(t.done)
		delete(s.topics, key)
	}
}

// Notify wakes active Watch subscribers for the given topic keys after a durable commit.
func (s *Store) Notify(keys ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, key := range keys {
		if key != "" {
			s.signal(key)
		}
	}
}

func (s *Store) OnOperationCommitted(run func(string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onOperation = run
}
