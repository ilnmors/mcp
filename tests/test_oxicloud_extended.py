"""Extended OxiCloud coverage: share links and trash via the 0.10.1 REST API.

Endpoints verified against OxiCloud v0.10.1 (DioCrafts/OxiCloud)
``src/interfaces/api/routes.rs`` (``/api/shares`` nest, ``/api/trash`` nest),
``share_handler.rs`` / ``share_dto.rs`` and ``trash_handler.rs`` /
``trash_dto.rs`` at that tag. File versions have no API in 0.10.1 and are
recorded as not implemented instead of being faked.
"""
import base64
import json

import httpx
import pytest
from starlette.testclient import TestClient

from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app

AUTH = "oxicloud-extended-token"
ALICE = {"Authorization": f"Bearer {AUTH}", "X-OpenWebUI-User-Email": "alice@example.internal",
         "X-OpenWebUI-User-Role": "user"}
BOB = {"Authorization": f"Bearer {AUTH}", "X-OpenWebUI-User-Email": "bob@example.internal",
       "X-OpenWebUI-User-Role": "user"}


def _cfg():
    return AppConfig(
        server=ServerConfig(auth_token=AUTH, require_user_header=True, default_max_chars=10000),
        users={
            "alice@example.internal": {"oxicloud": {"username": "alice", "app_password": "appw-alice"}},
            "bob@example.internal": {"oxicloud": {"username": "bob", "app_password": "appw-bob"}},
        },
        services={"oxicloud": {"base_url": "http://oxi.test"}},
    )


def _call(client, name, args, headers=ALICE, error=False):
    response = client.post(
        "/mcp/pim/",
        headers={**headers, "Accept": "application/json, text/event-stream"},
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": name, "arguments": args}},
    )
    assert response.status_code == 200, response.text
    result = response.json()["result"]
    assert bool(result.get("isError")) == error, result
    return result["content"][0]["text"]


def _share(idx):
    return {"id": f"share-{idx}", "item_id": f"file-{idx}", "item_name": f"file{idx}.txt", "item_type": "file",
            "token": f"tok-{idx}", "url": f"http://oxi.test/s/tok-{idx}", "has_password": False,
            "created_at": "2026-11-30T00:00:00Z", "created_by": "alice", "access_count": 0,
            "max_downloads": None, "download_count": 0}


def test_shares_list_pagination():
    seen = []

    def handler(req):
        seen.append(dict(req.url.params))
        assert req.url.path == "/api/shares"
        assert req.headers["authorization"] == "Basic " + base64.b64encode(b"alice:appw-alice").decode()
        page = int(req.url.params["page"])
        count = 26 if page == 1 else 1
        return httpx.Response(200, json=[_share(f"{page}-{i}") for i in range(count)])

    with TestClient(build_app(_cfg(), transport=httpx.MockTransport(handler))) as client:
        first = json.loads(_call(client, "oxicloud_shares_list", {"limit": 25}))
        second = json.loads(_call(client, "oxicloud_shares_list", {"limit": 25, "page": first["next_page"]}))
    assert seen[0] == {"page": "1", "per_page": "26"}
    assert first["count"] == 25 and first["has_more"] is True and first["next_page"] == 2
    assert first["shares"][0]["id"] == "share-1-0" and "token" in first["shares"][0]
    assert seen[1] == {"page": "2", "per_page": "26"}
    assert second["count"] == 1 and second["has_more"] is False and second["next_page"] is None


def test_shares_list_item_filter_requires_type():
    def handler(req):
        assert "page" not in req.url.params and "per_page" not in req.url.params
        assert req.url.params["item_id"] == "file-9"
        assert req.url.params["item_type"] == "file"
        return httpx.Response(200, json=[_share("9a"), _share("9b")])

    with TestClient(build_app(_cfg(), transport=httpx.MockTransport(handler))) as client:
        payload = json.loads(_call(client, "oxicloud_shares_list", {"item_id": "file-9", "item_type": "file"}))
        assert payload["count"] == 2 and payload["has_more"] is False
        bad = json.loads(_call(client, "oxicloud_shares_list", {"item_id": "file-9"}, error=True))
    assert "item_type must be" in bad["detail"]


def test_share_create_sends_upstream_body_and_returns_url():
    seen = {}

    def handler(req):
        seen["path"] = req.url.path
        seen["body"] = json.loads(req.content)
        seen["auth"] = req.headers["authorization"]
        return httpx.Response(201, json={**_share("new"), "has_password": True})

    with TestClient(build_app(_cfg(), transport=httpx.MockTransport(handler))) as client:
        payload = json.loads(_call(client, "oxicloud_share_create", {
            "item_id": "file-7", "item_type": "file", "item_name": "notes.txt",
            "password": "s3cret", "expires_at": "2026-12-31T23:59:59Z", "max_downloads": 5}))
    assert seen["path"] == "/api/shares" and seen["auth"].startswith("Basic ")
    assert seen["body"] == {"item_id": "file-7", "item_type": "file", "item_name": "notes.txt",
                            "password": "s3cret", "expires_at": "2026-12-31T23:59:59Z", "max_downloads": 5}
    assert payload["created"] is True and payload["id"] == "share-new" and payload["url"].endswith("/s/tok-new")


def test_share_create_validation_happens_locally():
    def handler(req):  # pragma: no cover - must never be reached
        raise AssertionError("upstream must not be called")

    with TestClient(build_app(_cfg(), transport=httpx.MockTransport(handler))) as client:
        bad_type = json.loads(_call(client, "oxicloud_share_create", {"item_id": "f", "item_type": "drive"}, error=True))
        bad_expiry = json.loads(_call(client, "oxicloud_share_create", {"item_id": "f", "item_type": "file", "expires_at": "soon"}, error=True))
        negative = json.loads(_call(client, "oxicloud_share_create", {"item_id": "f", "item_type": "file", "max_downloads": -1}, error=True))
    assert "item_type must be" in bad_type["detail"]
    assert "expires_at must be epoch seconds" in bad_expiry["detail"]
    assert "max_downloads" in negative["detail"]


def test_share_create_accepts_epoch_expiry_and_omits_empty_fields():
    def handler(req):
        assert json.loads(req.content) == {"item_id": "folder-1", "item_type": "folder", "expires_at": 1893456000}
        return httpx.Response(201, json=_share("fold"))

    with TestClient(build_app(_cfg(), transport=httpx.MockTransport(handler))) as client:
        payload = json.loads(_call(client, "oxicloud_share_create", {
            "item_id": "folder-1", "item_type": "folder", "expires_at": "1893456000"}))
    assert payload["created"] is True


def test_share_delete_validates_uuid_locally():
    calls = []

    def handler(req):
        calls.append(req.url.path)
        return httpx.Response(200, json={"success": True, "message": "Share deleted"})

    with TestClient(build_app(_cfg(), transport=httpx.MockTransport(handler))) as client:
        payload = json.loads(_call(client, "oxicloud_share_delete", {"share_id": "0d3f47eb-1c44-4f01-9b2a-6f8f2f9f88f1"}))
        assert payload == {"deleted": True, "id": "0d3f47eb-1c44-4f01-9b2a-6f8f2f9f88f1", "ok": True}
        bad = json.loads(_call(client, "oxicloud_share_delete", {"share_id": "not-a-uuid"}, error=True))
    assert calls == ["/api/shares/0d3f47eb-1c44-4f01-9b2a-6f8f2f9f88f1"]
    assert "share_id" in bad["detail"]


def test_trash_list_cursor_paging_and_validation():
    seen = []

    def handler(req):
        seen.append(dict(req.url.params))
        assert req.url.path == "/api/trash/resources"
        if "cursor" not in req.url.params:
            return httpx.Response(200, json={"items": [{"resource_type": "file",
                                                        "resource": {"id": "f1", "name": "a.txt", "size": 3}}],
                                            "next_cursor": "opaque-c2"})
        return httpx.Response(200, json={"items": [], "next_cursor": None})

    with TestClient(build_app(_cfg(), transport=httpx.MockTransport(handler))) as client:
        first = json.loads(_call(client, "oxicloud_trash_items_list", {"limit": 5000, "order_by": "trashed_at",
                                                                 "resource_types": "File, folder"}))
        assert first["limit"] == 200 and first["has_more"] is True
        assert first["next_cursor"] == "opaque-c2" and first["items"][0]["resource"]["id"] == "f1"
        second = json.loads(_call(client, "oxicloud_trash_items_list", {"cursor": first["next_cursor"],
                                                                  "order_by": "trashed_at"}))
        assert second["has_more"] is False and second["next_cursor"] is None
        bad_order = json.loads(_call(client, "oxicloud_trash_items_list", {"order_by": "bogus"}, error=True))
        bad_types = json.loads(_call(client, "oxicloud_trash_items_list", {"resource_types": "drive"}, error=True))
    assert seen[0] == {"limit": "200", "order_by": "trashed_at", "resource_types": "file,folder"}
    assert seen[1] == {"limit": "50", "cursor": "opaque-c2", "order_by": "trashed_at"}
    assert "order_by must be one of" in bad_order["detail"]
    assert "resource_types must be" in bad_types["detail"]


def test_trash_restore_and_empty():
    calls = []

    def handler(req):
        calls.append((req.method, req.url.path))
        if req.url.path.endswith("/restore"):
            return httpx.Response(200, json={"success": True, "message": "Item restored successfully"})
        return httpx.Response(200, json={"success": True, "message": "Trash emptied successfully"})

    with TestClient(build_app(_cfg(), transport=httpx.MockTransport(handler))) as client:
        restored = json.loads(_call(client, "oxicloud_trash_item_restore",
                                    {"trash_id": "7e57d004-2b97-0e7a-b45f-1234567890ab"}))
        emptied = json.loads(_call(client, "oxicloud_trash_empty", {}))
        bad = json.loads(_call(client, "oxicloud_trash_item_restore", {"trash_id": "junk"}, error=True))
    assert calls == [("POST", "/api/trash/7e57d004-2b97-0e7a-b45f-1234567890ab/restore"), ("DELETE", "/api/trash/empty")]
    assert restored == {"restored": True, "id": "7e57d004-2b97-0e7a-b45f-1234567890ab",
                        "result": {"success": True, "message": "Item restored successfully"}, "ok": True}
    assert emptied["emptied"] is True
    assert "trash_id" in bad["detail"]


def test_per_user_credentials_isolation():
    seen = []

    def handler(req):
        seen.append(req.headers["authorization"])
        return httpx.Response(200, json=[])

    with TestClient(build_app(_cfg(), transport=httpx.MockTransport(handler))) as client:
        _call(client, "oxicloud_shares_list", {}, ALICE)
        _call(client, "oxicloud_shares_list", {}, BOB)
    assert seen == ["Basic " + base64.b64encode(b"alice:appw-alice").decode(),
                    "Basic " + base64.b64encode(b"bob:appw-bob").decode()]


def test_upstream_error_mapping():
    def handler(req):
        if req.method == "GET":
            return httpx.Response(500, json={"error": "internal_error"})
        return httpx.Response(404, json={"error": "not_found"})

    with TestClient(build_app(_cfg(), transport=httpx.MockTransport(handler))) as client:
        shares_error = json.loads(_call(client, "oxicloud_shares_list", {}, error=True))
        restore_error = json.loads(_call(client, "oxicloud_trash_item_restore",
                                         {"trash_id": "7e57d004-2b97-0e7a-b45f-1234567890ab"}, error=True))
    assert shares_error["error"] == "upstream_error" and shares_error["status"] == 500
    assert restore_error["error"] == "not_found" and restore_error["status"] == 404


def test_read_scope_key_cannot_call_share_create():
    from ilnmors_mcp.access_keys import MemoryAccessKeyStore
    from test_access_keys import _issue_into
    import asyncio

    def handler(req):
        # Only the read call may reach upstream; the write must be refused before it.
        assert req.method == "GET" and req.url.path == "/api/shares", (req.method, req.url.path)
        return httpx.Response(200, json=[])

    store = MemoryAccessKeyStore()
    key, record = _issue_into(store, owner="alice@example.internal", role="user", kind="personal",
                              domains=("pim",), scopes=("read",))
    asyncio.run(store.create(record))
    cfg = AppConfig(
        server=ServerConfig(auth_token=AUTH, require_user_header=True),
        users={"alice@example.internal": {"oxicloud": {"username": "alice", "app_password": "appw-alice"}}},
        services={"oxicloud": {"base_url": "http://oxi.test"}},
    )
    with TestClient(build_app(cfg, transport=httpx.MockTransport(handler), access_key_store=store)) as client:
        text = json.loads(_call(client, "oxicloud_share_create", {"item_id": "f", "item_type": "file"},
                                {"Authorization": f"Bearer {key}"}, error=True))
        read_ok = json.loads(_call(client, "oxicloud_shares_list", {}, {"Authorization": f"Bearer {key}"}))
    assert text["error"] == "forbidden"
    assert read_ok["count"] == 0
