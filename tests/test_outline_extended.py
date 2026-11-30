"""Outline 1.13 extended tools: attachments, import/export, move, restore, revisions,
comments, shares and templates, plus the outline/* transfer kinds."""

from __future__ import annotations

import asyncio
import json
from dataclasses import dataclass
from typing import Any

import httpx
import pytest
from starlette.testclient import TestClient

from ilnmors_mcp import transfers
from ilnmors_mcp.access_keys import MemoryAccessKeyStore
from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app
from test_access_keys import _issue_into

AUTH_TOKEN = "outline-ext-token"
DOC = "11111111-1111-4111-8111-111111111111"
COL = "22222222-2222-4222-8222-222222222222"
PARENT = "33333333-3333-4333-8333-333333333333"
REV = "44444444-4444-4444-8444-444444444444"
COM = "55555555-5555-4555-8555-555555555555"
SHARE = "66666666-6666-4666-8666-666666666666"
TPL = "77777777-7777-4777-8777-777777777777"
ATT = "88888888-8888-4888-8888-888888888888"
MARKDOWN = "# Title\n\n" + ("0123456789" * 1000)

IL = {
    "Authorization": f"Bearer {AUTH_TOKEN}",
    "X-OpenWebUI-User-Email": "il@example.internal",
    "X-OpenWebUI-User-Role": "user",
}
GUEST = {**IL, "X-OpenWebUI-User-Email": "guest@example.internal"}


@dataclass
class Call:
    host: str
    method: str
    path: str
    body: bytes
    headers: httpx.Headers

    @property
    def json(self) -> dict[str, Any]:
        return json.loads(self.body)


def _multipart(call: Call) -> list[tuple[str, bytes]]:
    ctype = call.headers["content-type"]
    boundary = ctype.split("boundary=", 1)[1]
    parts = []
    for seg in call.body.split(f"--{boundary}".encode())[1:-1]:
        head, _, payload = seg.lstrip(b"\r\n").partition(b"\r\n\r\n")
        name = head.split(b'name="', 1)[1].split(b'"', 1)[0].decode()
        parts.append((name, payload.removesuffix(b"\r\n")))
    return parts


class Upstream:
    def __init__(self) -> None:
        self.calls: list[Call] = []
        self.mode = "post"  # post | put | s3
        self.fail: dict[str, int] = {}

    def handler(self, request: httpx.Request) -> httpx.Response:
        call = Call(request.url.host, request.method, request.url.path, request.content, request.headers)
        self.calls.append(call)
        path = request.url.path
        if call.host == "s3.local":
            return httpx.Response(204)
        if path in self.fail:
            return httpx.Response(self.fail[path], json={"ok": False, "error": "bad"})
        if path == "/api/files.create":
            return httpx.Response(200, json={"success": True})
        if not path.startswith("/api/"):
            return httpx.Response(404)
        method = path[len("/api/"):]
        body = call.json if request.headers.get("content-type", "").startswith("application/json") and request.content else {}
        att = {"id": ATT, "name": "pic.png", "url": f"/api/attachments.redirect?id={ATT}"}
        doc = {"id": DOC, "title": "Doc", "collectionId": COL, "parentDocumentId": body.get("parentDocumentId"),
               "publishedAt": None, "updatedAt": "t", "url": "/doc/x"}
        if method == "attachments.create":
            if self.mode == "put":
                return httpx.Response(200, json={"data": {"mode": "put", "url": "http://s3.local/bucket/key",
                                                          "headers": {"Content-Type": body["contentType"], "x-amz-acl": "private",
                                                                      "Content-Length": "1"}, "attachment": att}})
            if self.mode == "s3":
                return httpx.Response(200, json={"data": {"mode": "post", "uploadUrl": "http://s3.local/bucket",
                                                          "form": {"key": "uploads/k", "Content-Type": body["contentType"]},
                                                          "attachment": att}})
            return httpx.Response(200, json={"data": {"mode": "post", "uploadUrl": "/api/files.create",
                                                      "form": {"key": "uploads/k", "signature": "sig"}, "attachment": att}})
        if method == "documents.import":
            return httpx.Response(200, json={"data": doc})
        if method == "documents.export":
            return httpx.Response(200, json={"data": MARKDOWN})
        if method == "documents.info":
            return httpx.Response(200, json={"data": {"id": DOC, "title": "My Doc / 1"}})
        if method == "documents.move":
            return httpx.Response(200, json={"data": {"documents": [doc], "collections": []}})
        if method == "documents.restore":
            return httpx.Response(200, json={"data": doc})
        if method == "documents.templatize":
            return httpx.Response(200, json={"data": {"id": TPL, "title": "T", "collectionId": body.get("collectionId"), "publishedAt": None}})
        if method == "documents.create":
            return httpx.Response(200, json={"data": doc})
        if method == "revisions.list":
            return httpx.Response(200, json={"pagination": {"offset": body["offset"], "limit": body["limit"]},
                                             "data": [{"id": REV, "documentId": DOC, "title": "Doc", "text": MARKDOWN,
                                                       "createdBy": {"name": "Il"}, "createdAt": "t"}] * body["limit"]})
        if method == "revisions.info":
            return httpx.Response(200, json={"data": {"id": REV, "documentId": DOC, "title": "Doc", "text": MARKDOWN}})
        if method == "comments.list":
            return httpx.Response(200, json={"pagination": {"offset": body["offset"], "limit": body["limit"], "total": 3},
                                             "data": [_comment("hi")]})
        if method in ("comments.create", "comments.update"):
            return httpx.Response(200, json={"data": _comment(body["text"])})
        if method in ("comments.delete", "shares.revoke"):
            return httpx.Response(200, json={"success": True})
        if method == "shares.list":
            return httpx.Response(200, json={"pagination": {"offset": body["offset"], "limit": body["limit"], "total": 2},
                                             "data": [_share()]})
        if method == "shares.create":
            return httpx.Response(200, json={"data": _share(published=body["published"])})
        if method == "templates.list":
            return httpx.Response(200, json={"pagination": {"offset": body["offset"], "limit": body["limit"], "total": 1},
                                             "data": [{"id": TPL, "title": "T", "data": {"big": "x"}, "collectionId": COL}]})
        return httpx.Response(404, json={"error": "not_found"})


def _comment(text: str) -> dict[str, Any]:
    return {"id": COM, "documentId": DOC, "parentCommentId": None, "createdBy": {"name": "Il"},
            "data": {"type": "doc", "content": [{"type": "paragraph", "content": [{"type": "text", "text": text}]},
                                                {"type": "paragraph", "content": [{"type": "text", "text": "two"}]}]}}


def _share(published: bool = True) -> dict[str, Any]:
    return {"id": SHARE, "documentId": DOC, "published": published, "includeChildDocuments": False,
            "url": "http://outline.local/s/abc", "createdBy": {"name": "Il"}}


def _cfg(require_user_header: bool = True) -> AppConfig:
    return AppConfig(
        server=ServerConfig(auth_token=AUTH_TOKEN, require_user_header=require_user_header,
                            default_user="il@example.internal", default_role="user"),
        users={"il@example.internal": {"outline": {"token": "il-secret-token"}}},
        services={"outline": {"base_url": "http://outline.local"}},
    )


def _call(client: TestClient, name: str, args: dict[str, Any], headers: dict[str, str] = IL) -> str:
    resp = client.post("/mcp/knowledge", headers={**headers, "Accept": "application/json, text/event-stream",
                                                   "Content-Type": "application/json"},
                       json={"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                             "params": {"name": name, "arguments": args}})
    assert resp.status_code == 200, resp.text
    return resp.json()["result"]["content"][0]["text"]


def _tools(client: TestClient) -> dict[str, dict[str, Any]]:
    resp = client.post("/mcp/knowledge", headers={**IL, "Accept": "application/json, text/event-stream",
                                                   "Content-Type": "application/json"},
                       json={"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
    return {t["name"]: t for t in resp.json()["result"]["tools"]}


@pytest.fixture
def env():
    transfers.clear()
    upstream = Upstream()
    store = MemoryAccessKeyStore()
    keys = {}
    for name, owner, scopes in [("writer", "il@example.internal", ("read", "write")),
                                ("reader", "il@example.internal", ("read",)),
                                ("other", "bob@example.internal", ("read", "write"))]:
        key, record = _issue_into(store, owner=owner, role="user", kind="personal",
                                  domains=("knowledge",), scopes=scopes)
        asyncio.run(store.create(record))
        keys[name] = {"Authorization": "Bearer " + key}
    app = build_app(_cfg(False), access_key_store=store, transport=httpx.MockTransport(upstream.handler))
    try:
        with TestClient(app) as client:
            yield client, upstream, keys
    finally:
        transfers.clear()


def _tool_client(upstream: Upstream) -> TestClient:
    return TestClient(build_app(_cfg(), transport=httpx.MockTransport(upstream.handler)))


def _last(upstream: Upstream, path: str) -> Call:
    return [c for c in upstream.calls if c.path == path][-1]


NEW_READ = {"outline_attachment_transfer_info_get", "outline_import_transfer_info_get",
            "outline_export_transfer_info_get", "outline_document_export", "outline_revisions_list",
            "outline_revision_get", "outline_comments_list", "outline_shares_list", "outline_templates_list"}
NEW_WRITE = {"outline_document_move", "outline_document_restore", "outline_comment_create",
             "outline_comment_update", "outline_comment_delete", "outline_share_create",
             "outline_share_revoke", "outline_document_template_create",
             "outline_document_from_template_create"}


def test_annotations_and_naming() -> None:
    with _tool_client(Upstream()) as client:
        tools = _tools(client)
    for name in NEW_READ:
        assert tools[name]["annotations"]["readOnlyHint"] is True, name
    for name in NEW_WRITE:
        assert tools[name]["annotations"]["readOnlyHint"] is False, name
    assert tools["outline_comment_delete"]["annotations"]["destructiveHint"] is True
    assert tools["outline_share_revoke"]["annotations"]["destructiveHint"] is True
    assert tools["outline_comment_create"]["annotations"]["destructiveHint"] is False
    assert tools["outline_document_restore"]["annotations"]["idempotentHint"] is True
    for name in (NEW_READ | NEW_WRITE) - {"outline_document_from_template_create"}:  # name fixed by the task
        assert name.split("_")[-1] in {"get", "list", "create", "update", "delete", "move", "restore",
                                       "revoke", "export"}, name


def test_move_restore_templates_and_validation() -> None:
    up = Upstream()
    with _tool_client(up) as client:
        out = json.loads(_call(client, "outline_document_move",
                               {"document_id": DOC, "parent_document_id": PARENT, "index": 2}))
        assert out["moved"] is True and out["documents"][0]["id"] == DOC
        assert _last(up, "/api/documents.move").json == {"id": DOC, "parentDocumentId": PARENT, "index": 2}
        assert "collection_id or parent_document_id is required" in _call(client, "outline_document_move", {"document_id": DOC})
        out = json.loads(_call(client, "outline_document_move", {"document_id": DOC, "collection_id": COL}))
        assert _last(up, "/api/documents.move").json == {"id": DOC, "collectionId": COL}

        out = json.loads(_call(client, "outline_document_restore", {"document_id": DOC, "revision_id": REV}))
        assert out["restored"] is True
        assert _last(up, "/api/documents.restore").json == {"id": DOC, "revisionId": REV}
        _call(client, "outline_document_restore", {"document_id": DOC})
        assert _last(up, "/api/documents.restore").json == {"id": DOC}

        out = json.loads(_call(client, "outline_templates_list", {"collection_id": COL, "query": "t", "limit": 1}))
        assert out["total"] == 1 and out["has_more"] is False
        assert out["templates"][0] == {"id": TPL, "title": "T", "collectionId": COL, "publishedAt": None,
                                       "updatedAt": None, "url": None}
        assert _last(up, "/api/templates.list").json == {"limit": 1, "offset": 0, "collectionId": COL, "query": "t"}

        out = json.loads(_call(client, "outline_document_template_create",
                               {"document_id": DOC, "collection_id": COL, "publish": True}))
        assert out["template"]["id"] == TPL
        assert _last(up, "/api/documents.templatize").json == {"id": DOC, "publish": True, "collectionId": COL}

        out = json.loads(_call(client, "outline_document_from_template_create",
                               {"template_id": TPL, "title": "New", "collection_id": COL, "publish": True}))
        assert out["created"] is True
        assert _last(up, "/api/documents.create").json == {"templateId": TPL, "publish": True, "title": "New",
                                                           "collectionId": COL}
        err = _call(client, "outline_document_from_template_create", {"template_id": TPL, "publish": True})
        assert "requires collection_id or parent_document_id" in err
        assert up.calls[-1].path == "/api/documents.create" and err  # no extra upstream call for the failed one
        assert len([c for c in up.calls if c.path == "/api/documents.create"]) == 1


def test_export_revisions_chunking_and_paging() -> None:
    up = Upstream()
    with _tool_client(up) as client:
        first = json.loads(_call(client, "outline_document_export", {"document_id": DOC, "chunk_size": 3000}))
        assert first["total_chars"] == len(MARKDOWN) and first["offset"] == 0
        assert first["has_more"] is True and first["next_offset"] == len(first["text"])
        text = first["text"]
        nxt = first["next_offset"]
        while nxt is not None:
            page = json.loads(_call(client, "outline_document_export",
                                    {"document_id": DOC, "offset": nxt, "chunk_size": 3000}))
            text += page["text"]
            nxt = page["next_offset"]
        assert text == MARKDOWN

        rev = json.loads(_call(client, "outline_revision_get", {"revision_id": REV, "offset": 5, "chunk_size": 100}))
        assert rev["text"] == MARKDOWN[5:105] and rev["next_offset"] == 105 and rev["revision"]["id"] == REV
        assert "text" not in rev["revision"]
        assert _last(up, "/api/revisions.info").json == {"id": REV}

        listed = json.loads(_call(client, "outline_revisions_list", {"document_id": DOC, "limit": 2, "offset": 4}))
        assert listed["returned"] == 2 and listed["has_more"] is True and listed["next_offset"] == 6
        assert "text" not in listed["revisions"][0] and listed["revisions"][0]["createdBy"] == "Il"
        assert _last(up, "/api/revisions.list").json == {"documentId": DOC, "limit": 2, "offset": 4}
        assert "limit must be between" in _call(client, "outline_revisions_list", {"document_id": DOC, "limit": 0})
        assert "chunk_size must be between" in _call(client, "outline_document_export",
                                                      {"document_id": DOC, "chunk_size": 10**7})


def test_comments_shares_crud_and_paging() -> None:
    up = Upstream()
    with _tool_client(up) as client:
        listed = json.loads(_call(client, "outline_comments_list", {"document_id": DOC, "limit": 1}))
        assert listed["total"] == 3 and listed["has_more"] is True and listed["next_offset"] == 1
        assert listed["comments"][0]["text"] == "hi\ntwo" and listed["comments"][0]["createdBy"] == "Il"
        assert _last(up, "/api/comments.list").json == {"limit": 1, "offset": 0, "documentId": DOC}

        out = json.loads(_call(client, "outline_comment_create",
                               {"document_id": DOC, "text": "**bold**", "parent_comment_id": COM}))
        assert out["created"] is True
        assert _last(up, "/api/comments.create").json == {"documentId": DOC, "text": "**bold**", "parentCommentId": COM}
        out = json.loads(_call(client, "outline_comment_update", {"comment_id": COM, "text": "new"}))
        assert out["updated"] is True and out["comment"]["text"].startswith("new")
        assert _last(up, "/api/comments.update").json == {"id": COM, "text": "new"}
        deleted = json.loads(_call(client, "outline_comment_delete", {"comment_id": COM}))
        assert deleted["deleted"] is True and deleted["id"] == COM
        assert "text is required" in _call(client, "outline_comment_create", {"document_id": DOC, "text": "  "})

        shares = json.loads(_call(client, "outline_shares_list", {"limit": 1, "query": "x"}))
        assert shares["total"] == 2 and shares["next_offset"] == 1
        assert "createdBy" not in shares["shares"][0]
        assert _last(up, "/api/shares.list").json == {"limit": 1, "offset": 0, "query": "x"}
        out = json.loads(_call(client, "outline_share_create",
                               {"document_id": DOC, "published": True, "include_child_documents": True}))
        assert out["share"]["published"] is True
        assert _last(up, "/api/shares.create").json == {"documentId": DOC, "published": True, "includeChildDocuments": True}
        revoked = json.loads(_call(client, "outline_share_revoke", {"share_id": SHARE}))
        assert revoked["revoked"] is True and revoked["id"] == SHARE
        assert _last(up, "/api/shares.revoke").json == {"id": SHARE}


def test_upstream_errors_are_mapped_and_hide_token() -> None:
    up = Upstream()
    up.fail = {"/api/shares.create": 403, "/api/comments.list": 500, "/api/documents.move": 404}
    with _tool_client(up) as client:
        for name, args in [("outline_share_create", {"document_id": DOC}),
                           ("outline_comments_list", {}),
                           ("outline_document_move", {"document_id": DOC, "collection_id": COL})]:
            out = _call(client, name, args)
            assert json.loads(out)["ok"] is False and "il-secret-token" not in out
        assert "403" in _call(client, "outline_share_create", {"document_id": DOC})


def test_transfer_info_tools() -> None:
    with _tool_client(Upstream()) as client:
        att = json.loads(_call(client, "outline_attachment_transfer_info_get", {}))
        assert att["endpoint"] == "/mcp/knowledge/transfer/outline/attachment"
        assert att["upload"]["available"] is True and att["download"]["available"] is False
        imp = json.loads(_call(client, "outline_import_transfer_info_get", {}))
        assert imp["endpoint"] == "/mcp/knowledge/transfer/outline/import"
        assert {"collection_id", "parent_document_id", "publish"} <= set(imp["params"])
        exp = json.loads(_call(client, "outline_export_transfer_info_get", {}))
        assert exp["endpoint"] == "/mcp/knowledge/transfer/outline/export" and exp["download"]["available"] is True


def test_attachment_upload_local_relative_url(env) -> None:
    client, up, keys = env
    data = b"\x89PNG fake image bytes" * 20
    resp = client.put("/mcp/knowledge/transfer/outline/attachment", params={"document_id": DOC},
                      headers={**keys["writer"], "Content-Type": "image/png", "X-File-Name": "pic.png"}, content=data)
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["attachment_id"] == ATT and body["url"] == f"/api/attachments.redirect?id={ATT}"
    assert body["markdown"] == f"![pic.png](/api/attachments.redirect?id={ATT})"
    assert len(resp.content) < 600 and "base64" not in resp.text
    create = _last(up, "/api/attachments.create")
    assert create.json == {"name": "pic.png", "contentType": "image/png", "size": len(data), "documentId": DOC}
    assert create.headers["authorization"] == "Bearer il-secret-token"
    upload = _last(up, "/api/files.create")
    assert upload.host == "outline.local"
    assert upload.headers["authorization"] == "Bearer il-secret-token"
    assert int(upload.headers["content-length"]) == len(upload.body)
    parts = _multipart(upload)
    assert [n for n, _ in parts] == ["key", "signature", "file"]  # file last
    assert parts[-1][1] == data and dict(parts)["key"] == b"uploads/k"


def test_attachment_upload_absolute_s3_url_and_put_mode(env) -> None:
    client, up, keys = env
    up.mode = "s3"
    resp = client.put("/mcp/knowledge/transfer/outline/attachment",
                      headers={**keys["writer"], "Content-Type": "application/pdf", "X-File-Name": "a [b].pdf"},
                      content=b"%PDF-1.4 body")
    assert resp.status_code == 200, resp.text
    assert resp.json()["markdown"] == f"[a (b).pdf](/api/attachments.redirect?id={ATT})"
    assert "documentId" not in _last(up, "/api/attachments.create").json
    s3 = [c for c in up.calls if c.host == "s3.local"][-1]
    assert (s3.method, s3.path) == ("POST", "/bucket")
    assert "authorization" not in s3.headers  # never leak the Outline token to storage
    assert int(s3.headers["content-length"]) == len(s3.body)
    assert [n for n, _ in _multipart(s3)] == ["key", "Content-Type", "file"]

    up.mode = "put"
    resp = client.put("/mcp/knowledge/transfer/outline/attachment",
                      headers={**keys["writer"], "Content-Type": "text/plain", "X-File-Name": "n.txt"},
                      content=b"hello")
    assert resp.status_code == 200, resp.text
    put = [c for c in up.calls if c.host == "s3.local"][-1]
    assert (put.method, put.path, put.body) == ("PUT", "/bucket/key", b"hello")
    assert put.headers["content-length"] == "5" and put.headers["x-amz-acl"] == "private"
    assert "authorization" not in put.headers


def test_attachment_upload_errors_and_permissions(env) -> None:
    client, up, keys = env
    url = "/mcp/knowledge/transfer/outline/attachment"
    base = {"Content-Type": "text/plain"}
    assert client.put(url, headers={**keys["reader"], **base, "X-File-Name": "a.txt"}, content=b"x").status_code == 403
    assert client.put(url, headers={**keys["other"], **base, "X-File-Name": "a.txt"}, content=b"x").status_code == 403
    assert not any(c.path == "/api/attachments.create" for c in up.calls)
    assert client.put(url, headers={**keys["writer"], **base}, content=b"x").json()["error"] == "invalid_params"
    up.fail["/api/attachments.create"] = 403
    assert client.put(url, headers={**keys["writer"], **base, "X-File-Name": "a.txt"}, content=b"x").status_code == 403
    up.fail["/api/attachments.create"] = 500
    assert client.put(url, headers={**keys["writer"], **base, "X-File-Name": "a.txt"}, content=b"x").status_code == 502
    del up.fail["/api/attachments.create"]
    up.fail["/api/files.create"] = 500
    assert client.put(url, headers={**keys["writer"], **base, "X-File-Name": "a.txt"}, content=b"x").status_code == 502


def test_import_upload(env) -> None:
    client, up, keys = env
    url = "/mcp/knowledge/transfer/outline/import"
    resp = client.put(url, params={"collection_id": COL, "publish": "true"},
                      headers={**keys["writer"], "Content-Type": "text/markdown", "X-File-Name": "note.md"},
                      content=b"# Hello")
    assert resp.status_code == 200, resp.text
    assert resp.json()["document"]["id"] == DOC and resp.json()["imported"] is True
    call = _last(up, "/api/documents.import")
    assert call.headers["authorization"] == "Bearer il-secret-token"
    assert int(call.headers["content-length"]) == len(call.body)
    parts = _multipart(call)
    assert parts == [("collectionId", COL.encode()), ("publish", b"true"), ("file", b"# Hello")]
    assert b'filename="note.md"' in call.body and b"Content-Type: text/markdown" in call.body

    # octet-stream falls back to the extension; parent document target; default publish=false
    resp = client.put(url, params={"parent_document_id": PARENT},
                      headers={**keys["writer"], "Content-Type": "application/octet-stream", "X-File-Name": "x.docx"},
                      content=b"PK\x03\x04")
    assert resp.status_code == 200
    call = _last(up, "/api/documents.import")
    assert b"wordprocessingml.document" in call.body
    assert [n for n, _ in _multipart(call)] == ["parentDocumentId", "publish", "file"]

    n = len(up.calls)
    assert client.put(url, headers={**keys["writer"], "Content-Type": "text/plain", "X-File-Name": "a.txt"},
                      content=b"x").status_code == 400  # no target
    assert client.put(url, params={"collection_id": COL}, headers={**keys["writer"], "Content-Type": "application/octet-stream",
                                                                     "X-File-Name": "a.bin"}, content=b"x").status_code == 400
    assert client.put(url, params={"collection_id": COL}, headers={**keys["writer"], "Content-Type": "image/png",
                                                                     "X-File-Name": "a.png"}, content=b"x").status_code == 415
    assert client.put(url, params={"collection_id": COL}, headers={**keys["reader"], "Content-Type": "text/plain",
                                                                     "X-File-Name": "a.txt"}, content=b"x").status_code == 403
    assert client.put(url, params={"collection_id": COL, "publish": "maybe"},
                      headers={**keys["writer"], "Content-Type": "text/plain", "X-File-Name": "a.txt"},
                      content=b"x").status_code == 400
    assert len(up.calls) == n
    up.fail["/api/documents.import"] = 400
    assert client.put(url, params={"collection_id": COL}, headers={**keys["writer"], "Content-Type": "text/plain",
                                                                     "X-File-Name": "a.txt"}, content=b"x").status_code == 502


def test_export_download(env) -> None:
    client, up, keys = env
    url = "/mcp/knowledge/transfer/outline/export"
    resp = client.get(url, params={"id": DOC}, headers=keys["reader"])
    assert resp.status_code == 200
    assert resp.content == MARKDOWN.encode() and resp.headers["content-type"] == "text/markdown"
    assert resp.headers["content-disposition"] == "attachment; filename*=UTF-8''My-Doc-1.md"
    assert _last(up, "/api/documents.export").json == {"id": DOC}
    assert client.get(url, headers=keys["reader"]).status_code == 400
    assert client.get(url, params={"id": DOC}, headers=keys["other"]).status_code == 403
    up.fail["/api/documents.export"] = 404
    gone = client.get(url, params={"id": DOC}, headers=keys["reader"])
    assert gone.status_code == 404 and gone.json()["error"] == "download_failed"
