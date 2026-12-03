-- An offline upgrade authorizes one old/new pair on one immutable endpoint.
-- The AFTER INSERT trigger consumes the authorization within the same statement.
CREATE TABLE runtime_bundle_upgrades (
    instance_id TEXT PRIMARY KEY NOT NULL REFERENCES runtime_instances(id),
    previous TEXT NOT NULL REFERENCES runtime_bundles(id),
    next TEXT NOT NULL REFERENCES runtime_bundles(id) CHECK(next<>previous)
);

DROP TRIGGER immutable_runtime_instance_bundle;
CREATE TRIGGER immutable_runtime_instance_bundle BEFORE UPDATE OF runtime_bundle_id ON runtime_instances
WHEN NEW.runtime_bundle_id<>OLD.runtime_bundle_id AND NOT EXISTS (
    SELECT 1 FROM runtime_bundle_upgrades WHERE instance_id=OLD.id
      AND previous=OLD.runtime_bundle_id AND next=NEW.runtime_bundle_id
)
BEGIN SELECT RAISE(ABORT,'runtime instance bundle is immutable'); END;

DROP TRIGGER binding_worker_immutable;
CREATE TRIGGER binding_worker_immutable
BEFORE UPDATE OF worker_id,machine_id,runtime_instance_id,runtime_bundle_id ON runtime_bindings
WHEN NEW.worker_id IS NOT OLD.worker_id OR NEW.machine_id IS NOT OLD.machine_id
  OR NEW.runtime_instance_id IS NOT OLD.runtime_instance_id
  OR (NEW.runtime_bundle_id IS NOT OLD.runtime_bundle_id AND NOT EXISTS (
    SELECT 1 FROM runtime_bundle_upgrades WHERE instance_id=OLD.runtime_instance_id
      AND previous=OLD.runtime_bundle_id AND next=NEW.runtime_bundle_id
      AND OLD.status='current' AND OLD.power_state='stopped'
))
BEGIN SELECT RAISE(ABORT,'binding Worker route is immutable'); END;

DROP TRIGGER volume_route_immutable;
CREATE TRIGGER volume_route_immutable BEFORE UPDATE OF runtime_instance_id,runtime_bundle_id ON volumes
WHEN (NEW.runtime_instance_id IS NOT OLD.runtime_instance_id OR NEW.runtime_bundle_id IS NOT OLD.runtime_bundle_id)
  AND NOT EXISTS (
    SELECT 1 FROM runtime_bundle_upgrades u WHERE u.instance_id=OLD.runtime_instance_id
      AND NEW.runtime_instance_id=OLD.runtime_instance_id AND u.previous=OLD.runtime_bundle_id
      AND u.next=NEW.runtime_bundle_id AND OLD.state='available'
)
  AND NOT EXISTS (
    SELECT 1 FROM machine_migration_volumes selected
    JOIN machine_migrations j USING(operation_id) JOIN operation_locks l USING(operation_id)
    JOIN machines m ON m.id=j.machine_id AND m.current_binding_id=j.target_binding_id
    WHERE selected.volume_id=OLD.id AND j.machine_id=l.machine_id AND j.decision='target' AND j.phase='activating'
      AND OLD.runtime_instance_id=json_extract(j.ticket_json,'$.source.runtime_instance_id')
      AND OLD.runtime_bundle_id=json_extract(j.ticket_json,'$.source.bundle_id')
      AND NEW.runtime_instance_id=json_extract(j.ticket_json,'$.target.runtime_instance_id')
      AND NEW.runtime_bundle_id=json_extract(j.ticket_json,'$.target.bundle_id')
)
BEGIN SELECT RAISE(ABORT,'volume Worker route is immutable'); END;

CREATE TRIGGER apply_runtime_bundle_upgrade AFTER INSERT ON runtime_bundle_upgrades
BEGIN
    UPDATE runtime_instances SET runtime_bundle_id=NEW.next, revision=revision+1
        WHERE id=NEW.instance_id AND runtime_bundle_id=NEW.previous;
    SELECT CASE WHEN changes()<>1 THEN RAISE(ABORT,'installed runtime bundle changed') END;

    UPDATE runtime_bundle_refs SET bundle_id=NEW.next
        WHERE bundle_id=NEW.previous AND owner_kind='binding' AND owner_id IN (
            SELECT b.id FROM runtime_bindings b JOIN machines m ON m.current_binding_id=b.id
            WHERE m.deleted_at IS NULL AND b.runtime_instance_id=NEW.instance_id
        );
    UPDATE runtime_bindings SET runtime_bundle_id=NEW.next
        WHERE runtime_instance_id=NEW.instance_id AND runtime_bundle_id=NEW.previous
          AND id IN (SELECT current_binding_id FROM machines WHERE deleted_at IS NULL);
    UPDATE volumes SET runtime_bundle_id=NEW.next
        WHERE runtime_instance_id=NEW.instance_id AND runtime_bundle_id=NEW.previous AND state='available';
    DELETE FROM runtime_bundle_upgrades WHERE instance_id=NEW.instance_id;
END;
