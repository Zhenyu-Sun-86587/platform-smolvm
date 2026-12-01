ALTER TABLE worker_access_wake_demands ADD COLUMN native_operation_id TEXT;
ALTER TABLE worker_access_wake_demands ADD COLUMN receipt_revision INTEGER NOT NULL DEFAULT 0 CHECK(receipt_revision>=0);

UPDATE worker_access_wake_demands AS d SET native_operation_id=(
    SELECT c.native_operation_id FROM worker_access_wake_candidates c
    JOIN worker_access_wake_holds h ON h.id=d.hold_id
    WHERE c.demand_id=d.demand_id
      AND (h.native_operation_id IS NULL OR h.native_operation_id=c.native_operation_id)
    ORDER BY c.rowid DESC LIMIT 1
);
DROP TABLE worker_access_wake_candidates;
