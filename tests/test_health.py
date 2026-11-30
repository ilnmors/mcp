"""Whole-gateway checks stay within the caller's identity/domain boundary."""

import asyncio
import json

import httpx

from ilnmors_mcp import health
from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.context import RequestUser, reset_current_user, set_current_user


class Registry:
    def tool(self, **kwargs):
        def register(function):
            self.function = function
            self.annotations = kwargs["annotations"]
            return function
        return register


def run_check(cfg, user, handler):
    registry = Registry()
    health.register(registry, cfg, httpx.MockTransport(handler))
    assert registry.annotations.readOnlyHint is True
    token = set_current_user(user)
    try:
        return json.loads(asyncio.run(registry.function()))
    finally:
        reset_current_user(token)


def test_health_uses_only_caller_credentials_and_returns_no_upstream_data():
    requests = []
    cfg = AppConfig(server=ServerConfig(), services={
        "linkding": {"base_url": "https://linkding.test"},
        "outline": {"base_url": "https://outline.test"}}, users={
        "alice@example.test": {"linkding": {"token": "alice-token"}},
        "bob@example.test": {"outline": {"token": "bob-token"}}})
    def handler(request):
        requests.append(request)
        assert request.headers["authorization"] == "Token alice-token"
        return httpx.Response(200, json={"private": "do not return me"})
    result = run_check(cfg, RequestUser(email="alice@example.test"), handler)
    assert len(requests) == 1
    assert result["count"] == 2 and result["healthy"] == 1
    assert {row["service"]: row["status"] for row in result["services"]} == {
        "linkding": "ok", "outline": "missing_credentials"}
    assert all(row["latency_ms"] >= 0 for row in result["services"])
    assert "token" not in json.dumps(result) and "do not return" not in json.dumps(result)


def test_health_respects_key_domains_and_admin_privileges():
    cfg = AppConfig(server=ServerConfig(), services={
        "prometheus": {"base_url": "https://prometheus.test"},
        "loki": {"base_url": "https://loki.test", "tenant": "lab"},
        "linkding": {"base_url": "https://linkding.test"}})
    seen = []
    def handler(request):
        seen.append(request)
        if request.url.host == "loki.test":
            assert request.headers["x-scope-orgid"] == "lab"
        return httpx.Response(200)
    limited = run_check(cfg, RequestUser(email="admin@example.test", role="admin", domains=frozenset({"home"})), handler)
    assert limited["count"] == 0 and seen == []
    regular = run_check(cfg, RequestUser(email="user@example.test", domains=frozenset({"ops"})), handler)
    assert regular["count"] == 0 and seen == []
    admin = run_check(cfg, RequestUser(email="admin@example.test", role="admin", domains=frozenset({"ops"})), handler)
    assert admin["healthy"] == 2
    assert {r.url.path for r in seen} == {"/-/ready", "/ready"}


def test_health_timeout_does_not_leak_request_url_or_credentials():
    cfg = AppConfig(server=ServerConfig(), services={"prometheus": {"base_url": "https://secret.test"}})
    def handler(request):
        raise httpx.ReadTimeout("password=private https://secret.test", request=request)
    result = run_check(cfg, RequestUser(email="admin@example.test", role="admin"), handler)
    assert result["services"][0]["status"] == "timeout"
    assert "secret.test" not in json.dumps(result) and "private" not in json.dumps(result)
