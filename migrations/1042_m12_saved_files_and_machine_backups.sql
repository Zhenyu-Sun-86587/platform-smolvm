CREATE TABLE saved_file_views (
    id TEXT PRIMARY KEY,
    machine_id TEXT NOT NULL REFERENCES machines(id),
    snapshot_id TEXT REFERENCES snapshots(id),
    worker_id TEXT NOT NULL,
    runtime_instance_id TEXT NOT NULL REFERENCES runtime_instances(id),
    runtime_bundle_id TEXT NOT NULL REFERENCES runtime_bundles(id),
    local_instance_id TEXT NOT NULL,
    capture_id TEXT NOT NULL,
    source_operation_id TEXT NOT NULL REFERENCES operations(id),
    runtime_object_id TEXT NOT NULL,
    manifest_digest TEXT NOT NULL,
    captured_at INTEGER NOT NULL,
    scope_json TEXT NOT NULL CHECK(json_valid(scope_json)),
    opened_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL CHECK(expires_at>opened_at)
);
CREATE INDEX saved_file_views_expiry ON saved_file_views(expires_at);

CREATE TRIGGER pin_saved_file_view_snapshot
AFTER INSERT ON saved_file_views WHEN NEW.snapshot_id IS NOT NULL
BEGIN
    INSERT INTO snapshot_pins(snapshot_id,owner_kind,owner_id,created_at)
        VALUES(NEW.snapshot_id,'saved_file_view',NEW.id,NEW.opened_at);
END;

CREATE TRIGGER release_saved_file_view_snapshot
AFTER DELETE ON saved_file_views WHEN OLD.snapshot_id IS NOT NULL
BEGIN
    DELETE FROM snapshot_pins
        WHERE snapshot_id=OLD.snapshot_id AND owner_kind='saved_file_view' AND owner_id=OLD.id;
END;

CREATE TABLE machine_backup_schedules (
    machine_id TEXT PRIMARY KEY REFERENCES machines(id),
    revision INTEGER NOT NULL CHECK(revision >= 1),
    interval_seconds INTEGER,
    cron TEXT,
    retention_seconds INTEGER NOT NULL CHECK(retention_seconds > 0),
    next_at INTEGER NOT NULL,
    CHECK((interval_seconds > 0 AND cron IS NULL) OR (interval_seconds IS NULL AND cron IS NOT NULL))
);
CREATE INDEX machine_backup_schedules_due ON machine_backup_schedules(next_at);

CREATE TABLE machine_backups (
    id TEXT PRIMARY KEY,
    machine_id TEXT NOT NULL REFERENCES machines(id),
    operation_id TEXT NOT NULL UNIQUE REFERENCES operations(id),
    kind TEXT NOT NULL CHECK(kind IN ('statepoint','disk')),
    trigger TEXT NOT NULL CHECK(trigger IN ('manual','schedule')),
    snapshot_id TEXT UNIQUE REFERENCES snapshots(id),
    delete_operation_id TEXT REFERENCES operations(id)
);
CREATE INDEX machine_backups_machine ON machine_backups(machine_id);

CREATE TRIGGER publish_machine_backup_snapshot
AFTER UPDATE OF state ON operations
WHEN NEW.state='succeeded' AND OLD.state!=NEW.state AND EXISTS(SELECT 1 FROM machine_backups WHERE operation_id=NEW.id)
BEGIN
    SELECT CASE WHEN NOT EXISTS(
        SELECT 1 FROM vm_snapshot_provenance v JOIN snapshots s ON s.id=v.snapshot_id
        WHERE v.operation_id=NEW.id AND s.source_machine_id=NEW.machine_id AND s.state='ready'
            AND v.snapshot_id=json_extract(NEW.result_json,'$.snapshot_id')
    ) THEN RAISE(ABORT,'machine backup succeeded without its verified StatePoint') END;
    UPDATE machine_backups SET snapshot_id=json_extract(NEW.result_json,'$.snapshot_id') WHERE operation_id=NEW.id;
    INSERT INTO snapshot_pins(snapshot_id,owner_kind,owner_id,created_at)
        SELECT snapshot_id,'machine_backup',id,NEW.updated_at FROM machine_backups
        WHERE operation_id=NEW.id AND snapshot_id IS NOT NULL;
END;

CREATE TRIGGER release_machine_backup_snapshot
AFTER UPDATE OF state ON operations
WHEN NEW.state='succeeded' AND OLD.state!=NEW.state AND EXISTS(SELECT 1 FROM machine_backups WHERE delete_operation_id=NEW.id)
BEGIN
    DELETE FROM snapshot_pins WHERE owner_kind='machine_backup'
        AND owner_id IN (SELECT id FROM machine_backups WHERE delete_operation_id=NEW.id);
END;

CREATE TABLE machine_bucket_attempts (
    operation_id TEXT PRIMARY KEY REFERENCES operations(id),
    execution_json TEXT NOT NULL CHECK(json_valid(execution_json))
);
