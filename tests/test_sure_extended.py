"""Extended Sure coverage: transfers list, imports list, and the sure/import raw upload route.

Endpoints verified against Sure 0.7.6-hotfix.2 (we-promise/sure) ``config/routes.rb``,
``Api::V1::TransfersController``, ``Api::V1::ImportsController`` and the
``imports``/``transfers`` JSON views at that tag. Account creation, transfer
creation and budget updates have no REST endpoint in that version and are
recorded as not implemented instead of being faked.
"""
import asyncio
import base64
import json

import httpx
import pytest
from starlette.testclient import TestClient

from ilnmors_mcp.access_keys import MemoryAccessKeyStore
from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app
from ilnmors_mcp import transfers
from test_access_keys import _issue_into

IMPORT_MAX_BYTES = 10 * 1024 * 1024
TRANSFER_URL = "/mcp/home/transfer/sure/import"


@pytest.fixture(autouse=True)
def _clean_transfers():
    transfers.clear()
    yield
    transfers.clear()


def _cfg(mode="rest"):
    return AppConfig(
        server=ServerConfig(auth_token="test", require_user_header=True, default_max_chars=10000),
        users={
            "alice@example.internal": {"sure": {"token": "alice-key"}},
            "bob@example.internal": {"sure": {"token": "bob-key"}},
        },
        services={"sure": {"base_url": "http://sure.test", "mode": mode}},
    )


def _call(client, name, args, user="alice", error=False):
    response = client.post(
        "/mcp/home/",
        headers={
            "Authorization": "Bearer test",
            "X-OpenWebUI-User-Email": f"{user}@example.internal",
            "X-OpenWebUI-User-Role": "admin",
            "Accept": "application/json, text/event-stream",
        },
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": name, "arguments": args}},
    )
    assert response.status_code == 200
    result = response.json()["result"]
    assert bool(result.get("isError")) == error, result
    return result["content"][0]["text"]


def _key_app(handler, *, domains=("home",), scopes=("read", "write"), owner="alice@test"):
    transfers.clear()
    store = MemoryAccessKeyStore()
    raw, keys = {}, {}
    for name, key_owner, key_domains, key_scopes in [
        ("writer", owner, domains, ("read", "write")),
        ("reader", owner, domains, ("read",)),
        ("other_user", "bob@test", domains, ("read", "write")),
    ]:
        key, record = _issue_into(store, owner=key_owner, role="user", kind="personal",
                                  domains=key_domains, scopes=key_scopes)
        asyncio.run(store.create(record))
        raw[name] = key
        keys[name] = {"Authorization": "Bearer " + key}
    cfg = AppConfig(
        server=ServerConfig(auth_token="legacy"),
        users={"alice@test": {"sure": {"token": "alice-key"}}, "bob@test": {"sure": {"token": "bob-key"}}},
        services={"sure": {"base_url": "http://sure.test", "mode": "rest"}},
    )
    application = build_app(cfg, transport=httpx.MockTransport(handler), access_key_store=store)
    return TestClient(application), keys, raw


def _parse_multipart(content: bytes, content_type: str) -> dict:
    boundary = content_type.split("boundary=", 1)[1].split(";", 1)[0].encode()
    fields = {}
    for part in content.split(b"--" + boundary):
        # Each part is framed as CRLF + headers + CRLF CRLF + body + CRLF; remove
        # exactly one framing CRLF on each side so body bytes stay intact.
        if part.startswith(b"\r\n"):
            part = part[2:]
        if part.endswith(b"\r\n"):
            part = part[:-2]
        if not part or part.strip() == b"--":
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


def test_transfers_list_paging_filters_and_user_keys():
    seen = []

    def handler(req):
        assert req.url.path == "/api/v1/transfers"
        assert "authorization" not in req.headers
        token = req.headers["x-api-key"]
        seen.append(token)
        assert req.url.params["per_page"] == "1"
        assert req.url.params["status"] == "pending"
        assert req.url.params["account_id"] == "acc"
        assert req.url.params["start_date"] == "2026-11-01"
        assert req.url.params["end_date"] == "2026-11-30"
        page = int(req.url.params["page"])
        return httpx.Response(200, json={
            "transfers": [{"id": f"{token}-{page}", "status": "pending"}],
            "pagination": {"page": page, "per_page": 1, "total_count": 2, "total_pages": 2},
        })

    with TestClient(build_app(_cfg(), transport=httpx.MockTransport(handler))) as client:
        for user in ("alice", "bob"):
            first = json.loads(_call(client, "sure_transfers_list",
                                     {"limit": 1, "status": "pending", "account_id": "acc",
                                      "start_date": "2026-11-01", "end_date": "2026-11-30"}, user))
            second = json.loads(_call(client, "sure_transfers_list",
                                      {"limit": 1, "status": "pending", "account_id": "acc",
                                       "start_date": "2026-11-01", "end_date": "2026-11-30",
                                       "page": first["next_page"]}, user))
            assert first["transfers"][0]["id"] == f"{user}-key-1"
            assert second["transfers"][0]["id"] == f"{user}-key-2" and second["next_page"] is None
            assert first["total_count"] == 2 and first["count"] == 1
    assert seen == ["alice-key", "alice-key", "bob-key", "bob-key"]


def test_transfers_list_upstream_error_mapping():
    def handler(req):
        return httpx.Response(422, json={"error": "validation_failed", "message": "status must be one of: pending"})

    with TestClient(build_app(_cfg(), transport=httpx.MockTransport(handler))) as client:
        payload = json.loads(_call(client, "sure_transfers_list", {"status": "bogus"}, error=True))
    assert payload["error"] == "upstream_error" and payload["status"] == 422
    assert "pending" in payload["detail"]


def test_imports_list_meta_envelope_and_filters():
    def handler(req):
        assert req.url.path == "/api/v1/imports"
        assert req.headers["x-api-key"] == "alice-key"
        assert dict(req.url.params) == {"page": "2", "per_page": "1", "status": "importing", "type": "TransactionImport"}
        return httpx.Response(200, json={
            "data": [{"id": "imp-1", "type": "TransactionImport", "status": "importing"}],
            "meta": {"current_page": 2, "next_page": None, "prev_page": 1, "total_pages": 2, "total_count": 2, "per_page": 1},
        })

    with TestClient(build_app(_cfg(), transport=httpx.MockTransport(handler))) as client:
        payload = json.loads(_call(client, "sure_imports_list",
                                   {"status": "importing", "type": "TransactionImport", "page": 2, "limit": 1}))
    assert payload["count"] == 1 and payload["imports"][0]["id"] == "imp-1"
    assert payload["page"] == 2 and payload["total_count"] == 2 and payload["next_page"] is None


def test_imports_list_keeps_next_page():
    def handler(req):
        page = int(req.url.params["page"])
        return httpx.Response(200, json={
            "data": [{"id": f"imp-{page}"}],
            "meta": {"current_page": page, "next_page": page + 1, "total_pages": 3, "total_count": 3, "per_page": 1},
        })

    with TestClient(build_app(_cfg(), transport=httpx.MockTransport(handler))) as client:
        first = json.loads(_call(client, "sure_imports_list", {"limit": 1}))
        second = json.loads(_call(client, "sure_imports_list", {"limit": 1, "page": first["next_page"]}))
    assert first["next_page"] == 2 and second["next_page"] == 3 and second["imports"][0]["id"] == "imp-2"


def test_import_transfer_info_tool():
    with TestClient(build_app(_cfg(), transport=httpx.MockTransport(lambda req: httpx.Response(200, json={})))) as client:
        info = json.loads(_call(client, "sure_import_transfer_info_get", {}))
    assert info["endpoint"] == "/mcp/home/transfer/sure/import"
    assert info["upload"]["available"] is True
    assert info["upload"]["max_upload_bytes"] == IMPORT_MAX_BYTES
    assert info["download"]["available"] is False
    assert "text/csv" in info["upload"]["content_types"]
    assert "type" in info["params"] and "publish" in info["params"]


def test_import_upload_route_streams_multipart_and_uses_user_key():
    seen = {}

    def handler(req):
        seen["path"] = req.url.path
        seen["api_key"] = req.headers.get("x-api-key")
        seen["content_type"] = req.headers.get("content-type", "")
        seen["fields"] = _parse_multipart(req.content, seen["content_type"])
        return httpx.Response(201, json={"data": {"id": "imp-1", "type": "TransactionImport",
                                                  "status": "uploaded", "stats": {"rows_count": 2}}})

    client, keys, _ = _key_app(handler)
    with client:
        csv_bytes = b"date,amount,name\n2026-11-01,-12.00,Coffee\n"
        resp = client.put(
            TRANSFER_URL,
            params={"type": "TransactionImport", "account_id": "acc-1", "publish": "true",
                    "date_col_label": "date", "amount_col_label": "amount"},
            headers={**keys["writer"], "Content-Type": "text/csv", "X-File-Name": "statement.csv"},
            content=csv_bytes,
        )
    assert resp.status_code == 200, resp.text
    payload = resp.json()
    assert payload["ok"] is True and payload["id"] == "imp-1" and payload["status"] == "uploaded"
    assert seen["path"] == "/api/v1/imports" and seen["api_key"] == "alice-key"
    fields = seen["fields"]
    assert fields["type"] == "TransactionImport" and fields["account_id"] == "acc-1"
    assert fields["publish"] == "true" and fields["date_col_label"] == "date"
    assert fields["file"]["filename"] == "statement.csv" and fields["file"]["content_type"] == "text/csv"
    assert fields["file"]["body"] == csv_bytes


def test_import_upload_defaults_filename_and_type():
    def handler(req):
        fields = _parse_multipart(req.content, req.headers["content-type"])
        assert fields["file"]["filename"] == "import.csv"
        assert fields["type"] == "TransactionImport"
        assert "account_id" not in fields and "publish" not in fields
        return httpx.Response(201, json={"data": {"id": "imp-2", "type": "TransactionImport", "status": "uploaded"}})

    client, keys, _ = _key_app(handler)
    with client:
        resp = client.put(TRANSFER_URL, headers={**keys["writer"], "Content-Type": "text/csv"}, content=b"a,b\n1,2\n")
    assert resp.status_code == 200 and resp.json()["id"] == "imp-2"


def test_import_upload_read_scope_forbidden_and_no_upstream_call():
    called = []

    def handler(req):
        called.append(req.url.path)
        return httpx.Response(201, json={"data": {"id": "imp-3"}})

    client, keys, _ = _key_app(handler)
    with client:
        resp = client.put(TRANSFER_URL, headers={**keys["reader"], "Content-Type": "text/csv"}, content=b"a\n")
    assert resp.status_code == 403 and resp.json()["error"] == "forbidden"
    assert called == []


def test_import_upload_wrong_user_uses_own_credentials():
    def handler(req):
        assert req.headers["x-api-key"] == "bob-key"
        return httpx.Response(201, json={"data": {"id": "imp-bob", "type": "TransactionImport", "status": "uploaded"}})

    client, keys, _ = _key_app(handler)
    with client:
        resp = client.put(TRANSFER_URL, headers={**keys["other_user"], "Content-Type": "text/csv"}, content=b"a\n")
    assert resp.status_code == 200 and resp.json()["id"] == "imp-bob"


@pytest.mark.parametrize("status,code,error", [(401, 403, "forbidden"), (422, 400, "invalid_params")])
def test_import_upload_upstream_error_mapping(status, code, error):
    def handler(req):
        return httpx.Response(status, json={"error": "invalid_file_type", "message": "Invalid file type."})

    client, keys, _ = _key_app(handler)
    with client:
        resp = client.put(TRANSFER_URL, headers={**keys["writer"], "Content-Type": "text/csv"}, content=b"a\n")
    assert resp.status_code == code and resp.json()["error"] == error


def test_import_upload_rejects_excessive_declared_length_before_body():
    def handler(req):  # pragma: no cover - must never be reached
        raise AssertionError("upstream must not be called")

    client, keys, _ = _key_app(handler)
    with client:
        resp = client.put(TRANSFER_URL, headers={**keys["writer"], "Content-Type": "text/csv",
                                                 "Content-Length": str(IMPORT_MAX_BYTES + 1)}, content=b"a\n")
    assert resp.status_code == 413


def test_import_upload_rejects_disallowed_media_type():
    def handler(req):  # pragma: no cover - must never be reached
        raise AssertionError("upstream must not be called")

    client, keys, _ = _key_app(handler)
    with client:
        resp = client.put(TRANSFER_URL, headers={**keys["writer"], "Content-Type": "video/mp4"}, content=b"x")
    assert resp.status_code == 415


def test_import_upload_not_found_without_registration():
    from ilnmors_mcp import transfers

    def handler(req):  # pragma: no cover - must never be reached
        raise AssertionError("upstream must not be called")

    client, keys, _ = _key_app(handler)
    with client:
        transfers.clear()  # simulate a deployment where the kind was never registered
        resp = client.put(TRANSFER_URL, headers={**keys["writer"], "Content-Type": "text/csv"}, content=b"a\n")
    assert resp.status_code == 404
