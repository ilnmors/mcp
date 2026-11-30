"""Every service can register raw upload/download kinds behind the shared checks."""
import asyncio
import contextlib
import hashlib
import json
import threading
import time
from types import SimpleNamespace
from urllib.parse import quote

import pytest
import uvicorn
from starlette.testclient import TestClient

from ilnmors_mcp import file_client, transfers
from ilnmors_mcp.access_keys import MemoryAccessKeyStore
from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.context import PermissionDeniedError
from ilnmors_mcp.server import build_app
from test_access_keys import _issue_into

SERVICE = "fakecloud"
KIND = "doc"
URL = f"/mcp/knowledge/transfer/{SERVICE}/{KIND}"


@pytest.fixture
def app():
    seen = {}
    transfers.clear()

    async def fake_upload(cfg, user, params, filename, content_type, size, chunks):
        creds = await cfg.aget_user_service_cfg(user.email, SERVICE)
        if not creds:
            raise PermissionDeniedError("fakecloud is not configured for this user.")
        seen.update(user=user.email, params=dict(params), filename=filename, content_type=content_type,
                    creds=dict(creds), size=size, calls=seen.get("calls", 0) + 1)
        buffer = bytearray()
        async for chunk in chunks:
            buffer.extend(chunk)
        data = bytes(buffer)
        seen["data"] = data
        return {"id": "obj-1", "bytes": len(data), "sha256": hashlib.sha256(data).hexdigest(), "filename": filename or ""}

    async def fake_download(cfg, user, params):
        creds = await cfg.aget_user_service_cfg(user.email, SERVICE)
        if not creds:
            raise PermissionDeniedError("fakecloud is not configured for this user.")
        if params.get("id") != "obj-1":
            raise ValueError("unknown object id")
        seen["download_params"] = dict(params)
        data = seen.get("data", b"")

        async def chunks():
            for index in range(0, len(data), 4096):
                yield data[index:index + 4096]

        return transfers.DownloadResponse(chunks=chunks(), content_type="application/pdf",
                                          content_length=len(data), filename="doc.pdf", headers={"ETag": '"dl-1"'})

    transfers.register_upload(SERVICE, KIND, fake_upload, domain="knowledge", max_bytes=1024 * 1024,
                              content_types=("application/pdf", "text/*"))
    transfers.register_download(SERVICE, KIND, fake_download, domain="knowledge")
    store = MemoryAccessKeyStore()
    raw, keys = {}, {}
    for name, owner, domains, scopes in [
        ("writer", "alice@test", ("knowledge",), ("read", "write")),
        ("reader", "alice@test", ("knowledge",), ("read",)),
        ("multidomain", "alice@test", ("pim", "knowledge"), ("read", "write")),
        ("wrong_domain", "alice@test", ("home",), ("read", "write")),
        ("other_user", "bob@test", ("knowledge",), ("read", "write")),
    ]:
        key, record = _issue_into(store, owner=owner, role="user", kind="personal", domains=domains, scopes=scopes)
        asyncio.run(store.create(record))
        raw[name] = key
        keys[name] = {"Authorization": "Bearer " + key}
    cfg = AppConfig(server=ServerConfig(auth_token="legacy"),
                    users={"alice@test": {SERVICE: {"token": "test-only"}}},
                    services={SERVICE: {"base_url": "http://fake.test"}})
    application = build_app(cfg, access_key_store=store)
    try:
        yield SimpleNamespace(app=application, client=TestClient(application), keys=keys, raw=raw, seen=seen)
    finally:
        transfers.clear()


@contextlib.contextmanager
def live_server(application):
    """Serve the real app on a loopback port for the sync CLI client."""
    config = uvicorn.Config(application, host="127.0.0.1", port=0, log_level="error")
    server = uvicorn.Server(config)
    thread = threading.Thread(target=server.run, daemon=True)
    thread.start()
    try:
        deadline = time.monotonic() + 10
        while not server.started:
            assert time.monotonic() < deadline
            time.sleep(0.01)
        yield f"http://localhost:{server.servers[0].sockets[0].getsockname()[1]}"
    finally:
        server.should_exit = True
        thread.join(timeout=5)


def test_upload_download_roundtrip_streams_bytes_and_metadata(app):
    ns = app
    payload = bytes(range(256)) * 700
    upload = ns.client.put(URL, params={"folder": "reports"},
                           headers={**ns.keys["writer"], "Content-Type": "application/pdf",
                                    "X-File-Name": quote("report 데이터.pdf", safe="")},
                           content=payload)
    assert upload.status_code == 200
    assert upload.json() == {"ok": True, "id": "obj-1", "bytes": len(payload),
                             "sha256": hashlib.sha256(payload).hexdigest(), "filename": "report 데이터.pdf"}
    assert len(upload.content) < 512  # bytes stay outside model/JSON context
    assert ns.seen["user"] == "alice@test" and ns.seen["creds"] == {"token": "test-only"}
    assert ns.seen["params"] == {"folder": "reports"} and ns.seen["size"] == len(payload)
    assert ns.seen["filename"] == "report 데이터.pdf" and ns.seen["content_type"] == "application/pdf"
    assert ns.seen["data"] == payload

    download = ns.client.get(URL, params={"id": "obj-1"}, headers=ns.keys["reader"])
    assert download.status_code == 200
    assert download.content == payload
    assert download.headers["content-type"] == "application/pdf"
    assert download.headers["content-length"] == str(len(payload))
    assert download.headers["content-disposition"] == "attachment; filename*=UTF-8''doc.pdf"
    assert download.headers["etag"] == '"dl-1"'
    assert download.headers["cache-control"] == "no-store"
    assert ns.seen["download_params"] == {"id": "obj-1"}


def test_upload_size_limit_rejects_before_reading_and_without_buffering_into_handler(app):
    ns = app
    transfers.register_upload(SERVICE, "tiny", lambda *args: None, domain="knowledge", max_bytes=8, content_types=None)
    try:
        headers = {**ns.keys["writer"], "Content-Type": "application/pdf"}
        declared = ns.client.put(f"{URL.rsplit('/', 1)[0]}/tiny", headers={**headers, "Content-Length": "100"},
                                 content=b"x" * 100)
        assert declared.status_code == 413 and declared.json()["error"] == "invalid_or_excessive_length"
        midstream = ns.client.put(f"{URL.rsplit('/', 1)[0]}/tiny", headers={**headers, "Content-Length": "4"},
                                  content=b"x" * 100)
        assert midstream.status_code == 413 and midstream.json()["error"] == "payload_too_large"
        assert ns.seen == {}  # the handler never saw a byte
    finally:
        transfers.unregister(SERVICE, "tiny")


def test_scope_domain_and_unknown_kind_checks(app):
    ns = app
    headers = {"Content-Type": "application/pdf"}
    assert ns.client.put(URL, headers={**ns.keys["reader"], **headers}, content=b"x").status_code == 403
    assert ns.client.get(URL, params={"id": "obj-1"}, headers=ns.keys["wrong_domain"]).status_code == 403
    # The kind is registered under knowledge; the pim path is a miss (404), not a leak.
    assert ns.client.get("/mcp/pim/transfer/fakecloud/doc", params={"id": "obj-1"},
                         headers=ns.keys["multidomain"]).status_code == 404
    assert ns.client.get("/mcp/knowledge/transfer/fakecloud/other", headers=ns.keys["reader"]).status_code == 404
    assert ns.client.put("/mcp/knowledge/transfer/unknown/doc", headers={**ns.keys["writer"], **headers},
                         content=b"x").status_code == 404
    assert ns.seen == {}


def test_identity_mismatch_refuses_foreign_forwarded_user(app):
    ns = app
    response = ns.client.get(URL, params={"id": "obj-1"},
                             headers={**ns.keys["writer"], "X-OpenWebUI-User-Email": "mallory@test"})
    assert response.status_code == 403 and response.json() == {"ok": False, "error": "identity_mismatch"}
    assert ns.seen == {}


def test_content_type_allow_list_and_media_parameters(app):
    ns = app
    denied = ns.client.put(URL, headers={**ns.keys["writer"], "Content-Type": "application/zip"}, content=b"x")
    assert denied.status_code == 415 and denied.json()["error"] == "unsupported_media_type"
    assert ns.client.put(URL, headers={**ns.keys["writer"], "Content-Type": "garbage"}, content=b"x").status_code == 400
    allowed = ns.client.put(URL, headers={**ns.keys["writer"], "Content-Type": "text/plain; charset=utf-8"},
                            content=b"x")
    assert allowed.status_code == 200 and ns.seen["content_type"] == "text/plain"


def test_handler_errors_map_to_status_without_leaking(app):
    ns = app
    # bob@test has no fakecloud credentials -> handler PermissionDeniedError -> 403
    assert ns.client.get(URL, params={"id": "obj-1"}, headers=ns.keys["other_user"]).status_code == 403
    # missing required param -> handler ValueError -> 400
    missing = ns.client.get(URL, headers=ns.keys["reader"])
    assert missing.status_code == 400 and missing.json()["error"] == "invalid_params"

    async def empty():
        yield b""

    async def broken_download(cfg, user, params):
        return transfers.DownloadResponse(chunks=empty(), status=404)

    transfers.register_download(SERVICE, "broken", broken_download, domain="knowledge")
    try:
        failed = ns.client.get(f"{URL.rsplit('/', 1)[0]}/broken", headers=ns.keys["reader"])
        assert failed.status_code == 404 and failed.json()["error"] == "download_failed"
    finally:
        transfers.unregister(SERVICE, "broken")


def test_transfer_info_helper(app):
    info = json.loads(transfers.transfer_info(SERVICE, KIND, {"id": "object id", "folder": "target folder"}))
    assert info["endpoint"] == URL
    assert info["required_params"] == ["folder", "id"]
    assert info["params"] == {"id": "object id", "folder": "target folder"}
    assert info["upload"]["method"] == "PUT" and info["upload"]["max_upload_bytes"] == 1024 * 1024
    assert info["upload"]["content_types"] == ["application/pdf", "text/*"]
    assert info["download"]["method"] == "GET" and info["download"]["available"] is True
    assert "--service fakecloud" in info["agent_client"] and "--domain knowledge" in info["agent_client"]
    with pytest.raises(ValueError):
        transfers.transfer_info(SERVICE, "missing")


def test_registry_validation(app):
    with pytest.raises(ValueError):
        transfers.register_upload("ok", "ok", lambda *a: None, domain="elsewhere")
    with pytest.raises(ValueError):
        transfers.register_download("Bad_Name", "ok", lambda *a: None, domain="pim")
    with pytest.raises(ValueError):
        transfers.register_upload("ok", "ok", lambda *a: None, domain="pim", max_bytes=-1)
    with pytest.raises(ValueError):
        transfers.register_upload("ok", "ok", lambda *a: None, domain="pim", content_types=("text",))
    transfers.register_download("ok", "ok", lambda *a: None, domain="pim")
    transfers.unregister("ok", "ok")
    assert transfers.get_upload("ok", "ok") is None and transfers.get_download("ok", "ok") is None


def test_cli_generic_upload_and_download_against_test_app(app, tmp_path):
    ns = app
    payload = bytes(range(256)) * 96
    source = tmp_path / "source.pdf"
    source.write_bytes(payload)

    with live_server(ns.app) as base_url:
        result = file_client.upload_kind(base_url, SERVICE, KIND, source, domain="knowledge",
                                         params=(("folder", "docs"),), key=ns.raw["writer"])
        assert result["operation"] == "upload" and result["domain"] == "knowledge"
        assert result["bytes"] == len(payload) and result["sha256"] == hashlib.sha256(payload).hexdigest()
        assert ns.seen["data"] == payload and ns.seen["filename"] == "source.pdf"

        target = tmp_path / "received.bin"
        result = file_client.download_kind(base_url, SERVICE, KIND, target, domain="knowledge",
                                           params=(("id", "obj-1"),), key=ns.raw["reader"])
        assert target.read_bytes() == payload
        assert result["operation"] == "download" and result["bytes"] == len(payload)
        assert result["sha256"] == hashlib.sha256(payload).hexdigest() and result["etag"] == '"dl-1"'


def test_cli_generic_without_domain_probes_domains_until_registered(app, tmp_path):
    ns = app
    source = tmp_path / "probe.pdf"
    source.write_bytes(b"probe-payload")

    with live_server(ns.app) as base_url:
        result = file_client.upload_kind(base_url, SERVICE, KIND, source,
                                         key=ns.raw["multidomain"])
        assert result["domain"] == "knowledge" and ns.seen["data"] == b"probe-payload"
        assert ns.seen["calls"] == 1  # wrong-domain probes 404 before the handler runs

        target = tmp_path / "probe-out.bin"
        result = file_client.download_kind(base_url, SERVICE, KIND, target,
                                           params=(("id", "obj-1"),), key=ns.raw["multidomain"])
        assert result["domain"] == "knowledge" and target.read_bytes() == b"probe-payload"


def test_cli_main_routes_generic_arguments(monkeypatch, tmp_path):
    source = tmp_path / "cli.txt"
    source.write_text("x", encoding="utf-8")
    captured = {}

    def fake_upload_kind(base_url, service, kind, local_path, **kwargs):
        captured.update(base_url=base_url, service=service, kind=kind, local_path=local_path, **kwargs)
        return {"operation": "upload"}

    monkeypatch.setattr(file_client, "upload_kind", fake_upload_kind)
    monkeypatch.setenv("ILNMORS_MCP_ACCESS_KEY", "generic-key")
    assert file_client.main(["--url", "http://localhost:8090", "upload", "--service", "readur", "--kind", "document",
                             "--domain", "knowledge", "--param", "id=42", "--param", "resize=", str(source)]) == 0
    assert captured == {"base_url": "http://localhost:8090", "service": "readur", "kind": "document",
                        "local_path": str(source), "domain": "knowledge",
                        "params": (("id", "42"), ("resize", "")), "filename": None, "key": None}

    # --param without --service stays a usage error and never reaches the network.
    assert file_client.main(["--url", "http://localhost:8090", "upload", "--param", "id=1", str(source)]) == 1
