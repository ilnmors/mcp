# ilnmors-mcp developer guide

This guide is for the owner of the gateway. It explains how the code is organised, how a request travels through it, and how to extend, test, release and deploy it without any assistant. Every path, function name, config key, command and route below was checked against the repository (`projects/mcp`) and, for deployment, against the Ansible repository (`repository/ansible`) at version 0.4.2.

Conventions used in this guide:

- Paths starting with `src/`, `tests/`, `docs/` or `examples/` are relative to the gateway repository (`projects/mcp`).
- Paths starting with `ansible/` or `docs/services/` in the deployment sections are relative to the infrastructure repository (`repository`). They are labelled "(infra repo)".
- "Domain" always means one of the four MCP endpoints: `pim`, `knowledge`, `home`, `ops`.
- "Service" means one upstream application (Readur, Outline, ...).

Contents:

1. [Overview](#1-overview)
2. [Configuration](#2-configuration)
3. [Authentication and keys](#3-authentication-and-keys)
4. [Tool discovery and the output contract](#4-tool-discovery-and-the-output-contract)
5. [How to add a new service adapter (worked example: Readur)](#5-how-to-add-a-new-service-adapter)
6. [How to add a tool to an existing service](#6-how-to-add-a-tool-to-an-existing-service)
7. [File transfers](#7-file-transfers)
8. [Testing](#8-testing)
9. [Build, release and deploy](#9-build-release-and-deploy)
10. [Troubleshooting](#10-troubleshooting)
11. [Reference](#11-reference)

---

## 1. Overview

### 1.1 What the gateway is

`ilnmors-mcp` is one Python process (package `ilnmors_mcp`, console script `ilnmors-mcp`) that exposes homelab applications as Model Context Protocol tools over Streamable HTTP. It is built on `mcp.server.fastmcp.FastMCP`, Starlette and uvicorn. It runs two physically separate listeners:

| Listener | Config key | Default | Serves | Exposure |
| --- | --- | --- | --- | --- |
| MCP (internal) | `server.port` | 8090 | `/mcp/<domain>/` endpoints, `/mcp/<domain>/transfer/...`, `/mcp/pim/files/...`, detailed `/healthz` | VM-internal only (Open WebUI reaches it as `host.containers.internal:8090`) |
| Key-management UI | `server.ui_port` | 8091 in the deployment (unset = UI disabled) | `/`, `/auth/*`, `/api/*`, `/static/*`, minimal `/healthz` | Behind Caddy as the public `mcp` hostname; mounts zero `/mcp/*` routes |

The split is deliberate. The UI app is built by `build_ui_app` in `src/ilnmors_mcp/ui.py` and the MCP app by `build_mcp_app` in `src/ilnmors_mcp/server.py`. They share nothing at the HTTP layer, so a bug in the public UI cannot reach a tool route.

### 1.2 The four domains and their services

| Domain | Endpoint | Services | Who may call |
| --- | --- | --- | --- |
| `pim` | `/mcp/pim` | OxiCloud (calendars, contacts, files), Kaneo (TODO/Kanban) | key scopes |
| `knowledge` | `/mcp/knowledge` | Outline, BookStack, Linkding, Immich, Readur | key scopes |
| `home` | `/mcp/home` | Sure (finance), Tandoor (recipes), Mastodon | key scopes |
| `ops` | `/mcp/ops` | Forgejo, Prometheus, Loki | admin role only, plus key scopes |

The mapping is encoded in two places that must agree: the `register(...)` calls in `build_mcp_app` (`src/ilnmors_mcp/server.py`) and the `SERVICE_DOMAINS` dict in `src/ilnmors_mcp/usage.py`.

### 1.3 Request flow

```text
MCP client (Open WebUI, Claude Code, ...)
   |  POST /mcp/knowledge   (Authorization: Bearer <key>, optional X-Client-User-* headers)
   v
TrailingSlashNormalizeMiddleware      /mcp/knowledge -> /mcp/knowledge/ (avoids a 307)
   v
AuthAndUserContextMiddleware.dispatch
   |  1. /healthz is open
   |  2. key store configured: every bearer must be a stored record
   |        "ilak.<id>.<secret>" -> look up by key_id; any other value -> by imported_key_id
   |        check active + digest, check domain
   |        kind=bridge   -> identity from X-Client-User-* headers (email mandatory); role checked against the account's own keys
   |        kind=personal -> identity (owner, role) from the stored record; headers ignored
   |     no key store (local development): hmac.compare_digest with server.auth_token
   |  3. /mcp/ops requires user.is_admin
   |  4. set_current_user(RequestUser(email, role, scopes, domains, auth_via))
   v
Starlette Mount("/mcp/knowledge") -> ScopedFastMCP (one per domain)
   |  compact mode: only mcp_health_check, tools_search, service_read, service_write are exposed
   |  service_read / service_write -> discovery.dispatch -> checks router matches annotation
   v
ScopedFastMCP._dispatch
   |  _tool_allowed_for_scopes(user.scopes, tool.annotations)  (read-only keys: readOnlyHint=True only)
   |  runs the tool function, then limits.normalize_tool_output -> JSON envelope
   v
Service adapter (src/ilnmors_mcp/services/readur.py)
   |  resolves THIS user's credential: cfg.aget_user_service_cfg(email, "readur")
   |  validates arguments, calls upstream with make_async_client(...)
   v
Upstream API (Readur at http://host.containers.internal:8011)
```

Key points worth remembering:

- Authentication happens once, in the middleware. Tools never see the bearer token. They read the caller from `get_current_user()` (`src/ilnmors_mcp/context.py`), which is a `ContextVar`.
- Authorisation has three layers: domain membership (middleware), read/write scope (`ScopedFastMCP._dispatch` and `list_tools`), and the admin boundary for `/mcp/ops` (middleware).
- Upstream credentials are per user. A tool resolves them with `require_user_email(...)` and `cfg.aget_user_service_cfg(email, service)`. There is no cross-user fallback.

### 1.4 Per-user service credentials

Each human user stores their own upstream credential (an API key, a token, a DAV app password) through the UI. The pieces:

- `SERVICE_CATALOG` in `src/ilnmors_mcp/catalog.py` declares which fields each service needs (`ServiceSpec`, `FieldSpec`).
- `PostgresCredentialStore` in `src/ilnmors_mcp/store.py` keeps them in table `user_credentials`, encrypted with AES-256-GCM. The key comes from `KeyRing` in `src/ilnmors_mcp/crypto.py`, derived with HKDF-SHA256 from `server.secret_key`. The AAD binds each blob to `v1:<user_email>:<service>`, so a stolen row cannot be replayed for another user or service.
- `AppConfig.aget_user_service_cfg` looks in the credential store first and then in the static `users:` map of `config.yaml` (development only), for the same user only.
- Prometheus and Loki have no per-user credential: they are keyless internal backends and have no catalog entry.

### 1.5 Module map

`src/ilnmors_mcp/`:

| File | Purpose |
| --- | --- |
| `__init__.py` | Defines `__version__` (keep in sync with `pyproject.toml`). |
| `server.py` | `build_mcp_app`, `ScopedFastMCP`, `AuthAndUserContextMiddleware`, `summarize_config`, `main` (CLI: `--config`, `--check-config`), dual-listener runner `_serve_dual`. |
| `config.py` | `load_config`, dataclasses `ServerConfig`, `DatabaseConfig`, `OidcConfig`, `AppConfig`; `resolve_secret` (`*_file` and `${ENV}` handling). |
| `context.py` | `RequestUser`, `get_current_user`, `PermissionDeniedError`, `require_user_email`, `require_admin`. |
| `access_keys.py` | Issued access keys: generation (`generate_access_key`), validation (`validate_issue_request`), `AccessKeyRecord`, `MemoryAccessKeyStore`, `PostgresAccessKeyStore` (table `api_access_keys`). |
| `catalog.py` | `SERVICE_CATALOG` (credential fields per service), `validate_credential_payload`, `configured_user_services`, `test_service_connection`. |
| `store.py` | `CredentialStore`, `MemoryCredentialStore`, `PostgresCredentialStore`, shared `PostgresConnMixin`. |
| `crypto.py` | `KeyRing`: credential encryption, signed session/OIDC-state tokens, CSRF tokens. `MIN_SECRET_KEY_BYTES = 32`. |
| `oidc.py` | `OidcClient`: Authorization Code + PKCE S256, JWKS ID-token verification, group-to-admin mapping. |
| `ui.py` | `build_ui_app`: the public key-management Starlette app, CSRF/Origin checks, rate limiters, security headers. |
| `static/` | `app.js`, `app.css`, `favicon.svg` for the UI. Shipped as package data. |
| `discovery.py` | Compact mode: `tools_search`, `service_read`, `service_write`; `_SERVICE_HINTS`. |
| `search_index.py` | Vocabulary (`_ALIASES`, `_STOP`) and the matcher used by `tools_search`. |
| `usage.py` | `DOMAIN_SERVICES`, `SERVICE_DOMAINS`, `RoutingError`, `instructions()` (MCP initialize text). |
| `limits.py` | `format_json`, `truncate_text`, `sanitize_error`, `normalize_tool_output` (the error/success envelope), text-file checks. |
| `http_client.py` | `make_async_client` (timeout, internal CA bundle, injectable transport). |
| `health.py` | The `mcp_health_check` tool registered on every domain. |
| `healthcheck.py` | `ilnmors-mcp-healthcheck` container probe (not an MCP tool). |
| `transfers.py` | Generic raw-byte transfer registry and the `/mcp/{domain}/transfer/{service}/{kind}` route. |
| `file_transfer.py` | Legacy OxiCloud raw transfer (`/mcp/pim/files/{path}`) and `oxicloud_file_transfer_info_get`. |
| `file_client.py` | The `ilnmors-mcp-file` CLI (streaming upload/download). |

`src/ilnmors_mcp/services/` (one adapter per upstream, each exposing `is_enabled(cfg)` and `register(mcp, cfg, transport)`):

| File | Service | Domain |
| --- | --- | --- |
| `oxicloud.py` | OxiCloud: CalDAV, CardDAV, WebDAV files | pim |
| `kaneo.py` | Kaneo: workspaces, projects, boards, tasks | pim |
| `outline.py` | Outline wiki | knowledge |
| `bookstack.py` | BookStack books, chapters, pages | knowledge |
| `linkding.py` | Linkding bookmarks | knowledge |
| `immich.py` | Immich photos and albums | knowledge |
| `readur.py` | Readur OCR documents and labels | knowledge |
| `sure.py` | Sure finance (REST or MCP mode) | home |
| `tandoor.py` | Tandoor recipes, meal plans, shopping | home |
| `mastodon.py` | Mastodon statuses | home |
| `forgejo.py` | Forgejo repositories, issues, PRs, releases | ops |
| `prometheus.py` | Prometheus queries | ops |
| `loki.py` | Loki logs (with mandatory private-stream exclusions) | ops |
| `__init__.py` | Empty package marker. | |

Other top-level files: `pyproject.toml` (version, dependencies, entry points, pytest config), `Containerfile`, `.containerignore`, `config.example.yaml`, `README.md`, `docs/` (see section 11), `examples/openwebui_file_transfer.py` (Open WebUI companion tool), `tests/`.

---

## 2. Configuration

### 2.1 How the config is found

`load_config(path)` in `src/ilnmors_mcp/config.py` resolves the file as: the `--config` argument, else `ILNMORS_MCP_CONFIG`, else `config.yaml` in the working directory. If the file does not exist, the server starts from environment variables only (host, port, tokens, default user).

Validate a config and print a secret-free summary without starting anything:

```sh
.venv/bin/ilnmors-mcp --config config.example.yaml --check-config
```

The summary (built by `summarize_config` in `src/ilnmors_mcp/server.py`) lists which services are enabled per endpoint, which users have credentials, and `warnings` such as a too-short `secret_key` or `ui_port == port`.

### 2.2 Secret resolution

Any secret-bearing key can be given three ways. `resolve_secret(mapping, key)` tries `<key>_file` first (reads and strips the file), then `<key>` with `${ENV_VAR}` expansion:

```yaml
server:
  auth_token_file: "/run/secrets/MCP_AUTH_TOKEN"     # preferred in production
  secret_key: "${ILNMORS_MCP_SECRET_KEY}"            # environment expansion
```

In the deployment, secrets are Podman secrets mounted as files under `/run/secrets/` (section 2.5).

### 2.3 `config.yaml` keys

All keys below exist in `config.example.yaml` and `src/ilnmors_mcp/config.py`.

`server:`

| Key | Default | Meaning |
| --- | --- | --- |
| `host` | `127.0.0.1` | MCP listener bind address. The container sets `0.0.0.0`. |
| `port` | `8090` | MCP listener port. |
| `ui_host` | same as `host` | UI listener bind address (`effective_ui_host`). |
| `ui_port` | unset | UI listener port. Unset disables the UI. Must differ from `port`. Requires `database`, `secret_key` and `oidc`, otherwise startup exits with an error. |
| `public_url` | unset | Public base URL of the UI. Used for the OIDC `redirect_uri` and the Origin check. Should be `https://`, or `__Host-` Secure cookies are disabled (a warning is printed). |
| `auth_token` / `auth_token_file` | unset | Shared bearer token for local development without a key store; ignored when a database is configured. |
| `secret_key` / `secret_key_file` | unset | Master secret, at least 32 bytes. Required whenever `database` is configured. |
| `ca_bundle` | unset | PEM bundle for TLS to internal upstreams (also used for PostgreSQL `sslrootcert` by default). |
| `default_max_chars` | `6000` | Output budget for every tool result (section 4.6). |
| `http_timeout_seconds` | `15.0` | Timeout of every upstream HTTP client. |
| `require_user_header` | `true` | When `false` and `default_user` is set, requests without a forwarded email use `default_user`. For local single-user testing only. |
| `default_user`, `default_role` | unset, `user` | Identity used when `require_user_header` is `false`. |

`database:` (PostgreSQL; enables the credential store and the access-key store)

`dsn` / `dsn_file`, or `host`, `port` (5432), `name`, `user`, `password` / `password_file`, `sslmode` (`verify-full`), `sslrootcert`. `DatabaseConfig.is_configured()` is true with a `dsn` or with host, name and user. Tables are created on start: `user_credentials` and `api_access_keys`.

`oidc:`

`issuer`, `client_id`, `client_secret` / `client_secret_file`, `scopes` (default `openid email profile groups`), `groups_claim` (`groups`), `allowed_groups` (empty = no allow-list), `admin_groups` (`["admins"]`), `auth_method` (`client_secret_basic` or `client_secret_post`; anything else raises at load), `session_ttl_seconds` (default 28800, minimum 300). Group names are lower-cased.

`users:`

A static map `email -> service -> credential fields`. It exists for development and tests. In production, users store their credentials through the UI instead.

`services:`

One block per upstream. The only universal key is `base_url`. A service with no `base_url` is not registered. Service-specific keys that exist today:

| Service | Extra keys |
| --- | --- |
| `oxicloud` | `webdav_max_bytes` (default 524288), `transfer_max_bytes` (default 512 MiB), `webdav_path` (default `/webdav`), `caldav_path`, `carddav_path` |
| `immich`, `linkding`, `mastodon` | `transfer_max_bytes` |
| `sure` | `mode`: `mcp` or `rest` (the Ansible template uses `rest`) |
| `loki` | `tenant` (sent as `X-Scope-OrgID`), `excluded_units` (extra to the built-in `openwebui` and `quartermaster`) |

### 2.4 Environment variables

| Variable | Read in | Effect |
| --- | --- | --- |
| `ILNMORS_MCP_CONFIG` | `config.py`, `server.py` | Config file path. |
| `ILNMORS_MCP_COMPACT_TOOLS` | `server.py` (`build_mcp_app`) | `1`, `true` or `yes` enables compact discovery (section 4). The deployment sets `1`. |
| `ILNMORS_MCP_HOST`, `ILNMORS_MCP_PORT` | `config.py` | Bind defaults when not in YAML. The Containerfile sets `0.0.0.0` and `8090`. |
| `ILNMORS_MCP_UI_HOST`, `ILNMORS_MCP_UI_PORT` | `config.py` | UI listener defaults. |
| `ILNMORS_MCP_PUBLIC_URL` | `config.py` | Fallback for `server.public_url`. |
| `ILNMORS_MCP_AUTH_TOKEN`, `ILNMORS_MCP_SECRET_KEY` | `config.py` | Fallbacks for the two server secrets. |
| `ILNMORS_MCP_REQUIRE_USER_HEADER`, `ILNMORS_MCP_DEFAULT_USER`, `ILNMORS_MCP_DEFAULT_ROLE` | `config.py` | Local single-user mode. |
| `ILNMORS_MCP_DB_DSN`, `ILNMORS_MCP_POSTGRES_PASSWORD` | `config.py` | Database fallbacks. |
| `ILNMORS_MCP_OIDC_CLIENT_SECRET` | `config.py` | OIDC secret fallback. |
| `ILNMORS_MCP_OIDC_GROUPS_CLAIM`, `ILNMORS_MCP_OIDC_ALLOWED_GROUPS`, `ILNMORS_MCP_OIDC_ADMIN_GROUPS` | `config.py` | These override the YAML values. Comma or space separated lists. |
| `SSL_CERT_FILE` | `config.py` | Fallback for `server.ca_bundle`. |
| `ILNMORS_MCP_ACCESS_KEY`, `ILNMORS_MCP_USER_EMAIL`, `ILNMORS_MCP_USER_ROLE` | `file_client.py` | Used by the `ilnmors-mcp-file` CLI, not by the server. |

The Quadlet template (infra repo, `ansible/roles/containers/templates/mcp/mcp.container.j2`) sets `ILNMORS_MCP_CONFIG=/etc/mcp/config.yaml`, `ILNMORS_MCP_COMPACT_TOOLS=1`, `ILNMORS_MCP_OIDC_GROUPS_CLAIM=groups`, `ILNMORS_MCP_OIDC_ALLOWED_GROUPS=admins,users` and `ILNMORS_MCP_OIDC_ADMIN_GROUPS=admins`.

### 2.5 Secrets mounts in the deployment

The Quadlet mounts four Podman secrets read-only, owned by uid 1000 (the `mcp` user in the image), mode 0400:

| Podman secret | Mounted at | Used by config key |
| --- | --- | --- |
| `MCP_AUTH_TOKEN` | `/run/secrets/MCP_AUTH_TOKEN` | `server.auth_token_file` |
| `MCP_SECRET_KEY` | `/run/secrets/MCP_SECRET_KEY` | `server.secret_key_file` |
| `MCP_POSTGRES_PASSWORD` | `/run/secrets/MCP_POSTGRES_PASSWORD` | `database.password_file` |
| `MCP_OIDC_CLIENT_SECRET` | `/run/secrets/MCP_OIDC_CLIENT_SECRET` | `oidc.client_secret_file` |

The rendered config is mounted at `/etc/mcp/config.yaml` and the internal root CA directory at `/etc/ssl/mcp` (both `:ro`). The container root filesystem is read-only (`ReadOnly=true`).

**Changing `server.secret_key` makes every stored upstream credential undecryptable** (the credential subkey changes) and invalidates sessions. Treat it as permanent.

---

## 3. Authentication and keys

### 3.1 The three credential types

`AuthAndUserContextMiddleware` (`src/ilnmors_mcp/server.py`) accepts a bearer token and classifies it:

| Type | Looks like | Identity comes from | Scopes/domains | `auth_via` |
| --- | --- | --- | --- | --- |
| Personal key | `ilak.<key_id>.<secret>` | The stored record: `owner` and `role` captured at issuance. Forwarded headers are ignored. | Stored on the record | `api-key-personal` |
| Bridge key | `ilak.<key_id>.<secret>` | Forwarded `X-Client-User-Email` (mandatory), `-Name`, `-Id` headers. The role is the one recorded on the account's newest active access key; a forwarded `X-Client-User-Role` may lower it (an admin calling as `user`) but not raise it: `admin` for a `user` account, or any account without an active key, gets 403 | Stored on the record | `api-key-bridge` |
| Imported key | any other stored value (for example the former shared Open WebUI token), record id `imported-<sha256 prefix>` | As for its kind (normally `bridge`) | Stored on the record | `api-key-bridge` |
| Shared token (development only) | any string equal to `server.auth_token`, accepted only when no key store is configured | Forwarded headers (or `default_user` when `require_user_header` is `false`) | Full (`read`, `write`, all four domains) | `legacy` |

Only the client-neutral `X-Client-User-*` identity headers are accepted. The former `X-OpenWebUI-User-*` headers are ignored; update trusted clients and the gateway together. The forwarded role defaults to `user` when omitted. Personal-key identity always comes from its stored record; raw file transfers additionally reject a conflicting `X-Client-User-Email`.

Details:

- A string that is shaped like an issued key (`split_presented_key` in `src/ilnmors_mcp/access_keys.py`: three dot-separated parts, first part `ilak`, length limits) is looked up by `key_id`. An unknown id, a revoked or expired record, or a digest mismatch returns `401 {"error": "unauthorized"}`. It never falls back to the legacy token.
- With a key store configured (production), any other bearer value is looked up as an imported record (`imported_key_id`: `imported-` plus 24 hex characters of its SHA-256). `server.auth_token` is then ignored (`--check-config` warns), so an unregistered value gets 401; it never fails open. Import an existing value with `printf %s "$KEY" | ilnmors-mcp-import-key --name "..." --owner <admin email>` inside the container (key read from stdin; defaults: kind `bridge`, all domains, `read,write`). Without a key store, the value is compared with `server.auth_token` (`hmac.compare_digest`).
- Only the SHA-256 digest of a key is stored (`hash_presented_key`); comparison is constant time (`digest_matches`). The raw key is shown once.
- `last_used_at` is updated at most once per minute per key (`_touch_last_used`) and a failure there never fails the request.

An imported record behaves like any key: revoke it in the UI and the value stops working. The former shared Open WebUI token (`secrets.mcp.auth_token`) was imported this way on 2026-12-01 as a bridge record owned by the admin, so Open WebUI keeps its configured value.

### 3.2 Scopes and domains

- Domains: `pim`, `knowledge`, `home`, `ops` (`ALLOWED_DOMAINS`). Default for a new key: `pim`, `knowledge`, `home` (`DEFAULT_DOMAINS`). A request to `/mcp/<domain>/...` with a key that lacks the domain returns `403` with `forbidden: the '<domain>' endpoint is not in this access key's domain scope`.
- Scopes: `read`, `write` (`ALLOWED_SCOPES`). Default `read` (`DEFAULT_SCOPES`). `write` implies read.
- A read-only key sees only tools annotated `readOnlyHint=True` in `tools/list`, and any attempt to call another tool is refused by `_tool_allowed_for_scopes`. A tool with no annotations at all is never callable with read-only scopes.
- `/mcp/ops` additionally requires `user.is_admin` (role `admin` or `admins`). For personal keys the role was captured when the key was issued, so after changing someone's role, revoke and reissue their keys.

### 3.3 Issuing keys (OIDC self-service UI)

1. Open the public UI (for example `https://mcp.<public-domain>`). `GET /auth/login` starts Authorization Code + PKCE S256 with the configured issuer (Authelia). `GET /auth/oidc/callback` verifies the ID token against the issuer's JWKS (asymmetric algorithms only), checks `iss`, `aud`, `exp` and `nonce`, then applies `allowed_groups`. `is_admin` is true when the user's groups intersect `oidc.admin_groups`.
2. The session cookie is signed with a subkey derived from `secret_key` (`KeyRing.sign_token`). Every mutating call needs the matching `X-CSRF-Token` header (`GET /api/me` returns it) and a correct `Origin` (see `_check_csrf_and_origin` in `src/ilnmors_mcp/ui.py`).
3. The access-key UI calls these routes (all in `build_ui_app`):

| Route | Method | Purpose |
| --- | --- | --- |
| `/api/me` | GET | Session info, `is_admin`, `access_keys_enabled`, CSRF token |
| `/api/access-keys` | GET | List the caller's keys (no digests) |
| `/api/access-keys` | POST | Issue a key. Body fields: `name`, `kind`, `domains`, `scopes`, `expires_at`. Any other field is rejected. |
| `/api/access-keys/{key_id}` | DELETE | Revoke a key. Owners revoke their own; admins may revoke any. Unknown and foreign ids both return 404. |

4. Validation lives in `validate_issue_request`: `name` required, at most 100 characters, no control characters; `kind` is `personal` (default) or `bridge`; `expires_at` is optional ISO 8601, must be in the future and at most 3650 days away. Only admins may issue `bridge` keys (`AccessKeyForbidden` becomes 403). Owner and role are taken from the OIDC session and can never be chosen in the payload.
5. The response contains `"key": "ilak...."` exactly once. Copy it immediately; the gateway cannot show it again.
6. Revocation sets `revoked_at`. It takes effect on the next request because the middleware reads the record on every call.

Bridge keys are for trusted proxies such as Open WebUI, and only admins issue them. Each client authenticates with one bridge key and forwards each real user's identity in the `X-Client-User-*` headers; the gateway then uses that user's own stored credentials. Every account connects to the gateway by issuing its own access key in the UI, and that key records the account's role from its OIDC/LDAP session. A bridge request is accepted only for an account with an active key, and only when a forwarded role does not exceed the role on the account's newest active key (an admin may call as `user`), so a bridge key alone cannot raise a role or act for an account that never connected. After a role change in LDAP, revoke and reissue the account's key. Never give a bridge key to an end user or agent.

### 3.4 Storing per-service credentials in the UI

In the UI each service that has a `base_url` and a catalog entry appears as a card (`configured_user_services` in `src/ilnmors_mcp/catalog.py`; admin-only services such as Forgejo are hidden from non-admins). The routes:

| Route | Method | Purpose |
| --- | --- | --- |
| `/api/keys` | GET | List services with `configured` and `updated_at` (never the secrets) |
| `/api/keys/{service}` | PUT | Save credentials (`validate_credential_payload`: allowed fields only, strings, at most 4096 characters, no control characters, required fields present) |
| `/api/keys/{service}` | DELETE | Delete credentials |
| `/api/keys/{service}/test` | POST | Test a credential (the posted one, or the stored one when the body is empty) |

The save is applied immediately; no restart is needed. Fields differ per service (see `SERVICE_CATALOG`): for example Readur needs one secret field `api_key`, BookStack needs `token_id` and `token_secret`, OxiCloud needs `username` and `app_password`.

The UI front end (`src/ilnmors_mcp/static/app.js`) is generic: it renders cards from the catalog returned by `/api/keys`, so a new service needs no JavaScript change.

### 3.5 How the health checks work

There are four unrelated "health" things; do not confuse them.

1. `GET /healthz` on 8090 (no auth). Returns `status`, `version`, `auth_mode`, `storage_mode`, `tool_catalog_mode` and the list of registered services per endpoint. This is the quickest way to see which adapters actually registered. Example:

```sh
curl -s http://127.0.0.1:8090/healthz
```

2. `GET /healthz` on 8091. Returns only `{"status":"ok"}`.
3. `ilnmors-mcp-healthcheck` (`src/ilnmors_mcp/healthcheck.py`): loads the same config, requests `http://127.0.0.1:<port>/healthz` for the MCP port and the UI port (when set) with a 2 second timeout and a 4096 byte cap, and exits non-zero on any failure while printing only `MCP healthcheck failed`. The Quadlet uses it as `HealthCmd=ilnmors-mcp-healthcheck` (interval 30 s, timeout 5 s, start period 15 s, 3 retries).
4. The MCP tool `mcp_health_check` (`src/ilnmors_mcp/health.py`), registered on every domain. For the calling user it checks every service that is configured, belongs to a domain in the key's scope, and is permitted for the role. For catalog services it loads the caller's stored credentials and runs `test_service_connection`; if a required field is missing it reports `missing_credentials`. Prometheus and Loki are probed with `/-/ready` and `/ready`. It runs up to four checks at once with a 10 second timeout each and returns status, HTTP status and latency only, never data or secrets. Success does not prove every tool works.

The "Test" button in the UI uses `test_service_connection` from `src/ilnmors_mcp/catalog.py`, which sends a cheap read-only request per service (for Readur: `GET /api/auth/me`) using only the server-configured `base_url` and never echoes upstream bodies.

---

## 4. Tool discovery and the output contract

### 4.1 Full mode and compact mode

With `ILNMORS_MCP_COMPACT_TOOLS` unset, each domain exposes every native tool in `tools/list` (hundreds in total; too big for a small local model). In compact mode `ScopedFastMCP.compact_catalog` is true and `tools/list` returns only the four names in `ScopedFastMCP.compact_names`:

| Tool | Defined in | Purpose |
| --- | --- | --- |
| `mcp_health_check` | `src/ilnmors_mcp/health.py` | Service connectivity for this caller |
| `tools_search` | `src/ilnmors_mcp/discovery.py` | Find native tools by English or Korean words; returns exact names, schemas, `service_counts`, `next_action` |
| `service_read` | `src/ilnmors_mcp/discovery.py` | Run a read-only native tool (`tool_name`, `arguments`) |
| `service_write` | `src/ilnmors_mcp/discovery.py` | Run a write tool |

Native tools are still registered inside the same FastMCP instance; they are just hidden. A direct `tools/call` of a native name in compact mode returns the `compact_routing` error. `service_read` and `service_write` call the shared `dispatch` closure, which:

1. Resolves the name (`search_index.resolve_name`) and rejects unknown names or `mcp_health_check` with a `RoutingError`.
2. Rejects tools with no annotations as "Unclassified".
3. Refuses a write tool for a key without `write` scope (`PermissionDeniedError`).
4. Refuses the wrong router (`wrong_router`): a read tool through `service_write` or the reverse.
5. Calls `mcp._dispatch(tool_name, arguments)`, which checks scopes again on the real target and executes exactly once.

The compact catalog must stay small: `tests/test_compact_catalog.py` asserts 16 initial tools across the four domains and `compact_chars < 12000`. At the time of writing the measured size is about 11466 characters, so about 500 characters of headroom remain. Each service you add increases the `tools_search` description (it embeds `_SERVICE_HINTS`), so keep hints short.

### 4.2 `search_index` vocabulary

`src/ilnmors_mcp/search_index.py` tokenises tool name and description into lower-case words (`[a-z0-9]+` and Hangul runs), maps each through `_ALIASES`, drops `_STOP` words and matches a query when every query term (other than service names) is in the tool's word set. A query that names a service (any word in `SERVICE_DOMAINS`) restricts results to tools whose name prefix (`name.split("_", 1)[0]`) is that service. An exact tool name always wins.

To teach the search a new word, add entries to `_ALIASES`. The value is the canonical English word that appears in tool names or descriptions:

```python
_ALIASES = {
    ...
    "리더": "readur", "포제요": "forgejo", ...
    "ocr": "ocr", "텍스트": "text",
    ...
}
```

Rules of thumb:

- Plural to singular (`"labels": "label"`) so that either form finds `readur_label_create`.
- Korean service names, resources and verbs map to the English canonical word: `"라벨": "label"`, `"생성": "create"`, `"검색": "search"`, `"삭제": "delete"`, `"조회": "read"`.
- Synonyms for actions map to the canonical verb that tool names use: `"add": "create"`, `"edit": "update"`, `"remove": "delete"`, `"find": "search"`.
- Service names that people misspell or transliterate map to the service id (`"kanoe": "kaneo"`, `"oxi": "oxicloud"`).
- The word `read`/`write` in a query filters by access. `describe(tool)` in the same file adds `_meta.display_name`, `access` and `call_via` to each search row.

Special cases are hard-coded: the sets `_OXCLOUD_UPLOAD_TOOLS` and `_OXCLOUD_DOWNLOAD_TOOLS`, plus `forgejo_release_transfer_info_get`, add the words `upload`, `download`, `file`, `attachment` to specific tools. If a transfer info tool of a new service should be found by "upload" or "download", its description must contain those words (the matcher indexes descriptions); the existing info tools do this.

After editing the vocabulary run `tests/test_search_index.py` and `tests/test_usage_instructions.py`.

### 4.3 Tool naming rule

`<service>_<resource>[_<qualifier>]_<action>`, action last.

- Plural resource for actions on many items: `readur_documents_list`, `readur_documents_search`, `readur_labels_list`.
- Singular resource for one item: `readur_document_get`, `readur_label_create`, `readur_document_label_add`.
- Qualifier between resource and action when needed: `readur_document_ocr_text_get`, `readur_document_transfer_info_get`.
- Standard actions: `list`, `search`, `find`, `query` (many); `get`, `create`, `update`, `delete`, `set`, `add`, `remove` (one). Use `update`, not `edit`.
- The service prefix must contain no underscore, because the router and the search split the name at the first `_`.
- There are no alias names for renamed tools (`docs/release-v0.4.0.md` lists the renames). Clients rediscover via `tools_search`.

Nothing in the test suite enforces the pattern automatically; it is a convention. `tests/test_docs_tools_md.py` does enforce that every registered tool appears in `docs/tools.md`.

### 4.4 Annotations and scopes

Every tool must pass `annotations=ToolAnnotations(...)` to `@mcp.tool`. The gateway uses `readOnlyHint` as the read/write classifier:

| Annotation | Meaning in this gateway |
| --- | --- |
| `readOnlyHint=True` | Read tool. Visible to read-only keys, routed through `service_read`. |
| `readOnlyHint=False` | Write tool. Needs `write` scope, routed through `service_write`. |
| `destructiveHint` | Informational for clients. Use `True` for update/delete that destroys or replaces data. |
| `idempotentHint` | Informational. `True` when repeating the call has no further effect. |
| `openWorldHint` | Informational. Readur sets it for all tools because they reach an external system. |
| none | Treated as unclassified: hidden from read keys and refused by the routers. Never register a tool without annotations. |

Readur defines reusable annotation constants near the top of `src/ilnmors_mcp/services/readur.py`:

```python
_READ = ToolAnnotations(
    readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True
)
_WRITE = dict(readOnlyHint=False, openWorldHint=True)
_CREATE = ToolAnnotations(**_WRITE, destructiveHint=False, idempotentHint=False)
_UPDATE = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=True)
_DELETE = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=True)
_STATE = ToolAnnotations(**_WRITE, destructiveHint=False, idempotentHint=True)
```

Pick: `_READ` for GET-like tools, `_CREATE` for tools that add something (not idempotent), `_UPDATE` for replacing fields, `_DELETE` for removal, `_STATE` for non-destructive state changes such as queueing an OCR retry or attaching a label.

### 4.5 Paging and chunking conventions

Every list or text-reading tool follows the same contract so a model can continue safely:

- Inputs: `limit` and `offset` (or `cursor` for cursor-based upstreams). Validate with a clamp helper (`_clean_int(value, "limit", minimum=1, maximum=_MAX_LIMIT)`).
- Outputs: `returned` (or `count`), `total` when the upstream reports it authoritatively (never invent one), `has_more`, and `next_offset` (or `next_cursor`) that is `null` when finished.
- Use the upstream's own total when it has one (`_page_meta` in Readur). When the upstream returns everything (labels, OCR languages), page client-side after fetching: slice `[offset:offset + limit]` and compute `has_more` yourself.
- Text bodies are chunked: `readur_document_ocr_text_get` takes `offset` and `chunk_size` (1 to 20000, `_MAX_TEXT_CHUNK`) and returns `total_chars`, `text`, `has_more`, `next_offset`.
- Binary content never goes through tool results as large base64. Use transfer kinds (section 7). Where small base64 exists (OxiCloud `*_bytes_*`), it is chunked with `offset` and `length`.
- `tools_search` itself pages: `limit` 1 to 10, `offset`, `has_more`, `next_offset`.

### 4.6 Output budget

All results are bounded by `server.default_max_chars` (default 6000). Tools finish with `format_json(data, max_chars=max_chars)` from `src/ilnmors_mcp/limits.py`, which guarantees valid JSON:

1. Pretty-print; if it fits, return it.
2. Otherwise compact separators.
3. Otherwise add `_mcp_meta: {"truncated": true, "original_chars": N}` and shorten long strings in steps (2048, 1024, ... 32 characters) while protecting ids, urls, cursors and paging fields (`protected` set).
4. If it still does not fit, it never drops rows (that would skip data while keeping a cursor). It returns `{"ok": false, "error": "output_limit", ...}` telling the caller to retry the same page with a smaller `limit`, or for binary chunks to request a smaller chunk.

`tools_search` does its own record-by-record budgeting, so a page can have fewer than `limit` complete rows; always follow `next_offset`.

### 4.7 Error handling and envelopes

Adapter tools do not raise for expected failures. The convention is:

```python
        try:
            ...
        except Exception as exc:
            return f"Error reading Readur document: {sanitize_error(exc, (token,))}"
```

`sanitize_error` (limits.py) formats `ExceptionType: message`, replaces the supplied secrets and common secret patterns with `[REDACTED]`, and truncates to 800 characters. Always pass the user's token in the tuple.

After the tool returns, `ScopedFastMCP._dispatch` runs `normalize_tool_output(raw, max_chars, arguments)`, which converts an `Error...`, `Refused...` or `PermissionDenied...` string into one JSON envelope:

```json
{"ok": false, "error": "upstream_forbidden", "detail": "...", "status": 403,
 "terminal": true, "next_action": "STOP TOOL USE for this task. ...", "repeat_unchanged": false}
```

Error codes assigned there:

| `error` | Trigger | `terminal` |
| --- | --- | --- |
| `upstream_unauthorized` | HTTP 401 from upstream | yes |
| `upstream_forbidden` | HTTP 403 from upstream | yes |
| `forbidden` | `PermissionDeniedError` or "scopes do not permit" | yes |
| `missing_credentials` | message contains "not configured for user" | yes |
| `not_found` | HTTP 404 | no |
| `conflict` | HTTP 409 | no |
| `precondition_failed` | HTTP 412 | no |
| `rate_limited` | HTTP 429 | no |
| `upstream_timeout` | timeout text | no |
| `upstream_error` | other 4xx or 5xx | no |
| `tool_error` | anything else (validation message, bad shape) | no |
| `output_limit` | produced by `format_json` | no |

Important consequences when you write adapters:

- Raw `httpx.HTTPStatusError` text is replaced by a generic `upstream service returned HTTP <status>`, so call `resp.raise_for_status()` and let it flow through `sanitize_error`. The status number is parsed from the text.
- Adapter-authored messages are preserved. Validation errors such as `limit must be between 1 and 100.` come through as `tool_error` with that detail.
- `terminal=true` means the model must stop all tool use. It is reserved for credential and permission problems. Do not make other errors terminal.
- The text "not configured for user" is the trigger for `missing_credentials`; keep that exact phrase in `PermissionDeniedError(f"Readur is not configured for user {email}.")` style messages.
- Successful JSON results get `ok: true` added when absent. A zero-row result (`count == 0`) gets `_mcp_meta.empty`.
- `RoutingError(detail, next_action, code)` (in `usage.py`) is for router problems; `_dispatch_error` renders it with `repeat_unchanged: false`. Codes in use: `invalid_tool`, `wrong_router`, `compact_routing`.

### 4.8 Initialize instructions (`usage.py`)

`instructions(domain, compact)` in `src/ilnmors_mcp/usage.py` builds the text sent in the MCP `initialize` result. It contains the terminal-error contract, the domain's service map (`DOMAIN_SERVICES[domain]`), the discovery workflow, retry rules and the file-transfer pointer. `_new_domain_mcp` in `server.py` passes it to FastMCP.

`tests/test_usage_instructions.py` asserts `len(guide) < 1900`. Current compact lengths: pim 1780, knowledge 1806, home 1762, ops 1765 characters. The knowledge guide has only about 94 characters of headroom, so adding a service to `DOMAIN_SERVICES["knowledge"]` means writing a very short label (Readur's is `Readur=OCR documents/labels`) or trimming other wording. Do not raise the limit in the test without a reason: Open WebUI places this text in the model's system context for every conversation.

---

## 5. How to add a new service adapter

This tutorial uses the Readur adapter (`src/ilnmors_mcp/services/readur.py`) as the worked example. Replace "readur" with your service name. Complete the steps in order; section 5.14 is the checklist.

Decide first:

- Service id: lower case, no underscore (`readur`). It becomes the tool prefix, the config key and the catalog key.
- Domain: which of `pim`, `knowledge`, `home`, `ops` it belongs to.
- Credential model: per user (a catalog entry with fields) or keyless (like Prometheus and Loki).

### 5.1 Catalog entry (`src/ilnmors_mcp/catalog.py`)

Add a `ServiceSpec` to `SERVICE_CATALOG`. This is what makes the service appear in the UI, in `mcp_health_check`, and in credential validation. Readur's entry:

```python
    "readur": ServiceSpec(
        name="readur",
        label="Readur",
        domain="knowledge",
        description="Search, read, OCR, label, upload, and download documents",
        admin_only=False,
        fields=(
            FieldSpec(
                name="api_key",
                label="Personal API Key",
                secret=True,
                required=True,
                placeholder="readur_pat_...",
                hint="Create a personal API key in Readur after signing in (Settings > API keys).",
            ),
        ),
    ),
```

Field notes:

- `name` is the key stored in the encrypted payload and read back with `resolve_secret(ucfg, "api_key")`.
- `secret=False` for non-secret values such as a username; `required=False` for optional fields (Kaneo's `workspace_id`).
- `admin_only=True` hides the service from non-admins in the UI (Forgejo).
- The order of entries in the dict is the display order (`SERVICE_ORDER`).
- Keyless services (Prometheus, Loki) have no entry and are health-checked by a special branch in `health.py`.

### 5.2 Connection test (`test_service_connection` in `catalog.py`)

Add an `elif service == "readur":` branch to the long chain in `test_service_connection`. It must make one cheap, read-only authenticated request to a path that proves the credential works, using only the server-configured `base_url`:

```python
        elif service == "readur":
            headers = {"Authorization": f"Bearer {creds['api_key']}"}
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, follow_redirects=False, transport=transport
            ) as client:
                resp = await client.get("/api/auth/me", timeout=timeout)
```

If you forget this branch the function falls through to `{"ok": False, "status": "unknown_service"}`, so the UI test button and `mcp_health_check` report a failure for a service that actually works. After the chain, the common tail maps 2xx to `ok`, 401 to `unauthorized`, 403 to `forbidden`, anything else to `error`. Choose the endpoint carefully: some services have no query-free ping (BookStack uses `GET /api/books?count=1` for that reason). Never follow redirects and never return response bodies.

### 5.3 Module header, constants and annotations

Create `src/ilnmors_mcp/services/readur.py`. Start from the imports and limits that Readur uses:

```python
import httpx
from mcp.types import ToolAnnotations

from .. import transfers
from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error

_MAX_LIMIT = 100
_MAX_OFFSET = 1_000_000
_MAX_TEXT_CHUNK = 20_000
...
_UPLOAD_MAX_BYTES = 512 * 1024 * 1024
```

Define the annotation constants (section 4.4) and any allow-lists (`_OCR_STATUSES`, `_SORT_FIELDS`, `_SEARCH_MODES`) as `frozenset` constants. Keep every limit as a named constant so tests can refer to the boundary.

### 5.4 `is_enabled` and credential helpers

Every adapter exposes `is_enabled(cfg)`. It returns true when the service has a `base_url` and at least one user could have credentials:

```python
def is_enabled(cfg: AppConfig) -> bool:
    scfg = cfg.service_cfg("readur")
    return bool(scfg.get("base_url")) and cfg.has_any_user_for("readur", "api_key")
```

`cfg.has_any_user_for` returns true whenever a dynamic (PostgreSQL) store is configured, otherwise it checks the static `users:` map for a user with all listed secrets. For a keyless service use only the `base_url` test (see `prometheus.is_enabled`).

Then the credential helpers. The tool-call variant reads the caller from the request context; the transfer variant takes an email because transfer handlers receive the user object explicitly:

```python
async def _get_user_token(cfg: AppConfig) -> str:
    email = require_user_email(cfg.server.require_user_header)
    ucfg = await cfg.aget_user_service_cfg(email, "readur")
    token = resolve_secret(ucfg, "api_key") if ucfg else None
    if not token:
        raise PermissionDeniedError(f"Readur is not configured for user {email}.")
    return token
```

Keep the phrase "is not configured for user": `normalize_tool_output` turns it into the terminal `missing_credentials` error.

### 5.5 Input validation helpers

Validate everything before any HTTP call, and fail with `ValueError` messages that tell the model what is allowed. Readur's helpers are good templates:

```python
def _clean_document_id(value: str, label: str = "document_id") -> str:
    cleaned = value.strip()
    try:
        return str(uuid.UUID(cleaned))
    except (ValueError, AttributeError, TypeError):
        raise ValueError(f"{label} must be a UUID.") from None

def _clean_int(value: int, label: str, *, minimum: int, maximum: int) -> int:
    if isinstance(value, bool):
        raise ValueError(f"{label} must be an integer.")
    ...
    if cleaned < minimum or cleaned > maximum:
        raise ValueError(f"{label} must be between {minimum} and {maximum}.")
    return cleaned
```

Rules: reject booleans where an integer is expected, enforce enumerations through allow-lists (`_clean_status`, `_clean_sort`), cap string lengths (`_clean_text`), validate ids with a strict pattern (UUID, regex such as `_LABEL_COLOR = re.compile(r"^#[0-9a-fA-F]{6}$")`) and always build URL paths with `quote(value, safe='')`. Tests assert that failed validation makes no HTTP call (`assert len(upstream.calls) == 2  # validation failures made no HTTP calls`).

### 5.6 `register(mcp, cfg, transport)` and the tool definitions

The registration function has a fixed signature and returns whether the service was registered:

```python
def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("readur")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    def _headers(token: str) -> dict[str, str]:
        return {"Authorization": f"Bearer {token}", "Accept": "application/json"}
    ...
    return True
```

`transport` is the injection point for tests (`httpx.MockTransport`). Pass it to every `make_async_client` call. Each tool is an `async def` decorated inside `register`, so it closes over `cfg`, `base_url` and `max_chars`. A complete read tool (Readur's `readur_labels_list`, abridged only by comments):

```python
    @mcp.tool(annotations=_READ)
    async def readur_labels_list(
        include_counts: bool = True, limit: int = 100, offset: int = 0
    ) -> str:
        """List the logged-in user's Readur labels with document counts, paged client-side (read-only)."""
        token = await _get_user_token(cfg)
        try:
            page_limit = _clean_int(limit, "limit", minimum=1, maximum=_MAX_LIMIT)
            page_offset = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            params: dict[str, Any] = {"include_counts": "true" if include_counts else "false"}
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get("/api/labels", params=params)
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, list):
                    raise ValueError("unexpected Readur labels response shape")
                labels = [_label_full(label) for label in body if isinstance(label, dict)]
                total = len(labels)
                page = labels[page_offset : page_offset + page_limit]
                has_more = page_offset + len(page) < total
                return format_json(
                    {
                        "returned": len(page),
                        "total": total,
                        "has_more": has_more,
                        "next_offset": page_offset + len(page) if has_more else None,
                        "labels": page,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing Readur labels: {sanitize_error(exc, (token,))}"
```

Pattern checklist for every tool:

1. Decorate with `@mcp.tool(annotations=...)`. The function name is the tool name; the docstring is the description shown to models and indexed by the search, so put the service name, the action and "(read-only)" or "(destructive)" in it, and keep it to one sentence.
2. Resolve the user's credential first, outside the `try`, so a missing credential raises `PermissionDeniedError` (becomes a terminal error) rather than being wrapped.
3. Validate inside the `try`.
4. Call upstream with `make_async_client(...)`; pass `follow_redirects=False` on writes.
5. `resp.raise_for_status()`, then check the JSON shape and raise `ValueError("unexpected ... response shape")` rather than assuming.
6. Return `format_json(...)` of a **summary**, not the raw upstream body. `_document_summary` deliberately drops fields such as `file_path` and `user_id`; `tests/test_readur.py` asserts that `private-path` never appears.
7. Catch `Exception` and return `Error ...: {sanitize_error(exc, (token,))}`.
8. Type hints become the JSON schema: use `str`, `int`, `bool`, `list[str]`, `str | None`. A `None` default means "omitted = unchanged" (see `readur_label_update`).

A write tool differs only by annotation and by building a payload, for example `readur_label_create` (annotation `_CREATE`) validates `color` with `_clean_label_color` and posts JSON.

### 5.7 Paging and chunking

Follow section 4.5. Readur shows both styles: `readur_documents_list` passes `limit`/`offset` upstream and reads `pagination.total` and `has_more`; `readur_labels_list` and `readur_ocr_languages_list` fetch everything and slice. Chunked text is `readur_document_ocr_text_get` (`offset`, `chunk_size`, up to `_MAX_TEXT_CHUNK`).

### 5.8 Error mapping

You normally write no mapping code: raising for status and returning `Error...: <sanitized>` is enough, and `normalize_tool_output` assigns `not_found`, `conflict`, `upstream_forbidden` and the rest from the status number (section 4.7). Add explicit handling only where the status has a service-specific meaning. Example from the Readur upload handler (transfer context, where the registry converts exceptions to HTTP statuses):

```python
            if resp.status_code in (401, 403):
                await resp.aclose()
                raise PermissionDeniedError(f"Readur denied the document upload (HTTP {resp.status_code}).")
            resp.raise_for_status()
```

`PermissionDeniedError` becomes `403 forbidden` on the transfer route and a terminal error from a tool. `ValueError` becomes `400 invalid_params`. `httpx.HTTPError` and `OSError` become `502 transfer_failed`.

### 5.9 Registering transfer kinds

If the service moves files, register transfer kinds inside `register` and add a read-only info tool per kind. Readur registers one upload and two downloads and exposes two info tools:

```python
    @mcp.tool(annotations=_READ)
    async def readur_document_transfer_info_get() -> str:
        """Show the raw-byte route to upload a Readur document (multipart, OCR language and labels optional) and download its original file. Never send bytes through the model."""
        return transfers.transfer_info(
            "readur",
            "document",
            {
                "id": "document UUID for downloads",
                "ocr_language": "optional OCR language code for uploads (e.g. deu)",
                "label_ids": "optional comma-separated label UUIDs to attach on upload",
            },
        )

    transfers.register_upload(
        "readur",
        "document",
        lambda cfg_arg, user, params, filename, content_type, size, chunks: _upload_document(
            user.email, params, filename, content_type, chunks
        ),
        domain="knowledge",
        max_bytes=_UPLOAD_MAX_BYTES,
        content_types=None,
    )
    transfers.register_download(
        "readur", "document", lambda cfg_arg, user, params: _download_document(user.email, params),
        domain="knowledge",
    )
```

The upload handler builds a streaming `multipart/form-data` body from `chunks` (an async iterator) so the file is never held in memory. The download helper `_stream_download` returns `transfers.DownloadResponse(chunks=..., status=200, content_type=..., content_length=..., filename=...)` and closes the upstream response in a `finally`. Full contract in section 7.

Because the registry is a module-level dict, registration happens once per `build_mcp_app` call and later registrations of the same `(service, kind)` replace the earlier ones. Tests call `transfers.clear()` for isolation.

### 5.10 Wire the adapter into `server.py`

Edit `src/ilnmors_mcp/server.py` in three places:

1. Import the module in the `from .services import (...)` block (alphabetical).
2. Register it in `build_mcp_app` in its domain section:

```python
    if readur.register(knowledge_mcp, cfg, transport=transport):
        enabled["knowledge"].append("readur")
```

If the service has legacy non-registry routes (OxiCloud does), also add them to the `routes=[...]` list in the Starlette app.

3. Update `summarize_config`: add the service to `per_user_checks` (with its required secret field names, here `"readur": ("api_key",)`) and to the `enabled` dict for its endpoint. Otherwise `--check-config` under-reports the service.

### 5.11 Wire the service into usage, discovery and search

- `src/ilnmors_mcp/usage.py`: add the service to `SERVICE_DOMAINS` (the tuple for its domain) and to `DOMAIN_SERVICES` text. Without the `SERVICE_DOMAINS` entry the service is missing from `service_counts` in `tools_search` and wrong-domain hints, and `search_index.query_services` will not recognise its name. Keep the `DOMAIN_SERVICES` text short (section 4.8):

```python
    "knowledge": "Outline=wiki; BookStack=books/pages; Linkding=bookmarks; Immich=photos/albums; Readur=OCR documents/labels",
```

- `src/ilnmors_mcp/discovery.py`: add a short entry to `_SERVICE_HINTS` (`"readur": "OCR documents, search and labels"`). Missing entries fall back to the service id.
- `src/ilnmors_mcp/search_index.py`: add Korean and alternate spellings of the service name and any new resource words to `_ALIASES` (Readur: `"리더": "readur"`, `"ocr": "ocr"`, `"텍스트": "text"`).

### 5.12 Config example, docs and the Ansible template

- `config.example.yaml`: add the service block with `base_url` and its service-specific keys, under the right domain heading:

```yaml
  readur:
    # App host port (not the container's internal port); personal API key per user.
    base_url: "http://host.containers.internal:8011"
```

- `docs/tools.md`: add the tools. The format is one row per tool under the domain heading `## /mcp/<domain>`: `| \`name\` | read|write | description | \`arg\`, \`arg\` (required) |`. Copy the description from the docstring. Add each transfer kind to the table under `## Transfer kinds`, and add a subsection under `## Not available upstream` for known gaps. `tests/test_docs_tools_md.py` fails when the rows do not exactly match the registered tools, or a registered transfer kind is missing from the kinds table (it looks for the text `` `service/kind` ``).
- `README.md`: the endpoint table and counts if the service is new.
- Infra repo template `ansible/roles/containers/templates/mcp/config.yaml.j2`: add the service's `base_url` there too, or the deployed gateway will not register it. The Readur host port is `services['containers']['readur']['units']['main']['ports']['http']['int']` (8011) in `ansible/inventory/group_vars/repository/services.yaml`. The Readur block there is:

```yaml
  readur:
    base_url: "http://host.containers.internal:{{ services['containers']['readur']['units']['main']['ports']['http']['int'] }}"
```

- Open WebUI connections in the infra repo (`ansible/roles/containers/tasks/openwebui.yaml`) use one URL per domain, so a new service in an existing domain needs no change there. Its descriptions (`'description': 'OxiCloud, Kaneo'` and so on) are cosmetic text and currently omit Readur.

### 5.13 Tests

Add `tests/test_<service>.py`. Look at `tests/test_readur.py` for a full example: a `MockUpstream` class that records calls and answers by path, a `_make_cfg()` that builds an `AppConfig` with a static user, and `_call` / `_tools` helpers that post JSON-RPC to the app. Run the app in process with `build_app(cfg, transport=httpx.MockTransport(handler))` inside `TestClient`.

A minimal, complete test for the `readur_labels_list` tool (this file was run against the repository to confirm it passes):

```python
"""Minimal adapter test: one tool, one mocked upstream, no real network."""
import json

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app

HEADERS = {
    "Authorization": "Bearer test-token",
    "X-Client-User-Email": "il@example.internal",
    "X-Client-User-Role": "user",
    "Accept": "application/json, text/event-stream",
}


def _cfg() -> AppConfig:
    return AppConfig(
        server=ServerConfig(auth_token="test-token"),
        users={"il@example.internal": {"readur": {"api_key": "readur_pat_secret"}}},
        services={"readur": {"base_url": "http://readur.local"}},
    )


def _call(client, name, arguments):
    resp = client.post(
        "/mcp/knowledge",
        headers=HEADERS,
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call",
              "params": {"name": name, "arguments": arguments}},
    )
    assert resp.status_code == 200, resp.text
    return resp.json()["result"]


def test_labels_list_uses_the_callers_key_and_pages():
    seen = []

    def upstream(request: httpx.Request) -> httpx.Response:
        seen.append((request.method, request.url.path, request.headers["authorization"]))
        return httpx.Response(200, json=[{"id": "x", "name": "Finance", "color": "#0969da"}])

    app = build_app(_cfg(), transport=httpx.MockTransport(upstream))
    with TestClient(app) as client:
        result = _call(client, "readur_labels_list", {"limit": 1})
    body = json.loads(result["content"][0]["text"])
    assert body["returned"] == 1 and body["has_more"] is False
    assert seen == [("GET", "/api/labels", "Bearer readur_pat_secret")]
```

What a good adapter test file covers (all present in `tests/test_readur.py`):

- Each tool's upstream method, path, query and body, and that the Authorization header is the **calling user's** credential.
- That a second user without credentials is refused (`missing_credentials`) and sees none of the first user's data.
- Validation failures produce a message and make zero upstream calls.
- Paging fields and chunk continuation.
- Upstream 4xx mapping (a 409 duplicate label, a 400 OCR language).
- That secrets and private upstream fields never appear in output.
- Annotations: read tools are `readOnlyHint=True`, write tools are not (`_tools(client)` reads `tools/list`).
- Transfers: upload and download through `/mcp/knowledge/transfer/readur/document`, including size limit and error statuses.
- The catalog connection check (`test_service_connection`) and the health tool for the new service.

### 5.14 Checklist

Tick every line before you call an adapter finished.

- [ ] `catalog.py`: `ServiceSpec` in `SERVICE_CATALOG` (keyed service id, correct `domain`, fields, `admin_only`).
- [ ] `catalog.py`: `elif service == "<id>":` branch in `test_service_connection`.
- [ ] `services/<id>.py`: `is_enabled`, credential helper(s) with the "is not configured for user" message, `register(mcp, cfg, transport) -> bool`.
- [ ] Every tool has annotations, a one-sentence docstring, validated input, `raise_for_status`, summarised output through `format_json`, and `sanitize_error(exc, (token,))`.
- [ ] Names follow `<service>_<resource>[_<qualifier>]_<action>` and the service id has no underscore.
- [ ] Lists and text readers return `has_more` and `next_offset`.
- [ ] Transfer kinds registered (`register_upload`, `register_download`) and one `*_transfer_info_get` read tool each.
- [ ] `server.py`: import, `register` call in `build_mcp_app`, `summarize_config` (`per_user_checks` and `enabled`).
- [ ] `usage.py`: `SERVICE_DOMAINS` and `DOMAIN_SERVICES`; initialize text still under 1900 characters.
- [ ] `discovery.py`: `_SERVICE_HINTS`; compact catalog still under 12000 characters.
- [ ] `search_index.py`: Korean and alternate-word `_ALIASES`.
- [ ] `config.example.yaml`: service block.
- [ ] `docs/tools.md`: tool rows, transfer kinds rows, gaps.
- [ ] `tests/test_<id>.py`, then the whole suite green (`.venv/bin/pytest -q`).
- [ ] Infra repo: `config.yaml.j2` service block; releases/tag flow (section 9).
- [ ] Bump the version if this ships (`pyproject.toml` and `src/ilnmors_mcp/__init__.py`).

---

## 6. How to add a tool to an existing service

Short version of section 5.

1. Open the adapter, for example `src/ilnmors_mcp/services/readur.py`. Find a similar tool and copy its structure.
2. Choose the name by the rule in section 4.3 and the annotation constant by section 4.4.
3. Add helper validators only if existing ones (`_clean_int`, `_clean_document_id`, ...) do not cover the input.
4. Write the tool inside `register(...)`. Resolve the token, validate, call upstream, `raise_for_status`, return `format_json` of a summary, catch and `sanitize_error`.
5. If it lists things, add paging fields (`has_more`, `next_offset`).
6. Add a row to `docs/tools.md` under the right `## /mcp/<domain>` heading. Copy the docstring; list arguments with `(required)` where there is no default. `tests/test_docs_tools_md.py` compares names only, but keep the row accurate.
7. Add a test next to the existing ones in `tests/test_<service>.py` using the existing `MockUpstream`: add a branch to `respond()` for the new path, then call the tool and assert method, path and the caller's credential.
8. Add Korean or alternate vocabulary to `_ALIASES` only if the new resource or action word is not already there.
9. Run `.venv/bin/pytest -q`. The compact catalog test will fail if the added description pushed `tools_search` over its budget; the docs test will fail if you forgot the row.

A hypothetical example (not in the repository): a tool `readur_document_download_url_get` would be annotated `_READ`, named resource `document`, qualifier `download_url`, action `get`, validated with `_clean_document_id`, and registered next to `readur_document_get`.

---

## 7. File transfers

Models must never carry file bytes. The gateway offers raw-byte HTTP routes next to the MCP endpoint; an agent or CLI sends the file straight to the route and uses MCP tools only for metadata.

### 7.1 The generic registry (`src/ilnmors_mcp/transfers.py`)

```python
transfers.register_upload(service, kind, handler, *, domain, max_bytes=DEFAULT_MAX_BYTES, content_types=None)
transfers.register_download(service, kind, handler, *, domain)
```

- Names: `service` and `kind` must match `^[a-z0-9][a-z0-9._-]{0,63}$` (`_NAME`); `domain` must be one of the four. Invalid input raises `ValueError` at registration, which happens at server start.
- `DEFAULT_MAX_BYTES` is 512 MiB. `max_bytes` must be a positive integer.
- `content_types` is `None` (any well-formed media type) or a list of exact types or `type/*` ranges, for example `("image/*",)`. Entries are validated against `_CONTENT_TYPE_PATTERN`.

Handler signatures (type aliases `UploadHandler` and `DownloadHandler`):

```python
UploadHandler = Callable[
    [AppConfig, RequestUser, dict[str, str], str | None, str, int, AsyncIterator[bytes]],
    Awaitable[dict[str, Any]],
]
DownloadHandler = Callable[[AppConfig, RequestUser, dict[str, str]], Awaitable["DownloadResponse"]]
```

Upload handler arguments, in order: `cfg`, `user` (the `RequestUser`), `params` (query string as `dict[str, str]`), `filename` (from `X-File-Name` header or `filename` query param, reduced to a safe single component, may be `None`), `content_type` (lower-cased media type without parameters), `size` (bytes), `chunks` (async iterator over the spooled body). It returns a JSON-serialisable dict; `ok: true` is added if missing. A non-dict or unserialisable result becomes `502 transfer_failed`.

Download handlers return `DownloadResponse`:

```python
@dataclass
class DownloadResponse:
    chunks: AsyncIterator[bytes]
    status: int = 200
    content_type: str = "application/octet-stream"
    content_length: int | None = None
    filename: str | None = None
    headers: dict[str, str] = field(default_factory=dict)
```

Only `200` and `206` are streamed; any other status is reported as `{"ok": false, "error": "download_failed", "status": N}`. Pass-through `headers` are limited to `etag`, `content-range`, `accept-ranges`, `last-modified` (`_DOWNLOAD_HEADERS`). The response always carries `Cache-Control: no-store`, `X-Content-Type-Options: nosniff` and a `Content-Disposition: attachment`.

Exceptions in handlers map to statuses: `PermissionDeniedError` to 403 `forbidden`, `ValueError` to 400 `invalid_params`, `httpx.HTTPError` or `OSError` to 502 `transfer_failed`. Any other exception propagates as a server error, so catch expected upstream failures and convert them.

### 7.2 The route

```
GET  /mcp/<domain>/transfer/<service>/<kind>?<params>    download, needs read scope
PUT  /mcp/<domain>/transfer/<service>/<kind>?<params>    upload, needs write scope
```

`routes(cfg)` in `transfers.py` returns the single Starlette `Route("/mcp/{domain}/transfer/{service}/{kind}", ...)`, mounted in `build_mcp_app` before the `Mount("/mcp/<domain>")` entries. The order of checks in `_handle_transfer`:

1. Identity mismatch: a personal key plus a forwarded `X-Client-User-Email` that differs from the key owner returns `403 identity_mismatch`.
2. Domain and scope: the key must include the domain, and PUT needs `write` (GET needs `read` or `write`) else `403 forbidden`.
3. Registration lookup: `404 not_found` when no handler is registered for that `(service, kind)` in that domain.
4. Upload only: bad media type `400 invalid_content_type`; not in the allow-list `415 unsupported_media_type`; declared `Content-Length` above the limit or not numeric `413 invalid_or_excessive_length`; streamed bytes above the limit `413 payload_too_large`; length differs from the header `400 length_mismatch`. The body is spooled to a temporary file first, so the handler only runs on a fully validated, known-length body.

The authentication middleware runs before all of this, so the same bearer key as the MCP connection works.

### 7.3 The `*_transfer_info_get` tools

Each transfer kind has a discoverable read tool built with `transfers.transfer_info(service, kind, params_doc)`. It returns JSON with the endpoint, methods, parameter documentation, upload limits and a ready-made CLI line. `readur_document_transfer_info_get` returns `"endpoint": "/mcp/knowledge/transfer/readur/document"` and the CLI hint. Model instructions tell the agent to find these tools via `tools_search` ("upload", "download" and "file" words match them) and never to send base64.

### 7.4 OxiCloud legacy routes

OxiCloud predates the registry and keeps its own route, implemented in `src/ilnmors_mcp/file_transfer.py`:

```
GET /mcp/pim/files/<path>      download (optional Range: bytes=start-end, If-Match)
PUT /mcp/pim/files/<path>      upload (needs If-None-Match: * to create, or the current strong If-Match ETag to replace)
```

Limit: `services.oxicloud.transfer_max_bytes` (default 512 MiB). Uploads without a precondition get `428 precondition_required`. `oxicloud_file_transfer_info_get(path)` describes it. Small payloads can instead use `oxicloud_file_bytes_create` / `oxicloud_file_bytes_update` with base64 up to `webdav_max_bytes` (default 524288 bytes).

`file_transfer.register(mcp, cfg)` (the info tool) is called from `build_mcp_app` right after `oxicloud.register` succeeds, and `file_transfer.routes(cfg, transport)` supplies the route.

### 7.5 The `ilnmors-mcp-file` CLI

Entry point `ilnmors_mcp.file_client:main`. It streams files with SHA-256 and atomic local writes. It needs an issued key, from `ILNMORS_MCP_ACCESS_KEY` or `--key-file` (a regular file with mode 0600). Never place the key in a command argument. The `--url` is the MCP origin (a trailing `/mcp/pim` is stripped); plain `http` is accepted only for loopback, `localhost`, `host.containers.internal` or `*.internal` hosts.

Legacy OxiCloud mode (positional paths):

```sh
export ILNMORS_MCP_ACCESS_KEY="$(cat ~/.config/ilnmors/mcp.key)"     # keep the file mode 0600
ilnmors-mcp-file --url http://localhost:8090 upload ./document.pdf documents/document.pdf
ilnmors-mcp-file --url http://localhost:8090 download documents/document.pdf ./downloaded.pdf
ilnmors-mcp-file --url http://localhost:8090 upload --etag '"abc123"' ./document.pdf documents/document.pdf   # replace
```

Generic mode (`--service` and `--kind` together; the single positional is the local file):

```sh
ilnmors-mcp-file --url http://localhost:8090 --key-file ./mcp.key \
  upload --service readur --kind document --domain knowledge \
  --param ocr_language=eng ./scan.pdf

ilnmors-mcp-file --url http://localhost:8090 \
  download --service readur --kind document --domain knowledge \
  --param id=550e8400-e29b-41d4-a716-446655440000 ./scan.pdf --overwrite

ilnmors-mcp-file --url http://localhost:8090 \
  download --service readur --kind thumbnail --param id=550e8400-e29b-41d4-a716-446655440000 ./thumb.jpg
```

Notes: `--param NAME=VALUE` repeats; `--domain` may be omitted and the CLI probes `pim`, `knowledge`, `home`, `ops` in order, continuing only on a 404; `--filename` sets the remote filename for generic uploads (default: local basename); downloads refuse to replace an existing file unless `--overwrite`. Output is one JSON line. For a bridge key, `ILNMORS_MCP_USER_EMAIL` and `ILNMORS_MCP_USER_ROLE` supply the forwarded identity; personal keys keep their bound identity.

The Open WebUI side is `examples/openwebui_file_transfer.py` (Workspace Tool `homelab_file_transfer`); setup is in `docs/file-transfer.md`.

---

## 8. Testing

### 8.1 Running the suite

```sh
cd projects/mcp
python3 -m venv .venv                      # first time only
.venv/bin/pip install -e ".[dev]"
.venv/bin/pytest -q                        # whole suite
.venv/bin/pytest -q tests/test_readur.py   # one file
.venv/bin/pytest -q -k "labels"            # by name
```

pytest is configured in `pyproject.toml`: `testpaths = ["tests"]`, `asyncio_mode = "auto"`. The expected result for the current tree is 397 passed. If you run pytest from a directory outside the project, a stray `conftest.py` in a parent directory can break collection; run from the repository root.

### 8.2 Structure

`tests/` has one file per concern (46 test files). Groups:

| Group | Files |
| --- | --- |
| Per-service adapters | `test_readur.py`, `test_outline_extended.py`, `test_bookstack_extended.py`, `test_forgejo_extended.py`, `test_immich_extended.py`, `test_tandoor_extended.py`, `test_mastodon_extended.py`, `test_linkding_extended.py`, `test_sure_extended.py`, `test_kaneo_extended.py`, `test_oxicloud_*.py`, `test_pim_*.py`, `test_knowledge_*.py`, `test_home_ops_writes.py`, `test_monitoring_writes.py`, `test_loki_logql.py`, `test_remaining_adapters.py` |
| Core and security | `test_core_and_security.py`, `test_access_keys.py`, `test_crypto_and_store.py`, `test_oidc_and_ui.py`, `test_mcp_endpoints.py` |
| Discovery and contract | `test_compact_catalog.py`, `test_search_index.py`, `test_usage_instructions.py`, `test_output_contract.py` |
| Transfers | `test_transfers.py`, `test_file_transfer.py`, `test_file_client.py`, `test_openwebui_file_transfer.py` |
| Health | `test_health.py`, `test_healthcheck_cli.py`, `test_bookstack_health.py` |
| Docs | `test_docs_tools_md.py` |

### 8.3 Mock upstream patterns

Tests never touch a real service. `build_mcp_app` and `build_app` (an alias) accept `transport=` and hand it to every adapter, which hands it to `make_async_client`. Use `httpx.MockTransport(handler)` where `handler(request) -> httpx.Response`:

- Record `request.method`, `request.url.path`, `request.url.query`, `request.headers["authorization"]`, `request.content` and assert on them (`RecordedCall` in `tests/test_readur.py`).
- Answer by path and method; return `httpx.Response(200, json=...)`, or `404`/`409` to test error mapping.
- To prove no upstream call happens (validation, scope failures), use a handler that raises, such as `_no_http` in `tests/test_compact_catalog.py`.
- Authentication in tests: either `ServerConfig(auth_token=...)` with `X-Client-User-*` headers (legacy path), or a `MemoryAccessKeyStore` plus `_issue_into(...)` from `tests/test_access_keys.py` to create a personal or bridge key record, then pass `access_key_store=` to `build_app`.
- `TestClient(app)` must be used as a context manager so the FastMCP session managers start (lifespan).
- Transfer tests spin up the registry with fake handlers (`tests/test_transfers.py`) and call `transfers.clear()` first.

### 8.4 What the guard tests protect

| Test | Guards |
| --- | --- |
| `tests/test_docs_tools_md.py` | `docs/tools.md` lists exactly the registered tools per domain (no missing, extra or duplicate rows, each non-health tool in one domain) and every registered transfer kind appears in the "Transfer kinds" section. |
| `tests/test_compact_catalog.py` | Compact mode exposes exactly `mcp_health_check`, `tools_search`, `service_read`, `service_write` (16 across four domains) in under 12000 characters; paging through `tools_search` returns every native tool with its full schema; read-only keys cannot see or call writes or other domains; native errors are preserved. |
| `tests/test_usage_instructions.py` | Initialize instructions contain the key phrases (`terminal=true`, `tools_search`, ...) and stay under 1900 characters; routing errors and zero-match results carry next actions. |
| `tests/test_output_contract.py` | `format_json` returns valid JSON at every budget, never skips rows silently, keeps cursors and ids; HTTP errors become safe envelopes; empty results are successes. |
| `tests/test_search_index.py` | Plural and Korean vocabulary resolves to the right tools. |
| `tests/test_access_keys.py`, `tests/test_core_and_security.py` | Key validation, scope enforcement, domain and admin boundaries, no identity escalation through headers. |
| `tests/test_crypto_and_store.py` | Encryption round trips, AAD binding, subkey separation. |
| `tests/test_oidc_and_ui.py` | OIDC verification, CSRF/Origin, rate limits, headers. |
| `tests/test_health.py`, `tests/test_healthcheck_cli.py` | Health tool uses only the caller's credentials and leaks nothing; probe CLI behaviour. |

When a guard test fails after your change, read the assertion: it is nearly always telling you to update a doc row, shorten a description, or add a transfer kind row.

---

## 9. Build, release and deploy

### 9.1 Run locally for development

Install and test, then start the server with a small config. This was run against the repository: it registers Readur, reports it in `/healthz`, and answers a compact `tools_search`.

```sh
cd projects/mcp
.venv/bin/pip install -e ".[dev]"
```

`dev.yaml` (keep it outside Git; `config.yaml` and `config.local.yaml` are in `.gitignore`):

```yaml
server:
  host: "127.0.0.1"
  port: 8090
  auth_token: "dev-local-token"
  require_user_header: false
  default_user: "dev@example.internal"
  default_role: "admin"
users:
  dev@example.internal:
    readur:
      api_key: "readur_pat_..."        # your real key if you point at a real Readur
services:
  readur:
    base_url: "http://127.0.0.1:8011"
```

```sh
.venv/bin/ilnmors-mcp --config dev.yaml --check-config      # validate, print summary
ILNMORS_MCP_COMPACT_TOOLS=1 .venv/bin/ilnmors-mcp --config dev.yaml
curl -s http://127.0.0.1:8090/healthz
curl -s -X POST http://127.0.0.1:8090/mcp/knowledge \
  -H 'Authorization: Bearer dev-local-token' \
  -H 'Accept: application/json, text/event-stream' \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"tools_search","arguments":{"query":"readur label","limit":2}}}'
```

Without a `database` block there is no credential store and no UI; credentials come from `users:` and the legacy token authenticates (with no key store, the server does not fail closed when `auth_token` is unset, so always set one). To exercise the UI and issued keys you need PostgreSQL, `secret_key`, `oidc` and `ui_port`; the unit tests use in-memory stores instead.

### 9.2 Containerfile

`Containerfile` (for a local image from the working tree):

```dockerfile
FROM docker.io/library/python:3.13-slim
...
RUN groupadd --gid 1000 mcp && useradd --uid 1000 --gid 1000 --create-home --shell /usr/sbin/nologin mcp
WORKDIR /app
COPY pyproject.toml README.md ./
COPY src ./src
RUN pip install --no-cache-dir .
USER 1000:1000
EXPOSE 8090 8091
CMD ["ilnmors-mcp"]
```

```sh
podman build -t ilnmors-mcp:0.4.2 -f Containerfile .
```

`.containerignore` excludes `tests`, `.venv`, `.git`, local configs and key files. Static assets are included because `pyproject.toml` lists `static/*.css`, `static/*.js` and `static/*.svg` as package data.

The production image is **not** built from this Containerfile. Ansible renders its own `ansible/roles/containers/templates/mcp/build/Containerfile.j2` (infra repo), which installs from the GitHub source archive of a tag:

```dockerfile
FROM {{ releases['containers']['mcp']['repository'] }}:{{ releases['containers']['mcp']['build']['base']['tag'] }}
ARG MCP_TAG={{ releases['containers']['mcp']['build']['source']['tag'] }}
...
    && pip install --no-cache-dir "{{ releases['containers']['mcp']['build']['source']['repository'] }}/archive/refs/tags/${MCP_TAG}.tar.gz"
```

So a deployment installs whatever is at the tag on GitHub. Local uncommitted changes are never deployed unless you build a direct trial image yourself (the infra README records that an earlier trial did exactly that, with a `0.3.0-local-<hash>` image tag).

### 9.3 Versioning and tagging

The version lives in two places that must match: `pyproject.toml` (`version = "0.4.2"`) and `src/ilnmors_mcp/__init__.py` (`__version__ = "0.4.2"`). `/healthz` reports `__version__`.

Release steps (commit and push only when you decide to; each Git state change is your explicit action):

1. Update both version strings, `docs/release-v0.3.0.md`-style release notes (a new `docs/release-vX.Y.Z.md`), and fold `docs/release-notes-next.md` into it.
2. Run `.venv/bin/pytest -q`.
3. Commit, then tag and push the tag so GitHub can serve the archive:

```sh
git tag v0.3.1
git push origin main v0.3.1
```

Existing tags are `v0.2.2`, `v0.2.3`, `v0.3.0`, `v0.4.0`, `v0.4.1`, `v0.4.2`. The Ansible build downloads `https://github.com/ilnmors/mcp/archive/refs/tags/<tag>.tar.gz`, so the tag must exist remotely before you deploy. Branch name `main` is an assumption; use your actual branch.

### 9.4 `releases.yaml` fields used by Ansible (infra repo)

File: `ansible/inventory/group_vars/repository/releases.yaml`, entry `containers.mcp`:

```yaml
    mcp:
      name: "mcp"
      repository: "docker.io/library/python"
      tag: "0.4.2"
      build:
        status: true
        base:
          tag: "3.13-slim"
        source:
          repository: "https://github.com/ilnmors/mcp"
          tag: "v0.4.2"
```

| Field | Used for |
| --- | --- |
| `tag` | The resulting local image tag, `<internal-domain>/app/mcp:<tag>` when building (`containers_container_repository` in `roles/containers/tasks/deploy.yaml`), and the `Image=` line of the Quadlet |
| `repository` | Base image repository (`FROM ...`) for the build; the pull source only if building is disabled |
| `build.status` | `true` makes `containers_build_enabled` true (the image is built on the app node) |
| `build.base.tag` | Base image tag (`3.13-slim`) |
| `build.source.repository` | Source repository for the pip install |
| `build.source.tag` | Git tag installed into the image |

Changing `tag` alone changes the image name but not the code; changing `build.source.tag` alone changes the code but not the image name. Change both together for a release. Always change `tag` when the source changes: `deploy.yaml` skips rebuilding when an archived image for the same `tag` already exists (it rebuilds only when the archive is missing or the rendered build files changed), so a new `build.source.tag` under an unchanged `tag` may silently keep the old code.

Service definition: `ansible/inventory/group_vars/repository/services.yaml`, `services.containers.mcp.units.main`. It sets `hosts: ["app"]`, the public domain (`mcp`) and internal domain (`mcp.app`), `subuid: 100999`, ports (`mcp` 8090 and `http` 8091, both `tcp`, host `int` equal to container) and the OIDC dependency (`redirect_uris: ["/auth/oidc/callback"]`, scopes, `auth_method: "client_secret_basic"`, `pkce: true`).

### 9.5 What the Ansible task does

`ansible/roles/containers/tasks/mcp.yaml` (included from `roles/containers/tasks/main.yaml` with the tag `mcp`) performs, in order: register the PostgreSQL database and account, register the Authelia OIDC client, generate `secrets.mcp.auth_token` and `secrets.mcp.secret_key` if missing, create the container directories (`<home>/containers/mcp`, `.../ssl`), deploy the root certificate, render `config.yaml` from `templates/mcp/config.yaml.j2`, register the four Podman secrets, build or load the image (`deploy.yaml`), render the Quadlet `mcp.container` from `templates/mcp/mcp.container.j2`, start `mcp.service` in the user scope and flush handlers. Config, secret or image changes notify `notification_restart_mcp`, which restarts `mcp.service`.

### 9.6 Deploy command

From the infra repo, directory `ansible/`:

```sh
cd ~/workspace/repository/ansible
ansible-playbook playbooks/nodes/app.yaml --tags mcp
```

`ansible.cfg` sets `ask_vault_pass=True`, so the command prompts for the vault password; enter it interactively and never put it in a file or on the command line. The play loads secrets from the console host and escalates with the app sudo password from the same secrets, so no other prompts are expected. Run the command so you see the end of the output (the `PLAY RECAP` and any `fatal` lines); do not detach it. Run `--syntax-check` first when you changed templates:

```sh
ansible-playbook playbooks/nodes/app.yaml --syntax-check
```

Before a first deploy of a new tag, confirm the tag exists on GitHub (section 9.3) and that `releases.yaml` names it.

Verify after deploy, on the app node as the user that runs the Quadlet services:

```sh
systemctl --user status mcp.service
podman ps --filter name=mcp --format '{{.Names}} {{.Status}}'
podman healthcheck run mcp                       # runs ilnmors-mcp-healthcheck
podman exec mcp ilnmors-mcp-healthcheck; echo $?
curl -s http://127.0.0.1:8090/healthz           # version and registered services
```

`/healthz` shows the deployed `version` and which services registered, so check there that Readur (or your new service) is listed under `/mcp/knowledge`.

### 9.7 Rollback

Images are kept: `deploy.yaml` archives images under `<data>/archives/containers/<repo>_<tag>.tar` and loads them when absent, and Podman keeps previous local images until pruned.

1. In `releases.yaml` set `tag` and `build.source.tag` back to the previous pair (for example `0.2.3` and `v0.2.3`; both tags exist in the source repository).
2. Re-run `ansible-playbook playbooks/nodes/app.yaml --tags mcp`. Because the image name changes, the Quadlet is re-rendered and the service restarts onto the older image.
3. Confirm the version in `/healthz`.

Rolling back code does not roll back data. The `user_credentials` and `api_access_keys` tables are created with `CREATE TABLE IF NOT EXISTS` and are forward compatible, so no database action is needed. A config template that references newer keys is harmless to an older gateway (unknown keys are ignored), but an older gateway will not register services it does not know.

### 9.8 Logs

The container is a rootless Quadlet named `mcp`:

```sh
journalctl --user -u mcp.service -n 200 --no-pager
journalctl --user -u mcp.service -f
podman logs --tail 200 mcp
```

uvicorn logs requests at `info` level. Log lines contain method, path and status, not bodies. The Quadlet has `Restart=always` and `ExecStartPre` waits for PostgreSQL (`nc -zv`), so a crash loop with 30 second restarts usually means the database is not reachable or the config is invalid; run `--check-config` against the rendered file (`<home>/containers/mcp/config.yaml` on the app node) to see warnings.

Reading server logs is a sensitive operation in your workspace rules when other services' logs may be mixed in; filter on the server (`-u mcp.service`) as above.

### 9.9 Connecting clients

**Open WebUI** is configured by Ansible (`ansible/roles/containers/tasks/openwebui.yaml`), not by hand. It creates four MCP connections, one per domain, each of type `mcp`, with URL `http://host.containers.internal:8090/mcp/<domain>`, `auth_type: bearer` and the key from `secrets.mcp.openwebui_api_key` (preferred) or `secrets.mcp.auth_token` (migration fallback):

| Connection id | URL path |
| --- | --- |
| `homelab-pim` | `/mcp/pim` |
| `homelab-knowledge` | `/mcp/knowledge` |
| `homelab-home` | `/mcp/home` |
| `homelab-ops` | `/mcp/ops` |

To give Open WebUI a newly issued bridge key instead: sign into the UI as an admin, issue a `bridge` key with the domains and scopes you want Open WebUI to have (`write` only if users should be able to change data), store it with your encrypted secrets workflow as `secrets.mcp.openwebui_api_key` (never in plain text in Git or here), re-run the Open WebUI play, then revoke the imported record. Open WebUI must forward the user headers (`X-Client-User-Email` and role); a bridge request without the email header is refused with 401.

**Claude Code and other MCP clients.** Port 8090 is internal to the app VM, so a client outside it needs an SSH tunnel. Issue a **personal** key in the UI (choose only the domains and scopes the client needs; `write` only when required), then:

```sh
ssh -N -L 8090:127.0.0.1:8090 <app-host>        # <app-host> is your SSH name for the app node; leave it running
claude mcp add --transport http ilnmors-knowledge http://localhost:8090/mcp/knowledge \
  --header "Authorization: Bearer $ILNMORS_MCP_ACCESS_KEY"
```

Repeat for `pim`, `home` and `ops` (the last needs a key issued by an admin). The `claude mcp add --transport http ... --header` syntax is the Claude Code CLI's (checked against `claude mcp add --help`: `-t/--transport http`, `-H/--header` repeatable); the gateway's own contract is only "Streamable HTTP at `http://<host>:8090/mcp/<domain>` with a bearer key". From the console, reach the app VM with the SSH alias `app` (`~/.ssh/config`), e.g. `ssh -N -L 8090:localhost:8090 app`. Whether port 8090 is reachable from other hosts without a tunnel depends on the app VM's network rules, which this repository does not define; the documented design keeps it internal. Because tools resolve upstream credentials for the key's owner, remember to store your own service credentials in the UI first.

### 9.10 Adding the Readur connection

1. Gateway side: ensure `services.readur.base_url` is `http://host.containers.internal:8011` (Readur's published host port, `services.containers.readur.units.main.ports.http.int` in `services.yaml`). In `config.example.yaml` this is already present. In the infra template `config.yaml.j2` it is **not yet present** (see section 5.12), so add the block there and re-run the deploy.
2. User side: in Readur, sign in and create a personal API key (Settings, API keys; the UI hint says the key looks like `readur_pat_...`). In the gateway UI open the Readur card, paste the key into **Personal API Key**, save, then press Test (it calls `GET /api/auth/me`).
3. Verify through any client: `tools_search` with `readur`, or `mcp_health_check` (the Readur row should be `ok`). A first read: `service_read` with `tool_name: "readur_labels_list"`.

---

## 10. Troubleshooting

Start every investigation with the two cheapest facts: `curl -s http://127.0.0.1:8090/healthz` (version, which services registered, catalog mode) and the error envelope the client received (`error`, `status`, `terminal`, `next_action`).

| Symptom | Likely cause | How to diagnose and fix |
| --- | --- | --- |
| HTTP 401 `{"error":"unauthorized"}` on any `/mcp/...` call | Wrong, revoked or expired key; or a value that was never issued or imported (with a key store, `auth_token` alone is not accepted) | Check the key prefix (`ilak.<id>.`), look at the key's status in the UI list (revoked/expiry), confirm you used the `Authorization: Bearer <key>` header. Import an existing value with `ilnmors-mcp-import-key`. |
| HTTP 401 `trusted-bridge keys require the forwarded X-Client-User-Email header` | Bridge key used without identity headers | Bridge keys are for Open WebUI. Use a personal key for agents, or make the proxy forward `X-Client-User-Email`. |
| HTTP 403 `{"error":"Forbidden"}` with a bridge key | The forwarded account has no active access key of its own, or it forwards `X-Client-User-Role: admin` while the role on its newest active key is `user` | Issue a key for that account in the UI (reissue after an LDAP role change). |
| HTTP 403 `the '<domain>' endpoint is not in this access key's domain scope` | Key issued without that domain | Issue a new key with the domain (domains cannot be edited). |
| HTTP 403 `forbidden: admin role required for /mcp/ops` | Caller is not admin. For personal keys the role was captured at issuance | Issue the key while signed in as a member of `oidc.admin_groups`; after role changes revoke and reissue. |
| Tool result `error: "forbidden"`, `terminal: true`, "scopes do not permit" | Read-only key calling a write tool | Issue a key with `write` scope, only when writes are intended. |
| Compact error `wrong_router` | Read tool sent to `service_write`, or the reverse | Follow `next_action`: the right router is named. Read tools go to `service_read`. |
| `compact_routing` | Native tool name called directly in compact mode | Call `tools_search`, then `service_read` or `service_write` with `tool_name`. |
| `invalid_tool` ("Unknown or invalid router target") | Misspelled or invented tool name; domain mismatch | Search the exact name; the hint says which domain the service belongs to. In `/healthz`, confirm the service is registered on that endpoint. |
| Tool is missing from `tools_search` | Service not registered (no `base_url`, no credentials in static mode); a read-only key hides writes; adapter not in `SERVICE_DOMAINS` | `/healthz` endpoints list; `--check-config`; check key scopes. `service_counts` shows what the caller can see. A new adapter missing from `usage.py` `SERVICE_DOMAINS` is absent from the counts. |
| `missing_credentials`, `terminal: true` ("not configured for user ...") | The caller has not stored a credential for that service | Sign into the UI and save the service's key. Check the right identity: with a bridge key the forwarded email decides whose credentials are used. |
| `upstream_unauthorized` / `upstream_forbidden` (terminal) | The stored credential is invalid or lacks upstream permissions | Use the UI Test button, regenerate the key in the upstream app, and for Forgejo or Mastodon confirm the token's scopes. |
| `not_found` (404) | Wrong id or path; the resource belongs to another user | List first, then use an exact returned id. |
| `conflict` (409) | Duplicate (for example a label name that exists) | Inspect the existing resource; do not repeat the write. |
| `precondition_failed` (412) | Stale ETag (OxiCloud, DAV) | Re-read to get the current ETag, then retry with it. |
| `upstream_timeout` or `unreachable` in `mcp_health_check` | Upstream down, wrong `base_url` or port, DNS | From the app node run `curl` against the configured `base_url` (for example `http://host.containers.internal:8011`); remember it is the host published port, not the container port. Raise `server.http_timeout_seconds` only if the upstream is genuinely slow. |
| TLS errors to internal HTTPS upstreams | Internal CA not trusted | Check `server.ca_bundle` points to the mounted root certificate (`/etc/ssl/mcp/...`). |
| `output_limit` with `retry_same_page` | Result bigger than `default_max_chars` | Retry the same page with a smaller `limit` and the same offset. For a schema larger than the budget, `tools_search` with `include_schema=false`. |
| `tool_error` with a validation message | Argument failed adapter validation | Read the message (for example `limit must be between 1 and 100.`); no upstream call was made. |
| Transfer: 403 `identity_mismatch` | Personal key plus a forwarded email of a different user | Remove the forwarded identity headers, or use the owner's own key. |
| Transfer: 403 `forbidden` | Key lacks the domain, or lacks write for PUT | Reissue with proper domain and scope. |
| Transfer: 404 `not_found` | Wrong domain in the URL, or the kind is not registered | The domain in the URL must equal the registration's domain; check `docs/tools.md` "Transfer kinds". |
| Transfer: 413 `invalid_or_excessive_length` / `payload_too_large` | Over `max_bytes` (Readur 512 MiB; OxiCloud `transfer_max_bytes`) | Split or raise the limit in the service config where it is configurable. |
| Transfer: 415 `unsupported_media_type` | Kind has a `content_types` allow-list | Send a permitted type (see its info tool). |
| Transfer: 400 `invalid_params` | Handler raised `ValueError` (missing `filename`, bad UUID) | Check the required params in `*_transfer_info_get`. |
| Transfer: 502 `transfer_failed` / `download_failed` | Upstream refused or unreachable | Check the same service from a tool call (`readur_document_get`) and the container logs. |
| UI login loops or fails | `public_url` wrong, OIDC redirect URI mismatch, user not in `allowed_groups` | `redirect_uri` is `<public_url>/auth/oidc/callback`; compare with the Authelia client (`services.yaml` `redirect_uris`). |
| UI call returns 403 on PUT/POST/DELETE | CSRF header or `Origin` check failed | The browser must send `X-CSRF-Token` from `/api/me` and an `Origin` equal to `public_url`. |
| Container restarts every 30 s | PostgreSQL unreachable (`ExecStartPre`), invalid config, secret mount missing | `journalctl --user -u mcp.service`, then `ilnmors-mcp --config <file> --check-config`. A startup error such as "server.ui_port must differ from server.port" is printed to stderr. |
| All stored credentials stopped working after a redeploy | `secret_key` changed | Restore the previous secret key. If it is lost, users must re-enter service credentials. |

A good debugging loop for a single tool: reproduce with `curl` against `/mcp/<domain>` using a test key, inspect the JSON envelope, then run the matching test (`.venv/bin/pytest -q tests/test_<service>.py -k <name>`), and add a failing test before fixing.

---

## 11. Reference

| Document | Contents |
| --- | --- |
| `docs/tools.md` | Complete tool catalogue per domain (read/write, description, arguments), the "Transfer kinds" table, "Not available upstream" notes, the naming rule. Checked by `tests/test_docs_tools_md.py`. |
| `docs/file-transfer.md` | File transfer design, the generic registry description, the `ilnmors-mcp-file` CLI, Open WebUI attachment tool, limits. |
| `docs/agent-usage.md` | The model-facing usage contract, search indexing and names; source of truth is `src/ilnmors_mcp/usage.py`. |
| `docs/release-v0.4.0.md` | Changes in 0.4.0 (tool renames, new Readur adapter, tool counts). |
| `docs/release-v0.4.1.md` | Changes in 0.4.1 (stored keys only with a database, key import). |
| `docs/release-v0.4.2.md` | Changes in 0.4.2 (X-Client-User identity headers only). |
| `docs/release-v0.3.0.md` | The 0.3.0 release notes. |
| `README.md` | Project overview, architecture diagram, security boundaries, quick start. |
| `config.example.yaml` | Annotated configuration example. |
| Infra repo `docs/services/mcp/README.md` | Deployment notes: agent access keys, bridge key for Open WebUI, monitoring tools, verification and delivery. |
| Infra repo `ansible/roles/containers/tasks/mcp.yaml` | The deploy tasks. |
| Infra repo `ansible/roles/containers/templates/mcp/` | `config.yaml.j2`, `mcp.container.j2`, `build/Containerfile.j2`. |
| Infra repo `ansible/inventory/group_vars/repository/releases.yaml`, `services.yaml` | Release tags and service ports/domains. |
| Infra repo `ansible/roles/containers/tasks/openwebui.yaml` | The four Open WebUI MCP connections. |

Things this guide could not verify from the repository alone: whether port 8090 is reachable from outside the app VM, and the Open WebUI setting that forwards user headers. Everything else was read from the code and configuration.
