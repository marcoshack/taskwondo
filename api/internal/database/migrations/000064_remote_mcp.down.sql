-- Rollback of the remote MCP additions. Exchanged tokens only make sense with
-- the columns removed here, so they are deleted first, then the seeded client.

DELETE FROM oauth_tokens WHERE parent_token_hash IS NOT NULL OR actor_client_id IS NOT NULL;
DELETE FROM oauth_clients WHERE id = 'taskwondo-mcp-remote';

DROP INDEX IF EXISTS idx_oauth_tokens_parent;
ALTER TABLE oauth_tokens
    DROP COLUMN IF EXISTS parent_token_hash,
    DROP COLUMN IF EXISTS actor_client_id;

ALTER TABLE oauth_clients DROP COLUMN IF EXISTS registered_by_ip;
