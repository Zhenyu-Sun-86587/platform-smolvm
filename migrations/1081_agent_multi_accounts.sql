-- Multi-account coding agent subscriptions and per-machine account bindings.

ALTER TABLE agent_account_deliveries RENAME TO legacy_agent_account_deliveries_1081;
ALTER TABLE agent_accounts RENAME TO legacy_agent_accounts_1081;

CREATE TABLE agent_provider_settings (
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    principal_id TEXT NOT NULL REFERENCES principals(id),
    provider TEXT NOT NULL,
    auto_sync INTEGER NOT NULL DEFAULT 1,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (organization_id, principal_id, provider)
);

CREATE TABLE agent_accounts (
    id TEXT PRIMARY KEY,
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    principal_id TEXT NOT NULL REFERENCES principals(id),
    provider TEXT NOT NULL,
    label TEXT NOT NULL DEFAULT '',
    is_default INTEGER NOT NULL DEFAULT 0 CHECK (is_default IN (0, 1)),
    secret BLOB NOT NULL,
    secret_aad TEXT NOT NULL DEFAULT '',
    method TEXT NOT NULL,
    email TEXT NOT NULL,
    plan TEXT NOT NULL,
    expires_at INTEGER NOT NULL,
    version INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);

CREATE INDEX agent_accounts_owner_provider
    ON agent_accounts(organization_id, principal_id, provider);
CREATE UNIQUE INDEX agent_accounts_one_default
    ON agent_accounts(organization_id, principal_id, provider)
    WHERE is_default = 1;

CREATE TABLE agent_machine_bindings (
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    principal_id TEXT NOT NULL REFERENCES principals(id),
    provider TEXT NOT NULL,
    machine_id TEXT NOT NULL REFERENCES machines(id) ON DELETE CASCADE,
    account_id TEXT REFERENCES agent_accounts(id) ON DELETE SET NULL,
    mode TEXT NOT NULL CHECK (mode IN ('account', 'disabled')),
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (organization_id, principal_id, provider, machine_id)
);

CREATE INDEX agent_machine_bindings_account
    ON agent_machine_bindings(account_id)
    WHERE account_id IS NOT NULL;

CREATE TABLE agent_account_deliveries (
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    principal_id TEXT NOT NULL,
    provider TEXT NOT NULL,
    machine_id TEXT NOT NULL REFERENCES machines(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL DEFAULT '',
    cleanup_pending INTEGER NOT NULL DEFAULT 0,
    execution TEXT NOT NULL,
    version INTEGER NOT NULL,
    synced_at INTEGER NOT NULL,
    error TEXT NOT NULL,
    attempted_at INTEGER NOT NULL,
    PRIMARY KEY (organization_id, principal_id, provider, machine_id)
);

INSERT INTO agent_provider_settings(organization_id, principal_id, provider, auto_sync, updated_at)
SELECT organization_id, principal_id, provider, auto_sync, updated_at
FROM legacy_agent_accounts_1081;

INSERT INTO agent_accounts(
    id, organization_id, principal_id, provider, label, is_default,
    secret, secret_aad, method, email, plan, expires_at, version, created_at, updated_at
)
SELECT
    'agacct_' || lower(hex(randomblob(12))),
    organization_id,
    principal_id,
    provider,
    email,
    1,
    secret,
    'agent-auth/credential/' || organization_id || '/' || principal_id || '/' || provider,
    method,
    email,
    plan,
    expires_at,
    version,
    updated_at,
    updated_at
FROM legacy_agent_accounts_1081
WHERE secret IS NOT NULL;

INSERT INTO agent_account_deliveries(
    organization_id, principal_id, provider, machine_id, account_id,
    cleanup_pending, execution, version, synced_at, error, attempted_at
)
SELECT
    d.organization_id,
    d.principal_id,
    d.provider,
    d.machine_id,
    coalesce((
        SELECT a.id FROM agent_accounts a
        WHERE a.organization_id = d.organization_id
          AND a.principal_id = d.principal_id
          AND a.provider = d.provider
          AND a.is_default = 1
        LIMIT 1
    ), ''),
    d.cleanup_pending,
    d.execution,
    d.version,
    d.synced_at,
    d.error,
    d.attempted_at
FROM legacy_agent_account_deliveries_1081 d;

DROP TABLE legacy_agent_account_deliveries_1081;
DROP TABLE legacy_agent_accounts_1081;
