CREATE TABLE machine_ingress (
    machine_id TEXT PRIMARY KEY REFERENCES machines(id) ON DELETE CASCADE,
    revision INTEGER NOT NULL CHECK (revision >= 1),
    https_mode TEXT NOT NULL CHECK (https_mode IN ('auto', 'manual')),
    https_port INTEGER NOT NULL CHECK (https_port BETWEEN 0 AND 65535),
    https_protocol TEXT NOT NULL CHECK (https_protocol IN ('', 'http', 'https')),
    ssh_enabled INTEGER NOT NULL CHECK (ssh_enabled IN (0, 1)),
    ssh_revision INTEGER NOT NULL CHECK (ssh_revision >= 1),
    bot_protection TEXT NOT NULL CHECK (bot_protection IN ('on', 'sleep_only', 'off'))
) STRICT;

CREATE TABLE machine_raw_ports (
    machine_id TEXT NOT NULL REFERENCES machines(id) ON DELETE CASCADE,
    guest_port INTEGER NOT NULL CHECK (guest_port BETWEEN 1 AND 65535),
    public_port INTEGER NOT NULL UNIQUE CHECK (public_port BETWEEN 1 AND 65535),
    protocols INTEGER NOT NULL CHECK (protocols BETWEEN 1 AND 3),
    revision INTEGER NOT NULL CHECK (revision >= 1),
    mapping_id TEXT NOT NULL UNIQUE,
    PRIMARY KEY (machine_id, guest_port)
) STRICT;

CREATE TABLE machine_domains (
    host TEXT PRIMARY KEY,
    machine_id TEXT NOT NULL REFERENCES machines(id) ON DELETE CASCADE,
    revision INTEGER NOT NULL CHECK (revision >= 1),
    domain_id TEXT NOT NULL UNIQUE,
    state TEXT NOT NULL CHECK (state IN ('pending_dns', 'pending_certificate', 'active', 'error')),
    error_stage TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    expires_at INTEGER NOT NULL DEFAULT 0,
    renewal_status TEXT NOT NULL DEFAULT '',
    checked_at INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX machine_domains_by_machine ON machine_domains(machine_id,host);
