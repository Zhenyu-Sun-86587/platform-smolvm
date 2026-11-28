CREATE TABLE machine_specs (
    machine_id TEXT PRIMARY KEY REFERENCES machines(id) ON DELETE CASCADE,
    created_json TEXT CHECK (created_json IS NULL OR json_valid(created_json)),
    current_json TEXT NOT NULL CHECK (json_valid(current_json)),
    revision INTEGER NOT NULL CHECK (revision > 0),
    hash TEXT NOT NULL,
    adopted_at INTEGER,
    delete_at INTEGER,
    expiry_failure TEXT,
    package_principal_id TEXT,
    package_credential_id TEXT,
    CHECK ((created_json IS NULL) = (adopted_at IS NOT NULL))
) STRICT;

CREATE INDEX machine_spec_expiry ON machine_specs(delete_at) WHERE delete_at IS NOT NULL;

CREATE TABLE machine_spec_packages (
    machine_id TEXT NOT NULL REFERENCES machine_specs(machine_id) ON DELETE CASCADE,
    command TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    selected INTEGER NOT NULL DEFAULT 1 CHECK (selected IN (0,1)),
    state TEXT NOT NULL CHECK (state IN ('pending','running','done','failed','skipped')),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    started_at INTEGER,
    operation_id TEXT,
    task_id TEXT,
    execution_json TEXT CHECK (execution_json IS NULL OR json_valid(execution_json)),
    stdout TEXT,
    stderr TEXT,
    error TEXT,
    PRIMARY KEY (machine_id, command)
) STRICT;

CREATE UNIQUE INDEX machine_spec_package_order ON machine_spec_packages(machine_id,ordinal) WHERE selected=1;
CREATE UNIQUE INDEX machine_spec_one_package ON machine_spec_packages(machine_id) WHERE state='running';

CREATE TABLE machine_spec_applications (
    machine_id TEXT PRIMARY KEY REFERENCES machine_specs(machine_id) ON DELETE CASCADE,
    revision INTEGER NOT NULL,
    configure_json TEXT CHECK (configure_json IS NULL OR json_valid(configure_json)),
    operation_id TEXT REFERENCES operations(id)
) STRICT;
