CREATE TABLE IF NOT EXISTS automation_descriptions (
    job_id TEXT NOT NULL REFERENCES automation_jobs(id) ON DELETE CASCADE,
    source_hash TEXT NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('pending', 'ready', 'failed')),
    truncated INTEGER NOT NULL CHECK(truncated IN (0, 1)),
    reason TEXT NOT NULL DEFAULT '',
    document_json TEXT,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (job_id, source_hash)
);

CREATE TABLE IF NOT EXISTS automation_display_names (
    job_id TEXT PRIMARY KEY REFERENCES automation_jobs(id) ON DELETE CASCADE,
    name TEXT NOT NULL
);
