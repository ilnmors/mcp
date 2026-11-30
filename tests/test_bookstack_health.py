"""Mocked health-check contract for BookStack authentication and endpoint."""

from __future__ import annotations

import asyncio
import json
from urllib.parse import parse_qs

import httpx

from ilnmors_mcp.catalog import test_service_connection as check_service_connection
from ilnmors_mcp.config import AppConfig, ServerConfig


TOKEN_ID = "bookstack-id-secret"
TOKEN_SECRET = "bookstack-api-secret"


def _config() -> AppConfig:
    return AppConfig(
        server=ServerConfig(http_timeout_seconds=3.0),
        services={"bookstack": {"base_url": "https://bookstack.test"}},
    )


def _check(response: httpx.Response):
    calls = []

    def handler(request: httpx.Request) -> httpx.Response:
        calls.append(request)
        return response

    result = asyncio.run(
        check_service_connection(
            _config(),
            "bookstack",
            {"token_id": TOKEN_ID, "token_secret": TOKEN_SECRET},
            transport=httpx.MockTransport(handler),
        )
    )
    return result, calls


def test_bookstack_health_uses_books_endpoint_and_accepts_empty_data() -> None:
    result, calls = _check(httpx.Response(200, json={"data": []}))
    assert len(calls) == 1
    request = calls[0]
    assert request.method == "GET"
    assert request.url.path == "/api/books"
    assert parse_qs(request.url.query.decode()) == {"count": ["1"]}
    assert request.headers["authorization"] == f"Token {TOKEN_ID}:{TOKEN_SECRET}"
    assert result == {"ok": True, "status": "ok", "http_status": 200}


def test_bookstack_health_maps_auth_failures_and_never_exposes_body_or_secret() -> None:
    for code, status in ((401, "unauthorized"), (403, "forbidden")):
        result, _calls = _check(
            httpx.Response(code, json={"detail": "private response body", "secret": TOKEN_SECRET})
        )
        assert result == {"ok": False, "status": status, "http_status": code}
        serialized = json.dumps(result)
        assert "private response body" not in serialized
        assert TOKEN_SECRET not in serialized and TOKEN_ID not in serialized
