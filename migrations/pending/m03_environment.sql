CREATE TABLE environment_catalog (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    revision INTEGER NOT NULL CHECK (revision > 0)
);
INSERT INTO environment_catalog VALUES (1, 1);

CREATE TABLE environment_entries (
    scope TEXT NOT NULL CHECK (scope IN ('global', 'unattached')),
    name TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('env', 'secret')),
    value TEXT,
    secret_ref TEXT,
    version INTEGER NOT NULL CHECK (version > 0),
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (scope, name),
    CHECK ((kind = 'env' AND value IS NOT NULL AND secret_ref IS NULL)
        OR (kind = 'secret' AND value IS NULL AND secret_ref IS NOT NULL))
);
ALTER TABLE exec_sessions ADD COLUMN environment_revision TEXT CHECK (environment_revision IS NULL OR json_valid(environment_revision));
ALTER TABLE tasks ADD COLUMN environment_revision TEXT CHECK (environment_revision IS NULL OR json_valid(environment_revision));
