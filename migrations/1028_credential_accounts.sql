CREATE TABLE credential_accounts (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK (kind IN ('model', 'git')),
    provider TEXT NOT NULL CHECK (
        (kind = 'model' AND provider IN ('codex', 'claude', 'antigravity')) OR
        (kind = 'git' AND provider = 'github')
    ),
    auth_type TEXT NOT NULL CHECK (auth_type IN ('api_key', 'personal_token', 'oauth')),
    alias TEXT NOT NULL,
    identity TEXT NOT NULL DEFAULT '',
    subject TEXT NOT NULL DEFAULT '',
    scopes_json TEXT NOT NULL CHECK (json_valid(scopes_json) AND json_type(scopes_json) = 'array'),
    commit_name TEXT NOT NULL DEFAULT '',
    commit_email TEXT NOT NULL DEFAULT '',
    secret_ref TEXT NOT NULL UNIQUE CHECK (length(secret_ref) = 64),
    version INTEGER NOT NULL CHECK (version > 0),
    revision INTEGER NOT NULL CHECK (revision > 0),
    status TEXT NOT NULL CHECK (status IN ('configured', 'ready', 'reauth_required')),
    expires_at INTEGER,
    updated_at INTEGER NOT NULL,
    UNIQUE (kind, provider, alias),
    UNIQUE (kind, provider, id),
    CHECK ((kind = 'model' AND auth_type = 'api_key') OR
           (kind = 'git' AND auth_type IN ('personal_token', 'oauth'))),
    CHECK (kind = 'git' OR (commit_name = '' AND commit_email = ''))
);

CREATE TABLE credential_account_selections (
    kind TEXT NOT NULL,
    provider TEXT NOT NULL,
    scope TEXT NOT NULL,
    machine_id TEXT REFERENCES machines(id),
    mode TEXT NOT NULL CHECK (mode IN ('inherit', 'guest', 'account')),
    account_id TEXT,
    revision INTEGER NOT NULL CHECK (revision > 0),
    PRIMARY KEY (kind, provider, scope),
    FOREIGN KEY (kind, provider, account_id) REFERENCES credential_accounts(kind, provider, id),
    CHECK (scope = COALESCE(machine_id, '') AND (scope <> '' OR mode <> 'guest')),
    CHECK ((mode = 'account') = (account_id IS NOT NULL))
);
