package nodegateway

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/sys/unix"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
)

type nodeState struct {
	Authority nodeproto.Authority
	Identity  string
	Gate      nodeproto.Gate
}

type NodeState struct {
	mu    sync.RWMutex
	lock  *os.File
	path  string
	saved nodeState
}

func OpenState(dir string, authority nodeproto.Authority) (*NodeState, error) {
	return openState(dir, authority, false)
}

func openState(dir string, authority nodeproto.Authority, existing bool) (_ *NodeState, err error) {
	if !authority.Valid() || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return nil, rt.ErrInvalid
	}
	if !existing {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return nil, errors.New("Node state directory must be private and owned by the Node account")
	}
	lockPath := filepath.Join(dir, "node.lock")
	fd, err := unix.Open(lockPath, unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	s := &NodeState{lock: os.NewFile(uintptr(fd), lockPath), path: filepath.Join(dir, "node.json")}
	defer func() {
		if err != nil {
			_ = s.Close()
		}
	}()
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(s.path)
	if err == nil {
		if err := json.Unmarshal(raw, &s.saved); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	} else {
		s.saved, err = legacyState(filepath.Join(dir, "journal.db"))
		if errors.Is(err, os.ErrNotExist) && !existing {
			var entropy [32]byte
			if _, err := rand.Read(entropy[:]); err != nil {
				return nil, err
			}
			s.saved = nodeState{authority, "journal-" + hex.EncodeToString(entropy[:]),
				nodeproto.Gate{Mode: nodeproto.GateActive, Revision: 1, Coverage: nodeproto.KnownOnly}}
		} else if err != nil {
			return nil, err
		}
		if s.saved.Authority == authority && validState(s.saved) {
			if err := s.persist(s.saved); err != nil {
				return nil, err
			}
		}
	}
	if s.saved.Authority != authority || !validState(s.saved) {
		return nil, errors.New("Node state is invalid or differs from the configured authority")
	}
	return s, nil
}

// Transfer only enrollment and maintenance information on the first upgrade.
func legacyState(path string) (state nodeState, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return state, err
	}
	if !info.Mode().IsRegular() {
		return state, rt.ErrInvalid
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_query_only=true"}
	db, err := sql.Open("sqlite3", dsn.String())
	if err != nil {
		return state, err
	}
	defer db.Close()
	var authority []byte
	state.Gate.Coverage = nodeproto.KnownOnly
	err = db.QueryRow(`SELECT a.value,j.value,e.mode,e.revision FROM authority a,journal_identity j,entrance e
		WHERE a.id=1 AND j.id=1 AND e.id=1`).Scan(&authority, &state.Identity, &state.Gate.Mode, &state.Gate.Revision)
	if err != nil {
		return state, err
	}
	return state, json.Unmarshal(authority, &state.Authority)
}

func validState(state nodeState) bool {
	return nodeproto.ValidJournalID(state.Identity) && state.Gate.Revision > 0 && state.Gate.Coverage == nodeproto.KnownOnly &&
		(state.Gate.Mode == nodeproto.GateActive || state.Gate.Mode == nodeproto.GateCordoned || state.Gate.Mode == nodeproto.GateDraining)
}

func (s *NodeState) persist(state nodeState) error {
	dir, err := os.Open(filepath.Dir(s.path))
	if err != nil {
		return err
	}
	defer dir.Close()
	f, err := os.CreateTemp(dir.Name(), ".node-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(state)
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), s.path); err != nil {
		return err
	}
	s.saved = state
	return dir.Sync()
}

func (s *NodeState) Close() error { return s.lock.Close() }

func (s *NodeState) ID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.saved.Identity
}

func ReadStateID(dir string, authority nodeproto.Authority) (string, error) {
	s, err := openState(dir, authority, true)
	if err != nil {
		return "", err
	}
	return s.ID(), s.Close()
}

func RebindState(dir string, previous, next nodeproto.Authority) error {
	if !previous.Valid() || !next.Valid() || next.WorkerID != previous.WorkerID ||
		next.EnrollmentGeneration <= previous.EnrollmentGeneration {
		return errors.New("rebind requires a newer enrollment generation for the same Worker")
	}
	recovering := next.ControllerID != previous.ControllerID || next.ControlEpoch != previous.ControlEpoch
	if !recovering && next.EnrollmentGeneration != previous.EnrollmentGeneration+1 {
		return errors.New("certificate rotation must advance enrollment by exactly one generation")
	}
	s, err := openState(dir, previous, true)
	if err != nil {
		return err
	}
	defer s.Close()
	state := s.saved
	state.Authority = next
	if recovering {
		if state.Gate.Revision == math.MaxInt64 {
			return rt.ErrConflict
		}
		state.Gate.Mode, state.Gate.Revision = nodeproto.GateDraining, state.Gate.Revision+1
	}
	return s.persist(state)
}

func (s *NodeState) gate() nodeproto.Gate {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.saved.Gate
}

func (s *NodeState) allows(active, blockedByDrain bool) error {
	gate := s.gate()
	if (active && gate.Mode != nodeproto.GateActive) || (blockedByDrain && gate.Mode == nodeproto.GateDraining) {
		return &nodeproto.Failure{Code: nodeproto.CodeGateClosed}
	}
	return nil
}

func (s *NodeState) setGate(_ context.Context, request nodeproto.SetGate) (nodeproto.Gate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.saved
	if request.ExpectedRevision < 1 || request.ExpectedRevision >= math.MaxInt64 ||
		request.RestrictOnly && request.Mode == nodeproto.GateActive {
		return nodeproto.Gate{}, rt.ErrInvalid
	}
	if next.Gate.Revision != request.ExpectedRevision {
		return nodeproto.Gate{}, rt.ErrConflict
	}
	if next.Gate.Mode == request.Mode || request.RestrictOnly && next.Gate.Mode == nodeproto.GateDraining {
		return next.Gate, nil
	}
	next.Gate.Mode, next.Gate.Revision = request.Mode, next.Gate.Revision+1
	if !validState(next) {
		return nodeproto.Gate{}, rt.ErrInvalid
	}
	return next.Gate, s.persist(next)
}
