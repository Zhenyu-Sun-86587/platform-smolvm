CREATE TABLE organizations (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    created_at INTEGER NOT NULL
);

CREATE TABLE organization_members (
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    principal_id TEXT NOT NULL REFERENCES principals(id),
    role TEXT NOT NULL CHECK (role IN ('owner', 'admin', 'member')),
    created_at INTEGER NOT NULL,
    PRIMARY KEY (organization_id, principal_id)
);
CREATE INDEX organization_members_principal ON organization_members(principal_id, created_at, organization_id);

CREATE TABLE organization_teams (
    id TEXT PRIMARY KEY,
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    UNIQUE (organization_id, name)
);

CREATE TABLE organization_team_members (
    team_id TEXT NOT NULL REFERENCES organization_teams(id) ON DELETE CASCADE,
    principal_id TEXT NOT NULL REFERENCES principals(id),
    role TEXT NOT NULL CHECK (role IN ('admin', 'member')),
    created_at INTEGER NOT NULL,
    PRIMARY KEY (team_id, principal_id)
);

CREATE TABLE organization_invitations (
    id TEXT PRIMARY KEY,
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    username TEXT NOT NULL,
    role TEXT NOT NULL CHECK (role IN ('admin', 'member')),
    digest TEXT NOT NULL UNIQUE,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    accepted_at INTEGER,
    revoked_at INTEGER
);
CREATE INDEX organization_invitations_by_org ON organization_invitations(organization_id, created_at, id);

CREATE TABLE credential_organization_selections (
    credential_id TEXT PRIMARY KEY REFERENCES credentials(id) ON DELETE CASCADE,
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE
);

CREATE TABLE machine_ownership (
    machine_id TEXT PRIMARY KEY REFERENCES machines(id) ON DELETE CASCADE,
    organization_id TEXT NOT NULL REFERENCES organizations(id),
    owner_principal_id TEXT NOT NULL REFERENCES principals(id),
    visibility TEXT NOT NULL CHECK (visibility IN ('private', 'shared'))
);
CREATE INDEX machine_ownership_org ON machine_ownership(organization_id, visibility, owner_principal_id);

CREATE TABLE organization_keys (
    credential_id TEXT PRIMARY KEY REFERENCES credentials(id) ON DELETE CASCADE,
    organization_id TEXT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE
);
CREATE INDEX organization_keys_org ON organization_keys(organization_id, credential_id);
ALTER TABLE operations ADD COLUMN organization_id TEXT REFERENCES organizations(id);
CREATE INDEX operations_organization ON operations(organization_id, principal_id, created_at);
