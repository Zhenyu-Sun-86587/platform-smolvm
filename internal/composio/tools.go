package composio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"sandbox-platform/internal/registry"
)

const SDKVersion = "0.32.0"

const toolDispatchTimeout = 90 * time.Second

var (
	toolkitSlug   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,127}$`)
	catalogueSlug = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,191}$`)
	executionID   = regexp.MustCompile(`^[a-zA-Z0-9_-]{8,128}$`)
	hexHash       = regexp.MustCompile(`^[a-f0-9]{64}$`)

	ErrSchemaUnavailable = errors.New("tool schema is unavailable")
	ErrInvalidToolInput  = errors.New("arguments do not match the Composio schema")
	ErrToolSchemaChanged = errors.New("the Composio tool schema has changed")
)

type toolProvider interface {
	Invoke(context.Context, string, any, any) error
	ResolveConnection(context.Context, string, string, string) (Connection, error)
	ResolveJobConnection(context.Context, string, string, int64, string) (Connection, error)
}

type ToolService struct {
	store    *registry.Store
	provider toolProvider
	slots    chan struct{}
}

func NewToolService(store *registry.Store, provider toolProvider, concurrentCalls int) *ToolService {
	if concurrentCalls <= 0 {
		concurrentCalls = 8
	}
	return &ToolService{store: store, provider: provider, slots: make(chan struct{}, concurrentCalls)}
}

type ToolSchema struct {
	Slug    string          `json:"slug"`
	Name    string          `json:"name"`
	Toolkit string          `json:"toolkit"`
	Version string          `json:"version,omitempty"`
	Hash    string          `json:"schema_hash"`
	Input   json.RawMessage `json:"input_schema"`
	Output  json.RawMessage `json:"output_schema,omitempty"`
}

type TriggerSchema struct {
	Slug    string          `json:"slug"`
	Name    string          `json:"name"`
	Toolkit string          `json:"toolkit"`
	Version string          `json:"version,omitempty"`
	Hash    string          `json:"schema_hash"`
	Config  json.RawMessage `json:"config_schema,omitempty"`
	Payload json.RawMessage `json:"payload_schema,omitempty"`
}

type Catalogue struct {
	SDKVersion string          `json:"sdk_version"`
	Toolkit    string          `json:"toolkit"`
	Hash       string          `json:"schema_hash"`
	Tools      []ToolSchema    `json:"tools"`
	Triggers   []TriggerSchema `json:"triggers"`
}

func (s *ToolService) Catalogue(ctx context.Context, userID, toolkit, selector string) (Catalogue, error) {
	catalogue := Catalogue{SDKVersion: SDKVersion, Toolkit: toolkit, Tools: []ToolSchema{}, Triggers: []TriggerSchema{}}
	if _, err := s.connection(ctx, userID, toolkit, selector); err != nil {
		return Catalogue{}, err
	}
	if err := s.provider.Invoke(ctx, "tool_catalogue", map[string]string{"toolkit": toolkit}, &catalogue); err != nil {
		return Catalogue{}, err
	}
	if err := catalogue.version(); err != nil {
		return Catalogue{}, err
	}
	return catalogue, nil
}

func (s *ToolService) connection(ctx context.Context, userID, toolkit, selector string) (Connection, error) {
	if userID == "" || !toolkitSlug.MatchString(toolkit) || strings.TrimSpace(selector) == "" || len(selector) > 256 {
		return Connection{}, registry.ErrInvalid
	}
	return s.provider.ResolveConnection(ctx, userID, toolkit, selector)
}

func (c *Catalogue) version() error {
	tools := c.Tools[:0]
	for _, tool := range c.Tools {
		if strings.EqualFold(tool.Toolkit, c.Toolkit) && tool.version() == nil {
			tools = append(tools, tool)
		}
	}
	c.Tools = tools
	slices.SortFunc(c.Tools, func(a, b ToolSchema) int { return strings.Compare(a.Slug, b.Slug) })
	c.Tools = slices.CompactFunc(c.Tools, func(a, b ToolSchema) bool { return a.Slug == b.Slug })

	triggers := c.Triggers[:0]
	for _, trigger := range c.Triggers {
		if !strings.EqualFold(trigger.Toolkit, c.Toolkit) || !catalogueSlug.MatchString(trigger.Slug) {
			continue
		}
		if err := trigger.version(); err != nil {
			return err
		}
		triggers = append(triggers, trigger)
	}
	c.Triggers = triggers
	slices.SortFunc(c.Triggers, func(a, b TriggerSchema) int { return strings.Compare(a.Slug, b.Slug) })
	c.Triggers = slices.CompactFunc(c.Triggers, func(a, b TriggerSchema) bool { return a.Slug == b.Slug })

	var versions []string
	for _, tool := range c.Tools {
		versions = append(versions, tool.Hash)
	}
	for _, trigger := range c.Triggers {
		versions = append(versions, trigger.Hash)
	}
	digest := sha256.Sum256([]byte(strings.Join(append([]string{SDKVersion, c.Toolkit}, versions...), "\n")))
	c.Hash = hex.EncodeToString(digest[:])
	return nil
}

func (tool *ToolSchema) version() error {
	if !catalogueSlug.MatchString(tool.Slug) {
		return ErrSchemaUnavailable
	}
	tool.Toolkit = strings.ToLower(tool.Toolkit)
	tool.Input, tool.Output = presentSchema(tool.Input), presentSchema(tool.Output)
	if len(tool.Input) == 0 {
		return ErrSchemaUnavailable
	}
	hash, err := schemaHash(tool.Slug, tool.Version, tool.Input, tool.Output)
	if err != nil {
		return err
	}
	tool.Hash = hash
	return nil
}

func (trigger *TriggerSchema) version() error {
	trigger.Toolkit = strings.ToLower(trigger.Toolkit)
	trigger.Config, trigger.Payload = presentSchema(trigger.Config), presentSchema(trigger.Payload)
	hash, err := schemaHash(trigger.Slug, trigger.Version, trigger.Config, trigger.Payload)
	if err != nil {
		return err
	}
	trigger.Hash = hash
	return nil
}

// ValidateTriggerConfig checks the current provider schema for a trusted job
// registration. A stale generated manifest is rejected before provider writes.
func (s *Service) ValidateTriggerConfig(ctx context.Context, toolkit, slug, expectedHash string, config json.RawMessage) error {
	trigger, err := s.ResolveTriggerSchema(ctx, toolkit, slug, expectedHash)
	if err != nil {
		return err
	}
	return validateTriggerJSON(trigger.Config, config)
}

// ResolveTriggerSchema verifies the catalogue version used by a Job against
// the current provider schema before using it for event validation.
func (s *Service) ResolveTriggerSchema(ctx context.Context, toolkit, slug, expectedHash string) (TriggerSchema, error) {
	var trigger TriggerSchema
	if !toolkitSlug.MatchString(toolkit) || !catalogueSlug.MatchString(slug) ||
		(expectedHash != "" && !hexHash.MatchString(expectedHash)) {
		return trigger, registry.ErrInvalid
	}
	if err := s.Invoke(ctx, "trigger_schema", map[string]string{"slug": slug}, &trigger); err != nil {
		return trigger, err
	}
	if trigger.Slug != slug || !strings.EqualFold(trigger.Toolkit, toolkit) {
		return trigger, registry.ErrNotFound
	}
	if err := trigger.version(); err != nil {
		return trigger, err
	}
	if expectedHash != "" && trigger.Hash != expectedHash {
		return trigger, ErrToolSchemaChanged
	}
	return trigger, nil
}

// ValidatePayload checks a delivery against a pinned catalogue entry. A
// missing payload schema leaves the payload unknown to the typed caller.
func (trigger TriggerSchema) ValidatePayload(payload json.RawMessage) error {
	return validateTriggerJSON(trigger.Payload, payload)
}

func validateTriggerJSON(schema, raw json.RawMessage) error {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return registry.ErrInvalid
	}
	if len(schema) == 0 {
		return nil
	}
	return validateSchema(schema, value)
}

func presentSchema(raw json.RawMessage) json.RawMessage {
	switch string(bytes.TrimSpace(raw)) {
	case "", "null":
		return nil
	default:
		return raw
	}
}

func schemaHash(slug, version string, schemas ...json.RawMessage) (string, error) {
	h := sha256.New()
	_, _ = fmt.Fprintln(h, slug)
	_, _ = fmt.Fprintln(h, version)
	for _, schema := range schemas {
		var value any
		if len(schema) > 0 {
			dec := json.NewDecoder(bytes.NewReader(schema))
			dec.UseNumber()
			if err := dec.Decode(&value); err != nil {
				return "", ErrSchemaUnavailable
			}
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return "", ErrSchemaUnavailable
		}
		_, _ = fmt.Fprintln(h, string(encoded))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func validateSchema(raw json.RawMessage, value any) error {
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return ErrSchemaUnavailable
	}
	// No network loader. A catalogue cannot initiate requests to schema URLs.
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return ErrSchemaUnavailable
	}
	if err := resolved.Validate(value); err != nil {
		// Validation failures can contain arguments. Keep those out of traces.
		return ErrInvalidToolInput
	}
	return nil
}

type ToolCall struct {
	Toolkit    string          `json:"toolkit"`
	Connection string          `json:"connection"`
	SchemaHash string          `json:"schema_hash,omitempty"`
	Arguments  json.RawMessage `json:"arguments"`
}

type ToolExecution struct {
	ID                string          `json:"id"`
	Toolkit           string          `json:"toolkit"`
	Tool              string          `json:"tool_slug"`
	ConnectionID      string          `json:"connection_id,omitempty"`
	SchemaHash        string          `json:"schema_hash,omitempty"`
	State             string          `json:"state"`
	Effect            string          `json:"effect"`
	Code              string          `json:"code,omitempty"`
	ProviderLogID     string          `json:"provider_log_id,omitempty"`
	ProviderRequestID string          `json:"provider_request_id,omitempty"`
	ProviderSessionID string          `json:"provider_session_id,omitempty"`
	Data              json.RawMessage `json:"data,omitempty"`
	UpdatedAt         int64           `json:"updated_at"`
}

type providerToolResult struct {
	Type      string          `json:"result_type"`
	Data      json.RawMessage `json:"data"`
	Status    int             `json:"provider_status"`
	LogID     string          `json:"provider_log_id"`
	RequestID string          `json:"provider_request_id"`
	BlockType string          `json:"provider_block_type"`
}

func (s *ToolService) Execute(ctx context.Context, intent registry.MutationRequest, slug string, call ToolCall) (ToolExecution, error) {
	return s.execute(ctx, intent, slug, call, nil, func(ctx context.Context) (Connection, error) {
		return s.connection(ctx, intent.PrincipalID, call.Toolkit, call.Connection)
	})
}

// JobToolScope is supplied by the trusted automation runner after checking
// the persisted job, its generation and the attested execution identity.
type JobToolScope struct {
	PrincipalID  string
	JobID        string
	Generation   int64
	ControlEpoch string
	InvocationID string
}

// ExecuteJobTool resolves the account from the committed job-generation
// binding. Guest requests supply tool arguments and cannot select an account
// or provide the trusted job identity.
func (s *ToolService) ExecuteJobTool(ctx context.Context, job JobToolScope, toolkit, slug, schemaHash string, args json.RawMessage) (ToolExecution, error) {
	if job.PrincipalID == "" || job.JobID == "" || job.Generation < 1 {
		return ToolExecution{}, registry.ErrInvalid
	}
	call := ToolCall{Toolkit: toolkit, SchemaHash: schemaHash, Arguments: args}
	request, err := json.Marshal(call)
	if err != nil {
		return ToolExecution{}, registry.ErrInvalid
	}
	intent := registry.MutationRequest{
		PrincipalID: job.PrincipalID, Epoch: job.ControlEpoch, Key: job.InvocationID, Request: request,
		Scope: fmt.Sprintf("POST /internal/composio/jobs/%s/generations/%d/tools/%s", url.PathEscape(job.JobID), job.Generation, slug),
	}
	return s.execute(ctx, intent, slug, call, &job, func(ctx context.Context) (Connection, error) {
		return s.provider.ResolveJobConnection(ctx, job.PrincipalID, job.JobID, job.Generation, toolkit)
	})
}

func (s *ToolService) execute(ctx context.Context, intent registry.MutationRequest, slug string, call ToolCall, job *JobToolScope, resolve func(context.Context) (Connection, error)) (ToolExecution, error) {
	if !executionID.MatchString(intent.Key) || !toolkitSlug.MatchString(call.Toolkit) ||
		!catalogueSlug.MatchString(slug) || (call.SchemaHash != "" && !hexHash.MatchString(call.SchemaHash)) {
		return ToolExecution{}, registry.ErrInvalid
	}
	var args map[string]any
	if err := json.Unmarshal(call.Arguments, &args); err != nil || args == nil {
		return ToolExecution{}, registry.ErrInvalid
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		return ToolExecution{}, &ProviderError{Status: 429, Code: "COMPOSIO_TOOL_CONCURRENCY_LIMIT"}
	}

	execution := ToolExecution{ID: intent.Key, Toolkit: call.Toolkit, Tool: slug, State: "preparing", Effect: "none"}
	_, replayed, err := s.store.Mutate(ctx, intent, func(ctx context.Context, tx *sql.Tx) (registry.MutationResult, error) {
		now := time.Now().UnixMilli()
		result, err := tx.ExecContext(ctx, `INSERT INTO composio_tool_executions
			(principal_id,id,control_epoch,toolkit,tool_slug,state,effect,created_at,updated_at)
			VALUES (?,?,?,?,?,?,?,?,?) ON CONFLICT(principal_id,id) DO NOTHING`,
			intent.PrincipalID, intent.Key, intent.Epoch, call.Toolkit, slug, execution.State, execution.Effect, now, now)
		if err != nil {
			return registry.MutationResult{}, err
		}
		count, err := result.RowsAffected()
		if err == nil && count != 1 {
			err = registry.ErrIdempotency
		}
		return registry.MutationResult{}, err
	})
	if err != nil {
		return ToolExecution{}, err
	}
	if replayed {
		return s.Execution(ctx, intent.PrincipalID, intent.Key)
	}

	dispatchCtx, stop := context.WithTimeout(ctx, toolDispatchTimeout)
	execution, err = s.dispatch(dispatchCtx, intent, execution, call, args, job, resolve)
	stop()
	// The remote call may finish as the client disconnects. Preserve any refs
	// and outcome with a bounded context independent of the request.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err != nil {
		execution.State, execution.Effect, execution.Code = "not_dispatched", "none", toolFailureCode(err)
		var providerError *ProviderError
		if errors.As(err, &providerError) {
			execution.ProviderLogID = providerError.LogID
		}
	}
	if err := s.save(saveCtx, intent.PrincipalID, &execution); err != nil {
		return ToolExecution{}, err
	}
	return execution, nil
}

func (s *ToolService) dispatch(ctx context.Context, intent registry.MutationRequest, execution ToolExecution, call ToolCall, args map[string]any, job *JobToolScope, resolve func(context.Context) (Connection, error)) (ToolExecution, error) {
	conn, err := resolve(ctx)
	if err != nil {
		return execution, err
	}
	execution.ConnectionID = conn.ID
	var tool ToolSchema
	if err := s.provider.Invoke(ctx, "tool_schema", map[string]string{"slug": execution.Tool}, &tool); err != nil {
		return execution, err
	}
	if tool.Slug != execution.Tool || !strings.EqualFold(tool.Toolkit, call.Toolkit) {
		return execution, registry.ErrNotFound
	}
	if err := tool.version(); err != nil {
		return execution, err
	}
	execution.SchemaHash = tool.Hash
	if call.SchemaHash != "" && call.SchemaHash != tool.Hash {
		return execution, ErrToolSchemaChanged
	}
	if err := validateSchema(tool.Input, args); err != nil {
		return execution, err
	}
	input := map[string]any{
		"toolkit": call.Toolkit, "slug": execution.Tool, "user_id": conn.ProviderUserID,
		"connected_account_id": conn.ConnectedAccountID,
	}
	var session struct {
		ID string `json:"session_id"`
	}
	if err := s.provider.Invoke(ctx, "tool_session", input, &session); err != nil {
		return execution, err
	}
	if session.ID == "" {
		return execution, errors.New("Composio did not return a session ID")
	}
	execution.ProviderSessionID = session.ID
	execution.State, execution.Effect = "dispatching", "unknown"
	if err := s.markDispatching(ctx, intent, &execution, conn, job); err != nil {
		return execution, err
	}
	input["session_id"], input["arguments"] = session.ID, call.Arguments
	var result providerToolResult
	if err := s.provider.Invoke(ctx, "tool_execute", input, &result); err != nil {
		var providerError *ProviderError
		if errors.As(err, &providerError) {
			execution.ProviderLogID = providerError.LogID
		}
		execution.State, execution.Code = "unknown", "COMPOSIO_OUTCOME_UNKNOWN"
		return execution, nil
	}
	execution.ProviderLogID, execution.ProviderRequestID = result.LogID, result.RequestID
	switch result.Type {
	case "completed":
		execution.State, execution.Effect = "completed", "applied"
		execution.Data = result.Data
		if len(tool.Output) > 0 {
			var value any
			if err := json.Unmarshal(result.Data, &value); err != nil || validateSchema(tool.Output, value) != nil {
				execution.Data = nil
				execution.Code = "COMPOSIO_OUTPUT_SCHEMA_MISMATCH"
			}
		}
	case "failed":
		execution.State, execution.Code = "failed", "COMPOSIO_TOOL_FAILED"
	case "blocked":
		execution.State, execution.Code = "blocked", "COMPOSIO_TOOL_BLOCKED"
		if result.BlockType == "request_blocked" {
			execution.Effect = "none"
		}
	case "not_dispatched":
		execution.State, execution.Effect = "not_dispatched", "none"
		execution.Code = toolFailureCode(&ProviderError{Status: result.Status})
	default:
		execution.State, execution.Code = "unknown", "COMPOSIO_OUTCOME_UNKNOWN"
	}
	return execution, nil
}

func (s *ToolService) markDispatching(ctx context.Context, intent registry.MutationRequest, execution *ToolExecution, conn Connection, job *JobToolScope) error {
	execution.UpdatedAt = time.Now().UnixMilli()
	query := `UPDATE composio_tool_executions SET connection_id=?,schema_hash=?,
		state='dispatching',effect='unknown',provider_session_id=?,updated_at=?
		WHERE principal_id=? AND id=? AND state='preparing'
		AND EXISTS (SELECT 1 FROM meta WHERE id=1 AND control_epoch=? AND maintenance=0)`
	args := []any{conn.ID, execution.SchemaHash, execution.ProviderSessionID, execution.UpdatedAt,
		intent.PrincipalID, execution.ID, intent.Epoch}
	if job != nil {
		// Fence a job generation in the same statement that commits the
		// dispatch intent. Preparing a provider session can take several seconds.
		query += ` AND EXISTS (SELECT 1 FROM composio_job_bindings b
			JOIN composio_connections c ON c.id=b.connection_id
			WHERE b.principal_id=? AND b.job_id=? AND b.toolkit=? AND b.job_generation=?
			AND b.connection_id=? AND c.connected_account_id=? AND c.status='active')`
		args = append(args, job.PrincipalID, job.JobID, conn.Toolkit, job.Generation, conn.ID, conn.ConnectedAccountID)
	}
	result, err := s.store.DB().ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 1 {
		return err
	}
	control, err := s.store.Control(ctx)
	if err != nil {
		return err
	}
	if control.ControlEpoch != intent.Epoch {
		return registry.ErrControlEpoch
	}
	if control.Maintenance {
		return registry.ErrMaintenance
	}
	return registry.ErrGeneration
}

func toolFailureCode(err error) string {
	var provider *ProviderError
	switch {
	case errors.Is(err, ErrToolSchemaChanged):
		return "COMPOSIO_SCHEMA_CHANGED"
	case errors.Is(err, ErrInvalidToolInput):
		return "COMPOSIO_INVALID_ARGUMENTS"
	case errors.Is(err, ErrSchemaUnavailable):
		return "COMPOSIO_SCHEMA_UNAVAILABLE"
	case errors.Is(err, registry.ErrNotFound), errors.Is(err, sql.ErrNoRows):
		return "COMPOSIO_NOT_FOUND"
	case errors.As(err, &provider) && provider.Status == 429:
		return "COMPOSIO_PROVIDER_LIMIT"
	case errors.Is(err, registry.ErrInvalid):
		return "COMPOSIO_INVALID_ARGUMENTS"
	case errors.Is(err, ErrConnectionInactive):
		return "COMPOSIO_REAUTH_REQUIRED"
	case errors.Is(err, ErrProjectUnconfigured):
		return "COMPOSIO_CONFIGURATION_REQUIRED"
	case errors.Is(err, registry.ErrControlEpoch):
		return "CONTROL_EPOCH_CHANGED"
	case errors.Is(err, registry.ErrMaintenance):
		return "MAINTENANCE"
	case errors.Is(err, registry.ErrGeneration):
		return "GENERATION_CONFLICT"
	case errors.Is(err, registry.ErrConflict):
		return "COMPOSIO_CONNECTION_UNAVAILABLE"
	default:
		return "COMPOSIO_NOT_DISPATCHED"
	}
}

func (s *ToolService) save(ctx context.Context, user string, execution *ToolExecution) error {
	execution.UpdatedAt = time.Now().UnixMilli()
	_, err := s.store.DB().ExecContext(ctx, `UPDATE composio_tool_executions SET
		connection_id=?,schema_hash=?,state=?,effect=?,code=?,provider_log_id=?,provider_request_id=?,provider_session_id=?,updated_at=?
		WHERE principal_id=? AND id=?`, execution.ConnectionID, execution.SchemaHash, execution.State,
		execution.Effect, execution.Code, execution.ProviderLogID, execution.ProviderRequestID, execution.ProviderSessionID,
		execution.UpdatedAt, user, execution.ID)
	return err
}

func (s *ToolService) Execution(ctx context.Context, user, id string) (ToolExecution, error) {
	if !executionID.MatchString(id) {
		return ToolExecution{}, registry.ErrInvalid
	}
	var execution ToolExecution
	err := s.store.ReadDB().QueryRowContext(ctx, `SELECT id,toolkit,tool_slug,connection_id,schema_hash,
		state,effect,code,provider_log_id,provider_request_id,provider_session_id,updated_at
		FROM composio_tool_executions WHERE principal_id=? AND id=?`, user, id).Scan(
		&execution.ID, &execution.Toolkit, &execution.Tool, &execution.ConnectionID, &execution.SchemaHash,
		&execution.State, &execution.Effect, &execution.Code, &execution.ProviderLogID, &execution.ProviderRequestID,
		&execution.ProviderSessionID, &execution.UpdatedAt)
	if time.Since(time.UnixMilli(execution.UpdatedAt)) > toolDispatchTimeout+15*time.Second {
		switch execution.State {
		case "preparing":
			execution.State, execution.Code = "not_dispatched", "COMPOSIO_PREPARATION_INTERRUPTED"
		case "dispatching":
			execution.State, execution.Code = "unknown", "COMPOSIO_OUTCOME_UNKNOWN"
		}
	}
	return execution, err
}

type ProviderToolLog struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Timestamp string `json:"timestamp"`
}

func (s *ToolService) ExecutionLog(ctx context.Context, user, id string) (ProviderToolLog, error) {
	execution, err := s.Execution(ctx, user, id)
	if err != nil {
		return ProviderToolLog{}, err
	}
	if execution.ProviderLogID == "" && execution.ProviderSessionID == "" {
		return ProviderToolLog{}, registry.ErrNotFound
	}
	var log ProviderToolLog
	err = s.provider.Invoke(ctx, "tool_log", map[string]string{
		"log_id": execution.ProviderLogID, "session_id": execution.ProviderSessionID, "slug": execution.Tool,
	}, &log)
	if err == nil && log.ID == "" {
		err = registry.ErrNotFound
	}
	return log, err
}
