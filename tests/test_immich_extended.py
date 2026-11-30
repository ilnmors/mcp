"""Extended Immich coverage: people updates, shared links, thumbnail preview, raw transfers."""

from __future__ import annotations

import asyncio
import base64
import json
from typing import Any
from urllib.parse import quote

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.access_keys import MemoryAccessKeyStore
from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app
from test_access_keys import _issue_into

AUTH = "immich-extended-token"
IL = {"Authorization": f"Bearer {AUTH}", "X-OpenWebUI-User-Email": "il@example.internal", "X-OpenWebUI-User-Role": "admin"}
ALICE = {"Authorization": f"Bearer {AUTH}", "X-OpenWebUI-User-Email": "alice@example.internal", "X-OpenWebUI-User-Role": "user"}
BOB = {"Authorization": f"Bearer {AUTH}", "X-OpenWebUI-User-Email": "bob@example.internal", "X-OpenWebUI-User-Role": "user"}


def _config() -> AppConfig:
    return AppConfig(
        server=ServerConfig(auth_token=AUTH, require_user_header=True, default_role="user"),
        users={
            "il@example.internal": {"immich": {"api_key": "il-key"}},
            "alice@example.internal": {"immich": {"api_key": "alice-key"}},
            "bob@example.internal": {},
        },
        services={"immich": {"base_url": "http://immich.test"}},
    )


def _result(client: TestClient, name: str, arguments: dict[str, Any], headers=IL) -> dict[str, Any]:
    response = client.post(
        "/mcp/knowledge",
        headers={**headers, "Accept": "application/json, text/event-stream", "Content-Type": "application/json"},
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": name, "arguments": arguments}},
    )
    assert response.status_code == 200, response.text
    return response.json()["result"]


def _call(client: TestClient, name: str, arguments: dict[str, Any], headers=IL) -> str:
    return _result(client, name, arguments, headers)["content"][0]["text"]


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


def test_person_update_merge_and_validation() -> None:
    calls: list[tuple[str, str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        payload = json.loads(request.content) if request.content else None
        calls.append((request.method, request.url.path, payload))
        if request.method == "PUT" and request.url.path == "/api/people/p1":
            return httpx.Response(200, json={"id": "p1", **payload})
        if request.method == "POST" and request.url.path == "/api/people/p1/merge":
            return httpx.Response(200, json=[{"id": "p2", "success": True}, {"id": "p3", "success": False, "error": "no_faces"}])
        return httpx.Response(404)

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        updated = json.loads(_call(client, "immich_person_update", {"person_id": "p1", "name": "Ada Lovelace", "birth_date": "1990-01-31", "is_hidden": True}))
        cleared = json.loads(_call(client, "immich_person_update", {"person_id": "p1", "clear_birth_date": True}))
        merge = json.loads(_call(client, "immich_person_merge", {"person_id": "p1", "merge_ids": ["p2", "p3"]}))
        empty = _call(client, "immich_person_update", {"person_id": "p1"})
        bad_date = _call(client, "immich_person_update", {"person_id": "p1", "birth_date": "31/01/1990"})
        not_configured = _call(client, "immich_person_update", {"person_id": "p1", "name": "X"}, BOB)

    assert updated["updated"] is True and updated["person"]["name"] == "Ada Lovelace"
    assert updated["person"]["is_hidden"] is True and updated["person"]["birth_date"] == "1990-01-31"
    assert cleared["person"]["birth_date"] is None
    assert (merge["person_id"], merge["requested"], merge["succeeded"]) == ("p1", 2, 1)
    assert merge["results"] == [
        {"id": "p2", "success": True, "error": None}, {"id": "p3", "success": False, "error": "no_faces"}]
    assert "Provide at least one field to update." in empty
    assert "must be a date like 1990-01-31." in bad_date
    assert "Immich is not configured for user bob@example.internal." in not_configured
    assert calls == [
        ("PUT", "/api/people/p1", {"name": "Ada Lovelace", "birthDate": "1990-01-31", "isHidden": True}),
        ("PUT", "/api/people/p1", {"birthDate": None}),
        ("POST", "/api/people/p1/merge", {"ids": ["p2", "p3"]}),
    ]


def test_shared_links_list_pages_and_filters() -> None:
    requests: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        requests.append(request)
        links = [
            {"id": f"l{i}", "type": "ALBUM", "description": None, "expiresAt": None, "createdAt": f"2026-01-0{i + 1}T00:00:00.000Z",
             "allowDownload": True, "allowUpload": False, "album": {"id": f"alb{i}"}, "assets": [{"id": "a1"}, {"id": "a2"}], "key": f"key-{i}"}
            for i in range(3)
        ]
        return httpx.Response(200, json=links)

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        first = json.loads(_call(client, "immich_shared_links_list", {"limit": 2, "offset": 0, "album_id": "alb1"}))
        second = json.loads(_call(client, "immich_shared_links_list", {"limit": 2, "offset": first["next_offset"]}))

    assert first["count"] == 2 and first["total"] == 3 and first["has_more"] is True and first["next_offset"] == 2
    assert first["pagination_mode"] == "local"
    assert first["links"][0] == {"id": "l0", "type": "ALBUM", "description": None, "expires_at": None,
                                 "created_at": "2026-01-01T00:00:00.000Z", "allow_download": True,
                                 "allow_upload": False, "album_id": "alb0", "asset_count": 2, "key": "key-0"}
    assert second["count"] == 1 and second["has_more"] is False and second["next_offset"] is None
    assert "albumId=alb1" in str(requests[0].url)
    assert all(request.headers.get("x-api-key") == "il-key" for request in requests)


def test_shared_link_create_album_individual_and_delete() -> None:
    bodies: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "POST":
            bodies.append(json.loads(request.content))
            return httpx.Response(201, json={"id": "l9", "type": bodies[-1]["type"], "description": None,
                                             "expiresAt": bodies[-1].get("expiresAt"), "createdAt": "2026-11-30T00:00:00.000Z",
                                             "allowDownload": bodies[-1].get("allowDownload", True), "allowUpload": False,
                                             "album": {"id": "alb"} if bodies[-1]["type"] == "ALBUM" else None,
                                             "assets": [{"id": aid} for aid in bodies[-1].get("assetIds", [])], "key": "share-key"})
        return httpx.Response(204)

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        album = json.loads(_call(client, "immich_shared_link_create", {"link_type": "album", "album_id": "alb", "description": "Trip"}))
        individual = json.loads(_call(client, "immich_shared_link_create", {
            "link_type": "individual", "asset_ids": ["a1", "a2"], "expires_at": "2026-12-31T00:00:00Z",
            "password": "pw", "allow_download": False, "allow_upload": True}))
        deleted = json.loads(_call(client, "immich_shared_link_delete", {"link_id": "l9"}))
        bad_type = _call(client, "immich_shared_link_create", {"link_type": "assets"})
        missing_album = _call(client, "immich_shared_link_create", {"link_type": "album"})
        missing_assets = _call(client, "immich_shared_link_create", {"link_type": "individual"})
        wrong_pairing = _call(client, "immich_shared_link_create", {"link_type": "album", "album_id": "alb", "asset_ids": ["a1"]})

    assert bodies[0] == {"type": "ALBUM", "albumId": "alb", "description": "Trip", "allowDownload": True}
    assert bodies[1] == {"type": "INDIVIDUAL", "assetIds": ["a1", "a2"], "expiresAt": "2026-12-31T00:00:00Z",
                         "password": "pw", "allowDownload": False, "allowUpload": True}
    assert album["created"] is True and album["link"]["album_id"] == "alb" and album["link"]["asset_count"] == 0
    assert individual["link"]["asset_count"] == 2 and individual["link"]["allow_download"] is False
    assert individual["link"]["key"] == "share-key" and individual["link"]["expires_at"] == "2026-12-31T00:00:00Z"
    assert deleted["deleted"] is True and deleted["id"] == "l9"
    assert "link_type must be album or individual." in bad_type
    assert "album_id is required for link_type=album." in missing_album
    assert "asset_ids must contain at least one ID." in missing_assets
    assert "asset_ids is only used with link_type=individual." in wrong_pairing


def test_shared_link_upstream_error_is_sanitized() -> None:
    def handler(_request: httpx.Request) -> httpx.Response:
        return httpx.Response(401, json={"message": "Incorrect API key"})

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        text = _call(client, "immich_shared_link_create", {"link_type": "album", "album_id": "alb"})
    assert "upstream_unauthorized" in text and '"status": 401' in text
    assert "il-key" not in text and "Incorrect API key" not in text


def test_asset_upload_roundtrip_through_transfer_route() -> None:
    store = MemoryAccessKeyStore()
    keys: dict[str, str] = {}
    for name, owner, scopes in [("writer", "alice@test", ("read", "write")), ("reader", "alice@test", ("read",))]:
        key, record = _issue_into(store, owner=owner, role="user", kind="personal", domains=("knowledge",), scopes=scopes)
        asyncio.run(store.create(record))
        keys[name] = key

    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "POST" and request.url.path == "/api/assets":
            fields = _parse_multipart(request.content, request.headers["content-type"])
            assert request.headers["x-api-key"] == "alice-key"
            assert fields["fileCreatedAt"] == "2024-01-01T00:00:00.000Z"
            assert fields["fileModifiedAt"] == "2024-01-02T00:00:00.000Z"
            assert fields["assetData"] == {"filename": "beach 데이터.jpg", "content_type": "image/jpeg", "body": b"jpeg-bytes"}
            return httpx.Response(201, json={"id": "a1", "status": "created"})
        if request.method == "PUT" and request.url.path == "/api/albums/alb/assets":
            assert json.loads(request.content) == {"ids": ["a1"]}
            return httpx.Response(200, json=[{"id": "a1", "success": True}])
        if request.method == "GET" and request.url.path == "/api/assets/a1/original":
            return httpx.Response(200, content=b"original-bytes", headers={
                "Content-Type": "image/jpeg", "Content-Disposition": 'attachment; filename="IMG_1.jpg"', "ETag": '"e1"'})
        if request.method == "GET" and request.url.path == "/api/assets/a1/thumbnail":
            assert request.url.params["size"] == "preview"
            return httpx.Response(200, content=b"thumb-bytes", headers={"Content-Type": "image/jpeg"})
        return httpx.Response(404)

    config = AppConfig(
        server=ServerConfig(auth_token=AUTH, require_user_header=True, default_role="user"),
        users={"alice@test": {"immich": {"api_key": "alice-key"}}},
        services={"immich": {"base_url": "http://immich.test"}},
    )
    with TestClient(build_app(config, transport=httpx.MockTransport(handler), access_key_store=store)) as client:
        upload = client.put(
            "/mcp/knowledge/transfer/immich/asset",
            params={"fileCreatedAt": "2024-01-01T00:00:00.000Z", "fileModifiedAt": "2024-01-02T00:00:00.000Z",
                    "album_id": "alb", "deviceAssetId": "legacy-1", "deviceId": "old-client"},
            headers={**{"Authorization": f"Bearer {keys['writer']}"}, "Content-Type": "image/jpeg",
                     "X-File-Name": quote("beach 데이터.jpg", safe="")},
            content=b"jpeg-bytes",
        )
        assert upload.status_code == 200, upload.text
        assert upload.json() == {"ok": True, "id": "a1", "status": "created", "duplicate": False, "bytes": 10,
                                 "filename": "beach 데이터.jpg",
                                 "album": {"album_id": "alb", "requested": 1, "succeeded": 1,
                                           "results": [{"id": "a1", "success": True, "error": None}]}}

        reader = {"Authorization": f"Bearer {keys['reader']}"}
        denied = client.put("/mcp/knowledge/transfer/immich/asset", params={"fileCreatedAt": "2024-01-01T00:00:00.000Z",
                                                                            "fileModifiedAt": "2024-01-02T00:00:00.000Z"},
                            headers={**reader, "Content-Type": "image/jpeg"}, content=b"x")
        assert denied.status_code == 403 and denied.json()["error"] == "forbidden"

        original = client.get("/mcp/knowledge/transfer/immich/original", params={"asset_id": "a1"}, headers=reader)
        assert original.status_code == 200 and original.content == b"original-bytes"
        assert original.headers["content-type"] == "image/jpeg"
        assert original.headers["etag"] == '"e1"'
        assert "IMG_1.jpg" in original.headers["content-disposition"]

        thumbnail = client.get("/mcp/knowledge/transfer/immich/thumbnail", params={"asset_id": "a1", "size": "preview"}, headers=reader)
        assert thumbnail.status_code == 200 and thumbnail.content == b"thumb-bytes"

        write_tool = _call(client, "immich_person_update", {"person_id": "p1", "is_hidden": True},
                           {"Authorization": f"Bearer {keys['reader']}"})
        assert "scopes do not permit" in write_tool


def test_transfer_param_credential_and_upstream_errors() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "POST" and request.url.path == "/api/assets":
            return httpx.Response(400, json={"message": "bad date"})
        if request.url.path == "/api/assets/a1/original":
            return httpx.Response(404)
        return httpx.Response(404)

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        writer = {**IL, "Content-Type": "image/jpeg"}
        missing = client.put("/mcp/knowledge/transfer/immich/asset", params={"fileCreatedAt": "2024-01-01T00:00:00.000Z"},
                             headers=writer, content=b"x")
        assert missing.status_code == 400 and missing.json()["error"] == "invalid_params"
        bad_date = client.put("/mcp/knowledge/transfer/immich/asset", headers=writer, content=b"x")
        assert bad_date.status_code == 400 and bad_date.json()["error"] == "invalid_params"
        upstream_reject = client.put("/mcp/knowledge/transfer/immich/asset",
                                     params={"fileCreatedAt": "2024-01-01T00:00:00.000Z", "fileModifiedAt": "2024-01-01T00:00:00.000Z"},
                                     headers=writer, content=b"x")
        assert upstream_reject.status_code == 400 and upstream_reject.json()["error"] == "invalid_params"
        no_creds = client.get("/mcp/knowledge/transfer/immich/original", params={"asset_id": "a1"},
                              headers={"Authorization": f"Bearer {AUTH}", "X-OpenWebUI-User-Email": "bob@example.internal"})
        assert no_creds.status_code == 403 and no_creds.json()["error"] == "forbidden"
        not_found = client.get("/mcp/knowledge/transfer/immich/original", params={"asset_id": "a1"}, headers=IL)
        assert not_found.status_code == 404 and not_found.json() == {"ok": False, "error": "download_failed", "status": 404}
        bad_size = client.get("/mcp/knowledge/transfer/immich/thumbnail", params={"asset_id": "a1", "size": "original"}, headers=IL)
        assert bad_size.status_code == 400 and bad_size.json()["error"] == "invalid_params"


def test_preview_tool_returns_image_content_and_caps_size() -> None:
    big = b"j" * 300_001

    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/api/assets/small/thumbnail":
            assert request.url.params["size"] in ("thumbnail", "preview")
            return httpx.Response(200, content=b"small-jpeg", headers={"Content-Type": "image/jpeg"})
        if request.url.path == "/api/assets/big/thumbnail":
            return httpx.Response(200, content=big, headers={"Content-Type": "image/jpeg"})
        return httpx.Response(404)

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        image = _result(client, "immich_asset_preview_get", {"asset_id": "small"})
        assert image["content"][0]["type"] == "image"
        assert image["content"][0]["mimeType"] == "image/jpeg"
        assert base64.b64decode(image["content"][0]["data"]) == b"small-jpeg"

        preview = _result(client, "immich_asset_preview_get", {"asset_id": "small", "size": "preview"})
        assert preview["content"][0]["type"] == "image"

        too_large = _call(client, "immich_asset_preview_get", {"asset_id": "big"})
        assert "exceeds 300000 bytes" in too_large and "immich/thumbnail" in too_large
        missing = _call(client, "immich_asset_preview_get", {"asset_id": "gone"})
        assert "upstream returned HTTP 404." in missing
        bad_size = _call(client, "immich_asset_preview_get", {"asset_id": "small", "size": "fullsize"})
        assert "size must be thumbnail or preview." in bad_size


def test_transfer_info_tools_report_endpoints_and_params() -> None:
    with TestClient(build_app(_config(), transport=httpx.MockTransport(lambda r: httpx.Response(404)))) as client:
        asset = json.loads(_call(client, "immich_asset_transfer_info_get", {}))
        original = json.loads(_call(client, "immich_original_transfer_info_get", {}))
        thumbnail = json.loads(_call(client, "immich_thumbnail_transfer_info_get", {}))

    assert asset["endpoint"] == "/mcp/knowledge/transfer/immich/asset"
    assert asset["required_params"] == ["fileCreatedAt", "fileModifiedAt"]
    assert asset["upload"]["available"] is True and asset["upload"]["max_upload_bytes"] > 0
    assert asset["download"]["available"] is False
    assert "--service immich" in asset["agent_client"] and "--kind asset" in asset["agent_client"]
    assert original["endpoint"] == "/mcp/knowledge/transfer/immich/original"
    assert original["required_params"] == ["asset_id"]
    assert original["download"]["available"] is True and original["upload"]["available"] is False
    assert thumbnail["endpoint"] == "/mcp/knowledge/transfer/immich/thumbnail"
    assert thumbnail["required_params"] == ["asset_id"]
