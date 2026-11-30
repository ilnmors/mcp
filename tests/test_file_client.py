from __future__ import annotations

import hashlib
import stat

import httpx
import pytest

from ilnmors_mcp import file_client


def factory(handler):
    transport = httpx.MockTransport(handler)
    return lambda **kwargs: httpx.Client(transport=transport, **kwargs)


def test_upload_streams_bytes_with_create_precondition_and_safe_metadata(tmp_path):
    source = tmp_path / "photo.bin"
    payload = bytes(range(256)) * 64
    source.write_bytes(payload)
    seen = {}

    def handler(request):
        seen["url"] = str(request.url)
        seen["headers"] = request.headers
        seen["body"] = request.read()
        return httpx.Response(201, json={
            "ok": True, "bytes": len(payload), "sha256": hashlib.sha256(payload).hexdigest(),
            "etag": '"etag-1"', "path": "/uploads/photo.bin",
        })

    result = file_client.upload_file(
        "http://host.containers.internal:8090/mcp/pim", "uploads/ภาพ data.bin", source,
        key="test-key", client_factory=factory(handler),
    )
    assert seen["url"] == "http://host.containers.internal:8090/mcp/pim/files/uploads/%E0%B8%A0%E0%B8%B2%E0%B8%9E%20data.bin"
    assert seen["headers"]["authorization"] == "Bearer test-key"
    assert seen["headers"]["if-none-match"] == "*"
    assert seen["headers"]["content-length"] == str(len(payload))
    assert seen["body"] == payload
    assert result == {
        "operation": "upload", "path": "/uploads/ภาพ data.bin", "bytes": len(payload),
        "sha256": hashlib.sha256(payload).hexdigest(), "etag": '"etag-1"',
    }


def test_upload_replacement_requires_strong_current_etag(tmp_path):
    source = tmp_path / "file.txt"
    source.write_text("new", encoding="utf-8")
    seen = {}

    def handler(request):
        seen.update(request.headers)
        return httpx.Response(200, json={
            "ok": True, "bytes": 3, "sha256": hashlib.sha256(b"new").hexdigest(), "etag": '"next"',
        })

    file_client.upload_file(
        "https://mcp.example.test", "file.txt", source, key="k", etag='"current"',
        client_factory=factory(handler),
    )
    assert seen["if-match"] == '"current"'
    for bad in ("*", "W/\"weak\"", "etag", '"bad\nvalue"'):
        with pytest.raises(file_client.TransferError):
            file_client.upload_file("https://mcp.example.test", "file.txt", source, key="k", etag=bad)


def test_upload_rejects_server_metadata_that_does_not_match_payload(tmp_path):
    source = tmp_path / "file.txt"
    source.write_text("secret file content", encoding="utf-8")
    handler = lambda request: httpx.Response(201, json={
        "ok": True, "bytes": 1, "sha256": "incorrect", "etag": '"etag"',
    })
    with pytest.raises(file_client.TransferError, match="did not match"):
        file_client.upload_file(
            "https://mcp.example.test", "remote.txt", source, key="k", client_factory=factory(handler)
        )


def test_download_streams_to_private_temp_and_publishes_atomically(tmp_path):
    target = tmp_path / "received.bin"
    payload = b"some binary\x00data" * 12000
    seen = {}

    def handler(request):
        seen["url"] = str(request.url)
        seen["authorization"] = request.headers.get("authorization")
        return httpx.Response(200, headers={"content-length": str(len(payload)), "etag": '"download"'}, stream=httpx.ByteStream(payload))

    result = file_client.download_file(
        "https://mcp.example.test/mcp/pim", "dir/file.bin", target,
        key="download-key", client_factory=factory(handler),
    )
    assert seen == {
        "url": "https://mcp.example.test/mcp/pim/files/dir/file.bin",
        "authorization": "Bearer download-key",
    }
    assert target.read_bytes() == payload
    assert stat.S_IMODE(target.stat().st_mode) == 0o600
    assert result["bytes"] == len(payload)
    assert result["sha256"] == hashlib.sha256(payload).hexdigest()
    assert result["etag"] == '"download"'
    assert not list(tmp_path.glob(".mcp-download-*"))


def test_download_no_overwrite_race_and_explicit_overwrite(tmp_path):
    target = tmp_path / "existing.txt"
    target.write_text("keep", encoding="utf-8")
    handler = lambda request: httpx.Response(200, stream=httpx.ByteStream(b"replace"))
    with pytest.raises(file_client.TransferError, match="already exists"):
        file_client.download_file("https://mcp.example.test", "remote.txt", target, key="k", client_factory=factory(handler))
    assert target.read_text(encoding="utf-8") == "keep"
    file_client.download_file(
        "https://mcp.example.test", "remote.txt", target, key="k", overwrite=True,
        client_factory=factory(handler),
    )
    assert target.read_bytes() == b"replace"


def test_download_partial_stream_failure_does_not_publish_or_leave_temp(tmp_path):
    target = tmp_path / "partial.bin"

    class BrokenStream(httpx.SyncByteStream):
        def __iter__(self):
            yield b"partial"
            raise httpx.ReadError("private response details")

        def close(self):
            pass

    def handler(request):
        return httpx.Response(200, stream=BrokenStream())

    with pytest.raises(file_client.TransferError, match="Download failed"):
        file_client.download_file(
            "https://mcp.example.test", "remote.bin", target, key="k", client_factory=factory(handler)
        )
    assert not target.exists()
    assert not list(tmp_path.glob(".mcp-download-*"))


@pytest.mark.parametrize("value", ["", "../escape", "a/../b", "a//b", "a\\b", "a\x00b", "a/%252e%252e/b", "a%2fb"])
def test_rejects_invalid_remote_paths(value):
    with pytest.raises(file_client.TransferError):
        file_client._endpoint("https://mcp.example.test", value)


def test_leading_slash_is_normalized_and_ipv4_ipv6_loopback_http_is_allowed():
    assert file_client._endpoint("http://127.0.0.1:8090", "/folder/file.bin") == (
        "http://127.0.0.1:8090/mcp/pim/files/folder/file.bin"
    )
    assert file_client._endpoint("http://[::1]:8090/mcp/pim", "folder/file.bin") == (
        "http://[::1]:8090/mcp/pim/files/folder/file.bin"
    )


def test_key_file_rejects_symlink(tmp_path):
    real_key = tmp_path / "real-key"
    real_key.write_text("secret", encoding="utf-8")
    real_key.chmod(0o600)
    link = tmp_path / "key-link"
    link.symlink_to(real_key)
    with pytest.raises(file_client.TransferError):
        file_client._read_key_file(link)


@pytest.mark.parametrize("url", [
    "http://example.test", "https://user:pass@example.test", "https://example.test?x=1",
    "https://example.test/#fragment", "ftp://example.test", "http://host.containers.internal:8090/?x=1",
])
def test_rejects_invalid_or_insecure_urls(url):
    with pytest.raises(file_client.TransferError):
        file_client._endpoint(url, "file")


def test_key_file_requires_exact_0600_and_never_prints_key(tmp_path, capsys):
    key_file = tmp_path / "key"
    key_file.write_text("secret-key\n", encoding="utf-8")
    key_file.chmod(0o640)
    source = tmp_path / "upload.txt"
    source.write_text("data", encoding="utf-8")
    assert file_client.main(["--url", "https://mcp.example.test", "--key-file", str(key_file),
                             "upload", str(source), "remote.txt"]) == 1
    output = capsys.readouterr()
    assert "0600" in output.err
    assert "secret-key" not in output.out + output.err
    key_file.chmod(0o600)
    assert file_client._read_key_file(key_file) == "secret-key\n"


def test_forwarded_identity_headers_are_optional_and_env_backed(monkeypatch):
    monkeypatch.setenv("ILNMORS_MCP_USER_EMAIL", "user@example.test")
    monkeypatch.setenv("ILNMORS_MCP_USER_ROLE", "user")
    headers = file_client._credentials("k", None, None)
    assert headers == {
        "Authorization": "Bearer k",
        "X-OpenWebUI-User-Email": "user@example.test",
        "X-OpenWebUI-User-Role": "user",
    }


def test_cli_prints_only_json_result_and_safe_error(monkeypatch, capsys, tmp_path):
    source = tmp_path / "local.txt"
    source.write_text("x", encoding="utf-8")
    monkeypatch.setenv("ILNMORS_MCP_ACCESS_KEY", "key-secret")

    monkeypatch.setattr(file_client, "upload_file", lambda *args, **kwargs: {
        "operation": "upload", "path": "/dest.txt", "bytes": 1, "sha256": "00", "etag": '"ok"',
    })
    assert file_client.main(["--url", "https://mcp.example.test", "upload", str(source), "dest.txt"]) == 0
    output = capsys.readouterr()
    assert '"operation": "upload"' in output.out
    assert "key-secret" not in output.out + output.err

    monkeypatch.setattr(file_client, "upload_file", lambda *args, **kwargs: (_ for _ in ()).throw(
        file_client.TransferError("Upload failed (HTTP 500).")
    ))
    assert file_client.main(["--url", "https://mcp.example.test", "upload", str(source), "dest.txt"]) == 1
    output = capsys.readouterr()
    assert "key-secret" not in output.out + output.err
    assert "https://mcp.example.test" not in output.out + output.err
    assert "server body" not in output.out + output.err
