"""Forgejo extended capabilities: pulls, labels, milestones, releases, Actions, release-asset transfer."""

from __future__ import annotations

import asyncio
import json
from typing import Any

import httpx
import pytest
from starlette.testclient import TestClient

from ilnmors_mcp import transfers
from ilnmors_mcp.access_keys import MemoryAccessKeyStore
from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app
from test_access_keys import _issue_into

DIFF_TEXT = "x" * 12_000 + "END"
LOG_TEXT = "line-1\nline-2\nline-3\n"
ASSET_BYTES = b"\x89PNG fake release asset body" * 10


def client_for(handler, role="admin"):
    cfg = AppConfig(server=ServerConfig(auth_token="test", require_user_header=False,
        default_user="alice@test", default_role=role), services={"forgejo": {"base_url": "https://forgejo.test"}},
        users={"alice@test": {"forgejo": {"token": "alice-key"}}})
    return TestClient(build_app(cfg, transport=httpx.MockTransport(handler)))


def call(client, tool, **arguments):
    response = client.post("/mcp/ops", headers={"Authorization": "Bearer test", "Accept": "application/json, text/event-stream"},
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": tool, "arguments": arguments}})
    assert response.status_code == 200, response.text
    return json.loads(response.json()["result"]["content"][0]["text"])


def tools(client):
    response = client.post("/mcp/ops", headers={"Authorization": "Bearer test", "Accept": "application/json, text/event-stream"},
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
    assert response.status_code == 200, response.text
    return {tool["name"]: tool for tool in response.json()["result"]["tools"]}


def detail(result):
    """Tool error strings arrive wrapped as {ok: false, error: tool_error, detail: ...}."""
    return result["detail"] if isinstance(result, dict) and "detail" in result else result


def _pull(index: int, **over: Any) -> dict[str, Any]:
    body = {
        "number": index, "id": 100 + index, "title": f"PR {index}", "body": "please review",
        "state": "open", "merged": False, "mergeable": True, "draft": False,
        "html_url": f"https://forgejo.test/il/mcp/pulls/{index}",
        "user": {"login": "alice"}, "base": {"ref": "main"}, "head": {"ref": f"feature-{index}"},
        "labels": [{"id": 1, "name": "bug"}], "milestone": {"id": 3, "title": "v1"},
        "assignees": [{"login": "bob"}], "changed_files": 2,
        "created_at": "2026-11-30T08:00:00Z", "updated_at": "2026-11-30T09:00:00Z",
    }
    body.update(over)
    return body


def test_pull_list_get_create_update() -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        method, path = request.method, request.url.path
        if method == "GET" and path == "/api/v1/repos/il/mcp/pulls":
            assert request.url.params["state"] == "all" and request.url.params["limit"] == "1"
            return httpx.Response(200, json=[_pull(1)], headers={"X-Total-Count": "2"})
        if method == "GET" and path == "/api/v1/repos/il/mcp/pulls/7":
            return httpx.Response(200, json=_pull(7))
        if method == "POST" and path == "/api/v1/repos/il/mcp/pulls":
            payload = json.loads(request.content)
            assert payload["title"] == "Add thing" and payload["head"] == "feature" and payload["base"] == "main"
            assert payload["assignees"] == ["bob"] and payload["labels"] == [1, 2] and payload["milestone"] == 3
            return httpx.Response(201, json=_pull(9))
        if method == "PATCH" and path == "/api/v1/repos/il/mcp/pulls/7":
            payload = json.loads(request.content)
            assert payload == {"state": "closed", "labels": [5]}
            return httpx.Response(201, json=_pull(7, state="closed"))
        return httpx.Response(404, json={"message": f"unhandled {method} {path}"})

    with client_for(handler) as client:
        listing = call(client, "forgejo_pulls_list", owner="il", repo="mcp", state="all", limit=1)
        assert listing["pull_requests"][0]["head_ref"] == "feature-1"
        assert listing["total"] == 2 and listing["next_page"] == 2 and listing["has_more"] is True
        assert "please review" not in json.dumps(listing)  # list rows stay body-free

        pull = call(client, "forgejo_pull_get", owner="il", repo="mcp", index=7)
        assert pull["title"] == "PR 7" and pull["base_ref"] == "main" and pull["milestone"] == "v1"

        created = call(client, "forgejo_pull_create", owner="il", repo="mcp", title="Add thing",
                       head="feature", base="main", body="please review",
                       assignees=["bob"], labels=[1, 2], milestone=3)
        assert created["number"] == 9 and created["pull_request"]["title"] == "PR 9"

        updated = call(client, "forgejo_pull_update", owner="il", repo="mcp", index=7,
                       state="closed", labels=[5])
        assert updated["pull_request"]["state"] == "closed"

        empty = call(client, "forgejo_pull_update", owner="il", repo="mcp", index=7)
        assert "at least one field" in detail(empty)
    assert len(seen) == 4  # validation errors never reach the backend


def test_pull_files_diff_merge_reviews() -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        method, path = request.method, request.url.path
        if method == "GET" and path == "/api/v1/repos/il/mcp/pulls/7/files":
            assert request.url.params["page"] == "1" and request.url.params["limit"] == "1"
            file = {"filename": "src/a.py", "status": "changed", "additions": 10, "deletions": 2,
                    "changes": 12, "html_url": "https://forgejo.test/il/mcp/blob/src/a.py"}
            return httpx.Response(200, json=[file], headers={"X-Total-Count": "2"})
        if method == "GET" and path == "/api/v1/repos/il/mcp/pulls/7.diff":
            assert request.headers["authorization"] == "token alice-key"
            return httpx.Response(200, text=DIFF_TEXT)
        if method == "POST" and path == "/api/v1/repos/il/mcp/pulls/7/merge":
            payload = json.loads(request.content)
            if payload.get("Do") == "squash":
                assert payload["delete_branch_after_merge"] is True
                return httpx.Response(200)
            return httpx.Response(405, json={"message": "not mergeable"})
        if method == "GET" and path == "/api/v1/repos/il/mcp/pulls/7/reviews":
            return httpx.Response(200, json=[{"id": 4, "state": "APPROVED", "body": "lgtm",
                                              "user": {"login": "bob"}, "official": True,
                                              "stale": False, "dismissed": False,
                                              "comments_count": 0, "commit_id": "abc",
                                              "submitted_at": "2026-11-30T10:00:00Z",
                                              "html_url": "https://forgejo.test/reviews/4"}],
                                  headers={"X-Total-Count": "1"})
        if method == "POST" and path == "/api/v1/repos/il/mcp/pulls/7/reviews":
            payload = json.loads(request.content)
            assert payload["event"] == "REQUEST_CHANGES" and payload["body"] == "fix this"
            return httpx.Response(200, json={"id": 5, "state": "REQUEST_CHANGES", "body": "fix this",
                                             "user": {"login": "alice"}, "official": True,
                                             "stale": False, "dismissed": False,
                                             "comments_count": 0, "submitted_at": "2026-11-30T11:00:00Z",
                                             "html_url": "https://forgejo.test/reviews/5"})
        return httpx.Response(404, json={"message": f"unhandled {method} {path}"})

    with client_for(handler) as client:
        files = call(client, "forgejo_pull_files_list", owner="il", repo="mcp", index=7, limit=1)
        assert files["files"][0]["filename"] == "src/a.py" and files["total"] == 2
        assert files["has_more"] is True and files["next_page"] == 2

        first = call(client, "forgejo_pull_diff_get", owner="il", repo="mcp", index=7)
        assert first["total_chars"] == len(DIFF_TEXT) and first["has_more"] is True
        assert first["chunk_chars"] == first["next_offset"] and first["truncated_fetch"] is False
        middle = call(client, "forgejo_pull_diff_get", owner="il", repo="mcp", index=7,
                      offset=first["next_offset"])
        assert middle["offset"] == first["next_offset"]
        last_offset = len(DIFF_TEXT) - 3
        tail = call(client, "forgejo_pull_diff_get", owner="il", repo="mcp", index=7, offset=last_offset)
        assert tail["has_more"] is False and tail["next_offset"] is None and tail["content"] == "END"

        merged = call(client, "forgejo_pull_merge", owner="il", repo="mcp", index=7, do="squash",
                      merge_message_field="squash it", delete_branch_after_merge=True)
        assert merged["merged"] is True and merged["do"] == "squash"
        blocked = call(client, "forgejo_pull_merge", owner="il", repo="mcp", index=7, do="merge")
        assert "405" in detail(blocked) and "not mergeable" in detail(blocked)
        bad_style = call(client, "forgejo_pull_merge", owner="il", repo="mcp", index=7, do="nope")
        assert "do must be one of" in detail(bad_style)

        reviews = call(client, "forgejo_pull_reviews_list", owner="il", repo="mcp", index=7)
        assert reviews["reviews"][0]["state"] == "APPROVED" and reviews["total"] == 1
        review = call(client, "forgejo_pull_review_create", owner="il", repo="mcp", index=7,
                      event="request_changes", body="fix this")
        assert review["id"] == 5 and review["review"]["state"] == "REQUEST_CHANGES"
        bad_event = call(client, "forgejo_pull_review_create", owner="il", repo="mcp", index=7,
                         event="mine")
        assert "event must be one of" in detail(bad_event)
    methods = [(r.method, r.url.path) for r in seen]
    assert ("POST", "/api/v1/repos/il/mcp/pulls/7/merge") in methods
    assert methods.count(("POST", "/api/v1/repos/il/mcp/pulls/7/merge")) == 2  # validation errors stay local


def test_labels_crud_and_issue_labels() -> None:
    seen: list[httpx.Request] = []

    def label(label_id: int, name: str = "bug") -> dict[str, Any]:
        return {"id": label_id, "name": name, "color": "00aabb", "description": "defects",
                "exclusive": False, "is_archived": False, "url": f"https://forgejo.test/labels/{label_id}"}

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        method, path = request.method, request.url.path
        if method == "GET" and path == "/api/v1/repos/il/mcp/labels":
            return httpx.Response(200, json=[label(1)], headers={"X-Total-Count": "1"})
        if method == "POST" and path == "/api/v1/repos/il/mcp/labels":
            payload = json.loads(request.content)
            assert payload["name"] == "needs-review" and payload["color"] == "#ff8800"
            return httpx.Response(201, json=label(2, "needs-review"))
        if method == "PATCH" and path == "/api/v1/repos/il/mcp/labels/1":
            payload = json.loads(request.content)
            assert payload == {"name": "defect"}
            return httpx.Response(200, json=label(1, "defect"))
        if method == "DELETE" and path == "/api/v1/repos/il/mcp/labels/1":
            return httpx.Response(204)
        if method == "GET" and path == "/api/v1/repos/il/mcp/issues/12/labels":
            return httpx.Response(200, json=[label(1)])
        if method == "POST" and path == "/api/v1/repos/il/mcp/issues/12/labels":
            assert json.loads(request.content) == {"labels": [2, 3]}
            return httpx.Response(200, json=[label(2, "needs-review"), label(3, "docs")])
        if method == "PUT" and path == "/api/v1/repos/il/mcp/issues/12/labels":
            assert json.loads(request.content) == {"labels": [9]}
            return httpx.Response(200, json=[label(9, "only")])
        if method == "DELETE" and path == "/api/v1/repos/il/mcp/issues/12/labels/2":
            return httpx.Response(204)
        return httpx.Response(404, json={"message": f"unhandled {method} {path}"})

    with client_for(handler) as client:
        listing = call(client, "forgejo_labels_list", owner="il", repo="mcp")
        assert listing["labels"][0]["color"] == "00aabb" and listing["total"] == 1
        created = call(client, "forgejo_label_create", owner="il", repo="mcp",
                       name="needs-review", color="#ff8800", description="defects")
        assert created["id"] == 2 and created["label"]["name"] == "needs-review"
        bad_color = call(client, "forgejo_label_create", owner="il", repo="mcp",
                         name="x", color="red")
        assert "six-digit hex" in detail(bad_color)
        updated = call(client, "forgejo_label_update", owner="il", repo="mcp", label_id=1, name="defect")
        assert updated["label"]["name"] == "defect"
        deleted = call(client, "forgejo_label_delete", owner="il", repo="mcp", label_id=1)
        assert deleted["deleted"] is True

        current = call(client, "forgejo_issue_labels_list", owner="il", repo="mcp", index=12)
        assert current["labels"][0]["name"] == "bug"
        added = call(client, "forgejo_issue_label_add", owner="il", repo="mcp", index=12, labels=[2, 3])
        assert added["count"] == 2 and added["labels"][0]["id"] == 2
        replaced = call(client, "forgejo_issue_labels_replace", owner="il", repo="mcp", index=12, labels=[9])
        assert replaced["labels"][0]["name"] == "only"
        removed = call(client, "forgejo_issue_label_remove", owner="il", repo="mcp", index=12, label_id=2)
        assert removed["deleted"] is True and removed["label_id"] == 2
        too_many = call(client, "forgejo_issue_label_add", owner="il", repo="mcp", index=12,
                        labels=list(range(1, 30)))
        assert "at most 20" in detail(too_many)
    assert ("PATCH", "/api/v1/repos/il/mcp/labels/1") in [(r.method, r.url.path) for r in seen]


def test_milestones_crud() -> None:
    def milestone(milestone_id: int, state: str = "open") -> dict[str, Any]:
        return {"id": milestone_id, "title": "v1.1", "description": "next release", "state": state,
                "due_on": "2026-12-31T00:00:00Z", "open_issues": 2, "closed_issues": 1}

    def handler(request: httpx.Request) -> httpx.Response:
        method, path = request.method, request.url.path
        if method == "GET" and path == "/api/v1/repos/il/mcp/milestones":
            assert request.url.params["state"] == "closed"
            return httpx.Response(200, json=[milestone(3, "closed")], headers={"X-Total-Count": "1"})
        if method == "GET" and path == "/api/v1/repos/il/mcp/milestones/3":
            return httpx.Response(200, json=milestone(3))
        if method == "POST" and path == "/api/v1/repos/il/mcp/milestones":
            payload = json.loads(request.content)
            assert payload["title"] == "v1.1" and payload["due_on"] == "2026-12-31T00:00:00Z"
            return httpx.Response(201, json=milestone(3))
        if method == "PATCH" and path == "/api/v1/repos/il/mcp/milestones/3":
            assert json.loads(request.content) == {"state": "closed"}
            return httpx.Response(200, json=milestone(3, "closed"))
        if method == "DELETE" and path == "/api/v1/repos/il/mcp/milestones/3":
            return httpx.Response(204)
        return httpx.Response(404, json={"message": f"unhandled {method} {path}"})

    with client_for(handler) as client:
        listing = call(client, "forgejo_milestones_list", owner="il", repo="mcp", state="closed")
        assert listing["milestones"][0]["due_on"] == "2026-12-31T00:00:00Z" and listing["total"] == 1
        one = call(client, "forgejo_milestone_get", owner="il", repo="mcp", milestone_id=3)
        assert one["title"] == "v1.1"
        created = call(client, "forgejo_milestone_create", owner="il", repo="mcp", title="v1.1",
                       description="next release", due_on="2026-12-31T00:00:00Z")
        assert created["id"] == 3
        updated = call(client, "forgejo_milestone_update", owner="il", repo="mcp", milestone_id=3,
                       state="closed")
        assert updated["milestone"]["state"] == "closed"
        deleted = call(client, "forgejo_milestone_delete", owner="il", repo="mcp", milestone_id=3)
        assert deleted["deleted"] is True
        bad_state = call(client, "forgejo_milestone_create", owner="il", repo="mcp", title="x",
                         state="frozen")
        assert "state must be" in detail(bad_state)


def test_releases_crud_and_transfer_info() -> None:
    def release(release_id: int) -> dict[str, Any]:
        return {"id": release_id, "tag_name": "v0.4.0", "name": "v0.4.0", "body": "notes",
                "draft": False, "prerelease": False, "target_commitish": "main",
                "assets": [{"id": 8, "name": "mcp.zip", "size": 99,
                            "browser_download_url": "https://forgejo.test/mcp.zip"}],
                "html_url": "https://forgejo.test/il/mcp/releases/tag/v0.4.0",
                "created_at": "2026-11-30T00:00:00Z"}

    def handler(request: httpx.Request) -> httpx.Response:
        method, path = request.method, request.url.path
        if method == "POST" and path == "/api/v1/repos/il/mcp/releases":
            payload = json.loads(request.content)
            assert payload["tag_name"] == "v0.4.0" and payload["name"] == "v0.4.0" and payload["draft"] is False
            return httpx.Response(201, json=release(6))
        if method == "PATCH" and path == "/api/v1/repos/il/mcp/releases/6":
            assert json.loads(request.content) == {"prerelease": True, "body": "beta notes"}
            return httpx.Response(200, json={**release(6), "prerelease": True, "body": "beta notes"})
        if method == "DELETE" and path == "/api/v1/repos/il/mcp/releases/6":
            return httpx.Response(204)
        return httpx.Response(404, json={"message": f"unhandled {method} {path}"})

    with client_for(handler) as client:
        created = call(client, "forgejo_release_create", owner="il", repo="mcp", tag_name="v0.4.0",
                       body="notes")
        assert created["id"] == 6 and created["release"]["assets"][0]["name"] == "mcp.zip"
        updated = call(client, "forgejo_release_update", owner="il", repo="mcp", release_id=6,
                       prerelease=True, body="beta notes")
        assert updated["release"]["prerelease"] is True
        deleted = call(client, "forgejo_release_delete", owner="il", repo="mcp", release_id=6)
        assert deleted["deleted"] is True
        info = call(client, "forgejo_release_transfer_info_get")
        assert info["endpoint"] == "/mcp/ops/transfer/forgejo/release_asset"
        assert info["upload"]["available"] is True and info["download"]["available"] is False
        assert sorted(info["required_params"]) == ["name", "owner", "release_id", "repo"]


def test_annotations() -> None:
    with client_for(lambda request: httpx.Response(200, json=[])) as client:
        catalogue = tools(client)
        read_tools = ["forgejo_pulls_list", "forgejo_pull_get", "forgejo_pull_files_list",
                      "forgejo_pull_diff_get", "forgejo_pull_reviews_list", "forgejo_labels_list",
                      "forgejo_issue_labels_list", "forgejo_milestones_list", "forgejo_milestone_get",
                      "forgejo_release_transfer_info_get", "forgejo_actions_job_log_get"]
        for name in read_tools:
            assert catalogue[name]["annotations"]["readOnlyHint"] is True, name
        for name in ("forgejo_pull_create", "forgejo_pull_review_create", "forgejo_label_create",
                     "forgejo_issue_label_add", "forgejo_milestone_create", "forgejo_release_create",
                     "forgejo_actions_job_rerun"):
            annotations = catalogue[name]["annotations"]
            assert annotations["readOnlyHint"] is False and annotations["destructiveHint"] is False, name
        for name in ("forgejo_pull_update", "forgejo_pull_merge", "forgejo_issue_labels_replace",
                     "forgejo_label_delete", "forgejo_milestone_delete", "forgejo_release_delete"):
            annotations = catalogue[name]["annotations"]
            assert annotations["readOnlyHint"] is False and annotations["destructiveHint"] is True, name
        assert set(catalogue) >= {f"forgejo_{name}" for name in (
            "pulls_list", "pull_get", "pull_create", "pull_update", "pull_files_list", "pull_diff_get",
            "pull_merge", "pull_reviews_list", "pull_review_create", "labels_list", "label_create",
            "label_update", "label_delete", "issue_labels_list", "issue_label_add", "issue_labels_replace",
            "issue_label_remove", "milestones_list", "milestone_get", "milestone_create",
            "milestone_update", "milestone_delete", "release_create", "release_update", "release_delete",
            "release_transfer_info_get", "actions_job_log_get", "actions_job_rerun")}


def test_non_admin_is_refused_before_upstream() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        raise AssertionError("backend must not be called")

    with client_for(handler, role="user") as client:
        for tool, arguments in (
            ("forgejo_pull_merge", {"owner": "il", "repo": "mcp", "index": 7, "do": "merge"}),
            ("forgejo_actions_job_log_get", {"owner": "il", "repo": "mcp", "job_id": 1}),
            ("forgejo_release_transfer_info_get", {}),
        ):
            response = client.post("/mcp/ops", headers={"Authorization": "Bearer test", "Accept": "application/json, text/event-stream"},
                json={"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": tool, "arguments": arguments}})
            assert response.status_code == 403, tool
            assert "admin role required" in response.text


def test_actions_job_log_chunks_and_rerun() -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        method, path = request.method, request.url.path
        if method == "GET" and path == "/api/v1/repos/il/mcp/actions/jobs/9/logs":
            return httpx.Response(200, text=LOG_TEXT)
        if method == "POST" and path == "/api/v1/repos/il/mcp/actions/jobs/9/rerun":
            return httpx.Response(204)
        if method == "GET" and path == "/api/v1/repos/il/mcp/actions/jobs/404/logs":
            return httpx.Response(404, json={"message": "job not found"})
        return httpx.Response(404, json={"message": f"unhandled {method} {path}"})

    with client_for(handler) as client:
        log = call(client, "forgejo_actions_job_log_get", owner="il", repo="mcp", job_id=9)
        assert "line-2" in log["content"] and log["has_more"] is False
        assert log["next_offset"] is None and log["total_chars"] == len(LOG_TEXT)
        rerun = call(client, "forgejo_actions_job_rerun", owner="il", repo="mcp", job_id=9)
        assert rerun["rerun_started"] is True and rerun["job_id"] == 9
        missing = call(client, "forgejo_actions_job_log_get", owner="il", repo="mcp", job_id=404)
        assert "upstream service returned HTTP 404" in detail(missing)
    assert ("POST", "/api/v1/repos/il/mcp/actions/jobs/9/rerun") in [(r.method, r.url.path) for r in seen]


# --- release asset transfer route (personal access keys) ---


def _parse_multipart(content: bytes, content_type: str) -> dict[str, bytes]:
    boundary = content_type.split("boundary=", 1)[1].split(";", 1)[0].strip()
    parts: dict[str, bytes] = {}
    for segment in content.split(f"--{boundary}".encode())[1:-1]:
        segment = segment.lstrip(b"\r\n")
        headers_blob, _, payload = segment.partition(b"\r\n\r\n")
        payload = payload.removesuffix(b"\r\n")
        name = "body"
        filename = ""
        for line in headers_blob.split(b"\r\n"):
            lower = line.lower()
            if lower.startswith(b"content-disposition"):
                if b'name="' in line:
                    name = line.split(b'name="', 1)[1].split(b'"', 1)[0].decode()
                if b'filename="' in line:
                    filename = line.split(b'filename="', 1)[1].split(b'"', 1)[0].decode()
        parts[f"{name}:{filename}"] = payload
    return parts


class RecordedCall:
    def __init__(self, request: httpx.Request) -> None:
        self.method = request.method
        self.path = request.url.path
        self.body = request.content
        self.authorization = request.headers.get("authorization", "")
        self.query = str(request.url.query)
        self.content_type = request.headers.get("content-type", "")


def _transfer_app(handler):
    transfers.clear()
    store = MemoryAccessKeyStore()
    raw, keys = {}, {}
    for name, owner, role, scopes in [
        ("writer", "il@example.internal", "admin", ("read", "write")),
        ("reader", "il@example.internal", "admin", ("read",)),
        ("writer_user", "il@example.internal", "user", ("read", "write")),
        ("other_user", "bob@example.internal", "admin", ("read", "write")),
    ]:
        key, record = _issue_into(store, owner=owner, role=role, kind="personal",
                                  domains=("ops",), scopes=scopes)
        asyncio.run(store.create(record))
        raw[name] = key
        keys[name] = {"Authorization": "Bearer " + key}
    cfg = AppConfig(server=ServerConfig(auth_token="test", require_user_header=False,
        default_user="il@example.internal", default_role="admin"),
        users={"il@example.internal": {"forgejo": {"token": "forgejo-transfer-secret"}}},
        services={"forgejo": {"base_url": "https://forgejo.test"}})
    application = build_app(cfg, access_key_store=store, transport=httpx.MockTransport(handler))
    try:
        yield TestClient(application), keys
    finally:
        transfers.clear()


def test_release_asset_upload_through_generic_route() -> None:
    seen: list[RecordedCall] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(RecordedCall(request))
        if request.method == "POST" and request.url.path == "/api/v1/repos/il/mcp/releases/5/assets":
            return httpx.Response(201, json={"id": 8, "name": str(request.url.params["name"]),
                                             "size": len(request.content), "uuid": "u-1",
                                             "browser_download_url": "https://forgejo.test/asset"})
        return httpx.Response(404, json={"message": "unhandled"})

    for client, keys in _transfer_app(handler):
        response = client.put(
            "/mcp/ops/transfer/forgejo/release_asset",
            params={"owner": "il", "repo": "mcp", "release_id": "5", "name": "mcp.zip"},
            headers={**keys["writer"], "Content-Type": "application/zip", "X-File-Name": "raw.bin"},
            content=ASSET_BYTES,
        )
        assert response.status_code == 200, response.text
        body = response.json()
        assert body["ok"] is True and body["id"] == 8 and body["name"] == "mcp.zip"
        assert len(response.content) < 400  # bytes never echo back

        call = seen[-1]
        assert (call.method, call.path) == ("POST", "/api/v1/repos/il/mcp/releases/5/assets")
        assert "name=mcp.zip" in call.query and call.authorization == "token forgejo-transfer-secret"
        parts = _parse_multipart(call.body, call.content_type)
        assert parts["attachment:raw.bin"] == ASSET_BYTES

        # explicit name param wins, filename fallback works
        fallback = client.put("/mcp/ops/transfer/forgejo/release_asset",
                              params={"owner": "il", "repo": "mcp", "release_id": "5",
                                      "filename": "pkg.tar.gz"},
                              headers={**keys["writer"], "Content-Type": "application/gzip"},
                              content=b"gz")
        assert fallback.status_code == 200 and fallback.json()["name"] == "pkg.tar.gz"

        # read scope cannot upload; non-admin role refused by the service rule; foreign user too
        assert client.put("/mcp/ops/transfer/forgejo/release_asset",
                          params={"owner": "il", "repo": "mcp", "release_id": "5"},
                          headers={**keys["reader"], "Content-Type": "application/zip"},
                          content=b"x").status_code == 403
        assert client.put("/mcp/ops/transfer/forgejo/release_asset",
                          params={"owner": "il", "repo": "mcp", "release_id": "5"},
                          headers={**keys["writer_user"], "Content-Type": "application/zip"},
                          content=b"x").status_code == 403
        before = len(seen)
        assert client.put("/mcp/ops/transfer/forgejo/release_asset",
                          params={"owner": "il", "repo": "mcp", "release_id": "5"},
                          headers={**keys["other_user"], "Content-Type": "application/zip"},
                          content=b"x").status_code == 403
        # missing required params map to invalid_params without an upstream call
        assert client.put("/mcp/ops/transfer/forgejo/release_asset",
                          params={"owner": "il", "repo": "mcp"},
                          headers={**keys["writer"], "Content-Type": "application/zip"},
                          content=b"x").status_code == 400
        assert client.put("/mcp/ops/transfer/forgejo/release_asset",
                          params={"owner": "il", "repo": "mcp", "release_id": "5"},
                          headers={**keys["writer"], "Content-Type": "application/zip"},
                          content=b"x").status_code == 400
        assert len(seen) == before  # denied and invalid uploads never reach the backend


def test_release_asset_upload_maps_upstream_errors() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "POST" and request.url.path.endswith("/assets"):
            return httpx.Response(413, json={"message": "attachment too large"})
        return httpx.Response(404, json={"message": "unhandled"})

    for client, keys in _transfer_app(handler):
        response = client.put(
            "/mcp/ops/transfer/forgejo/release_asset",
            params={"owner": "il", "repo": "mcp", "release_id": "5", "filename": "a.zip"},
            headers={**keys["writer"], "Content-Type": "application/zip"},
            content=b"too big",
        )
        assert response.status_code == 502 and response.json()["error"] == "transfer_failed"
