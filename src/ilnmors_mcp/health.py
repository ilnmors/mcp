"""Bounded, credential-isolated connectivity checks without response bodies."""

from __future__ import annotations

import asyncio
import time
from typing import Any

import httpx
from mcp.types import ToolAnnotations

from .catalog import SERVICE_CATALOG, test_service_connection
from .config import AppConfig, resolve_secret
from .context import get_current_user, require_user_email
from .http_client import make_async_client
from .limits import format_json


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> None:
    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def mcp_health_check() -> str:
        """Check configured services accessible to this API key; report status and latency, never data or secrets."""
        user = get_current_user()
        email = require_user_email()
        semaphore = asyncio.Semaphore(4)
        names = [name for name, spec in SERVICE_CATALOG.items()
                 if spec.domain in user.domains and (not spec.admin_only or user.is_admin)
                 and cfg.service_cfg(name).get("base_url")]
        if user.is_admin and "ops" in user.domains:
            names.extend(name for name in ("prometheus", "loki") if cfg.service_cfg(name).get("base_url"))

        async def check(name: str) -> dict[str, Any]:
            async with semaphore:
                start = time.monotonic()
                try:
                    async with asyncio.timeout(10):
                        if name in SERVICE_CATALOG:
                            spec = SERVICE_CATALOG[name]
                            stored = await cfg.aget_user_service_cfg(email, name)
                            creds = {f.name: resolve_secret(stored, f.name) or "" for f in spec.fields}
                            if any(f.required and not creds[f.name] for f in spec.fields):
                                result = {"ok": False, "status": "missing_credentials", "http_status": None}
                            else:
                                result = await test_service_connection(cfg, name, creds, transport=transport)
                        else:
                            scfg = cfg.service_cfg(name)
                            headers = {"X-Scope-OrgID": str(scfg["tenant"])} if name == "loki" and scfg.get("tenant") else {}
                            async with make_async_client(cfg.server, base_url=str(scfg["base_url"]),
                                    headers=headers, follow_redirects=False, transport=transport) as client:
                                response = await client.get("/-/ready" if name == "prometheus" else "/ready")
                            result = {"ok": response.is_success, "status": "ok" if response.is_success else "error",
                                      "http_status": response.status_code}
                except (TimeoutError, httpx.TimeoutException):
                    result = {"ok": False, "status": "timeout", "http_status": None}
                except Exception:
                    # No exception text: it may contain credentials or URLs.
                    result = {"ok": False, "status": "unreachable", "http_status": None}
                return {"service": name, **result, "latency_ms": round((time.monotonic() - start) * 1000, 1)}

        results = await asyncio.gather(*(check(name) for name in names))
        return format_json({"count": len(results), "healthy": sum(r["ok"] for r in results),
                            "services": results}, cfg.server.default_max_chars)
