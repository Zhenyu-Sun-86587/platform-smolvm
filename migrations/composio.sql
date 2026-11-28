CREATE TABLE composio_project_secrets (
    name TEXT PRIMARY KEY CHECK (name IN ('api_key', 'webhook_secret')),
    secret_ref TEXT NOT NULL UNIQUE CHECK (length(secret_ref) = 64),
    version INTEGER NOT NULL CHECK (version > 0)
);

CREATE TABLE composio_project_webhook (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    subscription_id TEXT NOT NULL,
    url TEXT NOT NULL
);

CREATE TABLE composio_connections (
    id TEXT PRIMARY KEY,
    principal_id TEXT NOT NULL REFERENCES principals(id),
    provider_user_id TEXT NOT NULL,
    toolkit TEXT NOT NULL,
    alias TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('pending', 'active', 'expired', 'canceled', 'failed', 'unknown')),
    connected_account_id TEXT UNIQUE,
    auth_config_id TEXT NOT NULL DEFAULT '',
    redirect_url TEXT NOT NULL DEFAULT '',
    authorize_key TEXT NOT NULL,
    authorize_request TEXT NOT NULL,
    expires_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    revision INTEGER NOT NULL DEFAULT 1,
    cancel_pending INTEGER NOT NULL DEFAULT 0 CHECK (cancel_pending IN (0,1)),
    UNIQUE (principal_id, authorize_key),
    UNIQUE (principal_id, toolkit, id)
);

CREATE UNIQUE INDEX composio_connection_selectable_alias
    ON composio_connections (principal_id, toolkit, alias)
    WHERE status IN ('pending', 'active', 'unknown');

CREATE TABLE composio_machine_bindings (
    principal_id TEXT NOT NULL,
    machine_id TEXT NOT NULL REFERENCES machines(id) ON DELETE CASCADE,
    toolkit TEXT NOT NULL,
    connection_id TEXT NOT NULL,
    PRIMARY KEY (principal_id, machine_id, toolkit),
    FOREIGN KEY (principal_id, toolkit, connection_id) REFERENCES composio_connections(principal_id, toolkit, id)
);

CREATE TABLE composio_job_bindings (
    principal_id TEXT NOT NULL,
    job_id TEXT NOT NULL,
    toolkit TEXT NOT NULL,
    job_generation INTEGER NOT NULL CHECK (job_generation > 0),
    connection_id TEXT NOT NULL,
    PRIMARY KEY (principal_id, job_id, toolkit),
    FOREIGN KEY (principal_id, toolkit, connection_id) REFERENCES composio_connections(principal_id, toolkit, id)
);

CREATE TABLE composio_provider_triggers (
    id TEXT PRIMARY KEY,
    connection_id TEXT NOT NULL REFERENCES composio_connections(id),
    slug TEXT NOT NULL,
    request_key TEXT NOT NULL,
    config_json TEXT NOT NULL CHECK (json_valid(config_json) AND json_type(config_json) = 'object'),
    kind TEXT NOT NULL CHECK (kind IN ('webhook','poll')),
    polling_interval INTEGER CHECK (polling_interval IS NULL OR polling_interval > 0),
    fallback_reason TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    UNIQUE (connection_id, slug, request_key)
);

CREATE TABLE composio_trigger_bindings (
    trigger_id TEXT NOT NULL REFERENCES composio_provider_triggers(id),
    principal_id TEXT NOT NULL REFERENCES principals(id),
    job_id TEXT NOT NULL,
    job_generation INTEGER NOT NULL CHECK (job_generation > 0),
    PRIMARY KEY (trigger_id, principal_id, job_id, job_generation)
);

CREATE TABLE composio_event_inbox (
    provider TEXT NOT NULL,
    event_id TEXT NOT NULL,
    webhook_id TEXT NOT NULL,
    event_type TEXT NOT NULL,
    event_time TEXT NOT NULL,
    trigger_id TEXT NOT NULL,
    trigger_slug TEXT NOT NULL,
    connected_account_id TEXT NOT NULL,
    auth_config_id TEXT NOT NULL,
    provider_user_id TEXT NOT NULL,
    provider_log_id TEXT NOT NULL,
    body BLOB NOT NULL,
    received_at INTEGER NOT NULL,
    PRIMARY KEY (provider, event_id)
);

CREATE INDEX composio_inbox_trigger_recent ON composio_event_inbox(trigger_id, received_at);

CREATE TABLE composio_event_deliveries (
    id TEXT PRIMARY KEY,
    provider TEXT NOT NULL,
    event_id TEXT NOT NULL,
    trigger_id TEXT NOT NULL REFERENCES composio_provider_triggers(id),
    connection_id TEXT NOT NULL REFERENCES composio_connections(id),
    principal_id TEXT NOT NULL REFERENCES principals(id),
    job_id TEXT NOT NULL,
    job_generation INTEGER NOT NULL CHECK (job_generation > 0),
    handed_off_at INTEGER,
    FOREIGN KEY (provider, event_id) REFERENCES composio_event_inbox(provider, event_id),
    UNIQUE (provider, event_id, principal_id, job_id, job_generation)
);

CREATE INDEX composio_delivery_pending ON composio_event_deliveries(handed_off_at)
    WHERE handed_off_at IS NULL;
