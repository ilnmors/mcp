"""Mastodon adapter (per-user isolated): search/bookmarks plus status and reaction writes."""

from __future__ import annotations

import html
import re
from typing import Any
from urllib.parse import parse_qs, quote, urlsplit

import httpx
from mcp.types import ToolAnnotations

from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error

_MAX_STATUS = 10_000
_MAX_SPOILER = 1_000
_MAX_IDEMPOTENCY_KEY = 255
_VISIBILITIES = frozenset({"public", "unlisted", "private", "direct"})


def _strip_html(raw_html: str) -> str:
    return re.sub(r"\s+", " ", html.unescape(re.sub(r"<[^>]+>", " ", raw_html or ""))).strip()


def is_enabled(cfg: AppConfig) -> bool:
    scfg = cfg.service_cfg("mastodon")
    return bool(scfg.get("base_url")) and cfg.has_any_user_for("mastodon", "token")


async def _get_user_token(cfg: AppConfig) -> str:
    email = require_user_email(cfg.server.require_user_header)
    ucfg = await cfg.aget_user_service_cfg(email, "mastodon")
    token = resolve_secret(ucfg, "token") if ucfg else None
    if not token:
        raise PermissionDeniedError(f"Mastodon is not configured for user {email}.")
    return token


def _status_id(value: str) -> str:
    text = str(value).strip()
    if not text:
        raise ValueError("status_id is required")
    if len(text) > 128:
        raise ValueError("status_id is too long")
    return quote(text, safe="")


def _require_status(value: str, field: str = "status") -> str:
    text = str(value).strip()
    if not text:
        raise ValueError(f"{field} is required")
    if len(text) > _MAX_STATUS:
        raise ValueError(f"{field} must be at most {_MAX_STATUS} characters")
    return text


def _body_message(resp: httpx.Response) -> str:
    try:
        payload = resp.json()
    except Exception:
        return (resp.text or "").strip()[:300]
    if isinstance(payload, dict):
        detail = payload.get("error") or payload.get("message")
        if detail:
            return str(detail)[:300]
    return ""


def _raise_for_write(resp: httpx.Response) -> None:
    if 300 <= resp.status_code < 400:
        raise RuntimeError(f"HTTP {resp.status_code} redirect refused")
    if resp.status_code in (409, 412):
        detail = _body_message(resp) or "conflict"
        raise RuntimeError(f"HTTP {resp.status_code} conflict: {detail}")
    if resp.status_code >= 400:
        detail = _body_message(resp)
        raise RuntimeError(f"HTTP {resp.status_code}: {detail}" if detail else f"HTTP {resp.status_code}")
    resp.raise_for_status()


def _json_body(resp: httpx.Response) -> Any:
    if resp.status_code == 204 or not resp.content:
        return {}
    return resp.json()


def _status_summary(status: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": status.get("id"),
        "created_at": status.get("created_at"),
        "edited_at": status.get("edited_at"),
        "visibility": status.get("visibility"),
        "account": (status.get("account") or {}).get("acct"),
        "content": _strip_html(status.get("content", "")),
        "spoiler_text": status.get("spoiler_text"),
        "url": status.get("url"),
        "favourited": status.get("favourited"),
        "bookmarked": status.get("bookmarked"),
    }


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("mastodon")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    def _read_headers(token: str) -> dict[str, str]:
        return {"Authorization": f"Bearer {token}", "Accept": "application/json"}

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def mastodon_search(query: str, limit: int = 10) -> str:
        """Search Mastodon statuses visible to the logged-in user (read-only)."""
        token = await _get_user_token(cfg)
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers={"Authorization": f"Bearer {token}"},
                transport=transport,
            ) as client:
                resp = await client.get(
                    "/api/v2/search",
                    params={"q": query, "type": "statuses", "limit": max(1, min(limit, 20))},
                )
                resp.raise_for_status()
                statuses = [
                    {
                        "id": s.get("id"),
                        "created_at": s.get("created_at"),
                        "account": (s.get("account") or {}).get("acct"),
                        "content": _strip_html(s.get("content", "")),
                        "url": s.get("url"),
                    }
                    for s in resp.json().get("statuses", [])
                ]
                return format_json({"query": query, "count": len(statuses), "statuses": statuses}, max_chars=max_chars)
        except Exception as exc:
            return f"Error searching Mastodon: {sanitize_error(exc, (token,))}"

    async def _status_page(path: str, key: str, limit: int, max_id: str, since_id: str, min_id: str, *, local: bool = False) -> str:
        token = await _get_user_token(cfg)
        try:
            params: dict[str, Any] = {"limit": max(1, min(limit, 40))}
            for name, value in (("max_id", max_id), ("since_id", since_id), ("min_id", min_id)):
                if value.strip():
                    if len(value.strip()) > 128:
                        raise ValueError(f"{name} must be at most 128 characters")
                    params[name] = value.strip()
            if local:
                params["local"] = "true"
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_read_headers(token),
                follow_redirects=False, transport=transport,
            ) as client:
                resp = await client.get(path, params=params)
                resp.raise_for_status()
                items = [_status_summary(status) for status in resp.json()]
                cursors = {}
                for relation, parameter, output in (("next", "max_id", "next_max_id"), ("prev", "min_id", "prev_min_id")):
                    link = resp.links.get(relation, {}).get("url", "")
                    cursors[output] = parse_qs(urlsplit(link).query).get(parameter, [None])[0]
                return format_json({"count": len(items), key: items, **cursors}, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing Mastodon {key}: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def mastodon_bookmarks(limit: int = 15, max_id: str = "", since_id: str = "", min_id: str = "") -> str:
        """Read bookmarks with opaque Link-header cursors; IDs may differ from status IDs."""
        return await _status_page("/api/v1/bookmarks", "bookmarks", limit, max_id, since_id, min_id)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def mastodon_timeline_home(limit: int = 20, max_id: str = "", since_id: str = "", min_id: str = "") -> str:
        """Read the logged-in user's home timeline with older/newer pagination cursors."""
        return await _status_page("/api/v1/timelines/home", "statuses", limit, max_id, since_id, min_id)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def mastodon_timeline_local(limit: int = 20, max_id: str = "", since_id: str = "", min_id: str = "") -> str:
        """Read public statuses from this instance only, using pagination cursors."""
        return await _status_page("/api/v1/timelines/public", "statuses", limit, max_id, since_id, min_id, local=True)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def mastodon_timeline_public(limit: int = 20, max_id: str = "", since_id: str = "", min_id: str = "") -> str:
        """Read the public timeline visible to the user with pagination cursors."""
        return await _status_page("/api/v1/timelines/public", "statuses", limit, max_id, since_id, min_id)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def mastodon_status_get(status_id: str) -> str:
        """Get one Mastodon status visible to the logged-in user (read-only)."""
        token = await _get_user_token(cfg)
        try:
            sid = _status_id(status_id)
        except ValueError as exc:
            return f"Error reading Mastodon status: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_read_headers(token), transport=transport
            ) as client:
                resp = await client.get(f"/api/v1/statuses/{sid}")
                resp.raise_for_status()
                return format_json(_status_summary(resp.json()), max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Mastodon status: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=False,
            idempotentHint=False,
            openWorldHint=True,
        )
    )
    async def mastodon_status_create(
        status: str,
        visibility: str = "",
        spoiler_text: str = "",
        sensitive: bool = False,
        idempotency_key: str = "",
        in_reply_to_id: str = "",
        language: str = "",
    ) -> str:
        """Publish a Mastodon status as the logged-in user with optional visibility and Idempotency-Key (write)."""
        token = await _get_user_token(cfg)
        try:
            text = _require_status(status)
            clean_visibility = visibility.strip().lower()
            if clean_visibility and clean_visibility not in _VISIBILITIES:
                raise ValueError("visibility must be one of: public, unlisted, private, direct")
            if spoiler_text and len(spoiler_text) > _MAX_SPOILER:
                raise ValueError(f"spoiler_text must be at most {_MAX_SPOILER} characters")
            if idempotency_key and len(idempotency_key) > _MAX_IDEMPOTENCY_KEY:
                raise ValueError(f"idempotency_key must be at most {_MAX_IDEMPOTENCY_KEY} characters")
            data: dict[str, str] = {"status": text}
            if clean_visibility:
                data["visibility"] = clean_visibility
            if spoiler_text:
                data["spoiler_text"] = spoiler_text
            if sensitive:
                data["sensitive"] = "true"
            if in_reply_to_id.strip():
                data["in_reply_to_id"] = in_reply_to_id.strip()[:128]
            if language.strip():
                data["language"] = language.strip()[:16]
        except ValueError as exc:
            return f"Error publishing Mastodon status: {exc}"
        headers = _read_headers(token)
        clean_idempotency_key = idempotency_key.strip()
        if clean_idempotency_key:
            headers["Idempotency-Key"] = clean_idempotency_key
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/v1/statuses", data=data)
                _raise_for_write(resp)
                created = _json_body(resp)
                return format_json(
                    {
                        "id": created.get("id") if isinstance(created, dict) else None,
                        "status": _status_summary(created) if isinstance(created, dict) else created,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error publishing Mastodon status: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def mastodon_status_edit(
        status_id: str,
        status: str,
        spoiler_text: str | None = None,
        sensitive: bool | None = None,
        language: str | None = None,
    ) -> str:
        """Edit a Mastodon status owned by the logged-in user (write)."""
        token = await _get_user_token(cfg)
        try:
            sid = _status_id(status_id)
            text = _require_status(status)
            if spoiler_text is not None and len(spoiler_text) > _MAX_SPOILER:
                raise ValueError(f"spoiler_text must be at most {_MAX_SPOILER} characters")
            data: dict[str, str] = {"status": text}
            if spoiler_text is not None:
                data["spoiler_text"] = spoiler_text
            if sensitive is not None:
                data["sensitive"] = "true" if sensitive else "false"
            if language is not None and language.strip():
                data["language"] = language.strip()[:16]
        except ValueError as exc:
            return f"Error editing Mastodon status: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_read_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.put(f"/api/v1/statuses/{sid}", data=data)
                _raise_for_write(resp)
                updated = _json_body(resp)
                return format_json(
                    {
                        "id": updated.get("id", status_id.strip()) if isinstance(updated, dict) else status_id.strip(),
                        "status": _status_summary(updated) if isinstance(updated, dict) else updated,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error editing Mastodon status: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def mastodon_status_delete(status_id: str) -> str:
        """Delete a Mastodon status owned by the logged-in user (write)."""
        token = await _get_user_token(cfg)
        try:
            sid = _status_id(status_id)
        except ValueError as exc:
            return f"Error deleting Mastodon status: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_read_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(f"/api/v1/statuses/{sid}")
                _raise_for_write(resp)
                return format_json(
                    {"id": status_id.strip(), "deleted": True},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error deleting Mastodon status: {sanitize_error(exc, (token,))}"

    async def _reaction(sid: str, action: str, label: str) -> str:
        token = await _get_user_token(cfg)
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_read_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(f"/api/v1/statuses/{sid}/{action}")
                _raise_for_write(resp)
                result = _json_body(resp)
                return format_json(
                    {
                        "id": result.get("id", sid) if isinstance(result, dict) else sid,
                        label: _status_summary(result) if isinstance(result, dict) else result,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error updating Mastodon {label}: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=False,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def mastodon_status_bookmark(status_id: str, bookmarked: bool = True) -> str:
        """Bookmark or unbookmark a Mastodon status for the logged-in user (write)."""
        try:
            sid = _status_id(status_id)
        except ValueError as exc:
            return f"Error updating Mastodon bookmark: {exc}"
        return await _reaction(sid, "bookmark" if bookmarked else "unbookmark", "bookmark")

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=False,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def mastodon_status_favourite(status_id: str, favourited: bool = True) -> str:
        """Favourite or unfavourite a Mastodon status for the logged-in user (write)."""
        try:
            sid = _status_id(status_id)
        except ValueError as exc:
            return f"Error updating Mastodon favourite: {exc}"
        return await _reaction(sid, "favourite" if favourited else "unfavourite", "favourite")

    return True
