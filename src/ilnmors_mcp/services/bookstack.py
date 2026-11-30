"""BookStack adapter (per-user isolated): search, read, and content write operations."""

from __future__ import annotations

import html
import re
from typing import Any
from urllib.parse import quote, unquote, urlsplit

import httpx
from mcp.types import ToolAnnotations

from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error, truncate_text

_MAX_NAME = 255
_MAX_DESCRIPTION = 1_900
_MAX_CONTENT = 200_000
_MAX_TAGS = 20
_MAX_TAG_LEN = 128
_MAX_SLUG = 255
_MAX_URL = 2_048
_MAX_LIMIT = 50
_MAX_OFFSET = 1_000_000
_MAX_TREE_PAGES = 500
_LIST_LIMIT = 50

_READ = ToolAnnotations(
    readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True
)
_WRITE = dict(readOnlyHint=False, openWorldHint=True)
_CREATE = ToolAnnotations(**_WRITE, destructiveHint=False, idempotentHint=False)
_UPDATE = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=True)
_DELETE = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=True)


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


def _clean_id(value: int, label: str) -> int:
    try:
        cleaned = int(value)
    except (TypeError, ValueError):
        raise ValueError(f"{label} must be a positive integer.") from None
    if cleaned <= 0:
        raise ValueError(f"{label} must be a positive integer.")
    return cleaned


def _clean_name(value: str, label: str = "name") -> str:
    cleaned = value.strip()
    if not cleaned:
        raise ValueError(f"{label} is required.")
    if len(cleaned) > _MAX_NAME:
        raise ValueError(f"{label} exceeds {_MAX_NAME} characters.")
    return cleaned


def _clean_text(value: str, label: str, limit: int) -> str:
    if len(value) > limit:
        raise ValueError(f"{label} exceeds {limit} characters.")
    return value


def _parse_tags(tags: list[str]) -> list[dict[str, str]]:
    if len(tags) > _MAX_TAGS:
        raise ValueError(f"At most {_MAX_TAGS} tags are allowed.")
    parsed: list[dict[str, str]] = []
    for raw in tags:
        item = raw.strip()
        if not item:
            continue
        name, _, value = item.partition("=")
        name = name.strip()
        if not name:
            raise ValueError("Tag names must not be empty.")
        if len(name) > _MAX_TAG_LEN or len(value) > _MAX_TAG_LEN:
            raise ValueError(f"Tag names and values must be at most {_MAX_TAG_LEN} characters.")
        parsed.append({"name": name, "value": value.strip()})
    return parsed


def _content_field(content: str, fmt: str) -> dict[str, str]:
    mode = fmt.strip().lower()
    if mode not in ("markdown", "html"):
        raise ValueError("format must be 'markdown' or 'html'.")
    return {mode: _clean_text(content, "content", _MAX_CONTENT)}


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


def _clean_slug(value: str, label: str = "slug") -> str:
    cleaned = value.strip()
    if not cleaned:
        raise ValueError(f"{label} is required.")
    if len(cleaned) > _MAX_SLUG:
        raise ValueError(f"{label} exceeds {_MAX_SLUG} characters.")
    if cleaned in (".", "..") or any(
        ord(char) < 32 or char.isspace() or char in "/\\?#" for char in cleaned
    ):
        raise ValueError(f"{label} contains unsupported characters.")
    return cleaned


def _origin(parts) -> tuple[str, str, int]:
    scheme = parts.scheme.lower()
    host = (parts.hostname or "").lower()
    try:
        port = parts.port
    except ValueError:
        raise ValueError("url has an invalid port.") from None
    if port is None:
        port = 443 if scheme == "https" else 80
    return scheme, host, port


def _parse_page_url(value: str, base_url: str) -> tuple[str, str]:
    """Extract (book_slug, page_slug) from a same-origin BookStack page URL.

    The URL is parsed locally only; nothing is fetched from it.
    """
    raw = value.strip()
    if not raw:
        raise ValueError("url is required.")
    if len(raw) > _MAX_URL:
        raise ValueError(f"url exceeds {_MAX_URL} characters.")
    parts = urlsplit(raw)
    if parts.scheme.lower() not in ("http", "https"):
        raise ValueError("url must start with http:// or https://.")
    if parts.username or parts.password:
        raise ValueError("url must not contain credentials.")
    if _origin(parts) != _origin(urlsplit(base_url)):
        raise ValueError("url must be on the configured BookStack origin.")
    base_path = unquote(urlsplit(base_url).path).rstrip("/")
    path = unquote(parts.path)
    if base_path:
        if path != base_path and not path.startswith(f"{base_path}/"):
            raise ValueError("url must be under the configured BookStack base path.")
        path = path[len(base_path) :]
    segments = [segment for segment in path.split("/") if segment]
    if len(segments) != 4 or segments[0] != "books" or segments[2] != "page":
        raise ValueError("url must look like /books/{book-slug}/page/{page-slug}.")
    return (
        _clean_slug(segments[1], "book slug"),
        _clean_slug(segments[3], "page slug"),
    )


def _listing_meta(
    body: Any, offset: int
) -> tuple[list[Any], int | None, bool | None, int | None]:
    if not isinstance(body, dict) or not isinstance(body.get("data"), list):
        raise ValueError("unexpected BookStack list response shape")
    data = body["data"]
    raw_total = body.get("total")
    total = (
        raw_total
        if isinstance(raw_total, int) and not isinstance(raw_total, bool)
        else None
    )
    has_more = offset + len(data) < total if total is not None else None
    return data, total, has_more, offset + len(data) if has_more else None


def _page_text(page: dict[str, Any]) -> str:
    text = page.get("markdown") or html.unescape(
        re.sub(r"<[^>]+>", " ", str(page.get("html", "")))
    )
    return re.sub(r"\n{3,}", "\n\n", text).strip()


def _page_tree_entry(page: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": page.get("id"),
        "name": page.get("name"),
        "slug": page.get("slug"),
        "url": page.get("url"),
    }


def _book_summary(book: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": book.get("id"),
        "name": book.get("name"),
        "slug": book.get("slug"),
        "description": book.get("description"),
        "updated_at": book.get("updated_at"),
    }


def _chapter_summary(chapter: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": chapter.get("id"),
        "book_id": chapter.get("book_id"),
        "name": chapter.get("name"),
        "slug": chapter.get("slug"),
        "description": chapter.get("description"),
        "priority": chapter.get("priority"),
        "updated_at": chapter.get("updated_at"),
    }


def _page_summary(page: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": page.get("id"),
        "book_id": page.get("book_id"),
        "chapter_id": page.get("chapter_id"),
        "name": page.get("name"),
        "slug": page.get("slug"),
        "priority": page.get("priority"),
        "draft": page.get("draft"),
        "updated_at": page.get("updated_at"),
    }


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("bookstack")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    @mcp.tool(annotations=_READ)
    async def bookstack_search(query: str, count: int = 10, page: int = 1) -> str:
        """Search BookStack books, chapters, and pages; page is the 1-based result page (read-only)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            page_count = _clean_int(count, "count", minimum=1, maximum=25)
            page_number = _clean_int(page, "page", minimum=1, maximum=_MAX_OFFSET)
            params: dict[str, Any] = {"query": query, "count": page_count}
            if page_number > 1:
                params["page"] = page_number
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get("/api/search", params=params)
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, dict) or not isinstance(body.get("data"), list):
                    raise ValueError("unexpected BookStack search response shape")
                items = [
                    {
                        "id": x.get("id"),
                        "type": x.get("type"),
                        "name": x.get("name"),
                        "url": x.get("url"),
                        "preview": (x.get("preview_html") or {}).get("content")
                        if isinstance(x.get("preview_html"), dict)
                        else None,
                    }
                    for x in body["data"]
                    if isinstance(x, dict)
                ]
                raw_total = body.get("total")
                total = (
                    raw_total
                    if isinstance(raw_total, int) and not isinstance(raw_total, bool)
                    else None
                )
                seen_before = (page_number - 1) * page_count
                has_more = (
                    seen_before + len(items) < total if total is not None else None
                )
                return format_json(
                    {
                        "query": query,
                        "count": len(items),
                        "total": total,
                        "has_more": has_more,
                        "next_page": page_number + 1 if has_more else None,
                        "results": items,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error searching BookStack: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_READ)
    async def bookstack_get_page(page_id: int) -> str:
        """Read a BookStack page visible to the logged-in user by numeric ID (read-only)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            pid = _clean_id(page_id, "page_id")
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(f"/api/pages/{quote(str(pid), safe='')}")
                resp.raise_for_status()
                page = resp.json()
                if not isinstance(page, dict):
                    raise ValueError("unexpected BookStack page response shape")
                return format_json(
                    {
                        "id": page.get("id"),
                        "name": page.get("name"),
                        "updated_at": page.get("updated_at"),
                        "content": truncate_text(
                            _page_text(page), max_chars=max_chars - 500
                        ),
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error reading BookStack page: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_READ)
    async def bookstack_page_find(slug: str = "", url: str = "", book_id: int = 0) -> str:
        """Read a page by slug or by a same-origin BookStack page URL; provide exactly one of slug/url (read-only)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            has_slug = bool(slug.strip())
            has_url = bool(url.strip())
            if has_slug == has_url:
                raise ValueError("Provide exactly one of slug or url.")
            if has_url and book_id:
                raise ValueError("book_id cannot be combined with url.")
            page_slug: str
            book_slug = ""
            if has_url:
                book_slug, page_slug = _parse_page_url(url, base_url)
            else:
                page_slug = _clean_slug(slug, "slug")
            params: dict[str, Any] = {"filter[slug]": page_slug, "count": 2}
            resolved_book_id: int | None = None
            if book_id:
                resolved_book_id = _clean_id(book_id, "book_id")
                params["filter[book_id]"] = resolved_book_id
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                if book_slug:
                    book_resp = await client.get(
                        "/api/books",
                        params={"filter[slug]": book_slug, "count": 2},
                    )
                    book_resp.raise_for_status()
                    books, _, _, _ = _listing_meta(book_resp.json(), 0)
                    if not books:
                        return format_json(
                            {
                                "found": False,
                                "reason": "no visible book with that slug",
                                "book_slug": book_slug,
                                "page_slug": page_slug,
                            },
                            max_chars=max_chars,
                        )
                    if len(books) > 1:
                        return format_json(
                            {
                                "found": False,
                                "ambiguous": True,
                                "reason": "multiple books share that slug",
                                "book_slug": book_slug,
                            },
                            max_chars=max_chars,
                        )
                    resolved_book_id = _clean_id(books[0].get("id"), "book_id")
                    params["filter[book_id]"] = resolved_book_id
                page_resp = await client.get("/api/pages", params=params)
                page_resp.raise_for_status()
                pages, _, _, _ = _listing_meta(page_resp.json(), 0)
                if not pages:
                    return format_json(
                        {
                            "found": False,
                            "reason": "no visible page with that slug",
                            "book_id": resolved_book_id,
                            "page_slug": page_slug,
                        },
                        max_chars=max_chars,
                    )
                if len(pages) > 1:
                    return format_json(
                        {
                            "found": False,
                            "ambiguous": True,
                            "reason": "multiple pages share that slug; pass book_id",
                            "matches": [
                                _page_summary(page)
                                for page in pages[:2]
                                if isinstance(page, dict)
                            ],
                        },
                        max_chars=max_chars,
                    )
                page_id = _clean_id(pages[0].get("id"), "page_id")
                detail_resp = await client.get(
                    f"/api/pages/{quote(str(page_id), safe='')}"
                )
                detail_resp.raise_for_status()
                page = detail_resp.json()
                if not isinstance(page, dict):
                    raise ValueError("unexpected BookStack page response shape")
                return format_json(
                    {
                        "found": True,
                        "id": page.get("id"),
                        "name": page.get("name"),
                        "slug": page.get("slug"),
                        "book_id": page.get("book_id"),
                        "chapter_id": page.get("chapter_id"),
                        "updated_at": page.get("updated_at"),
                        "content": truncate_text(
                            _page_text(page), max_chars=max_chars - 500
                        ),
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error finding BookStack page: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_READ)
    async def bookstack_book_tree(book_id: int, max_pages: int = 100) -> str:
        """Read a book's full chapter/page tree, bounded by max_pages (read-only)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            bid = _clean_id(book_id, "book_id")
            page_budget = _clean_int(
                max_pages, "max_pages", minimum=1, maximum=_MAX_TREE_PAGES
            )
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(f"/api/books/{quote(str(bid), safe='')}")
                resp.raise_for_status()
                book = resp.json()
            if not isinstance(book, dict) or not isinstance(book.get("contents"), list):
                raise ValueError("unexpected BookStack book response shape")
            remaining = page_budget
            total_pages = 0
            returned_pages = 0
            chapters: list[dict[str, Any]] = []
            loose_pages: list[dict[str, Any]] = []
            for item in book["contents"]:
                if not isinstance(item, dict):
                    continue
                if item.get("type") == "chapter":
                    pages = item.get("pages")
                    pages = pages if isinstance(pages, list) else []
                    total_pages += len(pages)
                    shown = []
                    for page in pages:
                        if not isinstance(page, dict) or remaining <= 0:
                            continue
                        shown.append(_page_tree_entry(page))
                        remaining -= 1
                        returned_pages += 1
                    chapters.append(
                        {
                            "id": item.get("id"),
                            "name": item.get("name"),
                            "slug": item.get("slug"),
                            "url": item.get("url"),
                            "page_count": len(pages),
                            "pages": shown,
                            "pages_omitted": len(pages) - len(shown),
                        }
                    )
                else:
                    total_pages += 1
                    if remaining > 0:
                        loose_pages.append(_page_tree_entry(item))
                        remaining -= 1
                        returned_pages += 1
            return format_json(
                {
                    "book": _book_summary(book),
                    "chapter_count": len(chapters),
                    "total_pages": total_pages,
                    "returned_pages": returned_pages,
                    "has_more": total_pages > returned_pages,
                    "truncated": total_pages > returned_pages,
                    "chapters": chapters,
                    "pages": loose_pages,
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error reading BookStack book tree: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_READ)
    async def bookstack_books_list(count: int = 25, offset: int = 0) -> str:
        """List BookStack books visible to the logged-in user with offset/count paging (read-only)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            limit = _clean_int(count, "count", minimum=1, maximum=_MAX_LIMIT)
            page_offset = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            params: dict[str, Any] = {"count": limit}
            if page_offset:
                params["offset"] = page_offset
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get("/api/books", params=params)
                resp.raise_for_status()
                data, total, has_more, next_offset = _listing_meta(
                    resp.json(), page_offset
                )
                books = [_book_summary(b) for b in data if isinstance(b, dict)]
                return format_json(
                    {
                        "count": len(books),
                        "total": total,
                        "has_more": has_more,
                        "next_offset": next_offset,
                        "books": books,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing BookStack books: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_READ)
    async def bookstack_books_get(book_id: int) -> str:
        """Read a BookStack book and its top-level contents (read-only)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            bid = _clean_id(book_id, "book_id")
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(f"/api/books/{quote(str(bid), safe='')}")
                resp.raise_for_status()
                book = resp.json()
                contents = []
                for item in (book.get("contents") or [])[:50]:
                    entry = {
                        "type": item.get("type"),
                        "id": item.get("id"),
                        "name": item.get("name"),
                        "slug": item.get("slug"),
                    }
                    if item.get("type") == "chapter":
                        entry["pages"] = [
                            {"id": p.get("id"), "name": p.get("name"), "slug": p.get("slug")}
                            for p in (item.get("pages") or [])[:50]
                        ]
                    contents.append(entry)
                return format_json(
                    {"book": _book_summary(book), "contents": contents}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error reading BookStack book: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_READ)
    async def bookstack_chapters_list(
        book_id: int = 0, count: int = 25, offset: int = 0
    ) -> str:
        """List BookStack chapters, optionally scoped to one book, with offset/count paging (read-only)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            limit = _clean_int(count, "count", minimum=1, maximum=_MAX_LIMIT)
            page_offset = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            params: dict[str, Any] = {"count": limit}
            if book_id:
                params["filter[book_id]"] = _clean_id(book_id, "book_id")
            if page_offset:
                params["offset"] = page_offset
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get("/api/chapters", params=params)
                resp.raise_for_status()
                data, total, has_more, next_offset = _listing_meta(
                    resp.json(), page_offset
                )
                chapters = [
                    _chapter_summary(c) for c in data if isinstance(c, dict)
                ]
                return format_json(
                    {
                        "count": len(chapters),
                        "total": total,
                        "has_more": has_more,
                        "next_offset": next_offset,
                        "chapters": chapters,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing BookStack chapters: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_READ)
    async def bookstack_chapters_get(chapter_id: int) -> str:
        """Read a BookStack chapter and its page list (read-only)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            cid = _clean_id(chapter_id, "chapter_id")
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(f"/api/chapters/{quote(str(cid), safe='')}")
                resp.raise_for_status()
                chapter = resp.json()
                if not isinstance(chapter, dict):
                    raise ValueError("unexpected BookStack chapter response shape")
                pages = [
                    {"id": p.get("id"), "name": p.get("name"), "slug": p.get("slug")}
                    for p in (chapter.get("pages") or [])[:50]
                    if isinstance(p, dict)
                ]
                return format_json(
                    {
                        "chapter": _chapter_summary(chapter),
                        "page_count": len(chapter.get("pages") or []),
                        "pages": pages,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error reading BookStack chapter: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_READ)
    async def bookstack_pages_list(
        book_id: int = 0, chapter_id: int = 0, count: int = 25, offset: int = 0
    ) -> str:
        """List BookStack pages, optionally scoped to a book or chapter, with offset/count paging (read-only)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            limit = _clean_int(count, "count", minimum=1, maximum=_MAX_LIMIT)
            page_offset = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            params: dict[str, Any] = {"count": limit}
            if book_id:
                params["filter[book_id]"] = _clean_id(book_id, "book_id")
            if chapter_id:
                params["filter[chapter_id]"] = _clean_id(chapter_id, "chapter_id")
            if page_offset:
                params["offset"] = page_offset
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get("/api/pages", params=params)
                resp.raise_for_status()
                data, total, has_more, next_offset = _listing_meta(
                    resp.json(), page_offset
                )
                pages = [_page_summary(p) for p in data if isinstance(p, dict)]
                return format_json(
                    {
                        "count": len(pages),
                        "total": total,
                        "has_more": has_more,
                        "next_offset": next_offset,
                        "pages": pages,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing BookStack pages: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_CREATE)
    async def bookstack_books_create(
        name: str, description: str = "", tags: list[str] | None = None
    ) -> str:
        """Create a BookStack book. Tags use "Name=Value" or "Name" strings."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            payload: dict[str, Any] = {"name": _clean_name(name)}
            if description:
                payload["description"] = _clean_text(description, "description", _MAX_DESCRIPTION)
            if tags:
                payload["tags"] = _parse_tags(tags)
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/books", json=payload)
                resp.raise_for_status()
                return format_json(
                    {"created": True, "book": _book_summary(resp.json())}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error creating BookStack book: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_UPDATE)
    async def bookstack_books_update(
        book_id: int,
        name: str | None = None,
        description: str | None = None,
        tags: list[str] | None = None,
    ) -> str:
        """Update a BookStack book; omitted fields are unchanged, description="" clears it."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            bid = _clean_id(book_id, "book_id")
            payload: dict[str, Any] = {}
            if name is not None:
                payload["name"] = _clean_name(name)
            if description is not None:
                payload["description"] = _clean_text(description, "description", _MAX_DESCRIPTION)
            if tags is not None:
                payload["tags"] = _parse_tags(tags)
            if not payload:
                raise ValueError("Provide at least one field to update.")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.put(f"/api/books/{quote(str(bid), safe='')}", json=payload)
                resp.raise_for_status()
                return format_json(
                    {"updated": True, "book": _book_summary(resp.json())}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error updating BookStack book: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_DELETE)
    async def bookstack_books_delete(book_id: int) -> str:
        """Delete a BookStack book (moves it to the recycle bin)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            bid = _clean_id(book_id, "book_id")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(f"/api/books/{quote(str(bid), safe='')}")
                resp.raise_for_status()
                return format_json({"deleted": True, "id": bid}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting BookStack book: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_CREATE)
    async def bookstack_chapters_create(
        book_id: int,
        name: str,
        description: str = "",
        priority: int | None = None,
        tags: list[str] | None = None,
    ) -> str:
        """Create a BookStack chapter inside a book."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            payload: dict[str, Any] = {
                "book_id": _clean_id(book_id, "book_id"),
                "name": _clean_name(name),
            }
            if description:
                payload["description"] = _clean_text(description, "description", _MAX_DESCRIPTION)
            if priority is not None:
                payload["priority"] = int(priority)
            if tags:
                payload["tags"] = _parse_tags(tags)
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/chapters", json=payload)
                resp.raise_for_status()
                return format_json(
                    {"created": True, "chapter": _chapter_summary(resp.json())},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error creating BookStack chapter: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_UPDATE)
    async def bookstack_chapters_update(
        chapter_id: int,
        book_id: int | None = None,
        name: str | None = None,
        description: str | None = None,
        priority: int | None = None,
        tags: list[str] | None = None,
    ) -> str:
        """Update a BookStack chapter; book_id moves it, description="" clears it."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            cid = _clean_id(chapter_id, "chapter_id")
            payload: dict[str, Any] = {}
            if book_id is not None:
                payload["book_id"] = _clean_id(book_id, "book_id")
            if name is not None:
                payload["name"] = _clean_name(name)
            if description is not None:
                payload["description"] = _clean_text(description, "description", _MAX_DESCRIPTION)
            if priority is not None:
                payload["priority"] = int(priority)
            if tags is not None:
                payload["tags"] = _parse_tags(tags)
            if not payload:
                raise ValueError("Provide at least one field to update.")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.put(
                    f"/api/chapters/{quote(str(cid), safe='')}", json=payload
                )
                resp.raise_for_status()
                return format_json(
                    {"updated": True, "chapter": _chapter_summary(resp.json())},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error updating BookStack chapter: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_DELETE)
    async def bookstack_chapters_delete(chapter_id: int) -> str:
        """Delete a BookStack chapter (moves it to the recycle bin)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            cid = _clean_id(chapter_id, "chapter_id")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(f"/api/chapters/{quote(str(cid), safe='')}")
                resp.raise_for_status()
                return format_json({"deleted": True, "id": cid}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting BookStack chapter: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_CREATE)
    async def bookstack_pages_create(
        name: str,
        content: str,
        book_id: int = 0,
        chapter_id: int = 0,
        format: str = "markdown",
        priority: int | None = None,
        tags: list[str] | None = None,
    ) -> str:
        """Create a BookStack page in a book or chapter. format: markdown|html."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            payload: dict[str, Any] = {"name": _clean_name(name)}
            payload.update(_content_field(content, format))
            if chapter_id and book_id:
                raise ValueError("Provide book_id or chapter_id, not both.")
            if chapter_id:
                payload["chapter_id"] = _clean_id(chapter_id, "chapter_id")
            elif book_id:
                payload["book_id"] = _clean_id(book_id, "book_id")
            else:
                raise ValueError("Provide book_id or chapter_id.")
            if priority is not None:
                payload["priority"] = int(priority)
            if tags:
                payload["tags"] = _parse_tags(tags)
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/pages", json=payload)
                resp.raise_for_status()
                return format_json(
                    {"created": True, "page": _page_summary(resp.json())}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error creating BookStack page: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_UPDATE)
    async def bookstack_pages_update(
        page_id: int,
        name: str | None = None,
        content: str | None = None,
        format: str = "markdown",
        book_id: int | None = None,
        chapter_id: int | None = None,
        priority: int | None = None,
        tags: list[str] | None = None,
    ) -> str:
        """Update a BookStack page; book_id/chapter_id move it, content replaces the body."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            pid = _clean_id(page_id, "page_id")
            payload: dict[str, Any] = {}
            if name is not None:
                payload["name"] = _clean_name(name)
            if content is not None:
                payload.update(_content_field(content, format))
            if book_id is not None and chapter_id is not None:
                raise ValueError("Provide book_id or chapter_id, not both.")
            if book_id is not None:
                payload["book_id"] = _clean_id(book_id, "book_id")
            if chapter_id is not None:
                payload["chapter_id"] = _clean_id(chapter_id, "chapter_id")
            if priority is not None:
                payload["priority"] = int(priority)
            if tags is not None:
                payload["tags"] = _parse_tags(tags)
            if not payload:
                raise ValueError("Provide at least one field to update.")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.put(f"/api/pages/{quote(str(pid), safe='')}", json=payload)
                resp.raise_for_status()
                return format_json(
                    {"updated": True, "page": _page_summary(resp.json())}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error updating BookStack page: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_DELETE)
    async def bookstack_pages_delete(page_id: int) -> str:
        """Delete a BookStack page (moves it to the recycle bin)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            pid = _clean_id(page_id, "page_id")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(f"/api/pages/{quote(str(pid), safe='')}")
                resp.raise_for_status()
                return format_json({"deleted": True, "id": pid}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting BookStack page: {sanitize_error(exc, (token_id, token_secret))}"

    return True
