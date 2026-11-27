"""ASGI server mounting 4 domain Streamable HTTP MCP apps + /healthz."""

from __future__ import annotations

import argparse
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
from .config import AppConfig, load_config
from .context import RequestUser, reset_current_user, set_current_user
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

        # Optional shared bearer token between Open WebUI and ilnmors-mcp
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
    # Container listens inside the VM trust boundary (e.g. host.containers.internal:8090),
    # not directly to untrusted browsers; disable localhost-only Host header restriction.
    return FastMCP(
        name,
        stateless_http=True,
        json_response=True,
        streamable_http_path="/",
        transport_security=TransportSecuritySettings(enable_dns_rebinding_protection=False),
    )


def build_app(
    cfg: AppConfig | None = None,
    transport: httpx.AsyncBaseTransport | None = None,
) -> Starlette:
    cfg = cfg or load_config()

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
        async with contextlib.AsyncExitStack() as stack:
            for srv in (pim_mcp, knowledge_mcp, home_mcp, ops_mcp):
                await stack.enter_async_context(srv.session_manager.run())
            yield

    async def healthz(_request: Request) -> JSONResponse:
        return JSONResponse(
            {
                "status": "ok",
                "version": __version__,
                "auth_mode": "openwebui-headers" if cfg.server.require_user_header else "local-single-user",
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
                and all(
                    (entry.get(k) or entry.get(f"{k}_file")) for k in req_keys
                )
            ):
                # Re-verify resolved secret non-emptiness without exposing values
                from .config import resolve_secret

                if all(resolve_secret(entry, k) for k in req_keys):
                    svcs.append(svc_name)
        users_summary[email] = svcs

    warnings: list[str] = []
    if not cfg.server.auth_token:
        warnings.append("server.auth_token is unset; /mcp/* endpoints have no bearer auth")
    if not cfg.server.require_user_header and not cfg.server.default_user:
        warnings.append(
            "require_user_header is false but default_user is unset; personal services will fail without headers"
        )
    if not any(enabled.values()):
        warnings.append("no services are enabled; check services.*.base_url and users.<email> credentials")

    return {
        "version": __version__,
        "bind": f"{cfg.server.host}:{cfg.server.port}",
        "auth_mode": "openwebui-headers" if cfg.server.require_user_header else "local-single-user",
        "bearer_auth_enabled": bool(cfg.server.auth_token),
        "endpoints": enabled,
        "users": users_summary,
        "warnings": warnings,
    }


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

    import uvicorn

    cfg = load_config(args.config)
    uvicorn.run(
        build_app(cfg),
        host=cfg.server.host,
        port=cfg.server.port,
        log_level="info",
    )


if __name__ == "__main__":
    main()
