CREATE TABLE host_bound_secret_options (
    scope TEXT NOT NULL,
    name TEXT NOT NULL,
    placeholder TEXT NOT NULL UNIQUE,
    domains_json TEXT NOT NULL CHECK (json_valid(domains_json) AND json_type(domains_json) = 'array'),
    parts_json TEXT NOT NULL CHECK (json_valid(parts_json) AND json_type(parts_json) = 'array'),
    PRIMARY KEY (scope, name),
    FOREIGN KEY (scope, name) REFERENCES environment_entries(scope, name) ON UPDATE CASCADE ON DELETE CASCADE
);

CREATE TABLE machine_host_bound_trust (
    machine_id TEXT PRIMARY KEY REFERENCES machines(id),
    binding_id TEXT NOT NULL REFERENCES runtime_bindings(id),
    incarnation_id TEXT NOT NULL,
    execution_epoch INTEGER NOT NULL CHECK (execution_epoch > 0),
    ca_digest TEXT NOT NULL CHECK (length(ca_digest) = 64)
);
