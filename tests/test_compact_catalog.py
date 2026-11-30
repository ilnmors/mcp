"""Compact discovery preserves complete native schemas and dispatch permissions."""
import asyncio
import json
from dataclasses import replace

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.access_keys import MemoryAccessKeyStore
from ilnmors_mcp.server import build_app
from test_access_keys import _issue_into
from test_remaining_adapters import _make_full_cfg

DOMAINS = ("pim", "knowledge", "home", "ops")
COMPACT = {"mcp_health_check", "tools_search", "service_read", "service_write"}


def _cfg():
    cfg = _make_full_cfg()
    cfg = replace(cfg, server=replace(cfg.server, default_max_chars=12000))
    cfg.users["il@example.internal"].update({"oxicloud": {"username": "il", "app_password": "test-only"}, "kaneo": {"api_key": "test-only"}})
    cfg.services.update({"oxicloud": {"base_url": "http://oxicloud.local"}, "kaneo": {"base_url": "http://kaneo.local"}})
    return cfg


def _rpc(client, domain, method, params=None, key="stage32-token", status=200):
    response = client.post(f"/mcp/{domain}/", headers={"Authorization": f"Bearer {key}", "Accept": "application/json, text/event-stream"},
        json={"jsonrpc": "2.0", "id": 1, "method": method, **({"params": params} if params is not None else {})})
    assert response.status_code == status, response.text
    return response.json()


def _call(client, domain, name, args, key="stage32-token", error=False):
    result = _rpc(client, domain, "tools/call", {"name": name, "arguments": args}, key)["result"]
    assert bool(result.get("isError")) == error, result
    return result


def _body(result):
    return json.loads(result["content"][0]["text"])


def _no_http(req):
    raise AssertionError(f"Unexpected upstream call {req.method} {req.url.path}")


def test_compact_initial_schema_budget_and_full_mode_registry_remain_intact():
    cfg = _cfg()
    full = build_app(cfg, compact_catalog=False, transport=httpx.MockTransport(_no_http))
    compact = build_app(cfg, compact_catalog=True, transport=httpx.MockTransport(_no_http))
    with TestClient(full) as full_client, TestClient(compact) as compact_client:
        full_tools = {domain: _rpc(full_client, domain, "tools/list")["result"]["tools"] for domain in DOMAINS}
        compact_tools = {domain: _rpc(compact_client, domain, "tools/list")["result"]["tools"] for domain in DOMAINS}
        assert all({tool["name"] for tool in tools} == COMPACT for tools in compact_tools.values())
        full_count = sum(map(len, full_tools.values()))
        full_chars = len(json.dumps(full_tools, ensure_ascii=False))
        compact_chars = len(json.dumps(compact_tools, ensure_ascii=False))
        assert full_count >= 180 and full_chars > 100000
        assert sum(map(len, compact_tools.values())) == 16 and compact_chars < 12000
        print(f"catalog sizes: full={full_count} tools/{full_chars} chars, compact=16 tools/{compact_chars} chars")
        # Every native record is discoverable, without skipping a record when a
        # page's complete schemas fill the output budget before its row limit.
        for domain, expected in full_tools.items():
            found = []
            offset = 0
            while True:
                page = _body(_call(compact_client, domain, "tools_search", {"offset": offset, "limit": 10, "include_schema": True}))
                assert page["offset"] == offset and page["count"] == len(page["tools"])
                assert page["matched"] == len(expected)
                found.extend(page["tools"])
                if not page["has_more"]:
                    assert page["next_offset"] is None
                    break
                assert page["next_offset"] == offset + page["count"] > offset
                offset = page["next_offset"]
            assert len(found) == len({tool["name"] for tool in found}) == len(expected)
            assert {tool["name"]: {k: tool[k] for k in next(t for t in expected if t["name"] == tool["name"])} for tool in found} == {tool["name"]: tool for tool in expected}
        largest = max(full_tools["home"], key=lambda tool: len(json.dumps(tool)))
        assert largest["name"].startswith("tandoor_")
        schema = _body(_call(compact_client, "home", "tools_search", {"query": largest["name"], "limit": 1}))["tools"][0]
        assert schema["inputSchema"] == largest["inputSchema"]
        _call(compact_client, "knowledge", "outline_collections_list", {}, error=True)


def test_compact_dispatch_refuses_wrong_route_domain_and_recursion_without_http():
    with TestClient(build_app(_cfg(), compact_catalog=True, transport=httpx.MockTransport(_no_http))) as client:
        for router, target in (("service_read", "outline_documents_create"), ("service_write", "outline_collections_list"),
            ("service_read", "tandoor_recipe_get"), ("service_read", "service_read"), ("service_write", "service_write"),
            ("service_read", "tools_search"), ("service_read", "mcp_health_check")):
            _call(client, "knowledge", router, {"tool_name": target, "arguments": {}}, error=True)


def test_kaneo_discovery_identifies_kanban_without_dumping_every_schema():
    with TestClient(build_app(_cfg(), compact_catalog=True, transport=httpx.MockTransport(_no_http))) as client:
        visible = _rpc(client, "pim", "tools/list")["result"]["tools"]
        search = next(tool for tool in visible if tool["name"] == "tools_search")
        assert "kaneo=TODO/Kanban" in search["description"]
        broad = _body(_call(client, "pim", "tools_search", {"query": "kaneo", "limit": 10}))
        assert broad["matched"] == 14
        assert all(t["name"].startswith("kaneo_") and "inputSchema" not in t for t in broad["tools"])
        typo = _body(_call(client, "pim", "tools_search", {"query": "kanoe", "limit": 10}))
        assert typo["tools"] == broad["tools"]
        single = _body(_call(client, "pim", "tools_search", {"query": "kaneo_task_get"}))
        assert single["count"] == 1
        assert single["tools"][0]["inputSchema"]["required"] == ["task_id"]


def test_compact_success_calls_upstream_once_and_preserves_native_result_shape():
    calls = []
    def handler(req):
        calls.append(req.url.path)
        if req.url.path == "/api/collections.list":
            return httpx.Response(200, json={"data": [{"id": "c1", "name": "Docs"}]})
        assert req.url.path == "/api/documents.create"
        return httpx.Response(200, json={"data": {"id": "d1", "title": "New"}})
    cfg = _cfg()
    with TestClient(build_app(cfg, compact_catalog=False, transport=httpx.MockTransport(handler))) as client:
        native_read = _call(client, "knowledge", "outline_collections_list", {})
        native_write = _call(client, "knowledge", "outline_documents_create", {"title": "New"})
    calls.clear()
    with TestClient(build_app(cfg, compact_catalog=True, transport=httpx.MockTransport(handler))) as client:
        read = _call(client, "knowledge", "service_read", {"tool_name": "outline_collections_list", "arguments": {}})
        write = _call(client, "knowledge", "service_write", {"tool_name": "outline_documents_create", "arguments": {"title": "New"}})
    assert calls == ["/api/collections.list", "/api/documents.create"]
    assert read == native_read and write == native_write
    assert "content" not in _body(read) and "content" not in _body(write)


def test_compact_read_key_hides_writes_and_denies_dispatch_and_other_domains():
    cfg = _cfg()
    store = MemoryAccessKeyStore()
    key, record = _issue_into(store, owner="il@example.internal", role="user", kind="personal", domains=("knowledge",), scopes=("read",))
    asyncio.run(store.create(record))
    with TestClient(build_app(cfg, compact_catalog=True, access_key_store=store, transport=httpx.MockTransport(_no_http))) as client:
        listed = _rpc(client, "knowledge", "tools/list", key=key)["result"]["tools"]
        assert {tool["name"] for tool in listed} == COMPACT - {"service_write"}
        found = _body(_call(client, "knowledge", "tools_search", {"query": "outline", "include_schema": False, "limit": 10}, key))
        assert found["tools"] and all(tool["annotations"]["readOnlyHint"] for tool in found["tools"])
        assert "outline_documents_create" not in {tool["name"] for tool in found["tools"]}
        denied = _body(_call(client, "knowledge", "service_write", {"tool_name": "outline_documents_create", "arguments": {"title": "No"}}, key, error=True))
        assert denied["ok"] is False and denied["error"] == "forbidden"
        _call(client, "knowledge", "service_read", {"tool_name": "outline_documents_create", "arguments": {"title": "No"}}, key, error=True)
        _rpc(client, "home", "tools/list", key=key, status=403)
        _rpc(client, "ops", "tools/list", key=key, status=403)


def test_compact_preserves_native_child_error_without_nested_success_envelope():
    calls = []
    def handler(req):
        calls.append(req.url.path)
        return httpx.Response(403, json={"error": "forbidden"})
    cfg = _cfg()
    with TestClient(build_app(cfg, compact_catalog=False, transport=httpx.MockTransport(handler))) as client:
        native = _call(client, "knowledge", "outline_collections_list", {}, error=True)
    calls.clear()
    with TestClient(build_app(cfg, compact_catalog=True, transport=httpx.MockTransport(handler))) as client:
        routed = _call(client, "knowledge", "service_read", {"tool_name": "outline_collections_list", "arguments": {}}, error=True)
    assert calls == ["/api/collections.list"]
    assert routed == native and _body(routed)["ok"] is False
