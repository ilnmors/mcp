"""BookStack adapter (per-user isolated, read-only): search and pages."""

from __future__ import annotations

import html
import re
from typing import Any

import httpx

from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error, truncate_text


def is_enabled(cfg: AppConfig) -> bool:
    scfg = cfg.service_cfg("bookstack")
    return bool(scfg.get("base_url")) and cfg.has_any_user_for(
        "bookstack", "token_id", "token_secret"
    )


async def _get_user_tokens(cfg: AppConfig) -> tuple[str, str]:
    email = require_user_email(cfg.server.require_user_header)
    ucfg = await cfg.aget_user_service_cfg(email, "bookstack")
    token_id = resolve_secret(ucfg, "token_id") if ucfg else None
    token_secret = resolve_secret(ucfg, "token_secret") if ucfg else None
    if not token_id or not token_secret:
        raise PermissionDeniedError(f"BookStack is not configured for user {email}.")
    return token_id, token_secret


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("bookstack")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    @mcp.tool()
    async def bookstack_search(query: str, count: int = 10) -> str:
        """Search BookStack books, chapters, and pages visible to the logged-in user (read-only)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(
                    "/api/search", params={"query": query, "count": max(1, min(count, 25))}
                )
                resp.raise_for_status()
                items = [
                    {
                        "id": x.get("id"),
                        "type": x.get("type"),
                        "name": x.get("name"),
                        "url": x.get("url"),
                        "preview": (x.get("preview_html") or {}).get("content"),
                    }
                    for x in resp.json().get("data", [])
                ]
                return format_json({"query": query, "count": len(items), "results": items}, max_chars=max_chars)
        except Exception as exc:
            return f"Error searching BookStack: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool()
    async def bookstack_get_page(page_id: int) -> str:
        """Read a BookStack page visible to the logged-in user by numeric ID (read-only)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(f"/api/pages/{int(page_id)}")
                resp.raise_for_status()
                page = resp.json()
                text = page.get("markdown") or html.unescape(
                    re.sub(r"<[^>]+>", " ", str(page.get("html", "")))
                )
                text = re.sub(r"\n{3,}", "\n\n", text).strip()
                return format_json(
                    {
                        "id": page.get("id"),
                        "name": page.get("name"),
                        "updated_at": page.get("updated_at"),
                        "content": truncate_text(text, max_chars=max_chars - 500),
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error reading BookStack page: {sanitize_error(exc, (token_id, token_secret))}"

    return True
