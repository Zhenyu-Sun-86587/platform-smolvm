-- SQLite rebuilds the checked grant action and its referencing tables together.
ALTER TABLE guest_local_bridge_receipts RENAME TO guest_local_bridge_receipts_1062;
ALTER TABLE guest_operation_authority RENAME TO guest_operation_authority_1062;
ALTER TABLE guest_call_leases RENAME TO guest_call_leases_1062;
ALTER TABLE guest_proxy_rate RENAME TO guest_proxy_rate_1062;
ALTER TABLE guest_credentials RENAME TO guest_credentials_1062;
ALTER TABLE guest_grants RENAME TO guest_grants_1062;

CREATE TABLE guest_grants (
    id TEXT PRIMARY KEY,
    source_machine_id TEXT NOT NULL REFERENCES guest_identities(machine_id),
    action TEXT NOT NULL CHECK (action IN ('machine.create','machine.fork','machine.exec','machine.read','credential_proxy.use','machine.list','machine.task','machine.files','machine.delete','git.credentials.use','local_bridge.read','agent.session','machine.ingress.publish','automation.run')),
    target_machine_id TEXT REFERENCES machines(id),
    expires_at INTEGER NOT NULL,
    revoked_at INTEGER,
    revision INTEGER NOT NULL CHECK (revision > 0),
    maximum_uses INTEGER NOT NULL CHECK (maximum_uses > 0),
    used_count INTEGER NOT NULL DEFAULT 0 CHECK (used_count BETWEEN 0 AND maximum_uses),
    proxy_id TEXT,
    maximum_concurrent INTEGER NOT NULL DEFAULT 4 CHECK (maximum_concurrent BETWEEN 1 AND 64),
    limits_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(limits_json) AND json_type(limits_json)='object'),
    automatic INTEGER NOT NULL DEFAULT 0 CHECK (automatic IN (0,1)),
    scope TEXT NOT NULL DEFAULT 'target' CHECK (scope IN ('target','self','created','self_and_created')),
    managed_access INTEGER NOT NULL DEFAULT 0 CHECK (managed_access IN (0,1)),
    CHECK ((action IN ('machine.create','credential_proxy.use','machine.list') OR scope<>'target') = (target_machine_id IS NULL)),
    CHECK (scope='target' OR automatic=1),
    CHECK (action NOT IN ('machine.create','credential_proxy.use') OR scope='target'),
    CHECK (action <> 'git.credentials.use' OR scope='self' OR
        (scope='target' AND target_machine_id=source_machine_id)),
    CHECK (action <> 'local_bridge.read' OR scope='self'),
    CHECK (action <> 'agent.session' OR scope='created'),
    CHECK (action NOT IN ('machine.ingress.publish','automation.run') OR scope='self'),
    CHECK ((action = 'credential_proxy.use') = (proxy_id IS NOT NULL))
);
CREATE TABLE guest_credentials (
    id TEXT PRIMARY KEY,
    digest TEXT NOT NULL UNIQUE,
    grant_id TEXT NOT NULL REFERENCES guest_grants(id),
    binding_id TEXT NOT NULL REFERENCES runtime_bindings(id),
    runtime_instance_id TEXT NOT NULL REFERENCES runtime_instances(id),
    runtime_bundle_id TEXT NOT NULL REFERENCES runtime_bundles(id),
    runtime_object_id TEXT NOT NULL,
    incarnation_id TEXT NOT NULL,
    execution_epoch INTEGER NOT NULL CHECK (execution_epoch > 0),
    binding_generation INTEGER NOT NULL DEFAULT 0 CHECK (binding_generation >= 0),
    worker_id TEXT NOT NULL DEFAULT '',
    receipt_operation_id TEXT REFERENCES operations(id),
    expires_at INTEGER NOT NULL
);
CREATE TABLE guest_operation_authority (
    operation_id TEXT PRIMARY KEY REFERENCES operations(id),
    credential_id TEXT NOT NULL REFERENCES guest_credentials(id),
    grant_id TEXT NOT NULL REFERENCES guest_grants(id),
    grant_revision INTEGER NOT NULL CHECK (grant_revision > 0)
);

CREATE TABLE guest_call_leases (
    id TEXT PRIMARY KEY,
    grant_id TEXT NOT NULL REFERENCES guest_grants(id),
    expires_at INTEGER NOT NULL
);

CREATE TABLE guest_proxy_rate (
    grant_id TEXT PRIMARY KEY REFERENCES guest_grants(id),
    window INTEGER NOT NULL,
    uses INTEGER NOT NULL CHECK (uses > 0)
);

-- Preserve the admitted coordinates across process loss while the result
-- bytes remain in the platform's bounded, unlinked bridge spool.
CREATE TABLE guest_local_bridge_receipts (
    grant_id TEXT NOT NULL REFERENCES guest_grants(id),
    grant_revision INTEGER NOT NULL CHECK (grant_revision > 0),
    binding_id TEXT NOT NULL REFERENCES runtime_bindings(id),
    binding_generation INTEGER NOT NULL CHECK (binding_generation > 0),
    execution_epoch INTEGER NOT NULL CHECK (execution_epoch > 0),
    source_scope TEXT NOT NULL,
    request_id TEXT NOT NULL,
    wire_id TEXT NOT NULL UNIQUE,
    request_digest TEXT NOT NULL,
    device_id TEXT NOT NULL,
    source_device_id TEXT NOT NULL,
    request_type TEXT NOT NULL CHECK (request_type IN ('file_read','file_list','clipboard_png')),
    expires_at INTEGER NOT NULL,
    retain_until INTEGER NOT NULL,
    state TEXT NOT NULL DEFAULT 'queued' CHECK (state IN ('queued','delivered','complete')),
    result_error TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (grant_id, grant_revision, binding_id, binding_generation, execution_epoch, source_scope, request_id)
);

INSERT INTO guest_grants (id,source_machine_id,action,target_machine_id,expires_at,revoked_at,
    revision,maximum_uses,used_count,proxy_id,maximum_concurrent,limits_json,automatic,scope,managed_access)
SELECT id,source_machine_id,action,target_machine_id,expires_at,revoked_at,
    revision,maximum_uses,used_count,proxy_id,maximum_concurrent,limits_json,automatic,scope,managed_access FROM guest_grants_1062;

INSERT INTO guest_credentials (id,digest,grant_id,binding_id,runtime_instance_id,runtime_bundle_id,
    runtime_object_id,incarnation_id,execution_epoch,binding_generation,worker_id,receipt_operation_id,expires_at)
SELECT id,digest,grant_id,binding_id,runtime_instance_id,runtime_bundle_id,
    runtime_object_id,incarnation_id,execution_epoch,binding_generation,worker_id,receipt_operation_id,expires_at
FROM guest_credentials_1062;

INSERT INTO guest_operation_authority SELECT * FROM guest_operation_authority_1062;
INSERT INTO guest_call_leases SELECT * FROM guest_call_leases_1062;
INSERT INTO guest_proxy_rate SELECT * FROM guest_proxy_rate_1062;

INSERT INTO guest_local_bridge_receipts SELECT * FROM guest_local_bridge_receipts_1062;

DROP TABLE guest_local_bridge_receipts_1062;
DROP TABLE guest_operation_authority_1062;
DROP TABLE guest_call_leases_1062;
DROP TABLE guest_proxy_rate_1062;
DROP TABLE guest_credentials_1062;
DROP TABLE guest_grants_1062;

CREATE INDEX guest_operations_by_grant ON guest_operation_authority(grant_id);
CREATE INDEX guest_calls_by_grant ON guest_call_leases(grant_id,expires_at);
CREATE INDEX guest_automatic_grants ON guest_grants(source_machine_id,action) WHERE automatic=1 AND revoked_at IS NULL;

CREATE INDEX guest_local_bridge_receipts_retention ON guest_local_bridge_receipts(retain_until);
CREATE INDEX guest_managed_access ON guest_grants(source_machine_id) WHERE managed_access=1 AND revoked_at IS NULL;
