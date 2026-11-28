CREATE TABLE agent_sessions (
    id TEXT PRIMARY KEY,
    machine_id TEXT NOT NULL,
    principal_id TEXT NOT NULL,
    request_id TEXT NOT NULL,
    fingerprint TEXT NOT NULL,
    operation_id TEXT UNIQUE,
    binding_id TEXT NOT NULL,
    fork_operation_id TEXT,
    source_session_id TEXT,
    binding_generation INTEGER NOT NULL,
    owner_epoch TEXT NOT NULL,
    updated_at INTEGER NOT NULL,
    last_seq INTEGER NOT NULL DEFAULT 0,
    document TEXT NOT NULL CHECK (json_valid(document)),
    UNIQUE (machine_id,principal_id,request_id)
);

CREATE UNIQUE INDEX agent_sessions_fork_source ON agent_sessions(machine_id,fork_operation_id,source_session_id)
WHERE fork_operation_id IS NOT NULL;
CREATE INDEX agent_sessions_machine ON agent_sessions(machine_id,id);

-- The ciphertext is cleared when the Guest receipt or a definite rejection is recorded.
CREATE TABLE agent_inbox (
    session_id TEXT NOT NULL REFERENCES agent_sessions(id),
    request_id TEXT NOT NULL,
    principal_id TEXT NOT NULL,
    credential_id TEXT NOT NULL,
    control_epoch TEXT NOT NULL,
    fingerprint TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('pending','sending','complete')),
    ciphertext BLOB,
    accepted_at INTEGER NOT NULL,
    receipt TEXT NOT NULL CHECK (json_valid(receipt)),
    PRIMARY KEY (session_id,request_id)
);

CREATE INDEX agent_inbox_pending ON agent_inbox(state,accepted_at,session_id,request_id)
WHERE state IN ('pending','sending');

-- The summary deliberately lives independently of a machine's lifetime.
CREATE TABLE agent_run_summaries (
    id TEXT PRIMARY KEY,
    machine_id TEXT NOT NULL,
    finished_at INTEGER NOT NULL,
    document TEXT NOT NULL CHECK (json_valid(document))
);

CREATE INDEX agent_run_summaries_recent ON agent_run_summaries(finished_at DESC,id);
CREATE INDEX agent_run_summaries_machine ON agent_run_summaries(machine_id,finished_at DESC,id);
