# Taskwondo — Self-Hosted Task & Project Management [![CI](https://github.com/marcoshack/taskwondo/actions/workflows/ci.yml/badge.svg)](https://github.com/marcoshack/taskwondo/actions/workflows/ci.yml)

A self-hosted, open-source project management and issue tracking platform. Namespaces, kanban boards, customizable workflows, semantic search, email notifications, AI integration via MCP, and 9 languages — all included out of the box. Deploy with a single Docker Compose command. No paid tiers, no strings attached. Your backlog doesn't stand a chance! 🥋

Try it out at https://taskwondo.org/

Join our Discord server: https://discord.gg/mUAag4CtBH

## Screenshots

<p align="center">
  <img src="docs/screenshots/taskwondo-project-overview.png" width="46%" />
  <img src="docs/screenshots/taskwondo-workitems.png" width="46%" />
  <img src="docs/screenshots/taskwondo-milestone-dashboard.png" width="46%" />
  <img src="docs/screenshots/taskwondo-systemsettings-authentication.png" width="46%" />
</p>


<p align="center">
  <img src="docs/screenshots/taskwondo-mobile-project_overview.png" width="15%" />
  <img src="docs/screenshots/taskwondo-mobile-items.png" width="15%" />
  <img src="docs/screenshots/taskwondo-mobile-item-activities.png" width="15%" />
  <img src="docs/screenshots/taskwondo-mobile-milestones.png" width="15%" />
  <img src="docs/screenshots/taskwondo-mobile-milestones-details.png" width="15%" />
  <img src="docs/screenshots/taskwondo-mobile-workflows.png" width="15%" />
</p>

See [more screenshots](docs/overview.md) for a full walkthrough of features.

## Features

### Projects & Organization

- **Namespaces** for multi-tenant workspaces with icons, colors, and role-based membership
- **Projects** with role-based membership (owner, admin, member) and unique keys (e.g. `PROJ`)
- **Milestones** with progress tracking, due dates, and stats dashboard
- **Queues** for organizing incoming work (support, alerts, feedback)

### Work Items

- **Tasks, bugs, tickets, feedback, and epics** with per-project sequential numbering (`PROJ-1`, `PROJ-2`)
- **Parent/child hierarchy** with child progress tracking
- **Complexity estimation** (story points) with per-project configurable values
- **Time tracking** with descriptions per entry

### Views & Search

- **Kanban board** with drag-and-drop status changes, or list view with sortable columns
- **Command palette** (Cmd/Ctrl+K) — jump to any page, project or namespace, plus search with semantic search (pgvector + Ollama) and full-text fallback
- **Personal Inbox** with reordering, project filter, and auto-refresh
- **Watchlist** page for tracked items with list and board views
- **Milestone dashboard** with status breakdown and progress visualization
- **Activity timeline** with field change diffs
- **Activity graph** with custom time range selector

### Collaboration

- **Comments** with markdown, edit history, and paste-to-upload images
- **@ mentions** for referencing projects and work items
- **Relations** — blocks, relates to, duplicates — with cross-project support
- **Watchers** with change notifications
- **Email notifications** in the user's preferred language
- **Email-based project invites** with invite codes

### Files & Content

- **File attachments** with preview modal and inline images
- **Copy as Markdown** for work item summaries
- **Data export/import** for backup and restore

### Workflows

- **Customizable workflows** — define statuses, transitions, and per-type workflow mappings
- **SLA tracking** with business hours, timezone support, and deadline indicators

### Authentication & Security

- **JWT + API keys** (`twk_` prefix) for programmatic access
- **OAuth 2.1 authorization server** — apps such as the MCP server sign in through your browser and get revocable, per-device sessions listed under Connected apps
- **OAuth login** — Discord, Google, GitHub, Microsoft
- **System API keys** with per-resource permissions and expiration
- **Email verification** with invite code support
- **Rate limiting** on authentication endpoints

### Integrations & Monitoring

- **MCP server** (50+ tools) for AI/LLM integration — local (Claude Code, Claude Desktop) or remote, as a connector for Claude.ai, ChatGPT and other hosted assistants
- **Prometheus metrics** endpoint with resource count gauges

### Customization & UI

- **9 languages** — English, Portuguese, Spanish, French, German, Japanese, Chinese, Korean, Arabic (RTL)
- **Dark mode**, configurable font size, expanded/centered layout modes
- **Configurable brand name** in system settings
- **Keyboard shortcuts**, responsive mobile layout

## Tech Stack

| Component | Technology |
|-----------|------------|
| API | Go (chi router) |
| Database | PostgreSQL 16 |
| Frontend | React + TypeScript + Vite + Tailwind CSS |
| Storage | S3-compatible ([Silo](https://github.com/pgsty/silo), a MinIO fork, included) |
| Events | NATS JetStream |
| Auth | JWT + API keys + OAuth 2.1 tokens for apps, optional social login (Discord, Google, GitHub, Microsoft) |
| Deployment | Docker Compose (5 containers) |

## Quick Start

```bash
git clone https://github.com/marcoshack/taskwondo.git
cd taskwondo
./install.sh --docker    # generates .env, pulls images, starts services
```

Then open [http://localhost:3000](http://localhost:3000) and log in with the admin credentials printed by the installer.

To start Taskwondo automatically on boot, install the included systemd service:

```bash
sudo cp docker/taskwondo.service /etc/systemd/system/
sudo sed -i "s|/path/to/your/taskwondo|$(pwd)|" /etc/systemd/system/taskwondo.service
sudo systemctl daemon-reload
sudo systemctl enable --now taskwondo
```

For manual installation without Docker, see [MANUAL_INSTALL.md](MANUAL_INSTALL.md).

**Upgrading an install that still runs `minio/minio`?** MinIO no longer publishes its
images, and the stack now uses Silo. Follow
[docs/minio-to-silo-migration.md](docs/minio-to-silo-migration.md) to switch in place
without losing attachments.

## MCP Server

Taskwondo includes an [MCP server](https://modelcontextprotocol.io/) with 50+ tools for AI/LLM integration — manage work items, comments, relations, attachments, time entries, inbox, milestones, and more from any MCP-compatible client.

**Downloads** — available on the [Releases](https://github.com/marcoshack/taskwondo/releases) page:

- `taskwondo-mcp-linux-amd64` — MCP server binary (Linux/amd64)
- `taskwondo-mcp-darwin-arm64` — MCP server binary (macOS/arm64, Apple Silicon)
- `taskwondo-mcp-windows-amd64.exe` — MCP server binary (Windows/amd64)
- `taskwondo.mcpb` — MCP bundle for [Claude Desktop](https://claude.ai/download) (Windows + macOS)

There are two ways to use it:

- **Local** — the binary runs on your machine over stdio, for Claude Code and Claude Desktop. It works with any install, including one on a private network or behind a VPN.
- **Remote** — the server's operator enables the remote MCP server, and hosted assistants (Claude.ai, ChatGPT and other MCP connectors) use it at `https://<your Taskwondo>/mcp` with nothing installed locally. See [Adding a connector](#adding-a-connector).

### Signing in

The local MCP server signs in through your browser: run its `login` tool, approve the Taskwondo consent page, and it receives a short-lived, refreshing token. Each sign-in is a **session you can revoke** under **Preferences → Authentication → Connected apps**, and the `logout` tool ends it. Nothing permanent is created.

API keys still work, for machines without a browser and for unattended scripts: set `TASKWONDO_API_KEY` (or the API key field of the Claude Desktop bundle) and the server uses the key instead of signing in. Older MCP builds minted a permanent `CLI: claude-code` API key on every browser sign-in; those keys keep working, and once you have signed in again you can delete them under **Preferences → Authentication → API Keys**.

### Configuring Claude Code

After downloading the MCP binary for your platform (e.g. `taskwondo-mcp-darwin-arm64` on Apple Silicon), make it executable and register it with Claude Code at user scope so it's available across all your projects:

```bash
# 1. Move the binary somewhere on your PATH and make it executable
chmod +x ~/Downloads/taskwondo-mcp-darwin-arm64
mv ~/Downloads/taskwondo-mcp-darwin-arm64 /usr/local/bin/taskwondo-mcp

# 2. Register the server with Claude Code at user scope
claude mcp add taskwondo \
  --scope user \
  --env TASKWONDO_URL=https://taskwondo.example.com \
  -- taskwondo-mcp
```

Then ask Claude to run the Taskwondo `login` tool and approve the page that opens in your browser. To use an API key instead (a machine without a browser), create one under **User Menu → Preferences → Authentication → API Keys** and add `--env TASKWONDO_API_KEY=twk_your_api_key_here` to the command above.

Verify the server is registered and reachable:

```bash
claude mcp list
```

For Claude Desktop, download the `taskwondo.mcpb` bundle from the [Releases](https://github.com/marcoshack/taskwondo/releases) page and open it — Claude Desktop prompts for the URL during install. Leave the API key blank to sign in with your browser.

### Adding a connector

When the operator has enabled the remote MCP server (`install.sh` offers it; see [MANUAL_INSTALL.md](MANUAL_INSTALL.md#9-remote-mcp-server)), hosted assistants connect to `https://taskwondo.example.com/mcp` — use your own Taskwondo URL:

- **Claude.ai** (web, desktop and mobile): **Settings → Connectors → Add custom connector**, with the URL `https://taskwondo.example.com/mcp`. Claude finds Taskwondo's sign-in on its own, registers itself and opens the Taskwondo consent page; approve it signed in as the account the tools should act as.
- **ChatGPT**: in developer mode, create a connector with the MCP server URL `https://taskwondo.example.com/mcp` and OAuth authentication, then approve the consent page the same way.
- **Any other MCP client** that implements the MCP authorization spec (2025-03-26 or later) works the same way.

The consent page shows the host the connector is connecting from (`claude.ai`, `chatgpt.com`, …): only allow it if that is where you are adding it right now. Each connector then appears under **Preferences → Authentication → Connected apps**, where **Revoke** disconnects it.

The connector platform's servers must be able to reach your Taskwondo over the internet, so an install on a private network or behind VPN-only access can't be used by a hosted connector. Use the local MCP server there.

## Development

See [README_DEV.md](README_DEV.md) for development setup instructions (Docker, Colima on macOS, running tests, etc.).

## License

MIT
