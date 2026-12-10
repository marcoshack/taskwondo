-- OAuth 2.1 authorization server (docs/specs/oauth.md).
--
-- New tables only: nothing existing is altered, so a previous API image keeps
-- running against this schema unchanged.
--
--  * oauth_clients — registered clients. First-party rows have fixed readable
--    ids; allowed_resources holds symbolic names ('api', later 'mcp') that the
--    API resolves to URLs from its issuer at request time.
--  * oauth_grants — one live grant per (user, client), enforced by the partial
--    unique index; a concurrent Allow loses the race on it.
--  * oauth_sessions — one per authorization-code redemption (one per device
--    sign-in). Refresh rotation stays inside a session.
--  * oauth_authorization_codes — single-use, 60 s codes. redeemed_at set with
--    session_id NULL means the code was burned by a failed check; with
--    session_id set it was redeemed, and reuse revokes that session.
--  * oauth_tokens — access and refresh tokens. Only SHA-256 digests of codes
--    and tokens are stored.

CREATE TABLE oauth_clients (
    id                  TEXT PRIMARY KEY,
    client_name         TEXT NOT NULL,
    client_type         TEXT NOT NULL DEFAULT 'public' CHECK (client_type IN ('public', 'confidential')),
    first_party         BOOLEAN NOT NULL DEFAULT false,
    redirect_uris       TEXT[] NOT NULL DEFAULT '{}',
    allowed_resources   TEXT[] NOT NULL,
    allowed_scopes      TEXT[] NOT NULL,
    allowed_grant_types TEXT[] NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE oauth_grants (
    id           UUID PRIMARY KEY,
    user_id      UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    client_id    TEXT NOT NULL REFERENCES oauth_clients(id) ON DELETE CASCADE,
    resource     TEXT NOT NULL,
    scope        TEXT NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ,
    revoked_at   TIMESTAMPTZ
);
CREATE UNIQUE INDEX idx_oauth_grants_live ON oauth_grants(user_id, client_id) WHERE revoked_at IS NULL;
CREATE INDEX idx_oauth_grants_client ON oauth_grants(client_id);

CREATE TABLE oauth_sessions (
    id           UUID PRIMARY KEY,
    grant_id     UUID NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
    scope        TEXT NOT NULL,
    user_agent   TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ,
    revoked_at   TIMESTAMPTZ
);
CREATE INDEX idx_oauth_sessions_grant ON oauth_sessions(grant_id);

CREATE TABLE oauth_authorization_codes (
    code_hash      TEXT PRIMARY KEY,
    grant_id       UUID NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
    redirect_uri   TEXT NOT NULL,
    code_challenge TEXT NOT NULL,
    resource       TEXT NOT NULL,
    scope          TEXT NOT NULL,
    expires_at     TIMESTAMPTZ NOT NULL,
    redeemed_at    TIMESTAMPTZ,
    session_id     UUID REFERENCES oauth_sessions(id) ON DELETE SET NULL
);
CREATE INDEX idx_oauth_codes_grant ON oauth_authorization_codes(grant_id);

CREATE TABLE oauth_tokens (
    token_hash TEXT PRIMARY KEY,
    kind       TEXT NOT NULL CHECK (kind IN ('access', 'refresh')),
    session_id UUID NOT NULL REFERENCES oauth_sessions(id) ON DELETE CASCADE,
    resource   TEXT NOT NULL,
    scope      TEXT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    rotated_at TIMESTAMPTZ,
    revoked_at TIMESTAMPTZ
);
CREATE INDEX idx_oauth_tokens_session ON oauth_tokens(session_id);

INSERT INTO oauth_clients (id, client_name, client_type, first_party, redirect_uris,
                           allowed_resources, allowed_scopes, allowed_grant_types)
VALUES ('taskwondo-mcp', 'Taskwondo MCP', 'public', true,
        '{http://127.0.0.1/callback,http://[::1]/callback}',
        '{api}', '{taskwondo}', '{authorization_code,refresh_token}')
ON CONFLICT (id) DO NOTHING;
