CREATE TABLE IF NOT EXISTS machine_handoffs (
    id TEXT PRIMARY KEY,
    machine_id TEXT NOT NULL,
    direction TEXT NOT NULL,
    remote_path TEXT NOT NULL,
    local_name TEXT NOT NULL DEFAULT '',
    stream_sha256 TEXT NOT NULL DEFAULT '',
    file_count INTEGER NOT NULL DEFAULT 0,
    transfer_bytes INTEGER NOT NULL DEFAULT 0,
    git_head TEXT NOT NULL DEFAULT '',
    ancestor_gz BLOB,
    created_by TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_machine_handoffs_machine_created
    ON machine_handoffs(machine_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_machine_handoffs_machine_path
    ON machine_handoffs(machine_id, remote_path, created_at DESC);
