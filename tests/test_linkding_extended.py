"""Extended Linkding coverage: bundles CRUD, bookmark assets, raw asset transfers (v1.47.0 API)."""

from __future__ import annotations

import asyncio
import json
from typing import Any
from urllib.parse import parse_qs, quote

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.access_keys import MemoryAccessKeyStore, import_existing_key
from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app
from test_access_keys import _issue_into

AUTH = "linkding-extended-token"
IL = {"Authorization": f"Bearer {AUTH}", "X-OpenWebUI-User-Email": "il@example.test", "X-OpenWebUI-User-Role": "user"}
ALICE = {"Authorization": f"Bearer {AUTH}", "X-OpenWebUI-User-Email": "alice@example.test", "X-OpenWebUI-User-Role": "user"}

BUNDLE = {
    "id": 1, "name": "News", "search": "#news", "any_tags": "", "all_tags": "",
    "excluded_tags": "", "filter_unread": False, "filter_shared": False, "order": 0,
    "date_created": "2026-11-30T00:00:00Z", "date_modified": "2026-11-30T00:00:00Z",
}

ASSET = {
    "id": 5, "bookmark": 9, "date_created": "2026-11-30T00:00:00Z", "file_size": 15,
    "asset_type": "upload", "content_type": "text/html", "display_name": "snapshot.html",
    "status": "complete",
}


def _config() -> AppConfig:
    return AppConfig(
        server=ServerConfig(auth_token=AUTH, require_user_header=True, default_role="user"),
        users={
            "il@example.test": {"linkding": {"token": "il-ld-token"}},
            "alice@example.test": {},
        },
        services={"linkding": {"base_url": "http://linkding.local"}},
    )


def _call(client: TestClient, name: str, arguments: dict[str, Any], headers: dict[str, str] = IL) -> str:
    response = client.post(
        "/mcp/knowledge",
        headers={**headers, "Accept": "application/json, text/event-stream", "Content-Type": "application/json"},
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": name, "arguments": arguments}},
    )
    assert response.status_code == 200, response.text
    return response.json()["result"]["content"][0]["text"]


def _parse_multipart(content: bytes, content_type: str) -> dict[str, Any]:
    boundary = content_type.split("boundary=", 1)[1].split(";", 1)[0].encode()
    fields: dict[str, Any] = {}
    for part in content.split(b"--" + boundary):
        part = part.strip(b"\r\n")
        if not part or part == b"--":
            continue
        head, _, body = part.partition(b"\r\n\r\n")
        text = head.decode()
        name = text.split('name="', 1)[1].split('"', 1)[0]
        if 'filename="' in text:
            fields[name] = {
                "filename": text.split('filename="', 1)[1].split('"', 1)[0],
                "content_type": text.split("Content-Type: ", 1)[1].strip(),
                "body": body,
            }
        else:
            fields[name] = body.decode()
    return fields


def test_bundles_crud_paging_and_validation() -> None:
    calls: list[tuple[str, str, dict[str, list[str]] | Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        params = parse_qs(request.url.query.decode())
        body = json.loads(request.content) if request.content else None
        calls.append((request.method, request.url.path, body or params))
        if request.method == "GET" and request.url.path == "/api/bundles/":
            offset = int(params.get("offset", ["0"])[0])
            rows = [dict(BUNDLE, id=offset + 1, name=f"bundle-{offset}", order=offset)]
            return httpx.Response(200, json={
                "count": 2,
                "next": f"http://linkding.local/api/bundles/?limit=1&offset={offset + 1}" if offset == 0 else None,
                "results": rows,
            })
        if request.method == "GET" and request.url.path == "/api/bundles/1/":
            return httpx.Response(200, json=BUNDLE)
        if request.method == "POST" and request.url.path == "/api/bundles/":
            return httpx.Response(201, json={**BUNDLE, **(body or {}), "id": 7})
        if request.method == "PATCH" and request.url.path == "/api/bundles/1/":
            return httpx.Response(200, json={**BUNDLE, **(body or {})})
        if request.method == "DELETE" and request.url.path == "/api/bundles/1/":
            return httpx.Response(204)
        return httpx.Response(404, json={"error": "unexpected path"})

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        first = json.loads(_call(client, "linkding_bundles_list", {"limit": 1}))
        second = json.loads(_call(client, "linkding_bundles_list", {"limit": 1, "offset": first["next_offset"]}))
        got = json.loads(_call(client, "linkding_bundle_get", {"bundle_id": 1}))
        created = json.loads(_call(client, "linkding_bundle_create", {
            "name": "Tech", "search": "#tech django", "any_tags": "tech", "all_tags": "django",
            "excluded_tags": "noise", "filter_unread": True, "order": 3}))
        updated = json.loads(_call(client, "linkding_bundle_update", {"bundle_id": 1, "name": "Renamed", "filter_shared": True}))
        deleted = json.loads(_call(client, "linkding_bundle_delete", {"bundle_id": 1}))
        empty_name = _call(client, "linkding_bundle_create", {"name": "  "})
        blank_id = _call(client, "linkding_bundle_get", {"bundle_id": 0})
        no_fields = _call(client, "linkding_bundle_update", {"bundle_id": 1})
        not_configured = _call(client, "linkding_bundle_create", {"name": "X"}, ALICE)

    assert first["count"] == 1 and first["total"] == 2 and first["has_more"] is True and first["next_offset"] == 1
    assert first["bundles"][0]["name"] == "bundle-0" and second["bundles"][0]["name"] == "bundle-1"
    assert second["has_more"] is False and second["next_offset"] is None
    assert got["bundle"]["search"] == "#news"
    assert created["created"] is True and created["bundle"]["id"] == 7
    assert created["bundle"]["filter_unread"] is True and created["bundle"]["order"] == 3
    assert updated["updated"] is True and updated["bundle"]["name"] == "Renamed"
    assert deleted == {"deleted": True, "id": 1, "ok": True}
    assert "name is required." in empty_name
    assert "bundle_id must be a positive integer." in blank_id
    assert "Provide at least one field to update." in no_fields
    assert "Linkding is not configured for user alice@example.test." in not_configured

    bodies = [call for call in calls if call[0] in ("POST", "PATCH")]
    assert bodies[0] == ("POST", "/api/bundles/", {
        "name": "Tech", "search": "#tech django", "any_tags": "tech", "all_tags": "django",
        "excluded_tags": "noise", "filter_unread": True, "order": 3})
    assert bodies[1] == ("PATCH", "/api/bundles/1/", {"name": "Renamed", "filter_shared": True})
    assert all(call[2].get("limit") == ["1"] for call in calls if call[0] == "GET" and call[1] == "/api/bundles/")


def test_bookmark_assets_list_get_delete_and_paging() -> None:
    calls: list[tuple[str, str, dict[str, list[str]]]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        params = parse_qs(request.url.query.decode())
        calls.append((request.method, request.url.path, params))
        if request.method == "GET" and request.url.path == "/api/bookmarks/9/assets/":
            offset = int(params.get("offset", ["0"])[0])
            return httpx.Response(200, json={
                "count": 2,
                "next": f"http://linkding.local/api/bookmarks/9/assets/?limit=1&offset={offset + 1}" if offset == 0 else None,
                "results": [dict(ASSET, id=offset + 4, asset_type="snapshot" if offset == 0 else "upload")],
            })
        if request.method == "GET" and request.url.path == "/api/bookmarks/9/assets/5/":
            return httpx.Response(200, json=ASSET)
        if request.method == "DELETE" and request.url.path == "/api/bookmarks/9/assets/5/":
            return httpx.Response(204)
        return httpx.Response(404, json={"detail": "Not found."})

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        first = json.loads(_call(client, "linkding_bookmark_assets_list", {"bookmark_id": 9, "limit": 1}))
        second = json.loads(_call(client, "linkding_bookmark_assets_list", {"bookmark_id": 9, "limit": 1, "offset": first["next_offset"]}))
        got = json.loads(_call(client, "linkding_bookmark_asset_get", {"bookmark_id": 9, "asset_id": 5}))
        deleted = json.loads(_call(client, "linkding_bookmark_asset_delete", {"bookmark_id": 9, "asset_id": 5}))
        bad_bookmark = _call(client, "linkding_bookmark_assets_list", {"bookmark_id": 0})
        bad_asset = _call(client, "linkding_bookmark_asset_get", {"bookmark_id": 9, "asset_id": 0})
        missing = _call(client, "linkding_bookmark_asset_get", {"bookmark_id": 9, "asset_id": 404})

    assert first["count"] == 1 and first["total"] == 2 and first["next_offset"] == 1 and first["bookmark_id"] == 9
    assert first["assets"][0]["asset_type"] == "snapshot" and second["assets"][0]["asset_type"] == "upload"
    assert second["has_more"] is False and second["next_offset"] is None
    assert got["asset"] == ASSET
    assert deleted == {"deleted": True, "id": 5, "bookmark_id": 9, "ok": True}
    assert "bookmark_id must be a positive integer." in bad_bookmark
    assert "asset_id must be a positive integer." in bad_asset
    missing_envelope = json.loads(missing)
    assert missing_envelope["error"] == "not_found" and missing_envelope["status"] == 404
    assert "il-ld-token" not in missing
    assert calls == [
        ("GET", "/api/bookmarks/9/assets/", {"limit": ["1"]}),
        ("GET", "/api/bookmarks/9/assets/", {"limit": ["1"], "offset": ["1"]}),
        ("GET", "/api/bookmarks/9/assets/5/", {}),
        ("DELETE", "/api/bookmarks/9/assets/5/", {}),
        ("GET", "/api/bookmarks/9/assets/404/", {}),
    ]


def test_asset_upload_download_roundtrip_through_transfer_route() -> None:
    store = MemoryAccessKeyStore()
    _bridge = import_existing_key(AUTH, name="bridge", owner="admin@example.internal")
    store._rows[_bridge.key_id] = _bridge  # the shared test token is a stored bridge key
    keys: dict[str, str] = {}
    for name, scopes in [("writer", ("read", "write")), ("reader", ("read",))]:
        key, record = _issue_into(store, owner="alice@example.test", role="user", kind="personal",
                                  domains=("knowledge",), scopes=scopes)
        asyncio.run(store.create(record))
        keys[name] = key

    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "POST" and request.url.path == "/api/bookmarks/9/assets/upload/":
            assert request.headers["authorization"] == "Token alice-ld-token"
            fields = _parse_multipart(request.content, request.headers["content-type"])
            assert fields["file"] == {"filename": "snapshot.html", "content_type": "text/html", "body": b"<html>hi</html>"}
            return httpx.Response(201, json=ASSET)
        if request.method == "GET" and request.url.path == "/api/bookmarks/9/assets/5/download/":
            return httpx.Response(200, content=b"<html>hi</html>", headers={
                "Content-Type": "text/html; charset=utf-8",
                "Content-Disposition": 'attachment; filename="snapshot.html"', "Content-Length": "15"})
        return httpx.Response(404)

    config = AppConfig(
        server=ServerConfig(auth_token=AUTH, require_user_header=True, default_role="user"),
        users={"alice@example.test": {"linkding": {"token": "alice-ld-token"}}},
        services={"linkding": {"base_url": "http://linkding.local"}},
    )
    with TestClient(build_app(config, transport=httpx.MockTransport(handler), access_key_store=store)) as client:
        info = json.loads(_call(client, "linkding_asset_transfer_info_get", {}))
        assert info["endpoint"] == "/mcp/knowledge/transfer/linkding/asset"
        assert info["required_params"] == ["asset_id", "bookmark_id"]
        assert info["upload"]["available"] is True and info["download"]["available"] is True
        assert info["upload"]["max_upload_bytes"] > 0
        assert "--service linkding" in info["agent_client"] and "--kind asset" in info["agent_client"]

        upload = client.put(
            "/mcp/knowledge/transfer/linkding/asset",
            params={"bookmark_id": "9"},
            headers={"Authorization": f"Bearer {keys['writer']}", "Content-Type": "text/html",
                     "X-File-Name": quote("snapshot.html", safe="")},
            content=b"<html>hi</html>",
        )
        assert upload.status_code == 200, upload.text
        assert upload.json() == {"ok": True, **ASSET, "bytes": 15, "filename": "snapshot.html", "bookmark_id": 9}

        reader = {"Authorization": f"Bearer {keys['reader']}"}
        download = client.get("/mcp/knowledge/transfer/linkding/asset",
                              params={"bookmark_id": "9", "asset_id": "5"}, headers=reader)
        assert download.status_code == 200 and download.content == b"<html>hi</html>"
        assert download.headers["content-type"].startswith("text/html")
        assert "snapshot.html" in download.headers["content-disposition"]

        denied = client.put("/mcp/knowledge/transfer/linkding/asset", params={"bookmark_id": "9"},
                            headers={**reader, "Content-Type": "text/html"}, content=b"x")
        assert denied.status_code == 403 and denied.json()["error"] == "forbidden"

        write_tool = _call(client, "linkding_bundle_create", {"name": "X"},
                           {"Authorization": f"Bearer {keys['reader']}"})
        assert "scopes do not permit" in write_tool


def test_transfer_param_permission_and_upstream_error_mapping() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "POST" and request.url.path == "/api/bookmarks/9/assets/upload/":
            fields = _parse_multipart(request.content, request.headers["content-type"])
            if fields["file"]["filename"] == "bad":
                return httpx.Response(400, json={"error": "No file provided."})
            return httpx.Response(403, json={"error": "Asset upload is disabled."})
        if request.url.path == "/api/bookmarks/9/assets/5/download/":
            return httpx.Response(404, json={"detail": "Not found."})
        return httpx.Response(404)

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        writer = {"Authorization": f"Bearer {AUTH}", "X-OpenWebUI-User-Email": "il@example.test",
                  "X-OpenWebUI-User-Role": "user", "Content-Type": "text/html"}
        no_params = client.put("/mcp/knowledge/transfer/linkding/asset", headers=writer, content=b"x")
        assert no_params.status_code == 400 and no_params.json()["error"] == "invalid_params"
        bad_id = client.put("/mcp/knowledge/transfer/linkding/asset", params={"bookmark_id": "0"},
                            headers=writer, content=b"x")
        assert bad_id.status_code == 400 and bad_id.json()["error"] == "invalid_params"
        no_creds = client.put("/mcp/knowledge/transfer/linkding/asset", params={"bookmark_id": "9"},
                              headers={"Authorization": f"Bearer {AUTH}", "X-OpenWebUI-User-Email": "alice@example.test",
                                       "X-OpenWebUI-User-Role": "user"}, content=b"x")
        assert no_creds.status_code == 403 and no_creds.json()["error"] == "forbidden"
        upload_disabled = client.put("/mcp/knowledge/transfer/linkding/asset", params={"bookmark_id": "9"},
                                     headers=writer, content=b"x")
        assert upload_disabled.status_code == 403 and upload_disabled.json()["error"] == "forbidden"
        bad_upload = client.put("/mcp/knowledge/transfer/linkding/asset",
                                params={"bookmark_id": "9", "filename": "bad"},
                                headers=writer, content=b"x")
        assert bad_upload.status_code == 400 and bad_upload.json()["error"] == "invalid_params"

        gone = client.get("/mcp/knowledge/transfer/linkding/asset", params={"bookmark_id": "9", "asset_id": "5"},
                          headers=writer)
        assert gone.status_code == 404 and gone.json() == {"ok": False, "error": "download_failed", "status": 404}
        missing_params = client.get("/mcp/knowledge/transfer/linkding/asset", params={"bookmark_id": "9"}, headers=writer)
        assert missing_params.status_code == 400 and missing_params.json()["error"] == "invalid_params"
        download_no_creds = client.get("/mcp/knowledge/transfer/linkding/asset",
                                       params={"bookmark_id": "9", "asset_id": "5"},
                                       headers={"Authorization": f"Bearer {AUTH}",
                                                "X-OpenWebUI-User-Email": "alice@example.test",
                                                "X-OpenWebUI-User-Role": "user"})
        assert download_no_creds.status_code == 403 and download_no_creds.json()["error"] == "forbidden"


def test_upload_upstream_500_maps_to_transfer_failed() -> None:
    def handler(_request: httpx.Request) -> httpx.Response:
        return httpx.Response(500, json={"error": "boom"})

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        failed = client.put("/mcp/knowledge/transfer/linkding/asset", params={"bookmark_id": "9"},
                            headers={"Authorization": f"Bearer {AUTH}", "X-OpenWebUI-User-Email": "il@example.test",
                                     "X-OpenWebUI-User-Role": "user", "Content-Type": "text/html"}, content=b"x")
        assert failed.status_code == 502 and failed.json()["error"] == "transfer_failed"


def test_tool_upstream_errors_are_sanitized() -> None:
    def handler(_request: httpx.Request) -> httpx.Response:
        return httpx.Response(500, json={"error": "boom"})

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        bundles = _call(client, "linkding_bundles_list", {})
        bundle_create = _call(client, "linkding_bundle_create", {"name": "X"})
        bundle_delete = _call(client, "linkding_bundle_delete", {"bundle_id": 1})
        assets = _call(client, "linkding_bookmark_assets_list", {"bookmark_id": 9})

    for text in (bundles, bundle_create, bundle_delete, assets):
        envelope = json.loads(text)
        assert envelope["ok"] is False and envelope["error"] == "upstream_error"
        assert "boom" not in text and "il-ld-token" not in text
        assert "500" in json.dumps(envelope)
