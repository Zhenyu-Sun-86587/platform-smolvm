CREATE TABLE organization_defaults (
    organization_id TEXT PRIMARY KEY REFERENCES organizations(id) ON DELETE CASCADE,
    cpu_count INTEGER CHECK(cpu_count BETWEEN 1 AND 255),
    memory_mib INTEGER CHECK(memory_mib BETWEEN 1 AND 4294967295),
    backup_schedule_json TEXT CHECK(json_valid(backup_schedule_json)),
    keep_snapshot_versions INTEGER CHECK(keep_snapshot_versions BETWEEN 1 AND 10),
    idle_ignore_outbound INTEGER CHECK(idle_ignore_outbound IN (0,1)),
    bot_protection TEXT CHECK(bot_protection IN ('off','sleep_only','on')),
    machine_limit INTEGER NOT NULL DEFAULT 50 CHECK(machine_limit >= 1)
);

CREATE TABLE organization_quota_requests (
    id TEXT PRIMARY KEY,
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    requested_limit INTEGER NOT NULL CHECK(requested_limit >= 1),
    reason TEXT NOT NULL,
    requested_by TEXT NOT NULL,
    requested_at INTEGER NOT NULL,
    decided_by TEXT,
    decided_at INTEGER,
    approved INTEGER CHECK(approved IN (0,1))
);
CREATE UNIQUE INDEX organization_open_quota_request ON organization_quota_requests(organization_id)
    WHERE decided_at IS NULL;

CREATE TABLE machine_backup_schedule_overrides (
    machine_id TEXT PRIMARY KEY REFERENCES machines(id) ON DELETE CASCADE
);

CREATE TABLE machine_bot_protection_overrides (
    machine_id TEXT PRIMARY KEY REFERENCES machines(id) ON DELETE CASCADE
);

ALTER TABLE snapshot_version_saves RENAME TO prior_snapshot_version_saves;
ALTER TABLE snapshot_names RENAME TO prior_snapshot_names;

CREATE TABLE snapshot_names (
    organization_id TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL,
    ready_snapshot_id TEXT REFERENCES snapshots(id),
    revision INTEGER NOT NULL DEFAULT 1 CHECK(revision >= 1),
    PRIMARY KEY(organization_id,name)
);

CREATE TABLE snapshot_version_saves (
    operation_id TEXT PRIMARY KEY REFERENCES operations(id),
    organization_id TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL,
    expected_alias_revision INTEGER NOT NULL CHECK(expected_alias_revision >= 1),
    staged INTEGER NOT NULL CHECK(staged IN (0,1)),
    snapshot_id TEXT UNIQUE REFERENCES snapshots(id),
    publication TEXT CHECK(publication IN ('published','staged','revision_conflict')),
    captured_by TEXT NOT NULL DEFAULT '',
    shared INTEGER NOT NULL DEFAULT 0 CHECK(shared IN (0,1)),
    FOREIGN KEY(organization_id,name) REFERENCES snapshot_names(organization_id,name),
    CHECK((snapshot_id IS NULL) = (publication IS NULL))
);

INSERT INTO snapshot_names(name,ready_snapshot_id,revision)
SELECT name,ready_snapshot_id,revision FROM prior_snapshot_names;
INSERT INTO snapshot_version_saves(operation_id,name,expected_alias_revision,staged,snapshot_id,publication)
SELECT operation_id,name,expected_alias_revision,staged,snapshot_id,publication FROM prior_snapshot_version_saves;
DROP TABLE prior_snapshot_version_saves;
DROP TABLE prior_snapshot_names;
CREATE INDEX snapshot_versions_by_name ON snapshot_version_saves(organization_id,name,snapshot_id);

CREATE TABLE organization_team_default_snapshots (
    team_id TEXT PRIMARY KEY REFERENCES organization_teams(id) ON DELETE CASCADE,
    organization_id TEXT NOT NULL,
    snapshot_name TEXT NOT NULL,
    FOREIGN KEY(organization_id,snapshot_name) REFERENCES snapshot_names(organization_id,name)
);
