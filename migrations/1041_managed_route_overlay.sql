CREATE TABLE managed_route_overlay_revisions (
    route_domain_id TEXT PRIMARY KEY,
    revision INTEGER NOT NULL CHECK (revision > 0)
);

CREATE TABLE managed_route_overlay_withdrawals (
    migration_id TEXT PRIMARY KEY,
    route_domain_id TEXT NOT NULL,
    machine_id TEXT NOT NULL,
    private_ipv4 TEXT NOT NULL,
    transfer_json TEXT NOT NULL CHECK (json_valid(transfer_json)),
    source_fence_json TEXT NOT NULL CHECK (json_valid(source_fence_json)),
    phase TEXT NOT NULL CHECK (phase IN ('withdrawn', 'transferred', 'aborted'))
);
CREATE UNIQUE INDEX managed_route_overlay_withdrawals_machine
    ON managed_route_overlay_withdrawals (route_domain_id, machine_id) WHERE phase='withdrawn';
CREATE UNIQUE INDEX managed_route_overlay_withdrawals_ipv4
    ON managed_route_overlay_withdrawals (route_domain_id, private_ipv4) WHERE phase='withdrawn';
