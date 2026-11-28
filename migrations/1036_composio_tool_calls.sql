CREATE TABLE composio_tool_executions (
    principal_id TEXT NOT NULL REFERENCES principals(id),
    id TEXT NOT NULL,
    control_epoch TEXT NOT NULL,
    toolkit TEXT NOT NULL,
    tool_slug TEXT NOT NULL,
    connection_id TEXT NOT NULL DEFAULT '',
    schema_hash TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL CHECK (state IN ('preparing', 'dispatching', 'completed', 'failed', 'blocked', 'not_dispatched', 'unknown')),
    effect TEXT NOT NULL CHECK (effect IN ('none', 'applied', 'unknown')),
    code TEXT NOT NULL DEFAULT '',
    provider_log_id TEXT NOT NULL DEFAULT '',
    provider_request_id TEXT NOT NULL DEFAULT '',
    provider_session_id TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (principal_id, id)
);
