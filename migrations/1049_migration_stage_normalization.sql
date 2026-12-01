UPDATE machine_migrations
SET phase='prepare_target',
    evidence_json=json_set(evidence_json,'$.target_may_exist',json('true'))
WHERE phase IN ('source_held','network_ready') AND decision='pending';

UPDATE machine_migrations SET phase='source_fenced'
WHERE phase='network_withdrawal' AND decision='pending';

UPDATE machine_migrations SET phase='activating'
WHERE phase='committed' AND decision='target';

UPDATE machine_migrations SET phase='cleanup_pending',
    evidence_json=json_set(evidence_json,'$.milestones.cleanup_pending',unixepoch()*1000)
WHERE phase='finalize_source' AND decision='target'
    AND json_extract(evidence_json,'$.activated_at_unix_ms')>0;

UPDATE operations
SET stage=(SELECT phase FROM machine_migrations WHERE operation_id=operations.id),
    version=version+1
WHERE id IN (SELECT operation_id FROM machine_migrations)
    AND stage IN ('source_held','network_ready','network_withdrawal','committed','finalize_source')
    AND state NOT IN ('succeeded','failed','cancelled')
    AND stage<>(SELECT phase FROM machine_migrations WHERE operation_id=operations.id);
