"""Mock-only Sure REST/MCP pagination, authentication, and error contracts."""
import asyncio
import json

import httpx
import pytest
from starlette.testclient import TestClient

from ilnmors_mcp.catalog import test_service_connection as check_connection
from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app


def _cfg(mode):
    return AppConfig(server=ServerConfig(auth_token="test", require_user_header=True, default_max_chars=10000),
        users={f"{user}@example.internal": {"sure": {"token": f"{user}-key"}} for user in ("alice", "bob")},
        services={"sure": {"base_url": "http://sure.test", "mode": mode}})


def _call(client, name, args, user="alice", error=False):
    response = client.post("/mcp/home/", headers={"Authorization": "Bearer test", "X-OpenWebUI-User-Email": f"{user}@example.internal",
        "X-OpenWebUI-User-Role": "admin", "Accept": "application/json, text/event-stream"},
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": name, "arguments": args}})
    assert response.status_code == 200
    result = response.json()["result"]
    assert bool(result.get("isError")) == error, result
    return json.loads(result["content"][0]["text"])


@pytest.mark.parametrize("name,key,filters,expected", [
    ("sure_accounts_summary_get", "accounts", {}, {}),
    ("sure_transactions_query", "transactions", {"account_id": "acc", "category": "cat", "nature": "expense", "search": "shop"},
        {"account_id": "acc", "category_id": "cat", "type": "expense", "search": "shop"}),
    ("sure_account_balances_list", "balances", {"account_id": "acc", "currency": "usd", "start_date": "2026-11-01"},
        {"account_id": "acc", "currency": "USD", "start_date": "2026-11-01"}),
    ("sure_budgets_list", "budgets", {"start_date": "2026-11-01", "end_date": "2026-11-30"},
        {"start_date": "2026-11-01", "end_date": "2026-11-30"})])
def test_rest_two_pages_and_separate_user_keys(name, key, filters, expected):
    seen = []
    def handler(req):
        assert req.url.path == f"/api/v1/{key}"
        assert "authorization" not in req.headers
        token = req.headers["x-api-key"]
        seen.append(token)
        assert req.url.params["per_page"] == "1"
        for field, value in expected.items():
            assert req.url.params[field] == value
        if key == "transactions":
            assert "category" not in req.url.params
        page = int(req.url.params["page"])
        return httpx.Response(200, json={key: [{"id": f"{token}-{page}"}], "pagination":
            {"page": page, "per_page": 1, "total_count": 2, "total_pages": 2}})
    with TestClient(build_app(_cfg("rest"), transport=httpx.MockTransport(handler))) as client:
        for user in ("alice", "bob"):
            first = _call(client, name, {**filters, "limit": 1}, user)
            second = _call(client, name, {**filters, "limit": 1, "page": first["next_page"]}, user)
            assert first[key][0]["id"] == f"{user}-key-1"
            assert second[key][0]["id"] == f"{user}-key-2" and second["next_page"] is None
            assert (first.get("pagination") or first)["total_count"] == 2
    assert seen == ["alice-key", "alice-key", "bob-key", "bob-key"]


@pytest.mark.parametrize("name,upstream,key", [("sure_accounts_summary_get", "get_accounts", "accounts"),
    ("sure_transactions_query", "get_transactions", "transactions")])
def test_mcp_native_tool_names_and_page_size(name, upstream, key):
    def handler(req):
        assert req.url.path == "/mcp" and req.headers["authorization"] == "Bearer bob-key"
        payload = json.loads(req.content)
        assert payload["params"]["name"] == upstream
        args = payload["params"]["arguments"]
        assert args["page_size"] == 1 and "per_page" not in args
        return httpx.Response(200, json={"jsonrpc": "2.0", "id": 1, "result": {key: [{"id": args["page"]}]}})
    with TestClient(build_app(_cfg("mcp"), transport=httpx.MockTransport(handler))) as client:
        first = _call(client, name, {"page": 1, "limit": 1}, "bob")
        second = _call(client, name, {"page": 2, "limit": 1}, "bob")
    assert first[key][0]["id"] == 1 and second[key][0]["id"] == 2


@pytest.mark.parametrize("payload", [
    {"jsonrpc": "2.0", "error": {"code": -32601, "message": "Unknown tool private-response"}},
    {"jsonrpc": "2.0", "result": {"isError": True, "content": [{"type": "text", "text": "private-response"}]}},
    {"jsonrpc": "2.0"},
])
def test_mcp_errors_are_not_success_or_connection_health(payload):
    transport = httpx.MockTransport(lambda req: httpx.Response(200, json=payload))
    with TestClient(build_app(_cfg("mcp"), transport=transport)) as client:
        result = _call(client, "sure_accounts_summary_get", {}, error=True)
    assert result["ok"] is False and "private-response" not in json.dumps(result)
    health = asyncio.run(check_connection(_cfg("mcp"), "sure", {"token": "alice-key"}, transport=transport))
    assert health == {"ok": False, "status": "error", "http_status": 200}


@pytest.mark.parametrize("mode", ["rest", "mcp"])
def test_connection_check_uses_matching_auth_and_native_contract(mode):
    def handler(req):
        if mode == "rest":
            assert req.headers["x-api-key"] == "alice-key" and "authorization" not in req.headers
            assert dict(req.url.params) == {"page": "1", "per_page": "1"}
            return httpx.Response(200, json={"accounts": []})
        assert req.headers["authorization"] == "Bearer alice-key"
        assert json.loads(req.content)["params"] == {"name": "get_accounts", "arguments": {"page": 1, "page_size": 1}}
        return httpx.Response(200, json={"jsonrpc": "2.0", "result": {"accounts": []}})
    assert asyncio.run(check_connection(_cfg(mode), "sure", {"token": "alice-key"}, transport=httpx.MockTransport(handler)))["ok"]
