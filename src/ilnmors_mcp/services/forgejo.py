"""Forgejo adapter (admin-only per existing routing): reads plus repo/issue/comment/file writes."""

from __future__ import annotations

import base64
import binascii
from typing import Any
from urllib.parse import quote
from urllib.parse import parse_qs, urlsplit

import httpx
from mcp.types import ToolAnnotations

from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_admin, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error, truncate_text

_MAX_TITLE = 255
_MAX_BODY = 20_000
_MAX_DESCRIPTION = 2048
_MAX_COMMIT_MESSAGE = 500
_MAX_FILE_BYTES = 100_000
_MAX_LABELS = 20


def _page_info(response: httpx.Response, page: int, size: int, count: int,
               total: Any = None) -> dict[str, Any]:
    if total is None:
        try:
            total = int(response.headers["x-total-count"])
        except (KeyError, ValueError):
            total = None
    next_page = None
    next_link = response.links.get("next", {}).get("url")
    if next_link:
        try:
            value = int(parse_qs(urlsplit(next_link).query)["page"][0])
            if value > page:
                next_page = value
        except (KeyError, ValueError, IndexError):
            pass
    if isinstance(total, int) and total >= 0:
        more = page * size < total
        next_page = next_page or (page + 1 if more else None)
    elif next_page is not None:
        more = True
    else:
        # A full page without a total/Link header needs one more request to
        # establish EOF. Do not invent an exact total or claim certainty.
        more = False if count < size else None
        next_page = page + 1 if count == size else None
    return {"page": page, "limit": size, "total": total, "has_more": more, "next_page": next_page}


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


def _owner_repo(value: str, field: str) -> str:
    text = str(value).strip()
    if not text:
        raise ValueError(f"{field} is required")
    if text in (".", "..") or "/" in text or "\\" in text or len(text) > 100:
        raise ValueError(f"{field} must be a single path-safe segment")
    return quote(text, safe="")


def _file_path(value: str) -> str:
    text = str(value).strip().lstrip("/")
    if not text:
        raise ValueError("path is required")
    if len(text) > 500:
        raise ValueError("path must be at most 500 characters")
    parts = text.split("/")
    if any(part in ("", ".", "..") for part in parts):
        raise ValueError("path must not contain empty, '.' or '..' segments")
    return "/".join(quote(part, safe="") for part in parts)


def _positive_int(value: int, field: str, maximum: int = 2_147_483_647) -> int:
    try:
        number = int(value)
    except (TypeError, ValueError) as exc:
        raise ValueError(f"{field} must be a positive integer") from exc
    if not 1 <= number <= maximum:
        raise ValueError(f"{field} must be between 1 and {maximum}")
    return number


def _require_text(value: str, field: str, max_len: int) -> str:
    text = str(value).strip()
    if not text:
        raise ValueError(f"{field} is required")
    if len(text) > max_len:
        raise ValueError(f"{field} must be at most {max_len} characters")
    return text


def _bounded_body(value: str, field: str = "body") -> str:
    if len(value) > _MAX_BODY:
        raise ValueError(f"{field} must be at most {_MAX_BODY} characters")
    return value


def _body_message(resp: httpx.Response) -> str:
    try:
        payload = resp.json()
    except Exception:
        return (resp.text or "").strip()[:300]
    if isinstance(payload, dict):
        detail = payload.get("message") or payload.get("error") or payload.get("errors")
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


def _repo_summary(repo: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": repo.get("id"),
        "full_name": repo.get("full_name"),
        "private": repo.get("private"),
        "description": repo.get("description"),
        "default_branch": repo.get("default_branch"),
        "html_url": repo.get("html_url"),
        "open_issues_count": repo.get("open_issues_count"),
    }


def _issue_summary(issue: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": issue.get("id"),
        "number": issue.get("number"),
        "title": issue.get("title"),
        "state": issue.get("state"),
        "body": issue.get("body"),
        "html_url": issue.get("html_url"),
        "is_pr": issue.get("pull_request") is not None,
    }


def _comment_summary(comment: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": comment.get("id"),
        "body": comment.get("body"),
        "created_at": comment.get("created_at"),
        "updated_at": comment.get("updated_at"),
        "html_url": comment.get("html_url"),
    }


def _file_summary(file_data: dict[str, Any], max_chars: int) -> dict[str, Any]:
    content = file_data.get("content")
    text: str | None = None
    if isinstance(content, str) and file_data.get("encoding") == "base64":
        try:
            decoded = base64.b64decode(content, validate=True)
        except (binascii.Error, ValueError):
            decoded = b""
        if decoded:
            try:
                text = truncate_text(decoded.decode("utf-8"), max_chars=max_chars - 800)
            except UnicodeDecodeError:
                text = None
    return {
        "name": file_data.get("name"),
        "path": file_data.get("path"),
        "sha": file_data.get("sha"),
        "size": file_data.get("size"),
        "type": file_data.get("type"),
        "html_url": file_data.get("html_url"),
        "content": text,
    }


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("forgejo")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    def _headers(token: str, json_body: bool = False) -> dict[str, str]:
        headers = {"Authorization": f"token {token}", "Accept": "application/json"}
        if json_body:
            headers["Content-Type"] = "application/json"
        return headers

    def _repo_base(owner: str, repo: str) -> str:
        return f"/api/v1/repos/{_owner_repo(owner, 'owner')}/{_owner_repo(repo, 'repo')}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def forgejo_repos_list(limit: int = 30, page: int = 1) -> str:
        """List Forgejo repositories visible to the logged-in admin user (admin-only, read-only)."""
        token = await _get_admin_user_token(cfg)
        headers = {"Authorization": f"token {token}", "Accept": "application/json"}
        try:
            page = _positive_int(page, "page", 1_000_000)
            size = max(1, min(limit, 50))
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(
                    "/api/v1/user/repos", params={"limit": size, "page": page}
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
                return format_json({"count": len(repos), "repos": repos, **_page_info(resp, page, size, len(repos))}, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing Forgejo repos: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def forgejo_repo_get(owner: str, repo: str) -> str:
        """Get one Forgejo repository by owner and repo name (admin-only, read-only)."""
        token = await _get_admin_user_token(cfg)
        try:
            repo_path = _repo_base(owner, repo)
        except ValueError as exc:
            return f"Error reading Forgejo repo: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get(repo_path)
                resp.raise_for_status()
                return format_json(_repo_summary(resp.json()), max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Forgejo repo: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=False,
            idempotentHint=False,
            openWorldHint=True,
        )
    )
    async def forgejo_repo_create(
        name: str,
        description: str = "",
        private: bool = True,
        auto_init: bool = True,
        default_branch: str = "",
    ) -> str:
        """Create a repository owned by the Forgejo token user (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            clean_name = _require_text(name, "name", 100)
            if "/" in clean_name or "\\" in clean_name:
                raise ValueError("name must not contain path separators")
            if len(description) > _MAX_DESCRIPTION:
                raise ValueError(f"description must be at most {_MAX_DESCRIPTION} characters")
            payload: dict[str, Any] = {
                "name": clean_name,
                "description": description,
                "private": bool(private),
                "auto_init": bool(auto_init),
            }
            if default_branch.strip():
                payload["default_branch"] = _require_text(default_branch, "default_branch", 100)
        except ValueError as exc:
            return f"Error creating Forgejo repo: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/v1/user/repos", json=payload)
                _raise_for_write(resp)
                created = _json_body(resp)
                return format_json(
                    {
                        "id": created.get("id") if isinstance(created, dict) else None,
                        "repo": _repo_summary(created) if isinstance(created, dict) else created,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error creating Forgejo repo: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def forgejo_repo_edit(
        owner: str,
        repo: str,
        description: str | None = None,
        private: bool | None = None,
        archived: bool | None = None,
        default_branch: str | None = None,
    ) -> str:
        """Edit a Forgejo repository's description, visibility, archive state or default branch (write)."""
        token = await _get_admin_user_token(cfg)
        try:
            repo_path = _repo_base(owner, repo)
            payload: dict[str, Any] = {}
            if description is not None:
                if len(description) > _MAX_DESCRIPTION:
                    raise ValueError(f"description must be at most {_MAX_DESCRIPTION} characters")
                payload["description"] = description
            if private is not None:
                payload["private"] = bool(private)
            if archived is not None:
                payload["archived"] = bool(archived)
            if default_branch is not None:
                payload["default_branch"] = _require_text(default_branch, "default_branch", 100)
            if not payload:
                raise ValueError("at least one field to update is required")
        except ValueError as exc:
            return f"Error editing Forgejo repo: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.patch(repo_path, json=payload)
                _raise_for_write(resp)
                updated = _json_body(resp)
                return format_json(
                    {
                        "id": updated.get("id") if isinstance(updated, dict) else None,
                        "repo": _repo_summary(updated) if isinstance(updated, dict) else updated,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error editing Forgejo repo: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def forgejo_repo_delete(owner: str, repo: str) -> str:
        """Delete a Forgejo repository (admin-only; requires repo ownership, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            repo_path = _repo_base(owner, repo)
        except ValueError as exc:
            return f"Error deleting Forgejo repo: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(repo_path)
                _raise_for_write(resp)
                return format_json(
                    {"repo": f"{owner.strip()}/{repo.strip()}", "deleted": True},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error deleting Forgejo repo: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def forgejo_issues_list(owner: str, repo: str, state: str = "open", limit: int = 20, page: int = 1) -> str:
        """List issues/PRs in a Forgejo repository (admin-only, read-only)."""
        token = await _get_admin_user_token(cfg)
        headers = {"Authorization": f"token {token}", "Accept": "application/json"}
        try:
            path = _repo_base(owner, repo)
            if state not in ("open", "closed", "all"):
                raise ValueError("state must be open, closed, or all")
            page = _positive_int(page, "page", 1_000_000)
            size = max(1, min(limit, 30))
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(
                    path + "/issues",
                    params={"state": state, "limit": size, "page": page},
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
                return format_json({"repo": f"{owner}/{repo}", "count": len(issues), "issues": issues,
                                    **_page_info(resp, page, size, len(issues))}, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing Forgejo issues: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def forgejo_issue_get(owner: str, repo: str, index: int) -> str:
        """Get one Forgejo issue/PR by index (admin-only, read-only)."""
        token = await _get_admin_user_token(cfg)
        try:
            issue_path = f"{_repo_base(owner, repo)}/issues/{_positive_int(index, 'index')}"
        except ValueError as exc:
            return f"Error reading Forgejo issue: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get(issue_path)
                resp.raise_for_status()
                return format_json(_issue_summary(resp.json()), max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Forgejo issue: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=False,
            idempotentHint=False,
            openWorldHint=True,
        )
    )
    async def forgejo_issue_create(
        owner: str, repo: str, title: str, body: str = "", labels: list[int] | None = None
    ) -> str:
        """Create a Forgejo issue in a repository (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            repo_path = _repo_base(owner, repo)
            clean_title = _require_text(title, "title", _MAX_TITLE)
            payload: dict[str, Any] = {"title": clean_title, "body": _bounded_body(body)}
            if labels:
                if len(labels) > _MAX_LABELS:
                    raise ValueError(f"labels must contain at most {_MAX_LABELS} ids")
                payload["labels"] = [_positive_int(label, "label id") for label in labels]
        except ValueError as exc:
            return f"Error creating Forgejo issue: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(f"{repo_path}/issues", json=payload)
                _raise_for_write(resp)
                created = _json_body(resp)
                return format_json(
                    {
                        "id": created.get("id") if isinstance(created, dict) else None,
                        "number": created.get("number") if isinstance(created, dict) else None,
                        "issue": _issue_summary(created) if isinstance(created, dict) else created,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error creating Forgejo issue: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def forgejo_issue_edit(
        owner: str,
        repo: str,
        index: int,
        title: str | None = None,
        body: str | None = None,
        state: str = "",
    ) -> str:
        """Edit or open/close a Forgejo issue (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            issue_path = f"{_repo_base(owner, repo)}/issues/{_positive_int(index, 'index')}"
            payload: dict[str, Any] = {}
            if title is not None:
                payload["title"] = _require_text(title, "title", _MAX_TITLE)
            if body is not None:
                payload["body"] = _bounded_body(body)
            if state.strip():
                clean_state = state.strip().lower()
                if clean_state not in ("open", "closed"):
                    raise ValueError("state must be 'open' or 'closed'")
                payload["state"] = clean_state
            if not payload:
                raise ValueError("at least one field to update is required")
        except ValueError as exc:
            return f"Error editing Forgejo issue: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.patch(issue_path, json=payload)
                _raise_for_write(resp)
                updated = _json_body(resp)
                return format_json(
                    {
                        "number": updated.get("number", index) if isinstance(updated, dict) else index,
                        "issue": _issue_summary(updated) if isinstance(updated, dict) else updated,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error editing Forgejo issue: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def forgejo_issue_delete(owner: str, repo: str, index: int) -> str:
        """Delete a Forgejo issue (admin-only; requires repository admin, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            issue_path = f"{_repo_base(owner, repo)}/issues/{_positive_int(index, 'index')}"
        except ValueError as exc:
            return f"Error deleting Forgejo issue: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(issue_path)
                _raise_for_write(resp)
                return format_json(
                    {"repo": f"{owner.strip()}/{repo.strip()}", "index": int(index), "deleted": True},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error deleting Forgejo issue: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=False,
            idempotentHint=False,
            openWorldHint=True,
        )
    )
    async def forgejo_issue_comment_create(owner: str, repo: str, index: int, body: str) -> str:
        """Create a comment on a Forgejo issue (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            issue_path = f"{_repo_base(owner, repo)}/issues/{_positive_int(index, 'index')}"
            clean_body = _require_text(body, "body", _MAX_BODY)
        except ValueError as exc:
            return f"Error creating Forgejo issue comment: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(f"{issue_path}/comments", json={"body": clean_body})
                _raise_for_write(resp)
                created = _json_body(resp)
                return format_json(
                    {
                        "id": created.get("id") if isinstance(created, dict) else None,
                        "comment": _comment_summary(created) if isinstance(created, dict) else created,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error creating Forgejo issue comment: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def forgejo_issue_comment_edit(
        owner: str, repo: str, comment_id: int, body: str
    ) -> str:
        """Edit a Forgejo issue comment by comment id (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            comment_path = f"{_repo_base(owner, repo)}/issues/comments/{_positive_int(comment_id, 'comment_id')}"
            clean_body = _require_text(body, "body", _MAX_BODY)
        except ValueError as exc:
            return f"Error editing Forgejo issue comment: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.patch(comment_path, json={"body": clean_body})
                _raise_for_write(resp)
                updated = _json_body(resp)
                return format_json(
                    {
                        "id": updated.get("id", comment_id) if isinstance(updated, dict) else comment_id,
                        "comment": _comment_summary(updated) if isinstance(updated, dict) else updated,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error editing Forgejo issue comment: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def forgejo_issue_comment_delete(owner: str, repo: str, comment_id: int) -> str:
        """Delete a Forgejo issue comment by comment id (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            comment_path = f"{_repo_base(owner, repo)}/issues/comments/{_positive_int(comment_id, 'comment_id')}"
        except ValueError as exc:
            return f"Error deleting Forgejo issue comment: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(comment_path)
                _raise_for_write(resp)
                return format_json(
                    {"repo": f"{owner.strip()}/{repo.strip()}", "id": int(comment_id), "deleted": True},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error deleting Forgejo issue comment: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def forgejo_file_get(owner: str, repo: str, path: str, ref: str = "") -> str:
        """Read a Forgejo repository file (or list a directory) by path (admin-only, read-only)."""
        token = await _get_admin_user_token(cfg)
        try:
            repo_path = _repo_base(owner, repo)
            file_path = _file_path(path)
        except ValueError as exc:
            return f"Error reading Forgejo file: {exc}"
        params = {"ref": ref.strip()} if ref.strip() else None
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get(f"{repo_path}/contents/{file_path}", params=params)
                resp.raise_for_status()
                payload = resp.json()
                if isinstance(payload, list):
                    entries = [
                        {
                            "name": item.get("name"),
                            "path": item.get("path"),
                            "type": item.get("type"),
                            "size": item.get("size"),
                            "sha": item.get("sha"),
                        }
                        for item in payload[:100]
                        if isinstance(item, dict)
                    ]
                    return format_json(
                        {"path": path.strip(), "count": len(entries), "entries": entries},
                        max_chars=max_chars,
                    )
                return format_json(_file_summary(payload, max_chars), max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Forgejo file: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=False,
            idempotentHint=False,
            openWorldHint=True,
        )
    )
    async def forgejo_file_create(
        owner: str, repo: str, path: str, content: str, message: str, branch: str = ""
    ) -> str:
        """Create a file in a Forgejo repository with base64-encoded content (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            repo_path = _repo_base(owner, repo)
            file_path = _file_path(path)
            raw = content.encode("utf-8")
            if len(raw) > _MAX_FILE_BYTES:
                raise ValueError(f"content must be at most {_MAX_FILE_BYTES} bytes")
            clean_message = _require_text(message, "message", _MAX_COMMIT_MESSAGE)
            payload: dict[str, Any] = {
                "content": base64.b64encode(raw).decode("ascii"),
                "message": clean_message,
            }
            if branch.strip():
                payload["branch"] = branch.strip()[:100]
        except ValueError as exc:
            return f"Error creating Forgejo file: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(f"{repo_path}/contents/{file_path}", json=payload)
                _raise_for_write(resp)
                created = _json_body(resp)
                return format_json(_file_write_summary(created), max_chars=max_chars)
        except Exception as exc:
            return f"Error creating Forgejo file: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=False,
            openWorldHint=True,
        )
    )
    async def forgejo_file_update(
        owner: str,
        repo: str,
        path: str,
        content: str,
        message: str,
        sha: str,
        branch: str = "",
    ) -> str:
        """Update a Forgejo file using the current blob SHA (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            repo_path = _repo_base(owner, repo)
            file_path = _file_path(path)
            clean_sha = _require_text(sha, "sha", 64)
            raw = content.encode("utf-8")
            if len(raw) > _MAX_FILE_BYTES:
                raise ValueError(f"content must be at most {_MAX_FILE_BYTES} bytes")
            clean_message = _require_text(message, "message", _MAX_COMMIT_MESSAGE)
            payload: dict[str, Any] = {
                "content": base64.b64encode(raw).decode("ascii"),
                "message": clean_message,
                "sha": clean_sha,
            }
            if branch.strip():
                payload["branch"] = branch.strip()[:100]
        except ValueError as exc:
            return f"Error updating Forgejo file: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.put(f"{repo_path}/contents/{file_path}", json=payload)
                _raise_for_write(resp)
                updated = _json_body(resp)
                return format_json(_file_write_summary(updated), max_chars=max_chars)
        except Exception as exc:
            return f"Error updating Forgejo file: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def forgejo_file_delete(
        owner: str, repo: str, path: str, message: str, sha: str, branch: str = ""
    ) -> str:
        """Delete a Forgejo file using the current blob SHA (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            repo_path = _repo_base(owner, repo)
            file_path = _file_path(path)
            clean_sha = _require_text(sha, "sha", 64)
            clean_message = _require_text(message, "message", _MAX_COMMIT_MESSAGE)
            payload: dict[str, Any] = {"message": clean_message, "sha": clean_sha}
            if branch.strip():
                payload["branch"] = branch.strip()[:100]
        except ValueError as exc:
            return f"Error deleting Forgejo file: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.request(
                    "DELETE", f"{repo_path}/contents/{file_path}", json=payload
                )
                _raise_for_write(resp)
                return format_json(
                    {"path": path.strip(), "sha": sha.strip(), "deleted": True},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error deleting Forgejo file: {sanitize_error(exc, (token,))}"

    def _file_write_summary(payload: Any) -> dict[str, Any]:
        if not isinstance(payload, dict):
            return {"file": payload}
        content = payload.get("content") if isinstance(payload.get("content"), dict) else {}
        commit = payload.get("commit") if isinstance(payload.get("commit"), dict) else {}
        return {
            "path": content.get("path"),
            "sha": content.get("sha"),
            "commit_sha": commit.get("sha"),
            "html_url": content.get("html_url"),
        }

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def forgejo_commits_recent(owner: str, repo: str, limit: int = 10, page: int = 1) -> str:
        """List recent commits in a Forgejo repository (admin-only, read-only)."""
        token = await _get_admin_user_token(cfg)
        headers = {"Authorization": f"token {token}", "Accept": "application/json"}
        try:
            path = _repo_base(owner, repo)
            page = _positive_int(page, "page", 1_000_000)
            size = max(1, min(limit, 25))
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(
                    path + "/commits",
                    params={"limit": size, "page": page},
                )
                resp.raise_for_status()
                commits = [
                    {
                        "sha": str(c.get("sha", "")),
                        "message": ((c.get("commit") or {}).get("message") or "").splitlines()[0]
                        if ((c.get("commit") or {}).get("message") or "").splitlines()
                        else "",
                        "date": ((c.get("commit") or {}).get("committer") or {}).get("date"),
                    }
                    for c in resp.json()
                ]
                return format_json({"repo": f"{owner}/{repo}", "count": len(commits), "commits": commits,
                                    **_page_info(resp, page, size, len(commits))}, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing Forgejo commits: {sanitize_error(exc, (token,))}"

    async def _repo_read(owner: str, repo: str, suffix: str, collection: str = "",
                         page: int = 1, limit: int = 30, extra: dict[str, Any] | None = None,
                         tree: bool = False) -> str:
        token = await _get_admin_user_token(cfg)
        try:
            path = _repo_base(owner, repo) + suffix
            params = dict(extra or {})
            size = max(1, min(limit, 100))
            page = _positive_int(page, "page", 1_000_000)
            if collection:
                params.update({"page": page, "per_page" if tree else "limit": size})
            async with make_async_client(cfg.server, base_url=base_url, headers=_headers(token),
                                         transport=transport, follow_redirects=False) as client:
                response = await client.get(path, params=params)
                response.raise_for_status()
                body = response.json()
            if not collection:
                if not isinstance(body, dict):
                    raise ValueError("unexpected Forgejo object response")
                return format_json(body, max_chars=max_chars)
            rows = body.get(collection) if isinstance(body, dict) else body
            if not isinstance(rows, list):
                raise ValueError(f"unexpected Forgejo {collection} response")
            total = body.get("total_count") if isinstance(body, dict) else None
            result = dict(body) if isinstance(body, dict) else {collection: rows}
            result.update({"repo": f"{owner}/{repo}", "count": len(rows),
                           **_page_info(response, page, size, len(rows), total)})
            return format_json(result, max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Forgejo: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def forgejo_branches_list(owner: str, repo: str, page: int = 1, limit: int = 30) -> str:
        """List repository branches and their commit metadata (admin-only)."""
        return await _repo_read(owner, repo, "/branches", "branches", page, limit)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def forgejo_tags_list(owner: str, repo: str, page: int = 1, limit: int = 30) -> str:
        """List repository tags with their commit targets (admin-only)."""
        return await _repo_read(owner, repo, "/tags", "tags", page, limit)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def forgejo_releases_list(owner: str, repo: str, page: int = 1, limit: int = 30) -> str:
        """List releases and release asset metadata; does not download assets (admin-only)."""
        return await _repo_read(owner, repo, "/releases", "releases", page, limit)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def forgejo_tree_list(owner: str, repo: str, sha: str, recursive: bool = False,
                               page: int = 1, limit: int = 50) -> str:
        """List a Git tree's file paths/types/blob SHAs, preserving tree truncation and paging metadata."""
        sha = _require_text(sha, "sha", 200)
        return await _repo_read(owner, repo, "/git/trees/" + quote(sha, safe=""), "tree", page, limit,
                                {"recursive": str(recursive).lower()}, tree=True)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def forgejo_actions_runs_list(owner: str, repo: str, page: int = 1, limit: int = 30) -> str:
        """List Actions workflow runs with status/conclusion (admin-only)."""
        return await _repo_read(owner, repo, "/actions/runs", "workflow_runs", page, limit)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def forgejo_actions_run_get(owner: str, repo: str, run_id: int) -> str:
        """Read one Actions run's status, conclusion and metadata (admin-only)."""
        run_id = _positive_int(run_id, "run_id")
        return await _repo_read(owner, repo, f"/actions/runs/{run_id}")

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def forgejo_actions_run_jobs(owner: str, repo: str, run_id: int, page: int = 1, limit: int = 30) -> str:
        """List jobs and step statuses for one Actions run; does not read job logs (admin-only)."""
        run_id = _positive_int(run_id, "run_id")
        return await _repo_read(owner, repo, f"/actions/runs/{run_id}/jobs", "jobs", page, limit)

    return True
