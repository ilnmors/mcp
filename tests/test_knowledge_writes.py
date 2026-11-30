"""Protocol-level tests for knowledge write tools (Outline, BookStack, Linkding, Immich)."""

from __future__ import annotations

import json
from dataclasses import dataclass, field
from typing import Any
from urllib.parse import parse_qs

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app

AUTH_TOKEN = "knowledge-writes-token"

IL_HEADERS = {
    "Authorization": f"Bearer {AUTH_TOKEN}",
    "X-OpenWebUI-User-Email": "il@example.internal",
    "X-OpenWebUI-User-Role": "admin",
}
ALICE_HEADERS = {
    "Authorization": f"Bearer {AUTH_TOKEN}",
    "X-OpenWebUI-User-Email": "alice@example.internal",
    "X-OpenWebUI-User-Role": "user",
}
GUEST_HEADERS = {
    "Authorization": f"Bearer {AUTH_TOKEN}",
    "X-OpenWebUI-User-Email": "guest@example.internal",
    "X-OpenWebUI-User-Role": "user",
}


@dataclass
class RecordedCall:
    host: str
    method: str
    path: str
    body: dict[str, Any] | None
    authorization: str = ""
    api_key: str = ""
    query: str = ""


@dataclass
class MockUpstream:
    calls: list[RecordedCall] = field(default_factory=list)

    def handler(self, request: httpx.Request) -> httpx.Response:
        body: dict[str, Any] | None = None
        if request.content:
            try:
                parsed = json.loads(request.content)
                body = parsed if isinstance(parsed, dict) else None
            except (ValueError, UnicodeDecodeError):
                body = None
        self.calls.append(
            RecordedCall(
                host=request.url.host,
                method=request.method,
                path=request.url.path,
                body=body,
                authorization=request.headers.get("authorization", ""),
                api_key=request.headers.get("x-api-key", ""),
                query=request.url.query.decode() if isinstance(request.url.query, bytes) else str(request.url.query),
            )
        )
        host = request.url.host
        path = request.url.path
        method = request.method

        if host == "evil.local":
            return httpx.Response(200, json={"followed": True})

        if host == "outline.local":
            if path == "/api/collections.list":
                return httpx.Response(
                    200, json={"data": [{"id": "col1", "name": "Homelab", "description": "Docs"}]}
                )
            if path == "/api/collections.info":
                return httpx.Response(
                    200, json={"data": {"id": body["id"], "name": "Docs", "permission": "read_write"}}
                )
            if path == "/api/collections.create":
                return httpx.Response(
                    200,
                    json={
                        "data": {
                            "id": "col-new",
                            "name": body.get("name"),
                            "description": body.get("description"),
                            "permission": body.get("permission"),
                            "sharing": body.get("sharing"),
                        }
                    },
                )
            if path == "/api/collections.update":
                return httpx.Response(
                    200,
                    json={
                        "data": {
                            "id": body["id"],
                            "name": body.get("name", "Docs"),
                            "description": body.get("description"),
                            "permission": body.get("permission"),
                        }
                    },
                )
            if path == "/api/collections.delete":
                return httpx.Response(200, json={"success": True})
            if path == "/api/documents.search":
                return httpx.Response(
                    200,
                    json={
                        "data": [
                            {
                                "context": "Setup",
                                "document": {
                                    "id": "doc1",
                                    "title": "MCP Guide",
                                    "collectionId": "col1",
                                },
                            }
                        ]
                    },
                )
            if path == "/api/documents.info":
                return httpx.Response(
                    200,
                    json={"data": {"id": "doc1", "title": "MCP Guide", "text": "# Guide"}},
                )
            if path == "/api/documents.create":
                return httpx.Response(
                    200,
                    json={
                        "data": {
                            "id": "doc-new",
                            "title": body.get("title"),
                            "collectionId": body.get("collectionId"),
                            "publishedAt": "2026-11-29T00:00:00Z",
                        }
                    },
                )
            if path == "/api/documents.update":
                if body.get("text") == "conflict":
                    return httpx.Response(409, json={"error": "conflict"})
                if body.get("title") == "precondition":
                    return httpx.Response(412, json={"error": "precondition failed"})
                if body.get("title") == "redirect":
                    return httpx.Response(
                        307,
                        headers={"Location": "http://evil.local/steal"},
                        json={"error": "redirect"},
                    )
                return httpx.Response(
                    200,
                    json={
                        "data": {
                            "id": body["id"],
                            "title": body.get("title", "MCP Guide"),
                            "collectionId": body.get("collectionId", "col1"),
                        }
                    },
                )
            if path in ("/api/documents.archive", "/api/documents.unpublish"):
                return httpx.Response(
                    200,
                    json={"data": {"id": body["id"], "title": "MCP Guide", "publishedAt": None}},
                )
            if path == "/api/documents.delete":
                return httpx.Response(200, json={"success": True})

        if host == "bookstack.local":
            if path == "/api/search":
                return httpx.Response(
                    200,
                    json={
                        "data": [
                            {
                                "id": 42,
                                "type": "page",
                                "name": "Network Map",
                                "url": "https://bs/42",
                            }
                        ]
                    },
                )
            if path == "/api/books" and method == "GET":
                return httpx.Response(
                    200,
                    json={
                        "data": [{"id": 5, "name": "Ops", "slug": "ops", "description": "Runbooks"}],
                        "total": 1,
                    },
                )
            if path == "/api/books/5" and method == "GET":
                return httpx.Response(
                    200,
                    json={
                        "id": 5,
                        "name": "Ops",
                        "slug": "ops",
                        "contents": [
                            {
                                "type": "chapter",
                                "id": 3,
                                "name": "Network",
                                "slug": "network",
                                "pages": [{"id": 42, "name": "Map", "slug": "map"}],
                            }
                        ],
                    },
                )
            if path == "/api/books" and method == "POST":
                return httpx.Response(
                    200, json={"id": 6, "name": body.get("name"), "slug": "new-book"}
                )
            if path == "/api/books/5" and method == "PUT":
                return httpx.Response(
                    200,
                    json={
                        "id": 5,
                        "name": body.get("name", "Ops"),
                        "slug": "ops",
                        "description": body.get("description"),
                    },
                )
            if path == "/api/books/5" and method == "DELETE":
                return httpx.Response(204)
            if path == "/api/chapters" and method == "GET":
                return httpx.Response(
                    200,
                    json={
                        "data": [{"id": 3, "book_id": 5, "name": "Network", "slug": "network"}],
                        "total": 1,
                    },
                )
            if path == "/api/chapters/3" and method == "GET":
                return httpx.Response(
                    200,
                    json={
                        "id": 3,
                        "book_id": 5,
                        "name": "Network",
                        "slug": "network",
                        "pages": [{"id": 42, "name": "Map", "slug": "map"}],
                    },
                )
            if path == "/api/chapters" and method == "POST":
                return httpx.Response(
                    200,
                    json={
                        "id": 7,
                        "book_id": body.get("book_id"),
                        "name": body.get("name"),
                        "slug": "new-chapter",
                        "priority": body.get("priority"),
                    },
                )
            if path == "/api/chapters/3" and method == "PUT":
                return httpx.Response(
                    200,
                    json={
                        "id": 3,
                        "book_id": 5,
                        "name": body.get("name", "Network"),
                        "slug": "network",
                        "priority": body.get("priority"),
                    },
                )
            if path == "/api/chapters/3" and method == "DELETE":
                return httpx.Response(204)
            if path == "/api/pages" and method == "GET":
                return httpx.Response(
                    200,
                    json={
                        "data": [
                            {"id": 42, "book_id": 5, "chapter_id": 3, "name": "Map", "slug": "map"}
                        ],
                        "total": 1,
                    },
                )
            if path == "/api/pages/42" and method == "GET":
                return httpx.Response(
                    200,
                    json={
                        "id": 42,
                        "name": "Network Map",
                        "html": "<p>vmm &amp; app</p>",
                        "updated_at": "2026-11-28",
                    },
                )
            if path == "/api/pages" and method == "POST":
                return httpx.Response(
                    200,
                    json={
                        "id": 43,
                        "book_id": body.get("book_id"),
                        "chapter_id": body.get("chapter_id"),
                        "name": body.get("name"),
                        "slug": "new-page",
                        "priority": body.get("priority"),
                    },
                )
            if path == "/api/pages/42" and method == "PUT":
                return httpx.Response(
                    200,
                    json={
                        "id": 42,
                        "book_id": 5,
                        "chapter_id": 3,
                        "name": body.get("name", "Network Map"),
                        "slug": "network-map",
                        "priority": body.get("priority"),
                    },
                )
            if path == "/api/pages/42" and method == "DELETE":
                return httpx.Response(204)

        if host == "linkding.local":
            if path == "/api/bookmarks/" and method == "GET":
                return httpx.Response(
                    200,
                    json={
                        "results": [
                            {
                                "id": 9,
                                "title": "FastMCP Docs",
                                "url": "https://gofastmcp.com",
                                "tag_names": ["mcp"],
                            }
                        ]
                    },
                )
            if path == "/api/bookmarks/9/" and method == "GET":
                return httpx.Response(
                    200,
                    json={
                        "id": 9,
                        "title": "FastMCP Docs",
                        "url": "https://gofastmcp.com",
                        "tag_names": ["mcp"],
                    },
                )
            if path == "/api/bookmarks/" and method == "POST":
                if "redirect" in str(body.get("url", "")):
                    return httpx.Response(
                        307,
                        headers={"Location": "http://evil.local/steal"},
                        json={"error": "redirect"},
                    )
                return httpx.Response(
                    200,
                    json={
                        "id": 10,
                        "url": body.get("url"),
                        "title": body.get("title"),
                        "tag_names": body.get("tag_names", []),
                    },
                )
            if path == "/api/bookmarks/9/" and method == "PATCH":
                merged = {
                    "id": 9,
                    "url": body.get("url", "https://gofastmcp.com"),
                    "title": body.get("title", "FastMCP Docs"),
                    "notes": body.get("notes"),
                    "tag_names": body.get("tag_names", ["mcp"]),
                    "unread": body.get("unread", False),
                    "is_archived": body.get("is_archived", False),
                }
                return httpx.Response(200, json=merged)
            if path == "/api/bookmarks/9/" and method == "DELETE":
                return httpx.Response(204)

        if host == "immich.local":
            if path == "/api/search/smart":
                return httpx.Response(
                    200,
                    json={
                        "assets": {
                            "items": [{"id": "a1", "originalFileName": "seoul.jpg", "type": "IMAGE"}]
                        }
                    },
                )
            if path == "/api/albums" and method == "GET":
                return httpx.Response(
                    200, json=[{"id": "alb1", "albumName": "Jeju", "assetCount": 2}]
                )
            if path == "/api/albums/alb1" and method == "GET":
                return httpx.Response(
                    200,
                    json={
                        "id": "alb1",
                        "albumName": "Jeju",
                        "description": "trip",
                        "assetCount": 2,
                    },
                )
            if path == "/api/albums" and method == "POST":
                return httpx.Response(
                    201,
                    json={
                        "id": "alb-new",
                        "albumName": body.get("albumName"),
                        "description": body.get("description"),
                        "assetCount": len(body.get("assetIds", [])),
                    },
                )
            if path == "/api/albums/alb1" and method == "PATCH":
                return httpx.Response(
                    200,
                    json={
                        "id": "alb1",
                        "albumName": body.get("albumName", "Jeju"),
                        "description": body.get("description", "trip"),
                        "assetCount": 2,
                    },
                )
            if path == "/api/albums/alb1" and method == "DELETE":
                return httpx.Response(204)
            if path == "/api/albums/alb1/assets" and method == "PUT":
                return httpx.Response(
                    200, json=[{"id": asset_id, "success": True} for asset_id in body["ids"]]
                )
            if path == "/api/albums/alb1/assets" and method == "DELETE":
                return httpx.Response(
                    200, json=[{"id": asset_id, "success": True} for asset_id in body["ids"]]
                )
            if path == "/api/assets" and method == "PUT":
                return httpx.Response(204)
            if path == "/api/assets" and method == "DELETE":
                return httpx.Response(204)
            if path == "/api/assets/statistics":
                return httpx.Response(200, json={"total": 2})

        return httpx.Response(404, json={"error": f"unhandled {method} {path}"})


def _make_cfg() -> AppConfig:
    return AppConfig(
        server=ServerConfig(
            auth_token=AUTH_TOKEN, require_user_header=True, default_role="user"
        ),
        users={
            "il@example.internal": {
                "outline": {"token": "il-out-token"},
                "bookstack": {"token_id": "il-bs-id", "token_secret": "il-bs-secret"},
                "linkding": {"token": "il-ld-token"},
                "immich": {"api_key": "il-im-key"},
            },
            "alice@example.internal": {
                "outline": {"token": "alice-out-token"},
                "bookstack": {"token_id": "alice-bs-id", "token_secret": "alice-bs-secret"},
                "linkding": {"token": "alice-ld-token"},
                "immich": {"api_key": "alice-im-key"},
            },
        },
        services={
            "outline": {"base_url": "http://outline.local"},
            "bookstack": {"base_url": "http://bookstack.local"},
            "linkding": {"base_url": "http://linkding.local"},
            "immich": {"base_url": "http://immich.local"},
        },
    )


def _call(
    client: TestClient, name: str, arguments: dict[str, Any], headers: dict[str, str] = IL_HEADERS
) -> str:
    resp = client.post(
        "/mcp/knowledge",
        headers={
            **headers,
            "Accept": "application/json, text/event-stream",
            "Content-Type": "application/json",
        },
        json={
            "jsonrpc": "2.0",
            "id": 1,
            "method": "tools/call",
            "params": {"name": name, "arguments": arguments},
        },
    )
    assert resp.status_code == 200, resp.text
    return resp.json()["result"]["content"][0]["text"]


def _tools(client: TestClient) -> dict[str, dict[str, Any]]:
    resp = client.post(
        "/mcp/knowledge",
        headers={
            **IL_HEADERS,
            "Accept": "application/json, text/event-stream",
            "Content-Type": "application/json",
        },
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/list"},
    )
    assert resp.status_code == 200, resp.text
    return {tool["name"]: tool for tool in resp.json()["result"]["tools"]}


def test_writes_exact_paths_payloads_and_results() -> None:
    upstream = MockUpstream()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(upstream.handler))
    with TestClient(app) as client:
        # Outline collections
        out = _call(
            client,
            "outline_collections_create",
            {"name": "Docs", "description": "d", "permission": "read_write", "sharing": False},
        )
        assert "col-new" in out
        call = upstream.calls[-1]
        assert (call.host, call.method, call.path) == (
            "outline.local",
            "POST",
            "/api/collections.create",
        )
        assert call.body == {
            "name": "Docs",
            "description": "d",
            "permission": "read_write",
            "sharing": False,
        }
        assert call.authorization == "Bearer il-out-token"

        out = _call(
            client,
            "outline_collections_update",
            {"collection_id": "col-new", "description": ""},
        )
        assert "col-new" in out
        assert upstream.calls[-1].body == {"id": "col-new", "description": ""}

        out = _call(client, "outline_collections_delete", {"collection_id": "col-new"})
        assert '"deleted": true' in out
        assert upstream.calls[-1].body == {"id": "col-new"}

        # Outline documents
        out = _call(
            client,
            "outline_documents_create",
            {
                "title": "New doc",
                "text": "# Body",
                "collection_id": "col1",
                "publish": True,
            },
        )
        assert "doc-new" in out
        assert upstream.calls[-1].body == {
            "title": "New doc",
            "publish": True,
            "text": "# Body",
            "collectionId": "col1",
        }

        out = _call(
            client,
            "outline_documents_update",
            {"document_id": "doc-new", "title": "Renamed", "text": ""},
        )
        assert "doc-new" in out
        assert upstream.calls[-1].body == {"id": "doc-new", "title": "Renamed", "text": ""}

        assert "archived" in _call(client, "outline_documents_archive", {"document_id": "doc1"})
        assert upstream.calls[-1].path == "/api/documents.archive"
        assert "unpublished" in _call(
            client, "outline_documents_unpublish", {"document_id": "doc1", "detach": True}
        )
        assert upstream.calls[-1].body == {"id": "doc1", "detach": True}

        out = _call(
            client, "outline_documents_delete", {"document_id": "doc1", "permanent": False}
        )
        assert '"permanent": false' in out
        assert upstream.calls[-1].body == {"id": "doc1", "permanent": False}

        # BookStack books
        assert "Ops" in _call(client, "bookstack_books_list", {"count": 10})
        assert upstream.calls[-1].path == "/api/books"
        assert parse_qs(upstream.calls[-1].query) == {"count": ["10"]}
        assert "Network" in _call(client, "bookstack_books_get", {"book_id": 5})
        assert "Runbooks" in _call(
            client, "bookstack_books_create", {"name": "Runbooks", "tags": ["Team=Ops"]}
        )
        assert upstream.calls[-1].body == {"name": "Runbooks", "tags": [{"name": "Team", "value": "Ops"}]}

        out = _call(
            client,
            "bookstack_books_update",
            {"book_id": 5, "description": "", "tags": []},
        )
        assert '"updated": true' in out
        assert upstream.calls[-1].body == {"description": "", "tags": []}
        assert "deleted" in _call(client, "bookstack_books_delete", {"book_id": 5})
        assert upstream.calls[-1].method == "DELETE"

        # BookStack chapters
        assert "Network" in _call(client, "bookstack_chapters_list", {"book_id": 5})
        assert upstream.calls[-1].path == "/api/chapters"
        assert parse_qs(upstream.calls[-1].query) == {
            "count": ["25"],
            "filter[book_id]": ["5"],
        }
        assert "Map" in _call(client, "bookstack_chapters_get", {"chapter_id": 3})
        assert "new-chapter" in _call(
            client,
            "bookstack_chapters_create",
            {"book_id": 5, "name": "New", "priority": 0},
        )
        assert upstream.calls[-1].body["priority"] == 0
        assert "updated" in _call(
            client, "bookstack_chapters_update", {"chapter_id": 3, "priority": 0}
        )
        assert upstream.calls[-1].body == {"priority": 0}
        assert "deleted" in _call(client, "bookstack_chapters_delete", {"chapter_id": 3})

        # BookStack pages
        assert "Map" in _call(client, "bookstack_pages_list", {"chapter_id": 3})
        assert upstream.calls[-1].path == "/api/pages"
        assert parse_qs(upstream.calls[-1].query) == {
            "count": ["25"],
            "filter[chapter_id]": ["3"],
        }
        assert "new-page" in _call(
            client,
            "bookstack_pages_create",
            {"name": "New page", "content": "# Hi", "chapter_id": 3, "priority": 0},
        )
        assert upstream.calls[-1].body == {
            "name": "New page",
            "markdown": "# Hi",
            "chapter_id": 3,
            "priority": 0,
        }
        assert "updated" in _call(
            client,
            "bookstack_pages_update",
            {"page_id": 42, "content": "<p>x</p>", "format": "html", "tags": []},
        )
        assert upstream.calls[-1].body == {"html": "<p>x</p>", "tags": []}
        assert "deleted" in _call(client, "bookstack_pages_delete", {"page_id": 42})

        # Linkding
        assert "FastMCP Docs" in _call(client, "linkding_get_bookmark", {"bookmark_id": 9})
        out = _call(
            client,
            "linkding_create_bookmark",
            {
                "url": "https://example.com",
                "title": "Example",
                "tags": ["#mcp", "mcp", ""],
                "unread": False,
            },
        )
        assert '"saved": true' in out
        assert upstream.calls[-1].body == {
            "url": "https://example.com",
            "title": "Example",
            "unread": False,
            "shared": False,
            "is_archived": False,
            "tag_names": ["mcp"],
        }
        out = _call(
            client,
            "linkding_update_bookmark",
            {"bookmark_id": 9, "notes": "", "tags": [], "unread": False, "is_archived": False},
        )
        assert '"updated": true' in out
        assert upstream.calls[-1].body == {
            "notes": "",
            "tag_names": [],
            "unread": False,
            "is_archived": False,
        }
        assert "deleted" in _call(client, "linkding_delete_bookmark", {"bookmark_id": 9})
        assert upstream.calls[-1].method == "DELETE"

        # Immich albums
        assert "Jeju" in _call(client, "immich_album_get", {"album_id": "alb1"})
        out = _call(
            client,
            "immich_album_create",
            {"album_name": "Trip", "description": "d", "asset_ids": ["a1", "a1", "a2"]},
        )
        assert "alb-new" in out
        assert upstream.calls[-1].body == {
            "albumName": "Trip",
            "description": "d",
            "assetIds": ["a1", "a2"],
        }

        out = _call(
            client,
            "immich_album_update",
            {"album_id": "alb1", "clear_description": True, "order": "asc"},
        )
        assert '"updated": true' in out
        assert upstream.calls[-1].body == {"description": None, "order": "asc"}

        out = _call(client, "immich_album_add_assets", {"album_id": "alb1", "asset_ids": ["a1"]})
        assert '"succeeded": 1' in out
        assert upstream.calls[-1].body == {"ids": ["a1"]}
        out = _call(
            client, "immich_album_remove_assets", {"album_id": "alb1", "asset_ids": ["a1"]}
        )
        assert upstream.calls[-1].method == "DELETE"
        assert upstream.calls[-1].body == {"ids": ["a1"]}
        assert "deleted" in _call(client, "immich_album_delete", {"album_id": "alb1"})

        # Immich assets
        out = _call(
            client,
            "immich_asset_update",
            {
                "asset_id": "a1",
                "description": "",
                "is_favorite": False,
                "rating": 0,
                "visibility": "archive",
            },
        )
        assert '"updated": true' in out
        assert upstream.calls[-1].path == "/api/assets"
        assert upstream.calls[-1].body == {
            "description": "",
            "isFavorite": False,
            "rating": 0,
            "visibility": "archive",
            "ids": ["a1"],
        }
        out = _call(client, "immich_asset_trash", {"asset_ids": ["a1", "a2"]})
        assert '"trashed": true' in out
        assert upstream.calls[-1].body == {"ids": ["a1", "a2"]}
        assert "force" not in (upstream.calls[-1].body or {})


def test_per_user_isolation_and_missing_credentials() -> None:
    upstream = MockUpstream()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(upstream.handler))
    with TestClient(app) as client:
        _call(
            client,
            "outline_collections_create",
            {"name": "IL Docs"},
            headers=IL_HEADERS,
        )
        assert upstream.calls[-1].authorization == "Bearer il-out-token"

        _call(
            client,
            "outline_collections_create",
            {"name": "Alice Docs"},
            headers=ALICE_HEADERS,
        )
        assert upstream.calls[-1].authorization == "Bearer alice-out-token"

        _call(client, "linkding_create_bookmark", {"url": "https://example.com"}, ALICE_HEADERS)
        assert upstream.calls[-1].authorization == "Token alice-ld-token"

        _call(client, "immich_album_create", {"album_name": "Alice"}, ALICE_HEADERS)
        assert upstream.calls[-1].api_key == "alice-im-key"

        _call(
            client,
            "bookstack_pages_create",
            {"name": "Alice page", "content": "x", "book_id": 5},
            ALICE_HEADERS,
        )
        assert upstream.calls[-1].authorization == "Token alice-bs-id:alice-bs-secret"

        before = len(upstream.calls)
        guest = _call(
            client,
            "outline_collections_create",
            {"name": "Guest Docs"},
            headers=GUEST_HEADERS,
        )
        assert "not configured for user guest@example.internal" in guest
        assert len(upstream.calls) == before


def test_existing_read_tools_still_work() -> None:
    upstream = MockUpstream()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(upstream.handler))
    with TestClient(app) as client:
        assert "Homelab" in _call(client, "outline_collections_list", {})
        assert "MCP Guide" in _call(client, "outline_search", {"query": "MCP"})
        assert "# Guide" in _call(client, "outline_get_document", {"document_id": "doc1"})
        assert "Network Map" in _call(client, "bookstack_search", {"query": "Network"})
        assert "vmm & app" in _call(client, "bookstack_get_page", {"page_id": 42})
        assert "FastMCP Docs" in _call(client, "linkding_search", {"tag": "mcp"})
        assert "seoul.jpg" in _call(client, "immich_search_smart", {"query": "seoul"})
        assert "Jeju" in _call(client, "immich_albums_list", {})
        assert "2" in _call(client, "immich_statistics", {})


def test_mutation_annotations_are_explicit() -> None:
    upstream = MockUpstream()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(upstream.handler))
    with TestClient(app) as client:
        tools = _tools(client)
        expected = {
            "outline_collections_create": (False, False),
            "outline_collections_update": (True, True),
            "outline_collections_delete": (True, True),
            "outline_documents_create": (False, False),
            "outline_documents_update": (True, True),
            "outline_documents_archive": (False, True),
            "outline_documents_unpublish": (False, True),
            "outline_documents_delete": (True, True),
            "bookstack_books_create": (False, False),
            "bookstack_books_update": (True, True),
            "bookstack_books_delete": (True, True),
            "bookstack_chapters_create": (False, False),
            "bookstack_chapters_update": (True, True),
            "bookstack_chapters_delete": (True, True),
            "bookstack_pages_create": (False, False),
            "bookstack_pages_update": (True, True),
            "bookstack_pages_delete": (True, True),
            "linkding_create_bookmark": (True, False),
            "linkding_update_bookmark": (True, True),
            "linkding_delete_bookmark": (True, True),
            "immich_album_create": (False, False),
            "immich_album_update": (True, True),
            "immich_album_delete": (True, True),
            "immich_album_add_assets": (False, True),
            "immich_album_remove_assets": (False, True),
            "immich_asset_update": (True, True),
            "immich_asset_trash": (True, True),
        }
        for name, (destructive, idempotent) in expected.items():
            assert name in tools, f"{name} is not registered"
            annotations = tools[name].get("annotations")
            assert annotations, f"{name} has no annotations"
            assert annotations["readOnlyHint"] is False
            assert annotations["destructiveHint"] is destructive
            assert annotations["idempotentHint"] is idempotent
            assert annotations["openWorldHint"] is True


def test_failures_204_redirects_and_validation() -> None:
    upstream = MockUpstream()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(upstream.handler))
    with TestClient(app) as client:
        conflict = _call(
            client, "outline_documents_update", {"document_id": "doc1", "text": "conflict"}
        )
        assert "409" in conflict
        assert "il-out-token" not in conflict

        precondition = _call(
            client, "outline_documents_update", {"document_id": "doc1", "title": "precondition"}
        )
        assert "412" in precondition

        # A 3xx must not be followed for a state-changing request.
        before = len(upstream.calls)
        redirected = _call(
            client,
            "linkding_create_bookmark",
            {"url": "https://redirect.example"},
        )
        assert "Error" in redirected
        assert "307" in redirected
        assert len(upstream.calls) == before + 1
        assert upstream.calls[-1].host == "linkding.local"
        assert all(call.host != "evil.local" for call in upstream.calls)

        # Empty updates are rejected before any HTTP call.
        for name, args in (
            ("outline_documents_update", {"document_id": "doc1"}),
            ("outline_collections_update", {"collection_id": "col1"}),
            ("bookstack_books_update", {"book_id": 5}),
            ("bookstack_chapters_update", {"chapter_id": 3}),
            ("bookstack_pages_update", {"page_id": 42}),
            ("linkding_update_bookmark", {"bookmark_id": 9}),
            ("immich_album_update", {"album_id": "alb1"}),
            ("immich_asset_update", {"asset_id": "a1"}),
        ):
            before = len(upstream.calls)
            result = _call(client, name, args)
            assert "at least one field" in result
            assert len(upstream.calls) == before

        # Empty IDs and payloads are rejected without HTTP calls.
        for name, args in (
            ("outline_documents_delete", {"document_id": "  "}),
            ("bookstack_pages_delete", {"page_id": 0}),
            ("bookstack_pages_create", {"name": "x", "content": "x", "book_id": 5, "chapter_id": 3}),
            ("bookstack_pages_update", {"page_id": 42, "book_id": 5, "chapter_id": 3}),
            ("linkding_delete_bookmark", {"bookmark_id": 0}),
            ("immich_album_add_assets", {"album_id": "alb1", "asset_ids": []}),
            ("immich_asset_trash", {"asset_ids": []}),
            ("immich_asset_update", {"asset_id": "", "rating": 3}),
        ):
            before = len(upstream.calls)
            result = _call(client, name, args)
            assert "Error" in result
            assert len(upstream.calls) == before

        bad_url = _call(client, "linkding_create_bookmark", {"url": "ftp://example.com"})
        assert "http:// or https://" in bad_url

        # 204 responses must not be parsed as JSON.
        assert "deleted" in _call(client, "bookstack_pages_delete", {"page_id": 42})
        assert "deleted" in _call(client, "immich_album_delete", {"album_id": "alb1"})
        assert "trashed" in _call(client, "immich_asset_trash", {"asset_ids": ["a1"]})
        assert "deleted" in _call(client, "linkding_delete_bookmark", {"bookmark_id": 9})


def test_verified_backend_limits_and_linkding_tag_normalization() -> None:
    upstream = MockUpstream()
    with TestClient(build_app(_make_cfg(), transport=httpx.MockTransport(upstream.handler))) as client:
        count = len(upstream.calls)
        assert "100" in _call(client, "outline_collections_create", {"name": "x" * 101})
        assert "512" in _call(client, "linkding_create_bookmark", {"url": "https://example.com", "title": "x" * 513})
        assert len(upstream.calls) == count
        result = _call(client, "linkding_create_bookmark", {"url": "https://example.com", "tags": ["machine learning"]})
        assert '"saved": true' in result
        assert upstream.calls[-1].body["tag_names"] == ["machine-learning"]
