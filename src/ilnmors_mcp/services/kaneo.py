"""Kaneo adapter (per-user isolated, read-only): workspaces, projects, and tasks."""

from __future__ import annotations

from typing import Any
from urllib.parse import quote

import httpx

from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error


def _normalize_tasks(payload: Any) -> list[dict[str, Any]]:
    """Normalize Kaneo board responses ({columns: [{name, tasks: [...]}]}) or flat lists."""
    items: list[dict[str, Any]] = []
    # Kaneo wraps the board as {data: {columns: [...]}, pagination: {...}}.
    if isinstance(payload, dict) and isinstance(payload.get("data"), (dict, list)):
        payload = payload["data"]
    if isinstance(payload, list):
        raw_tasks = payload
    elif isinstance(payload, dict):
        raw_tasks = []
        if isinstance(payload.get("columns"), list):
            for col in payload["columns"]:
                if not isinstance(col, dict):
                    continue
                col_name = col.get("name") or col.get("id")
                for t in col.get("tasks") or []:
                    if isinstance(t, dict):
                        entry = dict(t)
                        if col_name and not entry.get("status"):
                            entry["status"] = col_name
                        raw_tasks.append(entry)
        elif isinstance(payload.get("tasks"), list):
            raw_tasks = [t for t in payload["tasks"] if isinstance(t, dict)]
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

    @mcp.tool()
    async def kaneo_projects_list(workspace_id: str = "") -> str:
        """List Kaneo projects visible to the logged-in user (read-only)."""
        api_key, user_ws_id = await _get_user_auth(cfg)
        headers = {"Authorization": f"Bearer {api_key}", "x-api-key": api_key}
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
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
                            return format_json(
                                {"count": len(all_projects), "projects": all_projects[:50]},
                                max_chars=max_chars,
                            )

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
                        for p in raw[:50]
                        if isinstance(p, dict)
                    ]
                    return format_json({"count": len(projects), "projects": projects}, max_chars=max_chars)
                return format_json(raw, max_chars=max_chars)
        except Exception as exc:
            return f"Error querying Kaneo projects: {sanitize_error(exc, (api_key,))}"

    @mcp.tool()
    async def kaneo_tasks_list(project_id: str, status: str = "") -> str:
        """List tasks in a Kaneo project visible to the logged-in user (read-only)."""
        api_key, _ = await _get_user_auth(cfg)
        headers = {"Authorization": f"Bearer {api_key}", "x-api-key": api_key}
        pid = project_id.strip()
        if not pid:
            return "Error: project_id is required."
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(f"/api/task/tasks/{quote(pid, safe='')}")
                resp.raise_for_status()
                tasks = _normalize_tasks(resp.json())
                if status.strip():
                    want = status.strip().lower()
                    tasks = [t for t in tasks if str(t.get("status") or "").lower() == want]
                return format_json(
                    {"project_id": pid, "count": len(tasks), "tasks": tasks[:60]},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error querying Kaneo tasks: {sanitize_error(exc, (api_key,))}"

    @mcp.tool()
    async def kaneo_task_get(task_id: str) -> str:
        """Get details for a single Kaneo task visible to the logged-in user (read-only)."""
        api_key, _ = await _get_user_auth(cfg)
        headers = {"Authorization": f"Bearer {api_key}", "x-api-key": api_key}
        tid = task_id.strip()
        if not tid:
            return "Error: task_id is required."
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(f"/api/task/{quote(tid, safe='')}")
                resp.raise_for_status()
                return format_json(resp.json(), max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Kaneo task: {sanitize_error(exc, (api_key,))}"

    return True
