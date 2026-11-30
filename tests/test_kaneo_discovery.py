"""Exercise real Kaneo server paging and discovery before status filtering."""
import json

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app


def client_for(handler):
    cfg = AppConfig(server=ServerConfig(auth_token="kaneo-test", require_user_header=False,
        default_user="alice@test", default_role="admin"), services={"kaneo": {"base_url": "https://kaneo.test"}},
        users={"alice@test": {"kaneo": {"api_key": "alice-key"}}})
    return TestClient(build_app(cfg, transport=httpx.MockTransport(handler)))


def call(client, name, **arguments):
    response = client.post("/mcp/pim", headers={"Authorization": "Bearer kaneo-test", "Accept": "application/json, text/event-stream"},
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": name, "arguments": arguments}})
    assert response.status_code == 200
    result = response.json()["result"]
    body = json.loads(result["content"][0]["text"])
    assert result["isError"] is (body["ok"] is False)
    return body


def test_server_pages_offsets_and_cursor_never_drop_or_duplicate_tasks():
    def handler(request):
        assert request.headers["x-api-key"] == "alice-key"
        assert request.url.path == "/api/task/tasks/p1"
        page, size = int(request.url.params["page"]), int(request.url.params["limit"])
        tasks = [{"id": str(i), "title": f"Task{i}", "status": "todo"} for i in range(5)]
        return httpx.Response(200, json={"data": {"columns": [{"id": "todo", "name": "Todo",
            "tasks": tasks[(page-1)*size:page*size]}]}, "pagination": {"total": 5, "page": page, "pageSize": size}})
    with client_for(handler) as client:
        first = call(client, "kaneo_tasks_list", project_id="p1", limit=2)
        second = call(client, "kaneo_tasks_list", project_id="p1", limit=2, cursor=first["next_cursor"])
        last = call(client, "kaneo_tasks_list", project_id="p1", limit=2, cursor=second["next_cursor"])
        assert [r["id"] for p in (first, second, last) for r in p["tasks"]] == [str(i) for i in range(5)]
        assert last["has_more"] is False and last["next_cursor"] is None
        unaligned = call(client, "kaneo_tasks_list", project_id="p1", limit=2, offset=1)
        assert [r["id"] for r in unaligned["tasks"]] == ["1", "2"]


def test_valid_empty_status_and_invalid_status_are_distinct():
    seen = []
    columns = [{"id": "todo", "slug": "todo", "name": "To do"}, {"id": "done", "slug": "done", "name": "Done"}]
    def handler(request):
        seen.append(request)
        if request.url.path == "/api/column/p1":
            return httpx.Response(200, json=columns)
        assert request.url.params["status"] == "done"
        return httpx.Response(200, json={"data": {"columns": []}, "pagination": {"total": 0}})
    with client_for(handler) as client:
        discovery = call(client, "kaneo_board_columns_list", project_id="p1")
        assert [c["slug"] for c in discovery["columns"]] == ["todo", "done"]
        assert {v["slug"] for v in discovery["virtual_statuses"]} == {"planned", "archived"}
        empty = call(client, "kaneo_tasks_list", project_id="p1", status="Done")
        assert empty["ok"] is True and empty["count"] == 0 and empty["status_valid"] is True
        assert empty["total"] == 0 and empty["has_more"] is False
        before = len(seen)
        invalid = call(client, "kaneo_tasks_list", project_id="p1", status="bogus")
        assert invalid["ok"] is False and "valid statuses" in invalid["detail"]
        assert len(seen) == before + 1 and seen[-1].url.path == "/api/column/p1"


def test_project_and_workspace_local_pages_and_bad_cursor():
    def handler(request):
        if request.url.path == "/api/workspace":
            return httpx.Response(200, json=[{"id": "w1"}, {"id": "w2"}])
        return httpx.Response(200, json=[{"id": "p1"}, {"id": "p2"}])
    with client_for(handler) as client:
        workspaces = call(client, "kaneo_workspaces_list", limit=1, offset=1)
        assert workspaces["workspaces"][0]["id"] == "w2" and workspaces["has_more"] is False
        projects = call(client, "kaneo_projects_list", workspace_id="w1", limit=1)
        assert projects["total"] == 2 and projects["next_offset"] == 1
        bad = call(client, "kaneo_tasks_list", project_id="p1", cursor="not-a-valid-cursor")
        assert bad["ok"] is False and "cursor" in bad["detail"]
