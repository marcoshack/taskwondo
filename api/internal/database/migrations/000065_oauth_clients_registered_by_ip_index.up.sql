-- Registration refuses an address that already holds
-- OAUTH_REGISTER_MAX_PENDING_PER_IP never-consented dynamic clients from the
-- last 24 hours. This index lets that count read only the address's own
-- recent rows instead of scanning oauth_clients. Partial: only dynamic
-- registrations record an address.
CREATE INDEX idx_oauth_clients_registered_by_ip ON oauth_clients(registered_by_ip, created_at)
    WHERE registered_by_ip IS NOT NULL;
