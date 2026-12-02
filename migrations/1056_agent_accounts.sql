ALTER TABLE machines ADD COLUMN creator_principal_id TEXT REFERENCES principals(id);
UPDATE machines SET creator_principal_id=coalesce(
 (SELECT o.principal_id FROM operations o WHERE o.machine_id=machines.id AND o.kind IN ('create','fork','branch','clone','restore','vm_restore') ORDER BY o.created_at,o.rowid LIMIT 1),
 (SELECT o.principal_id FROM operation_children c JOIN operations o ON o.id=c.operation_id JOIN runtime_bindings b ON b.id=c.binding_id WHERE b.machine_id=machines.id LIMIT 1));
CREATE INDEX machines_creator ON machines(creator_principal_id) WHERE deleted_at IS NULL;

CREATE TABLE agent_accounts (
 principal_id TEXT NOT NULL REFERENCES principals(id), provider TEXT NOT NULL,
 secret BLOB, method TEXT NOT NULL, email TEXT NOT NULL, plan TEXT NOT NULL, expires_at INTEGER NOT NULL,
 auto_sync INTEGER NOT NULL, version INTEGER NOT NULL, updated_at INTEGER NOT NULL,
 PRIMARY KEY(principal_id,provider)
);
CREATE TABLE agent_account_flows (
 id TEXT PRIMARY KEY, principal_id TEXT NOT NULL REFERENCES principals(id), provider TEXT NOT NULL,
 expires_at INTEGER NOT NULL, secret BLOB NOT NULL, next_poll INTEGER NOT NULL DEFAULT 0,
 UNIQUE(principal_id,provider)
);
-- A wake can reuse the native execution reference. Receipts must acknowledge
-- the new running interval even if a previous guest write completed late.
ALTER TABLE runtime_bindings ADD COLUMN agent_auth_run INTEGER NOT NULL DEFAULT 0;
CREATE TRIGGER agent_auth_running AFTER UPDATE OF power_state ON runtime_bindings
 WHEN NEW.power_state='running' AND OLD.power_state IS NOT NEW.power_state
 BEGIN
   UPDATE runtime_bindings SET agent_auth_run=agent_auth_run+1 WHERE id=NEW.id;
 END;

CREATE TABLE agent_account_deliveries (
 principal_id TEXT NOT NULL, provider TEXT NOT NULL, machine_id TEXT NOT NULL REFERENCES machines(id),
 cleanup_pending INTEGER NOT NULL DEFAULT 0, execution TEXT NOT NULL, version INTEGER NOT NULL, synced_at INTEGER NOT NULL, error TEXT NOT NULL, attempted_at INTEGER NOT NULL,
 PRIMARY KEY(principal_id,provider,machine_id),
 FOREIGN KEY(principal_id,provider) REFERENCES agent_accounts(principal_id,provider)
);
CREATE TABLE composio_project_endpoint(singleton INTEGER PRIMARY KEY CHECK(singleton=1),base_url TEXT NOT NULL);
