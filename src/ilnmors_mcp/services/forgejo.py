"""Forgejo adapter (admin-only per existing routing): reads plus repo/issue/comment/file/pull/label/milestone/release writes."""

from __future__ import annotations

import base64
import binascii
import re
import secrets
from typing import Any
from urllib.parse import quote
from urllib.parse import parse_qs, urlsplit

import httpx
from mcp.types import ToolAnnotations

from .. import transfers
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
_MAX_TEXT_FETCH = 2_000_000
_RELEASE_ASSET_MAX_BYTES = 512 * 1024 * 1024

_MERGE_STYLES = frozenset(
    {"merge", "rebase", "rebase-merge", "squash", "fast-forward-only", "manually-merged"}
)
_REVIEW_EVENTS = frozenset({"APPROVED", "REQUEST_CHANGES", "COMMENT", "PENDING"})
_LABEL_COLOR = re.compile(r"^#?[0-9a-fA-F]{6}$")

_READ = ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True)
_WRITE = dict(readOnlyHint=False, openWorldHint=True)
_CREATE = ToolAnnotations(**_WRITE, destructiveHint=False, idempotentHint=False)
_UPDATE = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=True)
_DELETE = ToolAnnotations(**_WRITE, destructiveHint=True, idempotentHint=True)
_STATE = ToolAnnotations(**_WRITE, destructiveHint=False, idempotentHint=True)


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


def _non_negative_int(value: int, field: str, maximum: int = 10_000_000) -> int:
    try:
        number = int(value)
    except (TypeError, ValueError) as exc:
        raise ValueError(f"{field} must be a non-negative integer") from exc
    if not 0 <= number <= maximum:
        raise ValueError(f"{field} must be between 0 and {maximum}")
    return number


def _text_chunk(text: str, offset: int, chunk_size: int, field: str = "content") -> dict[str, Any]:
    total = len(text)
    chunk = text[offset:offset + chunk_size]
    has_more = offset + len(chunk) < total
    return {
        "offset": offset,
        "chunk_chars": len(chunk),
        "total_chars": total,
        "has_more": has_more,
        "next_offset": offset + len(chunk) if has_more else None,
        field: chunk,
    }


def _assignee_logins(value: list[str] | None, count_cap: int = 10) -> list[str]:
    if value is None:
        return []
    if len(value) > count_cap:
        raise ValueError(f"assignees must contain at most {count_cap} names")
    return [_require_text(name, "assignee", 100) for name in value]


def _label_ids(value: list[int] | None) -> list[int]:
    if value is None:
        return []
    if len(value) > _MAX_LABELS:
        raise ValueError(f"labels must contain at most {_MAX_LABELS} ids")
    return [_positive_int(label, "label id") for label in value]


def _pull_summary(pr: dict[str, Any], include_body: bool = True) -> dict[str, Any]:
    base = pr.get("base") if isinstance(pr.get("base"), dict) else {}
    head = pr.get("head") if isinstance(pr.get("head"), dict) else {}
    labels = pr.get("labels")
    return {
        "number": pr.get("number"),
        "title": pr.get("title"),
        "state": pr.get("state"),
        "body": pr.get("body") if include_body else None,
        "draft": pr.get("draft"),
        "merged": pr.get("merged"),
        "mergeable": pr.get("mergeable"),
        "head_ref": head.get("ref"),
        "base_ref": base.get("ref"),
        "user": (pr.get("user") or {}).get("login") if isinstance(pr.get("user"), dict) else None,
        "assignees": [
            a.get("login") for a in pr.get("assignees") or [] if isinstance(a, dict)
        ],
        "labels": [
            l.get("name") for l in (labels or []) if isinstance(l, dict)
        ],
        "milestone": pr.get("milestone").get("title")
        if isinstance(pr.get("milestone"), dict) else None,
        "changed_files": pr.get("changed_files"),
        "html_url": pr.get("html_url"),
        "created_at": pr.get("created_at"),
        "updated_at": pr.get("updated_at"),
    }


def _review_summary(review: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": review.get("id"),
        "state": review.get("state"),
        "body": review.get("body"),
        "user": (review.get("user") or {}).get("login")
        if isinstance(review.get("user"), dict) else None,
        "official": review.get("official"),
        "stale": review.get("stale"),
        "dismissed": review.get("dismissed"),
        "commit_id": review.get("commit_id"),
        "comments_count": review.get("comments_count"),
        "submitted_at": review.get("submitted_at"),
        "html_url": review.get("html_url"),
    }


def _label_summary(label: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": label.get("id"),
        "name": label.get("name"),
        "color": label.get("color"),
        "description": label.get("description"),
        "exclusive": label.get("exclusive"),
        "is_archived": label.get("is_archived"),
        "url": label.get("url"),
    }


def _milestone_summary(milestone: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": milestone.get("id"),
        "title": milestone.get("title"),
        "description": milestone.get("description"),
        "state": milestone.get("state"),
        "due_on": milestone.get("due_on"),
        "open_issues": milestone.get("open_issues"),
        "closed_issues": milestone.get("closed_issues"),
    }


def _release_summary(release: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": release.get("id"),
        "tag_name": release.get("tag_name"),
        "name": release.get("name"),
        "body": release.get("body"),
        "draft": release.get("draft"),
        "prerelease": release.get("prerelease"),
        "target_commitish": release.get("target_commitish"),
        "assets": [
            {
                "id": asset.get("id"),
                "name": asset.get("name"),
                "size": asset.get("size"),
                "browser_download_url": asset.get("browser_download_url"),
            }
            for asset in release.get("assets") or [] if isinstance(asset, dict)
        ],
        "html_url": release.get("html_url"),
        "created_at": release.get("created_at"),
    }


def _changed_file_summary(file: dict[str, Any]) -> dict[str, Any]:
    return {
        "filename": file.get("filename"),
        "status": file.get("status"),
        "additions": file.get("additions"),
        "deletions": file.get("deletions"),
        "changes": file.get("changes"),
        "previous_filename": file.get("previous_filename"),
        "html_url": file.get("html_url"),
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
    async def forgejo_repo_update(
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
    async def forgejo_issue_update(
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
    async def forgejo_issue_comment_update(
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
    async def forgejo_commits_list(owner: str, repo: str, limit: int = 10, page: int = 1) -> str:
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
    async def forgejo_tree_entries_list(owner: str, repo: str, sha: str, recursive: bool = False,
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
    async def forgejo_actions_run_jobs_list(owner: str, repo: str, run_id: int, page: int = 1, limit: int = 30) -> str:
        """List jobs and step statuses for one Actions run; does not read job logs (admin-only)."""
        run_id = _positive_int(run_id, "run_id")
        return await _repo_read(owner, repo, f"/actions/runs/{run_id}/jobs", "jobs", page, limit)

    async def _paged_array(owner: str, repo: str, suffix: str, rows_key: str, page: int, limit: int,
                           max_limit: int, shape: Any, error_label: str,
                           extra: dict[str, Any] | None = None) -> str:
        token = await _get_admin_user_token(cfg)
        try:
            path = _repo_base(owner, repo) + suffix
            page = _positive_int(page, "page", 1_000_000)
            size = max(1, min(limit, max_limit))
            async with make_async_client(cfg.server, base_url=base_url, headers=_headers(token),
                                         transport=transport) as client:
                resp = await client.get(path, params={**(extra or {}), "page": page, "limit": size})
                resp.raise_for_status()
                rows = resp.json()
                if not isinstance(rows, list):
                    raise ValueError(f"unexpected Forgejo {rows_key} response")
                shaped = [shape(row) for row in rows if isinstance(row, dict)]
                return format_json(
                    {"repo": f"{owner}/{repo}", "count": len(shaped), rows_key: shaped,
                     **_page_info(resp, page, size, len(shaped))}, max_chars=max_chars
                )
        except Exception as exc:
            return f"Error reading Forgejo {error_label}: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def forgejo_pulls_list(owner: str, repo: str, state: str = "open", limit: int = 20, page: int = 1) -> str:
        """List pull requests in a Forgejo repository with state and paging metadata (admin-only, read-only)."""
        if state not in ("open", "closed", "all"):
            return "Error listing Forgejo pull requests: state must be open, closed, or all"
        return await _paged_array(owner, repo, "/pulls", "pull_requests", page, limit, 30,
                                  lambda pr: _pull_summary(pr, include_body=False)
                                  if isinstance(pr, dict) else pr,
                                  "pull requests", {"state": state})

    @mcp.tool(annotations=_READ)
    async def forgejo_pull_get(owner: str, repo: str, index: int) -> str:
        """Read one Forgejo pull request: branches, labels, assignees, merge state (admin-only, read-only)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = f"{_repo_base(owner, repo)}/pulls/{_positive_int(index, 'index')}"
        except ValueError as exc:
            return f"Error reading Forgejo pull request: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get(path)
                resp.raise_for_status()
                return format_json(_pull_summary(resp.json()), max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Forgejo pull request: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_CREATE)
    async def forgejo_pull_create(
        owner: str, repo: str, title: str, head: str, base: str, body: str = "",
        assignees: list[str] | None = None, labels: list[int] | None = None,
        milestone: int | None = None,
    ) -> str:
        """Open a Forgejo pull request from head branch into base branch (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            repo_path = _repo_base(owner, repo)
            clean_title = _require_text(title, "title", _MAX_TITLE)
            payload: dict[str, Any] = {
                "title": clean_title,
                "head": _require_text(head, "head", 300),
                "base": _require_text(base, "base", 300),
                "body": _bounded_body(body),
            }
            if assignees:
                payload["assignees"] = _assignee_logins(assignees)
            if labels:
                payload["labels"] = _label_ids(labels)
            if milestone is not None:
                payload["milestone"] = _positive_int(milestone, "milestone")
        except ValueError as exc:
            return f"Error creating Forgejo pull request: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(f"{repo_path}/pulls", json=payload)
                _raise_for_write(resp)
                created = _json_body(resp)
                return format_json(
                    {
                        "number": created.get("number") if isinstance(created, dict) else None,
                        "pull_request": _pull_summary(created) if isinstance(created, dict) else created,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error creating Forgejo pull request: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_UPDATE)
    async def forgejo_pull_update(
        owner: str, repo: str, index: int,
        title: str | None = None, body: str | None = None, state: str = "", base: str = "",
        assignees: list[str] | None = None, labels: list[int] | None = None,
        milestone: int | None = None,
    ) -> str:
        """Edit a Forgejo pull request or open/close it; labels and assignees replace the current ones (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = f"{_repo_base(owner, repo)}/pulls/{_positive_int(index, 'index')}"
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
            if base.strip():
                payload["base"] = _require_text(base, "base", 300)
            if assignees is not None:
                payload["assignees"] = _assignee_logins(assignees)
            if labels is not None:
                payload["labels"] = _label_ids(labels)
            if milestone is not None:
                payload["milestone"] = _positive_int(milestone, "milestone")
            if not payload:
                raise ValueError("at least one field to update is required")
        except ValueError as exc:
            return f"Error editing Forgejo pull request: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.patch(path, json=payload)
                _raise_for_write(resp)
                updated = _json_body(resp)
                return format_json(
                    {
                        "number": updated.get("number", index) if isinstance(updated, dict) else index,
                        "pull_request": _pull_summary(updated) if isinstance(updated, dict) else updated,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error editing Forgejo pull request: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def forgejo_pull_files_list(owner: str, repo: str, index: int, limit: int = 20, page: int = 1) -> str:
        """List the changed files of a Forgejo pull request with additions/deletions (admin-only, read-only)."""
        try:
            suffix = f"/pulls/{_positive_int(index, 'index')}/files"
        except ValueError as exc:
            return f"Error listing Forgejo pull request files: {exc}"
        return await _paged_array(owner, repo, suffix, "files", page, limit, 50,
                                  _changed_file_summary, "pull request files")

    @mcp.tool(annotations=_READ)
    async def forgejo_pull_diff_get(owner: str, repo: str, index: int, offset: int = 0, chunk_size: int = 0) -> str:
        """Read a bounded chunk of a Forgejo pull request's unified diff; continue with next_offset (admin-only, read-only)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = f"{_repo_base(owner, repo)}/pulls/{_positive_int(index, 'index')}.diff"
            offset = _non_negative_int(offset, "offset")
        except ValueError as exc:
            return f"Error reading Forgejo pull request diff: {exc}"
        budget = max(200, max_chars - 800)
        size = budget if chunk_size <= 0 else max(200, min(chunk_size, budget))
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get(path)
                resp.raise_for_status()
                text = resp.text
                truncated_fetch = False
                if len(text) > _MAX_TEXT_FETCH:
                    text = text[:_MAX_TEXT_FETCH]
                    truncated_fetch = True
            return format_json(
                {"repo": f"{owner}/{repo}", "index": int(index), "truncated_fetch": truncated_fetch,
                 **_text_chunk(text, offset, size)},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error reading Forgejo pull request diff: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_UPDATE)
    async def forgejo_pull_merge(
        owner: str, repo: str, index: int, do: str = "merge", merge_title_field: str = "",
        merge_message_field: str = "", delete_branch_after_merge: bool = False,
        force_merge: bool = False,
    ) -> str:
        """Merge a Forgejo pull request (admin-only, destructive: merging is final upstream; do is merge, rebase, rebase-merge, squash, fast-forward-only or manually-merged)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = f"{_repo_base(owner, repo)}/pulls/{_positive_int(index, 'index')}/merge"
            style = do.strip().lower()
            if style not in _MERGE_STYLES:
                raise ValueError(
                    "do must be one of merge, rebase, rebase-merge, squash, fast-forward-only, manually-merged"
                )
            payload: dict[str, Any] = {"Do": style}
            if merge_title_field.strip():
                payload["MergeTitleField"] = _require_text(merge_title_field, "merge_title_field", 255)
            if merge_message_field.strip():
                payload["MergeMessageField"] = _bounded_body(merge_message_field, "merge_message_field")
            if delete_branch_after_merge:
                payload["delete_branch_after_merge"] = True
            if force_merge:
                payload["force_merge"] = True
        except ValueError as exc:
            return f"Error merging Forgejo pull request: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(path, json=payload)
                _raise_for_write(resp)
                return format_json(
                    {"repo": f"{owner}/{repo}", "number": int(index), "do": style, "merged": True},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error merging Forgejo pull request: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def forgejo_pull_reviews_list(owner: str, repo: str, index: int, limit: int = 20, page: int = 1) -> str:
        """List the reviews of a Forgejo pull request with their approval state (admin-only, read-only)."""
        try:
            suffix = f"/pulls/{_positive_int(index, 'index')}/reviews"
        except ValueError as exc:
            return f"Error listing Forgejo pull request reviews: {exc}"
        return await _paged_array(owner, repo, suffix, "reviews", page, limit, 50,
                                  _review_summary, "pull request reviews")

    @mcp.tool(annotations=_CREATE)
    async def forgejo_pull_review_create(
        owner: str, repo: str, index: int, event: str, body: str = "", commit_id: str = ""
    ) -> str:
        """Review a Forgejo pull request: event APPROVED, REQUEST_CHANGES, COMMENT or PENDING with a body (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = f"{_repo_base(owner, repo)}/pulls/{_positive_int(index, 'index')}/reviews"
            clean_event = event.strip().upper()
            if clean_event not in _REVIEW_EVENTS:
                raise ValueError("event must be one of APPROVED, REQUEST_CHANGES, COMMENT, PENDING")
            payload: dict[str, Any] = {"event": clean_event, "body": _bounded_body(body)}
            if commit_id.strip():
                payload["commit_id"] = _require_text(commit_id, "commit_id", 64)
        except ValueError as exc:
            return f"Error reviewing Forgejo pull request: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(path, json=payload)
                _raise_for_write(resp)
                created = _json_body(resp)
                return format_json(
                    {
                        "id": created.get("id") if isinstance(created, dict) else None,
                        "review": _review_summary(created) if isinstance(created, dict) else created,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error reviewing Forgejo pull request: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def forgejo_labels_list(owner: str, repo: str, limit: int = 30, page: int = 1) -> str:
        """List a Forgejo repository's labels with colors and paging metadata (admin-only, read-only)."""
        return await _paged_array(owner, repo, "/labels", "labels", page, limit, 50,
                                  _label_summary, "labels")

    @mcp.tool(annotations=_CREATE)
    async def forgejo_label_create(
        owner: str, repo: str, name: str, color: str, description: str = "", exclusive: bool = False
    ) -> str:
        """Create a label in a Forgejo repository; color is a six-digit hex value (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            repo_path = _repo_base(owner, repo)
            payload: dict[str, Any] = {
                "name": _require_text(name, "name", 100),
                "color": _require_text(color, "color", 32),
                "description": _bounded_body(description, "description"),
                "exclusive": bool(exclusive),
            }
            if not _LABEL_COLOR.fullmatch(payload["color"]):
                raise ValueError("color must be a six-digit hex value, e.g. #00aabb")
        except ValueError as exc:
            return f"Error creating Forgejo label: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(f"{repo_path}/labels", json=payload)
                _raise_for_write(resp)
                created = _json_body(resp)
                return format_json(
                    {
                        "id": created.get("id") if isinstance(created, dict) else None,
                        "label": _label_summary(created) if isinstance(created, dict) else created,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error creating Forgejo label: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_UPDATE)
    async def forgejo_label_update(
        owner: str, repo: str, label_id: int, name: str | None = None, color: str | None = None,
        description: str | None = None, exclusive: bool | None = None,
    ) -> str:
        """Update one Forgejo repository label; omitted fields are unchanged (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = f"{_repo_base(owner, repo)}/labels/{_positive_int(label_id, 'label_id')}"
            payload: dict[str, Any] = {}
            if name is not None:
                payload["name"] = _require_text(name, "name", 100)
            if color is not None:
                clean_color = _require_text(color, "color", 32)
                if not _LABEL_COLOR.fullmatch(clean_color):
                    raise ValueError("color must be a six-digit hex value, e.g. #00aabb")
                payload["color"] = clean_color
            if description is not None:
                payload["description"] = _bounded_body(description, "description")
            if exclusive is not None:
                payload["exclusive"] = bool(exclusive)
            if not payload:
                raise ValueError("at least one field to update is required")
        except ValueError as exc:
            return f"Error editing Forgejo label: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.patch(path, json=payload)
                _raise_for_write(resp)
                updated = _json_body(resp)
                return format_json(
                    {
                        "id": updated.get("id", label_id) if isinstance(updated, dict) else label_id,
                        "label": _label_summary(updated) if isinstance(updated, dict) else updated,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error editing Forgejo label: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_DELETE)
    async def forgejo_label_delete(owner: str, repo: str, label_id: int) -> str:
        """Delete one Forgejo repository label and remove it from issues (admin-only, destructive)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = f"{_repo_base(owner, repo)}/labels/{_positive_int(label_id, 'label_id')}"
        except ValueError as exc:
            return f"Error deleting Forgejo label: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(path)
                _raise_for_write(resp)
                return format_json(
                    {"repo": f"{owner.strip()}/{repo.strip()}", "id": int(label_id), "deleted": True},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error deleting Forgejo label: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def forgejo_issue_labels_list(owner: str, repo: str, index: int) -> str:
        """List the labels currently attached to one Forgejo issue or pull request (admin-only, read-only)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = f"{_repo_base(owner, repo)}/issues/{_positive_int(index, 'index')}/labels"
        except ValueError as exc:
            return f"Error reading Forgejo issue labels: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get(path)
                resp.raise_for_status()
                rows = resp.json()
                if not isinstance(rows, list):
                    raise ValueError("unexpected Forgejo labels response")
                return format_json(
                    {"repo": f"{owner}/{repo}", "count": len(rows),
                     "labels": [_label_summary(row) for row in rows if isinstance(row, dict)]},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error reading Forgejo issue labels: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_CREATE)
    async def forgejo_issue_label_add(owner: str, repo: str, index: int, labels: list[int]) -> str:
        """Attach existing labels to one Forgejo issue or pull request by label id (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = f"{_repo_base(owner, repo)}/issues/{_positive_int(index, 'index')}/labels"
            payload = {"labels": _label_ids(labels)}
        except ValueError as exc:
            return f"Error adding Forgejo issue labels: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(path, json=payload)
                _raise_for_write(resp)
                rows = _json_body(resp)
                if not isinstance(rows, list):
                    raise ValueError("unexpected Forgejo labels response")
                return format_json(
                    {"repo": f"{owner}/{repo}", "count": len(rows),
                     "labels": [_label_summary(row) for row in rows if isinstance(row, dict)]},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error adding Forgejo issue labels: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_UPDATE)
    async def forgejo_issue_labels_replace(owner: str, repo: str, index: int, labels: list[int]) -> str:
        """Replace all labels on one Forgejo issue or pull request; labels not listed are removed (admin-only, destructive)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = f"{_repo_base(owner, repo)}/issues/{_positive_int(index, 'index')}/labels"
            payload = {"labels": _label_ids(labels)}
        except ValueError as exc:
            return f"Error replacing Forgejo issue labels: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.put(path, json=payload)
                _raise_for_write(resp)
                rows = _json_body(resp)
                if not isinstance(rows, list):
                    raise ValueError("unexpected Forgejo labels response")
                return format_json(
                    {"repo": f"{owner}/{repo}", "count": len(rows),
                     "labels": [_label_summary(row) for row in rows if isinstance(row, dict)]},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error replacing Forgejo issue labels: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_DELETE)
    async def forgejo_issue_label_remove(owner: str, repo: str, index: int, label_id: int) -> str:
        """Remove one label from a Forgejo issue or pull request; the label itself is kept (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = (f"{_repo_base(owner, repo)}/issues/{_positive_int(index, 'index')}"
                    f"/labels/{_positive_int(label_id, 'label_id')}")
        except ValueError as exc:
            return f"Error removing Forgejo issue label: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(path)
                _raise_for_write(resp)
                return format_json(
                    {"repo": f"{owner.strip()}/{repo.strip()}", "index": int(index),
                     "label_id": int(label_id), "deleted": True},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error removing Forgejo issue label: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def forgejo_milestones_list(owner: str, repo: str, state: str = "open", limit: int = 30, page: int = 1) -> str:
        """List a Forgejo repository's milestones with state and due dates (admin-only, read-only)."""
        if state not in ("open", "closed", "all"):
            return "Error listing Forgejo milestones: state must be open, closed, or all"
        return await _paged_array(owner, repo, "/milestones", "milestones", page, limit, 50,
                                  _milestone_summary, "milestones", {"state": state})

    @mcp.tool(annotations=_READ)
    async def forgejo_milestone_get(owner: str, repo: str, milestone_id: int) -> str:
        """Read one Forgejo milestone by id (admin-only, read-only)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = f"{_repo_base(owner, repo)}/milestones/{_positive_int(milestone_id, 'milestone_id')}"
        except ValueError as exc:
            return f"Error reading Forgejo milestone: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get(path)
                resp.raise_for_status()
                return format_json(_milestone_summary(resp.json()), max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Forgejo milestone: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_CREATE)
    async def forgejo_milestone_create(
        owner: str, repo: str, title: str, description: str = "", due_on: str = "", state: str = ""
    ) -> str:
        """Create a Forgejo milestone; due_on is RFC 3339 and state open or closed (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            repo_path = _repo_base(owner, repo)
            payload: dict[str, Any] = {
                "title": _require_text(title, "title", 200),
                "description": _bounded_body(description, "description"),
            }
            if due_on.strip():
                payload["due_on"] = _require_text(due_on, "due_on", 64)
            if state.strip():
                clean_state = state.strip().lower()
                if clean_state not in ("open", "closed"):
                    raise ValueError("state must be 'open' or 'closed'")
                payload["state"] = clean_state
        except ValueError as exc:
            return f"Error creating Forgejo milestone: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(f"{repo_path}/milestones", json=payload)
                _raise_for_write(resp)
                created = _json_body(resp)
                return format_json(
                    {
                        "id": created.get("id") if isinstance(created, dict) else None,
                        "milestone": _milestone_summary(created) if isinstance(created, dict) else created,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error creating Forgejo milestone: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_UPDATE)
    async def forgejo_milestone_update(
        owner: str, repo: str, milestone_id: int, title: str | None = None,
        description: str | None = None, due_on: str = "", state: str = "",
    ) -> str:
        """Update one Forgejo milestone or open/close it; omitted fields are unchanged (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = f"{_repo_base(owner, repo)}/milestones/{_positive_int(milestone_id, 'milestone_id')}"
            payload: dict[str, Any] = {}
            if title is not None:
                payload["title"] = _require_text(title, "title", 200)
            if description is not None:
                payload["description"] = _bounded_body(description, "description")
            if due_on.strip():
                payload["due_on"] = _require_text(due_on, "due_on", 64)
            if state.strip():
                clean_state = state.strip().lower()
                if clean_state not in ("open", "closed"):
                    raise ValueError("state must be 'open' or 'closed'")
                payload["state"] = clean_state
            if not payload:
                raise ValueError("at least one field to update is required")
        except ValueError as exc:
            return f"Error editing Forgejo milestone: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.patch(path, json=payload)
                _raise_for_write(resp)
                updated = _json_body(resp)
                return format_json(
                    {
                        "id": updated.get("id", milestone_id) if isinstance(updated, dict) else milestone_id,
                        "milestone": _milestone_summary(updated) if isinstance(updated, dict) else updated,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error editing Forgejo milestone: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_DELETE)
    async def forgejo_milestone_delete(owner: str, repo: str, milestone_id: int) -> str:
        """Delete one Forgejo milestone; issues keep their state (admin-only, destructive)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = f"{_repo_base(owner, repo)}/milestones/{_positive_int(milestone_id, 'milestone_id')}"
        except ValueError as exc:
            return f"Error deleting Forgejo milestone: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(path)
                _raise_for_write(resp)
                return format_json(
                    {"repo": f"{owner.strip()}/{repo.strip()}", "id": int(milestone_id), "deleted": True},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error deleting Forgejo milestone: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_CREATE)
    async def forgejo_release_create(
        owner: str, repo: str, tag_name: str, name: str = "", body: str = "",
        target_commitish: str = "", draft: bool = False, prerelease: bool = False,
    ) -> str:
        """Create a Forgejo release for a tag (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            repo_path = _repo_base(owner, repo)
            payload: dict[str, Any] = {
                "tag_name": _require_text(tag_name, "tag_name", 200),
                "name": _require_text(name, "name", 200) if name.strip() else tag_name.strip(),
                "body": _bounded_body(body),
                "draft": bool(draft),
                "prerelease": bool(prerelease),
            }
            if target_commitish.strip():
                payload["target_commitish"] = _require_text(target_commitish, "target_commitish", 200)
        except ValueError as exc:
            return f"Error creating Forgejo release: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(f"{repo_path}/releases", json=payload)
                _raise_for_write(resp)
                created = _json_body(resp)
                return format_json(
                    {
                        "id": created.get("id") if isinstance(created, dict) else None,
                        "release": _release_summary(created) if isinstance(created, dict) else created,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error creating Forgejo release: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_UPDATE)
    async def forgejo_release_update(
        owner: str, repo: str, release_id: int, tag_name: str | None = None, name: str | None = None,
        body: str | None = None, target_commitish: str | None = None,
        draft: bool | None = None, prerelease: bool | None = None,
    ) -> str:
        """Update one Forgejo release; omitted fields are unchanged (admin-only, write)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = f"{_repo_base(owner, repo)}/releases/{_positive_int(release_id, 'release_id')}"
            payload: dict[str, Any] = {}
            if tag_name is not None:
                payload["tag_name"] = _require_text(tag_name, "tag_name", 200)
            if name is not None:
                payload["name"] = _require_text(name, "name", 200)
            if body is not None:
                payload["body"] = _bounded_body(body)
            if target_commitish is not None:
                payload["target_commitish"] = _require_text(target_commitish, "target_commitish", 200)
            if draft is not None:
                payload["draft"] = bool(draft)
            if prerelease is not None:
                payload["prerelease"] = bool(prerelease)
            if not payload:
                raise ValueError("at least one field to update is required")
        except ValueError as exc:
            return f"Error editing Forgejo release: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token, json_body=True),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.patch(path, json=payload)
                _raise_for_write(resp)
                updated = _json_body(resp)
                return format_json(
                    {
                        "id": updated.get("id", release_id) if isinstance(updated, dict) else release_id,
                        "release": _release_summary(updated) if isinstance(updated, dict) else updated,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error editing Forgejo release: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_DELETE)
    async def forgejo_release_delete(owner: str, repo: str, release_id: int) -> str:
        """Delete one Forgejo release (the tag and its assets are not removed with it) (admin-only, destructive)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = f"{_repo_base(owner, repo)}/releases/{_positive_int(release_id, 'release_id')}"
        except ValueError as exc:
            return f"Error deleting Forgejo release: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(path)
                _raise_for_write(resp)
                return format_json(
                    {"repo": f"{owner.strip()}/{repo.strip()}", "id": int(release_id), "deleted": True},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error deleting Forgejo release: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_READ)
    async def forgejo_release_transfer_info_get() -> str:
        """Show the raw-byte route to upload a Forgejo release asset. Never send file bytes through the model."""
        return transfers.transfer_info(
            "forgejo",
            "release_asset",
            {
                "owner": "repository owner (required)",
                "repo": "repository name (required)",
                "release_id": "release id the asset is attached to (required)",
                "name": "asset display name (optional; defaults to the upload filename)",
            },
        )

    @mcp.tool(annotations=_READ)
    async def forgejo_actions_job_log_get(
        owner: str, repo: str, job_id: int, offset: int = 0, chunk_size: int = 0
    ) -> str:
        """Read a bounded chunk of one Forgejo Actions job's log; continue with next_offset (admin-only, read-only)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = f"{_repo_base(owner, repo)}/actions/jobs/{_positive_int(job_id, 'job_id')}/logs"
            offset = _non_negative_int(offset, "offset")
        except ValueError as exc:
            return f"Error reading Forgejo Actions job log: {exc}"
        budget = max(200, max_chars - 800)
        size = budget if chunk_size <= 0 else max(200, min(chunk_size, budget))
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_headers(token), transport=transport
            ) as client:
                resp = await client.get(path)
                resp.raise_for_status()
                text = resp.text
                truncated_fetch = False
                if len(text) > _MAX_TEXT_FETCH:
                    text = text[:_MAX_TEXT_FETCH]
                    truncated_fetch = True
            return format_json(
                {"repo": f"{owner}/{repo}", "job_id": int(job_id), "truncated_fetch": truncated_fetch,
                 **_text_chunk(text, offset, size)},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error reading Forgejo Actions job log: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=_CREATE)
    async def forgejo_actions_job_rerun(owner: str, repo: str, job_id: int) -> str:
        """Rerun one Forgejo Actions job (admin-only, write: starts a fresh run consuming runner minutes)."""
        token = await _get_admin_user_token(cfg)
        try:
            path = f"{_repo_base(owner, repo)}/actions/jobs/{_positive_int(job_id, 'job_id')}/rerun"
        except ValueError as exc:
            return f"Error rerunning Forgejo Actions job: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post(path)
                _raise_for_write(resp)
                return format_json(
                    {"repo": f"{owner.strip()}/{repo.strip()}", "job_id": int(job_id), "rerun_started": True},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error rerunning Forgejo Actions job: {sanitize_error(exc, (token,))}"

    async def _upload_release_asset(user: Any, params: dict[str, str], filename: str | None,
                                    content_type: str, chunks: Any) -> dict[str, Any]:
        if not user.is_admin:
            raise PermissionDeniedError("Forgejo release asset upload requires an admin role.")
        email = (user.email or "").strip().lower()
        ucfg = await cfg.aget_user_service_cfg(email, "forgejo") if email else None
        token = resolve_secret(ucfg, "token") if ucfg else None
        if not token:
            raise PermissionDeniedError(f"Forgejo is not configured for user {email}.")
        owner = _owner_repo(params.get("owner") or "", "owner")
        repo = _owner_repo(params.get("repo") or "", "repo")
        release_id = _positive_int(params.get("release_id") or 0, "release_id")
        if not filename:
            raise ValueError("An upload filename is required (X-File-Name header or filename query param).")
        safe_name = filename.replace('"', "'")
        asset_name = (params.get("name") or "").strip() or safe_name
        if len(asset_name) > 200:
            raise ValueError("name must be at most 200 characters")
        boundary = secrets.token_hex(16)

        async def body() -> Any:
            header = (
                f'--{boundary}\r\nContent-Disposition: form-data; name="attachment"; '
                f'filename="{safe_name}"\r\nContent-Type: {content_type}\r\n\r\n'
            ).encode()
            yield header
            async for chunk in chunks:
                if chunk:
                    yield chunk
            yield f"\r\n--{boundary}--\r\n".encode()

        async with make_async_client(
            cfg.server,
            base_url=base_url,
            headers=_headers(token),
            follow_redirects=False,
            transport=transport,
        ) as client:
            resp = await client.post(
                f"/api/v1/repos/{owner}/{repo}/releases/{release_id}/assets",
                params={"name": asset_name},
                content=body(),
                headers={"Content-Type": f"multipart/form-data; boundary={boundary}"},
            )
            if resp.is_redirect:
                raise httpx.HTTPStatusError(
                    "redirect refused", request=resp.request, response=resp
                )
            # HTTPStatusError is an httpx.HTTPError, so the registry maps upstream
            # refusals (404 unknown release, 413 too large, ...) to transfer_failed.
            resp.raise_for_status()
            created = _json_body(resp)
            if not isinstance(created, dict):
                raise ValueError("unexpected Forgejo release asset response")
            return {
                "id": created.get("id"),
                "name": created.get("name") or asset_name,
                "size": created.get("size"),
                "uuid": created.get("uuid"),
                "browser_download_url": created.get("browser_download_url"),
            }

    transfers.register_upload(
        "forgejo",
        "release_asset",
        lambda cfg_arg, user, params, filename, content_type, size, chunks: _upload_release_asset(
            user, params, filename, content_type, chunks
        ),
        domain="ops",
        max_bytes=_RELEASE_ASSET_MAX_BYTES,
        content_types=None,
    )

    return True
