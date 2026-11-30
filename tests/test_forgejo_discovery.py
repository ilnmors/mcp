"""Forgejo discovery uses bounded official read routes and real continuations."""
import json

import httpx
import pytest
from starlette.testclient import TestClient

from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app


def client_for(handler, role="admin"):
    cfg = AppConfig(server=ServerConfig(auth_token="test", require_user_header=False,
        default_user="alice@test", default_role=role), services={"forgejo": {"base_url": "https://forgejo.test"}},
        users={"alice@test": {"forgejo": {"token": "alice-key"}}})
    return TestClient(build_app(cfg, transport=httpx.MockTransport(handler)))


def call(client, name, **arguments):
    response = client.post("/mcp/ops", headers={"Authorization": "Bearer test", "Accept": "application/json, text/event-stream"},
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": name, "arguments": arguments}})
    assert response.status_code == 200
    return json.loads(response.json()["result"]["content"][0]["text"])


@pytest.mark.parametrize("kind", ["branches", "tags", "releases"])
def test_discovery_lists_follow_backend_paging(kind):
    seen = []
    def handler(request):
        seen.append(request)
        assert request.headers["authorization"] == "token alice-key"
        assert request.url.path == "/api/v1/repos/il/mcp/" + kind
        page = int(request.url.params["page"])
        return httpx.Response(200, json=[{"id": page, "name": f"{kind}{page}"}], headers={"X-Total-Count": "2"})
    with client_for(handler) as client:
        first = call(client, f"forgejo_{kind}_list", owner="il", repo="mcp", limit=1)
        second = call(client, f"forgejo_{kind}_list", owner="il", repo="mcp", limit=1, page=first["next_page"])
        assert first[kind][0]["id"] == 1 and second[kind][0]["id"] == 2
        assert first["total"] == 2 and second["has_more"] is False
    assert len(seen) == 2


def test_tree_and_workflow_run_and_job_status_contracts():
    def handler(request):
        path = request.url.path
        assert request.method == "GET"
        if "/git/trees/" in path:
            assert request.url.params["per_page"] == "1" and request.url.params["recursive"] == "true"
            return httpx.Response(200, json={"tree": [{"path": "a.py", "type": "blob", "sha": "full-blob-sha"}], "total_count": 2, "truncated": True})
        if path.endswith("/jobs"):
            return httpx.Response(200, json=[{"id": 9, "status": "completed", "conclusion": "success"}])
        if path.endswith("/runs/4"):
            return httpx.Response(200, json={"id": 4, "status": "completed", "conclusion": "success"})
        assert path.endswith("/actions/runs")
        return httpx.Response(200, json={"workflow_runs": [{"id": 4, "status": "completed"}], "total_count": 1})
    with client_for(handler) as client:
        tree = call(client, "forgejo_tree_entries_list", owner="il", repo="mcp", sha="tree-sha", limit=1, recursive=True)
        assert tree["truncated"] is True and tree["next_page"] == 2
        assert tree["tree"][0]["sha"] == "full-blob-sha"
        runs = call(client, "forgejo_actions_runs_list", owner="il", repo="mcp")
        assert runs["workflow_runs"][0]["id"] == 4
        run = call(client, "forgejo_actions_run_get", owner="il", repo="mcp", run_id=4)
        assert run["conclusion"] == "success"
        jobs = call(client, "forgejo_actions_run_jobs_list", owner="il", repo="mcp", run_id=4)
        assert jobs["jobs"][0]["status"] == "completed"


def test_unexpected_list_is_error_and_non_admin_never_reaches_backend():
    seen = []
    def handler(request):
        seen.append(request)
        return httpx.Response(200, json={"wrong": "not a list"})
    with client_for(handler) as client:
        result = call(client, "forgejo_tags_list", owner="il", repo="mcp")
        assert result["ok"] is False and "unexpected" in result["detail"]
    with client_for(handler, role="user") as client:
        response = client.post("/mcp/ops", headers={"Authorization": "Bearer test"},
            json={"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
        assert response.status_code == 403
    assert len(seen) == 1
