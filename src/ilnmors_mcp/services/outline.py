"""Outline adapter (per-user isolated): collections and documents, read and write."""

from __future__ import annotations

import re
import secrets
from typing import Any

import httpx
from mcp.types import ToolAnnotations

from .. import transfers
from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error, truncate_text

_MAX_TITLE = 100
_MAX_TEXT = 200_000
_MAX_DESCRIPTION = 4_000
_MAX_LIMIT = 100
_MAX_OFFSET = 1_000_000
_COLLECTION_PERMISSIONS = frozenset({"read", "read_write"})
_MAX_TEXT_CHUNK = 20_000
_BLOCK_NODES = frozenset({"doc", "bullet_list", "ordered_list", "list_item", "blockquote"})
_ATTACHMENT_MAX_BYTES = 100 * 1024 * 1024
_IMPORT_MAX_BYTES = 100 * 1024 * 1024
_DOCX = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
_IMPORT_CONTENT_TYPES = (
    "text/markdown", "text/x-markdown", "text/plain", "text/html", _DOCX, "application/octet-stream",
)
_IMPORT_EXTENSIONS = {
    ".md": "text/markdown", ".markdown": "text/markdown", ".txt": "text/plain",
    ".html": "text/html", ".htm": "text/html", ".docx": _DOCX,
}

_READ = ToolAnnotations(
    readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True
)
_WRITE = dict(readOnlyHint=False, openWorldHint=True)
_CREATE = ToolAnnotations(**_WRITE, destructiveHint=False, idempotentHint=False)
_UPDATE = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=True)
_DELETE = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=True)
_STATE = ToolAnnotations(**_WRITE, destructiveHint=False, idempotentHint=True)


def is_enabled(cfg: AppConfig) -> bool:
    scfg = cfg.service_cfg("outline")
    return bool(scfg.get("base_url")) and cfg.has_any_user_for("outline", "token")


async def _get_user_token(cfg: AppConfig) -> str:
    email = require_user_email(cfg.server.require_user_header)
    ucfg = await cfg.aget_user_service_cfg(email, "outline")
    token = resolve_secret(ucfg, "token") if ucfg else None
    if not token:
        raise PermissionDeniedError(f"Outline is not configured for user {email}.")
    return token


def _clean_id(value: str, label: str) -> str:
    cleaned = value.strip()
    if not cleaned:
        raise ValueError(f"{label} is required.")
    return cleaned


def _clean_text(value: str, label: str, limit: int, *, required: bool = False) -> str:
    if required and not value.strip():
        raise ValueError(f"{label} is required.")
    if len(value) > limit:
        raise ValueError(f"{label} exceeds {limit} characters.")
    return value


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
) -> dict[str, Any]:
    """Use Outline's authoritative pagination total; never invent a total."""
    pagination = body.get("pagination")
    total: int | None = None
    if isinstance(pagination, dict):
        raw_total = pagination.get("total")
        if isinstance(raw_total, int) and not isinstance(raw_total, bool):
            total = raw_total
    has_more = offset + returned < total if total is not None else None
    return {
        "total": total,
        "has_more": has_more,
        "next_offset": offset + returned if has_more else None,
    }


def _document_summary(doc: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": doc.get("id"),
        "title": doc.get("title"),
        "collectionId": doc.get("collectionId"),
        "parentDocumentId": doc.get("parentDocumentId"),
        "publishedAt": doc.get("publishedAt"),
        "updatedAt": doc.get("updatedAt"),
        "url": doc.get("url"),
    }


def _collection_summary(col: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": col.get("id"),
        "name": col.get("name"),
        "description": col.get("description"),
        "permission": col.get("permission"),
        "sharing": col.get("sharing"),
        "url": col.get("url"),
    }


def _page_meta(body: dict[str, Any], offset: int, returned: int, limit: int) -> dict[str, Any]:
    """Authoritative total when Outline sends one; otherwise a full page implies more."""
    meta = _pagination_meta(body, offset, returned)
    if meta["total"] is None:
        more = returned >= limit
        meta = {"total": None, "has_more": more, "next_offset": offset + returned if more else None}
    return meta


def _text_chunk(text: str, start: int, size: int) -> dict[str, Any]:
    piece = text[start : start + size]
    end = start + len(piece)
    more = end < len(text)
    return {
        "total_chars": len(text),
        "offset": start,
        "chunk_size": len(piece),
        "text": piece,
        "has_more": more,
        "next_offset": end if more else None,
    }


def _user_name(user: Any) -> str | None:
    return user.get("name") if isinstance(user, dict) else None


def _revision_summary(rev: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": rev.get("id"),
        "documentId": rev.get("documentId"),
        "title": rev.get("title"),
        "name": rev.get("name"),
        "createdAt": rev.get("createdAt"),
        "createdBy": _user_name(rev.get("createdBy")),
        "createdById": rev.get("createdById"),
    }


def _prosemirror_text(node: Any) -> str:
    """Flatten a ProseMirror JSON document into plain text (paragraphs on new lines)."""
    if not isinstance(node, dict):
        return ""
    if node.get("type") == "text":
        return str(node.get("text") or "")
    if node.get("type") == "mention":
        attrs = node.get("attrs")
        label = attrs.get("label") if isinstance(attrs, dict) else None
        return f"@{label}" if label else ""
    parts = [_prosemirror_text(child) for child in node.get("content") or []]
    joiner = "\n" if node.get("type") in _BLOCK_NODES else ""
    return joiner.join(p for p in parts if p)


def _comment_summary(com: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": com.get("id"),
        "documentId": com.get("documentId"),
        "parentCommentId": com.get("parentCommentId"),
        "text": _prosemirror_text(com.get("data")),
        "createdBy": _user_name(com.get("createdBy")),
        "createdById": com.get("createdById"),
        "resolvedAt": com.get("resolvedAt"),
        "createdAt": com.get("createdAt"),
        "updatedAt": com.get("updatedAt"),
    }


def _share_summary(share: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": share.get("id"),
        "documentId": share.get("documentId"),
        "collectionId": share.get("collectionId"),
        "sourceTitle": share.get("sourceTitle"),
        "published": share.get("published"),
        "includeChildDocuments": share.get("includeChildDocuments"),
        "url": share.get("url"),
        "urlId": share.get("urlId"),
        "expiresAt": share.get("expiresAt"),
        "updatedAt": share.get("updatedAt"),
    }


def _template_summary(tpl: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": tpl.get("id"),
        "title": tpl.get("title"),
        "collectionId": tpl.get("collectionId"),
        "publishedAt": tpl.get("publishedAt"),
        "updatedAt": tpl.get("updatedAt"),
        "url": tpl.get("url"),
    }


def _upload_name(filename: str | None) -> str:
    if not filename:
        raise ValueError("An upload filename is required (X-File-Name header or filename query param).")
    name = filename.replace("\\", "/").rsplit("/", 1)[-1].strip()
    if not name or any(ord(ch) < 0x20 or ch == "\x7f" for ch in name):
        raise ValueError("An upload filename with a visible stem is required.")
    return name.replace('"', "'")[:255]


def _import_content_type(name: str, content_type: str) -> str:
    if content_type != "application/octet-stream":
        return content_type
    ext = "." + name.rsplit(".", 1)[-1].lower() if "." in name else ""
    mapped = _IMPORT_EXTENSIONS.get(ext)
    if mapped is None:
        raise ValueError("Import supports .md, .txt, .html and .docx files.")
    return mapped


def _attachment_markdown(name: str, content_type: str, url: str) -> str:
    label = name.replace("[", "(").replace("]", ")")
    prefix = "!" if content_type.lower().startswith("image/") else ""
    return f"{prefix}[{label}]({url})"


def _same_origin(left: httpx.URL, right: httpx.URL) -> bool:
    return (left.scheme, left.host, left.port) == (right.scheme, right.host, right.port)


def _multipart_body(
    fields: list[tuple[str, str]], name: str, content_type: str, size: int, chunks: Any
) -> tuple[Any, int, str]:
    """Stream a multipart form with an exact Content-Length (S3 POST needs one)."""
    boundary = secrets.token_hex(16)
    head = b""
    for key, value in fields:
        if any(ord(ch) < 0x20 or ch in '"\x7f' for ch in key) or any(
            ord(ch) < 0x20 and ch != "\t" for ch in value
        ):
            raise ValueError("invalid multipart form field from Outline.")
        head += f'--{boundary}\r\nContent-Disposition: form-data; name="{key}"\r\n\r\n{value}\r\n'.encode()
    head += (
        f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="{name}"\r\n'
        f"Content-Type: {content_type}\r\n\r\n"
    ).encode()
    tail = f"\r\n--{boundary}--\r\n".encode()

    async def body() -> Any:
        yield head
        async for chunk in chunks:
            if chunk:
                yield chunk
        yield tail

    return body(), len(head) + size + len(tail), f"multipart/form-data; boundary={boundary}"


async def _no_bytes() -> Any:
    if False:
        yield b""


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("outline")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    @mcp.tool(annotations=_READ)
    async def outline_collections_list() -> str:
        """List Outline wiki collections visible to the logged-in user (read-only)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Content-Type": "application/json"}
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.post("/api/collections.list", json={"limit": 50})
                resp.raise_for_status()
                cols = [
                    {"id": c.get("id"), "name": c.get("name"), "description": c.get("description")}
                    for c in resp.json().get("data", [])
                ]
                return format_json({"count": len(cols), "collections": cols}, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing Outline collections: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def outline_collection_get(collection_id: str) -> str:
        """Read one Outline collection visible to the logged-in user (read-only)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Content-Type": "application/json"}
        try:
            col_id = _clean_id(collection_id, "collection_id")
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.post("/api/collections.info", json={"id": col_id})
                resp.raise_for_status()
                return format_json(
                    {"collection": _collection_summary(resp.json().get("data", {}))},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error reading Outline collection: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def outline_documents_list(
        collection_id: str = "",
        parent_document_id: str = "",
        limit: int = 25,
        offset: int = 0,
    ) -> str:
        """List Outline documents, optionally within one collection or under a parent document (read-only)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Content-Type": "application/json"}
        try:
            page_limit = _clean_int(limit, "limit", minimum=1, maximum=_MAX_LIMIT)
            page_offset = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            payload: dict[str, Any] = {"limit": page_limit, "offset": page_offset}
            if collection_id.strip():
                payload["collectionId"] = _clean_id(collection_id, "collection_id")
            if parent_document_id.strip():
                payload["parentDocumentId"] = _clean_id(
                    parent_document_id, "parent_document_id"
                )
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.post("/api/documents.list", json=payload)
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, dict) or not isinstance(body.get("data"), list):
                    raise ValueError("unexpected Outline documents.list response shape")
                documents = [
                    _document_summary(doc)
                    for doc in body["data"]
                    if isinstance(doc, dict)
                ]
                meta = _pagination_meta(body, page_offset, len(documents))
                return format_json(
                    {
                        "returned": len(documents),
                        "total": meta["total"],
                        "has_more": meta["has_more"],
                        "next_offset": meta["next_offset"],
                        "documents": documents,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing Outline documents: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def outline_documents_search(
        query: str,
        collection_id: str = "",
        document_id: str = "",
        limit: int = 10,
        offset: int = 0,
    ) -> str:
        """Search Outline documents; collection_id scopes a collection, document_id scopes a document subtree (read-only)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Content-Type": "application/json"}
        try:
            page_limit = _clean_int(limit, "limit", minimum=1, maximum=_MAX_LIMIT)
            page_offset = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            payload: dict[str, Any] = {
                "query": query,
                "limit": page_limit,
                "offset": page_offset,
            }
            if collection_id.strip():
                payload["collectionId"] = _clean_id(collection_id, "collection_id")
            if document_id.strip():
                payload["documentId"] = _clean_id(document_id, "document_id")
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.post("/api/documents.search", json=payload)
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, dict) or not isinstance(body.get("data"), list):
                    raise ValueError("unexpected Outline documents.search response shape")
                items = []
                for hit in body["data"]:
                    if not isinstance(hit, dict):
                        continue
                    doc = hit.get("document") or {}
                    if not isinstance(doc, dict):
                        continue
                    items.append(
                        {
                            "id": doc.get("id"),
                            "title": doc.get("title"),
                            "collectionId": doc.get("collectionId"),
                            "updatedAt": doc.get("updatedAt"),
                            "context": hit.get("context"),
                        }
                    )
                meta = _pagination_meta(body, page_offset, len(items))
                return format_json(
                    {
                        "query": query,
                        "count": len(items),
                        "total": meta["total"],
                        "has_more": meta["has_more"],
                        "next_offset": meta["next_offset"],
                        "results": items,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error searching Outline: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def outline_document_get(document_id: str) -> str:
        """Fetch an Outline document's Markdown content visible to the logged-in user (read-only)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Content-Type": "application/json"}
        doc_id = document_id.strip()
        if not doc_id:
            return "Error: document_id is required."
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.post("/api/documents.info", json={"id": doc_id})
                resp.raise_for_status()
                doc = resp.json().get("data", {})
                return format_json(
                    {
                        "id": doc.get("id"),
                        "title": doc.get("title"),
                        "updatedAt": doc.get("updatedAt"),
                        "text": truncate_text(str(doc.get("text", "")), max_chars=max_chars - 500),
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error reading Outline document: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_CREATE)
    async def outline_collection_create(
        name: str, description: str = "", permission: str = "", sharing: bool | None = None
    ) -> str:
        """Create an Outline collection owned by the logged-in user. permission: read|read_write."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Content-Type": "application/json"}
        try:
            payload: dict[str, Any] = {"name": _clean_text(name, "name", _MAX_TITLE, required=True)}
            if description:
                payload["description"] = _clean_text(description, "description", _MAX_DESCRIPTION)
            if permission:
                perm = permission.strip().lower()
                if perm not in _COLLECTION_PERMISSIONS:
                    raise ValueError("permission must be read or read_write.")
                payload["permission"] = perm
            if sharing is not None:
                payload["sharing"] = sharing
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/collections.create", json=payload)
                resp.raise_for_status()
                col = resp.json().get("data", {})
                return format_json(
                    {"created": True, "collection": _collection_summary(col)},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error creating Outline collection: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_UPDATE)
    async def outline_collection_update(
        collection_id: str,
        name: str | None = None,
        description: str | None = None,
        permission: str | None = None,
        sharing: bool | None = None,
    ) -> str:
        """Update an Outline collection; omitted fields are unchanged, description="" clears it."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Content-Type": "application/json"}
        try:
            col_id = _clean_id(collection_id, "collection_id")
            payload: dict[str, Any] = {"id": col_id}
            if name is not None:
                payload["name"] = _clean_text(name, "name", _MAX_TITLE, required=True)
            if description is not None:
                payload["description"] = _clean_text(description, "description", _MAX_DESCRIPTION)
            if permission is not None:
                perm = permission.strip().lower()
                if perm not in _COLLECTION_PERMISSIONS:
                    raise ValueError("permission must be read or read_write.")
                payload["permission"] = perm
            if sharing is not None:
                payload["sharing"] = sharing
            if len(payload) == 1:
                raise ValueError("Provide at least one field to update.")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/collections.update", json=payload)
                resp.raise_for_status()
                col = resp.json().get("data", {})
                return format_json(
                    {"updated": True, "collection": _collection_summary(col)},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error updating Outline collection: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_DELETE)
    async def outline_collection_delete(collection_id: str) -> str:
        """Delete an Outline collection owned by the logged-in user (destructive)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Content-Type": "application/json"}
        try:
            col_id = _clean_id(collection_id, "collection_id")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/collections.delete", json={"id": col_id})
                resp.raise_for_status()
                return format_json({"deleted": True, "id": col_id}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting Outline collection: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_CREATE)
    async def outline_document_create(
        title: str,
        text: str = "",
        collection_id: str = "",
        parent_document_id: str = "",
        publish: bool = False,
    ) -> str:
        """Create an Outline document. publish=true requires collection_id or parent_document_id."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Content-Type": "application/json"}
        try:
            payload: dict[str, Any] = {
                "title": _clean_text(title, "title", _MAX_TITLE, required=True),
                "publish": publish,
            }
            if text:
                payload["text"] = _clean_text(text, "text", _MAX_TEXT)
            if collection_id.strip():
                payload["collectionId"] = _clean_id(collection_id, "collection_id")
            if parent_document_id.strip():
                payload["parentDocumentId"] = _clean_id(parent_document_id, "parent_document_id")
            if publish and not (collection_id.strip() or parent_document_id.strip()):
                raise ValueError("publish=true requires collection_id or parent_document_id.")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/documents.create", json=payload)
                resp.raise_for_status()
                doc = resp.json().get("data", {})
                return format_json(
                    {"created": True, "document": _document_summary(doc)}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error creating Outline document: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_UPDATE)
    async def outline_document_update(
        document_id: str,
        title: str | None = None,
        text: str | None = None,
        collection_id: str | None = None,
    ) -> str:
        """Update an Outline document's title/text/collection; text="" clears the body."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Content-Type": "application/json"}
        try:
            doc_id = _clean_id(document_id, "document_id")
            payload: dict[str, Any] = {"id": doc_id}
            if title is not None:
                payload["title"] = _clean_text(title, "title", _MAX_TITLE, required=True)
            if text is not None:
                payload["text"] = _clean_text(text, "text", _MAX_TEXT)
            if collection_id is not None:
                payload["collectionId"] = _clean_id(collection_id, "collection_id")
            if len(payload) == 1:
                raise ValueError("Provide at least one field to update.")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/documents.update", json=payload)
                resp.raise_for_status()
                doc = resp.json().get("data", {})
                return format_json(
                    {"updated": True, "document": _document_summary(doc)}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error updating Outline document: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_STATE)
    async def outline_document_archive(document_id: str) -> str:
        """Archive an Outline document (reversible; it can be restored in Outline)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Content-Type": "application/json"}
        try:
            doc_id = _clean_id(document_id, "document_id")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/documents.archive", json={"id": doc_id})
                resp.raise_for_status()
                return format_json(
                    {"archived": True, "document": _document_summary(resp.json().get("data", {}))},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error archiving Outline document: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_STATE)
    async def outline_document_unpublish(document_id: str, detach: bool = False) -> str:
        """Unpublish an Outline document back to a draft (optionally detach it from its collection)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Content-Type": "application/json"}
        try:
            doc_id = _clean_id(document_id, "document_id")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(
                    "/api/documents.unpublish", json={"id": doc_id, "detach": detach}
                )
                resp.raise_for_status()
                return format_json(
                    {"unpublished": True, "document": _document_summary(resp.json().get("data", {}))},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error unpublishing Outline document: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_DELETE)
    async def outline_document_delete(document_id: str, permanent: bool = False) -> str:
        """Move an Outline document to the trash, or permanently delete it with permanent=true."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Content-Type": "application/json"}
        try:
            doc_id = _clean_id(document_id, "document_id")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(
                    "/api/documents.delete", json={"id": doc_id, "permanent": permanent}
                )
                resp.raise_for_status()
                return format_json(
                    {"deleted": True, "permanent": permanent, "id": doc_id}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error deleting Outline document: {sanitize_error(exc, (token,))}"

    # ------------------------------------------------------------------
    # Extended capabilities (Outline 1.13): attachments, move, import/export,
    # restore, revisions, comments, shares, templates.
    # ------------------------------------------------------------------

    def _hdrs(token: str) -> dict[str, str]:
        return {"Authorization": f"Bearer {token}", "Content-Type": "application/json"}

    async def _api(token: str, method: str, payload: dict[str, Any]) -> dict[str, Any]:
        async with make_async_client(
            cfg.server,
            base_url=base_url,
            headers=_hdrs(token),
            follow_redirects=False,
            transport=transport,
        ) as client:
            resp = await client.post(f"/api/{method}", json=payload)
            resp.raise_for_status()
            body = resp.json()
            if not isinstance(body, dict):
                raise ValueError(f"unexpected Outline {method} response shape")
            return body

    def _page(raw_limit: int, raw_offset: int) -> tuple[int, int]:
        return (
            _clean_int(raw_limit, "limit", minimum=1, maximum=_MAX_LIMIT),
            _clean_int(raw_offset, "offset", minimum=0, maximum=_MAX_OFFSET),
        )

    def _rows(body: dict[str, Any], method: str) -> list[dict[str, Any]]:
        data = body.get("data")
        if not isinstance(data, list):
            raise ValueError(f"unexpected Outline {method} response shape")
        return [row for row in data if isinstance(row, dict)]

    def _paged(
        key: str, rows: list[dict[str, Any]], body: dict[str, Any], offset: int, limit: int
    ) -> str:
        meta = _page_meta(body, offset, len(rows), limit)
        return format_json(
            {
                "returned": len(rows),
                "total": meta["total"],
                "has_more": meta["has_more"],
                "next_offset": meta["next_offset"],
                key: rows,
            },
            max_chars=max_chars,
        )

    # -- transfer info ---------------------------------------------------

    @mcp.tool(annotations=_READ)
    async def outline_attachment_transfer_info_get() -> str:
        """Show the raw-byte route to upload a file as an Outline attachment (returns attachment id, url and a Markdown snippet). Never send bytes through the model."""
        return transfers.transfer_info(
            "outline",
            "attachment",
            {
                "document_id": "optional UUID of the document the attachment belongs to",
                "filename": "attachment file name (query param or X-File-Name header, required)",
            },
        )

    @mcp.tool(annotations=_READ)
    async def outline_import_transfer_info_get() -> str:
        """Show the raw-byte route to import a .md/.txt/.html/.docx file as a new Outline document. Never send bytes through the model."""
        return transfers.transfer_info(
            "outline",
            "import",
            {
                "collection_id": "target collection UUID (one of collection_id or parent_document_id)",
                "parent_document_id": "target parent document UUID",
                "publish": "true to publish the imported document (default false)",
                "filename": "file name with .md, .txt, .html or .docx extension (required)",
            },
        )

    @mcp.tool(annotations=_READ)
    async def outline_export_transfer_info_get() -> str:
        """Show the raw-byte route to download one Outline document as a Markdown file. Never send bytes through the model."""
        return transfers.transfer_info(
            "outline", "export", {"id": "document UUID or url id to export"}
        )

    # -- move / restore / export ----------------------------------------

    @mcp.tool(annotations=_UPDATE)
    async def outline_document_move(
        document_id: str,
        collection_id: str = "",
        parent_document_id: str = "",
        index: int | None = None,
    ) -> str:
        """Move an Outline document to another collection or under another parent document; index sets its position."""
        token = await _get_user_token(cfg)
        try:
            payload: dict[str, Any] = {"id": _clean_id(document_id, "document_id")}
            if collection_id.strip():
                payload["collectionId"] = _clean_id(collection_id, "collection_id")
            if parent_document_id.strip():
                payload["parentDocumentId"] = _clean_id(parent_document_id, "parent_document_id")
            if "collectionId" not in payload and "parentDocumentId" not in payload:
                raise ValueError("collection_id or parent_document_id is required.")
            if index is not None:
                payload["index"] = _clean_int(index, "index", minimum=0, maximum=_MAX_OFFSET)
            body = await _api(token, "documents.move", payload)
            data = body.get("data")
            docs = data.get("documents") if isinstance(data, dict) else None
            moved = [_document_summary(d) for d in (docs or []) if isinstance(d, dict)]
            return format_json({"moved": True, "documents": moved}, max_chars=max_chars)
        except Exception as exc:
            return f"Error moving Outline document: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_STATE)
    async def outline_document_restore(document_id: str, revision_id: str = "", collection_id: str = "") -> str:
        """Restore an archived or trashed Outline document, or with revision_id restore that earlier revision's content."""
        token = await _get_user_token(cfg)
        try:
            payload: dict[str, Any] = {"id": _clean_id(document_id, "document_id")}
            if revision_id.strip():
                payload["revisionId"] = _clean_id(revision_id, "revision_id")
            if collection_id.strip():
                payload["collectionId"] = _clean_id(collection_id, "collection_id")
            body = await _api(token, "documents.restore", payload)
            return format_json(
                {"restored": True, "document": _document_summary(body.get("data") or {})},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error restoring Outline document: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def outline_document_export(document_id: str, offset: int = 0, chunk_size: int = 4_000) -> str:
        """Export one Outline document as Markdown text in a bounded chunk; continue with next_offset (read-only)."""
        token = await _get_user_token(cfg)
        try:
            doc_id = _clean_id(document_id, "document_id")
            start = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            size = _clean_int(chunk_size, "chunk_size", minimum=1, maximum=_MAX_TEXT_CHUNK)
            body = await _api(token, "documents.export", {"id": doc_id})
            text = body.get("data")
            if not isinstance(text, str):
                raise ValueError("unexpected Outline documents.export response shape")
            return format_json(
                {"document_id": doc_id, **_text_chunk(text, start, size)}, max_chars=max_chars
            )
        except Exception as exc:
            return f"Error exporting Outline document: {sanitize_error(exc, (token,))}"

    # -- revisions ---------------------------------------------------------

    @mcp.tool(annotations=_READ)
    async def outline_revisions_list(document_id: str, limit: int = 25, offset: int = 0) -> str:
        """List an Outline document's revisions, newest first, without their text (read-only)."""
        token = await _get_user_token(cfg)
        try:
            doc_id = _clean_id(document_id, "document_id")
            page_limit, page_offset = _page(limit, offset)
            body = await _api(
                token,
                "revisions.list",
                {"documentId": doc_id, "limit": page_limit, "offset": page_offset},
            )
            rows = [_revision_summary(r) for r in _rows(body, "revisions.list")]
            return _paged("revisions", rows, body, page_offset, page_limit)
        except Exception as exc:
            return f"Error listing Outline revisions: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def outline_revision_get(revision_id: str, offset: int = 0, chunk_size: int = 4_000) -> str:
        """Read one Outline revision's Markdown text in a bounded chunk; continue with next_offset (read-only)."""
        token = await _get_user_token(cfg)
        try:
            rev_id = _clean_id(revision_id, "revision_id")
            start = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            size = _clean_int(chunk_size, "chunk_size", minimum=1, maximum=_MAX_TEXT_CHUNK)
            body = await _api(token, "revisions.info", {"id": rev_id})
            rev = body.get("data")
            if not isinstance(rev, dict):
                raise ValueError("unexpected Outline revisions.info response shape")
            text = rev.get("text")
            return format_json(
                {
                    "revision": _revision_summary(rev),
                    **_text_chunk(text if isinstance(text, str) else "", start, size),
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error reading Outline revision: {sanitize_error(exc, (token,))}"

    # -- comments ----------------------------------------------------------

    @mcp.tool(annotations=_READ)
    async def outline_comments_list(
        document_id: str = "",
        collection_id: str = "",
        parent_comment_id: str = "",
        limit: int = 25,
        offset: int = 0,
    ) -> str:
        """List Outline comments (as plain text), optionally for one document, collection or parent comment (read-only)."""
        token = await _get_user_token(cfg)
        try:
            page_limit, page_offset = _page(limit, offset)
            payload: dict[str, Any] = {"limit": page_limit, "offset": page_offset}
            if document_id.strip():
                payload["documentId"] = _clean_id(document_id, "document_id")
            if collection_id.strip():
                payload["collectionId"] = _clean_id(collection_id, "collection_id")
            if parent_comment_id.strip():
                payload["parentCommentId"] = _clean_id(parent_comment_id, "parent_comment_id")
            body = await _api(token, "comments.list", payload)
            rows = [_comment_summary(c) for c in _rows(body, "comments.list")]
            return _paged("comments", rows, body, page_offset, page_limit)
        except Exception as exc:
            return f"Error listing Outline comments: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_CREATE)
    async def outline_comment_create(document_id: str, text: str, parent_comment_id: str = "") -> str:
        """Add a comment (Markdown text) to an Outline document, optionally as a reply to parent_comment_id."""
        token = await _get_user_token(cfg)
        try:
            payload: dict[str, Any] = {
                "documentId": _clean_id(document_id, "document_id"),
                "text": _clean_text(text, "text", _MAX_TEXT, required=True),
            }
            if parent_comment_id.strip():
                payload["parentCommentId"] = _clean_id(parent_comment_id, "parent_comment_id")
            body = await _api(token, "comments.create", payload)
            return format_json(
                {"created": True, "comment": _comment_summary(body.get("data") or {})},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error creating Outline comment: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_UPDATE)
    async def outline_comment_update(comment_id: str, text: str) -> str:
        """Replace an Outline comment's content with new Markdown text."""
        token = await _get_user_token(cfg)
        try:
            payload = {
                "id": _clean_id(comment_id, "comment_id"),
                "text": _clean_text(text, "text", _MAX_TEXT, required=True),
            }
            body = await _api(token, "comments.update", payload)
            return format_json(
                {"updated": True, "comment": _comment_summary(body.get("data") or {})},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error updating Outline comment: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_DELETE)
    async def outline_comment_delete(comment_id: str) -> str:
        """Delete an Outline comment (destructive)."""
        token = await _get_user_token(cfg)
        try:
            com_id = _clean_id(comment_id, "comment_id")
            await _api(token, "comments.delete", {"id": com_id})
            return format_json({"deleted": True, "id": com_id}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting Outline comment: {sanitize_error(exc, (token,))}"

    # -- shares ------------------------------------------------------------

    @mcp.tool(annotations=_READ)
    async def outline_shares_list(query: str = "", limit: int = 25, offset: int = 0) -> str:
        """List Outline share links visible to the logged-in user, optionally filtered by query (read-only)."""
        token = await _get_user_token(cfg)
        try:
            page_limit, page_offset = _page(limit, offset)
            payload: dict[str, Any] = {"limit": page_limit, "offset": page_offset}
            if query.strip():
                payload["query"] = _clean_text(query, "query", _MAX_TITLE)
            body = await _api(token, "shares.list", payload)
            rows = [_share_summary(s) for s in _rows(body, "shares.list")]
            return _paged("shares", rows, body, page_offset, page_limit)
        except Exception as exc:
            return f"Error listing Outline shares: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_CREATE)
    async def outline_share_create(
        document_id: str, published: bool = False, include_child_documents: bool = False
    ) -> str:
        """Create a share link for an Outline document; published=true makes the link publicly readable."""
        token = await _get_user_token(cfg)
        try:
            payload = {
                "documentId": _clean_id(document_id, "document_id"),
                "published": published,
                "includeChildDocuments": include_child_documents,
            }
            body = await _api(token, "shares.create", payload)
            return format_json(
                {"created": True, "share": _share_summary(body.get("data") or {})},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error creating Outline share: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_DELETE)
    async def outline_share_revoke(share_id: str) -> str:
        """Revoke an Outline share link so it stops working (destructive)."""
        token = await _get_user_token(cfg)
        try:
            sid = _clean_id(share_id, "share_id")
            await _api(token, "shares.revoke", {"id": sid})
            return format_json({"revoked": True, "id": sid}, max_chars=max_chars)
        except Exception as exc:
            return f"Error revoking Outline share: {sanitize_error(exc, (token,))}"

    # -- templates ---------------------------------------------------------

    @mcp.tool(annotations=_READ)
    async def outline_templates_list(
        collection_id: str = "", query: str = "", limit: int = 25, offset: int = 0
    ) -> str:
        """List Outline templates (separate templates API in 1.13), optionally by collection or title query (read-only)."""
        token = await _get_user_token(cfg)
        try:
            page_limit, page_offset = _page(limit, offset)
            payload: dict[str, Any] = {"limit": page_limit, "offset": page_offset}
            if collection_id.strip():
                payload["collectionId"] = _clean_id(collection_id, "collection_id")
            if query.strip():
                payload["query"] = _clean_text(query, "query", _MAX_TITLE)
            body = await _api(token, "templates.list", payload)
            rows = [_template_summary(t) for t in _rows(body, "templates.list")]
            return _paged("templates", rows, body, page_offset, page_limit)
        except Exception as exc:
            return f"Error listing Outline templates: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_CREATE)
    async def outline_document_template_create(
        document_id: str, collection_id: str = "", publish: bool = False
    ) -> str:
        """Create an Outline template from an existing document (documents.templatize); the document is kept."""
        token = await _get_user_token(cfg)
        try:
            payload: dict[str, Any] = {
                "id": _clean_id(document_id, "document_id"),
                "publish": publish,
            }
            if collection_id.strip():
                payload["collectionId"] = _clean_id(collection_id, "collection_id")
            body = await _api(token, "documents.templatize", payload)
            return format_json(
                {"created": True, "template": _template_summary(body.get("data") or {})},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error creating Outline template: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_CREATE)
    async def outline_document_from_template_create(
        template_id: str,
        title: str = "",
        collection_id: str = "",
        parent_document_id: str = "",
        publish: bool = False,
    ) -> str:
        """Create an Outline document from a template. publish=true requires collection_id or parent_document_id."""
        token = await _get_user_token(cfg)
        try:
            payload: dict[str, Any] = {
                "templateId": _clean_id(template_id, "template_id"),
                "publish": publish,
            }
            if title.strip():
                payload["title"] = _clean_text(title, "title", _MAX_TITLE)
            if collection_id.strip():
                payload["collectionId"] = _clean_id(collection_id, "collection_id")
            if parent_document_id.strip():
                payload["parentDocumentId"] = _clean_id(parent_document_id, "parent_document_id")
            if publish and not (collection_id.strip() or parent_document_id.strip()):
                raise ValueError("publish=true requires collection_id or parent_document_id.")
            body = await _api(token, "documents.create", payload)
            return format_json(
                {"created": True, "document": _document_summary(body.get("data") or {})},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error creating Outline document from template: {sanitize_error(exc, (token,))}"

    # -- transfers ---------------------------------------------------------

    async def _user_token(user_email: str | None) -> str:
        ucfg = await cfg.aget_user_service_cfg(user_email, "outline")
        token = resolve_secret(ucfg, "token") if ucfg else None
        if not token:
            raise PermissionDeniedError(f"Outline is not configured for user {user_email}.")
        return token

    def _check_status(resp: httpx.Response, what: str) -> None:
        if resp.status_code in (401, 403):
            raise PermissionDeniedError(f"Outline denied {what} (HTTP {resp.status_code}).")
        resp.raise_for_status()

    async def _post_form(
        url: str, token: str, fields: list[tuple[str, str]], name: str, ctype: str,
        size: int, chunks: Any, send_auth: bool,
    ) -> httpx.Response:
        body, length, content_type = _multipart_body(fields, name, ctype, size, chunks)
        headers = {"Content-Type": content_type, "Content-Length": str(length)}
        if send_auth:
            headers["Authorization"] = f"Bearer {token}"
        async with make_async_client(
            cfg.server, follow_redirects=False, transport=transport
        ) as client:
            resp = await client.post(url, content=body, headers=headers)
            await resp.aread()
            return resp

    async def _upload_attachment(
        user_email: str | None, params: dict[str, str], filename: str | None,
        content_type: str, size: int, chunks: Any,
    ) -> dict[str, Any]:
        token = await _user_token(user_email)
        name = _upload_name(filename)
        payload: dict[str, Any] = {"name": name, "contentType": content_type, "size": size}
        doc_id = (params.get("document_id") or "").strip()
        if doc_id:
            payload["documentId"] = _clean_id(doc_id, "document_id")
        try:
            body = await _api(token, "attachments.create", payload)
        except httpx.HTTPStatusError as exc:
            _check_status(exc.response, "the attachment")
            raise
        data = body.get("data")
        attachment = data.get("attachment") if isinstance(data, dict) else None
        if not isinstance(data, dict) or not isinstance(attachment, dict):
            raise ValueError("unexpected Outline attachments.create response shape")
        att_id, att_url = attachment.get("id"), attachment.get("url")
        if not isinstance(att_id, str) or not isinstance(att_url, str):
            raise ValueError("unexpected Outline attachments.create response shape")
        base = httpx.URL(base_url + "/")
        if data.get("mode") == "put":
            target = base.join(str(data.get("url") or ""))
            extra = {
                str(k): str(v)
                for k, v in (data.get("headers") or {}).items()
                if str(k).lower() not in ("content-length", "host", "authorization")
            }
            same = _same_origin(target, base)
            headers = {**extra, "Content-Length": str(size)}
            if same:
                headers["Authorization"] = f"Bearer {token}"
            headers.setdefault("Content-Type", content_type)
            async with make_async_client(
                cfg.server, follow_redirects=False, transport=transport
            ) as client:
                resp = await client.put(target, content=chunks, headers=headers)
                await resp.aread()
        else:
            upload_url = data.get("uploadUrl")
            if not isinstance(upload_url, str) or not upload_url:
                raise ValueError("unexpected Outline attachments.create response shape")
            target = base.join(upload_url)
            fields = [(str(k), str(v)) for k, v in (data.get("form") or {}).items()]
            resp = await _post_form(
                str(target), token, fields, name, content_type, size, chunks,
                _same_origin(target, base),
            )
        _check_status(resp, "the attachment upload")
        return {
            "attachment_id": att_id,
            "url": att_url,
            "name": name,
            "content_type": content_type,
            "size": size,
            "markdown": _attachment_markdown(name, content_type, att_url),
        }

    async def _upload_import(
        user_email: str | None, params: dict[str, str], filename: str | None,
        content_type: str, size: int, chunks: Any,
    ) -> dict[str, Any]:
        token = await _user_token(user_email)
        name = _upload_name(filename)
        ctype = _import_content_type(name, content_type)
        fields: list[tuple[str, str]] = []
        collection = (params.get("collection_id") or "").strip()
        parent = (params.get("parent_document_id") or "").strip()
        if collection:
            fields.append(("collectionId", _clean_id(collection, "collection_id")))
        if parent:
            fields.append(("parentDocumentId", _clean_id(parent, "parent_document_id")))
        if not fields:
            raise ValueError("collection_id or parent_document_id is required.")
        publish = (params.get("publish") or "false").strip().lower()
        if publish not in ("true", "false"):
            raise ValueError("publish must be true or false.")
        fields.append(("publish", publish))
        resp = await _post_form(
            f"{base_url}/api/documents.import", token, fields, name, ctype, size, chunks, True
        )
        _check_status(resp, "the document import")
        payload = resp.json()
        doc = payload.get("data") if isinstance(payload, dict) else None
        if not isinstance(doc, dict):
            raise ValueError("unexpected Outline documents.import response shape")
        return {"imported": True, "document": _document_summary(doc)}

    async def _download_export(user_email: str | None, params: dict[str, str]) -> transfers.DownloadResponse:
        token = await _user_token(user_email)
        doc_id = _clean_id(params.get("id") or "", "id")
        try:
            body = await _api(token, "documents.export", {"id": doc_id})
        except httpx.HTTPStatusError as exc:
            return transfers.DownloadResponse(chunks=_no_bytes(), status=exc.response.status_code)
        text = body.get("data")
        if not isinstance(text, str):
            raise ValueError("unexpected Outline documents.export response shape")
        title = ""
        try:
            info = await _api(token, "documents.info", {"id": doc_id})
            raw_title = (info.get("data") or {}).get("title")
            title = raw_title if isinstance(raw_title, str) else ""
        except (httpx.HTTPError, ValueError):
            title = ""
        stem = re.sub(r"[^A-Za-z0-9._-]+", "-", title).strip("-.")[:80] or doc_id
        payload = text.encode("utf-8")

        async def pieces() -> Any:
            for index in range(0, len(payload), 65536):
                yield payload[index : index + 65536]

        return transfers.DownloadResponse(
            chunks=pieces(),
            content_type="text/markdown",
            content_length=len(payload),
            filename=f"{stem}.md",
        )

    transfers.register_upload(
        "outline",
        "attachment",
        lambda cfg_arg, user, params, filename, content_type, size, chunks: _upload_attachment(
            user.email, params, filename, content_type, size, chunks
        ),
        domain="knowledge",
        max_bytes=_ATTACHMENT_MAX_BYTES,
        content_types=None,
    )
    transfers.register_upload(
        "outline",
        "import",
        lambda cfg_arg, user, params, filename, content_type, size, chunks: _upload_import(
            user.email, params, filename, content_type, size, chunks
        ),
        domain="knowledge",
        max_bytes=_IMPORT_MAX_BYTES,
        content_types=_IMPORT_CONTENT_TYPES,
    )
    transfers.register_download(
        "outline", "export", lambda cfg_arg, user, params: _download_export(user.email, params),
        domain="knowledge",
    )

    return True
