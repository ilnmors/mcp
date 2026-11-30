"""Linkding adapter (per-user isolated): bookmark search, read, and write operations."""

from __future__ import annotations

import base64
import re
from collections.abc import AsyncIterator
from typing import Any
from urllib.parse import parse_qs, quote, unquote, urlsplit

import httpx
from mcp.types import ToolAnnotations

from .. import transfers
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


def _clean_required(value: str, label: str) -> str:
    cleaned = value.strip()
    if not cleaned:
        raise ValueError(f"{label} is required.")
    return cleaned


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


def _empty_chunks() -> AsyncIterator[bytes]:
    async def iterator() -> AsyncIterator[bytes]:
        if False:  # pragma: no cover
            yield b""

    return iterator()


def _parse_disposition_filename(value: str | None) -> str | None:
    """Extract a filename from an upstream Content-Disposition header."""
    if not value:
        return None
    match = re.search(r"filename\*=(?:utf-8|UTF-8)''([^;]+)", value)
    if match:
        try:
            decoded = unquote(match.group(1).strip())
        except (ValueError, UnicodeError):
            decoded = match.group(1).strip()
        return decoded[:255] or None
    match = re.search(r'filename="([^";]+)"', value)
    if match:
        return match.group(1).strip()[:255] or None
    return None


def _bundle_summary(bundle: dict[str, Any]) -> dict[str, Any]:
    """Mirror Linkding's BookmarkBundleSerializer fields (v1.47.0)."""
    return {
        "id": bundle.get("id"),
        "name": bundle.get("name"),
        "search": bundle.get("search"),
        "any_tags": bundle.get("any_tags"),
        "all_tags": bundle.get("all_tags"),
        "excluded_tags": bundle.get("excluded_tags"),
        "filter_unread": bundle.get("filter_unread"),
        "filter_shared": bundle.get("filter_shared"),
        "order": bundle.get("order"),
        "date_created": bundle.get("date_created"),
        "date_modified": bundle.get("date_modified"),
    }


def _asset_summary(asset: dict[str, Any]) -> dict[str, Any]:
    """Mirror Linkding's BookmarkAssetSerializer fields (v1.47.0)."""
    return {
        "id": asset.get("id"),
        "bookmark": asset.get("bookmark"),
        "date_created": asset.get("date_created"),
        "file_size": asset.get("file_size"),
        "asset_type": asset.get("asset_type"),
        "content_type": asset.get("content_type"),
        "display_name": asset.get("display_name"),
        "status": asset.get("status"),
    }


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("linkding")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    @mcp.tool(annotations=_READ)
    async def linkding_bookmarks_search(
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
    async def linkding_bookmark_get(bookmark_id: int) -> str:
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
    async def linkding_bookmark_create(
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
    async def linkding_bookmark_update(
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
    async def linkding_bookmark_delete(bookmark_id: int) -> str:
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

    @mcp.tool(annotations=_READ)
    async def linkding_bundles_list(limit: int = 100, offset: int = 0) -> str:
        """List the logged-in user's Linkding bundles (saved searches) with offset/limit paging (read-only)."""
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
                resp = await client.get("/api/bundles/", params=params)
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, dict) or not isinstance(
                    body.get("results"), list
                ):
                    raise ValueError("unexpected Linkding bundles response shape")
                bundles = [
                    _bundle_summary(bundle)
                    for bundle in body["results"]
                    if isinstance(bundle, dict)
                ]
                total, has_more, next_offset = _pagination_meta(
                    body, page_offset, len(bundles)
                )
                return format_json(
                    {
                        "count": len(bundles),
                        "total": total,
                        "has_more": has_more,
                        "next_offset": next_offset,
                        "bundles": bundles,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing Linkding bundles: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def linkding_bundle_get(bundle_id: int) -> str:
        """Read one of the logged-in user's Linkding bundles (saved searches) (read-only)."""
        token = await _get_user_token(cfg)
        try:
            bid = _clean_id(bundle_id, "bundle_id")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"Authorization": f"Token {token}"},
                transport=transport,
            ) as client:
                resp = await client.get(f"/api/bundles/{quote(str(bid), safe='')}/")
                resp.raise_for_status()
                return format_json(
                    {"bundle": _bundle_summary(resp.json())}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error reading Linkding bundle: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_CREATE)
    async def linkding_bundle_create(
        name: str,
        search: str = "",
        any_tags: str = "",
        all_tags: str = "",
        excluded_tags: str = "",
        filter_unread: bool = False,
        filter_shared: bool = False,
        order: int | None = None,
    ) -> str:
        """Create a Linkding bundle: a named saved search over tags and filters."""
        token = await _get_user_token(cfg)
        try:
            payload: dict[str, Any] = {"name": _clean_text(_clean_required(name, "name"), "title")}
            if search:
                payload["search"] = _clean_text(search, "search")
            if any_tags:
                payload["any_tags"] = _clean_text(any_tags, "any_tags")
            if all_tags:
                payload["all_tags"] = _clean_text(all_tags, "all_tags")
            if excluded_tags:
                payload["excluded_tags"] = _clean_text(excluded_tags, "excluded_tags")
            if filter_unread:
                payload["filter_unread"] = True
            if filter_shared:
                payload["filter_shared"] = True
            if order is not None:
                payload["order"] = _clean_int(order, "order", minimum=0, maximum=_MAX_OFFSET)
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"Authorization": f"Token {token}"},
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/bundles/", json=payload)
                resp.raise_for_status()
                return format_json(
                    {"created": True, "bundle": _bundle_summary(resp.json())},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error creating Linkding bundle: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_UPDATE)
    async def linkding_bundle_update(
        bundle_id: int,
        name: str | None = None,
        search: str | None = None,
        any_tags: str | None = None,
        all_tags: str | None = None,
        excluded_tags: str | None = None,
        filter_unread: bool | None = None,
        filter_shared: bool | None = None,
        order: int | None = None,
    ) -> str:
        """Patch a Linkding bundle; omitted fields are unchanged, "" clears a filter field."""
        token = await _get_user_token(cfg)
        try:
            bid = _clean_id(bundle_id, "bundle_id")
            payload: dict[str, Any] = {}
            if name is not None:
                payload["name"] = _clean_text(_clean_required(name, "name"), "title")
            if search is not None:
                payload["search"] = _clean_text(search, "search")
            if any_tags is not None:
                payload["any_tags"] = _clean_text(any_tags, "any_tags")
            if all_tags is not None:
                payload["all_tags"] = _clean_text(all_tags, "all_tags")
            if excluded_tags is not None:
                payload["excluded_tags"] = _clean_text(excluded_tags, "excluded_tags")
            if filter_unread is not None:
                payload["filter_unread"] = filter_unread
            if filter_shared is not None:
                payload["filter_shared"] = filter_shared
            if order is not None:
                payload["order"] = _clean_int(order, "order", minimum=0, maximum=_MAX_OFFSET)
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
                    f"/api/bundles/{quote(str(bid), safe='')}/", json=payload
                )
                resp.raise_for_status()
                return format_json(
                    {"updated": True, "bundle": _bundle_summary(resp.json())},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error updating Linkding bundle: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_DELETE)
    async def linkding_bundle_delete(bundle_id: int) -> str:
        """Delete one of the logged-in user's Linkding bundles; bookmarks are unaffected (destructive)."""
        token = await _get_user_token(cfg)
        try:
            bid = _clean_id(bundle_id, "bundle_id")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"Authorization": f"Token {token}"},
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(f"/api/bundles/{quote(str(bid), safe='')}/")
                resp.raise_for_status()
                return format_json({"deleted": True, "id": bid}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting Linkding bundle: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def linkding_bookmark_assets_list(
        bookmark_id: int, limit: int = 100, offset: int = 0
    ) -> str:
        """List a Linkding bookmark's assets (HTML snapshots, uploads) with offset/limit paging (read-only)."""
        token = await _get_user_token(cfg)
        try:
            bid = _clean_id(bookmark_id)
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
                resp = await client.get(
                    f"/api/bookmarks/{quote(str(bid), safe='')}/assets/",
                    params=params,
                )
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, dict) or not isinstance(
                    body.get("results"), list
                ):
                    raise ValueError("unexpected Linkding assets response shape")
                assets = [
                    _asset_summary(asset)
                    for asset in body["results"]
                    if isinstance(asset, dict)
                ]
                total, has_more, next_offset = _pagination_meta(
                    body, page_offset, len(assets)
                )
                return format_json(
                    {
                        "count": len(assets),
                        "total": total,
                        "has_more": has_more,
                        "next_offset": next_offset,
                        "bookmark_id": bid,
                        "assets": assets,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing Linkding bookmark assets: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def linkding_bookmark_asset_get(bookmark_id: int, asset_id: int) -> str:
        """Read one Linkding bookmark asset's metadata; download the file via linkding_asset_transfer_info_get (read-only)."""
        token = await _get_user_token(cfg)
        try:
            bid = _clean_id(bookmark_id)
            aid = _clean_id(asset_id, "asset_id")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"Authorization": f"Token {token}"},
                transport=transport,
            ) as client:
                resp = await client.get(
                    f"/api/bookmarks/{quote(str(bid), safe='')}"
                    f"/assets/{quote(str(aid), safe='')}/"
                )
                resp.raise_for_status()
                return format_json(
                    {"asset": _asset_summary(resp.json())}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error reading Linkding bookmark asset: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_DELETE)
    async def linkding_bookmark_asset_delete(bookmark_id: int, asset_id: int) -> str:
        """Delete one Linkding bookmark asset file (destructive); the bookmark itself is kept."""
        token = await _get_user_token(cfg)
        try:
            bid = _clean_id(bookmark_id)
            aid = _clean_id(asset_id, "asset_id")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"Authorization": f"Token {token}"},
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(
                    f"/api/bookmarks/{quote(str(bid), safe='')}"
                    f"/assets/{quote(str(aid), safe='')}/"
                )
                resp.raise_for_status()
                return format_json(
                    {"deleted": True, "id": aid, "bookmark_id": bid},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error deleting Linkding bookmark asset: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def linkding_asset_transfer_info_get() -> str:
        """Get the authenticated raw upload and download endpoints for Linkding bookmark assets; bytes never pass through model messages."""
        return transfers.transfer_info("linkding", "asset", {
            "bookmark_id": "required ID of the bookmark the asset belongs to",
            "asset_id": "required asset ID for downloads (see linkding_bookmark_assets_list)",
        })

    max_upload_bytes = int(
        cfg.service_cfg("linkding").get("transfer_max_bytes", transfers.DEFAULT_MAX_BYTES)
    )

    async def _asset_upload_handler(
        cfg_: AppConfig,
        user: Any,
        params: dict[str, str],
        filename: str | None,
        content_type: str,
        size: int,
        chunks: AsyncIterator[bytes],
    ) -> dict[str, Any]:
        token = await _get_user_token(cfg)
        bid = _clean_id(params.get("bookmark_id", ""), "bookmark_id")
        upload_name = (
            (filename or "").replace('"', "").replace("\r", "").replace("\n", "").strip()
            or "upload"
        )
        boundary = base64.b64encode(b"ilnmors-linkding").decode().rstrip("=")

        async def stream() -> AsyncIterator[bytes]:
            yield (
                f'--{boundary}\r\nContent-Disposition: form-data; name="file"; '
                f'filename="{upload_name}"\r\nContent-Type: {content_type}\r\n\r\n'
            ).encode()
            async for chunk in chunks:
                yield chunk
            yield f"\r\n--{boundary}--\r\n".encode()

        async with make_async_client(
            cfg.server,
            base_url=base_url,
            headers={"Authorization": f"Token {token}", "Accept": "application/json"},
            follow_redirects=False,
            transport=transport,
        ) as client:
            resp = await client.post(
                f"/api/bookmarks/{quote(str(bid), safe='')}/assets/upload/",
                content=stream(),
                headers={"Content-Type": f"multipart/form-data; boundary={boundary}"},
            )
            if resp.status_code not in (200, 201):
                if resp.status_code in (401, 403):
                    raise PermissionDeniedError(
                        f"Linkding rejected the asset upload (HTTP {resp.status_code})."
                    )
                if 400 <= resp.status_code < 500:
                    raise ValueError(
                        f"Linkding rejected the asset upload (HTTP {resp.status_code})."
                    )
                resp.raise_for_status()
            body = resp.json()
            if not isinstance(body, dict) or body.get("id") is None:
                raise ValueError("unexpected Linkding asset upload response shape")
            result = _asset_summary(body)
            result.update({"bytes": size, "filename": upload_name, "bookmark_id": bid})
            return result

    async def _asset_download_handler(
        cfg_: AppConfig, user: Any, params: dict[str, str]
    ) -> transfers.DownloadResponse:
        token = await _get_user_token(cfg)
        bid = _clean_id(params.get("bookmark_id", ""), "bookmark_id")
        aid = _clean_id(params.get("asset_id", ""), "asset_id")
        path = (
            f"/api/bookmarks/{quote(str(bid), safe='')}"
            f"/assets/{quote(str(aid), safe='')}/download/"
        )
        client = make_async_client(
            cfg.server,
            base_url=base_url,
            headers={"Authorization": f"Token {token}", "Accept": "*/*"},
            transport=transport,
        )
        try:
            resp = await client.send(client.build_request("GET", path), stream=True)
        except Exception:
            await client.aclose()
            raise
        if resp.status_code != 200:
            status = resp.status_code
            await resp.aclose()
            await client.aclose()
            return transfers.DownloadResponse(chunks=_empty_chunks(), status=status)
        length_header = resp.headers.get("content-length")
        media_type = (resp.headers.get("content-type") or "").split(";", 1)[0].strip()
        disposition = _parse_disposition_filename(resp.headers.get("content-disposition"))

        async def chunks() -> AsyncIterator[bytes]:
            try:
                async for chunk in resp.aiter_bytes():
                    yield chunk
            finally:
                await resp.aclose()
                await client.aclose()

        return transfers.DownloadResponse(
            chunks=chunks(),
            content_type=media_type or "application/octet-stream",
            content_length=int(length_header) if length_header and length_header.isdigit() else None,
            filename=disposition,
        )

    transfers.register_upload(
        "linkding", "asset", _asset_upload_handler, domain="knowledge", max_bytes=max_upload_bytes
    )
    transfers.register_download("linkding", "asset", _asset_download_handler, domain="knowledge")

    return True
