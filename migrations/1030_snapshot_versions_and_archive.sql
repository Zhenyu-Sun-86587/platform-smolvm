CREATE TABLE snapshot_names (
    organization_id TEXT NOT NULL REFERENCES organizations(id),
    name TEXT NOT NULL,
    ready_snapshot_id TEXT REFERENCES snapshots(id),
    revision INTEGER NOT NULL DEFAULT 1 CHECK(revision >= 1),
    PRIMARY KEY(organization_id,name)
);

CREATE TABLE snapshot_version_saves (
    operation_id TEXT PRIMARY KEY REFERENCES operations(id),
    organization_id TEXT NOT NULL,
    name TEXT NOT NULL,
    expected_alias_revision INTEGER NOT NULL CHECK(expected_alias_revision >= 1),
    staged INTEGER NOT NULL CHECK(staged IN (0,1)),
    snapshot_id TEXT UNIQUE REFERENCES snapshots(id),
    publication TEXT CHECK(publication IN ('published','staged','revision_conflict')),
    captured_by TEXT NOT NULL,
    shared INTEGER NOT NULL CHECK(shared IN (0,1)),
    FOREIGN KEY(organization_id,name) REFERENCES snapshot_names(organization_id,name),
    CHECK((snapshot_id IS NULL) = (publication IS NULL))
);

CREATE INDEX snapshot_versions_by_name ON snapshot_version_saves(organization_id,name,snapshot_id);

CREATE TABLE snapshot_transfers (
    operation_id TEXT PRIMARY KEY REFERENCES operations(id),
    snapshot_id TEXT NOT NULL REFERENCES snapshots(id),
    direction TEXT NOT NULL CHECK(direction IN ('archive', 'unarchive')),
    expected_snapshot_revision INTEGER NOT NULL CHECK(expected_snapshot_revision >= 1),
    state TEXT NOT NULL CHECK(state IN ('queued','running','cancelling','aborting','committed','succeeded','failed','cancelled')),
    attempt INTEGER NOT NULL DEFAULT 1 CHECK(attempt >= 1),
    bytes_transferred INTEGER NOT NULL DEFAULT 0 CHECK(bytes_transferred >= 0),
    error_code TEXT,
    updated_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX active_snapshot_transfer ON snapshot_transfers(snapshot_id)
    WHERE state IN ('queued','running','cancelling','aborting','committed');

CREATE TABLE snapshot_storage (
    snapshot_id TEXT PRIMARY KEY REFERENCES snapshots(id),
    residency TEXT NOT NULL CHECK(residency IN ('remote','both')),
    closure_digest TEXT NOT NULL,
    bundle_digest TEXT NOT NULL,
    reader_id TEXT NOT NULL,
    disk_generations_json TEXT NOT NULL CHECK(json_valid(disk_generations_json)),
    remote_committed_at INTEGER NOT NULL,
    transfer_operation_id TEXT NOT NULL REFERENCES snapshot_transfers(operation_id)
);

CREATE TRIGGER release_settled_snapshot_operation_pin
AFTER UPDATE OF state ON operations
WHEN NEW.state IN ('succeeded','failed','cancelled') AND OLD.state != NEW.state
BEGIN
    DELETE FROM snapshot_pins WHERE owner_kind='operation' AND owner_id=NEW.id;
END;
