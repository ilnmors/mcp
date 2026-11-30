"""Linkding adapter (per-user isolated): bookmark search, read, and write operations."""

from __future__ import annotations

from typing import Any
from urllib.parse import parse_qs, quote, urlsplit

import httpx
from mcp.types import ToolAnnotations

from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error

_MAX_URL = 2_048
_MAX_TEXT = 4_000
_MAX_TITLE = 512
_MAX_TAGS = 32
_MAX_TAG_LEN = 64
_MAX_LIMIT = 100
_MAX_OFFSET = 1_000_000

_READ = ToolAnnotations(
    readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True
)
_WRITE = dict(readOnlyHint=False, openWorldHint=True)
_CREATE = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=False)
_UPDATE = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=True)
_DELETE = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=True)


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


def _clean_id(value: int, label: str = "bookmark_id") -> int:
    try:
        cleaned = int(value)
    except (TypeError, ValueError):
        raise ValueError(f"{label} must be a positive integer.") from None
    if cleaned <= 0:
        raise ValueError(f"{label} must be a positive integer.")
    return cleaned


def _clean_url(value: str) -> str:
    cleaned = value.strip()
    if not cleaned:
        raise ValueError("url is required.")
    if len(cleaned) > _MAX_URL:
        raise ValueError(f"url exceeds {_MAX_URL} characters.")
    if not cleaned.lower().startswith(("http://", "https://")):
        raise ValueError("url must start with http:// or https://.")
    return cleaned


def _clean_text(value: str, label: str) -> str:
    limit = _MAX_TITLE if label == "title" else _MAX_TEXT
    if len(value) > limit:
        raise ValueError(f"{label} exceeds {limit} characters.")
    return value


def _clean_tags(tags: list[str]) -> list[str]:
    if len(tags) > _MAX_TAGS:
        raise ValueError(f"At most {_MAX_TAGS} tags are allowed.")
    cleaned: list[str] = []
    for raw in tags:
        name = raw.strip().lstrip("#").replace(" ", "-")
        if not name:
            continue
        if len(name) > _MAX_TAG_LEN:
            raise ValueError(
                f"Tag names must be 1-{_MAX_TAG_LEN} characters."
            )
        if name not in cleaned:
            cleaned.append(name)
    return cleaned


def _clean_int(value: int, label: str, *, minimum: int, maximum: int) -> int:
    if isinstance(value, bool):
        raise ValueError(f"{label} must be an integer.")
    try:
        cleaned = int(value)
    except (TypeError, ValueError):
        raise ValueError(f"{label} must be an integer.") from None
    if cleaned < minimum or cleaned > maximum:
        raise ValueError(f"{label} must be between {minimum} and {maximum}.")
    return cleaned


def _pagination_meta(
    body: dict[str, Any], offset: int, returned: int
) -> tuple[int | None, bool | None, int | None]:
    """Use Linkding's authoritative count/next fields; never invent a total."""
    raw_total = body.get("count")
    total = (
        raw_total
        if isinstance(raw_total, int) and not isinstance(raw_total, bool)
        else None
    )
    if "next" in body:
        next_url = body.get("next")
        has_more = bool(next_url)
    else:
        has_more = offset + returned < total if total is not None else None
    next_offset: int | None = None
    if has_more:
        next_offset = offset + returned
        next_url = body.get("next")
        if isinstance(next_url, str) and next_url:
            values = parse_qs(urlsplit(next_url).query).get("offset")
            if values:
                try:
                    next_offset = int(values[0])
                except (TypeError, ValueError):
                    pass
    return total, has_more, next_offset


def _bookmark_summary(bookmark: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": bookmark.get("id"),
        "url": bookmark.get("url"),
        "title": bookmark.get("title") or bookmark.get("website_title"),
        "description": bookmark.get("description") or bookmark.get("website_description"),
        "notes": bookmark.get("notes"),
        "tags": bookmark.get("tag_names", []),
        "unread": bookmark.get("unread"),
        "is_archived": bookmark.get("is_archived"),
        "shared": bookmark.get("shared"),
        "date_modified": bookmark.get("date_modified"),
    }


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("linkding")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    @mcp.tool(annotations=_READ)
    async def linkding_search(
        query: str = "",
        tag: str = "",
        unread_only: bool = False,
        limit: int = 15,
        offset: int = 0,
        archived: bool = False,
    ) -> str:
        """Search the logged-in user's bookmarks; an empty query lists bookmarks, archived=true lists the archive (read-only)."""
        token = await _get_user_token(cfg)
        try:
            page_limit = _clean_int(limit, "limit", minimum=1, maximum=_MAX_LIMIT)
            page_offset = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            q_parts = []
            if query.strip():
                q_parts.append(query.strip())
            if tag.strip():
                q_parts.append(f"#{tag.strip().lstrip('#')}")
            if unread_only:
                q_parts.append("!unread")
            params: dict[str, Any] = {"limit": page_limit}
            if page_offset:
                params["offset"] = page_offset
            if q_parts:
                params["q"] = " ".join(q_parts)
            path = "/api/bookmarks/archived/" if archived else "/api/bookmarks/"
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"Authorization": f"Token {token}"},
                transport=transport,
            ) as client:
                resp = await client.get(path, params=params)
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, dict) or not isinstance(
                    body.get("results"), list
                ):
                    raise ValueError("unexpected Linkding bookmarks response shape")
                items = [
                    {
                        "id": b.get("id"),
                        "title": b.get("title") or b.get("website_title"),
                        "url": b.get("url"),
                        "description": b.get("description")
                        or b.get("website_description"),
                        "tags": b.get("tag_names", []),
                        "unread": b.get("unread"),
                        "is_archived": b.get("is_archived"),
                        "shared": b.get("shared"),
                        "date_modified": b.get("date_modified"),
                    }
                    for b in body["results"]
                    if isinstance(b, dict)
                ]
                total, has_more, next_offset = _pagination_meta(
                    body, page_offset, len(items)
                )
                return format_json(
                    {
                        "count": len(items),
                        "total": total,
                        "has_more": has_more,
                        "next_offset": next_offset,
                        "bookmarks": items,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error searching Linkding: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def linkding_tags_list(limit: int = 100, offset: int = 0) -> str:
        """List the logged-in user's Linkding tags with offset/limit paging; the API has no tag text search (read-only)."""
        token = await _get_user_token(cfg)
        try:
            page_limit = _clean_int(limit, "limit", minimum=1, maximum=_MAX_LIMIT)
            page_offset = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            params: dict[str, Any] = {"limit": page_limit}
            if page_offset:
                params["offset"] = page_offset
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"Authorization": f"Token {token}"},
                transport=transport,
            ) as client:
                resp = await client.get("/api/tags/", params=params)
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, dict) or not isinstance(
                    body.get("results"), list
                ):
                    raise ValueError("unexpected Linkding tags response shape")
                tags = [
                    {
                        "id": tag.get("id"),
                        "name": tag.get("name"),
                        "date_added": tag.get("date_added"),
                    }
                    for tag in body["results"]
                    if isinstance(tag, dict)
                ]
                total, has_more, next_offset = _pagination_meta(
                    body, page_offset, len(tags)
                )
                return format_json(
                    {
                        "count": len(tags),
                        "total": total,
                        "has_more": has_more,
                        "next_offset": next_offset,
                        "tags": tags,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing Linkding tags: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def linkding_get_bookmark(bookmark_id: int) -> str:
        """Read one of the logged-in user's Linkding bookmarks (read-only)."""
        token = await _get_user_token(cfg)
        try:
            bid = _clean_id(bookmark_id)
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"Authorization": f"Token {token}"},
                transport=transport,
            ) as client:
                resp = await client.get(f"/api/bookmarks/{quote(str(bid), safe='')}/")
                resp.raise_for_status()
                return format_json(
                    {"bookmark": _bookmark_summary(resp.json())}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error reading Linkding bookmark: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_CREATE)
    async def linkding_create_bookmark(
        url: str,
        title: str = "",
        description: str = "",
        notes: str = "",
        tags: list[str] | None = None,
        unread: bool = False,
        shared: bool = False,
        is_archived: bool = False,
    ) -> str:
        """Save a bookmark; an existing URL is updated by Linkding. Empty title/description may be scraped."""
        token = await _get_user_token(cfg)
        try:
            payload: dict[str, Any] = {
                "url": _clean_url(url),
                "unread": unread,
                "shared": shared,
                "is_archived": is_archived,
            }
            if title:
                payload["title"] = _clean_text(title, "title")
            if description:
                payload["description"] = _clean_text(description, "description")
            if notes:
                payload["notes"] = _clean_text(notes, "notes")
            if tags is not None:
                payload["tag_names"] = _clean_tags(tags)
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"Authorization": f"Token {token}"},
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/bookmarks/", json=payload)
                resp.raise_for_status()
                return format_json(
                    {"saved": True, "bookmark": _bookmark_summary(resp.json())},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error creating Linkding bookmark: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_UPDATE)
    async def linkding_update_bookmark(
        bookmark_id: int,
        url: str | None = None,
        title: str | None = None,
        description: str | None = None,
        notes: str | None = None,
        tags: list[str] | None = None,
        unread: bool | None = None,
        shared: bool | None = None,
        is_archived: bool | None = None,
    ) -> str:
        """Patch a Linkding bookmark; omitted fields are unchanged, "" and [] clear fields/tags."""
        token = await _get_user_token(cfg)
        try:
            bid = _clean_id(bookmark_id)
            payload: dict[str, Any] = {}
            if url is not None:
                payload["url"] = _clean_url(url)
            if title is not None:
                payload["title"] = _clean_text(title, "title")
            if description is not None:
                payload["description"] = _clean_text(description, "description")
            if notes is not None:
                payload["notes"] = _clean_text(notes, "notes")
            if tags is not None:
                payload["tag_names"] = _clean_tags(tags)
            if unread is not None:
                payload["unread"] = unread
            if shared is not None:
                payload["shared"] = shared
            if is_archived is not None:
                payload["is_archived"] = is_archived
            if not payload:
                raise ValueError("Provide at least one field to update.")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"Authorization": f"Token {token}"},
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.patch(
                    f"/api/bookmarks/{quote(str(bid), safe='')}/", json=payload
                )
                resp.raise_for_status()
                return format_json(
                    {"updated": True, "bookmark": _bookmark_summary(resp.json())},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error updating Linkding bookmark: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_DELETE)
    async def linkding_delete_bookmark(bookmark_id: int) -> str:
        """Delete one of the logged-in user's Linkding bookmarks (destructive)."""
        token = await _get_user_token(cfg)
        try:
            bid = _clean_id(bookmark_id)
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"Authorization": f"Token {token}"},
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(f"/api/bookmarks/{quote(str(bid), safe='')}/")
                resp.raise_for_status()
                return format_json({"deleted": True, "id": bid}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting Linkding bookmark: {sanitize_error(exc, (token,))}"

    return True
