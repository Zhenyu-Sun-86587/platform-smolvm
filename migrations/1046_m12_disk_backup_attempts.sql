CREATE TABLE machine_disk_backup_attempts (
    operation_id TEXT PRIMARY KEY REFERENCES operations(id),
    action TEXT NOT NULL CHECK(action IN ('capture','restore','delete')),
    backup_id TEXT NOT NULL REFERENCES machine_backups(id),
    source_binding_id TEXT NOT NULL REFERENCES runtime_bindings(id),
    source_owner_epoch INTEGER NOT NULL CHECK(source_owner_epoch >= 1),
    source_generation INTEGER NOT NULL CHECK(source_generation >= 1),
    execution_json TEXT NOT NULL CHECK(json_valid(execution_json))
);

DROP TRIGGER publish_machine_backup_snapshot;
CREATE TRIGGER publish_machine_backup_snapshot
AFTER UPDATE OF state ON operations
WHEN NEW.state='succeeded' AND OLD.state!=NEW.state
    AND EXISTS(SELECT 1 FROM machine_backups WHERE operation_id=NEW.id AND kind='statepoint')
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

CREATE TRIGGER publish_machine_disk_backup
AFTER UPDATE OF state ON operations
WHEN NEW.state='succeeded' AND OLD.state!=NEW.state
    AND EXISTS(SELECT 1 FROM machine_backups WHERE operation_id=NEW.id AND kind='disk')
BEGIN
    SELECT CASE WHEN NOT EXISTS(
        SELECT 1 FROM machine_disk_backup_attempts a JOIN machine_backups b ON b.id=a.backup_id
        WHERE a.operation_id=NEW.id AND a.action='capture' AND b.operation_id=NEW.id AND b.machine_id=NEW.machine_id
            AND json_extract(NEW.result_json,'$.backup_id')=b.id
            AND json_extract(NEW.result_json,'$.attempt_id')=NEW.id
            AND json_extract(NEW.result_json,'$.phase')='ready'
            AND json_array_length(NEW.result_json,'$.disks')>0
    ) THEN RAISE(ABORT,'machine backup succeeded without its verified disk receipt') END;
END;

CREATE TABLE machine_bucket_observations (
    binding_id TEXT PRIMARY KEY REFERENCES runtime_bindings(id),
    observed_at INTEGER NOT NULL,
    status_json TEXT NOT NULL CHECK(json_valid(status_json))
);
