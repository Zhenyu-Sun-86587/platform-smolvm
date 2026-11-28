ALTER TABLE desktop_sessions ADD COLUMN end_reason TEXT NOT NULL DEFAULT '';

CREATE TABLE computer_display_revisions (
    machine_id TEXT PRIMARY KEY REFERENCES machines(id),
    binding_id TEXT NOT NULL REFERENCES runtime_bindings(id),
    incarnation_id TEXT NOT NULL,
    execution_epoch INTEGER NOT NULL,
    guest_display_id TEXT NOT NULL,
    guest_generation INTEGER NOT NULL CHECK (guest_generation > 0),
    viewer_session TEXT NOT NULL,
    revision INTEGER NOT NULL CHECK (revision > 0)
);

CREATE TABLE computer_action_receipts (
    machine_id TEXT NOT NULL REFERENCES machines(id),
    principal_id TEXT NOT NULL REFERENCES principals(id),
    action_id TEXT NOT NULL,
    request_hash TEXT NOT NULL,
    receipt_json TEXT NOT NULL,
    settle_after INTEGER NOT NULL,
    PRIMARY KEY (machine_id, principal_id, action_id)
);
