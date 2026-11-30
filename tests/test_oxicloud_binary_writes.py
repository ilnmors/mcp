"""Mocked binary uploads preserve bytes and enforce conditional writes."""
import base64
import hashlib
import json

import httpx
import pytest
from starlette.testclient import TestClient

from test_oxicloud_paging import _app, _call, _range_handler


def _encoded(data):
    return base64.b64encode(data).decode("ascii")


def test_binary_create_download_update_roundtrip_and_small_result():
    stored = {}
    writes = []
    def handler(req):
        assert req.headers["authorization"] == "Basic " + _encoded(b"alice:test-only")
        if req.method == "GET":
            return _range_handler(stored["data"], stored["mime"])(req)
        assert req.method == "PUT" and req.url.path == "/webdav/files/raw.bin"
        writes.append(req)
        if "data" not in stored:
            assert req.headers["if-none-match"] == "*" and "if-match" not in req.headers
            status, etag = 201, '"v1"'
        else:
            assert req.headers["if-match"] == '"v1"' and "if-none-match" not in req.headers
            status, etag = 204, '"v2"'
        stored.update(data=req.content, mime=req.headers["content-type"])
        return httpx.Response(status, headers={"ETag": etag})
    first_bytes = b"\x00\xff\x80binary\x00"
    updated_bytes = b"\xff\x00updated\xfe"
    with TestClient(_app(handler)) as client:
        created = _call(client, "oxicloud_file_create_bytes", {"path": "files/raw.bin", "content_base64": _encoded(first_bytes)})
        downloaded = _call(client, "oxicloud_files_read_bytes", {"path": "files/raw.bin"})
        assert base64.b64decode(downloaded["content_base64"]) == first_bytes
        updated = _call(client, "oxicloud_file_update_bytes", {"path": "files/raw.bin", "content_base64": _encoded(updated_bytes), "etag": created["etag"], "mime_type": "application/x-test"})
        downloaded2 = _call(client, "oxicloud_files_read_bytes", {"path": "files/raw.bin"})
    assert base64.b64decode(downloaded2["content_base64"]) == updated_bytes
    assert len(writes) == 2 and writes[1].headers["content-type"] == "application/x-test"
    for result, data, etag in ((created, first_bytes, '"v1"'), (updated, updated_bytes, '"v2"')):
        assert set(result) == {"ok", "path", "etag", "bytes", "sha256"}
        assert result["path"] == "/files/raw.bin" and result["etag"] == etag
        assert result["bytes"] == len(data) and result["sha256"] == hashlib.sha256(data).hexdigest()
        assert "content_base64" not in result


@pytest.mark.parametrize("overrides", [
    {"content_base64": "bad whitespace\n"}, {"content_base64": "a==="}, {"content_base64": "!!!!"},
    {"content_base64": "AAAA===="}, {"content_base64": "Zh=="}, {"content_base64": "가"},
    {"content_base64": _encoded(b"x" * 9)}, {"content_base64": _encoded(b"x" * 20)},
    {"path": "../secret.bin"}, {"path": "%2e%2e/secret.bin"}, {"path": "https://other.test/file.bin"},
    {"mime_type": "application/octet-stream\r\nX-Bad: injected"}, {"mime_type": "application/\x00bad"},
    {"mime_type": "not-a-media-type"}, {"mime_type": "text/한글"},
])
def test_invalid_binary_input_is_rejected_before_upstream(overrides):
    requests = []
    def handler(req):
        requests.append(req)
        return httpx.Response(201)
    with TestClient(_app(handler, max_bytes=8)) as client:
        result = _call(client, "oxicloud_file_create_bytes", {"path": "raw.bin", "content_base64": _encoded(b"\xff"), **overrides}, error=True)
    assert not requests and not result["ok"]


@pytest.mark.parametrize("etag", ["", "*", "W/\"weak\"", "unquoted", '"a", "b"', '"bad\r\nX: y"'])
def test_update_requires_specific_strong_etag_before_upstream(etag):
    calls = []
    def handler(req):
        calls.append(req)
        return httpx.Response(204)
    with TestClient(_app(handler)) as client:
        _call(client, "oxicloud_file_update_bytes", {"path": "raw.bin", "content_base64": "", "etag": etag}, error=True)
    assert calls == []


@pytest.mark.parametrize("status", [409, 412, 307])
@pytest.mark.parametrize("tool", ["oxicloud_file_create_bytes", "oxicloud_file_update_bytes"])
def test_binary_conflict_precondition_and_redirect_remain_errors(status, tool):
    calls = []
    def handler(req):
        calls.append(req)
        return httpx.Response(status, headers={"Location": "http://other.test/leak"})
    args = {"path": "raw.bin", "content_base64": _encoded(b"\x00\xff")}
    if tool.endswith("update_bytes"):
        args["etag"] = '"previous"'
    with TestClient(_app(handler)) as client:
        result = _call(client, tool, args, error=True)
    assert len(calls) == 1 and str(status) in json.dumps(result)


def test_binary_zero_length_and_exact_size_limit_are_accepted():
    lengths = []
    def handler(req):
        lengths.append(len(req.content))
        return httpx.Response(201, headers={"ETag": '"empty-or-full"'})
    with TestClient(_app(handler, max_bytes=8)) as client:
        for data in (b"", b"x" * 8):
            result = _call(client, "oxicloud_file_create_bytes", {"path": "raw.bin", "content_base64": _encoded(data)})
            assert result["bytes"] == len(data)
    assert lengths == [0, 8]
