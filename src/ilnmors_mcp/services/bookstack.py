"""BookStack adapter (per-user isolated): search, read, and content write operations.

Covers the deployed BookStack 26.09 API: search, books/chapters/pages, image
gallery, attachments, shelves and exports. Raw-byte transfers (image upload,
attachment upload/download, content export download) register kinds through the
shared transfer registry.
"""

from __future__ import annotations

import base64
import html
import json
import re
from collections.abc import AsyncIterator
from typing import Any
from urllib.parse import quote, unquote, urlsplit

import httpx
from mcp.types import ToolAnnotations

from .. import transfers
from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, RequestUser, require_user_email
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
_MAX_IMAGE_NAME = 180
_MAX_ATTACHMENT_NAME = 255
_MAX_LINK = 2_000
# Transfer route limits; the deployed instance's own upload limits still apply.
_IMAGE_TRANSFER_MAX_BYTES = 32 * 1024 * 1024
_ATTACHMENT_TRANSFER_MAX_BYTES = 64 * 1024 * 1024
# BookStack validates image files as jpeg, png, gif, webp or avif.
_IMAGE_MIME_TYPES = ("image/jpeg", "image/png", "image/gif", "image/webp", "image/avif")
_IMAGE_EXT_BY_TYPE = {
    "image/jpeg": ".jpg",
    "image/png": ".png",
    "image/gif": ".gif",
    "image/webp": ".webp",
    "image/avif": ".avif",
}
_EXPORT_ENTITIES = {"book": "books", "chapter": "chapters", "page": "pages"}
_EXPORT_FORMATS = {
    "markdown": ("text/markdown", "md"),
    "plaintext": ("text/plain", "txt"),
    "html": ("text/html", "html"),
    "pdf": ("application/pdf", "pdf"),
    "zip": ("application/zip", "zip"),
}
_EXPORT_TEXT_FORMATS = ("markdown", "plaintext")
# File attachments stream their JSON with the file content base64-encoded in
# place; this marker precedes the inline content.
_ATTACHMENT_CONTENT_MARKER = ',"content":"'
_ATTACHMENT_HEAD_LIMIT = 262_144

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


async def _resolve_tokens(cfg: AppConfig, email: str | None = None) -> tuple[str, str]:
    """Resolve the per-user BookStack token pair, for the current or a given user."""
    email = email or require_user_email(cfg.server.require_user_header)
    ucfg = await cfg.aget_user_service_cfg(email, "bookstack")
    token_id = resolve_secret(ucfg, "token_id") if ucfg else None
    token_secret = resolve_secret(ucfg, "token_secret") if ucfg else None
    if not token_id or not token_secret:
        raise PermissionDeniedError(f"BookStack is not configured for user {email}.")
    return token_id, token_secret


async def _get_user_tokens(cfg: AppConfig) -> tuple[str, str]:
    return await _resolve_tokens(cfg)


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


def _image_summary(image: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": image.get("id"),
        "name": image.get("name"),
        "url": image.get("url"),
        "type": image.get("type"),
        "uploaded_to": image.get("uploaded_to"),
        "updated_at": image.get("updated_at"),
    }


def _attachment_summary(attachment: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": attachment.get("id"),
        "name": attachment.get("name"),
        "extension": attachment.get("extension"),
        "uploaded_to": attachment.get("uploaded_to"),
        "external": attachment.get("external"),
        "updated_at": attachment.get("updated_at"),
    }


def _shelf_summary(shelf: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": shelf.get("id"),
        "name": shelf.get("name"),
        "slug": shelf.get("slug"),
        "description": shelf.get("description"),
        "updated_at": shelf.get("updated_at"),
    }


def _clean_export_format(value: str, *, text_only: bool) -> str:
    mode = value.strip().lower()
    allowed: tuple[str, ...] = _EXPORT_TEXT_FORMATS if text_only else tuple(_EXPORT_FORMATS)
    if mode not in allowed:
        raise ValueError(f"format must be one of: {', '.join(allowed)}.")
    return mode


class _AttachmentReader:
    """Single-pass reader over a streamed attachment JSON body.

    BookStack streams ``...,"content":"<file base64 or link text>"}`` for file
    and link attachments alike (only the content value differs). httpx forbids
    iterating a streamed response twice, so one iterator drives both the JSON
    head parsing and, for file attachments, the incremental base64 decode.
    """

    def __init__(self, resp: httpx.Response) -> None:
        self._resp = resp
        self._iterator = resp.aiter_bytes()
        self._marker_tail = b""
        self._pending = b""
        self._content_done = False
        self.head = b""
        self.found_content = False

    async def _next_chunk(self) -> bytes | None:
        try:
            return await self._iterator.__anext__()
        except StopAsyncIteration:
            return None

    async def read_head(self) -> None:
        """Consume the JSON head, stopping after the content marker."""
        marker = _ATTACHMENT_CONTENT_MARKER.encode("ascii")
        retain = len(marker) - 1
        head = bytearray()
        while True:
            chunk = await self._next_chunk()
            if chunk is None:
                self.head = bytes(head) + self._marker_tail
                return
            data = self._marker_tail + chunk
            index = data.find(marker)
            if index != -1:
                head.extend(data[: index + len(marker)])
                self._pending = data[index + len(marker) :]
                self.found_content = True
                self.head = bytes(head)
                return
            cut = len(data) - retain
            if cut > 0:
                head.extend(data[:cut])
                self._marker_tail = data[cut:]
            else:
                self._marker_tail = data
            if len(head) > _ATTACHMENT_HEAD_LIMIT:
                raise ValueError("unexpected BookStack attachment response shape")

    def meta(self) -> dict[str, Any]:
        """Parse the streamed attachment JSON head (content stripped) into a dict."""
        marker = _ATTACHMENT_CONTENT_MARKER.encode("ascii")
        raw = self.head[: -len(marker)] + b"}" if self.found_content else self.head
        try:
            parsed = json.loads(raw)
        except (ValueError, UnicodeDecodeError):
            raise ValueError("unexpected BookStack attachment response shape") from None
        if not isinstance(parsed, dict):
            raise ValueError("unexpected BookStack attachment response shape")
        return parsed

    async def content_pieces(self) -> AsyncIterator[bytes]:
        """Yield raw content bytes until the closing quote of the content string."""
        while not self._content_done:
            if self._pending:
                chunk, self._pending = self._pending, b""
            else:
                chunk = await self._next_chunk()
                if chunk is None:
                    break
            end = chunk.find(b'"')
            if end != -1:
                self._content_done = True
                chunk = chunk[:end]
            if chunk:
                yield chunk

    async def link(self) -> str:
        """Read the content string of a link attachment (after read_head)."""
        text = bytearray()
        async for piece in self.content_pieces():
            text.extend(piece)
        return text.decode("utf-8", errors="replace")

    async def decoded_content(self) -> AsyncIterator[bytes]:
        """Yield base64-decoded file content (after read_head, file attachments)."""
        leftover = b""
        async for piece in self.content_pieces():
            buffer = leftover + piece
            if b"=" in buffer:
                # Padding can only terminate the content, so the rest is final.
                yield base64.b64decode(buffer, validate=True)
                leftover = b""
            else:
                cut = len(buffer) - (len(buffer) % 4)
                if cut:
                    yield base64.b64decode(buffer[:cut], validate=True)
                    leftover = buffer[cut:]
        if leftover:
            yield base64.b64decode(leftover, validate=True)


async def _empty_chunks() -> AsyncIterator[bytes]:
    return
    yield  # pragma: no cover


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
    async def bookstack_page_get(page_id: int) -> str:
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
    async def bookstack_pages_find(slug: str = "", url: str = "", book_id: int = 0) -> str:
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
    async def bookstack_book_tree_get(book_id: int, max_pages: int = 100) -> str:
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
    async def bookstack_book_get(book_id: int) -> str:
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
    async def bookstack_chapter_get(chapter_id: int) -> str:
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
    async def bookstack_book_create(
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
    async def bookstack_book_update(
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
    async def bookstack_book_delete(book_id: int) -> str:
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
    async def bookstack_chapter_create(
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
    async def bookstack_chapter_update(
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
    async def bookstack_chapter_delete(chapter_id: int) -> str:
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
    async def bookstack_page_create(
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
    async def bookstack_page_update(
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
    async def bookstack_page_delete(page_id: int) -> str:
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

    # --- Image gallery -----------------------------------------------------

    @mcp.tool(annotations=_READ)
    async def bookstack_images_list(count: int = 25, offset: int = 0) -> str:
        """List BookStack gallery and drawio images visible to the logged-in user, with offset/count paging (read-only)."""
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
                resp = await client.get("/api/image-gallery", params=params)
                resp.raise_for_status()
                data, total, has_more, next_offset = _listing_meta(
                    resp.json(), page_offset
                )
                images = [_image_summary(i) for i in data if isinstance(i, dict)]
                return format_json(
                    {
                        "count": len(images),
                        "total": total,
                        "has_more": has_more,
                        "next_offset": next_offset,
                        "images": images,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing BookStack images: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_READ)
    async def bookstack_image_get(image_id: int) -> str:
        """Read a BookStack image's details, including embed content and thumbnail links (read-only)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            iid = _clean_id(image_id, "image_id")
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(
                    f"/api/image-gallery/{quote(str(iid), safe='')}"
                )
                resp.raise_for_status()
                image = resp.json()
                if not isinstance(image, dict):
                    raise ValueError("unexpected BookStack image response shape")
                thumbs = image.get("thumbs")
                content = image.get("content")
                return format_json(
                    {
                        "image": _image_summary(image),
                        "thumbs": thumbs if isinstance(thumbs, dict) else None,
                        "content": content if isinstance(content, dict) else None,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error reading BookStack image: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_UPDATE)
    async def bookstack_image_update(image_id: int, name: str) -> str:
        """Rename a BookStack gallery or drawio image (replacing the image file is upstream-only)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            iid = _clean_id(image_id, "image_id")
            cleaned = _clean_name(name, "name")
            if len(cleaned) > _MAX_IMAGE_NAME:
                raise ValueError(f"name exceeds {_MAX_IMAGE_NAME} characters.")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.put(
                    f"/api/image-gallery/{quote(str(iid), safe='')}",
                    json={"name": cleaned},
                )
                resp.raise_for_status()
                image = resp.json()
                if not isinstance(image, dict):
                    raise ValueError("unexpected BookStack image response shape")
                return format_json(
                    {"updated": True, "image": _image_summary(image)},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error updating BookStack image: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_DELETE)
    async def bookstack_image_delete(image_id: int) -> str:
        """Delete a BookStack gallery or drawio image (page content keeps its broken reference)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            iid = _clean_id(image_id, "image_id")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(
                    f"/api/image-gallery/{quote(str(iid), safe='')}"
                )
                resp.raise_for_status()
                return format_json({"deleted": True, "id": iid}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting BookStack image: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_READ)
    async def bookstack_image_transfer_info_get() -> str:
        """Return the raw-byte upload endpoint, parameters and limits for bookstack/image uploads (read-only)."""
        return transfers.transfer_info(
            "bookstack",
            "image",
            {
                "uploaded_to": "BookStack page id the image is attached to (required)",
                "type": "gallery or drawio (default gallery)",
                "name": "optional display name, max 180 characters",
            },
        )

    # --- Attachments -------------------------------------------------------

    @mcp.tool(annotations=_READ)
    async def bookstack_attachments_list(count: int = 25, offset: int = 0) -> str:
        """List BookStack attachments visible to the logged-in user, with offset/count paging (read-only)."""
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
                resp = await client.get("/api/attachments", params=params)
                resp.raise_for_status()
                data, total, has_more, next_offset = _listing_meta(
                    resp.json(), page_offset
                )
                attachments = [
                    _attachment_summary(a) for a in data if isinstance(a, dict)
                ]
                return format_json(
                    {
                        "count": len(attachments),
                        "total": total,
                        "has_more": has_more,
                        "next_offset": next_offset,
                        "attachments": attachments,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing BookStack attachments: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_READ)
    async def bookstack_attachment_get(attachment_id: int) -> str:
        """Read a BookStack attachment; link attachments return their link, file attachments point at the download transfer kind (read-only)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            aid = _clean_id(attachment_id, "attachment_id")
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                async with client.stream(
                    "GET", f"/api/attachments/{quote(str(aid), safe='')}"
                ) as resp:
                    resp.raise_for_status()
                    reader = _AttachmentReader(resp)
                    await reader.read_head()
                    meta = reader.meta()
                    if reader.found_content and meta.get("external"):
                        link = await reader.link()
                    elif not reader.found_content:
                        link = str(meta.get("content", ""))
                    else:
                        link = None
            result: dict[str, Any] = {
                "attachment": _attachment_summary(meta),
                "links": meta.get("links"),
            }
            if link is None:
                result["file_content"] = (
                    "file bytes are streamed via the bookstack/attachment "
                    "download transfer kind (GET, param id)"
                )
            else:
                result["external"] = True
                result["link"] = link
            return format_json(result, max_chars=max_chars)
        except Exception as exc:
            return f"Error reading BookStack attachment: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_CREATE)
    async def bookstack_attachment_create(
        name: str, uploaded_to: int, link: str
    ) -> str:
        """Create a BookStack link attachment on a page. File attachments are uploaded through the bookstack/attachment transfer kind instead."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            link_value = link.strip()
            if not link_value:
                raise ValueError(
                    "link is required; upload file attachments through the "
                    "bookstack/attachment transfer kind instead."
                )
            if len(link_value) > _MAX_LINK:
                raise ValueError(f"link exceeds {_MAX_LINK} characters.")
            parts = urlsplit(link_value)
            if parts.scheme.lower() not in ("http", "https") or not parts.hostname:
                raise ValueError("link must be an absolute http(s) URL.")
            payload: dict[str, Any] = {
                "name": _clean_name(name, "name"),
                "uploaded_to": _clean_id(uploaded_to, "uploaded_to"),
                "link": link_value,
            }
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/attachments", json=payload)
                resp.raise_for_status()
                attachment = resp.json()
                if not isinstance(attachment, dict):
                    raise ValueError("unexpected BookStack attachment response shape")
                return format_json(
                    {"created": True, "attachment": _attachment_summary(attachment)},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error creating BookStack attachment: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_UPDATE)
    async def bookstack_attachment_update(
        attachment_id: int,
        name: str | None = None,
        uploaded_to: int | None = None,
        link: str | None = None,
    ) -> str:
        """Update a BookStack attachment; uploaded_to moves it to another page (replacing the file is upstream-only)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            aid = _clean_id(attachment_id, "attachment_id")
            payload: dict[str, Any] = {}
            if name is not None:
                payload["name"] = _clean_name(name, "name")
            if uploaded_to is not None:
                payload["uploaded_to"] = _clean_id(uploaded_to, "uploaded_to")
            if link is not None:
                link_value = link.strip()
                if not link_value:
                    raise ValueError("link must not be empty when provided.")
                if len(link_value) > _MAX_LINK:
                    raise ValueError(f"link exceeds {_MAX_LINK} characters.")
                parts = urlsplit(link_value)
                if parts.scheme.lower() not in ("http", "https") or not parts.hostname:
                    raise ValueError("link must be an absolute http(s) URL.")
                payload["link"] = link_value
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
                    f"/api/attachments/{quote(str(aid), safe='')}", json=payload
                )
                resp.raise_for_status()
                attachment = resp.json()
                if not isinstance(attachment, dict):
                    raise ValueError("unexpected BookStack attachment response shape")
                return format_json(
                    {"updated": True, "attachment": _attachment_summary(attachment)},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error updating BookStack attachment: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_DELETE)
    async def bookstack_attachment_delete(attachment_id: int) -> str:
        """Delete a BookStack attachment and its stored file."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            aid = _clean_id(attachment_id, "attachment_id")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(
                    f"/api/attachments/{quote(str(aid), safe='')}"
                )
                resp.raise_for_status()
                return format_json({"deleted": True, "id": aid}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting BookStack attachment: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_READ)
    async def bookstack_attachment_transfer_info_get() -> str:
        """Return the raw-byte endpoints, parameters and limits for bookstack/attachment upload and download (read-only)."""
        return transfers.transfer_info(
            "bookstack",
            "attachment",
            {
                "uploaded_to": "BookStack page id the attachment is added to (required for upload)",
                "name": "optional attachment name, max 255 characters (default: filename)",
                "id": "attachment id (required for download)",
            },
        )

    # --- Shelves -----------------------------------------------------------

    @mcp.tool(annotations=_READ)
    async def bookstack_shelves_list(count: int = 25, offset: int = 0) -> str:
        """List BookStack shelves visible to the logged-in user, with offset/count paging (read-only)."""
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
                resp = await client.get("/api/shelves", params=params)
                resp.raise_for_status()
                data, total, has_more, next_offset = _listing_meta(
                    resp.json(), page_offset
                )
                shelves = [_shelf_summary(s) for s in data if isinstance(s, dict)]
                return format_json(
                    {
                        "count": len(shelves),
                        "total": total,
                        "has_more": has_more,
                        "next_offset": next_offset,
                        "shelves": shelves,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing BookStack shelves: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_READ)
    async def bookstack_shelf_get(shelf_id: int) -> str:
        """Read a BookStack shelf with its visible book list (read-only)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            sid = _clean_id(shelf_id, "shelf_id")
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(f"/api/shelves/{quote(str(sid), safe='')}")
                resp.raise_for_status()
                shelf = resp.json()
                if not isinstance(shelf, dict):
                    raise ValueError("unexpected BookStack shelf response shape")
                shelf_books = shelf.get("books")
                shelf_books = shelf_books if isinstance(shelf_books, list) else []
                return format_json(
                    {
                        "shelf": _shelf_summary(shelf),
                        "book_count": len(shelf_books),
                        "books": [
                            {"id": b.get("id"), "name": b.get("name"), "slug": b.get("slug")}
                            for b in shelf_books[:100]
                            if isinstance(b, dict)
                        ],
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error reading BookStack shelf: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_CREATE)
    async def bookstack_shelf_create(
        name: str,
        description: str = "",
        tags: list[str] | None = None,
        books: list[int] | None = None,
    ) -> str:
        """Create a BookStack shelf. Tags use "Name=Value" strings; books lists book IDs added in order."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            payload: dict[str, Any] = {"name": _clean_name(name)}
            if description:
                payload["description"] = _clean_text(description, "description", _MAX_DESCRIPTION)
            if tags:
                payload["tags"] = _parse_tags(tags)
            if books:
                payload["books"] = [_clean_id(b, "books entry") for b in books]
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/shelves", json=payload)
                resp.raise_for_status()
                return format_json(
                    {"created": True, "shelf": _shelf_summary(resp.json())},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error creating BookStack shelf: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_UPDATE)
    async def bookstack_shelf_update(
        shelf_id: int,
        name: str | None = None,
        description: str | None = None,
        tags: list[str] | None = None,
        books: list[int] | None = None,
    ) -> str:
        """Update a BookStack shelf; books replaces the shelf's book assignment (empty list clears it)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            sid = _clean_id(shelf_id, "shelf_id")
            payload: dict[str, Any] = {}
            if name is not None:
                payload["name"] = _clean_name(name)
            if description is not None:
                payload["description"] = _clean_text(description, "description", _MAX_DESCRIPTION)
            if tags is not None:
                payload["tags"] = _parse_tags(tags)
            if books is not None:
                payload["books"] = [_clean_id(b, "books entry") for b in books]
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
                    f"/api/shelves/{quote(str(sid), safe='')}", json=payload
                )
                resp.raise_for_status()
                return format_json(
                    {"updated": True, "shelf": _shelf_summary(resp.json())},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error updating BookStack shelf: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_DELETE)
    async def bookstack_shelf_delete(shelf_id: int) -> str:
        """Delete a BookStack shelf (its books are not deleted)."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            sid = _clean_id(shelf_id, "shelf_id")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(f"/api/shelves/{quote(str(sid), safe='')}")
                resp.raise_for_status()
                return format_json({"deleted": True, "id": sid}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting BookStack shelf: {sanitize_error(exc, (token_id, token_secret))}"

    # --- Exports -----------------------------------------------------------

    async def _export_text(entity: str, entity_id: int, fmt: str, offset: int) -> str:
        """Fetch one book/chapter/page export and return it in bounded text chunks."""
        token_id, token_secret = await _get_user_tokens(cfg)
        headers = {"Authorization": f"Token {token_id}:{token_secret}"}
        try:
            segment = _EXPORT_ENTITIES[entity]
            export_format = _clean_export_format(fmt, text_only=True)
            eid = _clean_id(entity_id, f"{entity}_id")
            start = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(
                    f"/api/{segment}/{quote(str(eid), safe='')}/export/{export_format}"
                )
                resp.raise_for_status()
                text = resp.text
            chunk = max(max_chars - 600, 500)
            piece = text[start : start + chunk]
            has_more = start + len(piece) < len(text)
            return format_json(
                {
                    "id": eid,
                    "type": entity,
                    "format": export_format,
                    "total_chars": len(text),
                    "offset": start,
                    "returned": len(piece),
                    "has_more": has_more,
                    "next_offset": start + len(piece) if has_more else None,
                    "text": piece,
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error exporting BookStack {entity}: {sanitize_error(exc, (token_id, token_secret))}"

    @mcp.tool(annotations=_READ)
    async def bookstack_book_export_get(
        book_id: int, format: str = "markdown", offset: int = 0
    ) -> str:
        """Read a BookStack book's export as markdown or plaintext, in bounded chunks; continue with next_offset (read-only)."""
        return await _export_text("book", book_id, format, offset)

    @mcp.tool(annotations=_READ)
    async def bookstack_chapter_export_get(
        chapter_id: int, format: str = "markdown", offset: int = 0
    ) -> str:
        """Read a BookStack chapter's export as markdown or plaintext, in bounded chunks; continue with next_offset (read-only)."""
        return await _export_text("chapter", chapter_id, format, offset)

    @mcp.tool(annotations=_READ)
    async def bookstack_page_export_get(
        page_id: int, format: str = "markdown", offset: int = 0
    ) -> str:
        """Read a BookStack page's export as markdown or plaintext, in bounded chunks; continue with next_offset (read-only)."""
        return await _export_text("page", page_id, format, offset)

    @mcp.tool(annotations=_READ)
    async def bookstack_export_transfer_info_get() -> str:
        """Return the raw-byte download endpoint, parameters and formats for bookstack/export downloads (read-only)."""
        return transfers.transfer_info(
            "bookstack",
            "export",
            {
                "type": "book, chapter or page (required)",
                "id": "numeric book/chapter/page id (required)",
                "format": "markdown, plaintext, html, pdf or zip (required)",
            },
        )

    # --- Raw-byte transfer kinds -------------------------------------------

    async def image_upload(
        handler_cfg: AppConfig,
        user: RequestUser,
        params: dict[str, str],
        filename: str | None,
        content_type: str,
        size: int,
        chunks: AsyncIterator[bytes],
    ) -> dict[str, Any]:
        """Multipart-upload spooled bytes to /api/image-gallery under the caller's token."""
        token_id, token_secret = await _resolve_tokens(handler_cfg, user.email)
        uploaded_to = _clean_id(int(params.get("uploaded_to") or 0), "uploaded_to")
        image_type = params.get("type", "gallery").strip().lower()
        if image_type not in ("gallery", "drawio"):
            raise ValueError("type must be 'gallery' or 'drawio'.")
        image_name = params.get("name", "").strip()
        if len(image_name) > _MAX_IMAGE_NAME:
            raise ValueError(f"name exceeds {_MAX_IMAGE_NAME} characters.")
        file_name = filename or ("image" + _IMAGE_EXT_BY_TYPE.get(content_type, ".png"))
        data = bytearray()
        async for chunk in chunks:
            data.extend(chunk)
        files = {"image": (file_name, bytes(data), content_type or "application/octet-stream")}
        form: dict[str, str] = {"uploaded_to": str(uploaded_to), "type": image_type}
        if image_name:
            form["name"] = image_name
        async with make_async_client(
            handler_cfg.server,
            base_url=base_url,
            headers={"Authorization": f"Token {token_id}:{token_secret}"},
            transport=transport,
        ) as client:
            resp = await client.post("/api/image-gallery", files=files, data=form)
            resp.raise_for_status()
            image = resp.json()
        if not isinstance(image, dict):
            raise ValueError("unexpected BookStack image response shape")
        return {"created": True, "image": _image_summary(image)}

    async def attachment_upload(
        handler_cfg: AppConfig,
        user: RequestUser,
        params: dict[str, str],
        filename: str | None,
        content_type: str,
        size: int,
        chunks: AsyncIterator[bytes],
    ) -> dict[str, Any]:
        """Multipart-upload spooled bytes to /api/attachments under the caller's token."""
        token_id, token_secret = await _resolve_tokens(handler_cfg, user.email)
        uploaded_to = _clean_id(int(params.get("uploaded_to") or 0), "uploaded_to")
        attachment_name = params.get("name", "").strip() or filename or ""
        if not attachment_name:
            raise ValueError("name is required when no filename is provided.")
        if len(attachment_name) > _MAX_ATTACHMENT_NAME:
            raise ValueError(f"name exceeds {_MAX_ATTACHMENT_NAME} characters.")
        data = bytearray()
        async for chunk in chunks:
            data.extend(chunk)
        files = {"file": (attachment_name, bytes(data), content_type or "application/octet-stream")}
        form: dict[str, str] = {"name": attachment_name, "uploaded_to": str(uploaded_to)}
        async with make_async_client(
            handler_cfg.server,
            base_url=base_url,
            headers={"Authorization": f"Token {token_id}:{token_secret}"},
            transport=transport,
        ) as client:
            resp = await client.post("/api/attachments", files=files, data=form)
            resp.raise_for_status()
            attachment = resp.json()
        if not isinstance(attachment, dict):
            raise ValueError("unexpected BookStack attachment response shape")
        return {"created": True, "attachment": _attachment_summary(attachment)}

    async def attachment_download(
        handler_cfg: AppConfig, user: RequestUser, params: dict[str, str]
    ) -> transfers.DownloadResponse:
        """Stream an attachment's stored file, decoding the upstream inline base64."""
        token_id, token_secret = await _resolve_tokens(handler_cfg, user.email)
        aid = _clean_id(int(params.get("id") or 0), "id")
        client = make_async_client(
            handler_cfg.server,
            base_url=base_url,
            headers={"Authorization": f"Token {token_id}:{token_secret}"},
            transport=transport,
        )
        try:
            resp = await client.send(
                client.build_request("GET", f"/api/attachments/{quote(str(aid), safe='')}"),
                stream=True,
            )
        except BaseException:
            await client.aclose()
            raise
        if resp.status_code != 200:
            await resp.aclose()
            await client.aclose()
            return transfers.DownloadResponse(chunks=_empty_chunks(), status=resp.status_code)
        try:
            reader = _AttachmentReader(resp)
            await reader.read_head()
            meta = reader.meta()
            if not reader.found_content or meta.get("external"):
                if reader.found_content:
                    # Consume (and thereby validate) the link text before failing.
                    await reader.link()
                raise ValueError(
                    "attachment is a link; there is no file content to download."
                )
        except BaseException:
            await resp.aclose()
            await client.aclose()
            raise

        async def chunks() -> AsyncIterator[bytes]:
            try:
                async for data in reader.decoded_content():
                    yield data
            finally:
                await resp.aclose()
                await client.aclose()

        name = str(meta.get("name") or "attachment")
        extension = str(meta.get("extension") or "bin").lstrip(".")
        return transfers.DownloadResponse(
            chunks=chunks(),
            content_type="application/octet-stream",
            filename=f"{name}.{extension}",
        )

    async def export_download(
        handler_cfg: AppConfig, user: RequestUser, params: dict[str, str]
    ) -> transfers.DownloadResponse:
        """Stream a book/chapter/page export (markdown, plaintext, html, pdf or zip)."""
        token_id, token_secret = await _resolve_tokens(handler_cfg, user.email)
        entity = params.get("type", "").strip().lower()
        if entity not in _EXPORT_ENTITIES:
            raise ValueError("type must be one of: book, chapter, page.")
        export_format = _clean_export_format(params.get("format", ""), text_only=False)
        eid = _clean_id(int(params.get("id") or 0), "id")
        content_type, extension = _EXPORT_FORMATS[export_format]
        client = make_async_client(
            handler_cfg.server,
            base_url=base_url,
            headers={"Authorization": f"Token {token_id}:{token_secret}"},
            transport=transport,
        )
        try:
            resp = await client.send(
                client.build_request(
                    "GET",
                    f"/api/{_EXPORT_ENTITIES[entity]}/{quote(str(eid), safe='')}/export/{export_format}",
                ),
                stream=True,
            )
        except BaseException:
            await client.aclose()
            raise
        if resp.status_code != 200:
            await resp.aclose()
            await client.aclose()
            return transfers.DownloadResponse(chunks=_empty_chunks(), status=resp.status_code)

        async def chunks() -> AsyncIterator[bytes]:
            try:
                async for data in resp.aiter_bytes():
                    yield data
            finally:
                await resp.aclose()
                await client.aclose()

        return transfers.DownloadResponse(
            chunks=chunks(),
            content_type=content_type,
            filename=f"{entity}-{eid}.{extension}",
        )

    transfers.register_upload(
        "bookstack",
        "image",
        image_upload,
        domain="knowledge",
        max_bytes=_IMAGE_TRANSFER_MAX_BYTES,
        content_types=_IMAGE_MIME_TYPES,
    )
    transfers.register_upload(
        "bookstack",
        "attachment",
        attachment_upload,
        domain="knowledge",
        max_bytes=_ATTACHMENT_TRANSFER_MAX_BYTES,
    )
    transfers.register_download("bookstack", "attachment", attachment_download, domain="knowledge")
    transfers.register_download("bookstack", "export", export_download, domain="knowledge")

    return True
