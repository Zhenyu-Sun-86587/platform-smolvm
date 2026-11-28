// Package composio owns personal Composio connections and the platform event inbox.
package composio

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	"sandbox-platform/internal/registry"
	"sandbox-platform/internal/sealed"
)

const (
	WebhookPath       = "/v1/integrations/composio/webhook"
	apiKeyName        = "api_key"
	webhookSecretName = "webhook_secret"
)

var (
	ErrProjectUnconfigured = errors.New("Composio project is not configured")
	ErrConnectionInactive  = errors.New("Composio connection requires authorization")
	ErrProviderUnavailable = errors.New("Composio SDK worker unavailable")
	ErrOutcomeUnknown      = errors.New("Composio provider outcome unknown")
)

// Provider invokes the SDK with the project key from the platform secret store.
type Provider interface {
	Invoke(ctx context.Context, apiKey []byte, operation string, input, result any) error
}

type Service struct {
	store    *registry.Store
	secrets  *sealed.Store
	provider Provider
	slots    chan struct{}
	now      func() time.Time
	webhook  sync.Mutex
	trigger  sync.Mutex
}

func New(store *registry.Store, secrets *sealed.Store, provider Provider) *Service {
	return &Service{store: store, secrets: secrets, provider: provider, slots: make(chan struct{}, 8), now: time.Now}
}

func (s *Service) Invoke(ctx context.Context, operation string, input, result any) error {
	if s.provider == nil {
		return ErrProviderUnavailable
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	key, err := s.openSecret(ctx, apiKeyName)
	if err != nil {
		return err
	}
	defer clear(key)
	return s.provider.Invoke(ctx, key, operation, input, result)
}

type ProjectConfig struct {
	APIKey        string `json:"api_key,omitempty"`
	WebhookSecret string `json:"webhook_secret,omitempty"`
}

type ProjectStatus struct {
	APIKeyConfigured        bool   `json:"api_key_configured"`
	WebhookSecretConfigured bool   `json:"webhook_secret_configured"`
	WebhookURL              string `json:"webhook_url,omitempty"`
	SubscriptionID          string `json:"subscription_id,omitempty"`
}

type UsageTotal struct {
	Unit          string `json:"unit"`
	TotalQuantity string `json:"total_quantity"`
	EventCount    int64  `json:"event_count"`
}

type ProjectUsage struct {
	From          int64                 `json:"from"`
	To            int64                 `json:"to"`
	Entities      map[string]UsageTotal `json:"entities"`
	InstantCharge string                `json:"instant_charge_usd"`
}

// Usage reads Composio's published metering aggregates for a fixed 30-day window.
func (s *Service) Usage(ctx context.Context) (ProjectUsage, error) {
	now := s.now()
	usage := ProjectUsage{From: now.Add(-30 * 24 * time.Hour).UnixMilli(), To: now.UnixMilli()}
	err := s.Invoke(ctx, "project.usage", map[string]int64{"from": usage.From, "to": usage.To}, &usage)
	return usage, err
}

func (s *Service) Project(ctx context.Context) (ProjectStatus, error) {
	var result ProjectStatus
	err := s.store.ReadDB().QueryRowContext(ctx, `SELECT
	    EXISTS(SELECT 1 FROM composio_project_secrets WHERE name='api_key'),
	    EXISTS(SELECT 1 FROM composio_project_secrets WHERE name='webhook_secret'),
	    COALESCE((SELECT url FROM composio_project_webhook WHERE singleton=1),''),
	    COALESCE((SELECT subscription_id FROM composio_project_webhook WHERE singleton=1),'')`).Scan(
		&result.APIKeyConfigured, &result.WebhookSecretConfigured, &result.WebhookURL, &result.SubscriptionID)
	return result, err
}

func (s *Service) ConfigureProject(ctx context.Context, config ProjectConfig) (ProjectStatus, error) {
	if config.APIKey == "" && config.WebhookSecret == "" {
		return ProjectStatus{}, registry.ErrInvalid
	}
	for _, value := range []string{config.APIKey, config.WebhookSecret} {
		if len(value) > 8192 || strings.TrimSpace(value) != value || strings.ContainsAny(value, "\x00\r\n") {
			return ProjectStatus{}, registry.ErrInvalid
		}
	}
	s.webhook.Lock()
	defer s.webhook.Unlock()
	tx, err := s.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return ProjectStatus{}, err
	}
	defer tx.Rollback()
	if config.APIKey != "" {
		if err := s.setSecret(ctx, tx, apiKeyName, config.APIKey); err != nil {
			return ProjectStatus{}, err
		}
	}
	if config.WebhookSecret != "" {
		if err := s.setSecret(ctx, tx, webhookSecretName, config.WebhookSecret); err != nil {
			return ProjectStatus{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return ProjectStatus{}, err
	}
	return s.Project(ctx)
}

func (s *Service) setSecret(ctx context.Context, tx *sql.Tx, name, value string) error {
	var previous sealed.Ref
	err := tx.QueryRowContext(ctx, `SELECT secret_ref,version FROM composio_project_secrets WHERE name=?`, name).
		Scan(&previous.SecretRef, &previous.Version)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	raw := []byte(value)
	defer clear(raw)
	if previous.Valid() {
		current, err := s.secrets.Open(previous)
		if err != nil {
			return err
		}
		equal := subtle.ConstantTimeCompare(raw, current) == 1
		clear(current)
		if equal {
			return nil
		}
	}
	ref, err := s.secrets.PutVersion(previous.Version+1, raw)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO composio_project_secrets(name,secret_ref,version) VALUES(?,?,?)
	    ON CONFLICT(name) DO UPDATE SET secret_ref=excluded.secret_ref, version=excluded.version`,
		name, ref.SecretRef, ref.Version)
	return err
}

func (s *Service) openSecret(ctx context.Context, name string) ([]byte, error) {
	var ref sealed.Ref
	err := s.store.ReadDB().QueryRowContext(ctx, `SELECT secret_ref,version FROM composio_project_secrets WHERE name=?`, name).
		Scan(&ref.SecretRef, &ref.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProjectUnconfigured
	}
	if err != nil {
		return nil, err
	}
	return s.secrets.Open(ref)
}
