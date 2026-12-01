ALTER TABLE warm_pool_slots ADD COLUMN ready_proof TEXT CHECK (ready_proof IS NULL OR json_valid(ready_proof));
ALTER TABLE warm_pool_slots ADD COLUMN preparation_started_ms INTEGER;
UPDATE warm_pool_slots SET preparation_started_ms=cast(unixepoch('subsec')*1000 as integer);
