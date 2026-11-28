ALTER TABLE machines ADD COLUMN migration_owner_epoch INTEGER CHECK(migration_owner_epoch > 0);

CREATE TABLE machine_migrations (
    operation_id TEXT PRIMARY KEY REFERENCES operations(id),
    machine_id TEXT NOT NULL REFERENCES machines(id),
    source_worker_id TEXT NOT NULL REFERENCES workers(id),
    source_binding_id TEXT NOT NULL REFERENCES runtime_bindings(id),
    source_owner_epoch INTEGER NOT NULL CHECK(source_owner_epoch > 0),
    target_worker_id TEXT NOT NULL REFERENCES workers(id),
    target_binding_id TEXT NOT NULL UNIQUE,
    target_generation INTEGER NOT NULL CHECK(target_generation > 0),
    target_owner_epoch INTEGER NOT NULL CHECK(target_owner_epoch = source_owner_epoch + 1),
    ticket_json TEXT NOT NULL CHECK(json_valid(ticket_json)),
    phase TEXT NOT NULL,
    decision TEXT NOT NULL DEFAULT 'pending' CHECK(decision IN ('pending','source','target')),
    cancel_requested INTEGER NOT NULL DEFAULT 0 CHECK(cancel_requested IN (0,1)),
    evidence_json TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(evidence_json)),
    CHECK(source_worker_id <> target_worker_id)
);

CREATE INDEX machine_migrations_by_machine ON machine_migrations(machine_id,operation_id);

-- The exception to the existing Worker route guard is restricted to the exact
-- target of an active journal with a committed owner decision.
DROP TRIGGER binding_worker_insert;
CREATE TRIGGER binding_worker_insert BEFORE INSERT ON runtime_bindings
WHEN NOT EXISTS (
    SELECT 1 FROM machines m WHERE m.id=NEW.machine_id AND m.worker_id=NEW.worker_id
    UNION ALL
    SELECT 1 FROM machine_migrations j JOIN operation_locks l
      ON l.operation_id=j.operation_id AND l.machine_id=j.machine_id
    JOIN machines m ON m.id=j.machine_id AND m.current_binding_id=j.source_binding_id
    WHERE j.machine_id=NEW.machine_id AND j.target_worker_id=NEW.worker_id
      AND j.target_binding_id=NEW.id AND j.target_generation=NEW.generation
      AND j.decision='target' AND j.phase='activating' AND NEW.status='candidate'
      AND NEW.runtime_instance_id=json_extract(j.ticket_json,'$.target.runtime_instance_id')
      AND NEW.runtime_bundle_id=json_extract(j.ticket_json,'$.target.bundle_id')
      AND NEW.runtime_instance_object_id=json_extract(j.ticket_json,'$.target.execution.instance_id')
      AND NEW.incarnation_id=json_extract(j.ticket_json,'$.target.execution.incarnation_id')
      AND NEW.execution_epoch=json_extract(j.ticket_json,'$.target.execution.execution_epoch')
)
    OR (NEW.runtime_instance_id IS NULL AND NEW.worker_id<>'local-worker')
    OR (NEW.runtime_instance_id IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM runtime_instances i WHERE i.id=NEW.runtime_instance_id AND i.worker_id=NEW.worker_id))
BEGIN SELECT RAISE(ABORT,'binding differs from Worker owner'); END;

DROP TRIGGER machine_worker_immutable;
CREATE TRIGGER machine_worker_immutable BEFORE UPDATE OF worker_id ON machines
WHEN NEW.worker_id IS NOT OLD.worker_id AND NOT EXISTS (
    SELECT 1 FROM machine_migrations j JOIN operation_locks l
      ON l.operation_id=j.operation_id AND l.machine_id=j.machine_id
    JOIN runtime_bindings b ON b.id=j.target_binding_id AND b.status='current'
    WHERE j.machine_id=OLD.id AND j.source_worker_id=OLD.worker_id AND j.target_worker_id=NEW.worker_id
      AND j.source_binding_id=OLD.current_binding_id AND j.target_binding_id=NEW.current_binding_id
      AND j.source_owner_epoch=COALESCE(OLD.migration_owner_epoch,OLD.binding_generation)
      AND j.target_owner_epoch=NEW.migration_owner_epoch AND j.target_generation=NEW.binding_generation
      AND j.decision='target' AND j.phase='activating'
)
BEGIN SELECT RAISE(ABORT,'machine Worker is immutable'); END;

CREATE TRIGGER machine_migration_owner_epoch_binding AFTER UPDATE OF binding_generation ON machines
WHEN OLD.worker_id=NEW.worker_id AND OLD.migration_owner_epoch IS NOT NULL
  AND OLD.binding_generation <> NEW.binding_generation AND OLD.migration_owner_epoch=NEW.migration_owner_epoch
BEGIN
    UPDATE machines SET migration_owner_epoch=OLD.migration_owner_epoch+1 WHERE id=NEW.id;
END;
