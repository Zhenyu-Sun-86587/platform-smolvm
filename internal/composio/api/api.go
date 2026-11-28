// Package api defines the Composio tool contract shared by the platform and clients.
package api

import (
	"encoding/json"
	"errors"

	"github.com/google/jsonschema-go/jsonschema"
)

var (
	ErrSchemaUnavailable = errors.New("tool schema is unavailable")
	ErrInvalidToolInput  = errors.New("arguments do not match the Composio schema")
)

type ToolSchema struct {
	Slug    string          `json:"slug"`
	Name    string          `json:"name"`
	Toolkit string          `json:"toolkit"`
	Version string          `json:"version,omitempty"`
	Hash    string          `json:"schema_hash"`
	Input   json.RawMessage `json:"input_schema"`
	Output  json.RawMessage `json:"output_schema,omitempty"`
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

func ValidateSchema(raw json.RawMessage, value any) error {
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

// ValidateArguments checks inputs against the tool's published schema.
func (tool ToolSchema) ValidateArguments(args map[string]any) error {
	return ValidateSchema(tool.Input, args)
}
