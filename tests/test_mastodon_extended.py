"""Extended Mastodon coverage: media upload via transfer route, media/poll statuses,
notifications, thread context, account lookup/search/statuses, follows, relationships."""

from __future__ import annotations

import asyncio
import json
from typing import Any
from urllib.parse import parse_qs, quote

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.access_keys import MemoryAccessKeyStore
from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app
from test_access_keys import _issue_into

AUTH = "mastodon-extended-token"
IL = {"Authorization": f"Bearer {AUTH}", "X-OpenWebUI-User-Email": "il@example.internal", "X-OpenWebUI-User-Role": "admin"}
ALICE = {"Authorization": f"Bearer {AUTH}", "X-OpenWebUI-User-Email": "alice@example.internal", "X-OpenWebUI-User-Role": "user"}
BOB = {"Authorization": f"Bearer {AUTH}", "X-OpenWebUI-User-Email": "bob@example.internal", "X-OpenWebUI-User-Role": "user"}


def _config() -> AppConfig:
    return AppConfig(
        server=ServerConfig(auth_token=AUTH, require_user_header=True, default_role="user"),
        users={
            "il@example.internal": {"mastodon": {"token": "il-mastodon-token"}},
            "alice@example.internal": {"mastodon": {"token": "alice-mastodon-token"}},
            "bob@example.internal": {},
        },
        services={"mastodon": {"base_url": "http://mastodon.test"}},
    )


def _result(client: TestClient, name: str, arguments: dict[str, Any], headers=IL) -> dict[str, Any]:
    response = client.post(
        "/mcp/home",
        headers={**headers, "Accept": "application/json, text/event-stream", "Content-Type": "application/json"},
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": name, "arguments": arguments}},
    )
    assert response.status_code == 200, response.text
    return response.json()["result"]


def _call(client: TestClient, name: str, arguments: dict[str, Any], headers=IL) -> str:
    return _result(client, name, arguments, headers)["content"][0]["text"]


def _json(client: TestClient, name: str, arguments: dict[str, Any], headers=IL) -> dict[str, Any]:
    payload = json.loads(_call(client, name, arguments, headers))
    assert payload.pop("ok") is True, payload
    return payload


def _parse_form(content: bytes) -> dict[str, list[str]]:
    return parse_qs(content.decode())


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


def _bearer(key: str) -> dict[str, str]:
    return {"Authorization": f"Bearer {key}"}


def test_media_upload_through_transfer_route_polls_until_processed() -> None:
    store = MemoryAccessKeyStore()
    keys: dict[str, str] = {}
    for name, scopes in [("writer", ("read", "write")), ("reader", ("read",))]:
        key, record = _issue_into(store, owner="alice@test", role="user", kind="personal", domains=("home",), scopes=scopes)
        asyncio.run(store.create(record))
        keys[name] = key

    polls: list[int] = []

    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "POST" and request.url.path == "/api/v2/media":
            assert request.headers["Authorization"] == "Bearer alice-mastodon-token"
            fields = _parse_multipart(request.content, request.headers["content-type"])
            assert fields["file"] == {"filename": "sunset 데이터.jpg", "content_type": "image/jpeg", "body": b"jpeg-bytes"}
            assert fields["description"] == "Golden hour over the harbor"
            assert fields["focus"] == "0.5,-0.3"
            return httpx.Response(202, json={"id": "m1", "type": "image", "url": None, "preview_url": "p1"})
        if request.method == "GET" and request.url.path == "/api/v1/media/m1":
            polls.append(1)
            if len(polls) < 2:
                return httpx.Response(206, json={"id": "m1", "type": "image", "url": None})
            return httpx.Response(200, json={"id": "m1", "type": "image", "url": "u1", "preview_url": "p1"})
        return httpx.Response(404)

    config = AppConfig(
        server=ServerConfig(auth_token=AUTH, require_user_header=True, default_role="user"),
        users={"alice@test": {"mastodon": {"token": "alice-mastodon-token"}}},
        services={"mastodon": {"base_url": "http://mastodon.test"}},
    )
    with TestClient(build_app(config, transport=httpx.MockTransport(handler), access_key_store=store)) as client:
        upload = client.put(
            "/mcp/home/transfer/mastodon/media",
            params={"description": "Golden hour over the harbor", "focus": " 0.5 , -0.3 "},
            headers={**_bearer(keys["writer"]), "Content-Type": "image/jpeg",
                     "X-File-Name": quote("sunset 데이터.jpg", safe="")},
            content=b"jpeg-bytes",
        )
        assert upload.status_code == 200, upload.text
        assert upload.json() == {
            "ok": True, "id": "m1", "type": "image", "url": "u1", "preview_url": "p1",
            "processed": True, "bytes": 10, "filename": "sunset 데이터.jpg",
        }
        assert len(polls) == 2

        reader = _bearer(keys["reader"])
        denied = client.put("/mcp/home/transfer/mastodon/media", headers={**reader, "Content-Type": "image/jpeg"}, content=b"x")
        assert denied.status_code == 403 and denied.json()["error"] == "forbidden"
        bad_focus = client.put("/mcp/home/transfer/mastodon/media", params={"focus": "9,9"},
                               headers={**_bearer(keys["writer"]), "Content-Type": "image/jpeg"}, content=b"x")
        assert bad_focus.status_code == 400 and bad_focus.json()["error"] == "invalid_params"

        write_tool = _call(client, "mastodon_status_create", {"status": "hi"}, {**IL, **reader})
        assert "scopes do not permit" in write_tool


def test_media_upload_synchronous_and_upstream_errors() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "POST" and request.url.path == "/api/v2/media":
            assert request.headers["Authorization"] == "Bearer il-mastodon-token"
            fields = _parse_multipart(request.content, request.headers["content-type"])
            if fields["file"]["content_type"] != "image/png":
                return httpx.Response(422, json={"error": "Validation failed: File content type is invalid"})
            assert "description" not in fields and "focus" not in fields
            return httpx.Response(200, json={"id": "m2", "type": "image", "url": "u2"})
        return httpx.Response(404)

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        ok = client.put("/mcp/home/transfer/mastodon/media", headers={**IL, "Content-Type": "image/png"}, content=b"png")
        assert ok.status_code == 200, ok.text
        assert ok.json() == {"ok": True, "id": "m2", "type": "image", "url": "u2", "preview_url": None,
                             "processed": True, "bytes": 3, "filename": ""}

        rejected = client.put("/mcp/home/transfer/mastodon/media", headers={**IL, "Content-Type": "image/gif"}, content=b"x")
        assert rejected.status_code == 400 and rejected.json()["error"] == "invalid_params"

        no_creds = client.put("/mcp/home/transfer/mastodon/media", headers={**BOB, "Content-Type": "image/png"}, content=b"x")
        assert no_creds.status_code == 403 and no_creds.json()["error"] == "forbidden"


def test_transfer_info_reports_media_endpoint() -> None:
    with TestClient(build_app(_config(), transport=httpx.MockTransport(lambda r: httpx.Response(404)))) as client:
        info = json.loads(_call(client, "mastodon_media_transfer_info_get", {}))
    assert info["endpoint"] == "/mcp/home/transfer/mastodon/media"
    assert sorted(info["required_params"]) == ["description", "focus"]
    assert info["params"]["description"].startswith("optional")
    assert info["upload"]["available"] is True and info["upload"]["max_upload_bytes"] > 0
    assert info["download"]["available"] is False
    assert "--service mastodon" in info["agent_client"] and "--kind media" in info["agent_client"]


def test_status_create_with_media_ids_and_poll() -> None:
    bodies: list[dict[str, list[str]]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "POST" and request.url.path == "/api/v1/statuses":
            bodies.append(_parse_form(request.content))
            if bodies[-1].get("media_ids[]") == ["m1"]:
                return httpx.Response(422, json={"error": "Validation failed: Media not ready"})
            return httpx.Response(200, json={"id": "s1", "created_at": "t", "visibility": "public",
                                             "account": {"acct": "il"}, "content": "<p>hi</p>", "media_attachments": [{}]})
        return httpx.Response(404)

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        media = _json(client, "mastodon_status_create", {"status": "", "media_ids": "m1, m2"})
        poll = _json(client, "mastodon_status_create", {
            "status": "Lunch?", "poll_options": "kimchi\ncoffee", "poll_expires_in": 3600, "poll_multiple": True})
        assert "HTTP 422: Validation failed: Media not ready" in _call(
            client, "mastodon_status_create", {"status": "x", "media_ids": "m1"})
        both = _call(client, "mastodon_status_create", {"status": "x", "media_ids": "m1", "poll_options": "a,b"})
        no_text = _call(client, "mastodon_status_create", {"status": " "})
        one_option = _call(client, "mastodon_status_create", {"status": "x", "poll_options": "only"})
        five_options = _call(client, "mastodon_status_create", {"status": "x", "poll_options": "a,b,c,d,e"})
        bad_expires = _call(client, "mastodon_status_create", {"status": "x", "poll_options": "a,b", "poll_expires_in": 10})

    assert media == {"id": "s1", "status": {"id": "s1", "created_at": "t", "edited_at": None, "visibility": "public",
                                            "account": "il", "content": "hi", "spoiler_text": None, "url": None,
                                            "favourited": None, "bookmarked": None, "media_count": 1}}
    assert bodies[0] == {"media_ids[]": ["m1", "m2"]}
    assert bodies[1] == {"status": ["Lunch?"], "poll[options][]": ["kimchi", "coffee"],
                         "poll[expires_in]": ["3600"], "poll[multiple]": ["true"]}
    assert "cannot be combined" in both
    assert "status is required unless media_ids are attached" in no_text
    assert "at least 2 options" in one_option
    assert "at most 4 options" in five_options
    assert "between 300 and 2592000 seconds" in bad_expires


def test_status_edit_with_media_ids() -> None:
    puts: list[dict[str, list[str]]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "PUT" and request.url.path == "/api/v1/statuses/s9":
            puts.append(_parse_form(request.content))
            return httpx.Response(200, json={"id": "s9", "account": {"acct": "il"}, "content": "<p>edited</p>"})
        return httpx.Response(404)

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        edited = _json(client, "mastodon_status_update", {"status_id": "s9", "status": "edited", "media_ids": "m7"})
        missing = _call(client, "mastodon_status_update", {"status_id": "", "status": "x"})

    assert edited["id"] == "s9"
    assert puts == [{"status": ["edited"], "media_ids[]": ["m7"]}]
    assert "status_id is required" in missing


def test_notifications_list_pages_and_filters() -> None:
    requests: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        requests.append(request)
        assert request.headers["Authorization"] == "Bearer il-mastodon-token"
        return httpx.Response(
            200,
            json=[
                {"id": "n1", "type": "mention", "created_at": "t1", "account": {"acct": "zsc"},
                 "status": {"id": "s1", "content": "<p>sup!</p>"}},
                {"id": "n0", "type": "favourite", "created_at": "t0", "account": {"acct": "dev"}},
            ],
            headers={"Link": '<http://mastodon.test/api/v1/notifications?max_id=n0>; rel="next", '
                             '<http://mastodon.test/api/v1/notifications?min_id=n1>; rel="prev"'},
        )

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        page = _json(client, "mastodon_notifications_list", {
            "limit": 2, "types": "mention,favourite", "exclude_types": "poll", "account_id": "7"})
        bad_cursor = _call(client, "mastodon_notifications_list", {"max_id": "x" * 200})

    assert page["count"] == 2
    assert page["notifications"][0] == {"id": "n1", "type": "mention", "created_at": "t1", "account": "zsc",
                                        "status_id": "s1", "status_content": "sup!"}
    assert page["notifications"][1] == {"id": "n0", "type": "favourite", "created_at": "t0", "account": "dev"}
    assert page["next_max_id"] == "n0" and page["prev_min_id"] == "n1"
    sent = requests[0].url.params
    assert sent.get("limit") == "2" and sent.get("account_id") == "7"
    assert sent.get_list("types[]") == ["mention", "favourite"]
    assert sent.get_list("exclude_types[]") == ["poll"]
    assert "max_id must be at most 128 characters" in bad_cursor


def test_notification_dismiss_and_permissions() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "POST" and request.url.path == "/api/v1/notifications/n1/dismiss":
            assert request.headers["Authorization"] == "Bearer il-mastodon-token"
            return httpx.Response(200, json={})
        return httpx.Response(404, json={"error": "Record not found"})

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        dismissed = _json(client, "mastodon_notification_dismiss", {"notification_id": "n1"})
        missing = _call(client, "mastodon_notification_dismiss", {"notification_id": ""})
        bob = _call(client, "mastodon_notification_dismiss", {"notification_id": "n1"}, BOB)
        gone = _call(client, "mastodon_notification_dismiss", {"notification_id": "n2"})

    assert dismissed == {"id": "n1", "dismissed": True}
    assert "notification_id is required" in missing
    assert "Mastodon is not configured for user bob@example.internal." in bob
    assert "HTTP 404: Record not found" in gone


def test_status_context_get_bounded() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "GET" and request.url.path == "/api/v1/statuses/s1/context":
            return httpx.Response(200, json={
                "ancestors": [{"id": "a1", "account": {"acct": "il"}, "content": "<p>up</p>"},
                              {"id": "a2", "account": {"acct": "il"}, "content": "<p>up2</p>"}],
                "descendants": [{"id": "d1", "account": {"acct": "dev"}, "content": "<p>down</p>"}],
            })
        return httpx.Response(404, json={"error": "Record not found"})

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        page = _json(client, "mastodon_status_context_get", {"status_id": "s1", "limit": 1})
        missing = _call(client, "mastodon_status_context_get", {"status_id": "gone"})

    assert page["ancestors"] == [{"id": "a1", "created_at": None, "edited_at": None, "visibility": None,
                                  "account": "il", "content": "up", "spoiler_text": None, "url": None,
                                  "favourited": None, "bookmarked": None, "media_count": 0}]
    assert page["ancestors_total"] == 2 and page["descendants_total"] == 1
    assert page["truncated"] is True
    assert '"error": "not_found"' in missing and '"status": 404' in missing


def test_account_lookup_search_and_statuses() -> None:
    requests: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        requests.append(request)
        if request.url.path == "/api/v1/accounts/lookup":
            if request.url.params["acct"] != "zsc@remote.social":
                return httpx.Response(404, json={"error": "Record not found"})
            return httpx.Response(200, json={"id": "7", "acct": "zsc@remote.social", "display_name": "Z",
                                             "note": "<p>bio</p>", "url": "u", "followers_count": 5})
        if request.url.path == "/api/v1/accounts/search":
            return httpx.Response(200, json=[
                {"id": "7", "acct": "zsc", "display_name": "Z", "note": "", "url": "u"},
                {"id": "8", "acct": "zsc@remote.social", "display_name": "Z2", "note": "", "url": "u"},
                {"id": "9", "acct": "zsc@third.social", "display_name": "Z3", "note": "", "url": "u"},
            ])
        if request.url.path == "/api/v1/accounts/7/statuses":
            return httpx.Response(
                200,
                json=[{"id": "s2", "account": {"acct": "zsc"}, "content": "<p>post</p>"}],
                headers={"Link": '<http://mastodon.test/api/v1/accounts/7/statuses?max_id=s1>; rel="next"'},
            )
        return httpx.Response(404, json={"error": "Record not found"})

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        lookup = _json(client, "mastodon_account_get", {"acct": "@zsc@remote.social"})
        search = _json(client, "mastodon_accounts_search", {"query": "zsc", "limit": 2, "resolve": True})
        statuses = _json(client, "mastodon_account_statuses_list", {
            "account_id": "7", "limit": 5, "max_id": "s9", "only_media": True, "tagged": "#mastodon"})
        empty_search = _call(client, "mastodon_accounts_search", {"query": " "})
        missing = _call(client, "mastodon_account_get", {"acct": "nobody-here"})

    assert lookup == {"id": "7", "acct": "zsc@remote.social", "display_name": "Z", "note": "bio", "url": "u",
                      "locked": None, "bot": None, "created_at": None, "followers_count": 5,
                      "following_count": None, "statuses_count": None}
    assert requests[0].url.params["acct"] == "zsc@remote.social"  # leading @ stripped by the tool
    assert search["count"] == 2 and search["has_more"] is True and search["next_offset"] == 2
    assert statuses["count"] == 1 and statuses["next_max_id"] == "s1"
    assert "query is required" in empty_search
    assert '"error": "not_found"' in missing and '"status": 404' in missing
    sent = requests[2].url.params
    assert sent.get("only_media") == "true" and sent.get("tagged") == "mastodon" and sent.get("max_id") == "s9"
    search_params = requests[1].url.params
    assert search_params.get("limit") == "3" and search_params.get("offset") == "0" and search_params.get("resolve") == "true"


def test_follow_unfollow_and_relationships() -> None:
    requests: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        requests.append(request)
        if request.method == "POST" and request.url.path == "/api/v1/accounts/7/follow":
            return httpx.Response(200, json={"id": "7", "following": True, "requested": False})
        if request.method == "POST" and request.url.path == "/api/v1/accounts/7/unfollow":
            return httpx.Response(200, json={"id": "7", "following": False, "requested": False})
        if request.method == "GET" and request.url.path == "/api/v1/accounts/relationships":
            return httpx.Response(200, json=[{"id": "7", "following": True}, {"id": "8", "following": False}])
        return httpx.Response(404)

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        follow = _json(client, "mastodon_account_follow", {"account_id": "7"})
        unfollow = _json(client, "mastodon_account_unfollow", {"account_id": "7"})
        rels = _json(client, "mastodon_relationships_list", {"account_ids": "7, 8"})
        empty = _call(client, "mastodon_relationships_list", {"account_ids": ""})
        bob = _call(client, "mastodon_account_follow", {"account_id": "7"}, BOB)

    assert follow == {"account_id": "7", "relationship": {"id": "7", "following": True, "requested": False}}
    assert unfollow["relationship"]["following"] is False
    assert rels["count"] == 2 and rels["relationships"][1]["id"] == "8"
    assert "account_ids is required" in empty
    assert "Mastodon is not configured for user bob@example.internal." in bob
    assert requests[2].url.params.get_list("id[]") == ["7", "8"]
