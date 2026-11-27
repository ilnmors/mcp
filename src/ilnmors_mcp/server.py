"""ASGI server mounting internal MCP endpoints (:8090) and optional public OIDC Web UI (:8091)."""

from __future__ import annotations

import argparse
import asyncio
import contextlib
import hmac
import json
import sys
from pathlib import Path
from typing import Any

import httpx
from mcp.server.fastmcp import FastMCP
from mcp.server.transport_security import TransportSecuritySettings
from starlette.applications import Starlette
from starlette.middleware.base import BaseHTTPMiddleware
from starlette.requests import Request
from starlette.responses import JSONResponse, Response
from starlette.routing import Mount, Route

from . import __version__
from .config import AppConfig, load_config, resolve_secret
from .context import RequestUser, reset_current_user, set_current_user
from .crypto import MIN_SECRET_KEY_BYTES, KeyRing
from .oidc import OidcClient
from .services import (
    bookstack,
    forgejo,
    immich,
    kaneo,
    linkding,
    loki,
    mastodon,
    outline,
    oxicloud,
    prometheus,
    sure,
    tandoor,
)
from .store import CredentialStore, PostgresCredentialStore
from .ui import build_ui_app

_DOMAIN_ROOTS = frozenset({"/mcp/pim", "/mcp/knowledge", "/mcp/home", "/mcp/ops"})


class TrailingSlashNormalizeMiddleware:
    """Allow POST /mcp/<domain> without trailing slash (avoids 307 redirects on MCP clients)."""

    def __init__(self, app):
        self.app = app

    async def __call__(self, scope, receive, send):
        if scope.get("type") == "http" and scope.get("path") in _DOMAIN_ROOTS:
            scope = dict(scope, path=scope["path"] + "/")
        await self.app(scope, receive, send)


class AuthAndUserContextMiddleware(BaseHTTPMiddleware):
    """Verify optional shared bearer token, reject non-admins on /mcp/ops, and populate RequestUser."""

    def __init__(self, app, cfg: AppConfig):
        super().__init__(app)
        self.cfg = cfg

    async def dispatch(self, request: Request, call_next) -> Response:
        path = request.url.path
        if path == "/healthz":
            return await call_next(request)

        expected = self.cfg.server.auth_token
        if expected:
            auth_hdr = request.headers.get("authorization", "")
            supplied = auth_hdr[7:].strip() if auth_hdr.lower().startswith("bearer ") else ""
            if not hmac.compare_digest(supplied, expected):
                return JSONResponse({"error": "unauthorized"}, status_code=401)

        hdr_email = (request.headers.get("x-openwebui-user-email") or "").strip().lower() or None
        hdr_role = (request.headers.get("x-openwebui-user-role") or "").strip().lower() or None

        if hdr_email is None and not self.cfg.server.require_user_header and self.cfg.server.default_user:
            email = self.cfg.server.default_user
            role = hdr_role or self.cfg.server.default_role
        else:
            email = hdr_email
            role = hdr_role or "user"

        user = RequestUser(
            email=email,
            name=(request.headers.get("x-openwebui-user-name") or "").strip() or None,
            role=role,
            user_id=(request.headers.get("x-openwebui-user-id") or "").strip() or None,
        )

        # Hard server-side boundary: /mcp/ops is strictly admin-only
        if path.startswith("/mcp/ops") and not user.is_admin:
            return JSONResponse(
                {"error": "forbidden: admin role required for /mcp/ops"}, status_code=403
            )

        tok = set_current_user(user)
        try:
            return await call_next(request)
        finally:
            reset_current_user(tok)


def _new_domain_mcp(name: str) -> FastMCP:
    # Internal listener stays inside the VM trust boundary (e.g. host.containers.internal:8090),
    # never exposed directly to browsers; disable localhost-only Host header restriction.
    return FastMCP(
        name,
        stateless_http=True,
        json_response=True,
        streamable_http_path="/",
        transport_security=TransportSecuritySettings(enable_dns_rebinding_protection=False),
    )


def build_mcp_app(
    cfg: AppConfig | None = None,
    *,
    store: CredentialStore | None = None,
    transport: httpx.AsyncBaseTransport | None = None,
    manage_store_lifecycle: bool = False,
) -> Starlette:
    """Build the internal MCP ASGI app (/mcp/* + internal /healthz)."""
    cfg = cfg or load_config()
    if store is not None:
        cfg = cfg.with_store(store)

    pim_mcp = _new_domain_mcp("ilnmors-pim")
    knowledge_mcp = _new_domain_mcp("ilnmors-knowledge")
    home_mcp = _new_domain_mcp("ilnmors-home")
    ops_mcp = _new_domain_mcp("ilnmors-ops")

    enabled: dict[str, list[str]] = {"pim": [], "knowledge": [], "home": [], "ops": []}

    # /mcp/pim
    if oxicloud.register(pim_mcp, cfg, transport=transport):
        enabled["pim"].append("oxicloud")
    if kaneo.register(pim_mcp, cfg, transport=transport):
        enabled["pim"].append("kaneo")

    # /mcp/knowledge
    if outline.register(knowledge_mcp, cfg, transport=transport):
        enabled["knowledge"].append("outline")
    if bookstack.register(knowledge_mcp, cfg, transport=transport):
        enabled["knowledge"].append("bookstack")
    if linkding.register(knowledge_mcp, cfg, transport=transport):
        enabled["knowledge"].append("linkding")
    if immich.register(knowledge_mcp, cfg, transport=transport):
        enabled["knowledge"].append("immich")

    # /mcp/home
    if sure.register(home_mcp, cfg, transport=transport):
        enabled["home"].append("sure")
    if tandoor.register(home_mcp, cfg, transport=transport):
        enabled["home"].append("tandoor")
    if mastodon.register(home_mcp, cfg, transport=transport):
        enabled["home"].append("mastodon")

    # /mcp/ops (admin-only)
    if forgejo.register(ops_mcp, cfg, transport=transport):
        enabled["ops"].append("forgejo")
    if prometheus.register(ops_mcp, cfg, transport=transport):
        enabled["ops"].append("prometheus")
    if loki.register(ops_mcp, cfg, transport=transport):
        enabled["ops"].append("loki")

    pim_app = pim_mcp.streamable_http_app()
    knowledge_app = knowledge_mcp.streamable_http_app()
    home_app = home_mcp.streamable_http_app()
    ops_app = ops_mcp.streamable_http_app()

    @contextlib.asynccontextmanager
    async def lifespan(_app: Starlette):
        if manage_store_lifecycle and cfg.credential_store is not None:
            await cfg.credential_store.initialize()
        try:
            async with contextlib.AsyncExitStack() as stack:
                for srv in (pim_mcp, knowledge_mcp, home_mcp, ops_mcp):
                    await stack.enter_async_context(srv.session_manager.run())
                yield
        finally:
            if manage_store_lifecycle and cfg.credential_store is not None:
                await cfg.credential_store.close()

    async def healthz(_request: Request) -> JSONResponse:
        return JSONResponse(
            {
                "status": "ok",
                "version": __version__,
                "auth_mode": "openwebui-headers" if cfg.server.require_user_header else "local-single-user",
                "storage_mode": "postgresql" if cfg.has_dynamic_store() else "static",
                "endpoints": {
                    "/mcp/pim": enabled["pim"],
                    "/mcp/knowledge": enabled["knowledge"],
                    "/mcp/home": enabled["home"],
                    "/mcp/ops": enabled["ops"],
                },
            }
        )

    app = Starlette(
        routes=[
            Route("/healthz", healthz, methods=["GET"]),
            Mount("/mcp/pim", app=pim_app),
            Mount("/mcp/knowledge", app=knowledge_app),
            Mount("/mcp/home", app=home_app),
            Mount("/mcp/ops", app=ops_app),
        ],
        lifespan=lifespan,
    )
    app.add_middleware(AuthAndUserContextMiddleware, cfg=cfg)
    app.add_middleware(TrailingSlashNormalizeMiddleware)
    return app


# Backward-compatible alias for v0.1.0 callers & tests.
build_app = build_mcp_app


def summarize_config(cfg: AppConfig) -> dict[str, Any]:
    """Return a secret-free summary of enabled services, per-user coverage, and warnings."""
    per_user_checks: dict[str, tuple[str, ...]] = {
        "oxicloud": ("app_password",),
        "kaneo": ("api_key",),
        "outline": ("token",),
        "bookstack": ("token_id", "token_secret"),
        "linkding": ("token",),
        "immich": ("api_key",),
        "sure": ("token",),
        "tandoor": ("token",),
        "mastodon": ("token",),
        "forgejo": ("token",),
    }
    enabled = {
        "/mcp/pim": [
            name
            for name, mod in (("oxicloud", oxicloud), ("kaneo", kaneo))
            if mod.is_enabled(cfg)
        ],
        "/mcp/knowledge": [
            name
            for name, mod in (
                ("outline", outline),
                ("bookstack", bookstack),
                ("linkding", linkding),
                ("immich", immich),
            )
            if mod.is_enabled(cfg)
        ],
        "/mcp/home": [
            name
            for name, mod in (("sure", sure), ("tandoor", tandoor), ("mastodon", mastodon))
            if mod.is_enabled(cfg)
        ],
        "/mcp/ops": [
            name
            for name, mod in (
                ("forgejo", forgejo),
                ("prometheus", prometheus),
                ("loki", loki),
            )
            if mod.is_enabled(cfg)
        ],
    }

    users_summary: dict[str, list[str]] = {}
    for email, ucfg in sorted(cfg.users.items()):
        svcs: list[str] = []
        for svc_name, req_keys in per_user_checks.items():
            entry = ucfg.get(svc_name) if isinstance(ucfg, dict) else None
            if (
                isinstance(entry, dict)
                and cfg.service_cfg(svc_name).get("base_url")
                and all(resolve_secret(entry, k) for k in req_keys)
            ):
                svcs.append(svc_name)
        users_summary[email] = svcs

    secret_key_valid = bool(
        cfg.server.secret_key
        and len(cfg.server.secret_key.encode("utf-8")) >= MIN_SECRET_KEY_BYTES
    )
    ui_enabled = bool(cfg.server.ui_port is not None)

    warnings: list[str] = []
    if not cfg.server.auth_token:
        warnings.append("server.auth_token is unset; /mcp/* endpoints have no bearer auth")
    if not cfg.server.require_user_header and not cfg.server.default_user:
        warnings.append(
            "require_user_header is false but default_user is unset; personal services will fail without headers"
        )
    if cfg.database.is_configured() and not secret_key_valid:
        warnings.append(
            f"database is configured but server.secret_key is missing or shorter than {MIN_SECRET_KEY_BYTES} bytes"
        )
    if ui_enabled:
        if cfg.server.ui_port == cfg.server.port:
            warnings.append("server.ui_port must differ from server.port for physical isolation")
        if not cfg.database.is_configured():
            warnings.append("server.ui_port is set but database is not configured")
        if not cfg.oidc.is_configured():
            warnings.append("server.ui_port is set but oidc (issuer/client_id/client_secret) is incomplete")
        if not secret_key_valid:
            warnings.append(
                f"server.ui_port is set but server.secret_key is missing or shorter than {MIN_SECRET_KEY_BYTES} bytes"
            )
        if not cfg.server.public_url:
            warnings.append("server.ui_port is set but server.public_url is unset")
        elif not cfg.server.public_url.lower().startswith("https://"):
            warnings.append("server.public_url is not https://; __Host- Secure cookies will be disabled")
    if not any(enabled.values()):
        warnings.append("no services are enabled; check services.*.base_url and users.<email> credentials")

    return {
        "version": __version__,
        "bind": f"{cfg.server.host}:{cfg.server.port}",
        "ui_bind": f"{cfg.server.effective_ui_host}:{cfg.server.ui_port}" if ui_enabled else None,
        "auth_mode": "openwebui-headers" if cfg.server.require_user_header else "local-single-user",
        "storage_mode": "postgresql" if cfg.database.is_configured() else "static",
        "bearer_auth_enabled": bool(cfg.server.auth_token),
        "oidc_enabled": cfg.oidc.is_configured(),
        "secret_key_valid": secret_key_valid,
        "endpoints": enabled,
        "users": users_summary,
        "warnings": warnings,
    }


async def _serve_dual(
    cfg: AppConfig,
    *,
    mcp_app: Starlette,
    ui_app: Starlette | None,
    store: CredentialStore | None,
) -> None:
    import signal
    import uvicorn

    if store is not None:
        await store.initialize()

    mcp_server = uvicorn.Server(
        uvicorn.Config(
            mcp_app,
            host=cfg.server.host,
            port=cfg.server.port,
            log_level="info",
            server_header=False,
        )
    )
    servers = [mcp_server]
    if ui_app is not None and cfg.server.ui_port is not None:
        ui_server = uvicorn.Server(
            uvicorn.Config(
                ui_app,
                host=cfg.server.effective_ui_host,
                port=cfg.server.ui_port,
                log_level="info",
                server_header=False,
            )
        )
        servers.append(ui_server)

    # Coordinate graceful shutdown across both uvicorn listeners on SIGINT/SIGTERM.
    for srv in servers:
        srv.install_signal_handlers = lambda: None  # type: ignore[method-assign]

    loop = asyncio.get_running_loop()

    def _request_shutdown() -> None:
        for srv in servers:
            srv.should_exit = True

    for sig in (signal.SIGINT, signal.SIGTERM):
        try:
            loop.add_signal_handler(sig, _request_shutdown)
        except NotImplementedError:
            pass

    try:
        await asyncio.gather(*(srv.serve() for srv in servers))
    finally:
        if store is not None:
            await store.close()


def main(argv: list[str] | None = None) -> None:
    parser = argparse.ArgumentParser(prog="ilnmors-mcp", description="Unified homelab MCP gateway")
    parser.add_argument("--config", default=None, help="Path to config.yaml (overrides ILNMORS_MCP_CONFIG)")
    parser.add_argument(
        "--check-config",
        action="store_true",
        help="Validate configuration and print secret-free summary, then exit",
    )
    args = parser.parse_args(argv)

    if args.check_config:
        if args.config and not Path(args.config).is_file():
            print(f"Error: config file not found: {args.config}", file=sys.stderr)
            raise SystemExit(1)
        try:
            cfg = load_config(args.config)
        except Exception as exc:
            print(f"Error loading config: {exc}", file=sys.stderr)
            raise SystemExit(1)
        print(json.dumps(summarize_config(cfg), ensure_ascii=False, indent=2))
        return

    cfg = load_config(args.config)
    keyring: KeyRing | None = None
    store: CredentialStore | None = None
    ui_app: Starlette | None = None

    if cfg.database.is_configured():
        if not cfg.server.secret_key:
            print("Error: server.secret_key is required when database is configured.", file=sys.stderr)
            raise SystemExit(1)
        keyring = KeyRing(cfg.server.secret_key)
        store = PostgresCredentialStore(cfg.database, keyring)

    if cfg.server.ui_port is not None:
        if cfg.server.ui_port == cfg.server.port:
            print("Error: server.ui_port must differ from server.port.", file=sys.stderr)
            raise SystemExit(1)
        if store is None or keyring is None:
            print("Error: database and server.secret_key are required when server.ui_port is enabled.", file=sys.stderr)
            raise SystemExit(1)
        if not cfg.oidc.is_configured():
            print("Error: oidc configuration is required when server.ui_port is enabled.", file=sys.stderr)
            raise SystemExit(1)
        oidc_client = OidcClient(cfg.oidc, cfg.server, keyring)
        ui_app = build_ui_app(cfg, store=store, keyring=keyring, oidc_client=oidc_client)

    mcp_app = build_mcp_app(cfg, store=store, manage_store_lifecycle=False)
    asyncio.run(_serve_dual(cfg, mcp_app=mcp_app, ui_app=ui_app, store=store))


if __name__ == "__main__":
    main()
