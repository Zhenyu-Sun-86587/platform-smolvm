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
