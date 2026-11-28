CREATE TABLE devices (
    id TEXT PRIMARY KEY,
    principal_id TEXT NOT NULL REFERENCES principals(id),
    credential_id TEXT NOT NULL UNIQUE REFERENCES credentials(id),
    revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
    label TEXT NOT NULL,
    platform TEXT NOT NULL,
    client_version TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    last_seen_at INTEGER NOT NULL
);
CREATE INDEX devices_principal ON devices(principal_id, id);

CREATE TABLE device_authorizations (
    id TEXT PRIMARY KEY,
    user_code_digest TEXT NOT NULL,
    exchange_challenge TEXT NOT NULL,
    label TEXT NOT NULL,
    platform TEXT NOT NULL,
    client_version TEXT NOT NULL,
    control_epoch TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL CHECK (expires_at > created_at),
    state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'approved', 'denied', 'cancelled', 'consumed')),
    approver_id TEXT REFERENCES principals(id),
    approval_session_id TEXT REFERENCES credentials(id),
    existing_credential_id TEXT REFERENCES credentials(id),
    device_id TEXT REFERENCES devices(id),
    CHECK ((approver_id IS NULL) = (approval_session_id IS NULL)),
    CHECK (state NOT IN ('approved', 'denied', 'consumed') OR approver_id IS NOT NULL),
    CHECK ((state = 'consumed') = (device_id IS NOT NULL))
);
CREATE INDEX device_authorizations_expiry ON device_authorizations(expires_at);
