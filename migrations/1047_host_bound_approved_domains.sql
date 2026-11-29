ALTER TABLE machine_host_bound_trust
ADD COLUMN approved_domains_json TEXT CHECK (
    approved_domains_json IS NULL OR
    (json_valid(approved_domains_json) AND json_type(approved_domains_json) = 'array')
);

ALTER TABLE machine_host_bound_trust
ADD COLUMN worker_confirmed INTEGER NOT NULL DEFAULT 1 CHECK (worker_confirmed IN (0, 1));
