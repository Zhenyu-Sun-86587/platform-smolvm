CREATE INDEX events_by_machine_seq ON events(machine_id, seq);

CREATE TRIGGER worker_status_machine_event AFTER UPDATE OF observed_status ON workers
WHEN OLD.observed_status <> NEW.observed_status
BEGIN
    INSERT INTO events(control_epoch, type, machine_id, payload_json, created_at, resource_kind, resource_id, event_name, audience)
    SELECT meta.control_epoch, 'machine', m.id,
           json_object('machine_id', m.id, 'owner_status', NEW.observed_status),
           CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER),
           'machine', m.id, 'machine.state_changed', 'read'
    FROM machines m, meta WHERE m.worker_id = NEW.id AND m.deleted_at IS NULL AND meta.id = 1;
END;
