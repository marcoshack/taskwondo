# Taskwondo Manual Installation

This guide covers installing Taskwondo without Docker Compose. You'll need to provide your own PostgreSQL, NATS, and S3-compatible storage (MinIO, AWS S3, etc.) and a reverse proxy for the web frontend.

## Prerequisites

- PostgreSQL 15+
- NATS with JetStream enabled
- S3-compatible object storage (MinIO, AWS S3, DigitalOcean Spaces, etc.)
- Nginx (or any web server that can serve static files and reverse-proxy)

## Download

Download the server bundle (`taskwondo-server-*.tar.gz`) from the [Releases](https://github.com/marcoshack/taskwondo/releases) page. The [Dev Build](https://github.com/marcoshack/taskwondo/releases/tag/dev) release always has the latest build from `main`.

## Archive Contents

```
taskwondo-server-<version>/
  bin/taskwondo-api          # API server (static Linux binary)
  bin/taskwondo-worker             # Background worker (static Linux binary)
  bin/taskwondo-mcp      # Remote MCP server, optional (static Linux binary)
  html/                  # Web frontend (static files)
  nginx.conf             # Nginx site configuration (reference)
  .env.template          # Configuration template
  install.sh             # Setup script
```

## 1. Configuration

Generate a `.env` file from the template:

```sh
./install.sh --manual-setup
```

This walks you through the required settings interactively, generating secrets automatically. Use `-y` for non-interactive mode with auto-generated defaults:

```sh
./install.sh --manual-setup -y
```

Then edit `.env` to set your database URL, storage credentials, and NATS URL.

To see all available configuration variables with descriptions:

```sh
./install.sh --manual-setup-info
```

### Generating secrets

```sh
# JWT_SECRET (64-char hex)
openssl rand -hex 32

# ADMIN_PASSWORD (32-char base64)
openssl rand -base64 24
```

## 2. Database Setup

Create the database and user in PostgreSQL:

```sql
CREATE USER taskwondo WITH PASSWORD 'your-password';
CREATE DATABASE taskwondo OWNER taskwondo;
```

Migrations run automatically on startup. To run them without starting the server:

```sh
bin/taskwondo-api -migrate-only
```

## 3. Object Storage

Create a bucket in your S3-compatible storage matching the `STORAGE_BUCKET` value. For MinIO:

```sh
mc mb myminio/taskwondo-attachments
```

## 4. Running the API

Source the environment and start the binary:

```sh
set -a && source .env && set +a
bin/taskwondo-api
```

The API listens on `API_HOST:API_PORT` (default `0.0.0.0:8080`). On first start it runs migrations and seeds the admin user.

To run as a systemd service, create `/etc/systemd/system/taskwondo-api.service`:

```ini
[Unit]
Description=Taskwondo API
After=network.target postgresql.service
Requires=taskwondo-worker.service

[Service]
Type=simple
EnvironmentFile=/opt/taskwondo/.env
ExecStart=/opt/taskwondo/bin/taskwondo-api
Restart=on-failure
User=taskwondo
WorkingDirectory=/opt/taskwondo

[Install]
WantedBy=multi-user.target
```

## 5. Running the Worker

The worker processes background jobs (email notifications, stats aggregation). It requires a running NATS server with JetStream enabled.

```sh
set -a && source .env && set +a
bin/taskwondo-worker
```

To run as a systemd service, create `/etc/systemd/system/taskwondo-worker.service`:

```ini
[Unit]
Description=Taskwondo Worker
After=network.target postgresql.service

[Service]
Type=simple
EnvironmentFile=/opt/taskwondo/.env
ExecStart=/opt/taskwondo/bin/taskwondo-worker
Restart=on-failure
User=taskwondo
WorkingDirectory=/opt/taskwondo

[Install]
WantedBy=multi-user.target
```

## 6. Web Frontend

The `html/` directory contains the built frontend. Serve it with Nginx (or any static file server) and proxy `/api/` requests to the API.

The included `nginx.conf` is a working reference configuration. Key points:

- Serves static files from the `html/` directory
- Proxies `/api/` and health endpoints (`/healthz`, `/readyz`) to the API backend
- Proxies `/.well-known/oauth-*` to the API backend (OAuth discovery; see [OAuth sign-in for apps](#8-oauth-sign-in-for-apps))
- Proxies `/mcp`, `/.well-known/oauth-protected-resource` and `/.well-known/oauth-protected-resource/mcp` to the optional remote MCP server, answering `404` while it is not running (see [Remote MCP server](#9-remote-mcp-server))
- SPA fallback: all non-file routes serve `index.html`
- Static asset caching with `Cache-Control: public, immutable`
- Upload limit set to 55 MB (`client_max_body_size`)

Adjust `proxy_pass http://api:8080` to match your API address (e.g. `http://127.0.0.1:8080`). The MCP locations use `set $mcp_upstream http://mcp:8090;` and `resolver 127.0.0.11`, which is Docker's internal DNS: outside Docker, set `$mcp_upstream` to the MCP server's address (e.g. `http://127.0.0.1:8090`) and either point `resolver` at a DNS server you use or remove the line if the address is an IP.

**Using another reverse proxy** (Caddy, Traefik, a load balancer)? Forward these paths, with the `Host`, `X-Forwarded-For` and `X-Forwarded-Proto` headers:

| Path | To | Notes |
|---|---|---|
| `/api/` | API (`:8080`) | upload limit 55 MB |
| `/.well-known/oauth-*` (prefix) | API (`:8080`) | without it, MCP clients quietly keep using the legacy sign-in |
| `/mcp` (exact) | remote MCP server (`:8090`) | only with remote MCP on; no response buffering, 300 s read timeout, 16 MB body limit |
| `/.well-known/oauth-protected-resource` and `/.well-known/oauth-protected-resource/mcp` (exact) | remote MCP server (`:8090`) | only with remote MCP on; must win over the `/.well-known/oauth-*` prefix rule |
| `/healthz`, `/readyz` | API (`:8080`) | |
| everything else | `html/`, falling back to `index.html` | |

Example Nginx setup:

```sh
cp nginx.conf /etc/nginx/sites-available/taskwondo
ln -s /etc/nginx/sites-available/taskwondo /etc/nginx/sites-enabled/
# Edit the file: update root path, proxy_pass address, server_name
nginx -t && systemctl reload nginx
```

## 7. Health Checks

- **Liveness:** `GET /healthz` — returns `200` if the process is running
- **Readiness:** `GET /readyz` — returns `200` when the database is reachable

## 8. OAuth sign-in for apps

The API includes an OAuth 2.1 authorization server. Apps — first of all the Taskwondo MCP server — sign users in through the browser and get short-lived, refreshing tokens grouped into per-device sessions, which users see and revoke under **Preferences → Authentication → Connected apps**. It is on by default and needs two things from the deployment:

- **`BASE_URL` must be exactly the URL users open** (scheme, host and port, no trailing slash). It is the OAuth issuer, and clients compare it with the URL they were configured with. On a mismatch the MCP server falls back to the legacy sign-in (a permanent API key) and tells the user to ask you to fix `BASE_URL`.
- **`/.well-known/oauth-*` must reach the API** through your reverse proxy (section 6). Otherwise the SPA answers those paths and clients quietly keep using the legacy sign-in.

| Variable | Default | Meaning |
|---|---|---|
| `OAUTH_SERVER_ENABLED` | `true` | `false` turns the authorization server off: OAuth tokens stop working and clients use the legacy sign-in. Users can still list and revoke their connected apps |
| `OAUTH_RATE_LIMIT` | `120` | Requests per IP per minute to the token, revoke and (with remote MCP on) registration endpoints |
| `OAUTH_RATE_BURST` | `30` | Burst for the above |

**Check after upgrading**, with `H` the public URL (e.g. `H=https://taskwondo.example.com`):

| Check | Command | Expected |
|---|---|---|
| Authorization-server metadata | `curl -s $H/.well-known/oauth-authorization-server \| jq -r .issuer` | `$H` exactly |
| API resource | `curl -s $H/.well-known/oauth-protected-resource/api \| jq -r .resource` | `$H/api` (HTML or an error means the proxy isn't forwarding the path) |
| Challenge | `curl -si $H/api/v1/auth/me \| grep -ci '^www-authenticate: Bearer resource_metadata='` | `1` |
| Startup | API log | `oauth: authorization server on` with `issuer` equal to `$H` |

## 9. Remote MCP server

The remote MCP server (`taskwondo-mcp serve`) serves Taskwondo's MCP tools at `$H/mcp` over MCP Streamable HTTP, so hosted assistants — Claude.ai, ChatGPT and other MCP connectors — can use Taskwondo with nothing installed locally. It is **optional and off by default**. Turning it on opens an anonymous client-registration endpoint (connectors need it) and only works with a **public HTTPS `BASE_URL`** that the connector platforms' servers can reach.

It is an OAuth resource server: connectors sign their users in through the normal Taskwondo consent page and get tokens that only the MCP server accepts. For every request it exchanges the connector's token with the API for a five-minute API token, authenticating with a client secret that only the API and the MCP server hold. The API refuses connector tokens on every route.

### With Docker Compose

`./install.sh --docker` asks whether to enable it. To do it by hand, add to `.env`:

```sh
COMPOSE_PROFILES=remote-mcp
OAUTH_MCP_CLIENT_SECRET=<output of: openssl rand -hex 32>
```

make sure `BASE_URL` is the public HTTPS URL, and run `docker compose up -d`. The `mcp` service never loads `.env`: it receives only `BASE_URL` (as its resource and issuer) and the secret.

### Without Docker

Set `OAUTH_MCP_CLIENT_SECRET` in the API's `.env` and restart the API. Run `bin/taskwondo-mcp serve` as its own service, with its own environment (do not give it the API's `.env`; it needs none of those secrets):

```ini
# /etc/systemd/system/taskwondo-mcp.service
[Unit]
Description=Taskwondo remote MCP server
After=network.target taskwondo-api.service

[Service]
Type=simple
Environment=TASKWONDO_API_URL=http://127.0.0.1:8080
Environment=TASKWONDO_MCP_RESOURCE_URL=https://taskwondo.example.com/mcp
Environment=TASKWONDO_MCP_ISSUER=https://taskwondo.example.com
Environment=TASKWONDO_MCP_TRUSTED_PROXIES=127.0.0.1/32
EnvironmentFile=/opt/taskwondo/mcp.env
ExecStart=/opt/taskwondo/bin/taskwondo-mcp serve
Restart=on-failure
User=taskwondo

[Install]
WantedBy=multi-user.target
```

with `/opt/taskwondo/mcp.env` (mode `0600`) holding `TASKWONDO_MCP_CLIENT_SECRET=<the same secret>`. It listens on `:8090` (`TASKWONDO_MCP_ADDR`). Forward `/mcp` and the two MCP metadata paths to it (section 6).

| Variable (MCP server) | Default | Meaning |
|---|---|---|
| `TASKWONDO_API_URL` | required | The API as the MCP server reaches it — an internal address, never the public URL |
| `TASKWONDO_MCP_RESOURCE_URL` | required | `$H/mcp`; must equal the API's `OAUTH_MCP_RESOURCE_URL` |
| `TASKWONDO_MCP_ISSUER` | scheme and host of the resource | Must equal the API's issuer (`BASE_URL`) |
| `TASKWONDO_MCP_CLIENT_SECRET` | required | Equal to the API's `OAUTH_MCP_CLIENT_SECRET`; missing or malformed refuses startup |
| `TASKWONDO_MCP_ADDR` | `:8090` | Listen address |
| `TASKWONDO_MCP_RATE_LIMIT` / `_BURST` | `300` / `60` | Requests per minute per client IP on `/mcp` |
| `TASKWONDO_MCP_TRUSTED_PROXIES` | `127.0.0.0/8,::1/128,172.16.0.0/12` | CIDRs whose `X-Forwarded-For` it believes (loopback and Docker's private range by default); outside Docker, your proxy's address |
| `TASKWONDO_MCP_TRUSTED_PROXY_HOPS` | `1` | Trusted proxies in front of it; the client is the entry this many positions from the right of `X-Forwarded-For` |
| `TASKWONDO_MCP_MAX_CONCURRENT_ATTACHMENTS` | `2` | Attachment uploads and downloads (and other large requests) handled at once; the rest wait up to 30 s, bounding memory |
| `TASKWONDO_MCP_MAX_ATTACHMENT_BYTES` | `10485760` | Largest attachment moved inline through the upload and download tools |

| Variable (API) | Default | Meaning |
|---|---|---|
| `OAUTH_MCP_CLIENT_SECRET` | unset | Set (at least 32 characters of `[A-Za-z0-9_-]`) means remote MCP is on. A malformed value is ignored with an error log and remote MCP stays off |
| `OAUTH_MCP_CLIENT_SECRET_PREVIOUS` | unset | Also accepted, during a rotation |
| `OAUTH_MCP_RESOURCE_URL` | `<BASE_URL>/mcp` | The MCP resource identifier |
| `OAUTH_REGISTER_RATE_LIMIT` / `_BURST` | `10` / `5` | Per-IP limit on client registration, on top of `OAUTH_RATE_LIMIT` |
| `OAUTH_EXCHANGE_RATE_LIMIT` / `_BURST` | `120` / `30` | Successful token exchanges per minute per connector grant |
| `OAUTH_EXCHANGE_FAILURE_LIMIT` / `_BURST` | `600` / `100` | Refused token exchanges per minute, server-wide |

### Checking an install

| Check | Command | Expected |
|---|---|---|
| API side on | API log | `oauth: remote mcp on` with `resource` = `$H/mcp` and `secrets` = `1` |
| MCP server on | `docker compose logs mcp` (or its journal) | `token exchange enabled as client taskwondo-mcp-remote` |
| MCP metadata | `curl -s $H/.well-known/oauth-protected-resource/mcp \| jq -r .resource` | `$H/mcp` |
| Challenge | `curl -si -X POST $H/mcp \| grep -ci '^www-authenticate: Bearer resource_metadata='` | `1` |
| Issuers agree | `curl -s $H/.well-known/oauth-authorization-server \| jq -r .issuer` | `$H`, equal to the MCP metadata's `authorization_servers[0]` |
| Registration | `curl -s $H/.well-known/oauth-authorization-server \| jq -r .registration_endpoint` | `$H/api/v1/oauth/register` |

A `404` on the MCP metadata means the profile is off or the proxy lacks the MCP paths; `oauth: remote mcp off` means the API has no valid secret; a different issuer means `BASE_URL` isn't the URL users and connectors open, and connectors will reject the authorization server. A `503` from `/mcp` means the MCP server cannot exchange tokens with the API: the API is down, or the two secrets differ (the MCP server logs `token exchange refused: HTTP <status> error=<code>`).

### Connector traffic and `OAUTH_RATE_LIMIT`

Connector platforms call the token and registration endpoints from their own servers, from a handful of shared IP addresses, so on a busy install many users' connectors share one per-IP bucket. If connectors get `429` answers (`temporarily_unavailable`) from `/api/v1/oauth/token`, raise `OAUTH_RATE_LIMIT` and `OAUTH_RATE_BURST`. The MCP server's own exchanges are not charged to that limit.

### Rotating the client secret

Two phases, so no exchange is refused in between:

1. In `.env`, set `OAUTH_MCP_CLIENT_SECRET_PREVIOUS` to the current value and `OAUTH_MCP_CLIENT_SECRET` to a new one (`openssl rand -hex 32`).
2. `docker compose up -d api mcp`. The API now accepts both (`secrets` = `2` in its log), and the MCP server uses the new one.
3. Once the MCP server is up, remove `OAUTH_MCP_CLIENT_SECRET_PREVIOUS` and run `docker compose up -d api` (`secrets` = `1`).

A changed environment needs `up -d`, not `restart`. An MCP server briefly holding a secret the API does not accept answers `503`, never `401`, so a botched rotation is an outage to fix, not a sign-out of every connected user.

### Turning it off

Remove `remote-mcp` from `COMPOSE_PROFILES`, unset `OAUTH_MCP_CLIENT_SECRET`, then `docker compose up -d --remove-orphans`. Registration and token exchange disappear and connector tokens stop working at once; nginx answers `404` on `/mcp`. The connectors' grants stay listed under Connected apps until their users revoke them or they expire. Turning it back on, even with a new secret, brings existing connector sessions back as long as their refresh tokens are still alive.

## 10. Client IP behind proxies (`TRUSTED_PROXIES`)

The API's rate limits (sign-in, OAuth, invites) are per client IP. It believes `X-Forwarded-For` only from proxies listed in `TRUSTED_PROXIES` (comma-separated CIDRs; default `127.0.0.0/8,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,::1/128,fc00::/7`, which covers the nginx container and a proxy on the same host or LAN). From a trusted peer it takes the entry `TRUSTED_PROXY_HOPS` positions from the right of the header (default `1`: the address the bundled nginx saw), so a client cannot choose its own IP by sending the header itself — not even from a private address. `X-Real-IP` is used only from a trusted peer that sent no `X-Forwarded-For`.

If another proxy, load balancer or CDN sits in front of nginx, **set `TRUSTED_PROXY_HOPS=2`** (one more per additional proxy) and add its ranges to `TRUSTED_PROXIES`; otherwise its address is taken as the client, and every user behind it shares one rate-limit bucket. Trust only ranges you control or that the provider publishes: a trusted range can claim any client address.
