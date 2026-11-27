"""Outline adapter (per-user isolated, read-only): collections and documents."""

from __future__ import annotations

from typing import Any

import httpx

from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error, truncate_text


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


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("outline")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    @mcp.tool()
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

    @mcp.tool()
    async def outline_search(query: str, collection_id: str = "", limit: int = 10) -> str:
        """Search Outline documents visible to the logged-in user (read-only)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Content-Type": "application/json"}
        payload: dict[str, Any] = {"query": query, "limit": max(1, min(limit, 25))}
        if collection_id:
            payload["collectionId"] = collection_id
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.post("/api/documents.search", json=payload)
                resp.raise_for_status()
                items = []
                for hit in resp.json().get("data", []):
                    doc = hit.get("document", {})
                    items.append(
                        {
                            "id": doc.get("id"),
                            "title": doc.get("title"),
                            "collectionId": doc.get("collectionId"),
                            "updatedAt": doc.get("updatedAt"),
                            "context": hit.get("context"),
                        }
                    )
                return format_json({"query": query, "count": len(items), "results": items}, max_chars=max_chars)
        except Exception as exc:
            return f"Error searching Outline: {sanitize_error(exc, (token,))}"

    @mcp.tool()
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

    return True
