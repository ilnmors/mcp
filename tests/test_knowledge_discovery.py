"""Mocked read discovery and pagination tests for Outline, BookStack and Linkding."""

from __future__ import annotations

import json
from typing import Any
from urllib.parse import parse_qs

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app

TOKEN = "discovery-test-token"
HEADERS = {
    "Authorization": f"Bearer {TOKEN}",
    "X-OpenWebUI-User-Email": "reader@example.internal",
    "X-OpenWebUI-User-Role": "user",
}


def _config() -> AppConfig:
    return AppConfig(
        server=ServerConfig(auth_token=TOKEN, require_user_header=True, default_role="user"),
        users={"reader@example.internal": {
            "outline": {"token": "outline-token"},
            "bookstack": {"token_id": "bookstack-id", "token_secret": "bookstack-secret"},
            "linkding": {"token": "linkding-token"},
        }},
        services={
            "outline": {"base_url": "http://outline.test"},
            "bookstack": {"base_url": "http://bookstack.test"},
            "linkding": {"base_url": "http://linkding.test"},
        },
    )


def _call(client: TestClient, name: str, arguments: dict[str, Any]) -> str:
    response = client.post(
        "/mcp/knowledge",
        headers={**HEADERS, "Accept": "application/json, text/event-stream", "Content-Type": "application/json"},
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": name, "arguments": arguments}},
    )
    assert response.status_code == 200, response.text
    return response.json()["result"]["content"][0]["text"]


def test_outline_document_list_and_search_filters_with_offset_pages() -> None:
    calls: list[tuple[str, dict[str, Any]]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        body = json.loads(request.content)
        calls.append((request.url.path, body))
        page = body["offset"]
        if request.url.path == "/api/documents.list":
            return httpx.Response(200, json={"data": [{"id": f"d{page}", "title": "Doc"}], "pagination": {"total": 3}})
        return httpx.Response(200, json={"data": [{"context": "match", "document": {"id": f"s{page}", "title": "Search hit"}}], "pagination": {"total": 3}})

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        listed1 = json.loads(_call(client, "outline_documents_list", {"collection_id": "col", "parent_document_id": "parent", "limit": 1, "offset": 0}))
        listed2 = json.loads(_call(client, "outline_documents_list", {"collection_id": "col", "parent_document_id": "parent", "limit": 1, "offset": 1}))
        searched1 = json.loads(_call(client, "outline_documents_search", {"query": "needle", "collection_id": "col", "document_id": "parent", "limit": 1, "offset": 0}))
        searched2 = json.loads(_call(client, "outline_documents_search", {"query": "needle", "collection_id": "col", "document_id": "parent", "limit": 1, "offset": 1}))
    assert listed1["documents"][0]["id"] == "d0" and listed2["documents"][0]["id"] == "d1"
    assert listed1["next_offset"] == 1 and listed2["has_more"] is True
    assert searched1["results"][0]["id"] == "s0" and searched2["results"][0]["id"] == "s1"
    assert calls == [
        ("/api/documents.list", {"limit": 1, "offset": 0, "collectionId": "col", "parentDocumentId": "parent"}),
        ("/api/documents.list", {"limit": 1, "offset": 1, "collectionId": "col", "parentDocumentId": "parent"}),
        ("/api/documents.search", {"query": "needle", "limit": 1, "offset": 0, "collectionId": "col", "documentId": "parent"}),
        ("/api/documents.search", {"query": "needle", "limit": 1, "offset": 1, "collectionId": "col", "documentId": "parent"}),
    ]


def test_bookstack_offset_pages_url_slug_lookup_and_bounded_tree() -> None:
    calls: list[tuple[str, dict[str, list[str]]]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        params = parse_qs(request.url.query.decode())
        calls.append((request.url.path, params))
        if request.url.path in ("/api/books", "/api/pages"):
            offset = int(params.get("offset", ["0"])[0])
            if request.url.path == "/api/books" and "filter[slug]" in params:
                return httpx.Response(200, json={"data": [{"id": 9, "slug": "knowledge", "name": "Knowledge"}], "total": 1})
            if request.url.path == "/api/pages" and "filter[slug]" in params:
                return httpx.Response(200, json={"data": [{"id": 21, "slug": "setup", "name": "Setup", "book_id": 9}], "total": 1})
            row_type = "book" if request.url.path == "/api/books" else "page"
            return httpx.Response(200, json={"data": [{"id": offset + 1, "name": f"{row_type}-{offset}"}], "total": 3})
        if request.url.path == "/api/pages/21":
            return httpx.Response(200, json={"id": 21, "slug": "setup", "name": "Setup", "book_id": 9, "markdown": "# Setup"})
        if request.url.path == "/api/books/9":
            return httpx.Response(200, json={"id": 9, "name": "Knowledge", "contents": [
                {"type": "chapter", "id": 2, "name": "Basics", "pages": [
                    {"id": 31, "name": "One", "slug": "one"},
                    {"id": 32, "name": "Two", "slug": "two"},
                ]},
                {"type": "page", "id": 33, "name": "Loose", "slug": "loose"},
            ]})
        return httpx.Response(404, json={"error": "unexpected path"})

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        books1 = json.loads(_call(client, "bookstack_books_list", {"count": 1, "offset": 0}))
        books2 = json.loads(_call(client, "bookstack_books_list", {"count": 1, "offset": 1}))
        pages1 = json.loads(_call(client, "bookstack_pages_list", {"book_id": 9, "count": 1, "offset": 0}))
        pages2 = json.loads(_call(client, "bookstack_pages_list", {"book_id": 9, "count": 1, "offset": 1}))
        found = json.loads(_call(client, "bookstack_pages_find", {"url": "http://bookstack.test/books/knowledge/page/setup"}))
        tree = json.loads(_call(client, "bookstack_book_tree_get", {"book_id": 9, "max_pages": 2}))
        unsafe = _call(client, "bookstack_pages_find", {"url": "http://evil.test/books/knowledge/page/setup"})
    assert books1["books"][0]["name"] == "book-0" and books2["books"][0]["name"] == "book-1"
    assert books1["next_offset"] == 1 and books2["has_more"] is True
    assert pages1["pages"][0]["name"] == "page-0" and pages2["pages"][0]["name"] == "page-1"
    assert pages1["next_offset"] == 1 and pages2["has_more"] is True
    assert found["found"] is True and found["content"] == "# Setup"
    assert tree["total_pages"] == 3 and tree["returned_pages"] == 2 and tree["truncated"] is True
    assert "configured BookStack origin" in unsafe
    assert ("/api/books", {"filter[slug]": ["knowledge"], "count": ["2"]}) in calls


def test_linkding_search_and_tags_follow_drfcursor_offsets_and_archive_path() -> None:
    calls: list[tuple[str, dict[str, list[str]]]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        params = parse_qs(request.url.query.decode())
        calls.append((request.url.path, params))
        offset = int(params.get("offset", ["0"])[0])
        if request.url.path in ("/api/bookmarks/", "/api/bookmarks/archived/"):
            results = [{"id": offset + 1, "title": f"bookmark-{offset}"}]
            return httpx.Response(200, json={"count": 3, "next": f"http://linkding.test{request.url.path}?limit=1&offset=2" if offset == 0 else None, "results": results})
        if request.url.path == "/api/tags/":
            return httpx.Response(200, json={"count": 3, "next": "http://linkding.test/api/tags/?limit=1&offset=2" if offset == 0 else None, "results": [{"id": offset + 1, "name": f"tag-{offset}"}]})
        return httpx.Response(404)

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        first = json.loads(_call(client, "linkding_bookmarks_search", {"query": "mcp", "tag": "docs", "limit": 1}))
        second = json.loads(_call(client, "linkding_bookmarks_search", {"query": "mcp", "tag": "docs", "limit": 1, "offset": first["next_offset"]}))
        tag1 = json.loads(_call(client, "linkding_tags_list", {"limit": 1}))
        tag2 = json.loads(_call(client, "linkding_tags_list", {"limit": 1, "offset": tag1["next_offset"]}))
        archived = json.loads(_call(client, "linkding_bookmarks_search", {"archived": True, "limit": 1}))
    assert first["bookmarks"][0]["title"] == "bookmark-0" and first["next_offset"] == 2
    assert second["bookmarks"][0]["title"] == "bookmark-2" and second["has_more"] is False
    assert tag1["tags"][0]["name"] == "tag-0" and tag1["next_offset"] == 2
    assert tag2["tags"][0]["name"] == "tag-2" and tag2["has_more"] is False
    assert archived["bookmarks"][0]["title"] == "bookmark-0"
    assert ("/api/bookmarks/", {"limit": ["1"], "q": ["mcp #docs"]}) in calls
    assert ("/api/bookmarks/archived/", {"limit": ["1"]}) in calls


def test_malformed_discovery_responses_are_errors_not_empty_results() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.host == "outline.test":
            return httpx.Response(200, json={"data": {"wrong": "shape"}})
        if request.url.host == "bookstack.test":
            return httpx.Response(200, json={"unexpected": []})
        return httpx.Response(200, json={"count": 0, "results": "wrong shape"})

    with TestClient(build_app(_config(), transport=httpx.MockTransport(handler))) as client:
        outline = _call(client, "outline_documents_list", {})
        bookstack = _call(client, "bookstack_books_list", {})
        linkding = _call(client, "linkding_bookmarks_search", {})
    assert "Error listing Outline documents" in outline and '"documents": []' not in outline
    assert "Error listing BookStack books" in bookstack and '"books": []' not in bookstack
    assert "Error searching Linkding" in linkding and '"bookmarks": []' not in linkding
