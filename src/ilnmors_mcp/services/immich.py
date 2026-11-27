"""Immich adapter (per-user isolated, read-only): smart search, albums, and stats."""

from __future__ import annotations

from typing import Any

import httpx

from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error


def is_enabled(cfg: AppConfig) -> bool:
    scfg = cfg.service_cfg("immich")
    return bool(scfg.get("base_url")) and cfg.has_any_user_for("immich", "api_key")


async def _get_user_key(cfg: AppConfig) -> str:
    email = require_user_email(cfg.server.require_user_header)
    ucfg = await cfg.aget_user_service_cfg(email, "immich")
    key = resolve_secret(ucfg, "api_key") if ucfg else None
    if not key:
        raise PermissionDeniedError(f"Immich is not configured for user {email}.")
    return key


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("immich")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    @mcp.tool()
    async def immich_search_smart(query: str, size: int = 12) -> str:
        """Semantic CLIP search across the logged-in user's Immich photos/videos (read-only)."""
        api_key = await _get_user_key(cfg)
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"x-api-key": api_key, "Accept": "application/json"},
                transport=transport,
            ) as client:
                resp = await client.post(
                    "/api/search/smart",
                    json={"query": query, "size": max(1, min(size, 30))},
                )
                resp.raise_for_status()
                assets = resp.json().get("assets", {}).get("items", [])
                items = [
                    {
                        "id": a.get("id"),
                        "file": a.get("originalFileName"),
                        "type": a.get("type"),
                        "taken_at": a.get("localDateTime") or a.get("fileCreatedAt"),
                        "city": (a.get("exifInfo") or {}).get("city"),
                        "country": (a.get("exifInfo") or {}).get("country"),
                    }
                    for a in assets
                ]
                return format_json({"query": query, "count": len(items), "assets": items}, max_chars=max_chars)
        except Exception as exc:
            return f"Error searching Immich: {sanitize_error(exc, (api_key,))}"

    @mcp.tool()
    async def immich_albums_list() -> str:
        """List the logged-in user's Immich albums (read-only)."""
        api_key = await _get_user_key(cfg)
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"x-api-key": api_key, "Accept": "application/json"},
                transport=transport,
            ) as client:
                resp = await client.get("/api/albums")
                resp.raise_for_status()
                raw = resp.json()
                albums = [
                    {
                        "id": a.get("id"),
                        "name": a.get("albumName"),
                        "asset_count": a.get("assetCount"),
                        "start_date": a.get("startDate"),
                        "end_date": a.get("endDate"),
                    }
                    for a in (raw if isinstance(raw, list) else [])
                    if isinstance(a, dict)
                ]
                return format_json({"count": len(albums), "albums": albums[:50]}, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing Immich albums: {sanitize_error(exc, (api_key,))}"

    @mcp.tool()
    async def immich_statistics() -> str:
        """Return photo/video counts and storage summary for the logged-in user's Immich library (read-only)."""
        api_key = await _get_user_key(cfg)
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"x-api-key": api_key, "Accept": "application/json"},
                transport=transport,
            ) as client:
                resp = await client.get("/api/assets/statistics")
                resp.raise_for_status()
                return format_json(resp.json(), max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Immich statistics: {sanitize_error(exc, (api_key,))}"

    return True
