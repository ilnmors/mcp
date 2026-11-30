"""Mocked discovery and pagination coverage for Immich read tools."""

from __future__ import annotations

import json
from typing import Any

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app

AUTH = "immich-discovery-token"
IL = {"Authorization": f"Bearer {AUTH}", "X-OpenWebUI-User-Email": "il@example.internal", "X-OpenWebUI-User-Role": "admin"}
ALICE = {"Authorization": f"Bearer {AUTH}", "X-OpenWebUI-User-Email": "alice@example.internal", "X-OpenWebUI-User-Role": "user"}


def _config() -> AppConfig:
    return AppConfig(
        server=ServerConfig(auth_token=AUTH, require_user_header=True, default_role="user"),
        users={"il@example.internal": {"immich": {"api_key": "il-key"}}, "alice@example.internal": {"immich": {"api_key": "alice-key"}}},
        services={"immich": {"base_url": "http://immich.test"}},
    )


def _call(client: TestClient, name: str, arguments: dict[str, Any], headers=IL) -> str:
    response = client.post(
        "/mcp/knowledge",
        headers={**headers, "Accept": "application/json, text/event-stream", "Content-Type": "application/json"},
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": name, "arguments": arguments}},
    )
    assert response.status_code == 200, response.text
    return response.json()["result"]["content"][0]["text"]


def test_immich_search_pages_and_uses_each_users_key() -> None:
    calls: list[tuple[str, dict[str, Any]]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        body = json.loads(request.content)
        calls.append((request.headers.get("x-api-key", ""), body))
        page = body["page"]
        return httpx.Response(200, json={"assets": {"items": [{"id": f"a{page}", "originalFileName": f"{page}.jpg"}], "total": 2, "nextPage": None if page == 2 else 2}})

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        first = json.loads(_call(client, "immich_assets_search", {"query": "mountain", "page": 1, "size": 1}))
        second = json.loads(_call(client, "immich_assets_search", {"query": "mountain", "page": 2, "size": 1}, ALICE))
    assert first["assets"][0]["id"] == "a1" and first["has_more"] is True
    assert second["assets"][0]["id"] == "a2" and second["has_more"] is False
    assert calls == [("il-key", {"query": "mountain", "page": 1, "size": 1}), ("alice-key", {"query": "mountain", "page": 2, "size": 1})]


def test_album_tag_assets_send_ids_and_empty_pages_are_valid() -> None:
    calls: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        calls.append(json.loads(request.content))
        return httpx.Response(200, json={"assets": {"items": [], "total": 0, "nextCursor": None}})

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        album = json.loads(_call(client, "immich_album_assets_list", {"album_id": "alb", "size": 7}))
        tag = json.loads(_call(client, "immich_tag_assets_list", {"tag_id": "tag"}))
    assert album["returned"] == 0 and album["total"] == 0 and album["has_more"] is False
    assert tag["returned"] == 0
    assert calls == [
        {"size": 7, "filter": {"albumIds": {"any": ["alb"]}}},
        {"size": 50, "filter": {"tagIds": {"any": ["tag"]}}},
    ]


def test_album_and_tag_asset_search_continue_with_v3_cursors() -> None:
    calls: list[dict[str, Any]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        body = json.loads(request.content)
        calls.append(body)
        cursor = body.get("cursor")
        asset_id = "a2" if cursor else "a1"
        next_cursor = None if cursor else "cursor-2"
        return httpx.Response(200, json={"assets": {"items": [{"id": asset_id}], "total": 2, "nextCursor": next_cursor}})

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        album_first = json.loads(_call(client, "immich_album_assets_list", {"album_id": "alb", "size": 1}))
        album_next = json.loads(_call(client, "immich_album_assets_list", {"album_id": "alb", "size": 1, "cursor": album_first["next_cursor"]}))
        tag_first = json.loads(_call(client, "immich_tag_assets_list", {"tag_id": "tag", "size": 1}))
        tag_next = json.loads(_call(client, "immich_tag_assets_list", {"tag_id": "tag", "size": 1, "cursor": tag_first["next_cursor"]}))
    assert album_first["assets"][0]["id"] == "a1" and album_first["has_more"] is True
    assert album_next["assets"][0]["id"] == "a2" and album_next["has_more"] is False
    assert tag_first["assets"][0]["id"] == "a1" and tag_next["assets"][0]["id"] == "a2"
    assert calls == [
        {"size": 1, "filter": {"albumIds": {"any": ["alb"]}}},
        {"size": 1, "filter": {"albumIds": {"any": ["alb"]}}, "cursor": "cursor-2"},
        {"size": 1, "filter": {"tagIds": {"any": ["tag"]}}},
        {"size": 1, "filter": {"tagIds": {"any": ["tag"]}}, "cursor": "cursor-2"},
    ]


def test_immich_bad_response_is_reported_without_claiming_empty() -> None:
    def handler(_request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json={"assets": {"items": "not-a-list"}})

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        result = _call(client, "immich_assets_search", {"query": "x"})
    assert "Error searching Immich" in result
    assert "unexpected Immich search response shape" in result


def test_immich_people_tags_and_timeline_discovery() -> None:
    calls: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        calls.append(request)
        if request.url.path == "/api/people":
            return httpx.Response(200, json={"people": [{"id": "p1", "name": "Ada"}], "total": 2, "hidden": 0, "hasNextPage": True})
        if request.url.path == "/api/people/p1":
            return httpx.Response(200, json={"id": "p1", "name": "Ada"})
        if request.url.path == "/api/tags":
            return httpx.Response(200, json=[{"id": "t1", "name": "trip"}])
        if request.url.path == "/api/timeline/buckets":
            return httpx.Response(200, json=[{"timeBucket": "2024-01-01", "count": 1}])
        return httpx.Response(200, json={
            "id": ["a1", "a2"],
            "ownerId": ["owner-1", "owner-2"],
            "fileCreatedAt": ["2024-01-01T00:00:00.000Z", "2024-01-02T00:00:00.000Z"],
            "createdAt": ["2024-01-03T00:00:00.000Z", "2024-01-04T00:00:00.000Z"],
            "isImage": [True, False],
            "isFavorite": [False, True],
            "isTrashed": [False, False],
            "visibility": ["timeline", "timeline"],
            "city": ["Seoul", None],
            "country": ["Korea", "Korea"],
        })

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        people = json.loads(_call(client, "immich_people_list", {"name": "Ada", "page": 1}))
        assert people["has_more"] is True and people["next_page"] == 2
        assert "Ada" in _call(client, "immich_person_get", {"person_id": "p1"})
        assert "trip" in _call(client, "immich_tags_list", {})
        assert "2024-01-01" in _call(client, "immich_timeline_buckets_list", {})
        bucket = json.loads(_call(client, "immich_timeline_bucket_get", {"time_bucket": "2024-01-01"}))
        assert [asset["id"] for asset in bucket["assets"]] == ["a1", "a2"]
        assert bucket["assets"][1]["type"] == "VIDEO"
        assert bucket["assets"][0]["city"] == "Seoul"
    assert len(calls) == 5
    assert "name=Ada" in str(calls[0].url)
    assert "timeBucket=2024-01-01" in str(calls[-1].url)


def test_immich_tags_and_timeline_local_offset_pages() -> None:
    calls: list[httpx.Request] = []
    tag_data = [{"id": f"t{i}", "name": f"tag-{i}"} for i in range(3)]
    bucket_data = [{"timeBucket": f"2024-0{i}-01", "count": i} for i in range(1, 4)]

    def handler(request: httpx.Request) -> httpx.Response:
        calls.append(request)
        if request.url.path == "/api/tags":
            return httpx.Response(200, json=tag_data)
        if request.url.path == "/api/timeline/buckets":
            return httpx.Response(200, json=bucket_data)
        return httpx.Response(200, json={
            "id": ["a1", "a2", "a3"],
            "ownerId": ["u", "u", "u"],
            "fileCreatedAt": ["d1", "d2", "d3"],
            "createdAt": ["c1", "c2", "c3"],
            "isImage": [True, True, False],
            "isFavorite": [False, True, False],
            "isTrashed": [False, False, False],
            "visibility": ["timeline", "timeline", "timeline"],
        })

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        tags1 = json.loads(_call(client, "immich_tags_list", {"limit": 2, "offset": 0}))
        tags2 = json.loads(_call(client, "immich_tags_list", {"limit": 2, "offset": tags1["next_offset"]}))
        buckets1 = json.loads(_call(client, "immich_timeline_buckets_list", {"limit": 2, "offset": 0}))
        buckets2 = json.loads(_call(client, "immich_timeline_buckets_list", {"limit": 2, "offset": buckets1["next_offset"]}))
        assets1 = json.loads(_call(client, "immich_timeline_bucket_get", {"time_bucket": "2024-01-01", "limit": 2, "offset": 0}))
        assets2 = json.loads(_call(client, "immich_timeline_bucket_get", {"time_bucket": "2024-01-01", "limit": 2, "offset": assets1["next_offset"]}))

    for first, second, key in (
        (tags1, tags2, "tags"),
        (buckets1, buckets2, "buckets"),
        (assets1, assets2, "assets"),
    ):
        assert first["count"] == 2 and first["total"] == 3
        assert first["has_more"] is True and first["next_offset"] == 2
        assert first["pagination_mode"] == "local"
        assert second["count"] == 1 and second["total"] == 3
        assert second["has_more"] is False and second["next_offset"] is None
        assert second["pagination_mode"] == "local"
        assert len(first[key]) == 2 and len(second[key]) == 1
    assert [item["id"] for item in assets1["assets"] + assets2["assets"]] == ["a1", "a2", "a3"]
    assert all("limit" not in request.url.params and "offset" not in request.url.params for request in calls)
