ALTER TABLE agent_account_deliveries RENAME TO legacy_agent_account_deliveries;
ALTER TABLE agent_account_flows RENAME TO legacy_agent_account_flows;
ALTER TABLE agent_accounts RENAME TO legacy_agent_accounts;

CREATE TABLE agent_accounts (
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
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
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    id TEXT PRIMARY KEY,
    principal_id TEXT NOT NULL REFERENCES principals(id),
    provider TEXT NOT NULL,
    expires_at INTEGER NOT NULL,
    secret BLOB NOT NULL,
    next_poll INTEGER NOT NULL DEFAULT 0,
    UNIQUE (organization_id, principal_id, provider)
);
CREATE TABLE agent_account_deliveries (
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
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
DROP TABLE legacy_agent_account_deliveries;
DROP TABLE legacy_agent_account_flows;
DROP TABLE legacy_agent_accounts;

ALTER TABLE environment_catalog RENAME TO legacy_environment_catalog;
ALTER TABLE host_bound_secret_options RENAME TO legacy_host_bound_secret_options;
ALTER TABLE environment_entries RENAME TO legacy_environment_entries;

CREATE TABLE environment_catalog (
    organization_id TEXT PRIMARY KEY REFERENCES organizations(id) ON DELETE CASCADE,
    revision INTEGER NOT NULL CHECK (revision > 0)
);

CREATE TABLE environment_entries (
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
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

CREATE TABLE host_bound_secret_options (
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    scope TEXT NOT NULL,
    name TEXT NOT NULL,
    placeholder TEXT NOT NULL UNIQUE,
    domains_json TEXT NOT NULL CHECK (json_valid(domains_json) AND json_type(domains_json) = 'array'),
    parts_json TEXT NOT NULL CHECK (json_valid(parts_json) AND json_type(parts_json) = 'array'),
    PRIMARY KEY (organization_id, scope, name),
    FOREIGN KEY (organization_id, scope, name) REFERENCES environment_entries(organization_id, scope, name) ON UPDATE CASCADE ON DELETE CASCADE
);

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

CREATE TABLE organization_github_apps (
    organization_id TEXT PRIMARY KEY REFERENCES organizations(id) ON DELETE CASCADE,
    app_id INTEGER NOT NULL CHECK (app_id > 0),
    installation_id INTEGER NOT NULL CHECK (installation_id > 0),
    account TEXT NOT NULL,
    config_id TEXT NOT NULL,
    private_key BLOB NOT NULL
);

ALTER TABLE composio_connections ADD COLUMN organization_id TEXT REFERENCES organizations(id);
ALTER TABLE composio_connections ADD COLUMN shared INTEGER NOT NULL DEFAULT 0 CHECK (shared IN (0,1));
DROP INDEX composio_connection_selectable_alias;
CREATE UNIQUE INDEX composio_connection_selectable_alias ON composio_connections (
    coalesce(organization_id,''), shared, CASE WHEN shared=1 THEN organization_id ELSE principal_id END, toolkit, alias
) WHERE status IN ('pending', 'active', 'unknown');

ALTER TABLE composio_tool_executions ADD COLUMN organization_id TEXT REFERENCES organizations(id);

ALTER TABLE composio_job_bindings RENAME TO legacy_composio_job_bindings;
CREATE TABLE composio_job_bindings (
    principal_id TEXT NOT NULL REFERENCES principals(id),
    job_id TEXT NOT NULL,
    toolkit TEXT NOT NULL,
    job_generation INTEGER NOT NULL CHECK (job_generation > 0),
    connection_id TEXT NOT NULL REFERENCES composio_connections(id),
    PRIMARY KEY (principal_id, job_id, toolkit)
);
DROP TABLE legacy_composio_job_bindings;

CREATE TABLE organization_domains (
    host TEXT PRIMARY KEY,
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    claim_id TEXT NOT NULL UNIQUE,
    verified INTEGER NOT NULL DEFAULT 0 CHECK (verified IN (0,1))
);
CREATE INDEX organization_domains_by_org ON organization_domains(organization_id, host);

CREATE TABLE organization_vpn (
    organization_id TEXT PRIMARY KEY REFERENCES organizations(id) ON DELETE CASCADE,
    provider TEXT NOT NULL CHECK (provider IN ('tailscale','netbird')),
    interface TEXT NOT NULL UNIQUE,
    address TEXT NOT NULL UNIQUE,
    management_url TEXT NOT NULL DEFAULT '',
    config_id TEXT NOT NULL UNIQUE
);

CREATE TABLE organization_shared_credential_grants (
    grant_id TEXT PRIMARY KEY REFERENCES guest_grants(id) ON DELETE CASCADE,
    machine_id TEXT NOT NULL REFERENCES machine_ownership(machine_id) ON DELETE CASCADE
);
CREATE TRIGGER revoke_organization_shared_credential_grants
AFTER UPDATE OF visibility ON machine_ownership
WHEN OLD.visibility='shared' AND NEW.visibility='private'
BEGIN
    UPDATE guest_grants SET revoked_at=unixepoch()*1000,revision=revision+1
    WHERE id IN (SELECT grant_id FROM organization_shared_credential_grants WHERE machine_id=NEW.machine_id)
      AND revoked_at IS NULL;
    DELETE FROM organization_shared_credential_grants WHERE machine_id=NEW.machine_id;
END;
