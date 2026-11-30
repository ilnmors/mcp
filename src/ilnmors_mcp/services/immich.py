"""Immich adapter (per-user isolated): search, albums, and asset write operations."""

from __future__ import annotations

import re
from typing import Any
from urllib.parse import quote

import httpx
from mcp.types import ToolAnnotations

from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error

_MAX_NAME = 500
_MAX_DESCRIPTION = 4_000
_MAX_IDS = 100
_MAX_DATE = 64
_MAX_LIMIT = 100
_MAX_OFFSET = 1_000_000
_MAX_TIMELINE_LIMIT = 500
_MAX_BUCKET_LIMIT = 500
_VISIBILITIES = frozenset({"archive", "timeline", "hidden", "locked"})
_ORDERS = frozenset({"asc", "desc"})
_ORDER_BY = frozenset({"takenAt", "createdAt"})
_TIME_BUCKET_RE = re.compile(r"^\d{4}-\d{2}-\d{2}(?:T\d{2}:\d{2}:\d{2}(?:\.\d{1,3})?Z?)?$")

_READ = ToolAnnotations(
    readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True
)
_WRITE = dict(readOnlyHint=False, openWorldHint=True)
_CREATE = ToolAnnotations(**_WRITE, destructiveHint=False, idempotentHint=False)
_UPDATE = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=True)
_DELETE = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=True)
_MEMBERSHIP = ToolAnnotations(**_WRITE, destructiveHint=False, idempotentHint=True)
_TRASH = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=True)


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


def _clean_id(value: str, label: str) -> str:
    cleaned = value.strip()
    if not cleaned:
        raise ValueError(f"{label} is required.")
    if len(cleaned) > 128:
        raise ValueError(f"{label} is too long.")
    return cleaned


def _clean_ids(ids: list[str], label: str = "asset_ids") -> list[str]:
    if not ids:
        raise ValueError(f"{label} must contain at least one ID.")
    if len(ids) > _MAX_IDS:
        raise ValueError(f"{label} may contain at most {_MAX_IDS} IDs.")
    cleaned: list[str] = []
    for raw in ids:
        item = _clean_id(raw, label)
        if item not in cleaned:
            cleaned.append(item)
    return cleaned


def _clean_name(value: str) -> str:
    cleaned = value.strip()
    if not cleaned:
        raise ValueError("album_name is required.")
    if len(cleaned) > _MAX_NAME:
        raise ValueError(f"album_name exceeds {_MAX_NAME} characters.")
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


def _bool_param(value: bool) -> str:
    return "true" if value else "false"


def _int_or_none(value: Any) -> int | None:
    return value if isinstance(value, int) and not isinstance(value, bool) else None


def _at(values: Any, index: int, default: Any = None) -> Any:
    if isinstance(values, list) and index < len(values):
        return values[index]
    return default


def _asset_summary(asset: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": asset.get("id"),
        "file": asset.get("originalFileName"),
        "type": asset.get("type"),
        "taken_at": asset.get("localDateTime") or asset.get("fileCreatedAt"),
        "city": (asset.get("exifInfo") or {}).get("city") or asset.get("city"),
        "country": (asset.get("exifInfo") or {}).get("country") or asset.get("country"),
        "is_favorite": asset.get("isFavorite"),
        "visibility": asset.get("visibility"),
        "is_trashed": asset.get("isTrashed"),
    }


def _person_summary(person: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": person.get("id"),
        "name": person.get("name"),
        "is_favorite": person.get("isFavorite"),
        "is_hidden": person.get("isHidden"),
        "birth_date": person.get("birthDate"),
        "updated_at": person.get("updatedAt"),
    }


def _tag_summary(tag: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": tag.get("id"),
        "name": tag.get("name"),
        "value": tag.get("value"),
        "color": tag.get("color"),
        "parent_id": tag.get("parentId"),
    }


def _search_result(
    body: Any, page: int | None, size: int
) -> tuple[list[dict[str, Any]], dict[str, Any]]:
    """Parse a v3 SearchResponseDto without ever inventing a zero total."""
    if not isinstance(body, dict):
        raise ValueError("unexpected Immich search response shape")
    assets = body.get("assets")
    if not isinstance(assets, dict) or not isinstance(assets.get("items"), list):
        raise ValueError("unexpected Immich search response shape")
    items = [item for item in assets["items"] if isinstance(item, dict)]
    total = _int_or_none(assets.get("total"))
    next_cursor = assets.get("nextCursor")
    next_page = assets.get("nextPage")
    if "nextCursor" in assets or "nextPage" in assets:
        has_more = bool(next_cursor) or bool(next_page)
    elif total is not None and page is not None:
        has_more = (page - 1) * size + len(items) < total
    else:
        has_more = None
    meta = {
        "page": page,
        "size": size,
        "returned": len(items),
        "total": total,
        "has_more": has_more,
        "next_page": next_page,
        "next_cursor": next_cursor,
    }
    return items, meta


def _bucket_assets(body: Any) -> list[dict[str, Any]]:
    """Expand Immich's parallel-array TimeBucketAssetResponseDto into assets."""
    if isinstance(body, list):
        return [item for item in body if isinstance(item, dict)]
    if not isinstance(body, dict) or not isinstance(body.get("id"), list):
        raise ValueError("unexpected Immich timeline bucket response shape")
    ids = body["id"]
    fields = {
        "originalFileName": "originalFileName",
        "type": "isImage",
        "localDateTime": "fileCreatedAt",
        "fileCreatedAt": "fileCreatedAt",
        "createdAt": "createdAt",
        "city": "city",
        "country": "country",
        "isFavorite": "isFavorite",
        "visibility": "visibility",
        "isTrashed": "isTrashed",
        "ownerId": "ownerId",
        "duration": "duration",
        "latitude": "latitude",
        "longitude": "longitude",
        "ratio": "ratio",
        "thumbhash": "thumbhash",
    }
    assets = []
    for index, asset_id in enumerate(ids):
        asset: dict[str, Any] = {"id": asset_id}
        for target, source in fields.items():
            value = _at(body.get(source), index)
            if value is not None:
                if source == "isImage":
                    asset[target] = "IMAGE" if value else "VIDEO"
                else:
                    asset[target] = value
        assets.append(asset)
    return assets


def _validate_visibility(value: str) -> str:
    cleaned = value.strip().lower()
    if cleaned not in _VISIBILITIES:
        raise ValueError("visibility must be archive, timeline, hidden, or locked.")
    return cleaned


def _validate_order(value: str) -> str:
    cleaned = value.strip().lower()
    if cleaned not in _ORDERS:
        raise ValueError("order must be asc or desc.")
    return cleaned


def _validate_order_by(value: str) -> str:
    cleaned = value.strip()
    if cleaned not in _ORDER_BY:
        raise ValueError("order_by must be takenAt or createdAt.")
    return cleaned


def _clean_time_bucket(value: str) -> str:
    cleaned = value.strip()
    if not cleaned or len(cleaned) > _MAX_DATE or not _TIME_BUCKET_RE.match(cleaned):
        raise ValueError(
            "time_bucket must be YYYY-MM-DD or YYYY-MM-DDT00:00:00.000Z."
        )
    return cleaned


def _timeline_params(
    album_id: str,
    person_id: str,
    tag_id: str,
    is_favorite: bool | None,
    visibility: str,
    order: str,
    order_by: str,
    with_partners: bool,
) -> dict[str, str]:
    params: dict[str, str] = {}
    if album_id.strip():
        params["albumId"] = _clean_id(album_id, "album_id")
    if person_id.strip():
        params["personId"] = _clean_id(person_id, "person_id")
    if tag_id.strip():
        params["tagId"] = _clean_id(tag_id, "tag_id")
    if is_favorite is not None:
        params["isFavorite"] = _bool_param(is_favorite)
    if visibility.strip():
        params["visibility"] = _validate_visibility(visibility)
    if order.strip():
        params["order"] = _validate_order(order)
    if order_by.strip():
        params["orderBy"] = _validate_order_by(order_by)
    if with_partners:
        params["withPartners"] = "true"
    return params


def _album_summary(album: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": album.get("id"),
        "albumName": album.get("albumName"),
        "description": album.get("description"),
        "assetCount": album.get("assetCount"),
        "startDate": album.get("startDate"),
        "endDate": album.get("endDate"),
        "updatedAt": album.get("updatedAt"),
        "shared": album.get("shared"),
    }


def _membership_results(album_id: str, requested: list[str], data: Any) -> dict[str, Any]:
    results = []
    if isinstance(data, list):
        for item in data[: len(requested)]:
            if isinstance(item, dict):
                results.append(
                    {
                        "id": item.get("id"),
                        "success": item.get("success"),
                        "error": item.get("error"),
                    }
                )
    return {
        "album_id": album_id,
        "requested": len(requested),
        "succeeded": sum(1 for item in results if item.get("success")),
        "results": results,
    }


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("immich")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    def headers(api_key: str) -> dict[str, str]:
        return {"x-api-key": api_key, "Accept": "application/json"}

    @mcp.tool(annotations=_READ)
    async def immich_search_smart(query: str, page: int = 1, size: int = 12) -> str:
        """Semantic CLIP search across the logged-in user's Immich photos/videos (read-only)."""
        api_key = await _get_user_key(cfg)
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"x-api-key": api_key, "Accept": "application/json"},
                transport=transport,
            ) as client:
                page_no = _clean_int(page, "page", minimum=1, maximum=_MAX_OFFSET)
                page_size = _clean_int(size, "size", minimum=1, maximum=1000)
                resp = await client.post("/api/search/smart", json={"query": query, "page": page_no, "size": page_size})
                resp.raise_for_status()
                assets, meta = _search_result(resp.json(), page_no, page_size)
                return format_json({"query": query, **meta, "assets": [_asset_summary(a) for a in assets]}, max_chars=max_chars)
        except Exception as exc:
            return f"Error searching Immich: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def immich_albums_list(page: int = 1, size: int = 50, search: str = "") -> str:
        """List the logged-in user's Immich albums (read-only)."""
        api_key = await _get_user_key(cfg)
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"x-api-key": api_key, "Accept": "application/json"},
                transport=transport,
            ) as client:
                page_no = _clean_int(page, "page", minimum=1, maximum=_MAX_OFFSET)
                page_size = _clean_int(size, "size", minimum=1, maximum=_MAX_LIMIT)
                resp = await client.get("/api/albums")
                resp.raise_for_status()
                raw = resp.json()
                if not isinstance(raw, list):
                    raise ValueError("unexpected Immich albums response shape")
                filtered = [a for a in raw if isinstance(a, dict) and search.casefold() in str(a.get("albumName", "")).casefold()]
                start = (page_no - 1) * page_size
                albums = [_album_summary(a) for a in filtered[start:start + page_size]]
                total = len(filtered)
                return format_json({"page": page_no, "size": page_size, "returned": len(albums), "total": total, "has_more": start + len(albums) < total, "next_page": page_no + 1 if start + len(albums) < total else None, "albums": albums}, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing Immich albums: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_READ)
    async def immich_album_assets(album_id: str, size: int = 50, cursor: str = "") -> str:
        """List assets in one album using Immich metadata search (read-only)."""
        return await _metadata_assets("album", album_id, size, cursor)

    async def _metadata_assets(kind: str, value: str, size: int, cursor: str = "") -> str:
        api_key = await _get_user_key(cfg)
        try:
            identifier = _clean_id(value, f"{kind}_id")
            page_size = _clean_int(size, "size", minimum=1, maximum=1000)
            field = {"album": "albumIds", "tag": "tagIds"}[kind]
            payload: dict[str, Any] = {"size": page_size, "filter": {field: {"any": [identifier]}}}
            if cursor.strip():
                payload["cursor"] = cursor.strip()
            async with make_async_client(cfg.server, base_url=base_url, headers=headers(api_key), transport=transport) as client:
                resp = await client.post("/api/search/metadata", json=payload)
                resp.raise_for_status()
                assets, meta = _search_result(resp.json(), None, page_size)
                return format_json({"filter": {kind + "_id": identifier}, **meta, "assets": [_asset_summary(a) for a in assets]}, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing Immich {kind} assets: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_READ)
    async def immich_timeline_buckets(album_id: str = "", person_id: str = "", tag_id: str = "", is_favorite: bool | None = None, visibility: str = "", order: str = "", order_by: str = "", with_partners: bool = False, limit: int = 100, offset: int = 0) -> str:
        """List timeline buckets with optional album, person, tag, and visibility filters (read-only)."""
        api_key = await _get_user_key(cfg)
        try:
            params = _timeline_params(album_id, person_id, tag_id, is_favorite, visibility, order, order_by, with_partners)
            page_limit = _clean_int(limit, "limit", minimum=1, maximum=_MAX_BUCKET_LIMIT)
            page_offset = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            async with make_async_client(cfg.server, base_url=base_url, headers=headers(api_key), transport=transport) as client:
                resp = await client.get("/api/timeline/buckets", params=params)
                resp.raise_for_status()
                data = resp.json()
                if not isinstance(data, list):
                    raise ValueError("unexpected Immich timeline buckets response shape")
                total = len(data)
                buckets = data[page_offset:page_offset + page_limit]
                has_more = page_offset + len(buckets) < total
                return format_json({"count": len(buckets), "total": total, "has_more": has_more, "next_offset": page_offset + len(buckets) if has_more else None, "pagination_mode": "local", "buckets": buckets}, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing Immich timeline buckets: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_READ)
    async def immich_timeline_bucket(time_bucket: str, album_id: str = "", person_id: str = "", tag_id: str = "", is_favorite: bool | None = None, visibility: str = "", order: str = "", order_by: str = "", with_partners: bool = False, limit: int = 100, offset: int = 0) -> str:
        """List assets for a timeline bucket (read-only)."""
        api_key = await _get_user_key(cfg)
        try:
            params = _timeline_params(album_id, person_id, tag_id, is_favorite, visibility, order, order_by, with_partners)
            params["timeBucket"] = _clean_time_bucket(time_bucket)
            page_limit = _clean_int(limit, "limit", minimum=1, maximum=_MAX_BUCKET_LIMIT)
            page_offset = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            async with make_async_client(cfg.server, base_url=base_url, headers=headers(api_key), transport=transport) as client:
                resp = await client.get("/api/timeline/bucket", params=params)
                resp.raise_for_status()
                data = resp.json()
                assets = _bucket_assets(data)
                total = len(assets)
                page_assets = assets[page_offset:page_offset + page_limit]
                has_more = page_offset + len(page_assets) < total
                return format_json({"time_bucket": params["timeBucket"], "count": len(page_assets), "total": total, "has_more": has_more, "next_offset": page_offset + len(page_assets) if has_more else None, "pagination_mode": "local", "assets": [_asset_summary(a) for a in page_assets]}, max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Immich timeline bucket: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_READ)
    async def immich_people_list(page: int = 1, size: int = 50, name: str = "", is_favorite: bool | None = None, is_hidden: bool | None = None, with_hidden: bool = False) -> str:
        """List recognized people in the logged-in user's library (read-only)."""
        api_key = await _get_user_key(cfg)
        try:
            p = _clean_int(page, "page", minimum=1, maximum=_MAX_OFFSET)
            s = _clean_int(size, "size", minimum=1, maximum=_MAX_LIMIT)
            params: dict[str, Any] = {"page": p, "size": s, "withHidden": _bool_param(with_hidden)}
            if name.strip(): params["name"] = name.strip()
            if is_favorite is not None: params["isFavorite"] = _bool_param(is_favorite)
            if is_hidden is not None: params["isHidden"] = _bool_param(is_hidden)
            async with make_async_client(cfg.server, base_url=base_url, headers=headers(api_key), transport=transport) as client:
                resp = await client.get("/api/people", params=params); resp.raise_for_status(); body = resp.json()
                if not isinstance(body, dict) or not isinstance(body.get("people"), list): raise ValueError("unexpected Immich people response shape")
                people = [x for x in body["people"] if isinstance(x, dict)]; total = _int_or_none(body.get("total")); more = body.get("hasNextPage")
                has_more = more if isinstance(more, bool) else ((p - 1) * s + len(people) < total if total is not None else None)
                return format_json({"page": p, "size": s, "returned": len(people), "total": total, "has_more": has_more, "next_page": p + 1 if has_more else None, "hidden": _int_or_none(body.get("hidden")), "people": [_person_summary(x) for x in people]}, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing Immich people: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_READ)
    async def immich_person_get(person_id: str) -> str:
        """Read one recognized person (read-only)."""
        api_key = await _get_user_key(cfg)
        try:
            pid = _clean_id(person_id, "person_id")
            async with make_async_client(cfg.server, base_url=base_url, headers=headers(api_key), transport=transport) as client:
                resp = await client.get(f"/api/people/{quote(pid, safe='')}"); resp.raise_for_status(); body = resp.json()
                if not isinstance(body, dict): raise ValueError("unexpected Immich person response shape")
                return format_json({"person": _person_summary(body)}, max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Immich person: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_READ)
    async def immich_tags_list(limit: int = 100, offset: int = 0) -> str:
        """List tags in the logged-in user's library (read-only)."""
        api_key = await _get_user_key(cfg)
        try:
            page_limit = _clean_int(limit, "limit", minimum=1, maximum=_MAX_LIMIT)
            page_offset = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            async with make_async_client(cfg.server, base_url=base_url, headers=headers(api_key), transport=transport) as client:
                resp = await client.get("/api/tags"); resp.raise_for_status(); body = resp.json()
                if not isinstance(body, list): raise ValueError("unexpected Immich tags response shape")
                all_tags = [x for x in body if isinstance(x, dict)]
                tags = all_tags[page_offset:page_offset + page_limit]
                total = len(all_tags)
                has_more = page_offset + len(tags) < total
                return format_json({"count": len(tags), "total": total, "has_more": has_more, "next_offset": page_offset + len(tags) if has_more else None, "pagination_mode": "local", "tags": [_tag_summary(x) for x in tags]}, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing Immich tags: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_READ)
    async def immich_tag_assets(tag_id: str, size: int = 50, cursor: str = "") -> str:
        """List assets assigned to a tag (read-only)."""
        return await _metadata_assets("tag", tag_id, size, cursor)

    @mcp.tool(annotations=_READ)
    async def immich_album_get(album_id: str) -> str:
        """Read one of the logged-in user's Immich albums (read-only)."""
        api_key = await _get_user_key(cfg)
        try:
            aid = _clean_id(album_id, "album_id")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers(api_key),
                transport=transport,
            ) as client:
                resp = await client.get(f"/api/albums/{quote(aid, safe='')}")
                resp.raise_for_status()
                return format_json(
                    {"album": _album_summary(resp.json())}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error reading Immich album: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_READ)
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

    @mcp.tool(annotations=_CREATE)
    async def immich_album_create(
        album_name: str, description: str = "", asset_ids: list[str] | None = None
    ) -> str:
        """Create an Immich album, optionally with up to 100 initial asset IDs."""
        api_key = await _get_user_key(cfg)
        try:
            payload: dict[str, Any] = {"albumName": _clean_name(album_name)}
            if description:
                if len(description) > _MAX_DESCRIPTION:
                    raise ValueError(f"description exceeds {_MAX_DESCRIPTION} characters.")
                payload["description"] = description
            if asset_ids:
                payload["assetIds"] = _clean_ids(asset_ids)
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers(api_key),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/albums", json=payload)
                resp.raise_for_status()
                return format_json(
                    {"created": True, "album": _album_summary(resp.json())}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error creating Immich album: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_UPDATE)
    async def immich_album_update(
        album_id: str,
        album_name: str | None = None,
        description: str | None = None,
        clear_description: bool = False,
        is_activity_enabled: bool | None = None,
        order: str | None = None,
    ) -> str:
        """Update an Immich album; clear_description=true sends null, order: asc|desc."""
        api_key = await _get_user_key(cfg)
        try:
            aid = _clean_id(album_id, "album_id")
            if clear_description and description is not None:
                raise ValueError("Provide description or clear_description, not both.")
            payload: dict[str, Any] = {}
            if album_name is not None:
                payload["albumName"] = _clean_name(album_name)
            if description is not None:
                if len(description) > _MAX_DESCRIPTION:
                    raise ValueError(f"description exceeds {_MAX_DESCRIPTION} characters.")
                payload["description"] = description
            if clear_description:
                payload["description"] = None
            if is_activity_enabled is not None:
                payload["isActivityEnabled"] = is_activity_enabled
            if order is not None:
                sort_order = order.strip().lower()
                if sort_order not in _ORDERS:
                    raise ValueError("order must be asc or desc.")
                payload["order"] = sort_order
            if not payload:
                raise ValueError("Provide at least one field to update.")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers(api_key),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.patch(f"/api/albums/{quote(aid, safe='')}", json=payload)
                resp.raise_for_status()
                return format_json(
                    {"updated": True, "album": _album_summary(resp.json())}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error updating Immich album: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_DELETE)
    async def immich_album_delete(album_id: str) -> str:
        """Delete an Immich album (the assets themselves are kept)."""
        api_key = await _get_user_key(cfg)
        try:
            aid = _clean_id(album_id, "album_id")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers(api_key),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(f"/api/albums/{quote(aid, safe='')}")
                resp.raise_for_status()
                return format_json({"deleted": True, "id": aid}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting Immich album: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_MEMBERSHIP)
    async def immich_album_add_assets(album_id: str, asset_ids: list[str]) -> str:
        """Add up to 100 assets to an Immich album."""
        api_key = await _get_user_key(cfg)
        try:
            aid = _clean_id(album_id, "album_id")
            ids = _clean_ids(asset_ids)
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers(api_key),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.put(f"/api/albums/{quote(aid, safe='')}/assets", json={"ids": ids})
                resp.raise_for_status()
                return format_json(
                    _membership_results(aid, ids, resp.json()), max_chars=max_chars
                )
        except Exception as exc:
            return f"Error adding Immich album assets: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_MEMBERSHIP)
    async def immich_album_remove_assets(album_id: str, asset_ids: list[str]) -> str:
        """Remove up to 100 assets from an Immich album (assets stay in the library)."""
        api_key = await _get_user_key(cfg)
        try:
            aid = _clean_id(album_id, "album_id")
            ids = _clean_ids(asset_ids)
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers(api_key),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.request(
                    "DELETE",
                    f"/api/albums/{quote(aid, safe='')}/assets",
                    json={"ids": ids},
                )
                resp.raise_for_status()
                return format_json(
                    _membership_results(aid, ids, resp.json()), max_chars=max_chars
                )
        except Exception as exc:
            return f"Error removing Immich album assets: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_UPDATE)
    async def immich_asset_update(
        asset_id: str,
        description: str | None = None,
        clear_description: bool = False,
        is_favorite: bool | None = None,
        rating: int | None = None,
        latitude: float | None = None,
        longitude: float | None = None,
        visibility: str | None = None,
        date_time_original: str | None = None,
    ) -> str:
        """Update Immich asset metadata (description/favorite/rating/location/visibility/date)."""
        api_key = await _get_user_key(cfg)
        try:
            aid = _clean_id(asset_id, "asset_id")
            if clear_description and description is not None:
                raise ValueError("Provide description or clear_description, not both.")
            payload: dict[str, Any] = {}
            if description is not None:
                if len(description) > _MAX_DESCRIPTION:
                    raise ValueError(f"description exceeds {_MAX_DESCRIPTION} characters.")
                payload["description"] = description
            if clear_description:
                payload["description"] = None
            if is_favorite is not None:
                payload["isFavorite"] = is_favorite
            if rating is not None:
                if rating < -1 or rating > 5:
                    raise ValueError("rating must be between -1 and 5.")
                payload["rating"] = rating
            if latitude is not None:
                if latitude < -90 or latitude > 90:
                    raise ValueError("latitude must be between -90 and 90.")
                payload["latitude"] = latitude
            if longitude is not None:
                if longitude < -180 or longitude > 180:
                    raise ValueError("longitude must be between -180 and 180.")
                payload["longitude"] = longitude
            if visibility is not None:
                vis = visibility.strip().lower()
                if vis not in _VISIBILITIES:
                    raise ValueError("visibility must be archive, timeline, hidden, or locked.")
                payload["visibility"] = vis
            if date_time_original is not None:
                dt = date_time_original.strip()
                if not dt:
                    raise ValueError("date_time_original must not be empty.")
                if len(dt) > _MAX_DATE:
                    raise ValueError(f"date_time_original exceeds {_MAX_DATE} characters.")
                payload["dateTimeOriginal"] = dt
            if not payload:
                raise ValueError("Provide at least one field to update.")
            # Bulk update endpoint: stable across Immich versions and accepts one ID.
            payload["ids"] = [aid]
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers(api_key),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.put("/api/assets", json=payload)
                resp.raise_for_status()
                return format_json(
                    {"updated": True, "id": aid}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error updating Immich asset: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_TRASH)
    async def immich_asset_trash(asset_ids: list[str]) -> str:
        """Move up to 100 Immich assets to the trash (recoverable, no permanent purge)."""
        api_key = await _get_user_key(cfg)
        try:
            ids = _clean_ids(asset_ids)
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers(api_key),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.request("DELETE", "/api/assets", json={"ids": ids})
                resp.raise_for_status()
                return format_json(
                    {"trashed": True, "count": len(ids), "asset_ids": ids}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error trashing Immich assets: {sanitize_error(exc, (api_key,))}"

    return True
