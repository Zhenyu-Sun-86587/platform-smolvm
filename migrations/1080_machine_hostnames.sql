CREATE TABLE machine_hostnames (
    label TEXT NOT NULL PRIMARY KEY,
    machine_id TEXT UNIQUE REFERENCES machines(id) ON DELETE SET NULL
);
