# ilnmors-mcp

Unified, read/write homelab MCP (Model Context Protocol, Streamable HTTP) gateway with **Authelia OIDC login**, **PostgreSQL encrypted per-user credential storage**, and a **self-service web UI** served on a physically separate port so each user manages their own homelab API keys without touching infrastructure secrets.

## Goals & Scope

- **One lightweight gateway for 13 homelab services**: runs as a single rootless Python process with **two physically isolated HTTP listeners**:
  - **Internal MCP port (`8090`)**: serves `/mcp/*` and detailed `/healthz` to authorized agents and Open WebUI inside the VM (`host.containers.internal:8090`). Never proxied to the public internet.
  - **Public Web UI port (`8091`)**: serves `/`, `/auth/*`, `/api/*`, `/static/*`, and minimal `/healthz` behind reverse proxy/Caddy (`https://mcp.example.com`). Mounts zero `/mcp/*` routes.
- **Self-service per-user ACL preservation**: every authenticated app (11/13) requires the requesting user's own API key/token (or OxiCloud DAV App Password). Users add, rotate, test, and delete their own keys directly in the web UI—never handing personal keys to an admin or editing Ansible secrets.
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
[Open WebUI]    ──(Internal VM)────▶  :8090 Internal MCP (/mcp/*, Bearer bridge key + X-OpenWebUI-User-*)
                                            │
                            (requesting user's decrypted per-app API key)
                                            ▼
                                   Homelab Services (13)
```

### Route & Security Boundaries

1. **Internal MCP listener (`server.port`, default `8090`)**:
   - Serves only `/mcp/pim`, `/mcp/knowledge`, `/mcp/home`, `/mcp/ops`, and internal `/healthz`.
   - Guarded by issued Bearer access keys (`Authorization: Bearer <issued-key>`). With a database configured every bearer value must be a stored record; an existing value (such as the former shared Open WebUI token) is imported with `ilnmors-mcp-import-key`. `auth_token` is only for local development without a database.
   - Personal access keys bind identity and role to their stored owner and ignore forwarded identity headers. Admin-issued bridge keys accept trusted Open WebUI identity headers. The legacy token keeps its existing bridge/default-user behavior.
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

## Tool Catalog

Every MCP initialize response includes domain-specific model instructions: service meanings, discovery/schema/router workflow, client prefixes and deferred discovery, pagination, file-transfer entry points and bounded error recovery. Open WebUI forwards these instructions to the selected conversation's system context. They are generated from `src/ilnmors_mcp/usage.py`; repository documents do not have to be loaded by the model. Initial tool descriptions repeat the essential steps for clients that ignore initialization instructions. Search/error results include `next_action`; failures declare `repeat_unchanged=false`, and credential/permission errors set `terminal=true` to tell the model to stop tool use and answer the user. These are model guidance, not a server-wide retry lock across independent conversations. See [agent usage](docs/agent-usage.md).

Production Quadlet sets `ILNMORS_MCP_COMPACT_TOOLS=1`: each domain initially advertises only `mcp_health_check`, `tools_search`, `service_read`, and `service_write`. Search retrieves exact native schemas on demand; the routers enforce the actual target's read/write classification and caller scopes. Native direct calls are refused in compact mode. Omitting the flag retains the full development catalog. Do not send every native schema to a 32K model at once.

Discovery supports service/resource/action terms, English/Korean aliases and singular/plural names. Use `access=write` to inspect writes; `service_counts` reports the complete scope-visible inventory independently of a filtered page. Results include clear display names, stable canonical aliases and the correct router. Broad pages default to10complete records within the output budget. Discovery defaults to names/descriptions for broad queries and includes the argument schema for a single match. Use `offset`/`next_offset` to continue a catalog page, or request `include_schema=true` explicitly. This avoids accumulating full schemas during service-wide checks.

Kaneo is the TODO/Kanban service in **PIM**. Select the PIM connection in the client, search `kaneo`, then search an exact returned name (for example `kaneo_workspaces_list`) to obtain its schema. Invoke that name through `service_read` or `service_write`. `kanoe` and `카네오` are accepted discovery aliases. A file-display tool cannot invoke MCP tools. If the client sends only its built-in tools, reconnect/select PIM; server descriptions cannot add a connection missing from the client's request. Clients using deferred tool loading must expose their own discovery/call mechanism to the model.

See [the registered tool catalog](docs/tools.md) for every tool, its behavior, arguments and read/write classification. The development tree extends discovery, pagination and supported mutations across the existing services; it is not complete coverage of every upstream endpoint.

Maintaining or extending the gateway yourself: see the [developer guide](docs/developer-guide.md).

### File upload and download

OxiCloud supports binary create/update as well as text writes. For practical file transfers, use the authenticated raw-byte endpoint `/mcp/pim/files/<path>` instead of putting a file's base64 into model messages. The `oxicloud_file_transfer_info_get` tool describes it. It uses the same identity, PIM domain and read/write scopes as MCP; creates never overwrite and replacements require a current ETag. Uploads spool privately outside the workspace, with a configurable 512 MiB default limit; downloads stream and support byte ranges.

Other services (Outline, BookStack, Linkding, Immich, Readur, Sure, Tandoor, Mastodon, Forgejo) register their own raw-byte transfer kinds; discover them with `<service>_<resource>_transfer_info_get` and see the "Transfer kinds" table in [the tool catalog](docs/tools.md).

The companion [Open WebUI toolkit](examples/openwebui_file_transfer.py) transfers authorized chat attachments directly and returns downloaded files as Open WebUI attachments. The `ilnmors-mcp-file` command provides local-file transfers for agent/CLI clients. See [file-transfer setup and limitations](docs/file-transfer.md). These adapters are necessary because a generic MCP tool call does not automatically transport a client's local file or Open WebUI attachment.

| Endpoint | Services | Boundary |
| --- | --- | --- |
| `/mcp/pim` | OxiCloud, Kaneo | User credentials + key scopes |
| `/mcp/knowledge` | Outline, BookStack, Linkding, Immich, Readur | User credentials + key scopes |
| `/mcp/home` | Sure, Tandoor, Mastodon | User credentials + key scopes |
| `/mcp/ops` | Forgejo, Prometheus, Loki | Admin + key scopes |

Each endpoint exposes read-only `mcp_health_check`, checking only services allowed by the caller's domain scopes and role. It reports connectivity and latency without service data or credentials.

### Issued Agent Access Keys

Sign into the self-service UI using OIDC, then issue a named **personal** key for an agent. Choose domain access and explicitly enable writes when needed; new keys default to read access. The full key is shown once. The store retains its digest, identity, scopes, optional expiry and revocation state. Issue/list/revoke routes are `/api/access-keys` and `/api/access-keys/{key_id}` and retain session/Origin/CSRF protections. A PostgreSQL-backed deployment enables the persistent key store; static development configurations without a key store keep legacy authentication.

Read scopes hide mutations and reject direct mutation calls server-side. `write` implies read. Domain restrictions also cover health checks. Admins may issue a **bridge** key for Open WebUI's forwarded user headers; personal keys never trust those headers. Roles are captured at issuance, so revoke/reissue keys after changing an owner's role. Keep the legacy `auth_token` different from every issued key so its migration path cannot bypass key revocation or scopes.

The public listener still has no MCP routes. An external OAuth MCP connection is a separate deployment/authentication change; issuing a key does not expose the internal gateway publicly.

## Safety & Context Guards

- **Zero cross-user fallback**: all 11 authenticated services resolve strictly for the requesting user; unmapped users are rejected.
- **Authenticated encryption (AES-256-GCM)**: each DB row uses a random 96-bit nonce and AAD bound to `v1:<user_email>:<service>` so ciphertext cannot be swapped across users or services.
- **Bounded JSON output**: responses stay valid JSON (`server.default_max_chars`, default `6000`). Large descriptions are shortened before IDs; oversized pages return an explicit error requesting the same page with a smaller limit rather than silently skipping rows.
- **WebDAV streaming & text guard**: `oxicloud_file_text_read` refuses binary files and streams with a strict `webdav_max_bytes` cap (default `524288` bytes / 512 KiB).
- **Permission enforcement**: writes require a write-scoped key and the backend credential's permissions. Loki excludes `openwebui` and `quartermaster` streams on every selector, including free LogQL queries. Sure REST mutations and the legacy MCP read mode use separate adapter paths. Prometheus TSDB mutations additionally require the backend `--web.enable-admin-api` flag.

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

## Container Health Check

Use `HealthCmd=ilnmors-mcp-healthcheck` in Quadlet. The quote-free installed command reads the configured internal port and optional UI port, checks local `/healthz` responses with a two-second timeout and a 4096-byte cap, and returns a nonzero exit code on failure without exposing configuration or response data.

## Container Build

```sh
podman build -t ilnmors-mcp:0.4.1 -f Containerfile .
```

## License

GPL-3.0-or-later.
