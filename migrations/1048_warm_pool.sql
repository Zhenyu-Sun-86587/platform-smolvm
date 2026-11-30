CREATE TABLE warm_pool_slots (
    name TEXT PRIMARY KEY,
    route_json TEXT NOT NULL CHECK(json_valid(route_json)),
    launch_json TEXT NOT NULL CHECK(json_valid(launch_json)),
    ready_incarnation TEXT NOT NULL DEFAULT '',
    guest_machine_id TEXT NOT NULL DEFAULT '',
    claimed_operation TEXT NOT NULL DEFAULT ''
);
