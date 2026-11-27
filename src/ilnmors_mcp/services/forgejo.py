"""Forgejo adapter (admin-only & per-user isolated, read-only): repositories, issues, recent commits."""

from __future__ import annotations

from typing import Any
from urllib.parse import quote

import httpx

from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_admin, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error


def is_enabled(cfg: AppConfig) -> bool:
    scfg = cfg.service_cfg("forgejo")
    return bool(scfg.get("base_url")) and cfg.has_any_user_for("forgejo", "token")


async def _get_admin_user_token(cfg: AppConfig) -> str:
    require_admin()
    email = require_user_email(cfg.server.require_user_header)
    ucfg = await cfg.aget_user_service_cfg(email, "forgejo")
    token = resolve_secret(ucfg, "token") if ucfg else None
    if not token:
        raise PermissionDeniedError(f"Forgejo is not configured for user {email}.")
    return token


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("forgejo")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    @mcp.tool()
    async def forgejo_repos_list(limit: int = 30) -> str:
        """List Forgejo repositories visible to the logged-in admin user (admin-only, read-only)."""
        token = await _get_admin_user_token(cfg)
        headers = {"Authorization": f"token {token}", "Accept": "application/json"}
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(
                    "/api/v1/user/repos", params={"limit": max(1, min(limit, 50))}
                )
                resp.raise_for_status()
                repos = [
                    {
                        "full_name": r.get("full_name"),
                        "private": r.get("private"),
                        "description": r.get("description"),
                        "default_branch": r.get("default_branch"),
                        "updated_at": r.get("updated_at"),
                        "open_issues_count": r.get("open_issues_count"),
                    }
                    for r in resp.json()
                ]
                return format_json({"count": len(repos), "repos": repos}, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing Forgejo repos: {sanitize_error(exc, (token,))}"

    @mcp.tool()
    async def forgejo_issues_list(owner: str, repo: str, state: str = "open", limit: int = 20) -> str:
        """List issues/PRs in a Forgejo repository (admin-only, read-only)."""
        token = await _get_admin_user_token(cfg)
        headers = {"Authorization": f"token {token}", "Accept": "application/json"}
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(
                    f"/api/v1/repos/{quote(owner.strip(), safe='')}/{quote(repo.strip(), safe='')}/issues",
                    params={"state": state, "limit": max(1, min(limit, 30))},
                )
                resp.raise_for_status()
                issues = [
                    {
                        "number": i.get("number"),
                        "title": i.get("title"),
                        "state": i.get("state"),
                        "is_pr": i.get("pull_request") is not None,
                        "updated_at": i.get("updated_at"),
                    }
                    for i in resp.json()
                ]
                return format_json({"repo": f"{owner}/{repo}", "count": len(issues), "issues": issues}, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing Forgejo issues: {sanitize_error(exc, (token,))}"

    @mcp.tool()
    async def forgejo_commits_recent(owner: str, repo: str, limit: int = 10) -> str:
        """List recent commits in a Forgejo repository (admin-only, read-only)."""
        token = await _get_admin_user_token(cfg)
        headers = {"Authorization": f"token {token}", "Accept": "application/json"}
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(
                    f"/api/v1/repos/{quote(owner.strip(), safe='')}/{quote(repo.strip(), safe='')}/commits",
                    params={"limit": max(1, min(limit, 25))},
                )
                resp.raise_for_status()
                commits = [
                    {
                        "sha": str(c.get("sha", ""))[:10],
                        "message": ((c.get("commit") or {}).get("message") or "").splitlines()[0]
                        if ((c.get("commit") or {}).get("message") or "").splitlines()
                        else "",
                        "date": ((c.get("commit") or {}).get("committer") or {}).get("date"),
                    }
                    for c in resp.json()
                ]
                return format_json({"repo": f"{owner}/{repo}", "commits": commits}, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing Forgejo commits: {sanitize_error(exc, (token,))}"

    return True
