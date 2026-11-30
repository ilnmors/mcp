"""The companion moves authorized attachments, never model-selected local paths."""
import hashlib
import importlib.util
import json
import sys
import types
from pathlib import Path
from types import SimpleNamespace

import httpx
import pytest
from pydantic import SecretStr


@pytest.fixture
def companion(monkeypatch, tmp_path):
    source = Path(__file__).parents[1] / "examples" / "openwebui_file_transfer.py"
    spec = importlib.util.spec_from_file_location("openwebui_companion_test", source)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    calls = SimpleNamespace(files=[], storage=[], access=[], saved=[], events=[], connections=[], connection_access=True, headers=[])
    payload = b"\x00\xffPRIVATE-BINARY\x80" * 7000
    local = tmp_path / "attachment.bin"
    local.write_bytes(payload)
    user = SimpleNamespace(id="alice", email="alice@example.test", role="user")
    record = SimpleNamespace(id="file-1", user_id="alice", path="storage://opaque-file-record", meta={"content_type": "application/octet-stream"})
    async def get_user(user_id):
        return user if user_id == "alice" else None
    async def get_file(file_id):
        calls.files.append(file_id)
        return record if file_id == "file-1" else None
    def get_storage(path):
        calls.storage.append(path)
        assert path == record.path
        return str(local)
    async def access(file_id, permission, requested_user):
        calls.access.append((file_id, permission, requested_user.id))
        return calls.shared_access
    calls.shared_access = False
    async def upload(**kwargs):
        assert kwargs["process"] is False and kwargs["process_in_background"] is False
        assert kwargs["user"] is user and kwargs["request"] is request
        file = kwargs["file"]
        calls.saved.append((await file.read(), file.filename, file.content_type, file.file))
        return SimpleNamespace(id="saved-1")
    async def config_get(name, default):
        assert name == "tool_server.connections"
        return calls.connections
    async def connection_access(requested_user, connection):
        assert requested_user is user
        return calls.connection_access
    async def connection_headers(connection, request, requested_user):
        calls.headers.append(connection)
        return {"Authorization": "Bearer " + connection["key"], "X-OpenWebUI-User-Email": "wrong@example.test"}, {}
    async def emitter(event):
        calls.events.append(event)
    request = SimpleNamespace(app=SimpleNamespace(state=SimpleNamespace()))
    modules = {
        "open_webui.models.users": {"Users": SimpleNamespace(get_user_by_id=get_user)},
        "open_webui.models.files": {"Files": SimpleNamespace(get_file_by_id=get_file)},
        "open_webui.models.config": {"Config": SimpleNamespace(get=config_get)},
        "open_webui.storage.provider": {"Storage": SimpleNamespace(get_file=get_storage)},
        "open_webui.utils.access_control.files": {"has_access_to_file": access},
        "open_webui.utils.access_control": {"has_connection_access": connection_access},
        "open_webui.utils.tools": {"build_tool_server_headers": connection_headers},
        "open_webui.routers.files": {"upload_file_handler": upload},
    }
    for name, values in modules.items():
        parts = name.split(".")
        for i in range(1, len(parts)):
            parent = ".".join(parts[:i])
            if parent not in sys.modules:
                package = types.ModuleType(parent)
                package.__path__ = []
                monkeypatch.setitem(sys.modules, parent, package)
        stub = types.ModuleType(name)
        stub.__dict__.update(values)
        stub.__path__ = []
        monkeypatch.setitem(sys.modules, name, stub)
    tools = module.Tools()
    tools.valves.MCP_BASE_URL = "http://mcp.internal:8090"
    tools.valves.MCP_BRIDGE_KEY = SecretStr("bridge-test-secret")
    return SimpleNamespace(module=module, tools=tools, calls=calls, data=payload, record=record, user=user, request=request, emitter=emitter)


def _upload(companion, **kwargs):
    return companion.tools.upload_attachment_to_oxicloud(attachment_id="file-1", path="docs/data.bin",
        __files__=[{"id": "file-1", "path": "/etc/shadow"}], __user__={"id": "alice", "email": "forged@example.test", "role": "admin"},
        __request__=companion.request, **kwargs)


async def test_attachment_stream_roundtrip_metadata_and_download_files_event(companion, monkeypatch):
    chunks, upstream = [], []
    class Transport(httpx.AsyncBaseTransport):
        async def handle_async_request(self, request):
            assert request.url == "http://mcp.internal:8090/mcp/pim/files/docs/data.bin"
            assert request.headers["authorization"] == "Bearer bridge-test-secret"
            assert request.headers["x-openwebui-user-email"] == "alice@example.test"
            assert request.headers["x-openwebui-user-role"] == "user"
            upstream.append(request.method)
            if request.method == "PUT":
                assert request.headers["if-none-match"] == "*"
                async for chunk in request.stream:
                    chunks.append(chunk)
                assert b"".join(chunks) == companion.data
                return httpx.Response(201, json={"ok": True, "bytes": len(companion.data), "sha256": hashlib.sha256(companion.data).hexdigest(), "etag": '"v1"'})
            return httpx.Response(200, content=companion.data, headers={"Content-Type": "application/octet-stream"})
    monkeypatch.setattr(companion.tools, "_client", lambda: httpx.AsyncClient(transport=Transport(), follow_redirects=False))
    uploaded = json.loads(await _upload(companion))
    downloaded = json.loads(await companion.tools.download_oxicloud_file("docs/data.bin", __user__={"id": "alice"},
        __request__=companion.request, __event_emitter__=companion.emitter))
    assert uploaded["ok"] and downloaded["ok"]
    assert max(map(len, chunks)) <= 65536 and len(chunks) > 1
    assert upstream == ["PUT", "GET"]
    assert companion.calls.storage == ["storage://opaque-file-record"]
    saved = companion.calls.saved[0]
    assert saved[:3] == (companion.data, "data.bin", "application/octet-stream")
    assert saved[3].closed
    assert downloaded["download_url"] == "/api/v1/files/saved-1/content?attachment=true"
    assert companion.calls.events == [{"type": "files", "data": {"files": [{"type": "file", "id": "saved-1", "name": "data.bin", "url": downloaded["download_url"]}]}}]
    assert "PRIVATE-BINARY" not in json.dumps([uploaded, downloaded])
    assert "bridge-test-secret" not in json.dumps([uploaded, downloaded])


async def test_attachment_membership_and_record_permission_before_storage_or_http(companion, monkeypatch):
    def no_client():
        pytest.fail("Unauthorized input must not contact MCP")
    monkeypatch.setattr(companion.tools, "_client", no_client)
    result = json.loads(await companion.tools.upload_attachment_to_oxicloud("file-1", "data.bin", __files__=[{"id": "different", "path": "/etc/shadow"}], __user__={"id": "alice"}))
    assert not result["ok"] and companion.calls.files == []
    companion.record.user_id = "bob"
    result = json.loads(await _upload(companion))
    assert not result["ok"] and companion.calls.storage == []
    assert companion.calls.access == [("file-1", "read", "alice")]


@pytest.mark.parametrize("base", ["file:///tmp", "https://user:password@mcp.test", "http://mcp.test/?key=secret", "http://mcp.test/#fragment", "http://mcp.test:bad", "http://mcp.test\r\nX:bad"])
async def test_invalid_admin_base_url_is_rejected_without_http(companion, monkeypatch, base):
    companion.tools.valves.MCP_BASE_URL = base
    monkeypatch.setattr(companion.tools, "_client", lambda: pytest.fail("No HTTP for invalid configuration"))
    assert not json.loads(await _upload(companion))["ok"]


@pytest.mark.parametrize("path", ["../secret.bin", "%2e%2e/secret.bin", "https://evil.test/file", "dir/file\n.bin"])
async def test_model_cannot_supply_local_or_remote_path(companion, monkeypatch, path):
    monkeypatch.setattr(companion.tools, "_client", lambda: pytest.fail("No HTTP for invalid paths"))
    assert not json.loads(await companion.tools.download_oxicloud_file(path, __user__={"id": "alice"}, __request__=companion.request))["ok"]


async def test_existing_matching_pim_connection_reuses_auth_but_actual_identity_wins(companion, monkeypatch):
    companion.tools.valves.MCP_BRIDGE_KEY = SecretStr("")
    companion.calls.connections = [{"type": "mcp", "url": "http://mcp.internal:8090/mcp/pim/", "auth_type": "bearer", "key": "existing-key", "config": {"enable": True}}]
    async def handler(request):
        assert request.headers["authorization"] == "Bearer existing-key"
        assert request.headers["x-openwebui-user-email"] == "alice@example.test"
        assert request.headers["x-openwebui-user-role"] == "user"
        body = await request.aread()
        return httpx.Response(201, json={"ok": True, "bytes": len(body), "sha256": hashlib.sha256(body).hexdigest()})
    monkeypatch.setattr(companion.tools, "_client", lambda: httpx.AsyncClient(transport=httpx.MockTransport(handler), follow_redirects=False))
    assert json.loads(await _upload(companion))["ok"] and len(companion.calls.headers) == 1


@pytest.mark.parametrize("change", [{"url": "http://other.internal/mcp/pim"}, {"auth_type": "session"}, {"config": {"enable": False}}, {"deny_access": True}])
async def test_connection_fallback_respects_url_mode_enable_and_access(companion, monkeypatch, change):
    companion.tools.valves.MCP_BRIDGE_KEY = SecretStr("")
    connection = {"type": "mcp", "url": "http://mcp.internal:8090/mcp/pim", "auth_type": "bearer", "key": "existing-key", "config": {"enable": True}}
    connection.update({k: v for k, v in change.items() if k != "deny_access"})
    companion.calls.connections = [connection]
    companion.calls.connection_access = not change.get("deny_access", False)
    monkeypatch.setattr(companion.tools, "_client", lambda: pytest.fail("No authorized matching connection"))
    assert not json.loads(await _upload(companion))["ok"]


async def test_transfer_failure_and_download_size_limit_do_not_save_or_expose_secret(companion, monkeypatch):
    async def handler(request):
        if request.method == "PUT":
            return httpx.Response(412, text="private upstream body bridge-test-secret")
        return httpx.Response(200, content=b"x" * 100, headers={"Content-Type": "application/octet-stream"})
    monkeypatch.setattr(companion.tools, "_client", lambda: httpx.AsyncClient(transport=httpx.MockTransport(handler), follow_redirects=False))
    upload = json.loads(await _upload(companion, etag='"previous"'))
    assert not upload["ok"] and "412" in upload["error"] and "secret" not in upload["error"]
    companion.tools.valves.MAX_TRANSFER_BYTES = 8
    download = json.loads(await companion.tools.download_oxicloud_file("file.bin", __user__={"id": "alice"}, __request__=companion.request))
    assert not download["ok"] and companion.calls.saved == []


@pytest.mark.parametrize("length", ["999", "", "not-a-size"])
async def test_download_rejects_truncated_or_invalid_length_and_cleans_tempfile(companion, monkeypatch, length):
    handles = []
    original = companion.module.tempfile.TemporaryFile
    def temporary(*args, **kwargs):
        handle = original(*args, **kwargs)
        handles.append(handle)
        return handle
    monkeypatch.setattr(companion.module.tempfile, "TemporaryFile", temporary)
    async def handler(request):
        return httpx.Response(200, content=b"short", headers={"Content-Length": length})
    monkeypatch.setattr(companion.tools, "_client", lambda: httpx.AsyncClient(transport=httpx.MockTransport(handler), follow_redirects=False))
    result = json.loads(await companion.tools.download_oxicloud_file("short.bin", __user__={"id": "alice"}, __request__=companion.request))
    assert not result["ok"] and companion.calls.saved == []
    assert handles and all(handle.closed for handle in handles)


async def test_chunked_download_limit_is_enforced_before_openwebui_save(companion, monkeypatch):
    class Body(httpx.AsyncByteStream):
        async def __aiter__(self):
            yield b"small"
            yield b"too-large"
    async def handler(request):
        return httpx.Response(200, stream=Body())
    companion.tools.valves.MAX_TRANSFER_BYTES = 8
    monkeypatch.setattr(companion.tools, "_client", lambda: httpx.AsyncClient(transport=httpx.MockTransport(handler), follow_redirects=False))
    result = json.loads(await companion.tools.download_oxicloud_file("chunked.bin", __user__={"id": "alice"}, __request__=companion.request))
    assert not result["ok"] and companion.calls.saved == []


async def test_explicit_key_overrides_connection_and_update_uses_if_match(companion, monkeypatch):
    companion.record.user_id = "other"
    companion.calls.shared_access = True
    calls = []
    async def handler(request):
        calls.append(request)
        assert request.headers["authorization"] == "Bearer bridge-test-secret"
        assert request.headers["if-match"] == '"previous"' and "if-none-match" not in request.headers
        body = await request.aread()
        return httpx.Response(200, json={"ok": True, "bytes": len(body), "sha256": hashlib.sha256(body).hexdigest()})
    monkeypatch.setattr(companion.tools, "_client", lambda: httpx.AsyncClient(transport=httpx.MockTransport(handler), follow_redirects=False))
    assert json.loads(await _upload(companion, etag='"previous"'))["ok"]
    assert len(calls) == 1 and companion.calls.headers == []
    assert companion.calls.access == [("file-1", "read", "alice")]


async def test_redirects_are_not_followed_and_never_save_a_download(companion, monkeypatch):
    calls = []
    async def handler(request):
        calls.append(request.url)
        return httpx.Response(307, headers={"Location": "https://other.test/private"})
    monkeypatch.setattr(companion.tools, "_client", lambda: httpx.AsyncClient(transport=httpx.MockTransport(handler), follow_redirects=False))
    assert not json.loads(await _upload(companion))["ok"]
    assert not json.loads(await companion.tools.download_oxicloud_file("file.bin", __user__={"id": "alice"}, __request__=companion.request))["ok"]
    assert len(calls) == 2 and all(url.host == "mcp.internal" for url in calls)
    assert not companion.calls.saved
