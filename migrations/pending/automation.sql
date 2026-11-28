CREATE TABLE automation_jobs (
    id TEXT PRIMARY KEY,
    machine_id TEXT NOT NULL REFERENCES machines(id),
    entry_path TEXT NOT NULL,
    generation INTEGER NOT NULL,
    state TEXT NOT NULL,
    run_id TEXT NOT NULL,
    next_attempt_at INTEGER,
    next_wake_at INTEGER,
    body TEXT NOT NULL CHECK (json_valid(body)),
    UNIQUE(machine_id, entry_path)
);
CREATE INDEX automation_jobs_due ON automation_jobs(state, next_attempt_at, next_wake_at);

CREATE TABLE automation_runs (
    id TEXT PRIMARY KEY,
    machine_id TEXT NOT NULL REFERENCES machines(id),
    job_key TEXT NOT NULL,
    generation INTEGER NOT NULL,
    operation_id TEXT NOT NULL REFERENCES operations(id),
    state TEXT NOT NULL,
    body TEXT NOT NULL CHECK (json_valid(body))
);
CREATE INDEX automation_runs_generation ON automation_runs(job_key, generation);
CREATE INDEX automation_runs_running ON automation_runs(state);

-- Multiple scoped accounts from one toolkit use independent M06 routing IDs.
CREATE TABLE automation_routes (
    route_id TEXT NOT NULL,
    generation INTEGER NOT NULL,
    run_id TEXT NOT NULL REFERENCES automation_runs(id),
    retired INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(route_id, generation)
);

CREATE TABLE automation_deliveries (
    id TEXT PRIMARY KEY,
    job_id TEXT NOT NULL,
    generation INTEGER NOT NULL,
    state TEXT NOT NULL,
    reason TEXT NOT NULL DEFAULT '',
    run_id TEXT NOT NULL DEFAULT '',
    expires_at INTEGER NOT NULL,
    registration_ids TEXT NOT NULL CHECK (json_valid(registration_ids)),
    payload TEXT NOT NULL CHECK (json_valid(payload)),
    event_id TEXT NOT NULL,
    provider_log_id TEXT NOT NULL DEFAULT '',
    received_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX automation_deliveries_pending ON automation_deliveries(state, job_id, generation, expires_at);
