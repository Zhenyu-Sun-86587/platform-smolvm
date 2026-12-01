ALTER TABLE warm_pool_slots ADD COLUMN child_fork TEXT CHECK (child_fork IS NULL OR json_valid(child_fork));
UPDATE warm_pool_slots SET claimed_operation='' WHERE claimed_operation IN (
    SELECT id FROM operations WHERE kind='create' AND state IN ('succeeded','failed','cancelled') AND effect IN ('none','applied')
);
UPDATE warm_pool_slots SET ready_incarnation='',claimed_operation=CASE WHEN claimed_operation='' AND guest_machine_id<>''
    AND ready_proof IS NULL THEN '@draining' ELSE claimed_operation END;
UPDATE operations SET state='observing' WHERE state='recovery_required' AND kind='create'
    AND id IN (SELECT claimed_operation FROM warm_pool_slots) AND json_type(dispatch_json,'$.warm_fork')='object';
