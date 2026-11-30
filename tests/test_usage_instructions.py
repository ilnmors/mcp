"""Bootstrap guidance reaches MCP initialize; recovery stays actionable and bounded."""
import json

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.server import build_app
from test_compact_catalog import _body, _call, _cfg, _no_http, _rpc


def test_initialize_has_bootstrap_even_before_tool_search():
    with TestClient(build_app(_cfg(), compact_catalog=True, transport=httpx.MockTransport(_no_http))) as client:
        for domain in ("pim", "knowledge", "home", "ops"):
            init = _rpc(client, domain, "initialize", {"protocolVersion": "2024-11-05", "capabilities": {},
                "clientInfo": {"name": "usage-test", "version": "1"}})["result"]
            guide = init["instructions"]
            assert "tools_search" in guide and "service_read" in guide and "service_write" in guide
            assert "Never repeat an unchanged failing call" in guide
            assert "display_file" in guide and "missing connection" in guide
            assert "search_tools/call_tool" in guide and "next_offset/next_cursor" in guide
            assert "user-visible result" in guide
            assert "terminal=true" in guide and "NO further tool calls" in guide
            assert len(guide) < 1900
            if domain == "pim":
                assert "Kaneo=TODO/Kanban" in guide and "OxiCloud File Transfer" in guide


def test_zero_matches_wrong_domain_and_success_have_next_steps():
    with TestClient(build_app(_cfg(), compact_catalog=True, transport=httpx.MockTransport(_no_http))) as client:
        zero = _body(_call(client, "knowledge", "tools_search", {"query": "kaneo_notebooks"}))
        assert zero["count"] == 0 and "/mcp/pim" in zero["next_action"]
        assert "once" in zero["next_action"] and "stop" in zero["next_action"]
        broad = _body(_call(client, "pim", "tools_search", {"query": "칸반"}))
        assert broad["matched"] == 14 and "exact name" in broad["next_action"]
        exact = _body(_call(client, "pim", "tools_search", {"query": "kaneo_task_get"}))
        assert "inputSchema" in exact["tools"][0] and "service_read" in exact["next_action"]


def test_routing_errors_correct_the_call_and_forbid_unchanged_repetition():
    with TestClient(build_app(_cfg(), compact_catalog=True, transport=httpx.MockTransport(_no_http))) as client:
        for router, target, expected in (("service_read", "outline_documents_create", "service_write"),
                                         ("service_write", "outline_collections_list", "service_read")):
            error = _body(_call(client, "knowledge", router, {"tool_name": target, "arguments": {}}, error=True))
            assert error["error"] == "wrong_router"
            assert expected in error["next_action"] and error["repeat_unchanged"] is False
        unknown = _body(_call(client, "knowledge", "service_read", {"tool_name": "kaneo_notebooks", "arguments": {}}, error=True))
        assert "/mcp/pim" in unknown["next_action"] and "stop" in unknown["next_action"]
        direct = _body(_call(client, "pim", "kaneo_workspaces_list", {}, error=True))
        assert direct["error"] == "compact_routing" and "tools_search" in direct["next_action"]


def test_upstream_auth_failure_says_stop_and_does_not_execute_twice():
    seen = []
    def backend(req):
        seen.append(req)
        return httpx.Response(401)
    with TestClient(build_app(_cfg(), compact_catalog=True, transport=httpx.MockTransport(backend))) as client:
        failure = _body(_call(client, "knowledge", "service_read", {"tool_name": "outline_collections_list", "arguments": {}}, error=True))
        assert "STOP TOOL USE" in failure["next_action"] and failure["repeat_unchanged"] is False
        assert failure["terminal"] is True
        assert len(seen) == 1
