# ilnmors-mcp

Unified, read-first homelab MCP (Model Context Protocol, Streamable HTTP) gateway with **Authelia OIDC login**, **PostgreSQL encrypted per-user credential storage**, and a **self-service web UI** served on a physically separate port so each user manages their own homelab API keys without touching infrastructure secrets.

## Goals & Scope

- **One lightweight gateway for 12 homelab services**: runs as a single rootless Python process with **two physically isolated HTTP listeners**:
  - **Internal MCP port (`8090`)**: serves `/mcp/*` and detailed `/healthz` exclusively to Open WebUI inside the VM (`host.containers.internal:8090`). Never proxied to the public internet.
  - **Public Web UI port (`8091`)**: serves `/`, `/auth/*`, `/api/*`, `/static/*`, and minimal `/healthz` behind reverse proxy/Caddy (`https://mcp.example.com`). Mounts zero `/mcp/*` routes.
- **Self-service per-user ACL preservation**: every authenticated app (10/12) requires the requesting user's own API key/token (or OxiCloud DAV App Password). Users add, rotate, test, and delete their own keys directly in the web UI—never handing personal keys to an admin or editing Ansible secrets.
- **Zero cross-user fallback**: admin↔user and user↔user isolation is strictly enforced on every request. Only internal keyless observability backends (`prometheus`, `loki` on admin-only `/mcp/ops`) have no per-user API key.
- **Single `secret_key` convention**: one 32+ byte `secret_key` derives independent subkeys via **HKDF-SHA256** (domain-separated `info`):
  1. `credentials` subkey → encrypts per-user API keys at rest in PostgreSQL using **AES-256-GCM** (random 96-bit nonce per write, AAD bound to `v1:<user_email>:<service>`)
  2. `session` subkey → signs OIDC session cookies (`__Host-` prefix on HTTPS, `HttpOnly`, `SameSite=Lax`, `Secure`)
  3. `oidc-state` subkey → signs short-lived PKCE/state/nonce cookies (5 min TTL, cleared on callback)
  4. `csrf` subkey → derives per-session CSRF tokens bound to session `jti`
- **Compact tool schemas for 64k local LLMs**: split into 4 focused Streamable HTTP endpoints (`/mcp/pim`, `/mcp/knowledge`, `/mcp/home`, `/mcp/ops`) with strict output truncation (`6000` chars default).

## Architecture & Authentication

```text
[User Browser]  ──(HTTPS / Caddy)──▶  :8091 Public Web UI (/, /auth/*, /api/*, /static/*)
                                            │  Authelia OIDC (PKCE S256 + JWKS ID-token verify)
                                            │  AES-256-GCM (HKDF from secret_key)
                                            ▼
                                       PostgreSQL (mcp_db.user_credentials, verify-full TLS)
                                            ▲
[Open WebUI]    ──(Internal VM)────▶  :8090 Internal MCP (/mcp/*, Bearer auth_token + X-OpenWebUI-User-*)
                                            │
                            (requesting user's decrypted per-app API key)
                                            ▼
                                   Homelab Services (12)
```

### Route & Security Boundaries

1. **Internal MCP listener (`server.port`, default `8090`)**:
   - Serves only `/mcp/pim`, `/mcp/knowledge`, `/mcp/home`, `/mcp/ops`, and internal `/healthz`.
   - Guarded by shared Bearer `auth_token` (`Authorization: Bearer <token>`, constant-time comparison).
   - Resolves user identity from `X-OpenWebUI-User-Email` / `X-OpenWebUI-User-Role` (production) or `default_user` / `default_role` when `require_user_header: false` (local testing).
   - Non-admin roles always receive `403 Forbidden` on `/mcp/ops`.
2. **Public Self-Service Web UI listener (`server.ui_port`, e.g. `8091`)**:
   - Mounts zero `/mcp/*` routes (requests to `/mcp/*` always return `404`).
   - Minimal public `/healthz` (`{"status":"ok"}`) without leaking internal version or service inventory.
   - Authenticated via **OIDC Authorization Code Flow + PKCE (`S256`)** with **JWKS signature verification** (asymmetric algorithms only; `none`/`HS*` rejected), `iss`/`aud`/`exp`/`nonce` validation, and `sub` cross-check against `userinfo`.
   - Defense-in-depth for public exposure:
     - Strict `Content-Security-Policy` with **zero `'unsafe-inline'`** (`default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'`), `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, `Cache-Control: no-store`.
     - Triple-layer CSRF protection on all mutations (`PUT`, `DELETE`, `POST` incl. logout): `SameSite=Lax` cookie + `Origin` check against `public_url` + per-session `X-CSRF-Token` header.
     - Strict input validation (allowlisted fields only, max body 16 KiB, max field 4096 chars, CRLF/control-char rejection against header injection).
     - SSRF-safe connection testing (`POST /api/keys/<service>/test` calls only server-configured `base_url` and returns sanitized status codes without upstream response bodies).
     - Built-in in-memory rate limiting on `/auth/*`, `/api/keys/*`, and `/test`.
   - Regular users manage 9 non-ops apps; users in `oidc.admin_groups` (default `["admins"]`) also manage **Forgejo**.
   - Saved secrets are never echoed back in plaintext—only `"configured": true` and `updated_at` are returned.
   - Changes take effect immediately on `:8090` with zero container restart.

### Credential Resolution Order

1. **PostgreSQL (`database.*`)** — primary store in production (`user_credentials` table auto-created on startup).
2. **Static `users:` map in `config.yaml`** — fallback for local development and unit testing when PostgreSQL is not configured.

## Endpoints & Phase 1 Tool Catalog

| Listener | Endpoint | Access | Service | Credential scope | Read-only tools |
| --- | --- | --- | --- | --- | --- |
| `:8090` | `/mcp/pim` | Internal Bearer | **OxiCloud** | **Per-user** (DAV App Password) | `oxicloud_calendar_list`, `oxicloud_contacts_search`, `oxicloud_files_list`, `oxicloud_files_read_text` |
| `:8090` | `/mcp/pim` | Internal Bearer | **Kaneo** | **Per-user** (API key) | `kaneo_projects_list`, `kaneo_tasks_list`, `kaneo_task_get` |
| `:8090` | `/mcp/knowledge` | Internal Bearer | **Outline** | **Per-user** (API token) | `outline_collections_list`, `outline_search`, `outline_get_document` |
| `:8090` | `/mcp/knowledge` | Internal Bearer | **BookStack** | **Per-user** (Token ID/Secret) | `bookstack_search`, `bookstack_get_page` |
| `:8090` | `/mcp/knowledge` | Internal Bearer | **Linkding** | **Per-user** (API token) | `linkding_search` |
| `:8090` | `/mcp/knowledge` | Internal Bearer | **Immich** | **Per-user** (API key) | `immich_search_smart`, `immich_albums_list`, `immich_statistics` |
| `:8090` | `/mcp/home` | Internal Bearer | **Sure Finance** | **Per-user** (RO wrapper token) | `sure_accounts_summary`, `sure_transactions_query` |
| `:8090` | `/mcp/home` | Internal Bearer | **Tandoor Recipes** | **Per-user** (API token) | `tandoor_recipes_search`, `tandoor_recipe_get`, `tandoor_mealplan_list`, `tandoor_shopping_list` |
| `:8090` | `/mcp/home` | Internal Bearer | **Mastodon** | **Per-user** (Access token) | `mastodon_search`, `mastodon_bookmarks` |
| `:8090` | `/mcp/ops` | **Internal Admin** | **Forgejo** | **Per-user** (RO token) | `forgejo_repos_list`, `forgejo_issues_list`, `forgejo_commits_recent` |
| `:8090` | `/mcp/ops` | **Internal Admin** | **Prometheus** | Keyless (internal URL) | `prometheus_query`, `prometheus_alerts`, `prometheus_targets_down` |
| `:8090` | `/mcp/ops` | **Internal Admin** | **Loki** | Keyless (internal URL) | `loki_query_errors` |
| `:8091` | `/`, `/auth/*`, `/api/keys/*` | **OIDC Session** | Self-service UI | Per-user encrypted DB | Manage & test own service API keys |
| `:8090` / `:8091` | `/healthz` | Internal / Public | — | None | Detailed status on `:8090`; minimal `{"status":"ok"}` on `:8091` |

## Safety & Context Guards

- **Zero cross-user fallback**: all 10 authenticated services resolve strictly for the requesting user; unmapped users are rejected.
- **Authenticated encryption (AES-256-GCM)**: each DB row uses a random 96-bit nonce and AAD bound to `v1:<user_email>:<service>` so ciphertext cannot be swapped across users or services.
- **Output truncation**: tool responses are capped (`server.default_max_chars`, default `6000`).
- **WebDAV streaming & text guard**: `oxicloud_files_read_text` refuses binary files and streams with a strict `webdav_max_bytes` cap (default `524288` bytes / 512 KiB).
- **Read-only backend enforcement**: Sure exposes only a read-only tool allowlist; Loki always excludes `openwebui` and `quartermaster` streams.

## Quick Start (Local Testing)

```sh
python3 -m venv .venv
.venv/bin/pip install -e ".[dev]"
.venv/bin/pytest -v

export ILNMORS_MCP_AUTH_TOKEN="dev-local-token"
export ILNMORS_MCP_SECRET_KEY="dev-local-secret-key-at-least-32-bytes"
.venv/bin/ilnmors-mcp --config config.example.yaml --check-config
ILNMORS_MCP_CONFIG=config.yaml .venv/bin/ilnmors-mcp
```

See [config.example.yaml](config.example.yaml) for full PostgreSQL, OIDC, dual-port, and service options.

## Container Build

```sh
podman build -t ilnmors-mcp:0.2.0 -f Containerfile .
```

## License

GPL-3.0-or-later.
