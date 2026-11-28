package composio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"sandbox-platform/internal/registry"
)

var triggerName = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,127}$`)

type TriggerSpec struct {
	JobID           string
	JobGeneration   int64
	Toolkit         string
	Slug            string
	SchemaHash      string
	Config          json.RawMessage
	Type            string
	PollingInterval *int
}

type ProviderTrigger struct {
	ID              string `json:"triggerId"`
	Type            string `json:"type"`
	PollingInterval *int   `json:"pollingInterval"`
	FallbackReason  string `json:"fallbackReason"`
}

// RegisterTrigger registers an exact job generation against the provider
// instance. Unchanged registrations reuse the persisted provider instance.
func (s *Service) RegisterTrigger(ctx context.Context, principal string, spec TriggerSpec) (ProviderTrigger, error) {
	if !validToken(spec.JobID) || spec.JobGeneration < 1 || !triggerName.MatchString(spec.Slug) ||
		(spec.Type != "" && spec.Type != "webhook" && spec.Type != "poll") ||
		(spec.PollingInterval != nil && *spec.PollingInterval < 1) {
		return ProviderTrigger{}, registry.ErrInvalid
	}
	config, err := canonicalConfig(spec.Config)
	if err != nil {
		return ProviderTrigger{}, err
	}
	request, err := json.Marshal(struct {
		Config          json.RawMessage
		Type            string
		PollingInterval *int
	}{config, spec.Type, spec.PollingInterval})
	if err != nil {
		return ProviderTrigger{}, err
	}
	digest := sha256.Sum256(request)
	requestKey := hex.EncodeToString(digest[:])
	connection, err := s.ResolveJobConnection(ctx, principal, spec.JobID, spec.JobGeneration, spec.Toolkit)
	if err != nil {
		return ProviderTrigger{}, err
	}
	if err := s.ValidateTriggerConfig(ctx, spec.Toolkit, spec.Slug, spec.SchemaHash, config); err != nil {
		return ProviderTrigger{}, err
	}

	s.trigger.Lock()
	defer s.trigger.Unlock()
	var value ProviderTrigger
	err = s.store.ReadDB().QueryRowContext(ctx, `SELECT id,kind,polling_interval,fallback_reason
	    FROM composio_provider_triggers WHERE connection_id=? AND slug=? AND request_key=?`,
		connection.ID, spec.Slug, requestKey).Scan(&value.ID, &value.Type, &value.PollingInterval, &value.FallbackReason)
	created := errors.Is(err, sql.ErrNoRows)
	started := s.now()
	if created {
		input := struct {
			UserID             string          `json:"userID"`
			ConnectedAccountID string          `json:"connectedAccountID"`
			Toolkit            string          `json:"toolkit"`
			Slug               string          `json:"slug"`
			Config             json.RawMessage `json:"config"`
			Type               string          `json:"type,omitempty"`
			PollingInterval    *int            `json:"pollingInterval,omitempty"`
		}{connection.ProviderUserID, connection.ConnectedAccountID, spec.Toolkit, spec.Slug, config, spec.Type, spec.PollingInterval}
		err = s.Invoke(ctx, "trigger.upsert", input, &value)
	}
	if err != nil {
		return ProviderTrigger{}, err
	}
	if !validToken(value.ID) || (value.Type != "webhook" && value.Type != "poll") {
		return ProviderTrigger{}, ErrOutcomeUnknown
	}

	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	tx, err := s.store.DB().BeginTx(save, nil)
	if err != nil {
		return ProviderTrigger{}, err
	}
	defer tx.Rollback()
	var newProviderID bool
	if created {
		if err := tx.QueryRowContext(save, `SELECT NOT EXISTS(
		    SELECT 1 FROM composio_provider_triggers WHERE id=?)`, value.ID).Scan(&newProviderID); err != nil {
			return ProviderTrigger{}, err
		}
		res, err := tx.ExecContext(save, `INSERT INTO composio_provider_triggers
		    (id,connection_id,slug,request_key,config_json,kind,polling_interval,fallback_reason,created_at)
		    VALUES(?,?,?,?,?,?,?,?,?)
		    ON CONFLICT(id) DO UPDATE SET kind=excluded.kind,polling_interval=excluded.polling_interval,
		       fallback_reason=excluded.fallback_reason,request_key=excluded.request_key,config_json=excluded.config_json
		    WHERE connection_id=excluded.connection_id AND slug=excluded.slug`,
			value.ID, connection.ID, spec.Slug, requestKey, string(config), value.Type, value.PollingInterval,
			value.FallbackReason, started.UnixMilli())
		if err != nil {
			return ProviderTrigger{}, err
		}
		if count, err := res.RowsAffected(); err != nil || count != 1 {
			return ProviderTrigger{}, errors.Join(registry.ErrConflict, err)
		}
	}
	var valid bool
	err = tx.QueryRowContext(save, `SELECT EXISTS(SELECT 1 FROM composio_job_bindings b
	    JOIN composio_connections c ON c.id=b.connection_id WHERE b.principal_id=? AND b.job_id=? AND
	    b.job_generation=? AND b.toolkit=? AND c.id=? AND c.status='active')`,
		principal, spec.JobID, spec.JobGeneration, spec.Toolkit, connection.ID).Scan(&valid)
	if err != nil {
		return ProviderTrigger{}, err
	}
	if !valid {
		if err := tx.Commit(); err != nil {
			return ProviderTrigger{}, err
		}
		return ProviderTrigger{}, registry.ErrGeneration
	}
	res, err := tx.ExecContext(save, `INSERT INTO composio_trigger_bindings
	    (trigger_id,principal_id,job_id,job_generation) VALUES(?,?,?,?)
	    ON CONFLICT DO NOTHING`, value.ID, principal, spec.JobID, spec.JobGeneration)
	if err != nil {
		return ProviderTrigger{}, err
	}
	added, err := res.RowsAffected()
	if err != nil {
		return ProviderTrigger{}, err
	}
	if added != 0 && newProviderID {
		// Early events can arrive after upstream trigger creation but before
		// the provider ID and the initial generation have committed.
		_, err = tx.ExecContext(save, `INSERT INTO composio_event_deliveries
		    (id,provider,event_id,trigger_id,connection_id,principal_id,job_id,job_generation)
		    SELECT 'appdelivery_'||lower(hex(randomblob(16))), provider,event_id,trigger_id,?,?,?,?
		    FROM composio_event_inbox WHERE provider='composio' AND event_type=? AND trigger_id=?
		      AND trigger_slug=? AND connected_account_id=? AND auth_config_id=? AND provider_user_id=? AND received_at>=?
		    ON CONFLICT(provider,event_id,principal_id,job_id,job_generation) DO NOTHING`,
			connection.ID, principal, spec.JobID, spec.JobGeneration, triggerMessage, value.ID, spec.Slug,
			connection.ConnectedAccountID, connection.AuthConfigID, connection.ProviderUserID, started.UnixMilli())
		if err != nil {
			return ProviderTrigger{}, err
		}
	}
	return value, tx.Commit()
}

func canonicalConfig(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.RawMessage("{}"), nil
	}
	if !json.Valid(raw) {
		return nil, registry.ErrInvalid
	}
	var object map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&object) != nil || object == nil {
		return nil, registry.ErrInvalid
	}
	return json.Marshal(object)
}
