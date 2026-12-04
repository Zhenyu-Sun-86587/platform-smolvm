package composio

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"sandbox-platform/internal/registry"
)

const (
	MaxWebhookBody    = 10 << 20
	webhookTolerance  = 300 * time.Second
	triggerMessage    = "composio.trigger.message"
	connectionExpired = "composio.connected_account.expired"
)

var (
	ErrWebhookSignature = errors.New("Composio webhook signature is invalid")
	ErrWebhookTimestamp = errors.New("Composio webhook timestamp is outside the allowed window")
)

type webhookEnvelope struct {
	ID        string          `json:"id"`
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Metadata  eventMetadata   `json:"metadata"`
	Data      json.RawMessage `json:"data"`
}

type eventMetadata struct {
	LogID              string `json:"log_id"`
	TriggerSlug        string `json:"trigger_slug"`
	TriggerID          string `json:"trigger_id"`
	ConnectedAccountID string `json:"connected_account_id"`
	AuthConfigID       string `json:"auth_config_id"`
	UserID             string `json:"user_id"`
}

type WebhookReceipt struct {
	EventID   string `json:"event_id"`
	Duplicate bool   `json:"duplicate"`
}

func (s *Service) SetWebhook(ctx context.Context, destination string) (ProjectStatus, error) {
	target, err := url.Parse(destination)
	if err != nil || target.Scheme != "https" || target.Hostname() == "" || target.User != nil ||
		target.EscapedPath() != WebhookPath || target.RawQuery != "" || target.ForceQuery || target.Fragment != "" {
		return ProjectStatus{}, registry.ErrInvalid
	}
	s.webhook.Lock()
	defer s.webhook.Unlock()
	var upstream struct {
		ID     string `json:"id"`
		URL    string `json:"url"`
		Secret string `json:"secret"`
	}
	if err := s.Invoke(ctx, "webhook.set", map[string]string{"url": destination}, &upstream); err != nil {
		return ProjectStatus{}, err
	}
	if !validToken(upstream.ID) || upstream.URL != destination {
		return ProjectStatus{}, ErrOutcomeUnknown
	}
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	tx, err := s.store.DB().BeginTx(save, nil)
	if err != nil {
		return ProjectStatus{}, err
	}
	defer tx.Rollback()
	if upstream.Secret != "" {
		if err := s.setSecret(save, tx, webhookSecretName, upstream.Secret); err != nil {
			return ProjectStatus{}, err
		}
	} else {
		var canReuse bool
		err := tx.QueryRowContext(save, `SELECT
		    EXISTS(SELECT 1 FROM composio_project_webhook WHERE singleton=1 AND subscription_id=?) AND
		    EXISTS(SELECT 1 FROM composio_project_secrets WHERE name=?)`, upstream.ID, webhookSecretName).Scan(&canReuse)
		if err != nil {
			return ProjectStatus{}, err
		}
		if !canReuse {
			return ProjectStatus{}, ErrOutcomeUnknown
		}
	}
	if _, err := tx.ExecContext(save, `INSERT INTO composio_project_webhook(singleton,subscription_id,url)
	    VALUES(1,?,?) ON CONFLICT(singleton) DO UPDATE SET subscription_id=excluded.subscription_id,url=excluded.url`,
		upstream.ID, upstream.URL); err != nil {
		return ProjectStatus{}, err
	}
	if err := tx.Commit(); err != nil {
		return ProjectStatus{}, err
	}
	return s.Project(save)
}

func verifyWebhook(secret []byte, now time.Time, header http.Header, body []byte) (string, error) {
	webhookID, timestamp := header.Get("webhook-id"), header.Get("webhook-timestamp")
	if len(secret) == 0 || len(body) == 0 || !validToken(webhookID) || timestamp == "" ||
		len(header.Values("webhook-id")) != 1 || len(header.Values("webhook-timestamp")) != 1 {
		return "", ErrWebhookSignature
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || seconds < 0 {
		return "", ErrWebhookTimestamp
	}
	providedAt := time.Unix(seconds, 0)
	if providedAt.Before(now.Add(-webhookTolerance)) || providedAt.After(now.Add(webhookTolerance)) {
		return "", ErrWebhookTimestamp
	}
	// SDK 0.32.0 signs webhook-id, then Unix timestamp, then the original
	// body bytes, with the returned secret used directly as a UTF-8 HMAC key.
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(webhookID + "." + timestamp + "."))
	_, _ = mac.Write(body)
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	verified := 0
	for _, signature := range strings.Fields(strings.Join(header.Values("webhook-signature"), " ")) {
		if value, ok := strings.CutPrefix(signature, "v1,"); ok {
			verified |= subtle.ConstantTimeCompare([]byte(want), []byte(value))
		}
	}
	if verified != 1 {
		return "", ErrWebhookSignature
	}
	return webhookID, nil
}

func parseWebhook(body []byte) (webhookEnvelope, error) {
	var event webhookEnvelope
	if !utf8.Valid(body) || json.Unmarshal(body, &event) != nil || !validToken(event.ID) ||
		!strings.HasPrefix(event.Type, "composio.") || !validToken(event.Type) || len(event.Data) == 0 || event.Data[0] != '{' {
		return webhookEnvelope{}, registry.ErrInvalid
	}
	if _, err := time.Parse(time.RFC3339Nano, event.Timestamp); err != nil {
		return webhookEnvelope{}, registry.ErrInvalid
	}
	switch event.Type {
	case triggerMessage:
		m := event.Metadata
		if !triggerName.MatchString(m.TriggerSlug) || !validToken(m.TriggerID) || !validToken(m.ConnectedAccountID) ||
			!validToken(m.AuthConfigID) || !validToken(m.UserID) || (m.LogID != "" && !validToken(m.LogID)) {
			return webhookEnvelope{}, registry.ErrInvalid
		}
	case connectionExpired:
		var data struct {
			ID         string `json:"id"`
			UserID     string `json:"user_id"`
			Status     string `json:"status"`
			AuthConfig struct {
				ID string `json:"id"`
			} `json:"auth_config"`
		}
		if json.Unmarshal(event.Data, &data) != nil || !validToken(data.ID) ||
			!validToken(data.UserID) || !validToken(data.AuthConfig.ID) || data.Status != "EXPIRED" {
			return webhookEnvelope{}, registry.ErrInvalid
		}
		event.Metadata = eventMetadata{ConnectedAccountID: data.ID, UserID: data.UserID, AuthConfigID: data.AuthConfig.ID}
	default:
		event.Metadata = eventMetadata{}
	}
	return event, nil
}

// ReceiveWebhook authenticates original bytes before decoding and atomically
// persists the event with any eligible delivery. A duplicate is successful
// once the original transaction has committed.
func (s *Service) ReceiveWebhook(ctx context.Context, header http.Header, raw []byte) (WebhookReceipt, error) {
	if len(raw) > MaxWebhookBody {
		return WebhookReceipt{}, registry.ErrInvalid
	}
	secret, err := s.openSecret(ctx, webhookSecretName)
	if err != nil {
		return WebhookReceipt{}, err
	}
	defer clear(secret)
	now := s.now()
	id, err := verifyWebhook(secret, now, header, raw)
	if err != nil {
		return WebhookReceipt{}, err
	}
	event, err := parseWebhook(raw)
	if err != nil {
		return WebhookReceipt{}, err
	}
	receipt := WebhookReceipt{EventID: event.ID}
	m := event.Metadata
	body := raw
	if event.Type != triggerMessage {
		// Connection events can include provider credential state. Keep their
		// diagnostic fields above and discard their data after verification.
		body = []byte("{}")
	}
	tx, err := s.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return WebhookReceipt{}, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO composio_event_inbox
	    (provider,event_id,webhook_id,event_type,event_time,trigger_id,trigger_slug,connected_account_id,
	     auth_config_id,provider_user_id,provider_log_id,body,received_at)
	    VALUES('composio',?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(provider,event_id) DO NOTHING`,
		event.ID, id, event.Type, event.Timestamp, m.TriggerID, m.TriggerSlug, m.ConnectedAccountID,
		m.AuthConfigID, m.UserID, m.LogID, body, now.UnixMilli())
	if err != nil {
		return WebhookReceipt{}, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return WebhookReceipt{}, err
	}
	receipt.Duplicate = count == 0
	if !receipt.Duplicate {
		switch event.Type {
		case triggerMessage:
			_, err = tx.ExecContext(ctx, `INSERT INTO composio_event_deliveries
			    (id,provider,event_id,trigger_id,connection_id,principal_id,job_id,job_generation)
			    SELECT 'appdelivery_'||lower(hex(randomblob(16))),'composio',?,t.id,c.id,b.principal_id,b.job_id,b.job_generation
			    FROM composio_provider_triggers t
			    JOIN composio_connections c ON c.id=t.connection_id
			    JOIN composio_trigger_bindings b ON b.trigger_id=t.id AND (c.shared=1 OR b.principal_id=c.principal_id)
			    JOIN composio_job_bindings j ON j.connection_id=c.id AND j.toolkit=c.toolkit AND
			         j.principal_id=b.principal_id AND j.job_id=b.job_id AND j.job_generation=b.job_generation
			    WHERE t.id=? AND t.slug=? AND c.connected_account_id=? AND c.auth_config_id=?
			        AND c.provider_user_id=? AND c.status='active'`,
				event.ID, m.TriggerID, m.TriggerSlug, m.ConnectedAccountID, m.AuthConfigID, m.UserID)
		case connectionExpired:
			_, err = tx.ExecContext(ctx, `UPDATE composio_connections
			    SET status='expired',redirect_url='',updated_at=?,revision=revision+1
			    WHERE connected_account_id=? AND provider_user_id=? AND auth_config_id=? AND status='active'`,
				now.UnixMilli(), m.ConnectedAccountID, m.UserID, m.AuthConfigID)
		}
		if err != nil {
			return WebhookReceipt{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return WebhookReceipt{}, err
	}
	return receipt, nil
}

type Delivery struct {
	ID                 string
	Provider           string
	EventID            string
	Type               string
	EventTime          string
	TriggerID          string
	ConnectionID       string
	PrincipalID        string
	JobID              string
	JobGeneration      int64
	ProviderLogID      string
	ConnectedAccountID string
	Payload            json.RawMessage
	ReceivedAt         time.Time
}

// PendingDeliveries returns durable handoffs, potentially seen by more than
// one consumer. M07 records Delivery.ID as its idempotency key before acking.
func (s *Service) PendingDeliveries(ctx context.Context, limit int) ([]Delivery, error) {
	if limit < 1 || limit > 500 {
		return nil, registry.ErrInvalid
	}
	rows, err := s.store.ReadDB().QueryContext(ctx, `SELECT d.id,d.provider,d.event_id,e.event_type,e.event_time,
	    d.trigger_id,d.connection_id,d.principal_id,d.job_id,d.job_generation,e.provider_log_id,
	    e.connected_account_id,e.body,e.received_at
	    FROM composio_event_deliveries d JOIN composio_event_inbox e
	      ON e.provider=d.provider AND e.event_id=d.event_id
	    WHERE d.handed_off_at IS NULL ORDER BY e.received_at,d.id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := []Delivery{}
	for rows.Next() {
		var v Delivery
		var body []byte
		var received int64
		if err := rows.Scan(&v.ID, &v.Provider, &v.EventID, &v.Type, &v.EventTime, &v.TriggerID,
			&v.ConnectionID, &v.PrincipalID, &v.JobID, &v.JobGeneration, &v.ProviderLogID, &v.ConnectedAccountID,
			&body, &received); err != nil {
			return nil, err
		}
		var envelope webhookEnvelope
		if err := json.Unmarshal(body, &envelope); err != nil {
			return nil, err
		}
		v.Payload, v.ReceivedAt = envelope.Data, time.UnixMilli(received).UTC()
		values = append(values, v)
	}
	return values, rows.Err()
}

// AcknowledgeDelivery is called after the downstream queue commits. A repeated
// acknowledgment of an existing handoff succeeds.
func (s *Service) AcknowledgeDelivery(ctx context.Context, id string) error {
	result, err := s.store.DB().ExecContext(ctx, `UPDATE composio_event_deliveries
	    SET handed_off_at=COALESCE(handed_off_at,?) WHERE id=?`, s.now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return errors.Join(registry.ErrNotFound, err)
	}
	return nil
}
