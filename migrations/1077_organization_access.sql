ALTER TABLE agent_account_deliveries RENAME TO legacy_agent_account_deliveries;
ALTER TABLE agent_account_flows RENAME TO legacy_agent_account_flows;
ALTER TABLE agent_accounts RENAME TO legacy_agent_accounts;

CREATE TABLE agent_accounts (
    organization_id TEXT NOT NULL DEFAULT '',
    principal_id TEXT NOT NULL REFERENCES principals(id),
    provider TEXT NOT NULL,
    secret BLOB,
    method TEXT NOT NULL,
    email TEXT NOT NULL,
    plan TEXT NOT NULL,
    expires_at INTEGER NOT NULL,
    auto_sync INTEGER NOT NULL,
    version INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (organization_id, principal_id, provider)
);
CREATE TABLE agent_account_flows (
    organization_id TEXT NOT NULL DEFAULT '',
    id TEXT PRIMARY KEY,
    principal_id TEXT NOT NULL REFERENCES principals(id),
    provider TEXT NOT NULL,
    expires_at INTEGER NOT NULL,
    secret BLOB NOT NULL,
    next_poll INTEGER NOT NULL DEFAULT 0,
    UNIQUE (organization_id, principal_id, provider)
);
CREATE TABLE agent_account_deliveries (
    organization_id TEXT NOT NULL DEFAULT '',
    principal_id TEXT NOT NULL,
    provider TEXT NOT NULL,
    machine_id TEXT NOT NULL REFERENCES machines(id),
    cleanup_pending INTEGER NOT NULL DEFAULT 0,
    execution TEXT NOT NULL,
    version INTEGER NOT NULL,
    synced_at INTEGER NOT NULL,
    error TEXT NOT NULL,
    attempted_at INTEGER NOT NULL,
    PRIMARY KEY (organization_id, principal_id, provider, machine_id),
    FOREIGN KEY (organization_id, principal_id, provider) REFERENCES agent_accounts(organization_id, principal_id, provider)
);
INSERT INTO agent_accounts SELECT '', a.* FROM legacy_agent_accounts a;
INSERT INTO agent_account_flows SELECT '', f.* FROM legacy_agent_account_flows f;
INSERT INTO agent_account_deliveries SELECT '', d.* FROM legacy_agent_account_deliveries d;
DROP TABLE legacy_agent_account_deliveries;
DROP TABLE legacy_agent_account_flows;
DROP TABLE legacy_agent_accounts;

ALTER TABLE environment_catalog RENAME TO legacy_environment_catalog;
ALTER TABLE host_bound_secret_options RENAME TO legacy_host_bound_secret_options;
ALTER TABLE environment_entries RENAME TO legacy_environment_entries;

CREATE TABLE environment_catalog (
    organization_id TEXT PRIMARY KEY,
    revision INTEGER NOT NULL CHECK (revision > 0)
);
INSERT INTO environment_catalog SELECT '', revision FROM legacy_environment_catalog;

CREATE TABLE environment_entries (
    organization_id TEXT NOT NULL DEFAULT '',
    scope TEXT NOT NULL CHECK (scope IN ('global', 'unattached')),
    name TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('env', 'secret')),
    value TEXT,
    secret_ref TEXT,
    version INTEGER NOT NULL CHECK (version > 0),
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (organization_id, scope, name),
    CHECK ((kind = 'env' AND value IS NOT NULL AND secret_ref IS NULL)
        OR (kind = 'secret' AND value IS NULL AND secret_ref IS NOT NULL))
);
INSERT INTO environment_entries SELECT '', e.* FROM legacy_environment_entries e;

CREATE TABLE host_bound_secret_options (
    organization_id TEXT NOT NULL DEFAULT '',
    scope TEXT NOT NULL,
    name TEXT NOT NULL,
    placeholder TEXT NOT NULL UNIQUE,
    domains_json TEXT NOT NULL CHECK (json_valid(domains_json) AND json_type(domains_json) = 'array'),
    parts_json TEXT NOT NULL CHECK (json_valid(parts_json) AND json_type(parts_json) = 'array'),
    PRIMARY KEY (organization_id, scope, name),
    FOREIGN KEY (organization_id, scope, name) REFERENCES environment_entries(organization_id, scope, name) ON UPDATE CASCADE ON DELETE CASCADE
);
INSERT INTO host_bound_secret_options SELECT '', h.* FROM legacy_host_bound_secret_options h;

CREATE TABLE environment_machine_grants (
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    scope TEXT NOT NULL,
    name TEXT NOT NULL,
    machine_id TEXT NOT NULL REFERENCES machines(id) ON DELETE CASCADE,
    PRIMARY KEY (organization_id, scope, name, machine_id),
    FOREIGN KEY (organization_id, scope, name) REFERENCES environment_entries(organization_id, scope, name) ON UPDATE CASCADE ON DELETE CASCADE
);

DROP TABLE legacy_host_bound_secret_options;
DROP TABLE legacy_environment_entries;
DROP TABLE legacy_environment_catalog;
