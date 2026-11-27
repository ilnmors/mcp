"""Mastodon adapter (per-user isolated, read-only): search and bookmarks."""

from __future__ import annotations

import html
import re
from typing import Any

import httpx

from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error


def _strip_html(raw_html: str) -> str:
    return re.sub(r"\s+", " ", html.unescape(re.sub(r"<[^>]+>", " ", raw_html or ""))).strip()


def is_enabled(cfg: AppConfig) -> bool:
    scfg = cfg.service_cfg("mastodon")
    return bool(scfg.get("base_url")) and cfg.has_any_user_for("mastodon", "token")


async def _get_user_token(cfg: AppConfig) -> str:
    email = require_user_email(cfg.server.require_user_header)
    ucfg = await cfg.aget_user_service_cfg(email, "mastodon")
    token = resolve_secret(ucfg, "token") if ucfg else None
    if not token:
        raise PermissionDeniedError(f"Mastodon is not configured for user {email}.")
    return token


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("mastodon")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    @mcp.tool()
    async def mastodon_search(query: str, limit: int = 10) -> str:
        """Search Mastodon statuses visible to the logged-in user (read-only)."""
        token = await _get_user_token(cfg)
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"Authorization": f"Bearer {token}"},
                transport=transport,
            ) as client:
                resp = await client.get(
                    "/api/v2/search",
                    params={"q": query, "type": "statuses", "limit": max(1, min(limit, 20))},
                )
                resp.raise_for_status()
                statuses = [
                    {
                        "id": s.get("id"),
                        "created_at": s.get("created_at"),
                        "account": (s.get("account") or {}).get("acct"),
                        "content": _strip_html(s.get("content", "")),
                        "url": s.get("url"),
                    }
                    for s in resp.json().get("statuses", [])
                ]
                return format_json({"query": query, "count": len(statuses), "statuses": statuses}, max_chars=max_chars)
        except Exception as exc:
            return f"Error searching Mastodon: {sanitize_error(exc, (token,))}"

    @mcp.tool()
    async def mastodon_bookmarks(limit: int = 15) -> str:
        """List recent Mastodon bookmarks for the logged-in user (read-only)."""
        token = await _get_user_token(cfg)
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"Authorization": f"Bearer {token}"},
                transport=transport,
            ) as client:
                resp = await client.get(
                    "/api/v1/bookmarks", params={"limit": max(1, min(limit, 30))}
                )
                resp.raise_for_status()
                items = [
                    {
                        "id": s.get("id"),
                        "created_at": s.get("created_at"),
                        "account": (s.get("account") or {}).get("acct"),
                        "content": _strip_html(s.get("content", "")),
                        "url": s.get("url"),
                    }
                    for s in resp.json()
                ]
                return format_json({"count": len(items), "bookmarks": items}, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing Mastodon bookmarks: {sanitize_error(exc, (token,))}"

    return True
