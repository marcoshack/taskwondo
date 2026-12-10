# Unreleased

Browser sign-in for apps through a new OAuth 2.1 authorization server — the MCP server now gets a revocable, per-device session instead of minting a permanent API key — and an optional remote MCP server that lets Claude.ai, ChatGPT and other hosted assistants use Taskwondo as a connector.

## New Features

- **Browser sign-in creates a revocable session** — the MCP server's `login` tool now signs in through an OAuth consent page and gets short-lived, refreshing tokens instead of a permanent `CLI: claude-code` API key. Each sign-in is one session per device; `logout` actually ends it on the server
- **Connected apps** — a new tab under **Preferences → Authentication** lists every app signed in to your account, each device session under it with its user agent and last use; sign one device out or revoke the app
- **Remote MCP server (optional)** — `taskwondo-mcp serve` serves the same tools at `https://<your Taskwondo>/mcp` for Claude.ai (Settings → Connectors → Add custom connector), ChatGPT (developer mode connectors) and any MCP client that implements the MCP authorization spec. Connectors register themselves, users approve them on the consent page (which shows the host the connector connects from), and they appear under Connected apps. Their tokens work only at `/mcp`; the remote server never forwards them to the API. Off by default; see "For operators" below
- **Remote-mode tools** — attachments are uploaded and downloaded inline (up to 10 MiB), and every namespace-aware tool takes an optional `namespace` argument (also in the local server, where it overrides `set_namespace` for one call)

## For existing users

- **Your API keys keep working**, including the `CLI: claude-code` keys older MCP builds created, and an MCP server that already has one keeps using it until you run `login` again. After that you can delete the old keys under **Preferences → Authentication → API Keys**
- **Older MCP builds keep working unchanged** against this server, and the new MCP build keeps working against older servers (it falls back to the previous sign-in)
- API keys remain the credential for unattended scripts and machines without a browser (`TASKWONDO_API_KEY`, or the API key field of the Claude Desktop bundle)

## Security

- **API keys can no longer obtain a browser session.** `POST /api/v1/auth/refresh` and `POST /api/v1/auth/change-password` now require a web session; an API key gets `403` (`requires_web_session`). Previously a leaked `twk_` key could be turned into a browser JWT or used to change the account password
- **Resetting or changing a password signs out every connected app** — the forgot-password reset, an admin password reset, and a user's own password change revoke all of that user's OAuth sessions, including connectors
- **The API no longer trusts a client-supplied `X-Forwarded-For`.** It used the leftmost entry, which any client can forge through nginx, to pick its rate-limit bucket. It now believes the header only from trusted proxies and takes the address the nearest proxy saw (see `TRUSTED_PROXIES` and `TRUSTED_PROXY_HOPS` below)
- **Connectors never act with instance-admin rights**: a token a hosted connector holds acts as a regular user even for an administrator, so a third-party platform can't reach every namespace. The local Taskwondo MCP server keeps the user's role, as an API key does
- **OAuth tokens can't manage credentials** — an app's token is refused on API-key management, password and session routes, consent, Connected apps changes, social-login unlinking, `/admin` and `/metrics`

## For operators

- **`BASE_URL` must be exactly the URL users open** (scheme, host, port, no trailing slash). It is now also the OAuth issuer; on a mismatch, MCP clients fall back to the old sign-in and tell the user to ask you to fix it
- **Own reverse proxy?** Forward `/.well-known/oauth-*` to the API, or MCP clients quietly keep using the old sign-in (the bundled `nginx.conf` does this). See `MANUAL_INSTALL.md` section 6 for the path table and section 8 for the post-upgrade checks
- **New: `TRUSTED_PROXIES`** — comma-separated CIDRs whose `X-Forwarded-For` the API believes; the default covers loopback and the private ranges, which fits the bundled nginx and a proxy on the same host or LAN. **Behaviour change:** if another proxy, load balancer or CDN sits in front of nginx, set `TRUSTED_PROXY_HOPS=2` and add its ranges, or every user behind it shares one rate-limit bucket (`MANUAL_INSTALL.md` section 10)
- **New OAuth settings**: `OAUTH_SERVER_ENABLED` (default `true`; `false` turns the authorization server off and clients use the old sign-in), `OAUTH_RATE_LIMIT` / `OAUTH_RATE_BURST` (default `120` / `30` per IP per minute on the token, revoke and registration endpoints) `OAUTH_REGISTER_RATE_LIMIT` / `OAUTH_REGISTER_RATE_BURST` (default `10` / `5`) `OAUTH_REGISTER_MAX_PENDING` (default `10000` registered connectors nobody has approved yet; unapproved registrations are deleted after 24 hours) and `OAUTH_REGISTER_MAX_PENDING_PER_IP` (default `50` per registering address)
- **Remote MCP server** — new image `ghcr.io/marcoshack/taskwondo/mcp`, a `remote-mcp` Compose profile, and `OAUTH_MCP_CLIENT_SECRET` shared by the `api` and `mcp` services. `./install.sh --docker` asks whether to enable it; on an existing install, add `COMPOSE_PROFILES=remote-mcp` and `OAUTH_MCP_CLIENT_SECRET=$(openssl rand -hex 32)` to `.env` and run `docker compose up -d`. It needs a public HTTPS `BASE_URL`. If connectors hit `429` on the token endpoint, raise `OAUTH_RATE_LIMIT`. Secret rotation, turning it off and the install checks are in `MANUAL_INSTALL.md` section 9. The `mcp` container never loads `.env`
- **`docker/nginx.conf`** gains `resolver 127.0.0.11` and the `/mcp` locations, which answer `404` while the `mcp` container is not running. If you copied the file for a non-Docker setup, see `MANUAL_INSTALL.md` section 6
- The `api` service in `docker-compose.yml` now has a healthcheck on `/healthz`, and the server release bundle includes `bin/taskwondo-mcp`
- Database migrations `000063_create_oauth_server`, `000064_remote_mcp` and `000065_oauth_clients_registered_by_ip_index` add new tables, nullable columns and an index only; they run automatically on startup

---

# v0.4.1

A Cmd/Ctrl+K command palette that merges navigation with search, macOS development support, a hardened Go API with stricter validation and rate limiting, MCP server binaries cross-compiled for Linux, macOS, and Windows, and an MCPB bundle that now installs on Claude Desktop for macOS.

## New Features

- **Command palette (Cmd/Ctrl+K)** — one palette for navigation and search: jump to any section of the active project, your personal pages, preferences, System Settings, another project or another namespace, with entity results (work items, milestones, queues, teams, comments, attachments) for the active project below; a second Cmd/Ctrl+K or Escape closes it
- **Retired shortcuts** — `g k` is replaced by Cmd/Ctrl+K, and `g p` is gone: the project switcher itself is unchanged on the project badge in the nav, and the palette lists every project and namespace from anywhere. `g i`, `g o` and `/` are unchanged
- **macOS development support** — `README_DEV.md` with Colima setup; `install.sh` and Makefile made portable for macOS's default Bash 3.2; `GOPROXY` plumbed through Docker builds
- **Cross-platform MCP server binaries** — `taskwondo-mcp-linux-amd64`, `taskwondo-mcp-darwin-arm64`, and `taskwondo-mcp-windows-amd64.exe` built via Go cross-compile from any host
- **MCPB bundle for Claude Desktop on macOS** — bundle now ships both Windows and macOS (Apple Silicon) binaries via `platform_overrides`; previously Windows-only

## Improvements

- **Unified admin Directory page** — `/admin/users` and `/admin/project-overview` merged into `/admin/directory` with Users / Projects / Namespaces / Settings tabs; old routes redirect with `?tab=` query params
- **Go API hardening (TF-64)** — error code constants replacing ~460 literal strings across handlers; shared `parseUUIDParam` / `unmarshalField` / `unmarshalNullableUUID` helpers; functional-options DI for `WorkItemService`; `JOIN users` replaces correlated subqueries on the work items list path; partial indexes for soft-delete queries
- **Input validation and size limits** — enforced max title/description/label/custom-field sizes on work items; reject oversize FTS and semantic search queries
- **Rate limits on unauthenticated endpoints** — `/auth/{provider}` (OAuth URL) and `/invites/{code}` (invite info) were previously unlimited
- **Stricter resource-path matching** — `resourceFromPath` no longer false-matches a project key or namespace slug literally named `items`

## Bug Fixes

- Surface validation errors from `workitem` / `time-entry` / `queue` / `team` / `milestone` Update handlers (previously dropped silently when `json.Unmarshal` returned `nil`)
- Propagate `custom_fields` unmarshal errors so corrupt DB rows no longer deserialize to an empty map
- Check `RowsAffected()` errors in watcher, inbox, OAuth account, and stats repositories (previously discarded with `_`)

---

# v0.4.0

Customer portal with support queues, teams and on-call rotations, email-based namespace invites, password reset flow, a dedicated authentication preferences page, and a tab-based reorganization of project and namespace settings.

## New Features

- **Support queues with customer portal** — customers can submit and track tickets through a dedicated portal sidebar, with project stickiness, own-items search scoping, and role-scoped access
- **Teams** — group users into teams with member management, dedicated detail pages, and usage in escalation lists
- **On-call rotations** — define rotations with schedule projections, overrides, and team-aware escalation routing
- **Email-based namespace invites** — invite users to namespaces via email; pending invites shown in member lists and surfaced for registered users instead of auto-adding
- **Unified invites table** — `project_invites` and `namespace_invites` merged into a single invites table
- **Password reset flow** — self-service reset from the login screen
- **Authentication preferences page** — dedicated page in User Preferences for credentials and OAuth connections
- **Queue items redesign** — queue detail page now matches the work items list layout
- **Teams/queues/milestones search** — these entity types now appear in FTS and semantic search results
- **Search modal persistence** — query and results persist across open/close
- **On-call email context** — notification emails now include project context and a link to the schedule
- **Inbox refresh and filters** — refresh button on work items page, `work_item_id` filter on inbox, cross-namespace projects in inbox filter and New Item modal
- **Mailpit dev service** — local SMTP inbox for email testing in the dev environment

## Improvements

- **Settings reorganization** — Namespace Settings split into General/Users tabs, Project Settings split into tabs, Workflows page split into Workflow and Escalation tabs
- **Unified Add User search** — project Settings/Users merged into a single search field
- **Portal handling** — removed exclusive portal view; customer role uses the standard sidebar with portal routes
- **Browser tab title** — work item detail pages show the display ID
- **Team pages** — redesigned add-member flow, on-call buttons, and improved mobile responsiveness
- **Page spacing** — unified to `space-y-6` across all settings pages
- **Bulk preference fetch** — user preference requests deduped into one bulk call
- **Dependency pinning** — web dependencies pinned to exact versions from lockfile; Renovate config added for automated updates
- **Untagged image cleanup** — switched to `dataaxiom/ghcr-cleanup-action` with matrix fault tolerance
- **`make dev-stop`** — convenience target to stop all dev services

## Bug Fixes

- Fix post-accept redirect for project invites in non-default namespaces
- Fix notification email links for non-default namespaces
- Fix stale namespace slug in keyboard shortcut navigation
- Fix cross-namespace routing in CreateWorkItem modal and watchlist
- Fix infinite loading when opening cross-namespace work items
- Fix inbox icon not showing as active for completed work items
- Fix inbox project filter dropdown opening to wrong side
- Fix portal-only detection, stale project key, and admin render crash
- Fix role dropdown overflowing viewport when near bottom of page
- Fix vertical scrollbar on tab containers
- Add missing `search.entityType.team` i18n key across all languages
- Fix various flaky E2E tests (SPA transition race, namespace toggle conflicts, board view race, search modal timing, authentication tab-switch)

---

# v0.3.0

Namespace multi-tenancy, AI-powered semantic search, SLA breach monitoring with escalations, Prometheus observability, user profiles with avatars, admin dashboards, CI/CD with GitHub Actions, and 130+ commits across the full stack.

## New Features

- **Namespace multi-tenancy** — organize projects under namespaces with URL-scoped paths, custom icons/colors, ownership limits, per-user namespace filtering, and cross-namespace project switcher
- **Semantic search** — pgvector + Ollama embeddings with Ctrl+K global search modal, FTS fallback, deep-linking, and result snippets
- **Unified search endpoint** — combined FTS and semantic search behind `/api/v1/search` with status, display ID, and namespace in results
- **SLA breach monitoring** — email notification engine for SLA breaches with escalation lists, per-type assignment, and priority-based SLA targets
- **Prometheus metrics** — `/metrics` endpoint with gauge metrics for resource counts (projects, users, work items, etc.)
- **User profiles** — profile page with display name and avatar management, avatars shown across all UI locations
- **Milestone dashboard** — dedicated milestone page with stats API and progress visualization
- **Admin dashboard** — Projects & Namespaces inspection page with stats summary on the admin Projects page
- **System API keys** — resource-based permissions for system-level API keys (distinct from user API keys)
- **Email project invites** — invite users to projects via email with notification delivery
- **UI layout modes** — Expanded and Centered layout options for different screen preferences
- **Children progress** — parent work items show progress bar based on children completion
- **Activity graph time range** — custom time range selector with persistent period preference
- **Mention search modal** — replaced `@` autocomplete with mini search modal using unified search
- **Localized API errors** — API error messages returned with error keys for client-side i18n
- **Namespace deny list** — reserved slugs and project keys blocked from user creation

## Improvements

- **CI/CD pipeline** — GitHub Actions with build, test, smoke test, Docker publish to GHCR, nightly releases, and tagged versioned releases
- **Completed item styling** — strikethrough preference toggle and done/cancelled visual effect across all views (list, board, cards)
- **Unified top bar layout** — consistent search bar and action row across Inbox, Watchlist, and Work Items pages
- **Inbox enhancements** — project filter, refresh button with auto-refresh, highlight previously opened items, back-to-source navigation
- **Email notifications** — remaining notification types implemented, sent in user's preferred language, assignee names resolved in watcher emails
- **Board view** — navigation chevrons for horizontal scrolling, Backlog status ordering fix
- **Mobile responsiveness** — milestone in detail metadata, reworked mobile top bar, rem-based toolbar heights
- **Project privacy** — admin option to hide non-member projects, extended to filter namespaces
- **Project switcher** — all-namespaces toggle, show projects across all namespaces, auto-select current namespace in New Project modal
- **Search result navigation** — uses result's namespace for correct routing
- **Admin workflow routes** — moved system workflow endpoints to `/api/v1/admin/workflows`
- **User scoping** — `/api/v1/users` scoped to co-project members for privacy
- **API key rename** — ability to rename existing API keys
- **MCP server** — MCPB bundle for Claude Desktop on Windows, milestone filter and labels in `list_work_items`, namespace support
- **Expired token cleanup** — periodic background job to purge expired email verification tokens
- **Notification preferences** — "Added to project" notification moved to global preferences

## Bug Fixes

- Fix SLA ordering and backfill on policy creation
- Fix retroactive SLA notifications and duplicate email race condition
- Fix "Project not found" flash when switching namespaces
- Fix namespace icon not showing in New Project modal
- Fix sidebar namespace badge not showing after creation
- Fix duplicate `display_id` constraint violation across namespaces
- Fix namespace settings mobile icon spacing
- Fix mention modal positioning on scrolled pages
- Fix reporter name showing UUID for non-member users
- Fix missing `backlog → in_progress` workflow transition
- Fix "Back to..." link to return to source page instead of list
- Fix inbox search box losing focus while typing
- Fix refresh button height mismatch on mobile Inbox
- Fix attachment list filename overflow on mobile
- Fix modal header text overlapping action icons on mobile
- Fix top bar overflow on User Preferences on mobile
- Fix missing bottom border on DataTable
- Strengthen email validation in registration
- Backfill `resolved_at` for work items resolved before the field was managed
- Fix various flaky E2E tests (namespace, notifications, keyboard shortcuts, board view)

---

# v0.2.0

Major productivity features for daily work item management, project invite links, background job processing with NATS JetStream, an MCP server for AI tool integration, broader authentication options, and 100+ automated E2E tests.

## New Features

- **Time tracking** — log time entries on work items with duration, description, and start time
- **Work item watchers** — watch items and receive notifications on changes and comments
- **Personal inbox** — "Work Next" queue for triaging and prioritizing your own work, with reordering
- **Saved searches** — save and reorder work item filter combinations for quick access
- **Email notifications** — assignment and watcher notifications via SMTP
- **MCP server** — Model Context Protocol integration with full API coverage (work items, comments, relations, attachments, time entries, inbox, milestones)
- **Project invite links** — share a link to let users join a project with a specific role
- **Project activity graph** — stats timeline on the project overview page (feature-toggled)
- **Mermaid diagrams** — render mermaid syntax in markdown fields
- **Description preview** — expandable description snippets in list view
- **Async worker system** — background job processing with NATS JetStream
- **Email registration** — self-service sign-up with email verification, configurable in auth settings
- **OAuth providers** — GitHub and Microsoft OAuth sign-in alongside existing Discord and Google
- **OAuth provider ordering** — configure the display order of sign-in providers
- **Welcome onboarding** — carousel walkthrough for new users

## Improvements

- **Data export/import** replaced with `pg_dump`/`pg_restore` + `mc mirror` for reliability
- **Admin workflow management** in system settings
- **Viewer role enforcement** — read-only access, prevented from assignment
- **API key management** with scoped permissions in user preferences
- **Activity diffs** — full multiline diffs with line-level and word-level highlighting on click
- **Resizable table columns** with persistent widths per user
- **Assignee filter** shows project members with search
- **Status filter** quick-select links for Open and Closed
- **Multi-value milestone filter** with back-to-list persistence
- **Milestone cards** show time estimate/spent totals
- **Work item form** requires type selection before filling fields
- **Tooltips, click-to-copy, and visibility info** on work item detail page
- **Workflow status translations** in settings pages
- **Responsive card view** for screens under 1024px (tablets in portrait, phones)
- **E2E test infrastructure** — fully containerized Playwright tests with `make test-e2e`
- **i18n test** to detect untranslated keys automatically

## Bug Fixes

- Fix milestone progress counter using `resolved_at` instead of workflow category lookup
- Preserve original URL across login redirect
- Fix project member list overflow on mobile
- Fix OAuth toggle enabled without provider configuration
- Fix keyboard shortcut `g then i` navigating to wrong route
- Fix paste/drop image upload in comment edit mode
- Fix SLA color feedback when paused
- Auto-reset status when changing work item type across workflows
- Fix new work items defaulting to Backlog instead of Open
- Fix filter state persistence across navigation and reload
- Fix saved search dropdown causing filter row layout shift
- Fix milestone dropdown missing in mobile properties modal
- Fix relations form layout cropping on mobile
- Fix various mobile layout issues (comments, time entries, cards, sidebar, menus)

---

# v0.1.0

First public release of Taskwondo, a self-hosted project management and issue tracking tool.

## Core Platform

- **REST API** built in Go with JWT authentication and API key support
- **React frontend** with Tailwind CSS, served via Nginx
- **PostgreSQL** for data storage with auto-running migrations
- **MinIO/S3** for file attachment storage
- **Docker Compose** deployment with a single `install.sh` setup script
- **Manual installation** option with standalone binary and static web bundle

## Project Management

- Create multiple projects with unique keys (e.g. `PROJ`)
- Role-based membership: owner, admin, member
- Per-project workflows with customizable statuses and transitions
- Per-type workflow mappings (different workflows for tasks, bugs, etc.)
- Milestones with progress tracking and due dates
- Queues for organizing incoming work (support, alerts, feedback)

## Work Items

- Tasks, bugs, stories, and epics with sequential per-project numbering (PROJ-1, PROJ-2, ...)
- Priority levels, complexity estimation, labels, assignees, and due dates
- Full-text search across titles and descriptions
- Cursor-based pagination with filtering by type, priority, status, assignee, and milestone
- Sortable columns in list view
- Kanban board view with drag-and-drop status changes
- Comments with markdown support, edit history, and paste-to-upload
- Work item relations (blocks, relates to, duplicates) with cross-project support
- Activity timeline with field change diffs
- File attachments with preview modal and inline images
- Copy work item summary as markdown
- SLA tracking with business hours, timezone support, and deadline column

## Authentication & Security

- Email/password login with bcrypt hashing
- Discord OAuth integration (optional)
- JWT tokens with configurable expiry and refresh
- API keys (`twk_` prefix) with SHA-256 hashed storage
- Rate limiting on auth endpoints
- Admin-only workflow and system mutations

## User Experience

- Dark theme with system, light, and dark modes
- Configurable font size (small, normal, large)
- Collapsible sidebar with keyboard shortcuts (`?` for help modal)
- Project switcher modal with arrow key navigation
- Inline editing for titles, descriptions, and metadata fields
- Comment draft preservation across tab switches
- `@` mention links to projects and work items
- Responsive mobile layout with touch-friendly controls

## Internationalization

9 languages: English, Portuguese, Spanish, French, German, Japanese, Chinese, Korean, and Arabic (with RTL support).

## Administration

- System settings with configurable brand name
- User management: create users, set roles, temporary passwords
- Data export/import for backup and restore
