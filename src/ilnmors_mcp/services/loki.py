"""Loki adapter (admin-only) with mandatory exclusion of AI prompt streams."""

from __future__ import annotations

import json
import re
import time
from typing import Any

import httpx
from mcp.types import ToolAnnotations

from ..config import AppConfig
from ..context import require_admin
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error, truncate_text

DEFAULT_EXCLUDED_UNITS = ("openwebui", "quartermaster")
_SAFE_IDENT = re.compile(r"^[A-Za-z0-9_.-]+$")


def _guard_logql(query: str, excluded: tuple[str, ...]) -> str:
    """Add privacy matchers to every stream selector, respecting quoted braces."""
    if not query.strip() or len(query) > 4096 or "\x00" in query:
        raise ValueError("provide a nonempty LogQL query of at most 4096 characters")
    matchers = [f'{label}!~{json.dumps("(?i).*" + re.escape(name) + ".*")}'
                for name in excluded for label in ("unit", "container_name", "service_name")]
    out = []
    quote = None
    escaped = False
    selector_start = None
    selectors = 0
    for char in query:
        if quote is not None:
            out.append(char)
            if escaped:
                escaped = False
            elif char == "\\" and quote != "`":
                escaped = True
            elif char == quote:
                quote = None
            continue
        if char in ('"', "'", "`"):
            quote = char
        elif char == "{":
            if selector_start is not None:
                raise ValueError("nested stream selectors are not supported")
            selector_start = len(out) + 1
        elif char == "}":
            if selector_start is None:
                raise ValueError("unmatched selector brace")
            content = "".join(out[selector_start:]).strip()
            if content.endswith(","):
                raise ValueError("stream selector must not end with a comma")
            out.append((", " if content else "") + ", ".join(matchers))
            selector_start = None
            selectors += 1
        out.append(char)
    if quote is not None or selector_start is not None or not 1 <= selectors <= 10:
        raise ValueError("provide 1..10 complete stream selectors with balanced quotes")
    return "".join(out)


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

    async def _query_logs(
        host: str = "",
        unit: str = "",
        minutes: int = 30,
        limit: int = 30,
        contains: str = "",
        errors_only: bool = True,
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
        logql = "{" + ", ".join(selectors) + "}"
        if errors_only:
            logql += ' |~ "(?i)(error|fatal|panic|crit|fail)"'
        if contains:
            if len(contains) > 1000:
                return "Error: contains is limited to 1000 characters."
            logql += " |= " + json.dumps(contains, ensure_ascii=False)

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

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def loki_errors_query(host: str = "", unit: str = "", minutes: int = 30, limit: int = 30) -> str:
        """Read recent error logs (admin-only; excludes private AI streams)."""
        return await _query_logs(host, unit, minutes, limit)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def loki_logs_query(host: str = "", unit: str = "", contains: str = "", minutes: int = 30, limit: int = 30) -> str:
        """Read recent logs with an optional literal text filter; private AI streams excluded."""
        return await _query_logs(host, unit, minutes, limit, contains, False)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def loki_logql_query(query: str, minutes: int = 30, limit: int = 30, step_seconds: int = 60) -> str:
        """Run LogQL over recent logs/metrics, adding mandatory private-AI-stream exclusions to EVERY selector."""
        require_admin()
        try:
            guarded = _guard_logql(query, excluded)
            end = time.time_ns()
            async with make_async_client(cfg.server, base_url=base_url, headers=headers,
                                         transport=transport, follow_redirects=False) as client:
                response = await client.get("/loki/api/v1/query_range", params={
                    "query": guarded, "start": str(end - max(1, min(minutes, 1440)) * 60 * 1_000_000_000),
                    "end": str(end), "limit": max(1, min(limit, 50)),
                    "step": max(1, min(step_seconds, 86400)), "direction": "backward"})
                response.raise_for_status()
                return format_json({"logql": guarded, **response.json()}, max_chars=max_chars)
        except Exception as exc:
            return f"Error querying Loki LogQL: {sanitize_error(exc)}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False))
    async def loki_logs_write(labels: dict[str, str], lines: list[str], timestamp_ns: str = "") -> str:
        """Append labelled log entries to Loki (admin-only; timestamps are nanosecond strings)."""
        require_admin()
        if not labels or len(labels) > 20 or any(not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", k) or len(v) > 1024 for k, v in labels.items()):
            return "Error: provide 1..20 valid labels with values at most 1024 characters."
        for key in ("unit", "container_name", "service_name"):
            if any(ex in labels.get(key, "").lower() for ex in excluded):
                return "Error: private AI log streams are excluded."
        if not lines or len(lines) > 100 or any(not x or len(x) > 4096 for x in lines):
            return "Error: provide 1..100 nonempty log lines, each at most 4096 characters."
        if sum(len(x.encode("utf-8")) for x in lines) > 262144:
            return "Error: log payload exceeds 256 KiB."
        if timestamp_ns and (not timestamp_ns.isascii() or not timestamp_ns.isdigit() or len(timestamp_ns) > 20 or int(timestamp_ns) <= 0):
            return "Error: timestamp_ns must be a positive nanosecond Unix timestamp."
        start = int(timestamp_ns) if timestamp_ns else time.time_ns()
        payload = {"streams": [{"stream": labels, "values": [[str(start + i), line] for i, line in enumerate(lines)]}]}
        try:
            async with make_async_client(cfg.server, base_url=base_url, headers=headers, transport=transport, follow_redirects=False) as client:
                resp = await client.post("/loki/api/v1/push", json=payload)
                resp.raise_for_status()
                return format_json({"success": True, "count": len(lines), "labels": labels}, max_chars=max_chars)
        except Exception as exc:
            return f"Error writing Loki logs: {sanitize_error(exc)}"

    return True
