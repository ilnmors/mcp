"""Extended Kaneo capabilities: task comments CRUD, labels CRUD and task label assign/remove.

Endpoints verified against the deployed version's source at tag v2.50.0
(https://github.com/usekaneo/kaneo, apps/api/src/comment and apps/api/src/label).
"""
from __future__ import annotations

import asyncio
import json
from dataclasses import dataclass, field
from typing import Any

import httpx
import pytest
from starlette.testclient import TestClient

from ilnmors_mcp import transfers
from ilnmors_mcp.access_keys import MemoryAccessKeyStore, import_existing_key
from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app
from test_access_keys import _issue_into

AUTH_TOKEN = "kaneo-extended-token"

IL_HEADERS = {
    "Authorization": f"Bearer {AUTH_TOKEN}",
    "X-OpenWebUI-User-Email": "il@example.internal",
    "X-OpenWebUI-User-Role": "admin",
}
ALICE_HEADERS = {
    "Authorization": f"Bearer {AUTH_TOKEN}",
    "X-OpenWebUI-User-Email": "alice@example.internal",
    "X-OpenWebUI-User-Role": "user",
}
GUEST_HEADERS = {
    "Authorization": f"Bearer {AUTH_TOKEN}",
    "X-OpenWebUI-User-Email": "guest@example.internal",
    "X-OpenWebUI-User-Role": "user",
}

NEW_TOOLS = [
    "kaneo_comments_list",
    "kaneo_comment_create",
    "kaneo_comment_update",
    "kaneo_comment_delete",
    "kaneo_labels_list",
    "kaneo_label_create",
    "kaneo_label_update",
    "kaneo_label_delete",
    "kaneo_task_label_assign",
    "kaneo_task_label_remove",
]
READ_ONLY = {"kaneo_comments_list", "kaneo_labels_list"}
CREATES = {"kaneo_comment_create", "kaneo_label_create"}


def _stamp(day: int) -> str:
    return f"2026-01-{day:02d}T10:00:00.000Z"


def _comment(index: int, **extra: Any) -> dict[str, Any]:
    row = {
        "id": f"c{index}",
        "taskId": "t1",
        "userId": "u1",
        "content": f"comment body {index}",
        "createdAt": _stamp(index + 1),
        "updatedAt": _stamp(index + 1),
        "user": {"name": f"Author {index}", "image": None},
    }
    row.update(extra)
    return row


def _activity(comment_id: str, content: str) -> dict[str, Any]:
    """Create/update/delete return the stored activity row (no author object)."""
    return {
        "id": comment_id,
        "taskId": "t1",
        "type": "comment",
        "content": content,
        "createdAt": _stamp(9),
        "updatedAt": _stamp(9),
        "userId": "u1",
        "eventData": None,
        "externalUserName": None,
        "externalSource": None,
    }


def _label(label_id: str, name: str, color: str, task_id: str | None = None,
           workspace_id: str | None = "ws-alice") -> dict[str, Any]:
    return {
        "id": label_id,
        "name": name,
        "color": color,
        "taskId": task_id,
        "workspaceId": workspace_id,
        "createdAt": _stamp(1),
        "updatedAt": _stamp(1),
        "deletionStartedAt": None,
    }


LABELS = [
    _label("l1", "Bug", "#ff0000"),
    _label("l2", "Feature", "#00ff00", task_id="t1"),
    _label("l3", "Ops", "#0000ff"),
]

COMMENTS = [_comment(i) for i in (1, 2, 3)]


@dataclass
class MockUpstream:
    calls: list[tuple[str, str, Any, str]] = field(default_factory=list)

    def handler(self, request: httpx.Request) -> httpx.Response:
        method, path = request.method, request.url.path
        try:
            body = json.loads(request.content) if request.content else None
        except ValueError:
            body = None
        api_key = request.headers.get("x-api-key", "")
        self.calls.append((method, path, body, api_key))

        if path == "/api/comment/t1" and method == "GET":
            return httpx.Response(200, json=COMMENTS)
        if path == "/api/comment/t1" and method == "POST":
            assert isinstance(body, dict) and body["content"].strip()
            return httpx.Response(200, json=_activity("c-new", body["content"]))
        if path == "/api/comment/c2" and method == "PUT":
            assert isinstance(body, dict)
            return httpx.Response(200, json=_activity("c2", body["content"]))
        if path == "/api/comment/c2" and method == "DELETE":
            return httpx.Response(200, json=_activity("c2", "comment body 2"))
        if path.startswith("/api/comment/") and method in ("GET", "PUT", "DELETE"):
            return httpx.Response(404, json={"message": "Task not found"})

        if path == "/api/workspace" and method == "GET":
            return httpx.Response(200, json=[{"id": "ws-il", "name": "IL"}])
        if path == "/api/label/workspace/ws-alice" and method == "GET":
            return httpx.Response(200, json=LABELS)
        if path == "/api/label/workspace/ws-il" and method == "GET":
            return httpx.Response(200, json=[])
        if path == "/api/label/workspace/ws-missing" and method == "GET":
            return httpx.Response(404, json={"message": "Workspace not found"})
        if path == "/api/label/" and method == "POST":
            assert isinstance(body, dict)
            created = _label("l-new", body["name"], body["color"],
                             task_id=body.get("taskId"), workspace_id=body["workspaceId"])
            return httpx.Response(200, json=created)
        if path == "/api/label/l1" and method == "GET":
            return httpx.Response(200, json=LABELS[0])
        if path == "/api/label/l1" and method == "PUT":
            assert isinstance(body, dict)
            return httpx.Response(200, json={**LABELS[0], "name": body["name"], "color": body["color"]})
        if path == "/api/label/l1" and method == "DELETE":
            return httpx.Response(200, json=LABELS[0])
        if path == "/api/label/l2" and method == "DELETE":
            return httpx.Response(202, json={**LABELS[1], "pendingDeletion": True})
        if path.startswith("/api/label/") and not path.endswith("/task") and method in ("GET", "PUT", "DELETE"):
            return httpx.Response(404, json={"message": "Label not found"})
        if path == "/api/label/l1/task" and method == "PUT":
            assert isinstance(body, dict)
            return httpx.Response(200, json={**LABELS[0], "taskId": body["taskId"]})
        if path == "/api/label/l1/task" and method == "DELETE":
            return httpx.Response(200, json={**LABELS[0], "taskId": None})
        if path == "/api/label/l2/task" and method == "PUT":
            return httpx.Response(409, json={"message": "This label is being deleted"})
        if path == "/api/label/l3/task" and method == "DELETE":
            return httpx.Response(400, json={"message": "Label is not assigned to a task"})
        return httpx.Response(404, json={"message": f"unhandled {method} {path}"})


def _make_cfg() -> AppConfig:
    return AppConfig(
        server=ServerConfig(auth_token=AUTH_TOKEN, require_user_header=True, default_role="user"),
        users={
            "alice@example.internal": {"kaneo": {"api_key": "alice-key", "workspace_id": "ws-alice"}},
            "il@example.internal": {"kaneo": {"api_key": "il-key"}},
        },
        services={"kaneo": {"base_url": "http://kaneo.local"}},
    )


@dataclass
class Fixture:
    client: TestClient
    upstream: MockUpstream
    keys: dict[str, dict[str, str]]


@pytest.fixture
def fx() -> Any:
    upstream = MockUpstream()
    store = MemoryAccessKeyStore()
    _bridge = import_existing_key(AUTH_TOKEN, name="bridge", owner="admin@example.internal")
    store._rows[_bridge.key_id] = _bridge  # the shared test token is a stored bridge key
    keys: dict[str, dict[str, str]] = {}
    for name, owner, domains, scopes in [
        ("writer", "alice@example.internal", ("pim",), ("read", "write")),
        ("reader", "alice@example.internal", ("pim",), ("read",)),
        ("other_user", "bob@example.internal", ("pim",), ("read", "write")),
    ]:
        key, record = _issue_into(
            store, owner=owner, role="user", kind="personal", domains=domains, scopes=scopes
        )
        asyncio.run(store.create(record))
        keys[name] = {"Authorization": "Bearer " + key}
    app = build_app(
        _make_cfg(), access_key_store=store, transport=httpx.MockTransport(upstream.handler)
    )
    with TestClient(app) as client:
        yield Fixture(client=client, upstream=upstream, keys=keys)
    transfers.clear()


def _call(client: TestClient, name: str, arguments: dict[str, Any],
          headers: dict[str, str] = ALICE_HEADERS) -> dict[str, Any]:
    resp = client.post(
        "/mcp/pim",
        headers={**headers, "Accept": "application/json, text/event-stream",
                 "Content-Type": "application/json"},
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call",
              "params": {"name": name, "arguments": arguments}},
    )
    assert resp.status_code == 200, resp.text
    result = resp.json()["result"]
    body = json.loads(result["content"][0]["text"])
    assert result["isError"] is (body["ok"] is False)
    return body


def _tools(client: TestClient, headers: dict[str, str] = ALICE_HEADERS) -> dict[str, dict[str, Any]]:
    resp = client.post(
        "/mcp/pim",
        headers={**headers, "Accept": "application/json, text/event-stream",
                 "Content-Type": "application/json"},
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/list"},
    )
    assert resp.status_code == 200, resp.text
    return {tool["name"]: tool for tool in resp.json()["result"]["tools"]}


def test_new_tools_are_registered_with_correct_annotations(fx: Fixture) -> None:
    tools = _tools(fx.client)
    for name in NEW_TOOLS:
        assert name in tools, name
        annotations = tools[name]["annotations"]
        if name in READ_ONLY:
            assert annotations["readOnlyHint"] is True, name
        else:
            assert annotations["readOnlyHint"] is False, name
            assert annotations["destructiveHint"] is (name not in CREATES), name
            assert annotations["idempotentHint"] is (name not in CREATES), name


def test_comments_list_paging_and_crud(fx: Fixture) -> None:
    first = _call(fx.client, "kaneo_comments_list", {"task_id": "t1", "limit": 2})
    assert first["count"] == 2 and first["total"] == 3 and first["has_more"] is True
    assert first["next_offset"] == 2
    assert first["comments"][0]["id"] == "c1"
    assert first["comments"][0]["author"] == {"name": "Author 1", "image": None}
    second = _call(fx.client, "kaneo_comments_list", {"task_id": "t1", "limit": 2, "offset": 2})
    assert [c["id"] for c in second["comments"]] == ["c3"]
    assert second["has_more"] is False and second["next_offset"] is None

    created = _call(fx.client, "kaneo_comment_create", {"task_id": "t1", "content": "hello"})
    assert created["created"] is True and created["comment"]["id"] == "c-new"
    assert created["comment"]["taskId"] == "t1" and created["comment"]["content"] == "hello"
    assert fx.upstream.calls[-1][:3] == ("POST", "/api/comment/t1", {"content": "hello"})

    updated = _call(fx.client, "kaneo_comment_update", {"comment_id": "c2", "content": "edited"})
    assert updated["updated"] is True and updated["comment"]["content"] == "edited"
    assert fx.upstream.calls[-1][:3] == ("PUT", "/api/comment/c2", {"content": "edited"})

    deleted = _call(fx.client, "kaneo_comment_delete", {"comment_id": "c2"})
    assert deleted["deleted"] is True and deleted["comment"]["id"] == "c2"
    assert fx.upstream.calls[-1][:2] == ("DELETE", "/api/comment/c2")

    missing = _call(fx.client, "kaneo_comment_update", {"comment_id": "c9", "content": "x"})
    assert missing["ok"] is False and missing["error"] == "not_found" and missing["status"] == 404

    empty = _call(fx.client, "kaneo_comment_create", {"task_id": "t1", "content": "   "})
    assert empty["ok"] is False and "content is required" in empty["detail"]
    too_long = _call(fx.client, "kaneo_comment_create", {"task_id": "t1", "content": "x" * 10001})
    assert too_long["ok"] is False and "exceeds 10000" in too_long["detail"]


def test_labels_list_paging_create_and_workspace_resolution(fx: Fixture) -> None:
    page = _call(fx.client, "kaneo_labels_list", {"limit": 2})
    assert page["workspace_id"] == "ws-alice"
    assert page["count"] == 2 and page["total"] == 3 and page["has_more"] is True
    assert page["next_offset"] == 2
    assert page["labels"][1] == {"id": "l2", "name": "Feature", "color": "#00ff00",
                                 "taskId": "t1", "workspaceId": "ws-alice",
                                 "pendingDeletion": None}
    rest = _call(fx.client, "kaneo_labels_list", {"limit": 2, "offset": 2})
    assert [row["id"] for row in rest["labels"]] == ["l3"] and rest["has_more"] is False

    # alice's default workspace from the user config; no discovery call needed.
    assert all(path != "/api/workspace" for _, path, _, _ in fx.upstream.calls)
    created = _call(fx.client, "kaneo_label_create", {"name": "Chore", "color": "#808080"})
    assert created["created"] is True and created["label"]["workspaceId"] == "ws-alice"
    assert fx.upstream.calls[-1][:3] == (
        "POST", "/api/label/", {"name": "Chore", "color": "#808080", "workspaceId": "ws-alice"},
    )

    with_task = _call(
        fx.client,
        "kaneo_label_create",
        {"name": "Inline", "color": "#123456", "workspace_id": "ws-alice", "task_id": "t1"},
    )
    assert with_task["label"]["taskId"] == "t1"
    assert fx.upstream.calls[-1][2]["taskId"] == "t1"


def test_label_update_merges_delete_pending_and_errors(fx: Fixture) -> None:
    updated = _call(fx.client, "kaneo_label_update", {"label_id": "l1", "color": "#00ffaa"})
    assert updated["updated"] is True and updated["label"]["color"] == "#00ffaa"
    assert updated["label"]["name"] == "Bug"
    # Color-only update merges over a fresh GET before the full-body PUT.
    merge_calls = [c for c in fx.upstream.calls[-2:]]
    assert [(m, p) for m, p, _, _ in merge_calls] == [("GET", "/api/label/l1"), ("PUT", "/api/label/l1")]
    assert merge_calls[1][2] == {"name": "Bug", "color": "#00ffaa"}

    nothing = _call(fx.client, "kaneo_label_update", {"label_id": "l1"})
    assert nothing["ok"] is False and "Provide at least one field" in nothing["detail"]

    deleted = _call(fx.client, "kaneo_label_delete", {"label_id": "l1"})
    assert deleted["deleted"] is True and deleted["pending_deletion"] is False
    assert fx.upstream.calls[-1][:2] == ("DELETE", "/api/label/l1")

    pending = _call(fx.client, "kaneo_label_delete", {"label_id": "l2"})
    assert pending["deleted"] is False and pending["pending_deletion"] is True
    assert pending["label"]["pendingDeletion"] is True

    missing = _call(fx.client, "kaneo_label_delete", {"label_id": "l9"})
    assert missing["ok"] is False and missing["error"] == "not_found" and missing["status"] == 404


def test_task_label_assign_remove_and_conflicts(fx: Fixture) -> None:
    assigned = _call(fx.client, "kaneo_task_label_assign", {"label_id": "l1", "task_id": "t1"})
    assert assigned["assigned"] is True and assigned["task_id"] == "t1"
    assert assigned["label"]["taskId"] == "t1"
    assert fx.upstream.calls[-1][:3] == ("PUT", "/api/label/l1/task", {"taskId": "t1"})

    removed = _call(fx.client, "kaneo_task_label_remove", {"label_id": "l1"})
    assert removed["removed"] is True and removed["label"]["taskId"] is None
    assert fx.upstream.calls[-1][:2] == ("DELETE", "/api/label/l1/task")

    conflict = _call(fx.client, "kaneo_task_label_assign", {"label_id": "l2", "task_id": "t1"})
    assert conflict["ok"] is False and conflict["error"] == "conflict"
    assert "conflicted with the current server state" in conflict["detail"]

    unattached = _call(fx.client, "kaneo_task_label_remove", {"label_id": "l3"})
    assert unattached["ok"] is False and unattached["status"] == 400
    assert unattached["error"] == "upstream_error"


def test_permission_checks_and_wrong_user(fx: Fixture) -> None:
    # A read-scope key cannot invoke write tools.
    reader_headers = {"Authorization": fx.keys["reader"]["Authorization"]}
    denied_text = fx.client.post(
        "/mcp/pim",
        headers={**reader_headers, "Accept": "application/json, text/event-stream",
                 "Content-Type": "application/json"},
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call",
              "params": {"name": "kaneo_comment_create", "arguments": {"task_id": "t1", "content": "x"}}},
    )
    assert denied_text.status_code == 200
    assert "scopes do not permit" in denied_text.json()["result"]["content"][0]["text"]

    # A user without Kaneo credentials gets a configuration error, not data.
    guest = _call(fx.client, "kaneo_labels_list", {}, GUEST_HEADERS)
    assert guest["ok"] is False and guest["error"] == "missing_credentials"
    assert "not configured for user guest@example.internal" in guest["detail"]

    # Per-user isolation: each user's tools use their own key upstream.
    alice = _call(fx.client, "kaneo_comments_list", {"task_id": "t1"})
    assert alice["ok"] is True and fx.upstream.calls[-1][3] == "alice-key"
    il = _call(fx.client, "kaneo_comments_list", {"task_id": "t1"}, IL_HEADERS)
    assert il["ok"] is True and fx.upstream.calls[-1][3] == "il-key"

    # il has no default workspace: labels_list discovers one via GET /api/workspace.
    il_labels = _call(fx.client, "kaneo_labels_list", {}, IL_HEADERS)
    assert il_labels["workspace_id"] == "ws-il" and il_labels["total"] == 0
    assert ("GET", "/api/workspace", None, "il-key") in fx.upstream.calls
