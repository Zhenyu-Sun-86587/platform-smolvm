package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"time"

	"sandbox-platform/internal/registry"
)

type refreshCall struct {
	done chan struct{}
	m    Metadata
	err  error
}

// Open resolves the account for a named consumption boundary. Guest mode
// returns no centrally managed credential.
func (s *Service) Open(ctx context.Context, c Choice) (Resolved, Credential, error) {
	resolved, err := s.Resolve(ctx, c)
	if err != nil || resolved.Account == nil {
		return resolved, Credential{}, err
	}
	m := *resolved.Account
	if m.Status == "reauth_required" {
		return resolved, Credential{}, ErrReauth
	}
	if m.Status == "expired" {
		m, err = s.renew(ctx, m)
		resolved.Account = &m
		if err != nil {
			return resolved, Credential{}, err
		}
		if m.Status == "expired" || m.Status == "reauth_required" {
			return resolved, Credential{}, ErrReauth
		}
	}
	credential, err := s.openCredential(m)
	return resolved, Credential{Token: credential.Token}, err
}

// Reject reports a provider's authentication rejection for one credential
// version. Callers decide whether the original business request can be retried.
func (s *Service) Reject(ctx context.Context, used Metadata) (Metadata, error) {
	return s.renew(ctx, used)
}

func (s *Service) renew(ctx context.Context, used Metadata) (Metadata, error) {
	s.mu.Lock()
	if call, waiting := s.refreshing[used.ID]; waiting {
		s.mu.Unlock()
		select {
		case <-call.done:
			if call.m.Version == used.Version || call.m.Version == used.Version+1 || call.err != nil {
				return call.m, call.err
			}
			return s.Get(ctx, used.Kind, used.Provider, used.ID)
		case <-ctx.Done():
			return used, ctx.Err()
		}
	}
	call := &refreshCall{done: make(chan struct{})}
	s.refreshing[used.ID] = call
	s.mu.Unlock()

	call.m, call.err = s.renewCurrent(ctx, used)
	s.mu.Lock()
	delete(s.refreshing, used.ID)
	close(call.done)
	s.mu.Unlock()
	return call.m, call.err
}

func (s *Service) renewCurrent(ctx context.Context, used Metadata) (Metadata, error) {
	current, err := s.Get(ctx, used.Kind, used.Provider, used.ID)
	if err != nil {
		return used, err
	}
	if current.Status == "reauth_required" {
		return current, ErrReauth
	}
	if current.Version != used.Version {
		return current, nil
	}
	if current.AuthType != OAuth {
		return s.markReauth(ctx, current)
	}
	value, err := s.openCredential(current)
	if err != nil {
		return current, err
	}
	if value.RefreshToken == "" || (value.RefreshExpiresAt != nil && !value.RefreshExpiresAt.After(time.Now())) {
		return s.markReauth(ctx, current)
	}
	if s.github == nil {
		return current, ErrPrerequisite
	}
	grant, err := s.github.refresh(ctx, value.RefreshToken)
	if errors.Is(err, ErrReauth) {
		return s.markReauth(ctx, current)
	}
	if err != nil {
		return current, err
	}
	ref, err := s.putCredential(current.Version+1, grant.credential)
	if err != nil {
		return current, err
	}
	scopes, err := json.Marshal(grant.scopes)
	if err != nil {
		return current, err
	}
	var expires any
	if grant.expiry != nil {
		expires = grant.expiry.UnixMilli()
	}
	_, err = s.db.DB().ExecContext(ctx, `UPDATE credential_accounts SET secret_ref=?,version=?,status='ready',expires_at=?,
		scopes_json=?,revision=revision+1,updated_at=? WHERE id=? AND version=? AND status<>'reauth_required'`,
		ref.SecretRef, ref.Version, expires, string(scopes), time.Now().UnixMilli(), current.ID, current.Version)
	if err != nil {
		return current, err
	}
	return s.Get(ctx, used.Kind, used.Provider, used.ID)
}

func (s *Service) markReauth(ctx context.Context, m Metadata) (Metadata, error) {
	_, err := s.db.DB().ExecContext(ctx, `UPDATE credential_accounts SET status='reauth_required',revision=revision+1,updated_at=?
		WHERE id=? AND version=? AND status<>'reauth_required'`, time.Now().UnixMilli(), m.ID, m.Version)
	if err != nil {
		return m, err
	}
	current, err := s.Get(ctx, m.Kind, m.Provider, m.ID)
	if err == nil && current.Status == "reauth_required" {
		err = ErrReauth
	}
	return current, err
}

type ModelLaunch struct {
	Resolved
	Env       map[string]string `json:"-"`
	RPCMethod string            `json:"-"`
	RPCParams map[string]string `json:"-"`
	Settings  map[string]string `json:"-"`
}

// ModelConfig describes the supported managed login inputs for M05. The caller
// creates and owns a private settings directory for the selected execution.
func (s *Service) ModelConfig(ctx context.Context, c Choice, profile string, explicit map[string]string) (ModelLaunch, error) {
	if c.Kind != Model || !ValidProvider(c.Kind, c.Provider) {
		return ModelLaunch{}, registry.ErrInvalid
	}
	var key string
	switch c.Provider {
	case "codex":
		key = "OPENAI_API_KEY"
	case "claude":
		key = "ANTHROPIC_API_KEY"
	case "antigravity":
		key = "GEMINI_API_KEY"
	}
	if c.Guest {
		choice, err := s.Resolve(ctx, c)
		return ModelLaunch{Resolved: choice}, err
	}
	if explicit[key] != "" || (c.Provider == "claude" && explicit["ANTHROPIC_AUTH_TOKEN"] != "") {
		return ModelLaunch{Resolved: Resolved{Source: "explicit_environment"}}, nil
	}
	// Validate isolation before opening any centrally managed secret.
	resolved, err := s.Resolve(ctx, c)
	if err != nil || resolved.Account == nil {
		return ModelLaunch{Resolved: resolved}, err
	}
	if !filepath.IsAbs(profile) || filepath.Clean(profile) != profile || profile == "/" {
		return ModelLaunch{}, registry.ErrInvalid
	}
	resolved, credential, err := s.Open(ctx, c)
	launch := ModelLaunch{Resolved: resolved}
	if err != nil || resolved.Account == nil {
		return launch, err
	}
	switch c.Provider {
	case "codex":
		launch.Env = map[string]string{"CODEX_HOME": profile}
		launch.RPCMethod = "account/login/start"
		launch.RPCParams = map[string]string{"type": "apiKey", "apiKey": credential.Token}
	case "claude":
		launch.Env = map[string]string{"CLAUDE_CONFIG_DIR": profile, key: credential.Token}
	case "antigravity":
		launch.Env = map[string]string{"HOME": profile, key: credential.Token}
		launch.Settings = map[string]string{"modelProvider": "gemini"}
	}
	return launch, nil
}
