"""ASGI server mounting internal MCP endpoints (:8090) and optional public OIDC Web UI (:8091)."""

from __future__ import annotations

import argparse
import asyncio
import contextlib
import hmac
import json
import os
import sys
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any

import httpx
from mcp.server.fastmcp import FastMCP
from mcp.server.fastmcp.exceptions import ToolError
from mcp.server.transport_security import TransportSecuritySettings
from mcp.types import Tool as MCPTool, ToolAnnotations, CallToolResult, TextContent
from starlette.applications import Starlette
from starlette.middleware.base import BaseHTTPMiddleware
from starlette.requests import Request
from starlette.responses import JSONResponse, Response
from starlette.routing import Mount, Route

from . import __version__
from .access_keys import (
    AccessKeyRecord,
    AccessKeyStore,
    PostgresAccessKeyStore,
    digest_matches,
    imported_key_id,
    split_presented_key,
)
from .config import AppConfig, load_config, resolve_secret
from .context import (
    PermissionDeniedError,
    RequestUser,
    get_current_user,
    reset_current_user,
    set_current_user,
)
from .limits import format_json, normalize_tool_output, sanitize_error
from . import health, file_transfer, transfers
from .usage import RoutingError, instructions as usage_instructions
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
    readur,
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


def _mcp_domain(path: str) -> str | None:
    """Return the MCP domain segment of a request path ('pim', ...) or None."""
    parts = [part for part in path.split("/") if part]
    if len(parts) >= 2 and parts[0] == "mcp":
        return parts[1]
    return None


def _tool_allowed_for_scopes(scopes: frozenset[str], annotations: ToolAnnotations | None) -> bool:
    """Server-side read/write enforcement for tool dispatch.

    Keys with the write scope may call every classified tool of their domains;
    read-only keys may only call tools explicitly annotated readOnlyHint=True.
    Unclassified tools (no annotations) are never invocable with read scopes.
    """
    if "write" in scopes:
        return True
    return bool(annotations is not None and annotations.readOnlyHint is True)


class ScopedFastMCP(FastMCP):
    """FastMCP variant that enforces per-request read/write scopes at dispatch time."""

    result_max_chars = 6000
    compact_catalog = False
    compact_names = frozenset({"mcp_health_check", "tools_search", "service_read", "service_write"})

    async def list_tools(self) -> list[MCPTool]:
        tools = await super().list_tools()
        if self.compact_catalog:
            tools = [tool for tool in tools if tool.name in self.compact_names]
        if "write" in get_current_user().scopes:
            return tools
        return [
            tool
            for tool in tools
            if tool.annotations is not None and tool.annotations.readOnlyHint is True
        ]

    async def call_tool(self, name: str, arguments: dict[str, Any]):
        if self.compact_catalog and name not in self.compact_names:
            return self._dispatch_error(RoutingError("Native service names are not directly exposed in compact mode.",
                "Call tools_search for this service, inspect the returned exact name/schema, then service_read or service_write. Do not repeat this direct call.", "compact_routing"))
        return await self._dispatch(name, arguments)

    def _dispatch_error(self, exc: Exception) -> CallToolResult:
        rendered, _ = normalize_tool_output("Error: " + sanitize_error(exc), self.result_max_chars)
        routing = exc
        # FastMCP wraps exceptions raised inside a tool in ToolError.
        for _ in range(4):
            if isinstance(routing, RoutingError):
                break
            cause = routing.__cause__ or routing.__context__
            if cause is None or cause is routing:
                break
            routing = cause
        if isinstance(routing, RoutingError):
            body = json.loads(rendered)
            body.update(error=routing.code, next_action=routing.next_action, repeat_unchanged=False)
            rendered = format_json(body, self.result_max_chars)
        return CallToolResult(content=[TextContent(type="text", text=rendered)], isError=True)

    @staticmethod
    def _as_call_result(converted) -> CallToolResult:
        if isinstance(converted, CallToolResult):
            return converted
        if isinstance(converted, tuple):
            content, structured = converted
            return CallToolResult(content=content, structuredContent=structured, isError=False)
        return CallToolResult(content=converted, isError=False)

    async def _dispatch(self, name: str, arguments: dict[str, Any]):
        try:
            user = get_current_user()
            tool = self._tool_manager.get_tool(name)
            if tool is None:
                raise ToolError(f"Unknown tool: {name}")
            if not _tool_allowed_for_scopes(user.scopes, tool.annotations):
                raise PermissionDeniedError("The current access key scopes do not permit calling this tool.")
            raw = await self._tool_manager.call_tool(name, arguments, context=self.get_context(), convert_result=False)
        except Exception as exc:
            return self._dispatch_error(exc)
        if isinstance(raw, CallToolResult):
            return raw
        if isinstance(raw, str):
            rendered, failed = normalize_tool_output(raw, self.result_max_chars, arguments)
            if failed:
                return CallToolResult(content=[TextContent(type="text", text=rendered)], isError=True)
            return self._as_call_result(tool.fn_metadata.convert_result(rendered))
        return self._as_call_result(tool.fn_metadata.convert_result(raw))


class AuthAndUserContextMiddleware(BaseHTTPMiddleware):
    """Authenticate bearer credentials (issued access keys or the legacy shared token),
    enforce domain scope and the /mcp/ops admin boundary, and populate RequestUser."""

    def __init__(self, app, cfg: AppConfig, access_key_store: AccessKeyStore | None = None):
        super().__init__(app)
        self.cfg = cfg
        self.access_key_store = access_key_store

    async def _touch_last_used(self, record: AccessKeyRecord) -> None:
        now = datetime.now(timezone.utc)
        last = record.last_used_at
        if last is not None and (now - last) < timedelta(seconds=60):
            return  # best-effort bookkeeping, throttled to one write per minute per key
        try:
            await self.access_key_store.touch_last_used(record.key_id)  # type: ignore[union-attr]
        except Exception:
            pass  # never fail a request because usage bookkeeping failed

    async def dispatch(self, request: Request, call_next) -> Response:
        path = request.url.path
        if path == "/healthz":
            return await call_next(request)

        auth_hdr = request.headers.get("authorization", "")
        supplied = auth_hdr[7:].strip() if auth_hdr.lower().startswith("bearer ") else ""

        key_record: AccessKeyRecord | None = None
        if supplied and self.access_key_store is not None:
            # With a key store every bearer value must be a stored record: an issued
            # ilak key, or an imported existing value (looked up by its digest).
            parsed = split_presented_key(supplied)
            key_id, presented = parsed if parsed is not None else (imported_key_id(supplied), supplied)
            record = await self.access_key_store.get(key_id)
            if (
                record is None
                or not record.is_active()
                or not digest_matches(record, presented)
            ):
                return JSONResponse({"error": "unauthorized"}, status_code=401)
            key_record = record
            domain = _mcp_domain(path)
            if domain is not None and domain not in key_record.domains:
                return JSONResponse(
                    {
                        "error": (
                            f"forbidden: the '{domain}' endpoint is not in this "
                            "access key's domain scope"
                        )
                    },
                    status_code=403,
                )

        if key_record is not None:
            if key_record.kind == "bridge":
                # Trusted-bridge keys behave like the legacy shared token: identity comes
                # from forwarded headers, but a real forwarded email is mandatory.
                email = (request.headers.get("x-openwebui-user-email") or "").strip().lower() or None
                if email is None:
                    return JSONResponse(
                        {
                            "error": (
                                "unauthorized: trusted-bridge keys require the forwarded "
                                "X-OpenWebUI-User-Email header"
                            )
                        },
                        status_code=401,
                    )
                user = RequestUser(
                    email=email,
                    name=(request.headers.get("x-openwebui-user-name") or "").strip() or None,
                    role=(request.headers.get("x-openwebui-user-role") or "").strip().lower() or "user",
                    user_id=(request.headers.get("x-openwebui-user-id") or "").strip() or None,
                    scopes=frozenset(key_record.scopes),
                    domains=frozenset(key_record.domains),
                    auth_via="api-key-bridge",
                )
            else:
                # Personal keys carry identity inside the stored record; forwarded
                # identity headers are deliberately ignored (no caller-controlled
                # owner/role escalation).
                user = RequestUser(
                    email=key_record.owner,
                    role=key_record.role,
                    scopes=frozenset(key_record.scopes),
                    domains=frozenset(key_record.domains),
                    auth_via="api-key-personal",
                )
            await self._touch_last_used(key_record)
        else:
            # Shared-token fallback: only without a key store (local development).
            expected = self.cfg.server.auth_token if self.access_key_store is None else None
            if expected:
                if not supplied or not hmac.compare_digest(supplied, expected):
                    return JSONResponse({"error": "unauthorized"}, status_code=401)
            elif self.access_key_store is not None:
                # Production: with a credential store configured every request must
                # present a valid issued key or the legacy token; never fail open.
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


def _new_domain_mcp(name: str, max_chars: int = 6000, compact_catalog: bool = False) -> FastMCP:
    # Internal listener stays inside the VM trust boundary (e.g. host.containers.internal:8090),
    # never exposed directly to browsers; disable localhost-only Host header restriction.
    instance = ScopedFastMCP(
        name,
        instructions=usage_instructions(name.rsplit("-", 1)[-1], compact_catalog),
        stateless_http=True,
        json_response=True,
        streamable_http_path="/",
        transport_security=TransportSecuritySettings(enable_dns_rebinding_protection=False),
    )
    instance.result_max_chars = max_chars
    instance.compact_catalog = compact_catalog
    return instance


def build_mcp_app(
    cfg: AppConfig | None = None,
    *,
    store: CredentialStore | None = None,
    access_key_store: AccessKeyStore | None = None,
    transport: httpx.AsyncBaseTransport | None = None,
    manage_store_lifecycle: bool = False,
    compact_catalog: bool | None = None,
) -> Starlette:
    """Build the internal MCP ASGI app (/mcp/* + internal /healthz)."""
    cfg = cfg or load_config()
    if store is not None:
        cfg = cfg.with_store(store)

    if compact_catalog is None:
        compact_catalog = os.environ.get("ILNMORS_MCP_COMPACT_TOOLS", "").lower() in ("1", "true", "yes")
    pim_mcp = _new_domain_mcp("ilnmors-pim", cfg.server.default_max_chars, compact_catalog)
    knowledge_mcp = _new_domain_mcp("ilnmors-knowledge", cfg.server.default_max_chars, compact_catalog)
    home_mcp = _new_domain_mcp("ilnmors-home", cfg.server.default_max_chars, compact_catalog)
    ops_mcp = _new_domain_mcp("ilnmors-ops", cfg.server.default_max_chars, compact_catalog)

    enabled: dict[str, list[str]] = {"pim": [], "knowledge": [], "home": [], "ops": []}

    # /mcp/pim
    if oxicloud.register(pim_mcp, cfg, transport=transport):
        enabled["pim"].append("oxicloud")
        file_transfer.register(pim_mcp, cfg)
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
    if readur.register(knowledge_mcp, cfg, transport=transport):
        enabled["knowledge"].append("readur")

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

    for domain_mcp in (pim_mcp, knowledge_mcp, home_mcp, ops_mcp):
        health.register(domain_mcp, cfg, transport=transport)
        if compact_catalog:
            from .discovery import register as register_discovery
            register_discovery(domain_mcp, cfg.server.default_max_chars)

    pim_app = pim_mcp.streamable_http_app()
    knowledge_app = knowledge_mcp.streamable_http_app()
    home_app = home_mcp.streamable_http_app()
    ops_app = ops_mcp.streamable_http_app()

    @contextlib.asynccontextmanager
    async def lifespan(_app: Starlette):
        if manage_store_lifecycle and cfg.credential_store is not None:
            await cfg.credential_store.initialize()
        if manage_store_lifecycle and access_key_store is not None:
            await access_key_store.initialize()
        try:
            async with contextlib.AsyncExitStack() as stack:
                for srv in (pim_mcp, knowledge_mcp, home_mcp, ops_mcp):
                    await stack.enter_async_context(srv.session_manager.run())
                yield
        finally:
            if manage_store_lifecycle and access_key_store is not None:
                await access_key_store.close()
            if manage_store_lifecycle and cfg.credential_store is not None:
                await cfg.credential_store.close()

    async def healthz(_request: Request) -> JSONResponse:
        return JSONResponse(
            {
                "status": "ok",
                "version": __version__,
                "auth_mode": "openwebui-headers" if cfg.server.require_user_header else "local-single-user",
                "storage_mode": "postgresql" if cfg.has_dynamic_store() else "static",
                "tool_catalog_mode": "compact" if compact_catalog else "full",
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
            *file_transfer.routes(cfg, transport),
            *transfers.routes(cfg),
            Mount("/mcp/pim", app=pim_app),
            Mount("/mcp/knowledge", app=knowledge_app),
            Mount("/mcp/home", app=home_app),
            Mount("/mcp/ops", app=ops_app),
        ],
        lifespan=lifespan,
    )
    app.add_middleware(AuthAndUserContextMiddleware, cfg=cfg, access_key_store=access_key_store)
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
        "readur": ("api_key",),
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
                ("readur", readur),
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
    if cfg.database.is_configured():
        if cfg.server.auth_token:
            warnings.append(
                "server.auth_token is ignored with a key store; import it with ilnmors-mcp-import-key"
            )
    elif not cfg.server.auth_token:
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
        "bearer_auth_enabled": bool(cfg.server.auth_token) or cfg.database.is_configured(),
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
    access_key_store: AccessKeyStore | None = None,
) -> None:
    import signal
    import uvicorn

    if store is not None:
        await store.initialize()
    if access_key_store is not None:
        await access_key_store.initialize()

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
        if access_key_store is not None:
            await access_key_store.close()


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
    access_key_store: AccessKeyStore | None = None
    ui_app: Starlette | None = None

    if cfg.database.is_configured():
        if not cfg.server.secret_key:
            print("Error: server.secret_key is required when database is configured.", file=sys.stderr)
            raise SystemExit(1)
        keyring = KeyRing(cfg.server.secret_key)
        store = PostgresCredentialStore(cfg.database, keyring)
        access_key_store = PostgresAccessKeyStore(cfg.database)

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
        ui_app = build_ui_app(
            cfg,
            store=store,
            keyring=keyring,
            oidc_client=oidc_client,
            access_key_store=access_key_store,
        )

    mcp_app = build_mcp_app(
        cfg,
        store=store,
        access_key_store=access_key_store,
        manage_store_lifecycle=False,
    )
    asyncio.run(
        _serve_dual(
            cfg,
            mcp_app=mcp_app,
            ui_app=ui_app,
            store=store,
            access_key_store=access_key_store,
        )
    )


if __name__ == "__main__":
    main()
