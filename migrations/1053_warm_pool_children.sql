ALTER TABLE warm_pool_slots ADD COLUMN child_fork TEXT CHECK (child_fork IS NULL OR json_valid(child_fork));
UPDATE warm_pool_slots SET ready_incarnation='';
