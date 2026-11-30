"""Readur adapter (per-user isolated): documents, OCR text and labels, read and write."""

from __future__ import annotations

import re
import secrets
import uuid
from typing import Any
from urllib.parse import quote

import httpx
from mcp.types import ToolAnnotations

from .. import transfers
from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error

_MAX_LIMIT = 100
_MAX_OFFSET = 1_000_000
_MAX_TEXT_CHUNK = 20_000
_MAX_FILTER_CHARS = 2_000
_MAX_LABEL_IDS = 50
_MAX_LABEL_NAME = 100
_MAX_LABEL_DESCRIPTION = 1_000
_MAX_LABEL_COLOR = 32
_OCR_STATUSES = frozenset({"pending", "processing", "completed", "failed"})
_SORT_FIELDS = frozenset(
    {"created_at", "updated_at", "filename", "file_size", "ocr_status", "mime_type", "ocr_confidence"}
)
_SORT_ORDERS = frozenset({"asc", "desc"})
_SEARCH_MODES = frozenset({"simple", "phrase", "boolean", "fuzzy"})
_LANGUAGE = re.compile(r"^[a-zA-Z0-9_-]{1,32}$")
_LABEL_COLOR = re.compile(r"^#[0-9a-fA-F]{6}$")

_UPLOAD_MAX_BYTES = 512 * 1024 * 1024

_READ = ToolAnnotations(
    readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True
)
_WRITE = dict(readOnlyHint=False, openWorldHint=True)
_CREATE = ToolAnnotations(**_WRITE, destructiveHint=False, idempotentHint=False)
_UPDATE = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=True)
_DELETE = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=True)
_STATE = ToolAnnotations(**_WRITE, destructiveHint=False, idempotentHint=True)


def is_enabled(cfg: AppConfig) -> bool:
    scfg = cfg.service_cfg("readur")
    return bool(scfg.get("base_url")) and cfg.has_any_user_for("readur", "api_key")


async def _get_user_token(cfg: AppConfig) -> str:
    email = require_user_email(cfg.server.require_user_header)
    ucfg = await cfg.aget_user_service_cfg(email, "readur")
    token = resolve_secret(ucfg, "api_key") if ucfg else None
    if not token:
        raise PermissionDeniedError(f"Readur is not configured for user {email}.")
    return token


async def _token_for_email(cfg: AppConfig, email: str | None) -> str:
    ucfg = await cfg.aget_user_service_cfg(email, "readur")
    token = resolve_secret(ucfg, "api_key") if ucfg else None
    if not token:
        raise PermissionDeniedError(f"Readur is not configured for user {email}.")
    return token


def _clean_document_id(value: str, label: str = "document_id") -> str:
    cleaned = value.strip()
    try:
        return str(uuid.UUID(cleaned))
    except (ValueError, AttributeError, TypeError):
        raise ValueError(f"{label} must be a UUID.") from None


def _clean_label_id(value: str, label: str = "label_id") -> str:
    cleaned = value.strip()
    try:
        return str(uuid.UUID(cleaned))
    except (ValueError, AttributeError, TypeError):
        raise ValueError(f"{label} must be a UUID.") from None


def _clean_id_list(value: str, label: str) -> list[str]:
    """Clean a comma-separated filter value that upstream re-validates itself."""
    cleaned = value.strip()
    if not cleaned:
        return []
    if len(cleaned) > _MAX_FILTER_CHARS:
        raise ValueError(f"{label} exceeds {_MAX_FILTER_CHARS} characters.")
    items = [item.strip() for item in cleaned.split(",") if item.strip()]
    return items


def _clean_label_ids_arg(label_ids: list[str]) -> list[str]:
    cleaned: list[str] = []
    for raw in label_ids:
        item = _clean_label_id(raw, "label_ids entry")
        if item not in cleaned:
            cleaned.append(item)
    if len(cleaned) > _MAX_LABEL_IDS:
        raise ValueError(f"At most {_MAX_LABEL_IDS} label ids are allowed.")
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


def _clean_text(value: str, label: str, limit: int, *, required: bool = False) -> str:
    if required and not value.strip():
        raise ValueError(f"{label} is required.")
    if len(value) > limit:
        raise ValueError(f"{label} exceeds {limit} characters.")
    return value


def _clean_status(value: str, label: str, allowed: frozenset[str]) -> str:
    cleaned = value.strip().lower()
    if cleaned and cleaned not in allowed:
        raise ValueError(f"{label} must be one of: {', '.join(sorted(allowed))}.")
    return cleaned


def _clean_sort(value: str, label: str, allowed: frozenset[str]) -> str:
    cleaned = value.strip().lower()
    if cleaned and cleaned not in allowed:
        raise ValueError(f"{label} must be one of: {', '.join(sorted(allowed))}.")
    return cleaned


def _page_meta(total: Any, offset: int, returned: int) -> dict[str, Any]:
    """Use Readur's authoritative total; never invent one."""
    real_total = total if isinstance(total, int) and not isinstance(total, bool) else None
    has_more = offset + returned < real_total if real_total is not None else None
    return {
        "total": real_total,
        "has_more": has_more,
        "next_offset": offset + returned if has_more else None,
    }


def _label_summary(label: Any) -> dict[str, Any]:
    if not isinstance(label, dict):
        return {"id": None, "name": None}
    return {
        "id": label.get("id"),
        "name": label.get("name"),
        "color": label.get("color"),
    }


def _document_summary(doc: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": doc.get("id"),
        "filename": doc.get("filename"),
        "original_filename": doc.get("original_filename"),
        "file_size": doc.get("file_size"),
        "mime_type": doc.get("mime_type"),
        "ocr_status": doc.get("ocr_status"),
        "ocr_confidence": doc.get("ocr_confidence"),
        "has_ocr_text": doc.get("has_ocr_text"),
        "created_at": doc.get("created_at"),
        "updated_at": doc.get("updated_at"),
        "labels": [_label_summary(label) for label in doc.get("labels", []) if isinstance(label, dict)],
        "tags": doc.get("tags", []),
    }


def _search_hit_summary(hit: dict[str, Any]) -> dict[str, Any]:
    snippets = []
    for snippet in hit.get("snippets", []):
        if not isinstance(snippet, dict):
            continue
        text = snippet.get("text")
        if isinstance(text, str):
            snippets.append({"text": text, "start_offset": snippet.get("start_offset"),
                             "end_offset": snippet.get("end_offset")})
    summary = _document_summary(hit)
    summary.pop("labels")
    summary["label_ids"] = [
        label.get("id") for label in hit.get("labels", []) if isinstance(label, dict)
    ]
    summary["search_rank"] = hit.get("search_rank")
    if snippets:
        summary["snippets"] = snippets
    return summary


def _label_full(label: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": label.get("id"),
        "name": label.get("name"),
        "description": label.get("description"),
        "color": label.get("color"),
        "background_color": label.get("background_color"),
        "icon": label.get("icon"),
        "document_count": label.get("document_count"),
        "source_count": label.get("source_count"),
        "created_at": label.get("created_at"),
        "updated_at": label.get("updated_at"),
    }


def _filename_from_content_disposition(value: str | None) -> str | None:
    if not value:
        return None
    match = re.search(r"filename\*=UTF-8''([^;]+)", value, re.IGNORECASE)
    if match:
        from urllib.parse import unquote

        return unquote(match.group(1).strip())
    match = re.search(r'filename="?([^";]+)"?', value, re.IGNORECASE)
    return match.group(1).strip() if match else None


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("readur")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    def _headers(token: str) -> dict[str, str]:
        return {"Authorization": f"Bearer {token}", "Accept": "application/json"}

    @mcp.tool(annotations=_READ)
    async def readur_documents_list(
        ocr_status: str = "",
        mime_types: str = "",
        label_ids: str = "",
        tags: str = "",
        sort_by: str = "",
        sort_order: str = "",
        limit: int = 25,
        offset: int = 0,
    ) -> str:
        """List the logged-in user's Readur documents with filters and paging (read-only)."""
        token = await _get_user_token(cfg)
        try:
            page_limit = _clean_int(limit, "limit", minimum=1, maximum=_MAX_LIMIT)
            page_offset = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            params: dict[str, Any] = {"limit": page_limit, "offset": page_offset}
            if status := _clean_status(ocr_status, "ocr_status", _OCR_STATUSES):
                params["ocr_status"] = status
            if mime := _clean_id_list(mime_types, "mime_types"):
                params["mime_types"] = ",".join(mime)
            if labels := _clean_id_list(label_ids, "label_ids"):
                params["label_ids"] = ",".join(labels)
            if tag_list := _clean_id_list(tags, "tags"):
                params["tags"] = ",".join(tag_list)
            if sort := _clean_sort(sort_by, "sort_by", _SORT_FIELDS):
                params["sort_by"] = sort
            if order := _clean_sort(sort_order, "sort_order", _SORT_ORDERS):
                params["sort_order"] = order
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get("/api/documents", params=params)
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, dict) or not isinstance(body.get("documents"), list):
                    raise ValueError("unexpected Readur documents response shape")
                documents = [
                    _document_summary(doc) for doc in body["documents"] if isinstance(doc, dict)
                ]
                pagination = body.get("pagination") if isinstance(body.get("pagination"), dict) else {}
                meta = _page_meta(pagination.get("total"), page_offset, len(documents))
                has_more = pagination.get("has_more") if meta["total"] is None else meta["has_more"]
                if isinstance(has_more, bool) and has_more:
                    meta["next_offset"] = page_offset + len(documents)
                elif not has_more:
                    meta["next_offset"] = None
                return format_json(
                    {
                        "returned": len(documents),
                        "total": meta["total"],
                        "has_more": has_more,
                        "next_offset": meta["next_offset"],
                        "documents": documents,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing Readur documents: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def readur_documents_search(
        query: str = "",
        tags: str = "",
        mime_types: str = "",
        label_ids: str = "",
        ocr_status: str = "",
        sort_by: str = "",
        sort_order: str = "",
        limit: int = 25,
        offset: int = 0,
    ) -> str:
        """Search the user's Readur documents in simple mode (no snippets, newest first) (read-only)."""
        token = await _get_user_token(cfg)
        try:
            page_limit = _clean_int(limit, "limit", minimum=1, maximum=_MAX_LIMIT)
            page_offset = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            params: dict[str, Any] = {"limit": page_limit, "offset": page_offset}
            if query.strip():
                params["query"] = _clean_text(query, "query", 1_000)
            if tag_list := _clean_id_list(tags, "tags"):
                params["tags"] = ",".join(tag_list)
            if mime := _clean_id_list(mime_types, "mime_types"):
                params["mime_types"] = ",".join(mime)
            if labels := _clean_id_list(label_ids, "label_ids"):
                params["label_ids"] = ",".join(labels)
            if status := _clean_status(ocr_status, "ocr_status", _OCR_STATUSES):
                params["ocr_status"] = status
            if sort := _clean_sort(sort_by, "sort_by", _SORT_FIELDS):
                params["sort_by"] = sort
            if order := _clean_sort(sort_order, "sort_order", _SORT_ORDERS):
                params["sort_order"] = order
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get("/api/search", params=params)
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, dict) or not isinstance(body.get("documents"), list):
                    raise ValueError("unexpected Readur search response shape")
                results = [
                    _search_hit_summary(hit) for hit in body["documents"] if isinstance(hit, dict)
                ]
                meta = _page_meta(body.get("total"), page_offset, len(results))
                return format_json(
                    {
                        "query": params.get("query", ""),
                        "returned": len(results),
                        "total": meta["total"],
                        "has_more": meta["has_more"],
                        "next_offset": meta["next_offset"],
                        "query_time_ms": body.get("query_time_ms"),
                        "suggestions": body.get("suggestions", []),
                        "results": results,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error searching Readur: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def readur_documents_enhanced_search(
        query: str = "",
        search_mode: str = "simple",
        include_snippets: bool = True,
        snippet_length: int = 200,
        tags: str = "",
        mime_types: str = "",
        label_ids: str = "",
        ocr_status: str = "",
        sort_by: str = "",
        sort_order: str = "",
        limit: int = 25,
        offset: int = 0,
    ) -> str:
        """Search Readur documents with a mode (simple|phrase|boolean|fuzzy), relevance rank and snippets (read-only)."""
        token = await _get_user_token(cfg)
        try:
            page_limit = _clean_int(limit, "limit", minimum=1, maximum=_MAX_LIMIT)
            page_offset = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            params: dict[str, Any] = {
                "limit": page_limit,
                "offset": page_offset,
                "include_snippets": "true" if include_snippets else "false",
            }
            if mode := _clean_status(search_mode, "search_mode", _SEARCH_MODES):
                params["search_mode"] = mode
            if query.strip():
                params["query"] = _clean_text(query, "query", 1_000)
            if snippet_length != 200:
                params["snippet_length"] = _clean_int(
                    snippet_length, "snippet_length", minimum=1, maximum=2_000
                )
            if tag_list := _clean_id_list(tags, "tags"):
                params["tags"] = ",".join(tag_list)
            if mime := _clean_id_list(mime_types, "mime_types"):
                params["mime_types"] = ",".join(mime)
            if labels := _clean_id_list(label_ids, "label_ids"):
                params["label_ids"] = ",".join(labels)
            if status := _clean_status(ocr_status, "ocr_status", _OCR_STATUSES):
                params["ocr_status"] = status
            if sort := _clean_sort(sort_by, "sort_by", _SORT_FIELDS):
                params["sort_by"] = sort
            if order := _clean_sort(sort_order, "sort_order", _SORT_ORDERS):
                params["sort_order"] = order
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get("/api/search/enhanced", params=params)
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, dict) or not isinstance(body.get("documents"), list):
                    raise ValueError("unexpected Readur enhanced search response shape")
                results = [
                    _search_hit_summary(hit) for hit in body["documents"] if isinstance(hit, dict)
                ]
                meta = _page_meta(body.get("total"), page_offset, len(results))
                return format_json(
                    {
                        "query": params.get("query", ""),
                        "search_mode": params.get("search_mode", "simple"),
                        "returned": len(results),
                        "total": meta["total"],
                        "has_more": meta["has_more"],
                        "next_offset": meta["next_offset"],
                        "query_time_ms": body.get("query_time_ms"),
                        "suggestions": body.get("suggestions", []),
                        "results": results,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error searching Readur: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def readur_search_facets_get() -> str:
        """List the user's Readur MIME types and label names with document counts, for building filters (read-only)."""
        token = await _get_user_token(cfg)
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get("/api/search/facets")
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, dict):
                    raise ValueError("unexpected Readur search facets response shape")
                return format_json(
                    {"mime_types": body.get("mime_types", []), "tags": body.get("tags", [])},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error reading Readur search facets: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def readur_document_get(document_id: str) -> str:
        """Read one Readur document's metadata (file, OCR status, labels), not its text (read-only)."""
        token = await _get_user_token(cfg)
        try:
            doc_id = _clean_document_id(document_id)
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get(f"/api/documents/{quote(doc_id, safe='')}")
                resp.raise_for_status()
                doc = resp.json()
                if not isinstance(doc, dict):
                    raise ValueError("unexpected Readur document response shape")
                return format_json({"document": _document_summary(doc)}, max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Readur document: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_DELETE)
    async def readur_document_delete(document_id: str) -> str:
        """Delete one Readur document and its stored file (destructive)."""
        token = await _get_user_token(cfg)
        try:
            doc_id = _clean_document_id(document_id)
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(f"/api/documents/{quote(doc_id, safe='')}")
                resp.raise_for_status()
                return format_json({"deleted": True, "id": doc_id}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting Readur document: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def readur_document_ocr_text_get(
        document_id: str, offset: int = 0, chunk_size: int = 4_000
    ) -> str:
        """Read one Readur document's extracted OCR text in a bounded chunk; continue with next_offset (read-only)."""
        token = await _get_user_token(cfg)
        try:
            doc_id = _clean_document_id(document_id)
            start = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            chunk = _clean_int(chunk_size, "chunk_size", minimum=1, maximum=_MAX_TEXT_CHUNK)
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get(f"/api/documents/{quote(doc_id, safe='')}/ocr")
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, dict):
                    raise ValueError("unexpected Readur OCR response shape")
                text = body.get("ocr_text")
                text = text if isinstance(text, str) else ""
                piece = text[start : start + chunk]
                return format_json(
                    {
                        "document_id": body.get("id", doc_id),
                        "filename": body.get("filename"),
                        "ocr_status": body.get("ocr_status"),
                        "ocr_confidence": body.get("ocr_confidence"),
                        "has_ocr_text": body.get("has_ocr_text"),
                        "total_chars": len(text),
                        "offset": start,
                        "chunk_size": len(piece),
                        "text": piece,
                        "has_more": start + len(piece) < len(text),
                        "next_offset": start + len(piece) if start + len(piece) < len(text) else None,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error reading Readur OCR text: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_STATE)
    async def readur_document_ocr_retry(document_id: str, language: str = "") -> str:
        """Queue a Readur OCR run again for one document, optionally with another OCR language code."""
        token = await _get_user_token(cfg)
        try:
            doc_id = _clean_document_id(document_id)
            payload: dict[str, Any] = {}
            if language.strip():
                cleaned = language.strip()
                if not _LANGUAGE.fullmatch(cleaned):
                    raise ValueError("language must be a OCR language code such as 'deu'.")
                payload["language"] = cleaned
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(
                    f"/api/documents/{quote(doc_id, safe='')}/ocr/retry", json=payload
                )
                resp.raise_for_status()
                body = resp.json()
                return format_json(
                    {
                        "queued": body.get("queued"),
                        "success": body.get("success"),
                        "message": body.get("message"),
                        "document_id": doc_id,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error retrying Readur OCR: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def readur_document_retry_history_get(document_id: str) -> str:
        """List a Readur document's earlier OCR retries with reasons and timestamps (read-only)."""
        token = await _get_user_token(cfg)
        try:
            doc_id = _clean_document_id(document_id)
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get(
                    f"/api/documents/{quote(doc_id, safe='')}/ocr/retry/history"
                )
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, dict) or not isinstance(body.get("retry_history"), list):
                    raise ValueError("unexpected Readur OCR retry history response shape")
                return format_json(
                    {
                        "document_id": body.get("document_id", doc_id),
                        "total_retries": body.get("total_retries"),
                        "retry_history": body["retry_history"],
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error reading Readur OCR retry history: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def readur_labels_list(
        include_counts: bool = True, limit: int = 100, offset: int = 0
    ) -> str:
        """List the logged-in user's Readur labels with document counts, paged client-side (read-only)."""
        token = await _get_user_token(cfg)
        try:
            page_limit = _clean_int(limit, "limit", minimum=1, maximum=_MAX_LIMIT)
            page_offset = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            params: dict[str, Any] = {"include_counts": "true" if include_counts else "false"}
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get("/api/labels", params=params)
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, list):
                    raise ValueError("unexpected Readur labels response shape")
                labels = [_label_full(label) for label in body if isinstance(label, dict)]
                total = len(labels)
                page = labels[page_offset : page_offset + page_limit]
                has_more = page_offset + len(page) < total
                return format_json(
                    {
                        "returned": len(page),
                        "total": total,
                        "has_more": has_more,
                        "next_offset": page_offset + len(page) if has_more else None,
                        "labels": page,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing Readur labels: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_CREATE)
    async def readur_label_create(
        name: str, color: str, description: str = "", background_color: str = "", icon: str = ""
    ) -> str:
        """Create a Readur label owned by the logged-in user; color is required as #rrggbb."""
        token = await _get_user_token(cfg)
        try:
            payload: dict[str, Any] = {
                "name": _clean_text(name, "name", _MAX_LABEL_NAME, required=True),
                "color": _clean_label_color(color),
            }
            if description:
                payload["description"] = _clean_text(description, "description", _MAX_LABEL_DESCRIPTION)
            if background_color:
                payload["background_color"] = _clean_label_color(background_color)
            if icon:
                payload["icon"] = _clean_text(icon, "icon", _MAX_LABEL_COLOR)
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/labels", json=payload)
                resp.raise_for_status()
                label = resp.json()
                return format_json(
                    {"created": True, "label": _label_full(label)}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error creating Readur label: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_UPDATE)
    async def readur_label_update(
        label_id: str,
        name: str | None = None,
        description: str | None = None,
        color: str | None = None,
        background_color: str | None = None,
        icon: str | None = None,
    ) -> str:
        """Update a Readur label; omitted fields are unchanged, description="" clears it."""
        token = await _get_user_token(cfg)
        try:
            label_uuid = _clean_label_id(label_id)
            payload: dict[str, Any] = {}
            if name is not None:
                payload["name"] = _clean_text(name, "name", _MAX_LABEL_NAME, required=True)
            if description is not None:
                payload["description"] = _clean_text(description, "description", _MAX_LABEL_DESCRIPTION)
            if color is not None:
                payload["color"] = _clean_label_color(color)
            if background_color is not None:
                payload["background_color"] = _clean_label_color(background_color)
            if icon is not None:
                payload["icon"] = _clean_text(icon, "icon", _MAX_LABEL_COLOR)
            if not payload:
                raise ValueError("Provide at least one field to update.")
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.put(f"/api/labels/{quote(label_uuid, safe='')}", json=payload)
                resp.raise_for_status()
                return format_json(
                    {"updated": True, "label": _label_full(resp.json())}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error updating Readur label: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_DELETE)
    async def readur_label_delete(label_id: str) -> str:
        """Delete a Readur label and remove it from every document (destructive)."""
        token = await _get_user_token(cfg)
        try:
            label_uuid = _clean_label_id(label_id)
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(f"/api/labels/{quote(label_uuid, safe='')}")
                resp.raise_for_status()
                return format_json({"deleted": True, "id": label_uuid}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting Readur label: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def readur_document_labels_list(document_id: str) -> str:
        """List the labels attached to one Readur document (read-only)."""
        token = await _get_user_token(cfg)
        try:
            doc_id = _clean_document_id(document_id)
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get(f"/api/labels/documents/{quote(doc_id, safe='')}")
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, list):
                    raise ValueError("unexpected Readur document labels response shape")
                labels = [_label_full(label) for label in body if isinstance(label, dict)]
                return format_json(
                    {"count": len(labels), "labels": labels}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error reading Readur document labels: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_UPDATE)
    async def readur_document_labels_set(document_id: str, label_ids: list[str]) -> str:
        """Replace a Readur document's labels; labels not listed are removed and [] clears them (destructive)."""
        token = await _get_user_token(cfg)
        try:
            doc_id = _clean_document_id(document_id)
            cleaned = _clean_label_ids_arg(label_ids)
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.put(
                    f"/api/labels/documents/{quote(doc_id, safe='')}", json={"label_ids": cleaned}
                )
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, list):
                    raise ValueError("unexpected Readur document labels response shape")
                labels = [_label_full(label) for label in body if isinstance(label, dict)]
                return format_json(
                    {"set": True, "count": len(labels), "labels": labels}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error setting Readur document labels: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_STATE)
    async def readur_document_label_add(document_id: str, label_id: str) -> str:
        """Attach one existing Readur label to a document."""
        token = await _get_user_token(cfg)
        try:
            doc_id = _clean_document_id(document_id)
            label_uuid = _clean_label_id(label_id)
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(
                    f"/api/labels/documents/{quote(doc_id, safe='')}/labels/{quote(label_uuid, safe='')}"
                )
                resp.raise_for_status()
                body = resp.json()
                labels = [_label_full(label) for label in body if isinstance(label, dict)] if isinstance(body, list) else []
                return format_json(
                    {"added": True, "count": len(labels), "labels": labels}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error adding Readur document label: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_DELETE)
    async def readur_document_label_remove(document_id: str, label_id: str) -> str:
        """Remove one Readur label from a document (the label itself is kept)."""
        token = await _get_user_token(cfg)
        try:
            doc_id = _clean_document_id(document_id)
            label_uuid = _clean_label_id(label_id)
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(
                    f"/api/labels/documents/{quote(doc_id, safe='')}/labels/{quote(label_uuid, safe='')}"
                )
                resp.raise_for_status()
                return format_json(
                    {"removed": True, "document_id": doc_id, "label_id": label_uuid},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error removing Readur document label: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def readur_ocr_languages_list(limit: int = 100, offset: int = 0) -> str:
        """List the Readur server's available OCR languages and the user's current one, paged client-side (read-only)."""
        token = await _get_user_token(cfg)
        try:
            page_limit = _clean_int(limit, "limit", minimum=1, maximum=_MAX_LIMIT)
            page_offset = _clean_int(offset, "offset", minimum=0, maximum=_MAX_OFFSET)
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get("/api/ocr/languages")
                resp.raise_for_status()
                body = resp.json()
                if not isinstance(body, dict) or not isinstance(
                    body.get("available_languages"), list
                ):
                    raise ValueError("unexpected Readur OCR languages response shape")
                languages = [
                    {
                        "code": lang.get("code"),
                        "name": lang.get("name"),
                        "installed": lang.get("installed"),
                    }
                    for lang in body["available_languages"]
                    if isinstance(lang, dict)
                ]
                total = len(languages)
                page = languages[page_offset : page_offset + page_limit]
                has_more = page_offset + len(page) < total
                return format_json(
                    {
                        "returned": len(page),
                        "total": total,
                        "has_more": has_more,
                        "next_offset": page_offset + len(page) if has_more else None,
                        "current_user_language": body.get("current_user_language"),
                        "languages": page,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing Readur OCR languages: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def readur_document_transfer_info_get() -> str:
        """Show the raw-byte route to upload a Readur document (multipart, OCR language and labels optional) and download its original file. Never send bytes through the model."""
        return transfers.transfer_info(
            "readur",
            "document",
            {
                "id": "document UUID for downloads",
                "ocr_language": "optional OCR language code for uploads (e.g. deu)",
                "label_ids": "optional comma-separated label UUIDs to attach on upload",
            },
        )

    @mcp.tool(annotations=_READ)
    async def readur_thumbnail_transfer_info_get() -> str:
        """Show the raw-byte route to download a Readur document thumbnail image. Never send bytes through the model."""
        return transfers.transfer_info(
            "readur",
            "thumbnail",
            {"id": "document UUID for downloads"},
        )

    async def _upload_document(
        user_email: str | None,
        params: dict[str, str],
        filename: str | None,
        content_type: str,
        chunks: Any,
    ) -> dict[str, Any]:
        token = await _token_for_email(cfg, user_email)
        if not filename:
            raise ValueError("An upload filename is required (X-File-Name header or filename query param).")
        safe_name = filename.replace("\\", "/").rsplit("/", 1)[-1]
        if not safe_name or any(ord(ch) < 0x20 or ch == "\x7f" for ch in safe_name):
            raise ValueError("An upload filename with a visible stem is required.")
        # Multipart part headers are body bytes, not HTTP header lines; keep the
        # filename literal for the server (it does not percent-decode), and only
        # neutralise the quoting characters.
        safe_name = safe_name.replace('"', "'")
        ocr_language = (params.get("ocr_language") or "").strip()
        if ocr_language and not _LANGUAGE.fullmatch(ocr_language):
            raise ValueError("ocr_language must be a OCR language code such as 'deu'.")
        label_ids = _clean_label_ids_arg(
            [item.strip() for item in (params.get("label_ids") or "").split(",") if item.strip()]
        )
        boundary = secrets.token_hex(16)

        async def body() -> Any:
            header = (
                f'--{boundary}\r\nContent-Disposition: form-data; name="file"; '
                f'filename="{safe_name}"\r\nContent-Type: {content_type}\r\n\r\n'
            ).encode()
            yield header
            async for chunk in chunks:
                if chunk:
                    yield chunk
            yield b"\r\n"
            if ocr_language:
                yield (
                    f'--{boundary}\r\nContent-Disposition: form-data; name="ocr_language"\r\n\r\n'
                    f"{ocr_language}\r\n"
                ).encode()
            if label_ids:
                yield (
                    f'--{boundary}\r\nContent-Disposition: form-data; name="label_ids"\r\n\r\n'
                    f"{','.join(label_ids)}\r\n"
                ).encode()
            yield f"--{boundary}--\r\n".encode()

        async with make_async_client(
            cfg.server,
            base_url=base_url,
            headers={"Authorization": f"Bearer {token}"},
            follow_redirects=False,
            transport=transport,
        ) as client:
            resp = await client.post(
                "/api/documents",
                content=body(),
                headers={"Content-Type": f"multipart/form-data; boundary={boundary}"},
            )
            if resp.status_code in (401, 403):
                await resp.aclose()
                raise PermissionDeniedError(f"Readur denied the document upload (HTTP {resp.status_code}).")
            resp.raise_for_status()
            payload = resp.json()
            if not isinstance(payload, dict):
                raise ValueError("unexpected Readur upload response shape")
            return {
                "id": payload.get("id"),
                "filename": payload.get("filename") or safe_name,
                "file_size": payload.get("file_size"),
                "mime_type": payload.get("mime_type") or content_type,
                "status": payload.get("status"),
                "message": payload.get("message"),
                "warnings": payload.get("warnings", []),
            }

    async def _download_document(user_email: str | None, params: dict[str, str]) -> transfers.DownloadResponse:
        token = await _token_for_email(cfg, user_email)
        doc_id = _clean_document_id(params.get("id") or "", "id")
        return await _stream_download(cfg, base_url, token, transport, f"/api/documents/{quote(doc_id, safe='')}/download")

    async def _download_thumbnail(user_email: str | None, params: dict[str, str]) -> transfers.DownloadResponse:
        token = await _token_for_email(cfg, user_email)
        doc_id = _clean_document_id(params.get("id") or "", "id")
        return await _stream_download(cfg, base_url, token, transport, f"/api/documents/{quote(doc_id, safe='')}/thumbnail")

    transfers.register_upload(
        "readur",
        "document",
        lambda cfg_arg, user, params, filename, content_type, size, chunks: _upload_document(
            user.email, params, filename, content_type, chunks
        ),
        domain="knowledge",
        max_bytes=_UPLOAD_MAX_BYTES,
        content_types=None,
    )
    transfers.register_download(
        "readur", "document", lambda cfg_arg, user, params: _download_document(user.email, params),
        domain="knowledge",
    )
    transfers.register_download(
        "readur", "thumbnail", lambda cfg_arg, user, params: _download_thumbnail(user.email, params),
        domain="knowledge",
    )

    return True


async def _stream_download(
    cfg: AppConfig,
    base_url: str,
    token: str,
    transport: httpx.AsyncBaseTransport | None,
    path: str,
) -> transfers.DownloadResponse:
    client = make_async_client(
        cfg.server,
        base_url=base_url,
        headers={"Authorization": f"Bearer {token}"},
        follow_redirects=False,
        transport=transport,
    )
    resp = await client.send(client.build_request("GET", path), stream=True)
    if resp.status_code != 200:
        status = resp.status_code
        await resp.aclose()
        await client.aclose()
        return transfers.DownloadResponse(chunks=_empty(), status=status)
    content_type = (resp.headers.get("content-type") or "application/octet-stream").split(";")[0].strip()
    content_length: int | None = None
    raw_length = resp.headers.get("content-length")
    if raw_length is not None and raw_length.isdigit():
        content_length = int(raw_length)
    filename = _filename_from_content_disposition(resp.headers.get("content-disposition"))

    async def chunks() -> Any:
        try:
            async for chunk in resp.aiter_bytes():
                yield chunk
        finally:
            await resp.aclose()
            await client.aclose()

    return transfers.DownloadResponse(
        chunks=chunks(),
        status=200,
        content_type=content_type or "application/octet-stream",
        content_length=content_length,
        filename=filename,
    )


def _clean_label_color(value: str) -> str:
    cleaned = value.strip()
    if not _LABEL_COLOR.fullmatch(cleaned):
        raise ValueError("color must be a #rrggbb hex value.")
    return cleaned.lower()


async def _empty() -> Any:
    yield b""
