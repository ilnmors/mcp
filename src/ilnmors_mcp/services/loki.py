"""Loki adapter (admin-only, read-only) with mandatory exclusion of AI prompt streams."""

from __future__ import annotations

import re
import time
from typing import Any

import httpx

from ..config import AppConfig
from ..context import require_admin
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error, truncate_text

DEFAULT_EXCLUDED_UNITS = ("openwebui", "quartermaster")
_SAFE_IDENT = re.compile(r"^[A-Za-z0-9_.-]+$")


def is_enabled(cfg: AppConfig) -> bool:
    return bool(cfg.service_cfg("loki").get("base_url"))


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    scfg = cfg.service_cfg("loki")
    base_url = str(scfg["base_url"]).rstrip("/")
    tenant = str(scfg.get("tenant") or "").strip()
    headers = {"X-Scope-OrgID": tenant} if tenant else {}
    configured_excluded = [
        str(x).strip().lower()
        for x in (scfg.get("excluded_units") or [])
        if str(x).strip()
    ]
    # Always enforce DEFAULT_EXCLUDED_UNITS regardless of custom config overrides.
    excluded = tuple(dict.fromkeys((*DEFAULT_EXCLUDED_UNITS, *configured_excluded)))
    max_chars = cfg.server.default_max_chars

    @mcp.tool()
    async def loki_query_errors(
        host: str = "",
        unit: str = "",
        minutes: int = 30,
        limit: int = 30,
    ) -> str:
        """Query recent error/warning log lines from Loki (admin-only; excludes openwebui/quartermaster)."""
        require_admin()
        if unit.strip():
            u = unit.strip().lower()
            if not _SAFE_IDENT.match(u):
                return "Error: invalid unit name."
            if any(ex in u for ex in excluded):
                return f"Refused: unit {unit!r} is excluded to protect AI prompt/content privacy."
        if host.strip() and not _SAFE_IDENT.match(host.strip()):
            return "Error: invalid host name."

        selectors = []
        if host.strip():
            selectors.append(f'host="{host.strip()}"')
        if unit.strip():
            selectors.append(f'unit=~".*{re.escape(unit.strip())}.*"')
        else:
            selectors.append('job=~".+"')
        for ex in excluded:
            ex_re = re.escape(ex)
            selectors.append(f'unit!~"(?i).*{ex_re}.*"')
            selectors.append(f'container_name!~"(?i).*{ex_re}.*"')
            selectors.append(f'service_name!~"(?i).*{ex_re}.*"')
        logql = "{" + ", ".join(selectors) + '} |~ "(?i)(error|fatal|panic|crit|fail)"'

        now_ns = int(time.time() * 1e9)
        start_ns = now_ns - max(1, min(minutes, 1440)) * 60 * 1_000_000_000
        try:
            async with make_async_client(cfg.server, base_url=base_url, headers=headers, transport=transport) as client:
                resp = await client.get(
                    "/loki/api/v1/query_range",
                    params={
                        "query": logql,
                        "start": str(start_ns),
                        "end": str(now_ns),
                        "limit": max(1, min(limit, 50)),
                        "direction": "backward",
                    },
                )
                resp.raise_for_status()
                entries = []
                for stream in resp.json().get("data", {}).get("result", []):
                    labels = stream.get("stream", {})
                    for ts, line in stream.get("values", []):
                        entries.append(
                            {
                                "ts": ts,
                                "host": labels.get("host"),
                                "unit": labels.get("unit") or labels.get("container_name"),
                                "line": truncate_text(str(line), max_chars=400),
                            }
                        )
                return format_json(
                    {"logql": logql, "count": len(entries), "entries": entries[:50]},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error querying Loki: {sanitize_error(exc)}"

    return True
