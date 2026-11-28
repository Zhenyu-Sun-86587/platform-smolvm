package accounts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"time"

	"sandbox-platform/internal/registry"
)

type LoginOwner struct {
	PrincipalID, CredentialID, ControlEpoch string
}

type Login struct {
	ID        string    `json:"login_id"`
	URL       string    `json:"authorization_url,omitempty"`
	Status    string    `json:"status"`
	AccountID string    `json:"account_id,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
}

type pendingLogin struct {
	Login
	owner    LoginOwner
	state    [32]byte
	verifier string
	account  string
	expected int64
	in       Mutation
}

func loginRandom() (string, error) {
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(random[:]), nil
}

func (s *Service) BeginGitHubLogin(ctx context.Context, owner LoginOwner, account string, expected int64, in Mutation) (Login, error) {
	if s.github == nil {
		return Login{}, ErrPrerequisite
	}
	if in.Token != "" || in.ExpiresAt != nil {
		return Login{}, registry.ErrInvalid
	}
	if account != "" {
		m, err := s.Get(ctx, Git, "github", account)
		if err != nil {
			return Login{}, err
		}
		if m.AuthType != OAuth {
			return Login{}, ErrUnsupported
		}
		if m.Revision != expected {
			return Login{}, registry.ErrRevision
		}
		if in.Alias == "" {
			if in.CommitName != "" || in.CommitEmail != "" {
				return Login{}, registry.ErrInvalid
			}
			in.Alias, in.CommitName, in.CommitEmail = m.Alias, m.CommitName, m.CommitEmail
		}
	} else if expected != 0 {
		return Login{}, registry.ErrRevision
	}
	if err := in.validate(Git, false); err != nil {
		return Login{}, err
	}
	state, err := loginRandom()
	if err != nil {
		return Login{}, err
	}
	verifier, err := loginRandom()
	if err != nil {
		return Login{}, err
	}
	id, err := registry.NewID("login_")
	if err != nil {
		return Login{}, err
	}
	challenge := sha256.Sum256([]byte(verifier))
	start, err := s.github.start(state, base64.RawURLEncoding.EncodeToString(challenge[:]))
	if err != nil {
		return Login{}, err
	}
	now := time.Now()
	login := Login{ID: id, URL: start, Status: "pending", ExpiresAt: now.Add(10 * time.Minute).UTC()}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, log := range s.logins {
		if !log.ExpiresAt.After(now) {
			delete(s.logins, id)
		}
	}
	if len(s.logins) >= 128 {
		return Login{}, ErrUnavailable
	}
	log := &pendingLogin{Login: login, owner: owner, state: sha256.Sum256([]byte(state)),
		verifier: verifier, account: account, expected: expected, in: in}
	s.logins[id] = log
	return login, nil
}

func (s *Service) GitHubLogin(id string, owner LoginOwner) (Login, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	log := s.logins[id]
	if log == nil || log.owner.PrincipalID != owner.PrincipalID {
		return Login{}, registry.ErrNotFound
	}
	if !log.ExpiresAt.After(time.Now()) {
		return Login{ID: id, Status: "expired", ExpiresAt: log.ExpiresAt}, nil
	}
	result := log.Login
	if owner != log.owner {
		result.URL = ""
	}
	return result, nil
}

func (s *Service) CompleteGitHubLogin(ctx context.Context, state, code string, authorize func(context.Context, *sql.Tx, LoginOwner) error) error {
	if s.github == nil || len(state) != 43 || !validLine(code, 512) {
		return registry.ErrInvalid
	}
	digest := sha256.Sum256([]byte(state))
	s.mu.Lock()
	var log *pendingLogin
	for _, pending := range s.logins {
		if pending.state == digest && pending.Status == "pending" && pending.ExpiresAt.After(time.Now()) {
			log = pending
			log.Status = "exchanging"
			break
		}
	}
	s.mu.Unlock()
	if log == nil {
		return registry.ErrNotFound
	}
	// A state is consumed even if the owner cancels or the provider rejects it.
	status, account := "failed", ""
	defer func() {
		s.mu.Lock()
		log.Status, log.AccountID, log.verifier, log.URL = status, account, "", ""
		s.mu.Unlock()
	}()
	if code == "" {
		status = "cancelled"
		return nil
	}
	if authorize == nil {
		return registry.ErrInvalid
	}
	if err := authorize(ctx, nil, log.owner); err != nil {
		return err
	}
	grant, err := s.github.exchange(ctx, code, log.verifier)
	if errors.Is(err, ErrReauth) {
		status = "reauth_required"
	}
	if err != nil {
		return err
	}
	tx, err := s.db.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := authorize(ctx, tx, log.owner); err != nil {
		return err
	}
	m, err := s.saveTx(ctx, tx, Git, "github", log.account, OAuth, log.expected, log.in, &grant)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	status, account = "complete", m.ID
	return nil
}
