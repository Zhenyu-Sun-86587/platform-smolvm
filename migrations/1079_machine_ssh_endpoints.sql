CREATE TABLE machine_ssh_endpoints (
    machine_id TEXT PRIMARY KEY REFERENCES machines(id) ON DELETE CASCADE,
    port INTEGER NOT NULL UNIQUE CHECK (port BETWEEN 1024 AND 65535)
);

CREATE INDEX ssh_credentials_public_material ON credentials (public_material)
    WHERE kind='ssh_public_key' AND revoked_at IS NULL;
