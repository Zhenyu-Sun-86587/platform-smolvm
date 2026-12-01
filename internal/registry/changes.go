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
	for {
		changed, release := s.Watch(key)
		done, err := read()
		if !done && err == nil {
			select {
			case <-ctx.Done():
				err = ctx.Err()
			case <-changed:
			}
		}
		release()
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

func (s *Store) OnOperationCommitted(run func(string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onOperation = run
}
