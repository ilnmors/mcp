"""Mastodon adapter (per-user isolated): search, timelines, statuses with media/poll,
media upload, notifications, thread context and account relationships."""

from __future__ import annotations

import asyncio
import base64
import html
import re
from collections.abc import AsyncIterator
from typing import Any
from urllib.parse import parse_qs, quote, urlsplit

import httpx
from mcp.types import ToolAnnotations

from .. import transfers
from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error

_MAX_STATUS = 10_000
_MAX_SPOILER = 1_000
_MAX_IDEMPOTENCY_KEY = 255
_VISIBILITIES = frozenset({"public", "unlisted", "private", "direct"})
# Gateway input bounds (upstream applies its own, stricter limits and their
# 422s map through unchanged): ids per request, acct/query sanity length.
_MAX_ID_ITEMS = 30
_MAX_LOOKUP = 512
# Mastodon app/validators/poll_options_validator.rb (v4.7.6): 2..4 options.
# poll_expiration_validator.rb: 5 minutes .. 1 month.
_MIN_POLL_SECONDS = 300
_MAX_POLL_SECONDS = 2_592_000
_MAX_POLL_OPTIONS = 4
# v2 media upload answers 202 while the full-size file is processed; poll briefly.
_MEDIA_POLL_INTERVAL = 0.5
_MEDIA_POLL_ATTEMPTS = 10
_DEFAULT_TRANSFER_BYTES = 100 * 1024 * 1024

_READ = ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True)
_WRITE = dict(readOnlyHint=False, openWorldHint=True)
_CREATE = ToolAnnotations(**_WRITE, destructiveHint=False, idempotentHint=False)
_UPDATE = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=True)
_DELETE = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=True)
_STATE = ToolAnnotations(**_WRITE, destructiveHint=False, idempotentHint=True)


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
    return _clean_id(value, "status_id")


def _clean_id(value: str, field: str) -> str:
    text = str(value).strip()
    if not text:
        raise ValueError(f"{field} is required")
    if len(text) > 128:
        raise ValueError(f"{field} is too long")
    return quote(text, safe="")


def _id_list(value: str, field: str) -> list[str]:
    """Split a comma/newline separated id string into clean items."""
    items = [item.strip() for item in re.split(r"[,\n]", str(value or "")) if item.strip()]
    if not items:
        raise ValueError(f"{field} is required")
    if len(items) > _MAX_ID_ITEMS:
        raise ValueError(f"{field} accepts at most {_MAX_ID_ITEMS} items")
    if any(len(item) > 128 for item in items):
        raise ValueError(f"each {field} entry is too long")
    return items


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
        "media_count": len(status.get("media_attachments") or []),
    }


def _account_summary(account: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": account.get("id"),
        "acct": account.get("acct"),
        "display_name": account.get("display_name"),
        "note": _strip_html(account.get("note", "")),
        "url": account.get("url"),
        "locked": account.get("locked"),
        "bot": account.get("bot"),
        "created_at": account.get("created_at"),
        "followers_count": account.get("followers_count"),
        "following_count": account.get("following_count"),
        "statuses_count": account.get("statuses_count"),
    }


def _notification_summary(notification: dict[str, Any]) -> dict[str, Any]:
    status = notification.get("status")
    summary: dict[str, Any] = {
        "id": notification.get("id"),
        "type": notification.get("type"),
        "created_at": notification.get("created_at"),
        "account": (notification.get("account") or {}).get("acct"),
    }
    if isinstance(status, dict):
        summary["status_id"] = status.get("id")
        summary["status_content"] = _strip_html(status.get("content", ""))
    return summary


def _media_form_fields(status: str, media_ids: list[str], poll_options: list[str],
                       poll_expires_in: int, poll_multiple: bool, poll_hide_totals: bool,
                       extra: dict[str, str]) -> dict[str, Any]:
    """Build the form fields of a status create/edit body (arrays as repeated keys)."""
    data: dict[str, Any] = dict(extra)
    if status:
        data["status"] = status
    if media_ids:
        data["media_ids[]"] = media_ids
    if poll_options:
        data["poll[options][]"] = poll_options
        data["poll[expires_in]"] = str(poll_expires_in)
        if poll_multiple:
            data["poll[multiple]"] = "true"
        if poll_hide_totals:
            data["poll[hide_totals]"] = "true"
    return data


def _validate_media_and_poll(status: str, media_ids: str, poll_options: str,
                             poll_expires_in: int) -> tuple[list[str], list[str]]:
    """Shared create/edit validation for media attachment and poll parameters."""
    media = _id_list(media_ids, "media_ids") if media_ids.strip() else []
    options = [option.strip() for option in re.split(r"[,\n]", str(poll_options or "")) if option.strip()]
    if media and options:
        raise ValueError("media_ids and poll_options cannot be combined (Mastodon allows only one)")
    if not status and not media:
        raise ValueError("status is required unless media_ids are attached")
    if options:
        if len(options) < 2:
            raise ValueError("poll_options needs at least 2 options")
        if len(options) > _MAX_POLL_OPTIONS:
            raise ValueError(f"poll_options accepts at most {_MAX_POLL_OPTIONS} options")
        if len(set(options)) != len(options):
            raise ValueError("poll_options must be distinct")
        if not (_MIN_POLL_SECONDS <= poll_expires_in <= _MAX_POLL_SECONDS):
            raise ValueError(
                f"poll_expires_in must be between {_MIN_POLL_SECONDS} and {_MAX_POLL_SECONDS} seconds"
            )
    return media, options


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

    async def _status_page(path: str, key: str, limit: int, max_id: str, since_id: str, min_id: str, *, local: bool = False, extra: dict[str, str] | None = None) -> str:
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
            params.update(extra or {})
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
    async def mastodon_bookmarks_list(limit: int = 15, max_id: str = "", since_id: str = "", min_id: str = "") -> str:
        """Read bookmarks with opaque Link-header cursors; IDs may differ from status IDs."""
        return await _status_page("/api/v1/bookmarks", "bookmarks", limit, max_id, since_id, min_id)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def mastodon_home_statuses_list(limit: int = 20, max_id: str = "", since_id: str = "", min_id: str = "") -> str:
        """Read the logged-in user's home timeline with older/newer pagination cursors."""
        return await _status_page("/api/v1/timelines/home", "statuses", limit, max_id, since_id, min_id)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def mastodon_local_statuses_list(limit: int = 20, max_id: str = "", since_id: str = "", min_id: str = "") -> str:
        """Read public statuses from this instance only, using pagination cursors."""
        return await _status_page("/api/v1/timelines/public", "statuses", limit, max_id, since_id, min_id, local=True)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def mastodon_public_statuses_list(limit: int = 20, max_id: str = "", since_id: str = "", min_id: str = "") -> str:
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
        status: str = "",
        visibility: str = "",
        spoiler_text: str = "",
        sensitive: bool = False,
        idempotency_key: str = "",
        in_reply_to_id: str = "",
        language: str = "",
        media_ids: str = "",
        poll_options: str = "",
        poll_expires_in: int = 86400,
        poll_multiple: bool = False,
        poll_hide_totals: bool = False,
    ) -> str:
        """Publish a Mastodon status as the logged-in user, optionally with media IDs (from the media upload) or a poll (write)."""
        token = await _get_user_token(cfg)
        try:
            text = _require_status(status, "status") if status.strip() else ""
            if text and len(text) > _MAX_STATUS:
                raise ValueError(f"status must be at most {_MAX_STATUS} characters")
            clean_visibility = visibility.strip().lower()
            if clean_visibility and clean_visibility not in _VISIBILITIES:
                raise ValueError("visibility must be one of: public, unlisted, private, direct")
            if spoiler_text and len(spoiler_text) > _MAX_SPOILER:
                raise ValueError(f"spoiler_text must be at most {_MAX_SPOILER} characters")
            if idempotency_key and len(idempotency_key) > _MAX_IDEMPOTENCY_KEY:
                raise ValueError(f"idempotency_key must be at most {_MAX_IDEMPOTENCY_KEY} characters")
            media, poll = _validate_media_and_poll(text, media_ids, poll_options, poll_expires_in)
            data: dict[str, Any] = _media_form_fields(
                text, media, poll, poll_expires_in, poll_multiple, poll_hide_totals,
                {"visibility": clean_visibility} if clean_visibility else {},
            )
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
    async def mastodon_status_update(
        status_id: str,
        status: str = "",
        spoiler_text: str | None = None,
        sensitive: bool | None = None,
        language: str | None = None,
        media_ids: str = "",
        poll_options: str = "",
        poll_expires_in: int = 86400,
        poll_multiple: bool = False,
        poll_hide_totals: bool = False,
    ) -> str:
        """Edit a Mastodon status owned by the logged-in user, optionally replacing its media or poll (write)."""
        token = await _get_user_token(cfg)
        try:
            sid = _status_id(status_id)
            text = _require_status(status) if status.strip() else ""
            if text and len(text) > _MAX_STATUS:
                raise ValueError(f"status must be at most {_MAX_STATUS} characters")
            if spoiler_text is not None and len(spoiler_text) > _MAX_SPOILER:
                raise ValueError(f"spoiler_text must be at most {_MAX_SPOILER} characters")
            media, poll = _validate_media_and_poll(text, media_ids, poll_options, poll_expires_in)
            data: dict[str, Any] = _media_form_fields(
                text, media, poll, poll_expires_in, poll_multiple, poll_hide_totals, {},
            )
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

    @mcp.tool(annotations=_READ)
    async def mastodon_notifications_list(
        limit: int = 40,
        max_id: str = "",
        since_id: str = "",
        min_id: str = "",
        types: str = "",
        exclude_types: str = "",
        account_id: str = "",
    ) -> str:
        """Read the logged-in user's Mastodon notifications with Link-header cursors and type filters (read-only)."""
        token = await _get_user_token(cfg)
        try:
            params: list[tuple[str, str]] = [("limit", str(max(1, min(limit, 80))))]
            for name, value in (("max_id", max_id), ("since_id", since_id), ("min_id", min_id), ("account_id", account_id)):
                value = value.strip()
                if value:
                    if len(value) > 128:
                        raise ValueError(f"{name} must be at most 128 characters")
                    params.append((name, value))
            for raw, key in ((types, "types[]"), (exclude_types, "exclude_types[]")):
                for item in (part.strip() for part in raw.split(",")):
                    if item:
                        if len(item) > 64:
                            raise ValueError(f"{key.rstrip('[]')} entries are too long")
                        params.append((key, item))
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_read_headers(token),
                follow_redirects=False, transport=transport,
            ) as client:
                resp = await client.get("/api/v1/notifications", params=params)
                resp.raise_for_status()
                items = [_notification_summary(notification) for notification in resp.json()]
                cursors: dict[str, Any] = {}
                for relation, parameter, output in (("next", "max_id", "next_max_id"), ("prev", "min_id", "prev_min_id")):
                    link = resp.links.get(relation, {}).get("url", "")
                    cursors[output] = parse_qs(urlsplit(link).query).get(parameter, [None])[0]
                return format_json({"count": len(items), "notifications": items, **cursors}, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing Mastodon notifications: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_STATE)
    async def mastodon_notification_dismiss(notification_id: str) -> str:
        """Dismiss (remove) a single Mastodon notification for the logged-in user (write)."""
        token = await _get_user_token(cfg)
        try:
            nid = _clean_id(notification_id, "notification_id")
        except ValueError as exc:
            return f"Error dismissing Mastodon notification: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_read_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(f"/api/v1/notifications/{nid}/dismiss")
                _raise_for_write(resp)
                return format_json(
                    {"id": notification_id.strip(), "dismissed": True},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error dismissing Mastodon notification: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def mastodon_status_context_get(status_id: str, limit: int = 20) -> str:
        """Read a Mastodon status's thread ancestors and descendants, bounded per side (read-only)."""
        token = await _get_user_token(cfg)
        try:
            sid = _status_id(status_id)
            per_side = max(1, min(limit, 60))
        except ValueError as exc:
            return f"Error reading Mastodon thread: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_read_headers(token), transport=transport
            ) as client:
                resp = await client.get(f"/api/v1/statuses/{sid}/context")
                resp.raise_for_status()
                context = resp.json()
                ancestors = [_status_summary(s) for s in context.get("ancestors") or []]
                descendants = [_status_summary(s) for s in context.get("descendants") or []]
                return format_json(
                    {
                        "ancestors": ancestors[:per_side],
                        "ancestors_total": len(ancestors),
                        "descendants": descendants[:per_side],
                        "descendants_total": len(descendants),
                        "truncated": len(ancestors) > per_side or len(descendants) > per_side,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error reading Mastodon thread: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def mastodon_account_get(acct: str) -> str:
        """Look up one Mastodon account by username or user@domain address (read-only)."""
        token = await _get_user_token(cfg)
        try:
            value = str(acct).strip().lstrip("@")
            if not value:
                raise ValueError("acct is required")
            if len(value) > _MAX_LOOKUP:
                raise ValueError("acct is too long")
        except ValueError as exc:
            return f"Error looking up Mastodon account: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_read_headers(token), transport=transport
            ) as client:
                resp = await client.get("/api/v1/accounts/lookup", params={"acct": value})
                resp.raise_for_status()
                return format_json(_account_summary(resp.json()), max_chars=max_chars)
        except Exception as exc:
            return f"Error looking up Mastodon account: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def mastodon_accounts_search(
        query: str,
        limit: int = 20,
        offset: int = 0,
        resolve: bool = False,
        following: bool = False,
    ) -> str:
        """Search Mastodon accounts by username or display name, with offset paging (read-only)."""
        token = await _get_user_token(cfg)
        try:
            text = str(query).strip()
            if not text:
                raise ValueError("query is required")
            if len(text) > _MAX_LOOKUP:
                raise ValueError("query is too long")
            page_size = max(1, min(limit, 80))
            offset = max(0, min(int(offset), 960))
        except ValueError as exc:
            return f"Error searching Mastodon accounts: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_read_headers(token), transport=transport
            ) as client:
                resp = await client.get("/api/v1/accounts/search", params={
                    "q": text,
                    # One extra row detects has_more without inventing totals.
                    "limit": page_size + 1,
                    "offset": offset,
                    "resolve": "true" if resolve else "false",
                    "following": "true" if following else "false",
                })
                resp.raise_for_status()
                accounts = resp.json()
                page = accounts[:page_size]
                has_more = len(accounts) > len(page)
                return format_json(
                    {
                        "query": text,
                        "offset": offset,
                        "count": len(page),
                        "accounts": [_account_summary(account) for account in page],
                        "has_more": has_more,
                        "next_offset": offset + len(page) if has_more else None,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error searching Mastodon accounts: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def mastodon_account_statuses_list(
        account_id: str,
        limit: int = 20,
        max_id: str = "",
        since_id: str = "",
        min_id: str = "",
        only_media: bool = False,
        exclude_replies: bool = False,
        exclude_reblogs: bool = False,
        pinned: bool = False,
        tagged: str = "",
    ) -> str:
        """Read one Mastodon account's statuses with cursor paging and filters (read-only)."""
        try:
            aid = _clean_id(account_id, "account_id")
        except ValueError as exc:
            return f"Error listing Mastodon account statuses: {exc}"
        extra: dict[str, str] = {}
        if only_media:
            extra["only_media"] = "true"
        if exclude_replies:
            extra["exclude_replies"] = "true"
        if exclude_reblogs:
            extra["exclude_reblogs"] = "true"
        if pinned:
            extra["pinned"] = "true"
        tagged = tagged.strip().lstrip("#")
        if tagged:
            if len(tagged) > 128:
                return "Error listing Mastodon account statuses: tagged must be at most 128 characters"
            extra["tagged"] = tagged
        return await _status_page(f"/api/v1/accounts/{aid}/statuses", "statuses", limit, max_id, since_id, min_id, extra=extra)

    async def _relationship_change(aid: str, action: str, label: str) -> str:
        token = await _get_user_token(cfg)
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_read_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(f"/api/v1/accounts/{aid}/{action}")
                _raise_for_write(resp)
                relationship = _json_body(resp)
                return format_json(
                    {"account_id": aid, "relationship": relationship},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error updating Mastodon {label}: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_STATE)
    async def mastodon_account_follow(account_id: str) -> str:
        """Follow a Mastodon account as the logged-in user (write)."""
        try:
            aid = _clean_id(account_id, "account_id")
        except ValueError as exc:
            return f"Error following Mastodon account: {exc}"
        return await _relationship_change(aid, "follow", "follow")

    @mcp.tool(annotations=_STATE)
    async def mastodon_account_unfollow(account_id: str) -> str:
        """Unfollow a Mastodon account as the logged-in user (write)."""
        try:
            aid = _clean_id(account_id, "account_id")
        except ValueError as exc:
            return f"Error unfollowing Mastodon account: {exc}"
        return await _relationship_change(aid, "unfollow", "follow")

    @mcp.tool(annotations=_READ)
    async def mastodon_relationships_list(account_ids: str) -> str:
        """Check the logged-in user's relationships with the given Mastodon account IDs, comma-separated (read-only)."""
        token = await _get_user_token(cfg)
        try:
            ids = _id_list(account_ids, "account_ids")
        except ValueError as exc:
            return f"Error reading Mastodon relationships: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_read_headers(token), transport=transport
            ) as client:
                resp = await client.get("/api/v1/accounts/relationships", params=[("id[]", i) for i in ids])
                resp.raise_for_status()
                relationships = resp.json()
                return format_json(
                    {"count": len(relationships), "relationships": relationships},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error reading Mastodon relationships: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def mastodon_media_transfer_info_get() -> str:
        """Get the authenticated raw upload endpoint and params for Mastodon media attachments; file bytes never pass through model messages."""
        return transfers.transfer_info("mastodon", "media", {
            "description": "optional plain-text accessibility description of the media",
            "focus": "optional focal point, two comma-separated numbers in -1.0..1.0, e.g. 0.5,-0.3",
        })

    media_max_bytes = int(
        cfg.service_cfg("mastodon").get("transfer_max_bytes", _DEFAULT_TRANSFER_BYTES)
    )

    async def _media_upload_handler(
        cfg_: AppConfig,
        user: Any,
        params: dict[str, str],
        filename: str | None,
        content_type: str,
        size: int,
        chunks: AsyncIterator[bytes],
    ) -> dict[str, Any]:
        token = await _get_user_token(cfg)
        description = (params.get("description") or "").strip()
        focus_raw = (params.get("focus") or "").strip()
        focus_param = ""
        if focus_raw:
            parts = focus_raw.split(",")
            try:
                x, y = (float(part) for part in parts)
            except (ValueError, TypeError):
                raise ValueError("focus must be two comma-separated numbers, e.g. 0.5,-0.3")
            if len(parts) != 2 or not (-1.0 <= x <= 1.0 and -1.0 <= y <= 1.0):
                raise ValueError("focus must be two comma-separated numbers between -1.0 and 1.0")
            focus_param = f"{x},{y}"
        upload_name = (filename or params.get("filename") or "").strip() or None
        safe_name = (upload_name or "upload").replace('"', "").replace("\r", "").replace("\n", "")
        boundary = base64.b64encode(b"ilnmors-mastodon").decode().rstrip("=")

        async def body() -> AsyncIterator[bytes]:
            if description:
                yield (
                    f'--{boundary}\r\nContent-Disposition: form-data; name="description"'
                    f"\r\n\r\n{description}\r\n"
                ).encode()
            if focus_param:
                yield (
                    f'--{boundary}\r\nContent-Disposition: form-data; name="focus"'
                    f"\r\n\r\n{focus_param}\r\n"
                ).encode()
            yield (
                f'--{boundary}\r\nContent-Disposition: form-data; name="file"; '
                f'filename="{safe_name}"\r\nContent-Type: {content_type}\r\n\r\n'
            ).encode()
            async for chunk in chunks:
                yield chunk
            yield f"\r\n--{boundary}--\r\n".encode()

        async with make_async_client(
            cfg.server,
            base_url=base_url,
            headers={"Authorization": f"Bearer {token}", "Accept": "application/json"},
            transport=transport,
            follow_redirects=False,
        ) as client:
            resp = await client.post(
                "/api/v2/media",
                content=body(),
                headers={"Content-Type": f"multipart/form-data; boundary={boundary}"},
            )
            if resp.status_code in (401, 403):
                raise PermissionDeniedError(
                    f"Mastodon rejected the media upload (HTTP {resp.status_code})."
                )
            if 400 <= resp.status_code < 500:
                detail = _body_message(resp)
                raise ValueError(
                    f"Mastodon rejected the media upload (HTTP {resp.status_code}"
                    f"{': ' + detail if detail else ''})."
                )
            resp.raise_for_status()
            attachment = resp.json()
            if not isinstance(attachment, dict) or not attachment.get("id"):
                raise ValueError("unexpected Mastodon media upload response shape")
            # 202 means the full-size file is still processing; poll until done.
            if resp.status_code == 202 and not attachment.get("url"):
                attachment = await _poll_media(client, str(attachment["id"]), attachment)
            return {
                "id": attachment.get("id"),
                "type": attachment.get("type"),
                "url": attachment.get("url"),
                "preview_url": attachment.get("preview_url"),
                "processed": bool(attachment.get("url")),
                "bytes": size,
                "filename": upload_name or "",
            }

    async def _poll_media(client: httpx.AsyncClient, media_id: str, attachment: dict[str, Any]) -> dict[str, Any]:
        for _ in range(_MEDIA_POLL_ATTEMPTS):
            await asyncio.sleep(_MEDIA_POLL_INTERVAL)
            resp = await client.get(f"/api/v1/media/{quote(media_id, safe='')}")
            if resp.status_code == 206:
                continue  # still processing
            if resp.status_code in (401, 403):
                raise PermissionDeniedError(
                    f"Mastodon rejected the media poll (HTTP {resp.status_code})."
                )
            if resp.status_code == 422:
                detail = _body_message(resp) or "processing failed"
                raise ValueError(f"Mastodon failed to process the media: {detail}")
            resp.raise_for_status()
            try:
                polled = resp.json()
            except Exception:
                continue
            if isinstance(polled, dict) and polled.get("url"):
                return polled
            if isinstance(polled, dict) and polled.get("id"):
                attachment = polled
        return attachment  # still processing; processed stays False

    transfers.register_upload(
        "mastodon", "media", _media_upload_handler, domain="home", max_bytes=media_max_bytes
    )

    return True
