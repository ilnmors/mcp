"""Mocked protocol coverage for bounded OxiCloud reads and discovery."""
import base64
import json
import re

import httpx
import pytest
from starlette.testclient import TestClient

from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app


def _app(handler, max_bytes=4096):
    cfg = AppConfig(server=ServerConfig(auth_token="test", require_user_header=True, default_max_chars=6000),
        users={"a@example.internal": {"oxicloud": {"username": "alice", "app_password": "test-only"}}},
        services={"oxicloud": {"base_url": "http://oxi.test", "webdav_max_bytes": max_bytes}})
    return build_app(cfg, transport=httpx.MockTransport(handler))


def _call(client, name, args, error=False):
    response = client.post("/mcp/pim/", headers={"Authorization": "Bearer test", "X-OpenWebUI-User-Email": "a@example.internal",
        "X-OpenWebUI-User-Role": "admin", "Accept": "application/json, text/event-stream"},
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": name, "arguments": args}})
    assert response.status_code == 200
    result = response.json()["result"]
    assert bool(result.get("isError")) == error, result
    text = result["content"][0]["text"]
    assert len(text) <= 6000
    return json.loads(text)


def _range_handler(data, mime="text/plain"):
    def handler(req):
        assert req.method == "GET"
        assert req.headers["authorization"] == "Basic " + base64.b64encode(b"alice:test-only").decode()
        start, end = map(int, re.fullmatch(r"bytes=(\d+)-(\d+)", req.headers["range"]).groups())
        end = min(end, len(data) - 1)
        if start >= len(data):
            return httpx.Response(416, headers={"Content-Range": f"bytes */{len(data)}"})
        return httpx.Response(206, content=data[start:end + 1], headers={"Content-Range": f"bytes {start}-{end}/{len(data)}",
            "Content-Type": mime, "ETag": '"v1"'})
    return handler


def test_text_range_utf8_two_pages_and_mid_character_offset():
    text = "가" * 255 + "🙂" + "나" * 20
    with TestClient(_app(_range_handler(text.encode()))) as client:
        first = _call(client, "oxicloud_file_text_read", {"path": "notes.txt", "limit_chars": 256})
        second = _call(client, "oxicloud_file_text_read", {"path": "notes.txt", "limit_chars": 256, "offset": first["next_offset"]})
        bad = _call(client, "oxicloud_file_text_read", {"path": "notes.txt", "offset": 1}, error=True)
    assert first["content"] + second["content"] == text
    assert first["next_offset"] == len(first["content"].encode()) == 769
    assert first["range_supported"] and second["eof"]
    assert first["total_bytes"] == len(text.encode()) and first["etag"] == '"v1"'
    assert "boundary" in json.dumps(bad)


def test_range_ignored_bounded_fallback_and_size_rejection():
    data = ("x" * 256 + "end").encode()
    def handler(req):
        if req.url.path.endswith("huge.txt"):
            return httpx.Response(200, content=b"x", headers={"Content-Type": "text/plain", "Content-Length": "999999"})
        return httpx.Response(200, content=data, headers={"Content-Type": "text/plain"})
    with TestClient(_app(handler, max_bytes=512)) as client:
        first = _call(client, "oxicloud_file_text_read", {"path": "small.txt", "limit_chars": 256})
        second = _call(client, "oxicloud_file_text_read", {"path": "small.txt", "offset": first["next_offset"]})
        large = _call(client, "oxicloud_file_text_read", {"path": "huge.txt"}, error=True)
    assert first["content"] + second["content"] == data.decode()
    assert first["pagination_mode"] == "local-slice" and not first["range_supported"]
    assert "ignored the Range" in json.dumps(large)


def test_binary_base64_chunks_and_traversal_denial():
    data = bytes(range(256)) * 2
    with TestClient(_app(_range_handler(data, "application/octet-stream"))) as client:
        first = _call(client, "oxicloud_file_bytes_read", {"path": "files/raw.bin", "length": 256})
        second = _call(client, "oxicloud_file_bytes_read", {"path": "files/raw.bin", "length": 256, "offset": first["next_offset"]})
        _call(client, "oxicloud_file_bytes_read", {"path": "../raw.bin"}, error=True)
    assert base64.b64decode(first["content_base64"]) + base64.b64decode(second["content_base64"]) == data
    assert first["next_offset"] == 256 and second["next_offset"] is None
    assert first["filename"] == "raw.bin" and first["mime_type"] == "application/octet-stream"


def _listing(entries):
    return '<d:multistatus xmlns:d="DAV:">' + ''.join(
        f'<d:response><d:href>{path}</d:href><d:propstat><d:prop><d:displayname>{path.rsplit("/", 1)[-1]}</d:displayname>'
        f'<d:resourcetype>{"<d:collection/>" if directory else ""}</d:resourcetype></d:prop></d:propstat></d:response>'
        for path, directory in entries) + '</d:multistatus>'


def test_filename_search_pages_scope_and_budget_metadata():
    def handler(req):
        assert req.method == "PROPFIND" and req.headers["depth"] == "1"
        if req.url.path == "/webdav/docs/":
            return httpx.Response(207, text=_listing([("/webdav/docs/a.txt", False), ("/webdav/docs/b.txt", False),
                ("/webdav/docs/sub/", True), ("/webdav/outside.txt", False), ("/webdav/docs/ghost/deep.txt", False), ("/private/no.txt", False)]))
        assert req.url.path == "/webdav/docs/sub/"
        return httpx.Response(207, text=_listing([("/webdav/docs/sub/c.txt", False)]))
    with TestClient(_app(handler)) as client:
        first = _call(client, "oxicloud_files_search", {"query": ".txt", "path": "docs", "limit": 1})
        second = _call(client, "oxicloud_files_search", {"query": ".txt", "path": "docs", "limit": 1, "offset": first["next_offset"]})
        limited = _call(client, "oxicloud_files_search", {"query": "missing", "path": "docs", "max_directories": 1})
        depth = _call(client, "oxicloud_files_search", {"query": "missing", "path": "docs", "max_depth": 1})
        all_matches = _call(client, "oxicloud_files_search", {"query": ".txt", "path": "docs"})
    assert first["results"][0]["path"] == "/docs/a.txt" and second["results"][0]["path"] == "/docs/b.txt"
    assert first["scope"] == "/docs" and first["has_more"]
    assert limited["scan_truncated"] and limited["stopped_reason"] == "budget" and not limited["scope_complete"]
    assert depth["depth_limited"] and not depth["scope_complete"]
    assert {row["path"] for row in all_matches["results"]} == {"/docs/a.txt", "/docs/b.txt", "/docs/sub/c.txt"}


@pytest.mark.parametrize("group", ["", "Friends"])
def test_contacts_two_pages_group_filter_and_resource_identifiers(group):
    contacts = [{"id": f"id{i}", "uid": f"uid{i}", "full_name": f"Person {i}", "etag": f"tag{i}"} for i in range(2)]
    def handler(req):
        if req.url.path.endswith("/groups"):
            return httpx.Response(200, json=[{"id": "g1", "name": "Friends", "members_count": 2, "address_book_id": "book"}])
        if group:
            assert req.url.path == "/api/address-books/book/groups/g1/contacts"
            return httpx.Response(200, json=contacts)
        assert req.url.path == "/api/address-books/book/contacts"
        offset = int(req.url.params["offset"])
        return httpx.Response(200, json=contacts[offset:offset + int(req.url.params["limit"])] )
    with TestClient(_app(handler)) as client:
        args = {"addressbook_path": "/carddav/book/", "group": group, "limit": 1}
        first = _call(client, "oxicloud_contacts_list", args)
        second = _call(client, "oxicloud_contacts_list", {**args, "offset": first["next_offset"]})
        groups = _call(client, "oxicloud_contact_groups_list", {"addressbook_path": "/carddav/book/"})
    assert first["contacts"][0]["id"] == "id0" and second["contacts"][0]["id"] == "id1"
    assert first["contacts"][0]["resource_path"] == "/carddav/book/uid0.vcf"
    assert first["contacts"][0]["etag"] == '"tag0"'
    assert second["next_offset"] is None
    assert groups["groups"][0]["id"] == "g1" and groups["groups"][0]["addressbook_path"] == "/carddav/book/"


def test_range_ignored_stream_without_content_length_refuses_limit_overrun():
    class Chunks(httpx.AsyncByteStream):
        async def __aiter__(self):
            yield b"x" * 400
            yield b"x" * 400

    def handler(req):
        return httpx.Response(200, stream=Chunks(), headers={"Content-Type": "text/plain"})
    with TestClient(_app(handler, max_bytes=512)) as client:
        result = _call(client, "oxicloud_file_text_read", {"path": "stream.txt"}, error=True)
    assert "exceeds limit 512" in json.dumps(result)


def test_groups_two_pages_preserve_group_ids_and_book_paths():
    def handler(req):
        assert req.url.path == "/api/address-books/book/groups"
        return httpx.Response(200, json=[{"id": "g1", "name": "Friends"}, {"id": "g2", "name": "Family"}])
    with TestClient(_app(handler)) as client:
        first = _call(client, "oxicloud_contact_groups_list", {"addressbook_path": "/carddav/book/", "limit": 1})
        second = _call(client, "oxicloud_contact_groups_list", {"addressbook_path": "/carddav/book/", "limit": 1, "offset": first["next_offset"]})
    assert first["total"] == second["total"] == 2
    assert first["groups"][0]["id"] == "g1" and second["groups"][0]["id"] == "g2"
    assert second["groups"][0]["addressbook_path"] == "/carddav/book/"
    assert second["next_offset"] is None
