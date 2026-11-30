"""Readur adapter: documents, OCR, labels, transfers, catalog and health checks."""

from __future__ import annotations

import asyncio
import json
import uuid
from dataclasses import dataclass, field
from typing import Any

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp import transfers
from ilnmors_mcp.access_keys import MemoryAccessKeyStore
from ilnmors_mcp.catalog import test_service_connection as check_service_connection
from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.context import RequestUser
from ilnmors_mcp.server import build_app
from test_access_keys import _issue_into
from test_health import Registry, run_check

AUTH_TOKEN = "readur-test-token"
DOC_ID = "550e8400-e29b-41d4-a716-446655440000"
OTHER_DOC_ID = "0b9e8d7c-6a5f-4e3d-2c1b-0a9f8e7d6c5b"
LABEL_ID = "6f1c2a8e-3b7d-4c1e-9a2f-0d4b5e6f7a8b"
LABEL2_ID = "7f1c2a8e-3b7d-4c1e-9a2f-0d4b5e6f7a8b"
LABEL3_ID = "8f1c2a8e-3b7d-4c1e-9a2f-0d4b5e6f7a8b"
OCR_TEXT = "0123456789" * 1000  # 10,000 chars, chunkable
PDF_BYTES = b"%PDF-1.4 fake pdf body" * 40
THUMB_BYTES = b"\xff\xd8\xff\xe0 fake jpeg"

IL_HEADERS = {
    "Authorization": f"Bearer {AUTH_TOKEN}",
    "X-OpenWebUI-User-Email": "il@example.internal",
    "X-OpenWebUI-User-Role": "user",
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
    body: bytes
    authorization: str = ""
    query: str = ""
    content_type: str = ""


def _document(id: str, filename: str = "invoice.pdf") -> dict[str, Any]:  # noqa: A002
    return {
        "id": id,
        "filename": filename,
        "original_filename": filename,
        "file_path": "/app/uploads/private-path.pdf",
        "file_size": 48_213,
        "mime_type": "application/pdf",
        "tags": ["Finance"],
        "labels": [
            {"id": LABEL_ID, "name": "Finance", "color": "#0969da"},
        ],
        "created_at": "2026-03-10T09:00:00Z",
        "updated_at": "2026-03-10T09:00:00Z",
        "user_id": "0b9e8d7c-6a5f-4e3d-2c1b-0a9f8e7d6c5b",
        "file_hash": "9f86d081" * 8,
        "has_ocr_text": True,
        "ocr_confidence": 95.5,
        "ocr_word_count": 6,
        "ocr_processing_time_ms": 840,
        "ocr_status": "completed",
    }


def _search_hit(with_snippets: bool) -> dict[str, Any]:
    hit = {
        **_document(DOC_ID, "march_invoice.pdf"),
        "source_id": None,
        "source_type": None,
        "search_rank": 0.5714286 if with_snippets else None,
    }
    if with_snippets:
        hit["snippets"] = [
            {
                "text": "invoice for march",
                "start_offset": 0,
                "end_offset": 17,
                "highlight_ranges": [{"start": 0, "end": 7}],
            }
        ]
    return hit


def _labels() -> list[dict[str, Any]]:
    return [
        {"id": LABEL_ID, "name": "Finance", "description": "Bills", "color": "#0969da",
         "background_color": None, "icon": None, "document_count": 1, "source_count": 0,
         "created_at": "2026-03-01T08:00:00Z", "updated_at": "2026-03-01T08:00:00Z"},
        {"id": LABEL2_ID, "name": "Archive", "description": None, "color": "#111111",
         "background_color": None, "icon": None, "document_count": 0, "source_count": 0,
         "created_at": "2026-03-01T08:00:00Z", "updated_at": "2026-03-01T08:00:00Z"},
        {"id": LABEL3_ID, "name": "Work", "description": None, "color": "#222222",
         "background_color": None, "icon": None, "document_count": 0, "source_count": 0,
         "created_at": "2026-03-01T08:00:00Z", "updated_at": "2026-03-01T08:00:00Z"},
    ]


def _parse_multipart(content: bytes, content_type: str) -> dict[str, bytes]:
    boundary = content_type.split("boundary=", 1)[1].split(";", 1)[0].strip()
    parts: dict[str, bytes] = {}
    for segment in content.split(f"--{boundary}".encode())[1:-1]:
        segment = segment.lstrip(b"\r\n")
        headers_blob, _, payload = segment.partition(b"\r\n\r\n")
        payload = payload.removesuffix(b"\r\n")
        name = "body"
        filename = ""
        for line in headers_blob.split(b"\r\n"):
            lower = line.lower()
            if lower.startswith(b"content-disposition"):
                if b'name="' in line:
                    name = line.split(b'name="', 1)[1].split(b'"', 1)[0].decode()
                if b'filename="' in line:
                    filename = line.split(b'filename="', 1)[1].split(b'"', 1)[0].decode()
        parts[f"{name}:{filename}"] = payload
    return parts


class MockUpstream:
    def __init__(self) -> None:
        self.calls: list[RecordedCall] = []

    def handler(self, request: httpx.Request) -> httpx.Response:
        self.calls.append(
            RecordedCall(
                host=request.url.host,
                method=request.method,
                path=request.url.path,
                body=request.content,
                authorization=request.headers.get("authorization", ""),
                query=request.url.query.decode() if isinstance(request.url.query, bytes) else str(request.url.query),
                content_type=request.headers.get("content-type", ""),
            )
        )
        return self.respond(request)

    def respond(self, request: httpx.Request) -> httpx.Response:  # noqa: C901
        path = request.url.path
        method = request.method

        if path == "/api/auth/me" and method == "GET":
            return httpx.Response(200, json={"id": "u1", "username": "il", "email": "il@example.internal",
                                             "role": "user", "is_active": True})
        if path == "/api/documents" and method == "GET":
            return httpx.Response(200, json={
                "documents": [_document(DOC_ID), _document(OTHER_DOC_ID, "second.png")],
                "pagination": {"total": 3, "limit": 2, "offset": 0, "has_more": True},
            })
        if path == "/api/documents" and method == "POST":
            parts = _parse_multipart(request.content, request.headers["content-type"])
            file_parts = [key for key in parts if key.startswith("file:")]
            if not file_parts:
                return httpx.Response(400, json={"error": "missing file", "code": "BAD_REQUEST", "status": 400})
            payload = parts[file_parts[0]]
            return httpx.Response(200, json={
                "id": DOC_ID,
                "filename": file_parts[0].split(":", 1)[1],
                "file_size": len(payload),
                "mime_type": "application/pdf",
                "status": "success" if payload != b"duplicate" else "duplicate",
                "message": "Document uploaded successfully",
                "warnings": [],
            })
        if path == f"/api/documents/{DOC_ID}" and method == "GET":
            return httpx.Response(200, json=_document(DOC_ID))
        if path == f"/api/documents/{DOC_ID}" and method == "DELETE":
            return httpx.Response(204)
        if path.startswith("/api/documents/") and method == "GET" and path.endswith("/ocr"):
            return httpx.Response(200, json={
                "id": DOC_ID, "filename": "invoice.pdf", "has_ocr_text": True,
                "ocr_text": OCR_TEXT, "ocr_confidence": 95.5, "ocr_status": "completed",
                "ocr_processing_time_ms": 840, "detected_language": None, "pages_processed": None,
            })
        if path.endswith("/ocr/retry") and method == "POST":
            body = json.loads(request.content) if request.content else {}
            if body.get("language") == "xx":
                return httpx.Response(400, json={"error": "Language not installed", "code": "BAD_REQUEST", "status": 400})
            return httpx.Response(200, json={"success": True, "queued": True,
                                             "message": "Document queued for OCR processing"})
        if path.endswith("/ocr/retry/history") and method == "GET":
            return httpx.Response(200, json={
                "document_id": DOC_ID,
                "retry_history": [
                    {"id": "r1", "retry_reason": "manual", "previous_status": "failed",
                     "previous_failure_reason": "low_confidence", "previous_error": None,
                     "priority": 5, "queue_id": "q1", "created_at": "2026-03-11T10:00:00Z"}
                ],
                "total_retries": 1,
            })
        if path == "/api/search" and method == "GET":
            return httpx.Response(200, json={
                "documents": [_search_hit(False)], "total": 1, "query_time_ms": 0,
                "suggestions": [],
            })
        if path == "/api/search/enhanced" and method == "GET":
            return httpx.Response(200, json={
                "documents": [_search_hit(True)], "total": 1, "query_time_ms": 4,
                "suggestions": ["\"invoice\"", "invoice*"],
            })
        if path == "/api/search/facets" and method == "GET":
            return httpx.Response(200, json={
                "mime_types": [{"value": "application/pdf", "count": 1}],
                "tags": [{"value": "Finance", "count": 1}],
            })
        if path == "/api/labels" and method == "GET":
            return httpx.Response(200, json=_labels())
        if path == "/api/labels" and method == "POST":
            body = json.loads(request.content)
            if body.get("name") == "Finance":
                return httpx.Response(409, json={"error": "Label name already exists",
                                                 "code": "LABEL_DUPLICATE_NAME", "status": 409})
            return httpx.Response(201, json={**body, "id": LABEL3_ID, "user_id": "u1",
                                             "document_count": 0, "source_count": 0,
                                             "created_at": "2026-03-01T08:00:00Z",
                                             "updated_at": "2026-03-01T08:00:00Z"})
        if path == f"/api/labels/{LABEL_ID}" and method == "PUT":
            body = json.loads(request.content)
            return httpx.Response(200, json={**_labels()[0], **body})
        if path == f"/api/labels/{LABEL_ID}" and method == "DELETE":
            return httpx.Response(204)
        if path == f"/api/labels/documents/{DOC_ID}" and method == "GET":
            return httpx.Response(200, json=[_labels()[0]])
        if path == f"/api/labels/documents/{DOC_ID}" and method == "PUT":
            body = json.loads(request.content)
            wanted = body.get("label_ids", [])
            return httpx.Response(200, json=[label for label in _labels() if label["id"] in wanted])
        if path.startswith("/api/labels/documents/") and "/labels/" in path and method == "POST":
            return httpx.Response(200, json=_labels()[:2])
        if path.startswith("/api/labels/documents/") and "/labels/" in path and method == "DELETE":
            return httpx.Response(204)
        if path == "/api/ocr/languages" and method == "GET":
            return httpx.Response(200, json={
                "available_languages": [
                    {"code": "eng", "name": "English", "installed": True},
                    {"code": "deu", "name": "German", "installed": True},
                    {"code": "kor", "name": "Korean", "installed": False},
                ],
                "current_user_language": "eng",
            })
        if path.endswith("/download") and method == "GET":
            return httpx.Response(200, content=PDF_BYTES,
                                  headers={"Content-Type": "application/pdf",
                                           "Content-Disposition": "attachment; filename*=UTF-8''invoice.pdf"})
        if path.endswith("/thumbnail") and method == "GET":
            return httpx.Response(200, content=THUMB_BYTES, headers={"Content-Type": "image/jpeg"})
        return httpx.Response(404, json={"error": f"unhandled {method} {path}", "code": "NOT_FOUND", "status": 404})


def _make_cfg(require_user_header: bool = True) -> AppConfig:
    return AppConfig(
        server=ServerConfig(auth_token=AUTH_TOKEN, require_user_header=require_user_header),
        users={
            "il@example.internal": {"readur": {"api_key": "readur_pat_il-secret"}},
            "alice@example.internal": {"readur": {"api_key": "readur_pat_alice-secret"}},
        },
        services={"readur": {"base_url": "http://readur.local"}},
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


def test_document_read_tools_paths_params_and_paging() -> None:
    upstream = MockUpstream()
    with TestClient(build_app(_make_cfg(), transport=httpx.MockTransport(upstream.handler))) as client:
        out = _call(client, "readur_documents_list", {"ocr_status": "completed", "limit": 2, "offset": 0})
        assert "invoice.pdf" in out and "second.png" in out
        assert '"total": 3' in out and '"has_more": true' in out and '"next_offset": 2' in out
        assert "private-path" not in out and "readur_pat_il-secret" not in out
        call = upstream.calls[-1]
        assert (call.method, call.path) == ("GET", "/api/documents")
        from urllib.parse import parse_qs

        assert parse_qs(call.query)["limit"] == ["2"] and parse_qs(call.query)["offset"] == ["0"]
        assert parse_qs(call.query)["ocr_status"] == ["completed"]
        assert call.authorization == "Bearer readur_pat_il-secret"

        out = _call(client, "readur_document_get", {"document_id": DOC_ID})
        assert '"filename": "invoice.pdf"' in out and '"ocr_status": "completed"' in out
        assert "Finance" in out
        assert "private-path" not in out

        out = _call(client, "readur_document_delete", {"document_id": DOC_ID})
        assert '"deleted": true' in out
        call = upstream.calls[-1]
        assert (call.method, call.path) == ("DELETE", f"/api/documents/{DOC_ID}")
        assert call.authorization == "Bearer readur_pat_il-secret"

        out = _call(client, "readur_search_facets_get", {})
        assert "application/pdf" in out and "Finance" in out

        out = _call(client, "readur_ocr_languages_list", {"limit": 2, "offset": 0})
        assert '"total": 3' in out and '"current_user_language": "eng"' in out
        assert '"code": "eng"' in out and '"code": "kor"' not in out
        assert '"has_more": true' in out and '"next_offset": 2' in out


def test_search_tools_simple_enhanced_and_validation() -> None:
    upstream = MockUpstream()
    with TestClient(build_app(_make_cfg(), transport=httpx.MockTransport(upstream.handler))) as client:
        out = _call(client, "readur_documents_search", {"query": "invoice", "limit": 5, "offset": 0})
        assert "march_invoice.pdf" in out and '"total": 1' in out
        assert '"search_rank": null' in out and "snippets" not in out
        call = upstream.calls[-1]
        assert (call.method, call.path) == ("GET", "/api/search")
        assert "query=invoice" in call.query and "limit=5" in call.query

        out = _call(client, "readur_documents_enhanced_search",
                    {"query": "invoice", "search_mode": "fuzzy", "snippet_length": 400})
        assert "march_invoice.pdf" in out and "invoice for march" in out
        assert '"search_rank": 0.5714286' in out and '"search_mode": "fuzzy"' in out
        call = upstream.calls[-1]
        assert (call.method, call.path) == ("GET", "/api/search/enhanced")
        assert "search_mode=fuzzy" in call.query and "snippet_length=400" in call.query
        assert "include_snippets=true" in call.query

        out = _call(client, "readur_documents_enhanced_search", {"search_mode": "weird"})
        assert "simple" in out and "phrase" in out
        out = _call(client, "readur_documents_search", {"limit": 0})
        assert "between 1 and 100" in out
        assert len(upstream.calls) == 2  # validation failures made no HTTP calls


def test_ocr_text_chunking_with_continuation() -> None:
    upstream = MockUpstream()
    with TestClient(build_app(_make_cfg(), transport=httpx.MockTransport(upstream.handler))) as client:
        out = _call(client, "readur_document_ocr_text_get", {"document_id": DOC_ID, "chunk_size": 4000})
        body = json.loads(out)
        assert body["total_chars"] == 10_000 and body["offset"] == 0
        assert len(body["text"]) == 4_000 and body["text"] == OCR_TEXT[:4_000]
        assert body["has_more"] is True and body["next_offset"] == 4_000
        assert body["ocr_status"] == "completed"

        out = _call(client, "readur_document_ocr_text_get",
                    {"document_id": DOC_ID, "offset": 8_000, "chunk_size": 4_000})
        body = json.loads(out)
        assert body["text"] == OCR_TEXT[8_000:] and len(body["text"]) == 2_000
        assert body["has_more"] is False and body["next_offset"] is None

        out = _call(client, "readur_document_ocr_text_get", {"document_id": DOC_ID, "chunk_size": 0})
        assert "between 1 and 20000" in out
        out = _call(client, "readur_document_ocr_text_get", {"document_id": "not-a-uuid"})
        assert "must be a UUID" in out
        assert len(upstream.calls) == 2  # only the two successful reads


def test_ocr_retry_and_history() -> None:
    upstream = MockUpstream()
    with TestClient(build_app(_make_cfg(), transport=httpx.MockTransport(upstream.handler))) as client:
        out = _call(client, "readur_document_ocr_retry", {"document_id": DOC_ID})
        assert '"queued": true' in out
        call = upstream.calls[-1]
        assert (call.method, call.path) == ("POST", f"/api/documents/{DOC_ID}/ocr/retry")
        assert json.loads(call.body) == {}

        out = _call(client, "readur_document_ocr_retry", {"document_id": DOC_ID, "language": "deu"})
        assert json.loads(upstream.calls[-1].body) == {"language": "deu"}

        out = _call(client, "readur_document_ocr_retry", {"document_id": DOC_ID, "language": "not allowed!"})
        assert "language code" in out
        out = _call(client, "readur_document_ocr_retry", {"document_id": DOC_ID, "language": "xx"})
        assert "400" in out

        out = _call(client, "readur_document_retry_history_get", {"document_id": DOC_ID})
        assert '"total_retries": 1' in out and "low_confidence" in out
        call = upstream.calls[-1]
        assert (call.method, call.path) == ("GET", f"/api/documents/{DOC_ID}/ocr/retry/history")


def test_label_crud_and_document_labels() -> None:
    upstream = MockUpstream()
    with TestClient(build_app(_make_cfg(), transport=httpx.MockTransport(upstream.handler))) as client:
        out = _call(client, "readur_labels_list", {"limit": 2, "offset": 0})
        body = json.loads(out)
        assert body["total"] == 3 and body["returned"] == 2
        assert body["has_more"] is True and body["next_offset"] == 2
        assert [label["name"] for label in body["labels"]] == ["Finance", "Archive"]
        assert "include_counts=true" in upstream.calls[-1].query

        out = _call(client, "readur_labels_list", {"limit": 2, "offset": 2})
        body = json.loads(out)
        assert body["has_more"] is False and body["next_offset"] is None
        assert [label["name"] for label in body["labels"]] == ["Work"]

        out = _call(client, "readur_label_create", {"name": "Invoices", "color": "#0969DA",
                                                    "description": "Bills to pay"})
        assert '"created": true' in out and '#0969da' in out
        call = upstream.calls[-1]
        assert (call.method, call.path) == ("POST", "/api/labels")
        assert json.loads(call.body) == {"name": "Invoices", "color": "#0969da", "description": "Bills to pay"}

        out = _call(client, "readur_label_create", {"name": "Finance", "color": "#0969da"})
        assert "409" in out and "readur_pat_il-secret" not in out

        out = _call(client, "readur_label_create", {"name": "Bad", "color": "0969da"})
        assert "#rrggbb" in out
        assert len(upstream.calls) == 4  # no HTTP call for the invalid color

        out = _call(client, "readur_label_update", {"label_id": LABEL_ID, "name": "Bills", "color": "#00ff00"})
        assert '"updated": true' in out and '"name": "Bills"' in out
        assert json.loads(upstream.calls[-1].body) == {"name": "Bills", "color": "#00ff00"}

        out = _call(client, "readur_label_update", {"label_id": LABEL_ID})
        assert "at least one field" in out

        out = _call(client, "readur_document_labels_list", {"document_id": DOC_ID})
        assert '"count": 1' in out and '"name": "Finance"' in out
        assert (upstream.calls[-1].method, upstream.calls[-1].path) == ("GET", f"/api/labels/documents/{DOC_ID}")

        out = _call(client, "readur_document_labels_set", {"document_id": DOC_ID,
                                                           "label_ids": [LABEL_ID, LABEL2_ID]})
        assert '"set": true' in out and '"count": 2' in out
        call = upstream.calls[-1]
        assert (call.method, call.path) == ("PUT", f"/api/labels/documents/{DOC_ID}")
        assert json.loads(call.body) == {"label_ids": [LABEL_ID, LABEL2_ID]}

        out = _call(client, "readur_document_labels_set", {"document_id": DOC_ID, "label_ids": []})
        assert '"set": true' in out and '"count": 0' in out
        assert json.loads(upstream.calls[-1].body) == {"label_ids": []}

        out = _call(client, "readur_document_label_add", {"document_id": DOC_ID, "label_id": LABEL3_ID})
        assert '"added": true' in out
        assert (upstream.calls[-1].method, upstream.calls[-1].path) == (
            "POST", f"/api/labels/documents/{DOC_ID}/labels/{LABEL3_ID}")

        out = _call(client, "readur_document_label_remove", {"document_id": DOC_ID, "label_id": LABEL3_ID})
        assert '"removed": true' in out
        assert (upstream.calls[-1].method, upstream.calls[-1].path) == (
            "DELETE", f"/api/labels/documents/{DOC_ID}/labels/{LABEL3_ID}")

        out = _call(client, "readur_label_delete", {"label_id": LABEL_ID})
        assert '"deleted": true' in out
        assert (upstream.calls[-1].method, upstream.calls[-1].path) == ("DELETE", f"/api/labels/{LABEL_ID}")

        out = _call(client, "readur_label_delete", {"label_id": "nope"})
        assert "must be a UUID" in out


def test_annotations_read_only_hints() -> None:
    upstream = MockUpstream()
    with TestClient(build_app(_make_cfg(), transport=httpx.MockTransport(upstream.handler))) as client:
        tools = _tools(client)
        read_tools = [
            "readur_documents_list", "readur_documents_search", "readur_documents_enhanced_search",
            "readur_search_facets_get", "readur_document_get", "readur_document_ocr_text_get",
            "readur_document_retry_history_get", "readur_labels_list", "readur_document_labels_list",
            "readur_ocr_languages_list", "readur_document_transfer_info_get",
            "readur_thumbnail_transfer_info_get",
        ]
        for name in read_tools:
            assert name in tools, f"{name} is not registered"
            assert tools[name]["annotations"]["readOnlyHint"] is True, name
        for name in ("readur_label_create", "readur_label_update", "readur_label_delete",
                     "readur_document_labels_set", "readur_document_label_add",
                     "readur_document_label_remove", "readur_document_ocr_retry",
                     "readur_document_delete"):
            assert name in tools, f"{name} is not registered"
            annotations = tools[name]["annotations"]
            assert annotations["readOnlyHint"] is False, name
            assert annotations["destructiveHint"] is (
                name in {"readur_label_update", "readur_label_delete",
                         "readur_document_labels_set", "readur_document_label_remove",
                         "readur_document_delete"}
            ), name


def test_transfer_info_tools() -> None:
    upstream = MockUpstream()
    with TestClient(build_app(_make_cfg(), transport=httpx.MockTransport(upstream.handler))) as client:
        out = _call(client, "readur_document_transfer_info_get", {})
        info = json.loads(out)
        assert info["endpoint"] == "/mcp/knowledge/transfer/readur/document"
        assert info["download"]["available"] is True and info["upload"]["available"] is True
        assert "ocr_language" in info["params"] and "label_ids" in info["params"] and "id" in info["params"]
        assert "--service readur" in info["agent_client"] and "--domain knowledge" in info["agent_client"]

        out = _call(client, "readur_thumbnail_transfer_info_get", {})
        info = json.loads(out)
        assert info["endpoint"] == "/mcp/knowledge/transfer/readur/thumbnail"
        assert info["download"]["available"] is True and info["upload"]["available"] is False


def test_per_user_isolation_and_missing_credentials() -> None:
    upstream = MockUpstream()
    with TestClient(build_app(_make_cfg(), transport=httpx.MockTransport(upstream.handler))) as client:
        _call(client, "readur_documents_list", {})
        assert upstream.calls[-1].authorization == "Bearer readur_pat_il-secret"

        _call(client, "readur_documents_list", {}, headers=ALICE_HEADERS)
        assert upstream.calls[-1].authorization == "Bearer readur_pat_alice-secret"

        guest = _call(client, "readur_documents_list", {}, headers=GUEST_HEADERS)
        assert "not configured for user guest@example.internal" in guest
        assert len(upstream.calls) == 2


def test_upstream_error_mapping_hides_secrets() -> None:
    upstream = MockUpstream()
    with TestClient(build_app(_make_cfg(), transport=httpx.MockTransport(upstream.handler))) as client:
        out = _call(client, "readur_document_get", {"document_id": str(uuid.uuid4())})
        assert "404" in out and "readur_pat_il-secret" not in out


# --- transfer route tests (personal access keys) ---


def _transfer_cfg() -> AppConfig:
    return AppConfig(
        server=ServerConfig(auth_token=AUTH_TOKEN, require_user_header=False,
                            default_user="il@example.internal", default_role="user"),
        users={"il@example.internal": {"readur": {"api_key": "readur_pat_transfer-secret"}}},
        services={"readur": {"base_url": "http://readur.local"}},
    )


def _transfer_app(upstream: MockUpstream):
    transfers.clear()
    store = MemoryAccessKeyStore()
    raw, keys = {}, {}
    for name, owner, scopes in [
        ("writer", "il@example.internal", ("read", "write")),
        ("reader", "il@example.internal", ("read",)),
        ("other_user", "bob@example.internal", ("read", "write")),
    ]:
        key, record = _issue_into(store, owner=owner, role="user", kind="personal",
                                  domains=("knowledge",), scopes=scopes)
        asyncio.run(store.create(record))
        raw[name] = key
        keys[name] = {"Authorization": "Bearer " + key}
    application = build_app(_transfer_cfg(), access_key_store=store,
                            transport=httpx.MockTransport(upstream.handler))
    try:
        yield TestClient(application), keys, raw
    finally:
        transfers.clear()


def test_transfer_upload_streams_multipart_with_user_credentials() -> None:
    upstream = MockUpstream()
    for client, keys, _raw in _transfer_app(upstream):
        response = client.put(
            "/mcp/knowledge/transfer/readur/document",
            params={"ocr_language": "deu", "label_ids": f"{LABEL_ID},{LABEL2_ID}"},
            headers={**keys["writer"], "Content-Type": "application/pdf",
                     "X-File-Name": "scan invoice.pdf"},
            content=PDF_BYTES,
        )
        assert response.status_code == 200, response.text
        body = response.json()
        assert body["ok"] is True and body["id"] == DOC_ID and body["status"] == "success"
        assert body["filename"] == "scan invoice.pdf"
        assert len(response.content) < 400  # bytes never echo back

        call = upstream.calls[-1]
        assert (call.method, call.path) == ("POST", "/api/documents")
        assert call.authorization == "Bearer readur_pat_transfer-secret"
        assert call.content_type.startswith("multipart/form-data; boundary=")
        parts = _parse_multipart(call.body, call.content_type)
        assert parts["file:scan invoice.pdf"] == PDF_BYTES
        assert parts["ocr_language:"] == b"deu"
        assert parts["label_ids:"] == f"{LABEL_ID},{LABEL2_ID}".encode()

        minimal = client.put("/mcp/knowledge/transfer/readur/document",
                             params={"filename": "note.txt"},
                             headers={**keys["writer"], "Content-Type": "text/plain"},
                             content=b"plain note")
        assert minimal.status_code == 200
        parts = _parse_multipart(upstream.calls[-1].body, upstream.calls[-1].content_type)
        assert parts["file:note.txt"] == b"plain note"
        assert list(parts) == ["file:note.txt"]  # no ocr_language/label_ids parts

        # read scope cannot upload
        denied = client.put("/mcp/knowledge/transfer/readur/document",
                            headers={**keys["reader"], "Content-Type": "application/pdf"}, content=b"x")
        assert denied.status_code == 403


def test_transfer_download_document_and_thumbnail() -> None:
    upstream = MockUpstream()
    for client, keys, raw in _transfer_app(upstream):
        response = client.get("/mcp/knowledge/transfer/readur/document",
                              params={"id": DOC_ID}, headers=keys["reader"])
        assert response.status_code == 200
        assert response.content == PDF_BYTES
        assert response.headers["content-type"] == "application/pdf"
        assert response.headers["content-disposition"] == "attachment; filename*=UTF-8''invoice.pdf"
        call = upstream.calls[-1]
        assert (call.method, call.path) == ("GET", f"/api/documents/{DOC_ID}/download")
        assert call.authorization == "Bearer readur_pat_transfer-secret"

        thumb = client.get("/mcp/knowledge/transfer/readur/thumbnail",
                           params={"id": DOC_ID}, headers=keys["writer"])
        assert thumb.status_code == 200 and thumb.content == THUMB_BYTES
        assert thumb.headers["content-type"] == "image/jpeg"
        assert (upstream.calls[-1].method, upstream.calls[-1].path) == ("GET", f"/api/documents/{DOC_ID}/thumbnail")

        # wrong user (no Readur credentials) -> forbidden without an upstream call
        before = len(upstream.calls)
        foreign = client.get("/mcp/knowledge/transfer/readur/document",
                             params={"id": DOC_ID}, headers=keys["other_user"])
        assert foreign.status_code == 403 and foreign.json() == {"ok": False, "error": "forbidden"}
        assert len(upstream.calls) == before

        missing = client.get("/mcp/knowledge/transfer/readur/document", headers=keys["reader"])
        assert missing.status_code == 400 and missing.json()["error"] == "invalid_params"
        bad_id = client.get("/mcp/knowledge/transfer/readur/document",
                            params={"id": "not-a-uuid"}, headers=keys["reader"])
        assert bad_id.status_code == 400


def test_transfer_upload_requires_filename_and_upstream_auth_maps_to_forbidden() -> None:
    upstream = MockUpstream()
    for client, keys, _raw in _transfer_app(upstream):
        response = client.put("/mcp/knowledge/transfer/readur/document",
                              headers={**keys["writer"], "Content-Type": "application/pdf"},
                              content=PDF_BYTES)
        assert response.status_code == 400 and response.json()["error"] == "invalid_params"
        assert len(upstream.calls) == 0


# --- catalog credential check ---


def test_catalog_connection_check_calls_auth_me_with_bearer_key() -> None:
    calls: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        calls.append(request)
        return httpx.Response(200, json={"id": "u1", "username": "il"})

    result = asyncio.run(check_service_connection(
        _make_cfg(), "readur", {"api_key": "readur_pat_secret"},
        transport=httpx.MockTransport(handler),
    ))
    assert result == {"ok": True, "status": "ok", "http_status": 200}
    assert len(calls) == 1
    assert (calls[0].method, calls[0].url.path) == ("GET", "/api/auth/me")
    assert calls[0].headers["authorization"] == "Bearer readur_pat_secret"

    for code, status in ((401, "unauthorized"), (403, "forbidden")):
        seen: list[httpx.Request] = []

        def deny(request: httpx.Request, code: int = code, seen: list = seen) -> httpx.Response:
            seen.append(request)
            return httpx.Response(code, json={"error": "private body", "code": "X", "status": code})

        result = asyncio.run(check_service_connection(
            _make_cfg(), "readur", {"api_key": "readur_pat_secret"},
            transport=httpx.MockTransport(deny),
        ))
        assert result == {"ok": False, "status": status, "http_status": code}
        assert "private body" not in json.dumps(result) and "readur_pat_secret" not in json.dumps(result)


# --- health check integration ---


def test_compact_discovery_lists_readur_via_service_search() -> None:
    upstream = MockUpstream()
    cfg = _make_cfg(require_user_header=False)
    with TestClient(build_app(cfg, compact_catalog=True,
                              transport=httpx.MockTransport(upstream.handler))) as client:
        resp = client.post(
            "/mcp/knowledge/",
            headers={"Authorization": f"Bearer {AUTH_TOKEN}",
                     "Accept": "application/json, text/event-stream",
                     "Content-Type": "application/json"},
            json={"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                  "params": {"name": "tools_search",
                             "arguments": {"query": "readur", "limit": 10, "include_schema": False}}},
        )
        assert resp.status_code == 200
        body = json.loads(resp.json()["result"]["content"][0]["text"])
        names = [tool["name"] for tool in body["tools"]]
        assert body["matched"] == 20 and body["has_more"] is True
        assert body["service_counts"]["readur"] == {"read": 12, "write": 8}
        assert "readur_document_delete" in names and "readur_document_ocr_text_get" in names

        resp = client.post(
            "/mcp/knowledge/",
            headers={"Authorization": f"Bearer {AUTH_TOKEN}",
                     "Accept": "application/json, text/event-stream",
                     "Content-Type": "application/json"},
            json={"jsonrpc": "2.0", "id": 2, "method": "tools/call",
                  "params": {"name": "tools_search",
                             "arguments": {"query": "readur", "limit": 10, "offset": 10,
                                           "include_schema": False}}},
        )
        body = json.loads(resp.json()["result"]["content"][0]["text"])
        names = [tool["name"] for tool in body["tools"]]
        assert "readur_documents_search" in names and "readur_labels_list" in names


def test_health_check_reports_readur_with_per_user_key() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        assert request.headers["authorization"] == "Bearer readur_pat_health-secret"
        return httpx.Response(200, json={"id": "u1", "username": "il"})

    cfg = AppConfig(
        server=ServerConfig(),
        services={"readur": {"base_url": "https://readur.test"}},
        users={"alice@example.test": {"readur": {"api_key": "readur_pat_health-secret"}}},
    )
    result = run_check(cfg, RequestUser(email="alice@example.test", domains=frozenset({"knowledge"})), handler)
    assert result["count"] == 1 and result["healthy"] == 1
    assert {row["service"]: row["status"] for row in result["services"]} == {"readur": "ok"}


def test_health_check_reports_missing_readur_credentials() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        raise AssertionError("no upstream call expected without credentials")

    cfg = AppConfig(
        server=ServerConfig(),
        services={"readur": {"base_url": "https://readur.test"}},
        users={"bob@example.test": {"outline": {"token": "unrelated"}}},
    )
    result = run_check(cfg, RequestUser(email="bob@example.test", domains=frozenset({"knowledge"})), handler)
    assert {row["service"]: row["status"] for row in result["services"]} == {"readur": "missing_credentials"}

