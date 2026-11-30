"""Extended BookStack capabilities: image gallery, attachments, shelves, exports and transfer kinds."""
from __future__ import annotations

import asyncio
import base64
import json
import re
from collections.abc import Iterator
from dataclasses import dataclass, field
from typing import Any

import pytest
import httpx
from starlette.testclient import TestClient

from ilnmors_mcp import transfers
from ilnmors_mcp.access_keys import MemoryAccessKeyStore, import_existing_key
from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app
from test_access_keys import _issue_into

AUTH_TOKEN = "bookstack-extended-token"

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

PAYLOAD = bytes(range(256)) * 40
PAYLOAD_B64 = base64.b64encode(PAYLOAD).decode()

LONG_MARKDOWN = "# Page\n\n" + "line of content\n" * 900

FILE_META = {
    "id": 11,
    "name": "Report",
    "extension": "pdf",
    "uploaded_to": 42,
    "external": False,
    "links": {"html": "<a href=\"x\">Report</a>", "markdown": "[Report](x)"},
}
FILE_BODY = json.dumps(FILE_META)[:-1] + ',"content":"' + PAYLOAD_B64 + '"}'
EXTERNAL_META = {
    "id": 13,
    "name": "Spec",
    "extension": "",
    "uploaded_to": 42,
    "external": True,
    "links": {"html": "<a href=\"y\">Spec</a>", "markdown": "[Spec](y)"},
}
EXTERNAL_BODY = (
    json.dumps(EXTERNAL_META)[:-1] + ',"content":"http://bookstack.local/spec"'.replace(
        "http://bookstack.local/spec", "https://docs.test/spec"
    )
    + '"}'
)


@dataclass
class RecordedCall:
    host: str
    method: str
    path: str
    content: bytes
    authorization: str = ""
    content_type: str = ""
    query: dict[str, str] = field(default_factory=dict)


def _form_field(content: bytes, name: str) -> str | None:
    match = re.search(rb'name="' + name.encode() + rb'"\r\n\r\n([^\r\n]*)', content)
    return match.group(1).decode() if match else None


def _filename_of_file_part(content: bytes) -> str | None:
    match = re.search(rb'name="(?:file|image)"; filename="([^"]*)"', content)
    return match.group(1).decode() if match else None


@dataclass
class MockUpstream:
    calls: list[RecordedCall] = field(default_factory=list)

    def handler(self, request: httpx.Request) -> httpx.Response:
        query = {k: v for k, v in request.url.params.items()}
        self.calls.append(
            RecordedCall(
                host=request.url.host,
                method=request.method,
                path=request.url.path,
                content=request.content,
                authorization=request.headers.get("authorization", ""),
                content_type=request.headers.get("content-type", ""),
                query=query,
            )
        )
        host = request.url.host
        path = request.url.path
        method = request.method

        if host == "bookstack.local":
            return self._bookstack(path, method, query)
        return httpx.Response(404, json={"error": f"unhandled {method} {path}"})

    def _bookstack(self, path: str, method: str, query: dict[str, str]) -> httpx.Response:
        count = int(query.get("count", "50"))
        offset = int(query.get("offset", "0"))
        content_type = self.calls[-1].content_type if self.calls else ""
        if path == "/api/image-gallery" and method == "GET":
            images = [
                {"id": 7, "name": "Pic1", "url": "http://bookstack.local/u/7.png",
                 "type": "gallery", "uploaded_to": 42, "updated_at": "2026-01-01"},
                {"id": 8, "name": "Pic2", "url": "http://bookstack.local/u/8.png",
                 "type": "drawio", "uploaded_to": 42, "updated_at": "2026-01-02"},
            ]
            return httpx.Response(
                200, json={"data": images[offset : offset + count], "total": 3},
            )
        if path == "/api/image-gallery/7" and method == "GET":
            return httpx.Response(
                200,
                json={
                    "id": 7, "name": "Pic1", "url": "http://bookstack.local/u/7.png",
                    "type": "gallery", "uploaded_to": 42,
                    "thumbs": {"gallery": "http://bookstack.local/u/7.png",
                               "display": "http://bookstack.local/u/7d.png"},
                    "content": {"html": "<a href=\"x\"><img src=\"d\"></a>",
                                "markdown": "![Pic1](d)"},
                },
            )
        if path == "/api/image-gallery/7" and method == "PUT":
            return httpx.Response(
                200,
                json={"id": 7, "name": json.loads(self.calls[-1].content)["name"],
                      "url": "http://bookstack.local/u/7.png", "type": "gallery",
                      "uploaded_to": 42},
            )
        if path == "/api/image-gallery/7" and method == "DELETE":
            return httpx.Response(204)
        if path == "/api/image-gallery" and method == "POST":
            parsed_type = _form_field(self.calls[-1].content, "type") or "gallery"
            parsed_to = _form_field(self.calls[-1].content, "uploaded_to") or "0"
            parsed_name = _form_field(self.calls[-1].content, "name")
            return httpx.Response(
                200,
                json={"id": 9, "name": parsed_name or "uploaded.png",
                      "url": "http://bookstack.local/u/9.png", "type": parsed_type,
                      "uploaded_to": int(parsed_to)},
            )
        if path.startswith("/api/attachments") and method == "GET":
            if path == "/api/attachments":
                entries = [dict(FILE_META), dict(EXTERNAL_META)]
                return httpx.Response(
                    200, json={"data": entries[offset : offset + count], "total": 2},
                )
            if path == "/api/attachments/11":
                return httpx.Response(
                    200, content=FILE_BODY.encode(), headers={"content-type": "application/json"}
                )
            if path == "/api/attachments/13":
                return httpx.Response(
                    200, content=EXTERNAL_BODY.encode(), headers={"content-type": "application/json"}
                )
            return httpx.Response(404, json={"message": "Attachment not found"})
        if path == "/api/attachments" and method == "POST":
            if content_type.startswith("multipart/form-data"):
                return httpx.Response(
                    200,
                    json={
                        "id": 14,
                        "name": _form_field(self.calls[-1].content, "name"),
                        "extension": "pdf",
                        "uploaded_to": int(_form_field(self.calls[-1].content, "uploaded_to") or "0"),
                        "external": False,
                    },
                )
            body = json.loads(self.calls[-1].content)
            return httpx.Response(
                200,
                json={"id": 14, "name": body["name"], "extension": "",
                      "uploaded_to": body["uploaded_to"], "external": True,
                      "link": body.get("link")},
            )
        if path == "/api/attachments/11" and method == "PUT":
            body = json.loads(self.calls[-1].content)
            return httpx.Response(
                200,
                json={"id": 11, "name": body.get("name", "Report"),
                      "extension": "pdf", "uploaded_to": body.get("uploaded_to", 42),
                      "external": False},
            )
        if path == "/api/attachments/11" and method == "DELETE":
            return httpx.Response(204)
        if path.startswith("/api/shelves"):
            if path == "/api/shelves" and method == "GET":
                return httpx.Response(
                    200,
                    json={"data": [{"id": 2, "name": "Ops", "slug": "ops",
                                    "description": "Runbooks", "updated_at": "2026-02-02"}],
                          "total": 1},
                )
            if path == "/api/shelves" and method == "POST":
                body = json.loads(self.calls[-1].content)
                return httpx.Response(
                    200,
                    json={"id": 8, "name": body["name"], "slug": "new-shelf",
                          "description": body.get("description"),
                          "books": [{"id": b, "name": f"Book {b}", "slug": f"book-{b}"}
                                    for b in body.get("books", [])]},
                )
            if path == "/api/shelves/2" and method == "GET":
                return httpx.Response(
                    200,
                    json={"id": 2, "name": "Ops", "slug": "ops", "description": "Runbooks",
                          "books": [{"id": 5, "name": "Ops Book", "slug": "ops-book"}]},
                )
            if path == "/api/shelves/2" and method == "PUT":
                body = json.loads(self.calls[-1].content)
                return httpx.Response(
                    200,
                    json={"id": 2, "name": body.get("name", "Ops"), "slug": "ops",
                          "description": body.get("description", "Runbooks"),
                          "books": [{"id": b, "name": f"Book {b}", "slug": f"book-{b}"}
                                    for b in body.get("books", [])]},
                )
            if path == "/api/shelves/2" and method == "DELETE":
                return httpx.Response(204)
        if path == "/api/pages/42/export/markdown":
            return httpx.Response(200, text=LONG_MARKDOWN, headers={"content-type": "text/markdown"})
        if path == "/api/pages/42/export/plaintext":
            return httpx.Response(200, text="Page text\n" * 50, headers={"content-type": "text/plain"})
        if path == "/api/pages/43/export/markdown":
            return httpx.Response(403, json={"message": "Permission denied"})
        if path == "/api/chapters/3/export/markdown":
            return httpx.Response(200, text="# Chapter\n", headers={"content-type": "text/markdown"})
        if path == "/api/chapters/3/export/zip":
            return httpx.Response(200, content=b"PK\x03\x04chapterzip", headers={"content-type": "application/zip"})
        if path == "/api/books/5/export/pdf":
            return httpx.Response(200, content=b"%PDF-1.4 mock", headers={"content-type": "application/pdf"})
        if path == "/api/books/5/export/zip":
            return httpx.Response(200, content=b"PK\x03\x04zipdata", headers={"content-type": "application/zip"})
        if path == "/api/books/5/export/markdown":
            return httpx.Response(200, text="# Book\n", headers={"content-type": "text/markdown"})
        if path == "/api/books/999/export/pdf":
            return httpx.Response(404, json={"message": "Book not found"})
        return httpx.Response(404, json={"error": f"unhandled {method} {path}"})


def _make_cfg() -> AppConfig:
    return AppConfig(
        server=ServerConfig(
            auth_token=AUTH_TOKEN, require_user_header=True, default_role="user"
        ),
        users={
            "il@example.internal": {
                "bookstack": {"token_id": "il-bs-id", "token_secret": "il-bs-secret"},
            },
            "alice@example.internal": {
                "bookstack": {"token_id": "alice-bs-id", "token_secret": "alice-bs-secret"},
            },
        },
        services={"bookstack": {"base_url": "http://bookstack.local"}},
    )


@dataclass
class Fixture:
    client: TestClient
    upstream: MockUpstream
    keys: dict[str, dict[str, str]]
    raw: dict[str, str]


@pytest.fixture
def fx() -> Iterator[Fixture]:
    upstream = MockUpstream()
    store = MemoryAccessKeyStore()
    _bridge = import_existing_key(AUTH_TOKEN, name="bridge", owner="admin@example.internal")
    store._rows[_bridge.key_id] = _bridge  # the shared test token is a stored bridge key
    keys, raw = {}, {}
    for name, owner, domains, scopes in [
        ("writer", "alice@example.internal", ("knowledge",), ("read", "write")),
        ("reader", "alice@example.internal", ("knowledge",), ("read",)),
        ("wrong_domain", "alice@example.internal", ("home",), ("read", "write")),
        ("other_user", "bob@example.internal", ("knowledge",), ("read", "write")),
    ]:
        key, record = _issue_into(
            store, owner=owner, role="user", kind="personal", domains=domains, scopes=scopes
        )
        asyncio.run(store.create(record))
        raw[name] = key
        keys[name] = {"Authorization": "Bearer " + key}
    app = build_app(
        _make_cfg(), access_key_store=store, transport=httpx.MockTransport(upstream.handler)
    )
    with TestClient(app) as client:
        yield Fixture(client=client, upstream=upstream, keys=keys, raw=raw)
    transfers.unregister("bookstack", "image")
    transfers.unregister("bookstack", "attachment")
    transfers.unregister("bookstack", "export")


def _call(client: TestClient, name: str, arguments: dict[str, Any], headers: dict[str, str] = IL_HEADERS) -> str:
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


NEW_TOOLS = [
    "bookstack_images_list",
    "bookstack_image_get",
    "bookstack_image_update",
    "bookstack_image_delete",
    "bookstack_image_transfer_info_get",
    "bookstack_attachments_list",
    "bookstack_attachment_get",
    "bookstack_attachment_create",
    "bookstack_attachment_update",
    "bookstack_attachment_delete",
    "bookstack_attachment_transfer_info_get",
    "bookstack_shelves_list",
    "bookstack_shelf_get",
    "bookstack_shelf_create",
    "bookstack_shelf_update",
    "bookstack_shelf_delete",
    "bookstack_book_export_get",
    "bookstack_chapter_export_get",
    "bookstack_page_export_get",
    "bookstack_export_transfer_info_get",
]

READ_ONLY = {name for name in NEW_TOOLS if "_info_get" in name or name.endswith(("list", "get"))}
CREATES = {"bookstack_attachment_create", "bookstack_shelf_create"}


def test_new_tools_are_registered_with_correct_annotations(fx: Fixture) -> None:
    tools = _tools(fx.client)
    for name in NEW_TOOLS:
        assert name in tools, name
        annotations = tools[name]["annotations"]
        if name in READ_ONLY:
            assert annotations["readOnlyHint"] is True, name
        else:
            assert annotations["readOnlyHint"] is False, name
            if name not in CREATES:
                assert annotations["destructiveHint"] is True, name
            else:
                assert annotations["destructiveHint"] is False, name


def test_images_list_paging_get_update_delete(fx: Fixture) -> None:
    page1 = json.loads(_call(fx.client, "bookstack_images_list", {"count": 1, "offset": 0}))
    assert page1["count"] == 1 and page1["total"] == 3
    assert page1["has_more"] is True and page1["next_offset"] == 1
    assert page1["images"][0]["id"] == 7
    page2 = json.loads(_call(fx.client, "bookstack_images_list", {"count": 1, "offset": 1}))
    assert page2["images"][0]["id"] == 8

    detail = json.loads(_call(fx.client, "bookstack_image_get", {"image_id": 7}))
    assert detail["image"]["name"] == "Pic1"
    assert detail["thumbs"]["display"].endswith("7d.png")
    assert "![Pic1](d)" in json.dumps(detail["content"])

    updated = json.loads(_call(fx.client, "bookstack_image_update", {"image_id": 7, "name": "Renamed"}))
    assert updated["image"]["name"] == "Renamed"
    call = fx.upstream.calls[-1]
    assert (call.method, call.path) == ("PUT", "/api/image-gallery/7")
    assert call.authorization == "Token il-bs-id:il-bs-secret"

    deleted = json.loads(_call(fx.client, "bookstack_image_delete", {"image_id": 7}))
    assert deleted["deleted"] is True and deleted["id"] == 7
    assert fx.upstream.calls[-1].method == "DELETE"

    error = json.loads(_call(fx.client, "bookstack_image_get", {"image_id": 55}))
    # Upstream HTTP errors are mapped to the standard terminal-safe envelope.
    assert error["ok"] is False and error["error"] == "not_found" and error["status"] == 404
    assert "il-bs-secret" not in json.dumps(error) and "alice-bs-secret" not in json.dumps(error)


def test_image_transfer_upload_route(fx: Fixture) -> None:
    url = "/mcp/knowledge/transfer/bookstack/image"
    response = fx.client.put(
        url,
        params={"uploaded_to": "42", "type": "gallery", "name": "Diagram"},
        headers={**fx.keys["writer"], "Content-Type": "image/png", "X-File-Name": "diagram.png"},
        content=b"\x89PNG-fake-bytes",
    )
    assert response.status_code == 200, response.text
    body = response.json()
    assert body["ok"] is True and body["image"]["id"] == 9
    assert body["image"]["type"] == "gallery" and body["image"]["uploaded_to"] == 42

    call = fx.upstream.calls[-1]
    assert (call.method, call.path) == ("POST", "/api/image-gallery")
    assert call.content_type.startswith("multipart/form-data")
    assert call.authorization == "Token alice-bs-id:alice-bs-secret"
    assert _form_field(call.content, "uploaded_to") == "42"
    assert _form_field(call.content, "type") == "gallery"
    assert _form_field(call.content, "name") == "Diagram"
    assert _filename_of_file_part(call.content) == "diagram.png"
    assert b"\x89PNG-fake-bytes" in call.content

    # drawio type and derived filename when no name/filename is provided
    drawio = fx.client.put(
        url,
        params={"uploaded_to": "42", "type": "drawio"},
        headers={**fx.keys["writer"], "Content-Type": "image/png"},
        content=b"\x89PNG-xml-data",
    )
    assert drawio.status_code == 200
    assert drawio.json()["image"]["type"] == "drawio"
    assert _form_field(fx.upstream.calls[-1].content, "name") is None

    # wrong media type is rejected before any byte reaches the handler
    denied = fx.client.put(
        url,
        params={"uploaded_to": "42"},
        headers={**fx.keys["writer"], "Content-Type": "text/plain"},
        content=b"not an image",
    )
    assert denied.status_code == 415
    assert denied.json()["error"] == "unsupported_media_type"
    assert all(call.path != "/api/image-gallery" or call.content != b"not an image"
               for call in fx.upstream.calls)

    # missing uploaded_to -> handler ValueError -> invalid_params
    missing = fx.client.put(
        url, headers={**fx.keys["writer"], "Content-Type": "image/png"}, content=b"x"
    )
    assert missing.status_code == 400 and missing.json()["error"] == "invalid_params"

    # invalid type value -> handler ValueError -> invalid_params
    wrong_type = fx.client.put(
        url,
        params={"uploaded_to": "42", "type": "cover"},
        headers={**fx.keys["writer"], "Content-Type": "image/png"},
        content=b"x",
    )
    assert wrong_type.status_code == 400 and wrong_type.json()["error"] == "invalid_params"


def test_attachments_crud_and_paging(fx: Fixture) -> None:
    page = json.loads(_call(fx.client, "bookstack_attachments_list", {"count": 1, "offset": 0}))
    assert page["count"] == 1 and page["total"] == 2 and page["has_more"] is True
    assert page["attachments"][0]["id"] == 11 and page["attachments"][0]["external"] is False

    file_att = json.loads(_call(fx.client, "bookstack_attachment_get", {"attachment_id": 11}))
    assert file_att["attachment"]["name"] == "Report"
    assert "file_content" in file_att
    # Base64 file content must never enter a tool result.
    assert PAYLOAD_B64 not in _call(fx.client, "bookstack_attachment_get", {"attachment_id": 11})

    link_att = json.loads(_call(fx.client, "bookstack_attachment_get", {"attachment_id": 13}))
    assert link_att["external"] is True
    assert link_att["link"] == "https://docs.test/spec"

    created = json.loads(
        _call(
            fx.client,
            "bookstack_attachment_create",
            {"name": "Spec", "uploaded_to": 42, "link": "https://docs.test/spec"},
        )
    )
    assert created["attachment"]["id"] == 14 and created["attachment"]["external"] is True
    call = fx.upstream.calls[-1]
    assert (call.method, call.path) == ("POST", "/api/attachments")
    assert json.loads(call.content) == {
        "name": "Spec", "uploaded_to": 42, "link": "https://docs.test/spec"
    }
    assert call.authorization == "Token il-bs-id:il-bs-secret"

    updated = json.loads(
        _call(
            fx.client,
            "bookstack_attachment_update",
            {"attachment_id": 11, "name": "Q3 Report", "uploaded_to": 43},
        )
    )
    assert updated["attachment"]["name"] == "Q3 Report"
    assert json.loads(fx.upstream.calls[-1].content) == {
        "name": "Q3 Report", "uploaded_to": 43
    }

    deleted = json.loads(_call(fx.client, "bookstack_attachment_delete", {"attachment_id": 11}))
    assert deleted["deleted"] is True and deleted["id"] == 11
    assert fx.upstream.calls[-1].method == "DELETE"

    not_found = json.loads(_call(fx.client, "bookstack_attachment_get", {"attachment_id": 77}))
    assert not_found["ok"] is False and not_found["error"] == "not_found"
    invalid_link = _call(
        fx.client, "bookstack_attachment_create", {"name": "x", "uploaded_to": 42, "link": "ftp://nope"}
    )
    assert "link must be an absolute http(s) URL" in invalid_link
    empty_link = _call(
        fx.client, "bookstack_attachment_create", {"name": "x", "uploaded_to": 42, "link": ""}
    )
    assert "transfer kind" in empty_link
    nothing = _call(fx.client, "bookstack_attachment_update", {"attachment_id": 11})
    assert "Provide at least one field" in nothing


def test_attachment_transfer_roundtrip_and_errors(fx: Fixture) -> None:
    url = "/mcp/knowledge/transfer/bookstack/attachment"

    upload = fx.client.put(
        url,
        params={"uploaded_to": "42"},
        headers={**fx.keys["writer"], "Content-Type": "application/pdf",
                 "X-File-Name": "report.pdf"},
        content=PAYLOAD,
    )
    assert upload.status_code == 200, upload.text
    body = upload.json()
    assert body["ok"] is True and body["attachment"]["id"] == 14
    assert body["attachment"]["name"] == "report.pdf"
    assert body["attachment"]["external"] is False
    call = fx.upstream.calls[-1]
    assert (call.method, call.path) == ("POST", "/api/attachments")
    assert call.content_type.startswith("multipart/form-data")
    assert call.authorization == "Token alice-bs-id:alice-bs-secret"
    assert _form_field(call.content, "uploaded_to") == "42"
    assert _form_field(call.content, "name") == "report.pdf"
    assert _filename_of_file_part(call.content) == "report.pdf"
    assert PAYLOAD in call.content

    download = fx.client.get(url, params={"id": "11"}, headers=fx.keys["reader"])
    assert download.status_code == 200
    assert download.content == PAYLOAD
    assert download.headers["content-disposition"].endswith("Report.pdf")
    assert "etag" not in download.headers

    # A link attachment has no file content.
    external = fx.client.get(url, params={"id": "13"}, headers=fx.keys["reader"])
    assert external.status_code == 400
    assert external.json()["error"] == "invalid_params"

    # Unknown attachment -> upstream 404 is reported as download_failed 404.
    missing = fx.client.get(url, params={"id": "77"}, headers=fx.keys["reader"])
    assert missing.status_code == 404
    assert missing.json()["error"] == "download_failed"

    # Read scope cannot upload; upload needs the write scope.
    read_only = fx.client.put(
        url,
        params={"uploaded_to": "42"},
        headers={**fx.keys["reader"], "Content-Type": "application/pdf"},
        content=b"x",
    )
    assert read_only.status_code == 403

    # Wrong user: no bookstack credentials -> handler PermissionDeniedError -> 403.
    other = fx.client.get(url, params={"id": "11"}, headers=fx.keys["other_user"])
    assert other.status_code == 403 and other.json()["error"] == "forbidden"

    # Wrong domain membership is refused before the kind lookup.
    wrong_domain = fx.client.get(url, params={"id": "11"}, headers=fx.keys["wrong_domain"])
    assert wrong_domain.status_code == 403

    # Missing id parameter.
    missing_param = fx.client.get(url, headers=fx.keys["reader"])
    assert missing_param.status_code == 400 and missing_param.json()["error"] == "invalid_params"


def test_shelves_crud_and_paging(fx: Fixture) -> None:
    page = json.loads(_call(fx.client, "bookstack_shelves_list", {"count": 25, "offset": 0}))
    assert page["count"] == 1 and page["shelves"][0]["name"] == "Ops"

    detail = json.loads(_call(fx.client, "bookstack_shelf_get", {"shelf_id": 2}))
    assert detail["shelf"]["slug"] == "ops"
    assert detail["book_count"] == 1
    assert detail["books"][0] == {"id": 5, "name": "Ops Book", "slug": "ops-book"}

    created = json.loads(
        _call(
            fx.client,
            "bookstack_shelf_create",
            {"name": "Archive", "description": "Old docs", "tags": ["Team=Ops"], "books": [5, 6]},
        )
    )
    assert created["shelf"]["name"] == "Archive"
    call = fx.upstream.calls[-1]
    assert (call.method, call.path) == ("POST", "/api/shelves")
    assert json.loads(call.content) == {
        "name": "Archive", "description": "Old docs",
        "tags": [{"name": "Team", "value": "Ops"}], "books": [5, 6],
    }

    updated = json.loads(
        _call(fx.client, "bookstack_shelf_update", {"shelf_id": 2, "books": []})
    )
    assert updated["shelf"]["name"] == "Ops"
    assert json.loads(fx.upstream.calls[-1].content) == {"books": []}

    deleted = json.loads(_call(fx.client, "bookstack_shelf_delete", {"shelf_id": 2}))
    assert deleted["deleted"] is True and deleted["id"] == 2

    error = _call(fx.client, "bookstack_shelf_update", {"shelf_id": 2})
    assert "Provide at least one field" in error


def test_export_text_chunking_and_formats(fx: Fixture) -> None:
    first = json.loads(
        _call(fx.client, "bookstack_page_export_get", {"page_id": 42, "format": "markdown"})
    )
    assert first["type"] == "page" and first["format"] == "markdown"
    assert first["offset"] == 0 and first["returned"] == len(first["text"])
    assert first["total_chars"] == len(LONG_MARKDOWN)
    assert first["has_more"] is True and first["next_offset"] == first["returned"]
    assert first["text"] == LONG_MARKDOWN[: first["returned"]]

    # Follow every continuation page until the export is fully reassembled.
    pieces = [first["text"]]
    offset = first["next_offset"]
    while offset is not None:
        page = json.loads(
            _call(
                fx.client,
                "bookstack_page_export_get",
                {"page_id": 42, "format": "markdown", "offset": offset},
            )
        )
        assert page["offset"] == offset
        assert page["text"] == LONG_MARKDOWN[offset : offset + len(page["text"])]
        pieces.append(page["text"])
        offset = page["next_offset"]
    assert "".join(pieces) == LONG_MARKDOWN

    plain = json.loads(
        _call(fx.client, "bookstack_page_export_get", {"page_id": 42, "format": "plaintext"})
    )
    assert plain["format"] == "plaintext" and "Page text" in plain["text"]

    chapter = json.loads(_call(fx.client, "bookstack_chapter_export_get", {"chapter_id": 3}))
    assert chapter["type"] == "chapter" and "# Chapter" in chapter["text"]
    book = json.loads(_call(fx.client, "bookstack_book_export_get", {"book_id": 5}))
    assert book["type"] == "book" and "# Book" in book["text"]

    bad_format = _call(fx.client, "bookstack_page_export_get", {"page_id": 42, "format": "pdf"})
    assert "format must be one of" in bad_format
    forbidden = json.loads(_call(fx.client, "bookstack_page_export_get", {"page_id": 43}))
    assert forbidden["ok"] is False and forbidden["error"] == "upstream_forbidden"
    assert forbidden["terminal"] is True


def test_export_transfer_route(fx: Fixture) -> None:
    url = "/mcp/knowledge/transfer/bookstack/export"

    pdf = fx.client.get(url, params={"type": "book", "id": "5", "format": "pdf"},
                        headers=fx.keys["reader"])
    assert pdf.status_code == 200
    assert pdf.content == b"%PDF-1.4 mock"
    assert pdf.headers["content-type"] == "application/pdf"
    assert pdf.headers["content-disposition"].endswith("book-5.pdf")
    call = fx.upstream.calls[-1]
    assert (call.method, call.path) == ("GET", "/api/books/5/export/pdf")
    assert call.authorization == "Token alice-bs-id:alice-bs-secret"

    zip_file = fx.client.get(url, params={"type": "chapter", "id": "3", "format": "zip"},
                             headers=fx.keys["reader"])
    assert zip_file.status_code == 200
    assert zip_file.content == b"PK\x03\x04chapterzip"
    assert zip_file.headers["content-disposition"].endswith("chapter-3.zip")

    markdown = fx.client.get(url, params={"type": "page", "id": "42", "format": "markdown"},
                             headers=fx.keys["reader"])
    assert markdown.status_code == 200
    assert markdown.content.decode() == LONG_MARKDOWN
    assert markdown.headers["content-type"] == "text/markdown"

    bad_type = fx.client.get(url, params={"type": "shelf", "id": "2", "format": "pdf"},
                             headers=fx.keys["reader"])
    assert bad_type.status_code == 400 and bad_type.json()["error"] == "invalid_params"

    bad_format = fx.client.get(url, params={"type": "book", "id": "5", "format": "docx"},
                               headers=fx.keys["reader"])
    assert bad_format.status_code == 400 and bad_format.json()["error"] == "invalid_params"

    missing = fx.client.get(url, params={"type": "book", "id": "999", "format": "pdf"},
                            headers=fx.keys["reader"])
    assert missing.status_code == 404 and missing.json()["error"] == "download_failed"

    no_write_needed = fx.client.put(url, params={"type": "book", "id": "5", "format": "pdf"},
                                    headers={**fx.keys["writer"], "Content-Type": "application/pdf"},
                                    content=b"x")
    assert no_write_needed.status_code == 404  # upload is not registered for this kind


def test_transfer_info_tools(fx: Fixture) -> None:
    image_info = json.loads(_call(fx.client, "bookstack_image_transfer_info_get", {}))
    assert image_info["endpoint"] == "/mcp/knowledge/transfer/bookstack/image"
    assert image_info["required_params"] == ["name", "type", "uploaded_to"]
    assert image_info["upload"]["available"] is True
    assert image_info["upload"]["max_upload_bytes"] == 32 * 1024 * 1024
    assert image_info["upload"]["content_types"] == [
        "image/jpeg", "image/png", "image/gif", "image/webp", "image/avif",
    ]
    assert image_info["download"]["available"] is False

    attachment_info = json.loads(_call(fx.client, "bookstack_attachment_transfer_info_get", {}))
    assert attachment_info["endpoint"] == "/mcp/knowledge/transfer/bookstack/attachment"
    assert attachment_info["upload"]["available"] is True
    assert attachment_info["download"]["available"] is True

    export_info = json.loads(_call(fx.client, "bookstack_export_transfer_info_get", {}))
    assert export_info["endpoint"] == "/mcp/knowledge/transfer/bookstack/export"
    assert export_info["required_params"] == ["format", "id", "type"]
    assert export_info["download"]["available"] is True
    assert export_info["upload"]["available"] is False


def test_permission_checks_and_identity(fx: Fixture) -> None:
    # Read-only scope cannot upload images.
    denied = fx.client.put(
        "/mcp/knowledge/transfer/bookstack/image",
        params={"uploaded_to": "42"},
        headers={**fx.keys["reader"], "Content-Type": "image/png"},
        content=b"x",
    )
    assert denied.status_code == 403 and denied.json()["error"] == "forbidden"

    # Identity mismatch on a personal key is refused before any handler work.
    mismatch = fx.client.get(
        "/mcp/knowledge/transfer/bookstack/attachment",
        params={"id": "11"},
        headers={**fx.keys["writer"], "X-OpenWebUI-User-Email": "mallory@example.internal"},
    )
    assert mismatch.status_code == 403 and mismatch.json()["error"] == "identity_mismatch"

    # A user without bookstack credentials gets a configuration error, not data.
    guest_text = _call(fx.client, "bookstack_images_list", {}, headers=GUEST_HEADERS)
    assert "not configured for user guest@example.internal" in guest_text

    # Per-user isolation: alice's tools use alice's token upstream.
    alice_text = _call(
        fx.client, "bookstack_shelves_list", {}, headers=ALICE_HEADERS
    )
    assert '"shelves"' in alice_text
    assert fx.upstream.calls[-1].authorization == "Token alice-bs-id:alice-bs-secret"


