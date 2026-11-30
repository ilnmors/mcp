"""Tests for the shell-quoting-free local healthcheck entry point."""

from __future__ import annotations

from contextlib import AbstractContextManager
from types import SimpleNamespace
from typing import Any

import httpx

from ilnmors_mcp import healthcheck


class _Response(AbstractContextManager):
    def __init__(self, status_code: int, body: bytes, headers: dict[str, str] | None = None):
        self.status_code = status_code
        self.body = body
        self.headers = headers or {}

    def __enter__(self):
        return self

    def __exit__(self, *_exc):
        return False

    def iter_bytes(self, chunk_size: int = 1024):
        for start in range(0, len(self.body), chunk_size):
            yield self.body[start : start + chunk_size]


class _Client:
    instances: list["_Client"] = []
    response_map: dict[str, Any] = {}

    def __init__(self, *, timeout: float, follow_redirects: bool):
        self.timeout = timeout
        self.follow_redirects = follow_redirects
        self.calls: list[str] = []
        self.responses = dict(self.response_map)
        self.__class__.instances.append(self)

    def __enter__(self):
        return self

    def __exit__(self, *_exc):
        return False

    def stream(self, method: str, url: str):
        assert method == "GET"
        self.calls.append(url)
        result = self.responses.get(url)
        if isinstance(result, Exception):
            raise result
        return result


def _install(monkeypatch, ui_port: int | None, responses: dict[str, Any], port: int = 8090) -> None:
    _Client.instances.clear()
    monkeypatch.setattr(
        healthcheck,
        "load_config",
        lambda: SimpleNamespace(server=SimpleNamespace(port=port, ui_port=ui_port)),
    )
    monkeypatch.setattr(healthcheck.httpx, "Client", _Client)
    _Client.response_map = responses


def _response(status: int = 200, body: bytes = b'{"status":"ok"}', headers=None) -> _Response:
    return _Response(status, body, headers)


def test_healthcheck_checks_internal_and_optional_ui_ports(monkeypatch) -> None:
    responses = {
        "http://127.0.0.1:8090/healthz": _response(),
        "http://127.0.0.1:8091/healthz": _response(),
    }
    _install(monkeypatch, 8091, responses)
    assert healthcheck.main() == 0
    client = _Client.instances[-1]
    assert client.calls == ["http://127.0.0.1:8090/healthz", "http://127.0.0.1:8091/healthz"]
    assert client.timeout == 2.0 and client.follow_redirects is False


def test_healthcheck_only_checks_internal_when_ui_port_is_none(monkeypatch) -> None:
    _install(monkeypatch, None, {"http://127.0.0.1:8090/healthz": _response()})
    assert healthcheck.main() == 0
    assert _Client.instances[-1].calls == ["http://127.0.0.1:8090/healthz"]


def test_healthcheck_timeout_and_bad_responses_return_one_without_details(monkeypatch, capsys) -> None:
    timeout = httpx.TimeoutException("secret token and internal URL")
    _install(monkeypatch, None, {"http://127.0.0.1:8090/healthz": timeout})
    assert healthcheck.main() == 1
    assert "secret token" not in capsys.readouterr().err

    for response in (_response(status=503, body=b"private body"), _response(body=b'{"status":"down"}'), _response(body=b"not json")):
        _install(monkeypatch, None, {"http://127.0.0.1:8090/healthz": response})
        assert healthcheck.main() == 1


def test_healthcheck_rejects_oversized_body_and_config_errors(monkeypatch, capsys) -> None:
    large = _response(body=b'{"status":"ok"}' + (b" " * 5000))
    _install(monkeypatch, None, {"http://127.0.0.1:8090/healthz": large})
    assert healthcheck.main() == 1

    monkeypatch.setattr(healthcheck, "load_config", lambda: (_ for _ in ()).throw(RuntimeError("secret config")))
    assert healthcheck.main() == 1
    assert "secret config" not in capsys.readouterr().err
