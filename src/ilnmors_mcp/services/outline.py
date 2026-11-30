"""Outline adapter (per-user isolated): collections and documents, read and write."""

from __future__ import annotations

from typing import Any

import httpx
from mcp.types import ToolAnnotations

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
    async def outline_collections_get(collection_id: str) -> str:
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
    async def outline_search(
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
    async def outline_get_document(document_id: str) -> str:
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
    async def outline_collections_create(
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
    async def outline_collections_update(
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
    async def outline_collections_delete(collection_id: str) -> str:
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
    async def outline_documents_create(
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
    async def outline_documents_update(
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
    async def outline_documents_archive(document_id: str) -> str:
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
    async def outline_documents_unpublish(document_id: str, detach: bool = False) -> str:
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
    async def outline_documents_delete(document_id: str, permanent: bool = False) -> str:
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

    return True
