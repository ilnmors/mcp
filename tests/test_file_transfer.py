"""File bodies bypass model JSON while identity, scope and conditions remain enforced."""
import asyncio
import hashlib

import httpx
import pytest
from starlette.testclient import TestClient

from ilnmors_mcp.access_keys import MemoryAccessKeyStore
from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app
from test_access_keys import _issue_into


def setup(handler, max_bytes=4 * 1024 * 1024):
    store = MemoryAccessKeyStore()
    keys = {}
    for name, owner, domains, scopes in [
        ("writer", "alice@test", ("pim",), ("read", "write")),
        ("reader", "alice@test", ("pim",), ("read",)),
        ("wrong_domain", "alice@test", ("home",), ("read", "write")),
        ("other_user", "bob@test", ("pim",), ("read", "write")),
    ]:
        key, record = _issue_into(store, owner=owner, role="user", kind="personal", domains=domains, scopes=scopes)
        asyncio.run(store.create(record))
        keys[name] = {"Authorization": "Bearer " + key}
    cfg = AppConfig(server=ServerConfig(auth_token="legacy"),
        users={"alice@test": {"oxicloud": {"username": "alice", "app_password": "test-only"}}},
        services={"oxicloud": {"base_url": "http://oxi.test", "transfer_max_bytes": max_bytes}})
    return TestClient(build_app(cfg, access_key_store=store, transport=httpx.MockTransport(handler))), keys


def test_multimegabyte_roundtrip_outside_model_context_and_etag():
    data = bytes(range(256)) * 8192
    saved = {}
    def backend(req):
        assert req.url.path == "/webdav/report.pdf"
        assert req.headers["authorization"].startswith("Basic ")
        if req.method == "PUT":
            assert req.headers["if-none-match"] == "*"
            assert int(req.headers["content-length"]) == len(data)
            saved["body"] = req.content
            return httpx.Response(201, headers={"ETag": '"first"'})
        return httpx.Response(200, content=saved["body"], headers={"Content-Type": "application/pdf", "ETag": '"first"'})
    client, keys = setup(backend)
    with client:
        upload = client.put("/mcp/pim/files/report.pdf", headers={**keys["writer"], "If-None-Match": "*", "Content-Type": "application/pdf"}, content=data)
        assert upload.status_code == 201
        assert upload.json()["sha256"] == hashlib.sha256(data).hexdigest()
        assert upload.json()["bytes"] == len(data)
        assert len(upload.content) < 512
        download = client.get("/mcp/pim/files/report.pdf", headers=keys["reader"])
        assert download.content == data
        assert download.headers["etag"] == '"first"'
        assert download.headers["content-disposition"].startswith("attachment;")


def test_no_backend_for_missing_auth_scope_identity_and_invalid_body():
    seen = []
    def backend(req):
        seen.append(req)
        return httpx.Response(500)
    client, keys = setup(backend, max_bytes=5)
    with client:
        assert client.get("/mcp/pim/files/a").status_code == 401
        assert client.put("/mcp/pim/files/a", headers=keys["reader"], content=b"a").status_code == 403
        assert client.get("/mcp/pim/files/a", headers=keys["wrong_domain"]).status_code == 403
        assert client.get("/mcp/pim/files/a", headers={**keys["other_user"], "X-OpenWebUI-User-Email": "alice@test"}).status_code == 403
        assert client.put("/mcp/pim/files/a", headers=keys["writer"], content=b"a").status_code == 428
        for etag in ("*", 'W/"v1"', "unquoted"):
            assert client.put("/mcp/pim/files/a", headers={**keys["writer"], "If-Match": etag}, content=b"a").status_code == 428
        assert client.put("/mcp/pim/files/a", headers={**keys["writer"], "If-None-Match": "*"}, content=b"123456").status_code == 413
        assert client.put("/mcp/pim/files/a", headers={**keys["writer"], "If-None-Match": "*", "Content-Type": "text/plain\nX: x"}, content=b"a").status_code == 400
        assert client.get("/mcp/pim/files/%252e%252e/a", headers=keys["reader"]).status_code == 400
    assert not seen


@pytest.mark.parametrize("status", [404, 409, 412, 302])
def test_backend_errors_not_leaked_or_followed(status):
    seen = []
    def backend(req):
        seen.append(req)
        return httpx.Response(status, text="private backend error", headers={"Location": "https://elsewhere.test"})
    client, keys = setup(backend)
    with client:
        result = client.put("/mcp/pim/files/file.bin", headers={**keys["writer"], "If-Match": '"v1"'}, content=b"123")
    assert result.status_code == (status if status in (404, 409, 412) else 502)
    assert result.json()["status"] == status
    assert "private" not in result.text and len(seen) == 1


def test_range_passthrough_and_empty_file():
    def backend(req):
        if req.method == "PUT":
            assert req.content == b""
            return httpx.Response(201)
        assert req.headers["range"] == "bytes=1-2"
        return httpx.Response(206, content=b"ab", headers={"Content-Range": "bytes 1-2/4", "Content-Length": "2"})
    client, keys = setup(backend)
    with client:
        result = client.get("/mcp/pim/files/file.bin", headers={**keys["reader"], "Range": "bytes=1-2"})
        assert result.status_code == 206 and result.content == b"ab"
        assert result.headers["content-range"] == "bytes 1-2/4"
        empty = client.put("/mcp/pim/files/empty.bin", headers={**keys["writer"], "If-None-Match": "*"}, content=b"")
        assert empty.json()["bytes"] == 0
