"""Configuration loading and secret resolution for ilnmors-mcp."""

from __future__ import annotations

import os
import re
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

import yaml

_ENV_RE = re.compile(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}")


def resolve_secret_value(raw: str | None) -> str | None:
    if raw is None:
        return None
    text = str(raw).strip()
    if not text:
        return None

    def _sub(match: re.Match[str]) -> str:
        return os.environ.get(match.group(1), "")

    expanded = _ENV_RE.sub(_sub, text).strip()
    return expanded or None


def resolve_secret(mapping: dict[str, Any] | None, key: str) -> str | None:
    """Resolve `<key>_file` first, then `<key>` (supporting `${ENV_VAR}`)."""
    if not mapping:
        return None
    file_key = f"{key}_file"
    path_str = resolve_secret_value(mapping.get(file_key))
    if path_str:
        p = Path(path_str)
        if p.is_file():
            val = p.read_text(encoding="utf-8").strip()
            if val:
                return val
    return resolve_secret_value(mapping.get(key))


@dataclass(frozen=True)
class ServerConfig:
    host: str = "127.0.0.1"
    port: int = 8090
    auth_token: str | None = None
    ca_bundle: str | None = None
    default_max_chars: int = 6000
    http_timeout_seconds: float = 15.0
    require_user_header: bool = True
    default_user: str | None = None
    default_role: str = "user"


@dataclass(frozen=True)
class AppConfig:
    server: ServerConfig = field(default_factory=ServerConfig)
    users: dict[str, dict[str, dict[str, Any]]] = field(default_factory=dict)
    services: dict[str, dict[str, Any]] = field(default_factory=dict)

    def service_cfg(self, name: str) -> dict[str, Any]:
        val = self.services.get(name)
        return val if isinstance(val, dict) else {}

    def user_service_cfg(self, email: str | None, service: str) -> dict[str, Any] | None:
        """Return per-user credentials for `email` and `service`, NEVER falling back to another user."""
        if not email:
            return None
        user_entry = self.users.get(email.strip().lower())
        if not isinstance(user_entry, dict):
            return None
        svc_entry = user_entry.get(service)
        return svc_entry if isinstance(svc_entry, dict) else None

    def has_any_user_for(self, service: str, *required_secrets: str) -> bool:
        for entry in self.users.values():
            if not isinstance(entry, dict):
                continue
            svc = entry.get(service)
            if isinstance(svc, dict) and all(resolve_secret(svc, req) for req in required_secrets):
                return True
        return False


def load_config(path: str | Path | None = None) -> AppConfig:
    cfg_path = Path(path or os.environ.get("ILNMORS_MCP_CONFIG", "config.yaml"))
    if not cfg_path.is_file():
        default_user = resolve_secret_value(os.environ.get("ILNMORS_MCP_DEFAULT_USER"))
        return AppConfig(
            server=ServerConfig(
                host=os.environ.get("ILNMORS_MCP_HOST", "127.0.0.1"),
                port=int(os.environ.get("ILNMORS_MCP_PORT", "8090")),
                auth_token=resolve_secret_value(os.environ.get("ILNMORS_MCP_AUTH_TOKEN")),
                ca_bundle=resolve_secret_value(os.environ.get("SSL_CERT_FILE")),
                require_user_header=os.environ.get("ILNMORS_MCP_REQUIRE_USER_HEADER", "true").lower()
                not in ("0", "false", "no"),
                default_user=default_user.lower() if default_user else None,
                default_role=os.environ.get("ILNMORS_MCP_DEFAULT_ROLE", "user").strip().lower() or "user",
            )
        )

    raw = yaml.safe_load(cfg_path.read_text(encoding="utf-8")) or {}
    srv = raw.get("server") or {}
    ca_bundle = resolve_secret_value(srv.get("ca_bundle")) or resolve_secret_value(
        os.environ.get("SSL_CERT_FILE")
    )
    raw_default_user = resolve_secret_value(srv.get("default_user")) or resolve_secret_value(
        os.environ.get("ILNMORS_MCP_DEFAULT_USER")
    )
    raw_default_role = resolve_secret_value(srv.get("default_role")) or resolve_secret_value(
        os.environ.get("ILNMORS_MCP_DEFAULT_ROLE")
    )
    server = ServerConfig(
        host=str(srv.get("host", os.environ.get("ILNMORS_MCP_HOST", "127.0.0.1"))),
        port=int(srv.get("port", os.environ.get("ILNMORS_MCP_PORT", "8090"))),
        auth_token=resolve_secret(srv, "auth_token")
        or resolve_secret_value(os.environ.get("ILNMORS_MCP_AUTH_TOKEN")),
        ca_bundle=ca_bundle,
        default_max_chars=int(srv.get("default_max_chars", 6000)),
        http_timeout_seconds=float(srv.get("http_timeout_seconds", 15.0)),
        require_user_header=bool(srv.get("require_user_header", True)),
        default_user=raw_default_user.lower() if raw_default_user else None,
        default_role=(raw_default_role or "user").lower(),
    )

    users_raw = raw.get("users") or {}
    users: dict[str, dict[str, dict[str, Any]]] = {}
    for email, ucfg in users_raw.items():
        if isinstance(email, str) and isinstance(ucfg, dict):
            users[email.strip().lower()] = ucfg

    services_raw = raw.get("services") or {}
    services = {
        k: v for k, v in services_raw.items() if isinstance(k, str) and isinstance(v, dict)
    }

    return AppConfig(server=server, users=users, services=services)
