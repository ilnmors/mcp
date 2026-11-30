"""Kaneo adapter (per-user isolated): workspaces, projects, and tasks."""

from __future__ import annotations

import base64
import math
import re
from datetime import date, datetime, timezone
from typing import Any
from urllib.parse import quote

import httpx
from mcp import types as mcp_types

from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error

_REDIRECT_STATUSES = frozenset({301, 302, 303, 307, 308})
_PRIORITIES = frozenset({"no-priority", "low", "medium", "high", "urgent"})
_SLUG_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,63}$")
_MAX_TITLE_CHARS = 512
_MAX_DESCRIPTION_CHARS = 20000
_MAX_COMMENT_CHARS = 10000
_MAX_ID_CHARS = 128


def _read_annotations() -> mcp_types.ToolAnnotations:
    return mcp_types.ToolAnnotations(readOnlyHint=True, openWorldHint=True)


def _write_annotations(*, destructive: bool, idempotent: bool) -> mcp_types.ToolAnnotations:
    return mcp_types.ToolAnnotations(
        readOnlyHint=False,
        destructiveHint=destructive,
        idempotentHint=idempotent,
        openWorldHint=True,
    )


def _board_body(payload: Any) -> Any:
    """Unwrap Kaneo's `{data: ..., pagination: ...}` envelope for board-shaped payloads."""
    if isinstance(payload, dict) and isinstance(payload.get("data"), (dict, list)):
        return payload["data"]
    return payload


def _board_pagination(payload: Any) -> dict[str, Any]:
    if not isinstance(payload, dict):
        return {}
    pagination = payload.get("pagination")
    return pagination if isinstance(pagination, dict) else {}


def _board_columns(payload: Any) -> list[dict[str, Any]]:
    """Column metadata from a board response (all columns are present, even when a page is empty)."""
    body = _board_body(payload)
    columns: list[dict[str, Any]] = []
    if isinstance(body, dict) and isinstance(body.get("columns"), list):
        for column in body["columns"]:
            if not isinstance(column, dict):
                continue
            slug = str(column.get("slug") or column.get("id") or "").strip()
            if not slug:
                continue
            columns.append(
                {
                    "id": column.get("id") or slug,
                    "slug": slug,
                    "name": column.get("name") or slug,
                    "position": column.get("position"),
                    "icon": column.get("icon"),
                    "color": column.get("color"),
                    "is_final": column.get("isFinal"),
                    "virtual": False,
                }
            )
    return columns


def _virtual_statuses() -> list[dict[str, Any]]:
    """Reserved task statuses that live outside the board columns."""
    return [
        {"id": "planned", "slug": "planned", "name": "Planned", "position": None, "virtual": True},
        {"id": "archived", "slug": "archived", "name": "Archived", "position": None, "virtual": True},
    ]


def _resolve_status(columns: list[dict[str, Any]], requested: str) -> dict[str, Any]:
    want = requested.strip().casefold()
    candidates = list(columns) + _virtual_statuses()
    for column in candidates:
        values = {
            str(column.get("id") or "").casefold(),
            str(column.get("slug") or "").casefold(),
            str(column.get("name") or "").casefold(),
        }
        if want and want in values:
            return column
    valid = ", ".join(
        f"{column.get('slug')} ({column.get('name')})" for column in candidates if column.get("slug")
    )
    raise ValueError(
        f"unknown status '{requested}' for this project; valid statuses: {valid or 'none'}"
    )


def _normalize_tasks(payload: Any) -> list[dict[str, Any]]:
    """Normalize Kaneo board responses ({columns: [{name, tasks: [...]}]}) or flat lists."""
    items: list[dict[str, Any]] = []
    # Kaneo wraps the board as {data: {columns: [...]}, pagination: {...}}.
    payload = _board_body(payload)
    if isinstance(payload, list):
        raw_tasks = payload
    elif isinstance(payload, dict):
        raw_tasks = []
        if isinstance(payload.get("columns"), list):
            for col in payload["columns"]:
                if not isinstance(col, dict):
                    continue
                col_name = col.get("slug") or col.get("name") or col.get("id")
                for t in col.get("tasks") or []:
                    if isinstance(t, dict):
                        entry = dict(t)
                        if col_name and not entry.get("status"):
                            entry["status"] = col_name
                        raw_tasks.append(entry)
        elif isinstance(payload.get("tasks"), list):
            raw_tasks = [t for t in payload["tasks"] if isinstance(t, dict)]
        for bucket, status in (("archivedTasks", "archived"), ("plannedTasks", "planned")):
            if isinstance(payload.get(bucket), list):
                for t in payload[bucket]:
                    if isinstance(t, dict):
                        entry = dict(t)
                        if not entry.get("status"):
                            entry["status"] = status
                        raw_tasks.append(entry)
    else:
        raw_tasks = []

    for t in raw_tasks:
        items.append(
            {
                "id": t.get("id"),
                "number": t.get("number"),
                "title": t.get("title"),
                "status": t.get("status"),
                "priority": t.get("priority"),
                "dueDate": t.get("dueDate"),
                "assigneeId": t.get("assigneeId") or t.get("userId"),
            }
        )
    return items


def _encode_cursor(offset: int) -> str:
    return base64.urlsafe_b64encode(f"o:{offset}".encode("ascii")).decode("ascii").rstrip("=")


def _decode_cursor(cursor: str) -> int:
    text = (cursor or "").strip()
    if not text:
        raise ValueError("cursor is empty")
    if len(text) > 64:
        raise ValueError("cursor is too long")
    padded = text + "=" * (-len(text) % 4)
    try:
        raw = base64.urlsafe_b64decode(padded.encode("ascii")).decode("ascii")
    except Exception as exc:  # noqa: BLE001 - any malformed cursor is a caller error
        raise ValueError("cursor is not a valid continuation token") from exc
    match = re.fullmatch(r"o:(\d{1,7})", raw)
    if not match:
        raise ValueError("cursor is not a valid continuation token")
    offset = int(match.group(1))
    if offset > 1_000_000:
        raise ValueError("cursor offset is out of range")
    return offset


def _first_column_status(payload: Any) -> str:
    if isinstance(payload, dict) and isinstance(payload.get("data"), (dict, list)):
        payload = payload["data"]
    if isinstance(payload, dict) and isinstance(payload.get("columns"), list):
        for column in payload["columns"]:
            if not isinstance(column, dict):
                continue
            # Current Kaneo exposes slug explicitly (id is the same slug); older
            # releases only had id/name. Prefer slug, then name, then id.
            value = str(column.get("slug") or column.get("name") or column.get("id") or "").strip()
            if value:
                return value
    return ""


def _single_line(value: str, field: str, max_chars: int, *, required: bool = False) -> str:
    text = (value or "").strip()
    if required and not text:
        raise ValueError(f"{field} is required.")
    if len(text) > max_chars:
        raise ValueError(f"{field} exceeds {max_chars} characters.")
    if any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in text):
        raise ValueError(f"{field} contains forbidden control characters.")
    return text


def _description(
    value: str, field: str = "description", *, max_chars: int = _MAX_DESCRIPTION_CHARS
) -> str:
    text = value or ""
    if len(text) > max_chars:
        raise ValueError(f"{field} exceeds {max_chars} characters.")
    text = text.replace("\r\n", "\n").replace("\r", "\n")
    if "\x00" in text or any(ord(c) < 0x20 and c != "\n" and c != "\t" for c in text):
        raise ValueError(f"{field} contains binary control characters.")
    return text


def _priority(value: str) -> str:
    priority = (value or "").strip().lower() or "no-priority"
    if priority not in _PRIORITIES:
        raise ValueError(f"priority must be one of: {', '.join(sorted(_PRIORITIES))}.")
    return priority


def _iso_date(value: str, field: str) -> str:
    text = _single_line(value, field, 64, required=True)
    try:
        if re.fullmatch(r"\d{4}-\d{2}-\d{2}", text):
            date.fromisoformat(text)
        else:
            parsed = datetime.fromisoformat(text.replace("Z", "+00:00"))
            if parsed.tzinfo is None:
                parsed = parsed.replace(tzinfo=timezone.utc)
    except ValueError as exc:
        raise ValueError(f"{field} must be an ISO-8601 date or datetime.") from exc
    return text


def _slugify(name: str) -> str:
    slug = re.sub(r"[^a-z0-9]+", "-", name.lower()).strip("-")[:48]
    return slug or "project"


def _task_summary(payload: Any) -> dict[str, Any]:
    if isinstance(payload, dict) and isinstance(payload.get("task"), dict):
        payload = payload["task"]
    if not isinstance(payload, dict):
        return {"result": payload}
    return {
        "id": payload.get("id"),
        "projectId": payload.get("projectId"),
        "number": payload.get("number"),
        "title": payload.get("title"),
        "status": payload.get("status"),
        "priority": payload.get("priority"),
        "dueDate": payload.get("dueDate"),
        "assigneeId": payload.get("userId") or payload.get("assigneeId"),
    }


def _comment_summary(payload: Any) -> dict[str, Any]:
    """Normalize a comment row: the list route returns comments with an author
    object, while create/update/delete return the stored activity row without one."""
    if not isinstance(payload, dict):
        return {"result": payload}
    author = payload.get("user") if isinstance(payload.get("user"), dict) else {}
    return {
        "id": payload.get("id"),
        "taskId": payload.get("taskId"),
        "userId": payload.get("userId"),
        "content": payload.get("content"),
        "createdAt": payload.get("createdAt"),
        "updatedAt": payload.get("updatedAt"),
        "author": {"name": author.get("name"), "image": author.get("image")} if author else None,
    }


def _label_summary(payload: Any) -> dict[str, Any]:
    if not isinstance(payload, dict):
        return {"result": payload}
    return {
        "id": payload.get("id"),
        "name": payload.get("name"),
        "color": payload.get("color"),
        "taskId": payload.get("taskId"),
        "workspaceId": payload.get("workspaceId"),
        "pendingDeletion": payload.get("pendingDeletion"),
    }


def _project_summary(payload: Any, workspace_id: str = "") -> dict[str, Any]:
    if not isinstance(payload, dict):
        return {"result": payload}
    return {
        "id": payload.get("id"),
        "name": payload.get("name"),
        "slug": payload.get("slug"),
        "workspaceId": payload.get("workspaceId") or workspace_id or None,
        "description": payload.get("description"),
        "isPublic": payload.get("isPublic"),
    }


def _check_write_response(resp: httpx.Response, action: str, allowed: tuple[int, ...] = (200, 204)) -> httpx.Response:
    if resp.status_code in _REDIRECT_STATUSES:
        raise ValueError(
            f"Refused: upstream redirected with HTTP {resp.status_code}; writes never follow redirects."
        )
    if resp.status_code == 412:
        raise ValueError(f"Refused: {action} precondition failed (HTTP 412).")
    if resp.status_code == 409:
        raise ValueError(f"Refused: {action} conflicted with the current server state (HTTP 409).")
    if resp.status_code not in allowed:
        resp.raise_for_status()
        raise ValueError(f"Unexpected HTTP {resp.status_code} while trying to {action}.")
    return resp


def _response_json(resp: httpx.Response) -> Any:
    if resp.status_code == 204 or not resp.content:
        return None
    return resp.json()


def is_enabled(cfg: AppConfig) -> bool:
    scfg = cfg.service_cfg("kaneo")
    return bool(scfg.get("base_url")) and cfg.has_any_user_for("kaneo", "api_key")


async def _get_user_auth(cfg: AppConfig) -> tuple[str, str]:
    email = require_user_email(cfg.server.require_user_header)
    ucfg = await cfg.aget_user_service_cfg(email, "kaneo")
    api_key = resolve_secret(ucfg, "api_key") if ucfg else None
    if not api_key:
        raise PermissionDeniedError(f"Kaneo is not configured for user {email}.")
    default_ws = str((ucfg or {}).get("workspace_id") or "").strip()
    return api_key, default_ws


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("kaneo")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    def _headers(api_key: str) -> dict[str, str]:
        return {"Authorization": f"Bearer {api_key}", "x-api-key": api_key}

    def _client(api_key: str) -> httpx.AsyncClient:
        return make_async_client(
            cfg.server,
            base_url=base_url,
            headers=_headers(api_key),
            transport=transport,
            follow_redirects=False,
        )

    def _read_client(api_key: str) -> httpx.AsyncClient:
        return make_async_client(
            cfg.server,
            base_url=base_url,
            headers=_headers(api_key),
            transport=transport,
            follow_redirects=True,
        )

    async def _resolve_workspace(client: httpx.AsyncClient, requested: str, default: str) -> str:
        if requested.strip():
            return _single_line(requested, "workspace_id", _MAX_ID_CHARS, required=True)
        if default:
            return default
        resp = await client.get("/api/workspace")
        resp.raise_for_status()
        data = resp.json()
        rows = data if isinstance(data, list) else (data.get("data") if isinstance(data, dict) else None)
        if isinstance(rows, list):
            for row in rows:
                if isinstance(row, dict) and row.get("id"):
                    return str(row["id"])
        raise ValueError("workspace_id is required; no workspace could be discovered.")

    @mcp.tool(annotations=_read_annotations())
    async def kaneo_workspaces_list(offset: int = 0, limit: int = 50) -> str:
        """List Kaneo workspaces visible to the logged-in user (bounded local page; no backend paging)."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            page_offset = max(0, min(int(offset), 1000))
            page_limit = max(1, min(int(limit), 100))
            async with _read_client(api_key) as client:
                resp = await client.get("/api/workspace")
                resp.raise_for_status()
                data = resp.json()
            rows = data if isinstance(data, list) else (data.get("data") if isinstance(data, dict) else [])
            workspaces = [
                {
                    "id": row.get("id"),
                    "name": row.get("name"),
                    "slug": row.get("slug"),
                }
                for row in (rows or [])[:500]
                if isinstance(row, dict)
            ]
            page = workspaces[page_offset : page_offset + page_limit]
            has_more = page_offset + len(page) < len(workspaces)
            return format_json(
                {
                    "count": len(page),
                    "total": len(workspaces),
                    "offset": page_offset,
                    "limit": page_limit,
                    "has_more": has_more,
                    "next_offset": page_offset + len(page) if has_more else None,
                    "workspaces": page,
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error querying Kaneo workspaces: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_read_annotations())
    async def kaneo_projects_list(
        workspace_id: str = "",
        offset: int = 0,
        limit: int = 50,
    ) -> str:
        """List Kaneo projects visible to the logged-in user (bounded local page; no backend paging)."""
        api_key, user_ws_id = await _get_user_auth(cfg)
        try:
            page_offset = max(0, min(int(offset), 1000))
            page_limit = max(1, min(int(limit), 100))

            def _page(rows: list[dict[str, Any]], **extra: Any) -> str:
                page = rows[page_offset : page_offset + page_limit]
                has_more = page_offset + len(page) < len(rows)
                payload: dict[str, Any] = {
                    "count": len(page),
                    "total": len(rows),
                    "offset": page_offset,
                    "limit": page_limit,
                    "has_more": has_more,
                    "next_offset": page_offset + len(page) if has_more else None,
                }
                payload.update(extra)
                payload["projects"] = page
                return format_json(payload, max_chars=max_chars)

            async with _read_client(api_key) as client:
                ws_id = workspace_id.strip() or user_ws_id
                if not ws_id:
                    ws_resp = await client.get("/api/workspace")
                    if ws_resp.status_code == 200:
                        ws_data = ws_resp.json()
                        if isinstance(ws_data, list) and ws_data:
                            all_projects: list[dict[str, Any]] = []
                            for ws in ws_data[:10]:
                                wid = ws.get("id") if isinstance(ws, dict) else None
                                if not wid:
                                    continue
                                pr = await client.get("/api/project", params={"workspaceId": wid})
                                pr.raise_for_status()
                                plist = pr.json()
                                if isinstance(plist, list):
                                    for p in plist:
                                        if isinstance(p, dict):
                                            all_projects.append(
                                                {
                                                    "id": p.get("id"),
                                                    "name": p.get("name"),
                                                    "slug": p.get("slug"),
                                                    "workspaceId": wid,
                                                    "workspaceName": ws.get("name"),
                                                }
                                            )
                            return _page(all_projects[:500], workspaces_queried=len(ws_data[:10]))

                params = {"workspaceId": ws_id} if ws_id else {}
                resp = await client.get("/api/project", params=params)
                resp.raise_for_status()
                raw = resp.json()
                if isinstance(raw, list):
                    projects = [
                        {
                            "id": p.get("id"),
                            "name": p.get("name"),
                            "slug": p.get("slug"),
                            "workspaceId": p.get("workspaceId") or ws_id or None,
                        }
                        for p in raw[:500]
                        if isinstance(p, dict)
                    ]
                    return _page(projects)
                return format_json(raw, max_chars=max_chars)
        except Exception as exc:
            return f"Error querying Kaneo projects: {sanitize_error(exc, (api_key,))}"

    async def _columns(client: httpx.AsyncClient, pid: str) -> list[dict[str, Any]]:
        response = await client.get(f"/api/column/{quote(pid, safe='')}")
        if response.status_code in (404, 405):
            response = await client.get(f"/api/task/tasks/{quote(pid, safe='')}", params={"page": 1, "limit": 1})
            response.raise_for_status()
            return _board_columns(response.json())
        response.raise_for_status()
        raw = _board_body(response.json())
        return _board_columns({"columns": raw} if isinstance(raw, list) else raw)

    @mcp.tool(annotations=_read_annotations())
    async def kaneo_board_columns_list(project_id: str) -> str:
        """Discover this project's real board columns and reserved planned/archived statuses before filtering tasks."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            pid = _single_line(project_id, "project_id", _MAX_ID_CHARS, required=True)
            async with _read_client(api_key) as client:
                columns = await _columns(client, pid)
            return format_json({"project_id": pid, "count": len(columns), "columns": columns,
                                "virtual_statuses": _virtual_statuses()}, max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Kaneo columns: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_read_annotations())
    async def kaneo_tasks_list(project_id: str, status: str = "", limit: int = 50,
                               offset: int = 0, cursor: str = "") -> str:
        """Page through project tasks; status accepts a discovered column ID/name/slug. Reuse the same project/filter with next_cursor."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            pid = _single_line(project_id, "project_id", _MAX_ID_CHARS, required=True)
            start = _decode_cursor(cursor) if cursor else int(offset)
            if not 0 <= start <= 1_000_000:
                raise ValueError("offset must be between 0 and 1000000")
            size = max(1, min(int(limit), 100))
            async with _read_client(api_key) as client:
                selected = None
                if status.strip():
                    selected = _resolve_status(await _columns(client, pid), status)
                page_no, within = divmod(start, size)
                rows: list[dict[str, Any]] = []
                total = None
                has_more = False
                # An unaligned offset may span two backend pages.
                for index in range(2):
                    params: dict[str, Any] = {"page": page_no + index + 1, "limit": size}
                    if selected:
                        params["status"] = selected["slug"]
                    response = await client.get(f"/api/task/tasks/{quote(pid, safe='')}", params=params)
                    response.raise_for_status()
                    body = response.json()
                    tasks = _normalize_tasks(body)
                    if selected:
                        aliases = {str(selected.get(k) or "").casefold() for k in ("id", "slug", "name")}
                        tasks = [t for t in tasks if str(t.get("status") or "").casefold() in aliases]
                    pagination = _board_pagination(body)
                    if isinstance(pagination.get("total"), int):
                        total = pagination["total"]
                    chunk = tasks[within if index == 0 else 0:]
                    rows.extend(chunk[:size - len(rows)])
                    position = start + len(rows)
                    has_more = position < total if total is not None else len(tasks) == size
                    if len(rows) == size or not has_more or not tasks:
                        break
                next_offset = start + len(rows) if has_more and rows else None
                return format_json({"project_id": pid, "status": selected["slug"] if selected else None,
                    "status_valid": True if selected else None, "count": len(rows), "tasks": rows,
                    "total": total, "offset": start, "limit": size, "has_more": has_more,
                    "next_offset": next_offset, "next_cursor": _encode_cursor(next_offset) if next_offset is not None else None},
                    max_chars=max_chars)
        except Exception as exc:
            return f"Error querying Kaneo tasks: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_read_annotations())
    async def kaneo_task_get(task_id: str) -> str:
        """Get details for a single Kaneo task visible to the logged-in user (read-only)."""
        api_key, _ = await _get_user_auth(cfg)
        tid = task_id.strip()
        if not tid:
            return "Error: task_id is required."
        try:
            async with _read_client(api_key) as client:
                resp = await client.get(f"/api/task/{quote(tid, safe='')}")
                resp.raise_for_status()
                return format_json(resp.json(), max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Kaneo task: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_write_annotations(destructive=False, idempotent=False))
    async def kaneo_project_create(
        name: str,
        slug: str = "",
        workspace_id: str = "",
        icon: str = "",
    ) -> str:
        """Create a Kaneo project in a workspace and return its ID and slug."""
        api_key, user_ws_id = await _get_user_auth(cfg)
        try:
            project_name = _single_line(name, "name", 200, required=True)
            project_slug = _single_line(slug, "slug", 64) or _slugify(project_name)
            if not _SLUG_RE.fullmatch(project_slug):
                raise ValueError("slug must be 1-64 lowercase letters, digits or hyphens.")
            icon_value = _single_line(icon, "icon", 64)
            async with _client(api_key) as client:
                ws_id = await _resolve_workspace(client, workspace_id, user_ws_id)
                payload = {
                    "name": project_name,
                    "workspaceId": ws_id,
                    "icon": icon_value,
                    "slug": project_slug,
                }
                resp = await client.post("/api/project/", json=payload)
                _check_write_response(resp, "create project")
                data = _response_json(resp) or {}
            return format_json(
                {"created": True, "project": _project_summary(data, ws_id)},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error creating Kaneo project: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def kaneo_project_update(
        project_id: str,
        name: str | None = None,
        slug: str | None = None,
        icon: str | None = None,
        description: str | None = None,
        is_public: bool | None = None,
    ) -> str:
        """Update project fields, merging them over the current project before a full PUT."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            pid = _single_line(project_id, "project_id", _MAX_ID_CHARS, required=True)
            if all(value is None for value in (name, slug, icon, description, is_public)):
                raise ValueError("Provide at least one field to update.")
            async with _client(api_key) as client:
                current_resp = await client.get(f"/api/project/{quote(pid, safe='')}")
                current_resp.raise_for_status()
                current = current_resp.json()
                if not isinstance(current, dict):
                    raise ValueError("Upstream project response was not an object.")
                merged = {
                    "name": _single_line(
                        name if name is not None else str(current.get("name") or ""),
                        "name",
                        200,
                        required=True,
                    ),
                    "icon": _single_line(
                        icon if icon is not None else str(current.get("icon") or ""),
                        "icon",
                        64,
                    ),
                    "slug": _single_line(
                        slug if slug is not None else str(current.get("slug") or ""),
                        "slug",
                        64,
                        required=True,
                    ),
                    "description": _description(
                        description if description is not None else str(current.get("description") or "")
                    ),
                    "isPublic": (
                        bool(is_public)
                        if is_public is not None
                        else bool(current.get("isPublic", False))
                    ),
                }
                if not _SLUG_RE.fullmatch(merged["slug"]):
                    raise ValueError("slug must be 1-64 lowercase letters, digits or hyphens.")
                resp = await client.put(f"/api/project/{quote(pid, safe='')}", json=merged)
                _check_write_response(resp, "update project")
                data = _response_json(resp) or {}
            return format_json(
                {"updated": True, "project": _project_summary(data or merged)},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error updating Kaneo project: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def kaneo_project_delete(project_id: str) -> str:
        """Permanently delete a Kaneo project and everything in it."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            pid = _single_line(project_id, "project_id", _MAX_ID_CHARS, required=True)
            async with _client(api_key) as client:
                resp = await client.delete(f"/api/project/{quote(pid, safe='')}")
                _check_write_response(resp, "delete project")
                data = _response_json(resp) or {}
            return format_json(
                {"deleted": True, "project_id": pid, "project": _project_summary(data)},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error deleting Kaneo project: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_write_annotations(destructive=False, idempotent=False))
    async def kaneo_task_create(
        project_id: str,
        title: str,
        description: str = "",
        status: str = "",
        priority: str = "",
        due_date: str = "",
        assignee_id: str = "",
    ) -> str:
        """Create a Kaneo task in a project and return its ID, status and assignee."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            pid = _single_line(project_id, "project_id", _MAX_ID_CHARS, required=True)
            task_title = _single_line(title, "title", _MAX_TITLE_CHARS, required=True)
            task_status = _single_line(status, "status", 64)
            payload: dict[str, Any] = {
                "title": task_title,
                "description": _description(description),
                "priority": _priority(priority),
            }
            async with _client(api_key) as client:
                if not task_status:
                    board_resp = await client.get(f"/api/task/tasks/{quote(pid, safe='')}")
                    board_resp.raise_for_status()
                    task_status = _first_column_status(board_resp.json()) or "to-do"
                payload["status"] = task_status
                if due_date.strip():
                    payload["dueDate"] = _iso_date(due_date, "due_date")
                if assignee_id.strip():
                    payload["userId"] = _single_line(
                        assignee_id, "assignee_id", _MAX_ID_CHARS, required=True
                    )
                resp = await client.post(f"/api/task/{quote(pid, safe='')}", json=payload)
                _check_write_response(resp, "create task")
                data = _response_json(resp) or {}
            return format_json(
                {"created": True, "project_id": pid, "task": _task_summary(data)},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error creating Kaneo task: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def kaneo_task_update(
        task_id: str,
        title: str | None = None,
        description: str | None = None,
        priority: str | None = None,
    ) -> str:
        """Update selected task fields with a partial PATCH; omitted fields are preserved."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            tid = _single_line(task_id, "task_id", _MAX_ID_CHARS, required=True)
            payload: dict[str, Any] = {}
            if title is not None:
                payload["title"] = _single_line(title, "title", _MAX_TITLE_CHARS, required=True)
            if description is not None:
                payload["description"] = _description(description)
            if priority is not None:
                payload["priority"] = _priority(priority)
            if not payload:
                raise ValueError("Provide at least one field to update.")
            async with _client(api_key) as client:
                resp = await client.patch(f"/api/task/{quote(tid, safe='')}", json=payload)
                _check_write_response(resp, "update task")
                data = _response_json(resp) or {}
            return format_json(
                {"updated": True, "task": _task_summary(data)},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error updating Kaneo task: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def kaneo_task_move(task_id: str, status: str = "", project_id: str = "") -> str:
        """Move a task to a column in the same project, or to another project with the move endpoint."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            tid = _single_line(task_id, "task_id", _MAX_ID_CHARS, required=True)
            target_status = _single_line(status, "status", 64)
            target_project = _single_line(project_id, "project_id", _MAX_ID_CHARS)
            if not target_status and not target_project:
                raise ValueError("Provide status, project_id, or both.")
            async with _client(api_key) as client:
                if target_project:
                    payload = {"destinationProjectId": target_project}
                    if target_status:
                        payload["destinationStatus"] = target_status
                    resp = await client.put(f"/api/task/move/{quote(tid, safe='')}", json=payload)
                    action = "move task"
                else:
                    resp = await client.put(
                        f"/api/task/status/{quote(tid, safe='')}",
                        json={"status": target_status},
                    )
                    action = "move task"
                _check_write_response(resp, action)
                data = _response_json(resp) or {}
            return format_json(
                {
                    "moved": True,
                    "requested_status": target_status or None,
                    "requested_project_id": target_project or None,
                    "task": _task_summary(data),
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error moving Kaneo task: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def kaneo_task_assign(task_id: str, assignee_id: str = "") -> str:
        """Assign a task to a workspace member, or unassign it when assignee_id is empty."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            tid = _single_line(task_id, "task_id", _MAX_ID_CHARS, required=True)
            assignee = _single_line(assignee_id, "assignee_id", _MAX_ID_CHARS)
            async with _client(api_key) as client:
                resp = await client.put(
                    f"/api/task/assignee/{quote(tid, safe='')}",
                    json={"userId": assignee or None},
                )
                _check_write_response(resp, "assign task")
                data = _response_json(resp) or {}
            return format_json(
                {"updated": True, "task": _task_summary(data)},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error assigning Kaneo task: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def kaneo_task_due_date_set(task_id: str, due_date: str = "") -> str:
        """Set a task due date, or clear it when due_date is empty."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            tid = _single_line(task_id, "task_id", _MAX_ID_CHARS, required=True)
            value = _iso_date(due_date, "due_date") if due_date.strip() else None
            async with _client(api_key) as client:
                resp = await client.put(
                    f"/api/task/due-date/{quote(tid, safe='')}",
                    json={"dueDate": value},
                )
                _check_write_response(resp, "change task due date")
                data = _response_json(resp) or {}
            return format_json(
                {"updated": True, "task": _task_summary(data)},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error setting Kaneo task due date: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def kaneo_task_delete(task_id: str) -> str:
        """Permanently delete a Kaneo task and its comments, labels and time entries."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            tid = _single_line(task_id, "task_id", _MAX_ID_CHARS, required=True)
            async with _client(api_key) as client:
                resp = await client.delete(f"/api/task/{quote(tid, safe='')}")
                _check_write_response(resp, "delete task")
                data = _response_json(resp) or {}
            return format_json(
                {"deleted": True, "task_id": tid, "task": _task_summary(data)},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error deleting Kaneo task: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_read_annotations())
    async def kaneo_comments_list(task_id: str, offset: int = 0, limit: int = 50) -> str:
        """List a Kaneo task's comments, oldest first, with author names (bounded local page; no backend paging)."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            tid = _single_line(task_id, "task_id", _MAX_ID_CHARS, required=True)
            page_offset = max(0, min(int(offset), 1000))
            page_limit = max(1, min(int(limit), 100))
            async with _read_client(api_key) as client:
                resp = await client.get(f"/api/comment/{quote(tid, safe='')}")
                resp.raise_for_status()
                raw = _response_json(resp) or []
            rows = [
                _comment_summary(row)
                for row in (raw if isinstance(raw, list) else [])
                if isinstance(row, dict)
            ][:500]
            page = rows[page_offset : page_offset + page_limit]
            has_more = page_offset + len(page) < len(rows)
            return format_json(
                {
                    "task_id": tid,
                    "count": len(page),
                    "total": len(rows),
                    "offset": page_offset,
                    "limit": page_limit,
                    "has_more": has_more,
                    "next_offset": page_offset + len(page) if has_more else None,
                    "comments": page,
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error querying Kaneo comments: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_write_annotations(destructive=False, idempotent=False))
    async def kaneo_comment_create(task_id: str, content: str) -> str:
        """Add a comment to a Kaneo task (max 10000 characters) and return its ID."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            tid = _single_line(task_id, "task_id", _MAX_ID_CHARS, required=True)
            text = _description(content, "content", max_chars=_MAX_COMMENT_CHARS)
            if not text.strip():
                raise ValueError("content is required.")
            async with _client(api_key) as client:
                resp = await client.post(
                    f"/api/comment/{quote(tid, safe='')}", json={"content": text}
                )
                _check_write_response(resp, "create comment")
                data = _response_json(resp) or {}
            return format_json(
                {"created": True, "task_id": tid, "comment": _comment_summary(data)},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error creating Kaneo comment: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def kaneo_comment_update(comment_id: str, content: str) -> str:
        """Edit a Kaneo comment's content; only the comment's author may edit it."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            cid = _single_line(comment_id, "comment_id", _MAX_ID_CHARS, required=True)
            text = _description(content, "content", max_chars=_MAX_COMMENT_CHARS)
            if not text.strip():
                raise ValueError("content is required.")
            async with _client(api_key) as client:
                resp = await client.put(
                    f"/api/comment/{quote(cid, safe='')}", json={"content": text}
                )
                _check_write_response(resp, "update comment")
                data = _response_json(resp) or {}
            return format_json(
                {"updated": True, "comment": _comment_summary(data)},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error updating Kaneo comment: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def kaneo_comment_delete(comment_id: str) -> str:
        """Delete a Kaneo comment; only the comment's author may delete it."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            cid = _single_line(comment_id, "comment_id", _MAX_ID_CHARS, required=True)
            async with _client(api_key) as client:
                resp = await client.delete(f"/api/comment/{quote(cid, safe='')}")
                _check_write_response(resp, "delete comment")
                data = _response_json(resp) or {}
            return format_json(
                {"deleted": True, "comment": _comment_summary(data)},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error deleting Kaneo comment: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_read_annotations())
    async def kaneo_labels_list(workspace_id: str = "", offset: int = 0, limit: int = 50) -> str:
        """List a workspace's Kaneo labels with their optional task attachment (bounded local page; no backend paging)."""
        api_key, user_ws_id = await _get_user_auth(cfg)
        try:
            page_offset = max(0, min(int(offset), 1000))
            page_limit = max(1, min(int(limit), 100))
            async with _read_client(api_key) as client:
                ws_id = await _resolve_workspace(client, workspace_id, user_ws_id)
                resp = await client.get(f"/api/label/workspace/{quote(ws_id, safe='')}")
                resp.raise_for_status()
                raw = _response_json(resp) or []
            rows = [
                _label_summary(row)
                for row in (raw if isinstance(raw, list) else [])
                if isinstance(row, dict)
            ][:500]
            page = rows[page_offset : page_offset + page_limit]
            has_more = page_offset + len(page) < len(rows)
            return format_json(
                {
                    "workspace_id": ws_id,
                    "count": len(page),
                    "total": len(rows),
                    "offset": page_offset,
                    "limit": page_limit,
                    "has_more": has_more,
                    "next_offset": page_offset + len(page) if has_more else None,
                    "labels": page,
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error querying Kaneo labels: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_write_annotations(destructive=False, idempotent=False))
    async def kaneo_label_create(
        name: str, color: str, workspace_id: str = "", task_id: str = ""
    ) -> str:
        """Create a Kaneo label in a workspace (name and color required), optionally attached to one task."""
        api_key, user_ws_id = await _get_user_auth(cfg)
        try:
            label_name = _single_line(name, "name", 200, required=True)
            label_color = _single_line(color, "color", 64, required=True)
            attach_task = _single_line(task_id, "task_id", _MAX_ID_CHARS)
            async with _client(api_key) as client:
                ws_id = await _resolve_workspace(client, workspace_id, user_ws_id)
                payload: dict[str, Any] = {
                    "name": label_name,
                    "color": label_color,
                    "workspaceId": ws_id,
                }
                if attach_task:
                    payload["taskId"] = attach_task
                resp = await client.post("/api/label/", json=payload)
                _check_write_response(resp, "create label")
                data = _response_json(resp) or {}
            return format_json(
                {"created": True, "label": _label_summary(data)},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error creating Kaneo label: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def kaneo_label_update(
        label_id: str, name: str | None = None, color: str | None = None
    ) -> str:
        """Update a label's name and/or color, merging them over the current label before a full PUT."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            lid = _single_line(label_id, "label_id", _MAX_ID_CHARS, required=True)
            if name is None and color is None:
                raise ValueError("Provide at least one field to update.")
            async with _client(api_key) as client:
                current_resp = await client.get(f"/api/label/{quote(lid, safe='')}")
                current_resp.raise_for_status()
                current = _response_json(current_resp) or {}
                if not isinstance(current, dict):
                    raise ValueError("Upstream label response was not an object.")
                payload = {
                    "name": _single_line(
                        name if name is not None else str(current.get("name") or ""),
                        "name",
                        200,
                        required=True,
                    ),
                    "color": _single_line(
                        color if color is not None else str(current.get("color") or ""),
                        "color",
                        64,
                        required=True,
                    ),
                }
                resp = await client.put(f"/api/label/{quote(lid, safe='')}", json=payload)
                _check_write_response(resp, "update label")
                data = _response_json(resp) or {}
            return format_json(
                {"updated": True, "label": _label_summary(data)},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error updating Kaneo label: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def kaneo_label_delete(label_id: str) -> str:
        """Delete a Kaneo label; a large workspace cascade may need the same request repeated (pending_deletion)."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            lid = _single_line(label_id, "label_id", _MAX_ID_CHARS, required=True)
            async with _client(api_key) as client:
                resp = await client.delete(f"/api/label/{quote(lid, safe='')}")
                _check_write_response(resp, "delete label", allowed=(200, 202, 204))
                data = _response_json(resp) or {}
            summary = _label_summary(data)
            pending = resp.status_code == 202 or bool(summary.get("pendingDeletion"))
            return format_json(
                {
                    "deleted": resp.status_code != 202,
                    "pending_deletion": pending,
                    "label": summary,
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error deleting Kaneo label: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def kaneo_task_label_assign(label_id: str, task_id: str) -> str:
        """Attach an existing Kaneo label to a task; both must belong to the same workspace."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            lid = _single_line(label_id, "label_id", _MAX_ID_CHARS, required=True)
            tid = _single_line(task_id, "task_id", _MAX_ID_CHARS, required=True)
            async with _client(api_key) as client:
                resp = await client.put(
                    f"/api/label/{quote(lid, safe='')}/task", json={"taskId": tid}
                )
                _check_write_response(resp, "assign label to task")
                data = _response_json(resp) or {}
            return format_json(
                {"assigned": True, "task_id": tid, "label": _label_summary(data)},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error assigning Kaneo task label: {sanitize_error(exc, (api_key,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def kaneo_task_label_remove(label_id: str) -> str:
        """Detach a Kaneo label from the task it is currently attached to."""
        api_key, _ = await _get_user_auth(cfg)
        try:
            lid = _single_line(label_id, "label_id", _MAX_ID_CHARS, required=True)
            async with _client(api_key) as client:
                resp = await client.delete(f"/api/label/{quote(lid, safe='')}/task")
                _check_write_response(resp, "remove task label")
                data = _response_json(resp) or {}
            return format_json(
                {"removed": True, "label": _label_summary(data)},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error removing Kaneo task label: {sanitize_error(exc, (api_key,))}"

    return True
