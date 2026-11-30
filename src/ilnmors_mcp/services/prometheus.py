"""Prometheus adapter (admin-only): instant PromQL, alerts, down targets."""

from __future__ import annotations

from typing import Any
from datetime import datetime
import math
import re

import httpx
from mcp.types import ToolAnnotations

from ..config import AppConfig
from ..context import require_admin
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error


def is_enabled(cfg: AppConfig) -> bool:
    return bool(cfg.service_cfg("prometheus").get("base_url"))


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("prometheus")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def prometheus_query(promql: str) -> str:
        """Run a read-only instant PromQL query against Prometheus (admin-only)."""
        require_admin()
        try:
            async with make_async_client(cfg.server, base_url=base_url, transport=transport) as client:
                resp = await client.get("/api/v1/query", params={"query": promql})
                resp.raise_for_status()
                data = resp.json().get("data", {})
                results = data.get("result", [])[:40]
                return format_json(
                    {"resultType": data.get("resultType"), "count": len(results), "result": results},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error querying Prometheus: {sanitize_error(exc)}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def prometheus_alerts_list(state: str = "", alertname: str = "") -> str:
        """List active firing or pending Prometheus alerts (admin-only)."""
        require_admin()
        if state not in ("", "firing", "pending"):
            return "Error: state must be firing, pending, or empty."
        try:
            async with make_async_client(cfg.server, base_url=base_url, transport=transport) as client:
                resp = await client.get("/api/v1/alerts")
                resp.raise_for_status()
                alerts = resp.json().get("data", {}).get("alerts", [])
                alerts = [a for a in alerts if (not state or a.get("state") == state)
                          and (not alertname or a.get("labels", {}).get("alertname") == alertname)]
                return format_json({"count": len(alerts), "alerts": alerts[:40]}, max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Prometheus alerts: {sanitize_error(exc)}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def prometheus_down_targets_list() -> str:
        """List scrape targets whose health is not 'up' in Prometheus (admin-only)."""
        require_admin()
        try:
            async with make_async_client(cfg.server, base_url=base_url, transport=transport) as client:
                resp = await client.get("/api/v1/targets", params={"state": "active"})
                resp.raise_for_status()
                targets = resp.json().get("data", {}).get("activeTargets", [])
                down = [
                    {
                        "job": (t.get("labels") or {}).get("job"),
                        "instance": (t.get("labels") or {}).get("instance"),
                        "health": t.get("health"),
                        "lastError": t.get("lastError"),
                    }
                    for t in targets
                    if t.get("health") != "up"
                ]
                return format_json(
                    {"total_active": len(targets), "down_count": len(down), "down": down[:40]},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error checking Prometheus targets: {sanitize_error(exc)}"

    async def _read(path: str, params: Any) -> str:
        async with make_async_client(cfg.server, base_url=base_url, transport=transport, follow_redirects=False) as client:
            response = await client.get(path, params=params)
            response.raise_for_status()
            return format_json(response.json(), max_chars=max_chars)

    def _timestamp(value: str) -> float:
        try:
            number = float(value)
        except ValueError:
            stamp = datetime.fromisoformat(value.replace("Z", "+00:00"))
            if stamp.tzinfo is None:
                raise ValueError("timestamps must include a timezone")
            number = stamp.timestamp()
        if not math.isfinite(number):
            raise ValueError("timestamps must be finite")
        return number

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def prometheus_range_query(promql: str, start: str, end: str, step_seconds: float = 60, limit: int = 20) -> str:
        """Evaluate PromQL over an explicit interval (Unix seconds or timezone-qualified RFC3339); at most 1000 points per series."""
        require_admin()
        try:
            first, last = _timestamp(start), _timestamp(end)
            if not math.isfinite(step_seconds) or step_seconds <= 0 or last < first:
                raise ValueError("end must not precede start; step_seconds must be finite and positive")
            if math.floor((last - first) / step_seconds) + 1 > 1000:
                raise ValueError("increase step_seconds to request at most 1000 points per series")
            if not promql.strip() or len(promql) > 4096:
                raise ValueError("provide a nonempty PromQL query of at most 4096 characters")
            return await _read("/api/v1/query_range", {"query": promql, "start": start, "end": end,
                               "step": step_seconds, "limit": max(1, min(limit, 100))})
        except Exception as exc:
            return f"Error querying Prometheus range: {sanitize_error(exc)}"

    async def _metadata(path: str, selectors: list[str] | None, start: str, end: str, limit: int) -> str:
        if selectors and (len(selectors) > 20 or any(not x.strip() or len(x) > 4096 for x in selectors)):
            raise ValueError("provide at most 20 nonempty selectors of at most 4096 characters")
        params: list[tuple[str, Any]] = [("match[]", x) for x in selectors or []]
        for name, value in (("start", start), ("end", end)):
            if value:
                _timestamp(value)
                params.append((name, value))
        if start and end and _timestamp(end) < _timestamp(start):
            raise ValueError("end must not precede start")
        params.append(("limit", max(1, min(limit, 100))))
        return await _read(path, params)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def prometheus_labels_list(selectors: list[str] | None = None, start: str = "", end: str = "", limit: int = 100) -> str:
        """Discover metric label names, optionally restricted to selectors and a time range."""
        require_admin()
        try:
            return await _metadata("/api/v1/labels", selectors, start, end, limit)
        except Exception as exc:
            return f"Error reading Prometheus labels: {sanitize_error(exc)}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def prometheus_label_values_list(label: str, selectors: list[str] | None = None, start: str = "", end: str = "", limit: int = 100) -> str:
        """Discover values for one conventional Prometheus label name (including __name__)."""
        require_admin()
        try:
            if not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", label):
                raise ValueError("invalid label name")
            return await _metadata(f"/api/v1/label/{label}/values", selectors, start, end, limit)
        except Exception as exc:
            return f"Error reading Prometheus label values: {sanitize_error(exc)}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def prometheus_series_list(selectors: list[str], start: str = "", end: str = "", limit: int = 100) -> str:
        """List matching time-series label sets; requires at least one selector."""
        require_admin()
        try:
            if not selectors:
                raise ValueError("at least one selector is required")
            return await _metadata("/api/v1/series", selectors, start, end, limit)
        except Exception as exc:
            return f"Error reading Prometheus series: {sanitize_error(exc)}"

    async def _admin_post(path: str, params: Any = None) -> str:
        try:
            async with make_async_client(cfg.server, base_url=base_url, transport=transport, follow_redirects=False) as client:
                resp = await client.post(path, params=params)
                if resp.status_code in (404, 501, 503):
                    return "Error: Prometheus admin API is unavailable; enable --web.enable-admin-api on the configured server."
                resp.raise_for_status()
                if resp.status_code == 204 or not resp.content:
                    return format_json({"success": True}, max_chars=max_chars)
                return format_json(resp.json(), max_chars=max_chars)
        except Exception as exc:
            return f"Error changing Prometheus data: {sanitize_error(exc)}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=False, idempotentHint=False))
    async def prometheus_snapshot_create(skip_head: bool = False) -> str:
        """Create a TSDB snapshot (admin-only; backend --web.enable-admin-api required)."""
        require_admin()
        return await _admin_post("/api/v1/admin/tsdb/snapshot", {"skip_head": str(skip_head).lower()})

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=True))
    async def prometheus_series_delete(selectors: list[str], start: str, end: str) -> str:
        """Delete matching metric samples in an explicit time range (admin API required)."""
        require_admin()
        if not selectors or len(selectors) > 20 or any(not x.strip() or len(x) > 4096 for x in selectors):
            return "Error: provide 1..20 nonempty series selectors, each at most 4096 characters."
        if not start.strip() or not end.strip() or len(start) > 100 or len(end) > 100:
            return "Error: explicit start and end timestamps are required."
        params = [("match[]", x) for x in selectors] + [("start", start), ("end", end)]
        return await _admin_post("/api/v1/admin/tsdb/delete_series", params)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=True))
    async def prometheus_tombstones_clean() -> str:
        """Physically remove samples previously marked deleted (admin API required)."""
        require_admin()
        return await _admin_post("/api/v1/admin/tsdb/clean_tombstones")

    return True
