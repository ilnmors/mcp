"""Configuration loading and secret resolution for ilnmors-mcp."""

from __future__ import annotations

import os
import re
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Any

import yaml

if TYPE_CHECKING:
    from .store import CredentialStore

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
    ui_host: str | None = None
    ui_port: int | None = None
    public_url: str | None = None
    auth_token: str | None = None
    secret_key: str | None = None
    ca_bundle: str | None = None
    default_max_chars: int = 6000
    http_timeout_seconds: float = 15.0
    require_user_header: bool = True
    default_user: str | None = None
    default_role: str = "user"

    @property
    def effective_ui_host(self) -> str:
        return self.ui_host or self.host


@dataclass(frozen=True)
class DatabaseConfig:
    dsn: str | None = None
    host: str | None = None
    port: int = 5432
    name: str | None = None
    user: str | None = None
    password: str | None = None
    sslmode: str = "verify-full"
    sslrootcert: str | None = None

    def is_configured(self) -> bool:
        if self.dsn:
            return True
        return bool(self.host and self.name and self.user)


@dataclass(frozen=True)
class OidcConfig:
    issuer: str | None = None
    client_id: str | None = None
    client_secret: str | None = None
    scopes: tuple[str, ...] = ("openid", "email", "profile", "groups")
    groups_claim: str = "groups"
    allowed_groups: tuple[str, ...] = ()
    admin_groups: tuple[str, ...] = ("admins",)
    auth_method: str = "client_secret_basic"
    session_ttl_seconds: int = 28800

    def is_configured(self) -> bool:
        return bool(self.issuer and self.client_id and self.client_secret)


@dataclass(frozen=True)
class AppConfig:
    server: ServerConfig = field(default_factory=ServerConfig)
    database: DatabaseConfig = field(default_factory=DatabaseConfig)
    oidc: OidcConfig = field(default_factory=OidcConfig)
    users: dict[str, dict[str, dict[str, Any]]] = field(default_factory=dict)
    services: dict[str, dict[str, Any]] = field(default_factory=dict)
    credential_store: CredentialStore | None = None

    def with_store(self, store: CredentialStore | None) -> AppConfig:
        return AppConfig(
            server=self.server,
            database=self.database,
            oidc=self.oidc,
            users=self.users,
            services=self.services,
            credential_store=store,
        )

    def has_dynamic_store(self) -> bool:
        return bool(
            (self.credential_store is not None and self.credential_store.is_dynamic)
            or self.database.is_configured()
        )

    def service_cfg(self, name: str) -> dict[str, Any]:
        val = self.services.get(name)
        return val if isinstance(val, dict) else {}

    def user_service_cfg(self, email: str | None, service: str) -> dict[str, Any] | None:
        """Return static per-user credentials for `email` and `service`, NEVER falling back to another user."""
        if not email:
            return None
        user_entry = self.users.get(email.strip().lower())
        if not isinstance(user_entry, dict):
            return None
        svc_entry = user_entry.get(service)
        return svc_entry if isinstance(svc_entry, dict) else None

    async def aget_user_service_cfg(
        self, email: str | None, service: str
    ) -> dict[str, Any] | None:
        """Resolve per-user credentials from dynamic DB store first, then static users map (same user ONLY)."""
        if not email:
            return None
        if self.credential_store is not None:
            creds = await self.credential_store.get(email, service)
            if creds is not None:
                return creds
        return self.user_service_cfg(email, service)

    def has_any_user_for(self, service: str, *required_secrets: str) -> bool:
        if self.has_dynamic_store():
            return True
        for entry in self.users.values():
            if not isinstance(entry, dict):
                continue
            svc = entry.get(service)
            if isinstance(svc, dict) and all(resolve_secret(svc, req) for req in required_secrets):
                return True
        return False


def _parse_optional_port(raw: Any, env_var: str) -> int | None:
    val = raw if raw is not None else os.environ.get(env_var)
    if val is None:
        return None
    text = str(val).strip()
    if not text:
        return None
    port = int(text)
    if not (1 <= port <= 65535):
        raise ValueError(f"Port must be between 1 and 65535, got {port}")
    return port


def _parse_str_tuple(raw: Any, default: tuple[str, ...]) -> tuple[str, ...]:
    if raw is None:
        return default
    if isinstance(raw, str):
        items = [x.strip() for x in re.split(r"[,\s]+", raw) if x.strip()]
        return tuple(items) if items else default
    if isinstance(raw, (list, tuple)):
        items = [str(x).strip() for x in raw if str(x).strip()]
        return tuple(items) if items else default
    return default


def load_config(path: str | Path | None = None) -> AppConfig:
    cfg_path = Path(path or os.environ.get("ILNMORS_MCP_CONFIG", "config.yaml"))
    if not cfg_path.is_file():
        default_user = resolve_secret_value(os.environ.get("ILNMORS_MCP_DEFAULT_USER"))
        return AppConfig(
            server=ServerConfig(
                host=os.environ.get("ILNMORS_MCP_HOST", "127.0.0.1"),
                port=int(os.environ.get("ILNMORS_MCP_PORT", "8090")),
                ui_host=resolve_secret_value(os.environ.get("ILNMORS_MCP_UI_HOST")),
                ui_port=_parse_optional_port(None, "ILNMORS_MCP_UI_PORT"),
                public_url=resolve_secret_value(os.environ.get("ILNMORS_MCP_PUBLIC_URL")),
                auth_token=resolve_secret_value(os.environ.get("ILNMORS_MCP_AUTH_TOKEN")),
                secret_key=resolve_secret_value(os.environ.get("ILNMORS_MCP_SECRET_KEY")),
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
    public_url = resolve_secret_value(srv.get("public_url")) or resolve_secret_value(
        os.environ.get("ILNMORS_MCP_PUBLIC_URL")
    )
    if public_url:
        public_url = public_url.rstrip("/")

    server = ServerConfig(
        host=str(srv.get("host", os.environ.get("ILNMORS_MCP_HOST", "127.0.0.1"))),
        port=int(srv.get("port", os.environ.get("ILNMORS_MCP_PORT", "8090"))),
        ui_host=resolve_secret_value(srv.get("ui_host"))
        or resolve_secret_value(os.environ.get("ILNMORS_MCP_UI_HOST")),
        ui_port=_parse_optional_port(srv.get("ui_port"), "ILNMORS_MCP_UI_PORT"),
        public_url=public_url,
        auth_token=resolve_secret(srv, "auth_token")
        or resolve_secret_value(os.environ.get("ILNMORS_MCP_AUTH_TOKEN")),
        secret_key=resolve_secret(srv, "secret_key")
        or resolve_secret_value(os.environ.get("ILNMORS_MCP_SECRET_KEY")),
        ca_bundle=ca_bundle,
        default_max_chars=int(srv.get("default_max_chars", 6000)),
        http_timeout_seconds=float(srv.get("http_timeout_seconds", 15.0)),
        require_user_header=bool(srv.get("require_user_header", True)),
        default_user=raw_default_user.lower() if raw_default_user else None,
        default_role=(raw_default_role or "user").lower(),
    )

    db_raw = raw.get("database") or {}
    database = DatabaseConfig(
        dsn=resolve_secret(db_raw, "dsn") or resolve_secret_value(os.environ.get("ILNMORS_MCP_DB_DSN")),
        host=resolve_secret_value(db_raw.get("host")),
        port=int(db_raw.get("port", 5432)),
        name=resolve_secret_value(db_raw.get("name")),
        user=resolve_secret_value(db_raw.get("user")),
        password=resolve_secret(db_raw, "password")
        or resolve_secret_value(os.environ.get("ILNMORS_MCP_POSTGRES_PASSWORD")),
        sslmode=str(db_raw.get("sslmode", "verify-full")).strip() or "verify-full",
        sslrootcert=resolve_secret_value(db_raw.get("sslrootcert")) or ca_bundle,
    )

    oidc_raw = raw.get("oidc") or {}
    issuer = resolve_secret_value(oidc_raw.get("issuer"))
    if issuer:
        issuer = issuer.rstrip("/")
    auth_method = str(oidc_raw.get("auth_method", "client_secret_basic")).strip().lower()
    if auth_method not in ("client_secret_basic", "client_secret_post"):
        raise ValueError(f"Unsupported oidc.auth_method: {auth_method!r}")
    groups_claim = (
        resolve_secret_value(os.environ.get("ILNMORS_MCP_OIDC_GROUPS_CLAIM"))
        or resolve_secret_value(oidc_raw.get("groups_claim"))
        or "groups"
    )
    allowed_groups_raw = (
        os.environ.get("ILNMORS_MCP_OIDC_ALLOWED_GROUPS")
        if os.environ.get("ILNMORS_MCP_OIDC_ALLOWED_GROUPS") is not None
        else oidc_raw.get("allowed_groups")
    )
    admin_groups_raw = (
        os.environ.get("ILNMORS_MCP_OIDC_ADMIN_GROUPS")
        if os.environ.get("ILNMORS_MCP_OIDC_ADMIN_GROUPS") is not None
        else oidc_raw.get("admin_groups")
    )
    oidc = OidcConfig(
        issuer=issuer,
        client_id=resolve_secret_value(oidc_raw.get("client_id")),
        client_secret=resolve_secret(oidc_raw, "client_secret")
        or resolve_secret_value(os.environ.get("ILNMORS_MCP_OIDC_CLIENT_SECRET")),
        scopes=_parse_str_tuple(
            oidc_raw.get("scopes"), ("openid", "email", "profile", "groups")
        ),
        groups_claim=groups_claim,
        allowed_groups=tuple(
            g.lower() for g in _parse_str_tuple(allowed_groups_raw, ())
        ),
        admin_groups=tuple(
            g.lower() for g in _parse_str_tuple(admin_groups_raw, ("admins",))
        ),
        auth_method=auth_method,
        session_ttl_seconds=max(300, int(oidc_raw.get("session_ttl_seconds", 28800))),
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

    return AppConfig(
        server=server,
        database=database,
        oidc=oidc,
        users=users,
        services=services,
    )
