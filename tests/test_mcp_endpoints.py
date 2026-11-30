"""End-to-end ASGI & Streamable HTTP MCP tests across all 4 domain endpoints and full multi-user isolation."""

from __future__ import annotations

import json
from typing import Any

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app


def _who_from_auth(auth_header: str) -> str:
    if "il-" in auth_header:
        return "il"
    if "alice-" in auth_header:
        return "alice"
    if "bob-" in auth_header:
        return "bob"
    return "unknown"


def _mock_handler(request: httpx.Request) -> httpx.Response:
    url = str(request.url)
    method = request.method
    auth = request.headers.get("authorization", "")
    who = _who_from_auth(auth)

    if "oxicloud.local" in url:
        if method == "PROPFIND":
            xml = """<?xml version="1.0"?><d:multistatus xmlns:d="DAV:">
              <d:response><d:href>/webdav/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
              <d:response><d:href>/webdav/readme.md</d:href><d:propstat><d:prop><d:resourcetype/><d:getcontentlength>11</d:getcontentlength></d:prop></d:propstat></d:response>
            </d:multistatus>"""
            return httpx.Response(207, text=xml, headers={"content-type": "application/xml"})
        if method == "GET" and url.endswith("readme.md"):
            return httpx.Response(200, text="# Hello DAV", headers={"content-type": "text/markdown"})
    if "linkding.local" in url:
        return httpx.Response(
            200,
            json={"results": [{"id": 1, "title": f"{who}-bookmark", "url": f"https://{who}.example", "tag_names": ["homelab"]}]},
        )
    if "outline.local" in url:
        return httpx.Response(200, json={"data": [{"id": f"c-{who}", "name": f"{who}-wiki"}]})
    if "tandoor.local" in url:
        return httpx.Response(200, json={"results": [{"id": 7, "name": f"{who}-Kimchi-Jjigae", "keywords": []}]})
    if "sure.local" in url:
        return httpx.Response(200, json={"jsonrpc": "2.0", "id": 1, "result": {"accounts": [{"name": f"{who}-Checking"}]}})
    if "forgejo.local" in url:
        return httpx.Response(200, json=[{"full_name": f"{who}/repository", "private": True, "open_issues_count": 0}])
    if "loki.local" in url:
        return httpx.Response(200, json={"data": {"result": []}})
    return httpx.Response(404, json={"error": f"unhandled {method} {url}"})


def _make_cfg() -> AppConfig:
    return AppConfig(
        server=ServerConfig(auth_token="shared-mcp-secret", require_user_header=True),
        users={
            "il@example.internal": {
                "oxicloud": {"username": "il", "app_password": "il-dav-password"},
                "linkding": {"token": "il-ld-tok"},
                "outline": {"token": "il-out-tok"},
                "tandoor": {"token": "il-tan-tok"},
                "sure": {"token": "il-sure-tok"},
                "forgejo": {"token": "il-fg-tok"},
            },
            "alice@example.internal": {
                "linkding": {"token": "alice-ld-tok"},
                "outline": {"token": "alice-out-tok"},
                "tandoor": {"token": "alice-tan-tok"},
                "sure": {"token": "alice-sure-tok"},
            },
            "bob@example.internal": {
                "linkding": {"token": "bob-ld-tok"},
                "outline": {"token": "bob-out-tok"},
                # Intentionally no oxicloud / tandoor / sure for bob
            },
        },
        services={
            "oxicloud": {"base_url": "http://oxicloud.local"},
            "linkding": {"base_url": "http://linkding.local"},
            # Stray service-level token must NEVER be used as fallback
            "outline": {"base_url": "http://outline.local", "token": "STRAY-SHOULD-BE-IGNORED"},
            "tandoor": {"base_url": "http://tandoor.local"},
            "sure": {"base_url": "http://sure.local", "mode": "mcp"},
            "forgejo": {"base_url": "http://forgejo.local"},
            "loki": {"base_url": "http://loki.local", "excluded_units": ["openwebui", "quartermaster"]},
        },
    )


def _mcp_call(client: TestClient, path: str, headers: dict[str, str], payload: dict[str, Any]):
    req_headers = {
        "Accept": "application/json, text/event-stream",
        "Content-Type": "application/json",
        **headers,
    }
    return client.post(path, headers=req_headers, json=payload)


def test_healthz_and_auth_and_admin_guard() -> None:
    app = build_app(_make_cfg(), transport=httpx.MockTransport(_mock_handler))
    with TestClient(app) as client:
        h = client.get("/healthz")
        assert h.status_code == 200
        body = h.json()
        assert body["status"] == "ok"
        assert body["auth_mode"] == "openwebui-headers"
        assert "oxicloud" in body["endpoints"]["/mcp/pim"]
        assert "outline" in body["endpoints"]["/mcp/knowledge"]
        assert "sure" in body["endpoints"]["/mcp/home"]
        assert "forgejo" in body["endpoints"]["/mcp/ops"]
        assert "mail" not in body["endpoints"]["/mcp/pim"]
        assert "readur" not in body["endpoints"]["/mcp/knowledge"]

        # Missing bearer token -> 401
        r401 = _mcp_call(client, "/mcp/home/", {}, {"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
        assert r401.status_code == 401

        # Non-admin hitting /mcp/ops -> 403
        r403 = _mcp_call(
            client,
            "/mcp/ops/",
            {
                "Authorization": "Bearer shared-mcp-secret",
                "X-OpenWebUI-User-Email": "alice@example.internal",
                "X-OpenWebUI-User-Role": "user",
            },
            {"jsonrpc": "2.0", "id": 1, "method": "tools/list"},
        )
        assert r403.status_code == 403


def test_admin_user_and_user_user_full_isolation() -> None:
    app = build_app(_make_cfg(), transport=httpx.MockTransport(_mock_handler))
    il_headers = {
        "Authorization": "Bearer shared-mcp-secret",
        "X-OpenWebUI-User-Email": "il@example.internal",
        "X-OpenWebUI-User-Role": "admin",
    }
    alice_headers = {
        "Authorization": "Bearer shared-mcp-secret",
        "X-OpenWebUI-User-Email": "alice@example.internal",
        "X-OpenWebUI-User-Role": "user",
    }
    bob_headers = {
        "Authorization": "Bearer shared-mcp-secret",
        "X-OpenWebUI-User-Email": "bob@example.internal",
        "X-OpenWebUI-User-Role": "user",
    }
    unmapped_headers = {
        "Authorization": "Bearer shared-mcp-secret",
        "X-OpenWebUI-User-Email": "guest@example.internal",
        "X-OpenWebUI-User-Role": "user",
    }

    with TestClient(app) as client:
        # 1. Admin <-> User AND User <-> User isolation on Outline (ACL-protected wiki)
        for hdrs, expected, forbidden in (
            (il_headers, "il-wiki", ("alice-wiki", "bob-wiki")),
            (alice_headers, "alice-wiki", ("il-wiki", "bob-wiki")),
            (bob_headers, "bob-wiki", ("il-wiki", "alice-wiki")),
        ):
            res = _mcp_call(
                client,
                "/mcp/knowledge",
                hdrs,
                {"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": "outline_collections_list", "arguments": {}}},
            )
            assert res.status_code == 200
            txt = res.json()["result"]["content"][0]["text"]
            assert expected in txt
            for f in forbidden:
                assert f not in txt

        # Unmapped user MUST NOT fall back to stray services.outline.token or admin token
        r_guest_out = _mcp_call(
            client,
            "/mcp/knowledge",
            unmapped_headers,
            {"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "outline_collections_list", "arguments": {}}},
        )
        assert r_guest_out.status_code == 200
        guest_txt = r_guest_out.json()["result"]["content"][0]["text"]
        assert "not configured for user guest@example.internal" in guest_txt
        assert "wiki" not in guest_txt

        # 2. Tandoor & Sure isolation: admin vs alice vs bob (bob unconfigured -> denied, no fallback)
        r_alice_tan = _mcp_call(
            client,
            "/mcp/home",
            alice_headers,
            {"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {"name": "tandoor_recipes_search", "arguments": {}}},
        )
        assert "alice-Kimchi-Jjigae" in r_alice_tan.json()["result"]["content"][0]["text"]
        assert "il-Kimchi-Jjigae" not in r_alice_tan.json()["result"]["content"][0]["text"]

        r_bob_sure = _mcp_call(
            client,
            "/mcp/home",
            bob_headers,
            {"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": {"name": "sure_accounts_summary_get", "arguments": {}}},
        )
        bob_sure_txt = r_bob_sure.json()["result"]["content"][0]["text"]
        assert "not configured for user bob@example.internal" in bob_sure_txt
        assert "Checking" not in bob_sure_txt

        # 3. OxiCloud isolation: il reads readme.md, alice has NO OxiCloud creds -> denied
        r_dav_il = _mcp_call(
            client,
            "/mcp/pim",
            il_headers,
            {"jsonrpc": "2.0", "id": 5, "method": "tools/call", "params": {"name": "oxicloud_file_text_read", "arguments": {"path": "readme.md"}}},
        )
        assert "# Hello DAV" in r_dav_il.json()["result"]["content"][0]["text"]

        r_dav_alice = _mcp_call(
            client,
            "/mcp/pim",
            alice_headers,
            {"jsonrpc": "2.0", "id": 6, "method": "tools/call", "params": {"name": "oxicloud_files_list", "arguments": {}}},
        )
        alice_dav_txt = r_dav_alice.json()["result"]["content"][0]["text"]
        assert "not configured for user alice@example.internal" in alice_dav_txt
        assert "readme.md" not in alice_dav_txt

        # 4. Admin can call /mcp/ops Forgejo with own key, and Loki blocks openwebui stream
        r_fg = _mcp_call(
            client,
            "/mcp/ops",
            il_headers,
            {"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": {"name": "forgejo_repos_list", "arguments": {}}},
        )
        assert "il/repository" in r_fg.json()["result"]["content"][0]["text"]

        r_loki = _mcp_call(
            client,
            "/mcp/ops",
            il_headers,
            {"jsonrpc": "2.0", "id": 8, "method": "tools/call", "params": {"name": "loki_errors_query", "arguments": {"unit": "openwebui"}}},
        )
        assert "excluded" in r_loki.json()["result"]["content"][0]["text"].lower()


def test_local_single_user_mode_and_strict_header_override() -> None:
    local_cfg = AppConfig(
        server=ServerConfig(
            auth_token="local-api-key",
            require_user_header=False,
            default_user="il@example.internal",
            default_role="admin",
        ),
        users=_make_cfg().users,
        services=_make_cfg().services,
    )
    app_local = build_app(local_cfg, transport=httpx.MockTransport(_mock_handler))
    with TestClient(app_local) as client:
        h = client.get("/healthz").json()
        assert h["auth_mode"] == "local-single-user"

        r401 = _mcp_call(client, "/mcp/knowledge", {"Authorization": "Bearer wrong"}, {"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
        assert r401.status_code == 401

        bearer_only = {"Authorization": "Bearer local-api-key"}
        r_ld = _mcp_call(
            client,
            "/mcp/knowledge",
            bearer_only,
            {"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "linkding_bookmarks_search", "arguments": {}}},
        )
        assert "il-bookmark" in r_ld.json()["result"]["content"][0]["text"]

        r_ops = _mcp_call(
            client,
            "/mcp/ops",
            bearer_only,
            {"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {"name": "forgejo_repos_list", "arguments": {}}},
        )
        assert "il/repository" in r_ops.json()["result"]["content"][0]["text"]

    # When require_user_header=True, default_user/default_role MUST be ignored (fail closed)
    strict_cfg = AppConfig(
        server=ServerConfig(
            auth_token="local-api-key",
            require_user_header=True,
            default_user="il@example.internal",
            default_role="admin",
        ),
        users=_make_cfg().users,
        services=_make_cfg().services,
    )
    app_strict = build_app(strict_cfg, transport=httpx.MockTransport(_mock_handler))
    with TestClient(app_strict) as client:
        bearer_only = {"Authorization": "Bearer local-api-key"}
        r_ops_403 = _mcp_call(client, "/mcp/ops", bearer_only, {"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
        assert r_ops_403.status_code == 403

        r_ld_denied = _mcp_call(
            client,
            "/mcp/knowledge",
            bearer_only,
            {"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "linkding_bookmarks_search", "arguments": {}}},
        )
        body_text = r_ld_denied.json()["result"]["content"][0]["text"]
        assert "il-bookmark" not in body_text
        assert "missing" in body_text.lower()
