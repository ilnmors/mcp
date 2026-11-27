"""Prometheus adapter (admin-only, read-only): instant PromQL, alerts, down targets."""

from __future__ import annotations

from typing import Any

import httpx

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

    @mcp.tool()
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

    @mcp.tool()
    async def prometheus_alerts() -> str:
        """List active firing or pending Prometheus alerts (admin-only, read-only)."""
        require_admin()
        try:
            async with make_async_client(cfg.server, base_url=base_url, transport=transport) as client:
                resp = await client.get("/api/v1/alerts")
                resp.raise_for_status()
                alerts = resp.json().get("data", {}).get("alerts", [])
                return format_json({"count": len(alerts), "alerts": alerts[:40]}, max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Prometheus alerts: {sanitize_error(exc)}"

    @mcp.tool()
    async def prometheus_targets_down() -> str:
        """List scrape targets whose health is not 'up' in Prometheus (admin-only, read-only)."""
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

    return True
