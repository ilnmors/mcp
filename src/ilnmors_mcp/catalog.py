"""Service credential catalog, strict input validation, and SSRF-safe connection testing."""

from __future__ import annotations

from dataclasses import dataclass
from typing import Any

import httpx

from .config import AppConfig
from .http_client import make_async_client

MAX_FIELD_LENGTH = 4096


@dataclass(frozen=True)
class FieldSpec:
    name: str
    label: str
    secret: bool = True
    required: bool = True
    placeholder: str = ""
    hint: str = ""

    def to_public_dict(self) -> dict[str, Any]:
        return {
            "name": self.name,
            "label": self.label,
            "secret": self.secret,
            "required": self.required,
            "placeholder": self.placeholder,
            "hint": self.hint,
        }


@dataclass(frozen=True)
class ServiceSpec:
    name: str
    label: str
    domain: str
    description: str
    admin_only: bool
    fields: tuple[FieldSpec, ...]

    def to_public_dict(self, *, configured: bool, updated_at: str | None) -> dict[str, Any]:
        return {
            "service": self.name,
            "label": self.label,
            "domain": self.domain,
            "description": self.description,
            "admin_only": self.admin_only,
            "fields": [f.to_public_dict() for f in self.fields],
            "configured": configured,
            "updated_at": updated_at,
        }


SERVICE_CATALOG: dict[str, ServiceSpec] = {
    "oxicloud": ServiceSpec(
        name="oxicloud",
        label="OxiCloud",
        domain="pim",
        description="Read and manage CalDAV events, CardDAV contacts, and WebDAV text files",
        admin_only=False,
        fields=(
            FieldSpec(
                name="username",
                label="Username",
                secret=False,
                required=True,
                placeholder="your-oxicloud-username",
                hint="OxiCloud account username for DAV Basic auth.",
            ),
            FieldSpec(
                name="app_password",
                label="DAV App Password",
                secret=True,
                required=True,
                placeholder="app-password",
                hint="Generate a dedicated App Password in OxiCloud settings.",
            ),
        ),
    ),
    "kaneo": ServiceSpec(
        name="kaneo",
        label="Kaneo",
        domain="pim",
        description="Read and manage workspaces, projects, and tasks",
        admin_only=False,
        fields=(
            FieldSpec(
                name="api_key",
                label="API Key",
                secret=True,
                required=True,
                placeholder="kaneo-api-key",
            ),
            FieldSpec(
                name="workspace_id",
                label="Default Workspace ID (optional)",
                secret=False,
                required=False,
                placeholder="leave empty to auto-discover",
            ),
        ),
    ),
    "outline": ServiceSpec(
        name="outline",
        label="Outline",
        domain="knowledge",
        description="Search, read, and manage wiki collections and Markdown documents",
        admin_only=False,
        fields=(
            FieldSpec(
                name="token",
                label="API Token",
                secret=True,
                required=True,
                placeholder="ol_api_...",
            ),
        ),
    ),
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
    "bookstack": ServiceSpec(
        name="bookstack",
        label="BookStack",
        domain="knowledge",
        description="Search, read, and manage books, chapters, and pages",
        admin_only=False,
        fields=(
            FieldSpec(
                name="token_id",
                label="Token ID",
                secret=True,
                required=True,
                placeholder="token-id",
            ),
            FieldSpec(
                name="token_secret",
                label="Token Secret",
                secret=True,
                required=True,
                placeholder="token-secret",
            ),
        ),
    ),
    "linkding": ServiceSpec(
        name="linkding",
        label="Linkding",
        domain="knowledge",
        description="Search and manage personal bookmarks",
        admin_only=False,
        fields=(
            FieldSpec(
                name="token",
                label="REST API Token",
                secret=True,
                required=True,
                placeholder="linkding-token",
            ),
        ),
    ),
    "immich": ServiceSpec(
        name="immich",
        label="Immich",
        domain="knowledge",
        description="Search photos, manage albums and asset metadata, and view library statistics",
        admin_only=False,
        fields=(
            FieldSpec(
                name="api_key",
                label="API Key",
                secret=True,
                required=True,
                placeholder="immich-api-key",
            ),
        ),
    ),
    "sure": ServiceSpec(
        name="sure",
        label="Sure Finance",
        domain="home",
        description="Read and manage financial accounts, transactions, and categories",
        admin_only=False,
        fields=(
            FieldSpec(
                name="token",
                label="API / MCP Token",
                secret=True,
                required=True,
                placeholder="sure-token",
            ),
        ),
    ),
    "tandoor": ServiceSpec(
        name="tandoor",
        label="Tandoor Recipes",
        domain="home",
        description="Read and manage recipes, meal plans, and shopping entries",
        admin_only=False,
        fields=(
            FieldSpec(
                name="token",
                label="API Token",
                secret=True,
                required=True,
                placeholder="tda_...",
            ),
        ),
    ),
    "mastodon": ServiceSpec(
        name="mastodon",
        label="Mastodon",
        domain="home",
        description="Search, publish and manage statuses, favourites, and bookmarks",
        admin_only=False,
        fields=(
            FieldSpec(
                name="token",
                label="Access Token (read and write scopes)",
                secret=True,
                required=True,
                placeholder="mastodon-access-token",
            ),
        ),
    ),
    "forgejo": ServiceSpec(
        name="forgejo",
        label="Forgejo",
        domain="ops",
        description="Read and manage repositories, issues, comments, and files (admin-only)",
        admin_only=True,
        fields=(
            FieldSpec(
                name="token",
                label="Access Token (required repository read/write scopes)",
                secret=True,
                required=True,
                placeholder="forgejo-token",
            ),
        ),
    ),
}

SERVICE_ORDER: tuple[str, ...] = tuple(SERVICE_CATALOG.keys())


def _has_control_chars(value: str) -> bool:
    return any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in value)


def validate_credential_payload(service: str, payload: Any) -> dict[str, str]:
    """Validate and normalize a credential payload for `service`.

    Rejects unknown fields, overly long inputs, and control/CRLF characters to prevent
    HTTP header injection when credentials are sent to upstream services.
    """
    spec = SERVICE_CATALOG.get(service)
    if spec is None:
        raise ValueError(f"Unknown service: {service!r}")
    if not isinstance(payload, dict):
        raise ValueError("Payload must be a JSON object.")

    allowed = {f.name: f for f in spec.fields}
    unknown = sorted(set(payload.keys()) - set(allowed.keys()))
    if unknown:
        raise ValueError(f"Unsupported field(s): {', '.join(unknown)}")

    cleaned: dict[str, str] = {}
    for field_spec in spec.fields:
        raw_val = payload.get(field_spec.name)
        if raw_val is None:
            val = ""
        elif isinstance(raw_val, str):
            val = raw_val.strip()
        else:
            raise ValueError(f"Field '{field_spec.name}' must be a string.")

        if len(val) > MAX_FIELD_LENGTH:
            raise ValueError(f"Field '{field_spec.name}' exceeds maximum length ({MAX_FIELD_LENGTH}).")
        if _has_control_chars(val):
            raise ValueError(f"Field '{field_spec.name}' contains forbidden control characters.")
        if field_spec.required and not val:
            raise ValueError(f"Field '{field_spec.name}' is required.")
        if val:
            cleaned[field_spec.name] = val

    return cleaned


def configured_user_services(cfg: AppConfig, *, is_admin: bool) -> list[ServiceSpec]:
    """Return services configured with a base_url in `cfg` and visible to this user role."""
    result: list[ServiceSpec] = []
    for name in SERVICE_ORDER:
        spec = SERVICE_CATALOG[name]
        if spec.admin_only and not is_admin:
            continue
        if cfg.service_cfg(name).get("base_url"):
            result.append(spec)
    return result


async def test_service_connection(
    cfg: AppConfig,
    service: str,
    creds: dict[str, str],
    *,
    transport: httpx.AsyncBaseTransport | None = None,
) -> dict[str, Any]:
    """Perform a safe, read-only connection check using ONLY server-configured base_url.

    Never echoes upstream response bodies, internal URLs, or credential values.
    """
    spec = SERVICE_CATALOG.get(service)
    if spec is None:
        return {"ok": False, "status": "unknown_service", "http_status": None}

    scfg = cfg.service_cfg(service)
    base_url = str(scfg.get("base_url") or "").rstrip("/")
    if not base_url:
        return {"ok": False, "status": "not_configured", "http_status": None}

    timeout = min(float(cfg.server.http_timeout_seconds), 10.0)
    try:
        if service == "oxicloud":
            webdav_root = str(scfg.get("webdav_path", "/webdav")).rstrip("/")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                auth=(creds["username"], creds["app_password"]),
                transport=transport,
                follow_redirects=False,
            ) as client:
                resp = await client.request(
                    "PROPFIND",
                    f"{webdav_root}/",
                    headers={"Depth": "0"},
                    timeout=timeout,
                )
        elif service == "kaneo":
            headers = {
                "Authorization": f"Bearer {creds['api_key']}",
                "x-api-key": creds["api_key"],
            }
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, follow_redirects=False, transport=transport
            ) as client:
                resp = await client.get("/api/workspace", timeout=timeout)
        elif service == "outline":
            headers = {
                "Authorization": f"Bearer {creds['token']}",
                "Content-Type": "application/json",
            }
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, follow_redirects=False, transport=transport
            ) as client:
                resp = await client.post("/api/auth.info", json={}, timeout=timeout)
        elif service == "readur":
            headers = {"Authorization": f"Bearer {creds['api_key']}"}
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, follow_redirects=False, transport=transport
            ) as client:
                resp = await client.get("/api/auth/me", timeout=timeout)
        elif service == "bookstack":
            headers = {"Authorization": f"Token {creds['token_id']}:{creds['token_secret']}"}
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, follow_redirects=False, transport=transport
            ) as client:
                resp = await client.get("/api/books", params={"count": 1}, timeout=timeout)
        elif service == "linkding":
            headers = {"Authorization": f"Token {creds['token']}"}
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, follow_redirects=False, transport=transport
            ) as client:
                resp = await client.get("/api/bookmarks/", params={"limit": 1}, timeout=timeout)
        elif service == "immich":
            headers = {"x-api-key": creds["api_key"], "Accept": "application/json"}
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, follow_redirects=False, transport=transport
            ) as client:
                resp = await client.get("/api/users/me", timeout=timeout)
        elif service == "sure":
            mode = str(scfg.get("mode", "mcp")).strip().lower()
            if mode == "rest":
                headers = {
                    "X-Api-Key": creds["token"],
                    "Accept": "application/json",
                }
                async with make_async_client(
                    cfg.server, base_url=base_url, headers=headers, follow_redirects=False, transport=transport
                ) as client:
                    resp = await client.get("/api/v1/accounts", params={"page": 1, "per_page": 1}, timeout=timeout)
            else:
                headers = {
                    "Authorization": f"Bearer {creds['token']}",
                    "Content-Type": "application/json",
                    "Accept": "application/json, text/event-stream",
                }
                payload = {
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "tools/call",
                    "params": {"name": "get_accounts", "arguments": {"page": 1, "page_size": 1}},
                }
                async with make_async_client(
                    cfg.server, base_url=base_url, headers=headers, follow_redirects=False, transport=transport
                ) as client:
                    resp = await client.post("/mcp", json=payload, timeout=timeout)
                if 200 <= resp.status_code < 300:
                    from .services.sure import _sure_mcp_result

                    try:
                        _sure_mcp_result(resp.json())
                    except (ValueError, TypeError):
                        return {"ok": False, "status": "error", "http_status": resp.status_code}
        elif service == "tandoor":
            headers = {"Authorization": f"Bearer {creds['token']}", "Accept": "application/json"}
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, follow_redirects=False, transport=transport
            ) as client:
                resp = await client.get("/api/recipe/", params={"page_size": 1}, timeout=timeout)
        elif service == "mastodon":
            headers = {"Authorization": f"Bearer {creds['token']}"}
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, follow_redirects=False, transport=transport
            ) as client:
                resp = await client.get("/api/v1/accounts/verify_credentials", timeout=timeout)
        elif service == "forgejo":
            headers = {"Authorization": f"token {creds['token']}", "Accept": "application/json"}
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, follow_redirects=False, transport=transport
            ) as client:
                resp = await client.get("/api/v1/user", timeout=timeout)
        else:
            return {"ok": False, "status": "unknown_service", "http_status": None}
    except httpx.TimeoutException:
        return {"ok": False, "status": "timeout", "http_status": None}
    except httpx.HTTPError:
        return {"ok": False, "status": "unreachable", "http_status": None}

    code = resp.status_code
    if 200 <= code < 300:
        return {"ok": True, "status": "ok", "http_status": code}
    if code == 401:
        return {"ok": False, "status": "unauthorized", "http_status": code}
    if code == 403:
        return {"ok": False, "status": "forbidden", "http_status": code}
    return {"ok": False, "status": "error", "http_status": code}
