CREATE TABLE machine_network_memberships (
    machine_id TEXT PRIMARY KEY REFERENCES machines(id) ON DELETE CASCADE,
    policy_revision INTEGER NOT NULL CHECK (policy_revision >= 2),
    networks_json TEXT NOT NULL CHECK (json_valid(networks_json) AND json_type(networks_json) = 'array'),
    applied_revision INTEGER NOT NULL CHECK (applied_revision >= 1 AND applied_revision <= policy_revision),
    applied_binding_id TEXT REFERENCES runtime_bindings(id)
) STRICT;
