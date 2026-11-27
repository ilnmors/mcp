"""Linkding adapter (per-user isolated, read-only): bookmarks search."""

from __future__ import annotations

from typing import Any

import httpx

from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error


def is_enabled(cfg: AppConfig) -> bool:
    scfg = cfg.service_cfg("linkding")
    return bool(scfg.get("base_url")) and cfg.has_any_user_for("linkding", "token")


async def _get_user_token(cfg: AppConfig) -> str:
    email = require_user_email(cfg.server.require_user_header)
    ucfg = await cfg.aget_user_service_cfg(email, "linkding")
    token = resolve_secret(ucfg, "token") if ucfg else None
    if not token:
        raise PermissionDeniedError(f"Linkding is not configured for user {email}.")
    return token


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("linkding")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    @mcp.tool()
    async def linkding_search(
        query: str = "", tag: str = "", unread_only: bool = False, limit: int = 15
    ) -> str:
        """Search the logged-in user's Linkding bookmarks (read-only)."""
        token = await _get_user_token(cfg)
        q_parts = []
        if query.strip():
            q_parts.append(query.strip())
        if tag.strip():
            q_parts.append(f"#{tag.strip().lstrip('#')}")
        if unread_only:
            q_parts.append("!unread")
        params: dict[str, Any] = {"limit": max(1, min(limit, 30))}
        if q_parts:
            params["q"] = " ".join(q_parts)
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"Authorization": f"Token {token}"},
                transport=transport,
            ) as client:
                resp = await client.get("/api/bookmarks/", params=params)
                resp.raise_for_status()
                items = [
                    {
                        "id": b.get("id"),
                        "title": b.get("title") or b.get("website_title"),
                        "url": b.get("url"),
                        "description": b.get("description") or b.get("website_description"),
                        "tags": b.get("tag_names", []),
                        "unread": b.get("unread"),
                    }
                    for b in resp.json().get("results", [])
                ]
                return format_json({"count": len(items), "bookmarks": items}, max_chars=max_chars)
        except Exception as exc:
            return f"Error searching Linkding: {sanitize_error(exc, (token,))}"

    return True
