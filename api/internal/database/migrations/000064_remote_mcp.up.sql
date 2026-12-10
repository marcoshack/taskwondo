-- Remote MCP server additions to the OAuth authorization server
-- (docs/specs/remote_mcp.md). Two nullable columns and one seeded row;
-- nothing existing changes shape.
--
--  * oauth_tokens.actor_client_id — set on tokens issued by token exchange to
--    the confidential client that asked for them.
--  * oauth_tokens.parent_token_hash — the connector token an exchanged token
--    was issued for. Validation refuses a child whose parent is revoked or
--    missing, and deleting the parent deletes its children.
--  * oauth_clients.registered_by_ip — dynamic registrations only, for abuse
--    triage.

ALTER TABLE oauth_tokens
    ADD COLUMN actor_client_id   TEXT REFERENCES oauth_clients(id) ON DELETE CASCADE,
    ADD COLUMN parent_token_hash TEXT REFERENCES oauth_tokens(token_hash) ON DELETE CASCADE;
CREATE INDEX idx_oauth_tokens_parent ON oauth_tokens(parent_token_hash) WHERE parent_token_hash IS NOT NULL;

ALTER TABLE oauth_clients ADD COLUMN registered_by_ip TEXT;

INSERT INTO oauth_clients (id, client_name, client_type, first_party, redirect_uris,
                           allowed_resources, allowed_scopes, allowed_grant_types)
VALUES ('taskwondo-mcp-remote', 'Taskwondo MCP (remote)', 'confidential', true, '{}',
        '{api}', '{taskwondo}', '{urn:ietf:params:oauth:grant-type:token-exchange}')
ON CONFLICT (id) DO NOTHING;
