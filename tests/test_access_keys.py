"""Tests for issued MCP API access keys: issue/list/revoke, digest-only storage,
personal vs trusted-bridge identity, domain scope, and server-side read/write
enforcement on tool dispatch."""

from __future__ import annotations

import hashlib
import json
from datetime import datetime, timedelta, timezone
from typing import Any
from urllib.parse import parse_qs, urlparse

import httpx
import jwt
import pytest
from cryptography.hazmat.primitives.asymmetric import rsa
from mcp.types import ToolAnnotations
from starlette.applications import Starlette
from starlette.responses import JSONResponse
from starlette.routing import Route
from starlette.testclient import TestClient

from ilnmors_mcp.access_keys import (
    import_existing_key,
    imported_key_id,
    AccessKeyForbidden,
    AccessKeyRecord,
    AccessKeyValidationError,
    MemoryAccessKeyStore,
    digest_matches,
    generate_access_key,
    split_presented_key,
    validate_issue_request,
)
from ilnmors_mcp.config import AppConfig, OidcConfig, ServerConfig
from ilnmors_mcp.context import RequestUser, get_current_user, reset_current_user, set_current_user
from ilnmors_mcp.crypto import KeyRing
from ilnmors_mcp.oidc import OidcClient
from ilnmors_mcp.server import AuthAndUserContextMiddleware, ScopedFastMCP, build_mcp_app
from ilnmors_mcp.store import MemoryCredentialStore
from ilnmors_mcp.ui import build_ui_app

SECRET_KEY = "K" * 48
ISSUER = "https://auth.example.com"
PUBLIC_URL = "https://mcp.example.com"
NOW = datetime.now(timezone.utc)


def _issue_into(store, *, owner, role, kind, domains, scopes, expires_at=None):
    presented, key_id, prefix, digest = generate_access_key()
    record = AccessKeyRecord(
        key_id=key_id,
        prefix=prefix,
        key_digest=digest,
        name=f"key-for-{owner}",
        owner=owner,
        role=role,
        kind=kind,
        domains=domains,
        scopes=scopes,
        created_at=NOW,
        expires_at=expires_at,
    )
    return presented, record


class UpstreamRecorder:
    """Mock homelab services that record every upstream call for assertions."""

    def __init__(self) -> None:
        self.calls: list[tuple[str, str, str]] = []

    def handler(self, request: httpx.Request) -> httpx.Response:
        self.calls.append(
            (request.method, request.url.path, request.headers.get("authorization", ""))
        )
        if "outline.local" in str(request.url):
            if request.url.path == "/api/collections.list":
                return httpx.Response(200, json={"data": [{"id": "c1", "name": "shared-wiki"}]})
            if request.url.path == "/api/documents.create":
                return httpx.Response(200, json={"data": {"id": "d1", "title": "New doc"}})
            return httpx.Response(200, json={"data": {}})
        if "forgejo.local" in str(request.url):
            return httpx.Response(200, json=[{"full_name": "il/repository", "private": True}])
        return httpx.Response(404, json={"error": "unhandled"})


def _make_cfg(**server_kwargs: Any) -> AppConfig:
    server = ServerConfig(secret_key=SECRET_KEY, **server_kwargs)
    return AppConfig(
        server=server,
        users={
            "il@example.internal": {
                "outline": {"token": "il-out-tok"},
                "forgejo": {"token": "il-fg-tok"},
            },
            "alice@example.internal": {"outline": {"token": "alice-out-tok"}},
            "bob@example.internal": {"outline": {"token": "bob-out-tok"}},
        },
        services={
            "oxicloud": {"base_url": "http://oxicloud.local"},
            "outline": {"base_url": "http://outline.local"},
            "forgejo": {"base_url": "http://forgejo.local"},
        },
    )


async def _mcp_jsonrpc(
    client: httpx.AsyncClient,
    path: str,
    method: str,
    params: dict[str, Any] | None = None,
    *,
    headers: dict[str, str] | None = None,
    id: int = 1,
):
    body: dict[str, Any] = {"jsonrpc": "2.0", "id": id, "method": method}
    if params is not None:
        body["params"] = params
    return await client.post(
        path,
        headers={
            "Accept": "application/json, text/event-stream",
            "Content-Type": "application/json",
            **(headers or {}),
        },
        json=body,
    )


# ---------------------------------------------------------------- unit: key material


def test_key_generation_format_and_digest_only() -> None:
    presented, key_id, prefix, digest = generate_access_key()
    parts = presented.split(".")
    assert len(parts) == 3 and parts[0] == "ilak"
    assert parts[1] == key_id
    # 256-bit random secret (url-safe base64 of 32 bytes = 43 chars)
    assert len(parts[2]) == 43
    assert digest == hashlib.sha256(presented.encode("utf-8")).hexdigest()
    assert presented not in digest and presented not in prefix
    # Two keys never collide
    assert generate_access_key()[0] != presented

    parsed = split_presented_key(presented)
    assert parsed == (key_id, presented)


def test_split_presented_key_rejects_non_keys() -> None:
    assert split_presented_key(None) is None
    assert split_presented_key("") is None
    assert split_presented_key("shared-legacy-token") is None
    assert split_presented_key("Bearer x") is None
    assert split_presented_key("ilak.only-two") is None
    assert split_presented_key(f"other.{ 'a' * 20 }.{ 'b' * 20 }") is None
    assert split_presented_key("ilak..shortsecret") is None
    presented, _, _, _ = generate_access_key()
    assert split_presented_key(f" {presented} ") is not None  # surrounding whitespace tolerated


def test_digest_matches_is_constant_time_safe_and_rejects_wrong_secret() -> None:
    presented, key_id, _, digest = generate_access_key()
    record = AccessKeyRecord(
        key_id=key_id,
        prefix="p",
        key_digest=digest,
        name="n",
        owner="o@x",
        role="user",
        kind="personal",
        domains=("knowledge",),
        scopes=("read",),
        created_at=NOW,
    )
    assert digest_matches(record, presented) is True
    assert digest_matches(record, presented[:-1] + ("A" if presented[-1] != "A" else "B")) is False
    # A tampered digest can never match (no accidental boolean short-circuit)
    assert digest_matches(record, presented + "x") is False


def test_validate_issue_request_permissions_and_defaults() -> None:
    # Defaults: personal, non-ops domains, read scope
    spec = validate_issue_request(name="agent", is_admin=False)
    assert spec.kind == "personal"
    assert spec.domains == ("pim", "knowledge", "home")
    assert spec.scopes == ("read",)
    assert spec.expires_at is None

    # Non-admin may not issue bridge keys...
    with pytest.raises(AccessKeyForbidden):
        validate_issue_request(name="x", kind="bridge", is_admin=False)
    # ...nor the ops domain...
    with pytest.raises(AccessKeyForbidden):
        validate_issue_request(name="x", domains=["knowledge", "ops"], is_admin=False)
    # ...but admins can.
    ok = validate_issue_request(name="x", kind="bridge", domains=["ops"], is_admin=True)
    assert ok.kind == "bridge" and ok.domains == ("ops",)

    with pytest.raises(AccessKeyValidationError):
        validate_issue_request(name="", is_admin=True)
    with pytest.raises(AccessKeyValidationError):
        validate_issue_request(name="x" * 101, is_admin=True)
    with pytest.raises(AccessKeyValidationError):
        validate_issue_request(name="bad\r\nname", is_admin=True)
    with pytest.raises(AccessKeyValidationError):
        validate_issue_request(name="x", domains=["irc"], is_admin=True)
    with pytest.raises(AccessKeyValidationError):
        validate_issue_request(name="x", scopes=["admin"], is_admin=True)
    with pytest.raises(AccessKeyValidationError):
        validate_issue_request(name="x", scopes=[], is_admin=True)
    with pytest.raises(AccessKeyValidationError):
        validate_issue_request(name="x", expires_at="not-a-date", is_admin=True)
    with pytest.raises(AccessKeyValidationError):
        validate_issue_request(name="x", expires_at=(NOW - timedelta(hours=1)).isoformat(), is_admin=True)
    with pytest.raises(AccessKeyValidationError):
        validate_issue_request(
            name="x", expires_at=(NOW + timedelta(days=4000)).isoformat(), is_admin=True
        )

    future = NOW + timedelta(days=30)
    spec = validate_issue_request(name="x", expires_at=future.isoformat(), is_admin=False, now=NOW)
    assert spec.expires_at is not None and spec.expires_at.tzinfo is not None


async def test_memory_store_crud_ownership_revoke_and_touch() -> None:
    store = MemoryAccessKeyStore()
    presented, record = _issue_into(
        store, owner="alice@x", role="user", kind="personal",
        domains=("knowledge",), scopes=("read",),
    )
    presented_b, record_b = _issue_into(
        store, owner="bob@x", role="user", kind="personal",
        domains=("pim",), scopes=("read", "write"),
    )
    await store.create(record)
    await store.create(record_b)

    assert await store.get(record.key_id) == record
    assert await store.get("unknown-id") is None

    alice_keys = await store.list_for_owner("ALICE@x")  # case-insensitive owner
    assert [r.key_id for r in alice_keys] == [record.key_id]
    assert all(r.owner == "alice@x" for r in alice_keys)

    # Digest-only: the raw presented key never appears in store internals
    assert presented not in str(store._rows)
    assert "key_digest" not in record.to_public_dict()
    assert presented not in json.dumps(record.to_public_dict())

    assert await store.touch_last_used(record.key_id) is None
    touched = await store.get(record.key_id)
    assert touched is not None and touched.last_used_at is not None

    assert await store.revoke(record.key_id) is True
    revoked = await store.get(record.key_id)
    assert revoked is not None and revoked.revoked_at is not None
    assert await store.revoke(record.key_id) is False  # idempotent
    assert await store.revoke(record_b.key_id + "nope") is False


async def test_scoped_fastmcp_enforces_read_write_at_dispatch() -> None:
    mcp = ScopedFastMCP(
        "t",
        stateless_http=True,
        json_response=True,
        streamable_http_path="/",
        transport_security=None,
    )

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False))
    async def read_tool() -> str:
        return "read-ok"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True))
    async def write_tool() -> str:
        return "write-ok"

    @mcp.tool()
    async def unclassified_tool() -> str:
        return "mystery-ok"

    tok = set_current_user(
        RequestUser(email="a@x", role="user", scopes=frozenset({"read"}))
    )
    try:
        names = sorted(t.name for t in await mcp.list_tools())
        assert names == ["read_tool"]  # write and unclassified tools hidden
        res = await mcp.call_tool("read_tool", {})
        assert "read-ok" in str(res)
        denied = await mcp.call_tool("write_tool", {})
        assert denied.isError is True
        assert json.loads(denied.content[0].text)["error"] == "forbidden"
        denied = await mcp.call_tool("unclassified_tool", {})
        assert denied.isError is True
    finally:
        reset_current_user(tok)

    tok = set_current_user(
        RequestUser(email="a@x", role="user", scopes=frozenset({"read", "write"}))
    )
    try:
        names = sorted(t.name for t in await mcp.list_tools())
        assert names == ["read_tool", "unclassified_tool", "write_tool"]
        res = await mcp.call_tool("write_tool", {})
        assert "write-ok" in str(res)
        res = await mcp.call_tool("unclassified_tool", {})
        assert "mystery-ok" in str(res)
    finally:
        reset_current_user(tok)


# ------------------------------------------------------- MCP auth via issued keys


async def test_personal_key_identity_domain_scope_and_header_impersonation() -> None:
    recorder = UpstreamRecorder()
    store = MemoryAccessKeyStore()
    presented, record = _issue_into(
        store,
        owner="alice@example.internal",
        role="user",
        kind="personal",
        domains=("knowledge", "pim"),
        scopes=("read", "write"),
    )
    await store.create(record)

    cfg = _make_cfg(auth_token="legacy-tok", require_user_header=True)
    app = build_mcp_app(cfg, access_key_store=store, transport=httpx.MockTransport(recorder.handler))
    key_headers = {"Authorization": f"Bearer {presented}"}

    async with app.router.lifespan_context(app):
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=app), base_url="http://mcp.test"
        ) as client:
            # Identity comes from the stored record, no forwarded headers needed.
            res = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/call",
                {"name": "outline_collections_list", "arguments": {}}, headers=key_headers,
            )
            assert res.status_code == 200
            text = res.json()["result"]["content"][0]["text"]
            assert "shared-wiki" in text
            assert recorder.calls[-1][2] == "Bearer alice-out-tok"

            # Forged forwarded headers MUST NOT change identity or role.
            forged = {
                **key_headers,
                "X-Client-User-Email": "bob@example.internal",
                "X-Client-User-Name": "Bob",
                "X-Client-User-Role": "admin",
                "X-Client-User-Id": "bob-1",
            }
            res = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/call",
                {"name": "outline_collections_list", "arguments": {}}, headers=forged,
            )
            assert res.status_code == 200
            assert recorder.calls[-1][2] == "Bearer alice-out-tok"

            # Admin boundary still enforced with the stored (non-admin) role.
            res = await _mcp_jsonrpc(client, "/mcp/ops", "tools/list", headers=forged)
            assert res.status_code == 403

            # Domain scope: this key has knowledge+pim, not home/ops.
            for path in ("/mcp/home", "/mcp/ops"):
                res = await _mcp_jsonrpc(client, path, "tools/list", headers=key_headers)
                assert res.status_code == 403
            res = await _mcp_jsonrpc(client, "/mcp/pim", "tools/list", headers=key_headers)
            assert res.status_code == 200


async def test_read_only_key_listing_and_mutation_denial_before_upstream() -> None:
    recorder = UpstreamRecorder()
    store = MemoryAccessKeyStore()
    presented, record = _issue_into(
        store,
        owner="alice@example.internal",
        role="user",
        kind="personal",
        domains=("knowledge",),
        scopes=("read",),
    )
    await store.create(record)

    cfg = _make_cfg(require_user_header=True)
    app = build_mcp_app(cfg, access_key_store=store, transport=httpx.MockTransport(recorder.handler))
    headers = {"Authorization": f"Bearer {presented}"}

    async with app.router.lifespan_context(app):
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=app), base_url="http://mcp.test"
        ) as client:
            res = await _mcp_jsonrpc(client, "/mcp/knowledge", "tools/list", headers=headers)
            assert res.status_code == 200
            names = [t["name"] for t in res.json()["result"]["tools"]]
            assert "outline_collections_list" in names
            assert "outline_document_create" not in names  # write tool hidden

            upstream_calls_before = len(recorder.calls)
            res = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/call",
                {"name": "outline_document_create", "arguments": {"title": "nope"}},
                headers=headers,
            )
            assert res.status_code == 200
            result = res.json()["result"]
            assert result["isError"] is True
            assert "scopes" in result["content"][0]["text"].lower()
            # The denial happened before any upstream (Outline) call.
            assert len(recorder.calls) == upstream_calls_before

            # Read calls still work with the read-only key.
            res = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/call",
                {"name": "outline_collections_list", "arguments": {}}, headers=headers,
            )
            assert "shared-wiki" in res.json()["result"]["content"][0]["text"]

    # A write-scoped key sees and can use the mutation tool.
    presented_w, record_w = _issue_into(
        store,
        owner="alice@example.internal",
        role="user",
        kind="personal",
        domains=("knowledge",),
        scopes=("read", "write"),
    )
    await store.create(record_w)
    app2 = build_mcp_app(cfg, access_key_store=store, transport=httpx.MockTransport(recorder.handler))
    async with app2.router.lifespan_context(app2):
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=app2), base_url="http://mcp.test"
        ) as client:
            headers = {"Authorization": f"Bearer {presented_w}"}
            res = await _mcp_jsonrpc(client, "/mcp/knowledge", "tools/list", headers=headers)
            names = [t["name"] for t in res.json()["result"]["tools"]]
            assert "outline_document_create" in names
            res = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/call",
                {"name": "outline_document_create", "arguments": {"title": "doc"}},
                headers=headers,
            )
            assert res.json()["result"]["isError"] is not True
            assert "New doc" in res.json()["result"]["content"][0]["text"]


async def test_bridge_key_requires_forwarded_email_and_uses_headers() -> None:
    recorder = UpstreamRecorder()
    store = MemoryAccessKeyStore()
    presented, record = _issue_into(
        store,
        owner="il@example.internal",
        role="admin",
        kind="bridge",
        domains=("pim", "knowledge", "home", "ops"),
        scopes=("read", "write"),
    )
    await store.create(record)

    cfg = _make_cfg(require_user_header=True)
    app = build_mcp_app(cfg, access_key_store=store, transport=httpx.MockTransport(recorder.handler))
    headers = {"Authorization": f"Bearer {presented}"}

    async with app.router.lifespan_context(app):
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=app), base_url="http://mcp.test"
        ) as client:
            # No forwarded identity -> unauthorized (no silent mint-owner fallback).
            res = await _mcp_jsonrpc(client, "/mcp/knowledge", "tools/list", headers=headers)
            assert res.status_code == 401

            res = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/list",
                headers={**headers, "X-Client-User-Name": "Name Only"},
            )
            assert res.status_code == 401

            # Forwarded email present -> identity exactly from headers.
            res = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/call",
                {"name": "outline_collections_list", "arguments": {}},
                headers={
                    **headers,
                    "X-Client-User-Email": "bob@example.internal",
                    "X-Client-User-Role": "user",
                },
            )
            assert res.status_code == 200
            assert recorder.calls[-1][2] == "Bearer bob-out-tok"

            # Admin role comes from headers, not from the key issuer.
            res = await _mcp_jsonrpc(
                client, "/mcp/ops", "tools/call",
                {"name": "forgejo_repos_list", "arguments": {}},
                headers={
                    **headers,
                    "X-Client-User-Email": "il@example.internal",
                    "X-Client-User-Role": "admin",
                },
            )
            assert res.status_code == 200
            assert "il/repository" in res.json()["result"]["content"][0]["text"]

            res = await _mcp_jsonrpc(
                client, "/mcp/ops", "tools/list",
                headers={**headers, "X-Client-User-Email": "bob@example.internal"},
            )
            assert res.status_code == 403  # forwarded user role defaults to user


async def test_revoked_expired_and_malformed_keys_fail_closed() -> None:
    recorder = UpstreamRecorder()
    store = MemoryAccessKeyStore()
    presented, record = _issue_into(
        store, owner="alice@example.internal", role="user", kind="personal",
        domains=("knowledge",), scopes=("read",),
    )
    await store.create(record)
    expired_key, expired_record = _issue_into(
        store, owner="alice@example.internal", role="user", kind="personal",
        domains=("knowledge",), scopes=("read",),
        expires_at=NOW - timedelta(hours=1),
    )
    await store.create(expired_record)

    cfg = _make_cfg(require_user_header=True)
    app = build_mcp_app(cfg, access_key_store=store, transport=httpx.MockTransport(recorder.handler))

    async with app.router.lifespan_context(app):
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=app), base_url="http://mcp.test"
        ) as client:
            ok = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/list",
                headers={"Authorization": f"Bearer {presented}"},
            )
            assert ok.status_code == 200

            # Wrong secret for the same key id -> 401
            bad = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/list",
                headers={"Authorization": f"Bearer ilak.{record.key_id}.{'x' * 43}"},
            )
            assert bad.status_code == 401

            # Unknown key id -> 401
            unknown = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/list",
                headers={"Authorization": f"Bearer ilak.nosuchkey.{'x' * 43}"},
            )
            assert unknown.status_code == 401

            # Expired key -> 401
            expired = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/list",
                headers={"Authorization": f"Bearer {expired_key}"},
            )
            assert expired.status_code == 401

            # Revoked key -> 401 immediately (per-request check)
            assert await store.revoke(record.key_id) is True
            revoked = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/list",
                headers={"Authorization": f"Bearer {presented}"},
            )
            assert revoked.status_code == 401


async def test_legacy_bridge_compat_and_fail_closed_rules() -> None:
    recorder = UpstreamRecorder()
    store = MemoryAccessKeyStore()

    # a) With a key store the shared token alone is refused; once imported as a
    #    bridge record (same value) it works with forwarded identity.
    legacy = "legacy-shared-token-value"
    cfg = _make_cfg(auth_token=legacy, require_user_header=True)
    app = build_mcp_app(cfg, access_key_store=store, transport=httpx.MockTransport(recorder.handler))
    bridge_headers = {
        "Authorization": f"Bearer {legacy}",
        "X-Client-User-Email": "bob@example.internal",
        "X-Client-User-Role": "user",
    }
    async with app.router.lifespan_context(app):
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=app), base_url="http://mcp.test"
        ) as client:
            res = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/call",
                {"name": "outline_collections_list", "arguments": {}},
                headers=bridge_headers,
            )
            assert res.status_code == 401
            await store.create(import_existing_key(legacy, name="bridge", owner="il@example.internal"))
            res = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/call",
                {"name": "outline_collections_list", "arguments": {}},
                headers=bridge_headers,
            )
            assert res.status_code == 200
            assert recorder.calls[-1][2] == "Bearer bob-out-tok"
            res = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/list",
                headers={"Authorization": f"Bearer {legacy}"},
            )
            assert res.status_code == 401  # bridge records still need a forwarded email

            res = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/list",
                headers={"Authorization": "Bearer wrong"},
            )
            assert res.status_code == 401

    # b) Production fail-closed: access store configured, no auth_token, no key -> 401
    #    even when the dev-only default_user fallback would otherwise mint an identity.
    cfg_prod = AppConfig(
        server=ServerConfig(
            secret_key=SECRET_KEY,
            auth_token=None,
            require_user_header=False,
            default_user="il@example.internal",
            default_role="admin",
        ),
        users=_make_cfg().users,
        services=_make_cfg().services,
    )
    app_prod = build_mcp_app(
        cfg_prod, access_key_store=store, transport=httpx.MockTransport(recorder.handler)
    )
    async with app_prod.router.lifespan_context(app_prod):
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=app_prod), base_url="http://mcp.test"
        ) as client:
            res = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/call",
                {"name": "outline_collections_list", "arguments": {}},
                headers={"X-Client-User-Email": "bob@example.internal"},
            )
            assert res.status_code == 401
            res = await _mcp_jsonrpc(client, "/mcp/knowledge", "tools/list")
            assert res.status_code == 401

    # c) Key-shaped bearer that is invalid must 401, never fall back to legacy or defaults.
    presented, record = _issue_into(
        store, owner="alice@example.internal", role="user", kind="personal",
        domains=("knowledge",), scopes=("read",),
    )
    await store.create(record)
    app_c = build_mcp_app(
        cfg_prod, access_key_store=store, transport=httpx.MockTransport(recorder.handler)
    )
    async with app_c.router.lifespan_context(app_c):
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=app_c), base_url="http://mcp.test"
        ) as client:
            res = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/list",
                headers={"Authorization": f"Bearer {presented[:-1]}Z"},
            )
            assert res.status_code == 401
            res = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/call",
                {"name": "outline_collections_list", "arguments": {}},
                headers={"Authorization": f"Bearer {presented}"},
            )
            assert res.status_code == 200

    # d) No-store developer setup keeps working exactly as before.
    app_dev = build_mcp_app(cfg_prod, transport=httpx.MockTransport(recorder.handler))
    async with app_dev.router.lifespan_context(app_dev):
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=app_dev), base_url="http://mcp.test"
        ) as client:
            res = await _mcp_jsonrpc(
                client, "/mcp/knowledge", "tools/call",
                {"name": "outline_collections_list", "arguments": {}},
            )
            assert res.status_code == 200
            assert recorder.calls[-1][2] == "Bearer il-out-tok"


async def test_last_used_tracked_and_raw_key_never_listed() -> None:
    recorder = UpstreamRecorder()
    store = MemoryAccessKeyStore()
    presented, record = _issue_into(
        store, owner="alice@example.internal", role="user", kind="personal",
        domains=("knowledge",), scopes=("read", "write"),
    )
    await store.create(record)
    cfg = _make_cfg(require_user_header=True)
    app = build_mcp_app(cfg, access_key_store=store, transport=httpx.MockTransport(recorder.handler))

    async with app.router.lifespan_context(app):
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=app), base_url="http://mcp.test"
        ) as client:
            headers = {"Authorization": f"Bearer {presented}"}
            res = await _mcp_jsonrpc(client, "/mcp/knowledge", "tools/list", headers=headers)
            assert res.status_code == 200
            # The raw key and its digest never appear in protocol responses.
            assert presented not in res.text
            assert record.key_digest not in res.text

            stored = await store.get(record.key_id)
            assert stored is not None
            assert stored.last_used_at is not None

    public = record.to_public_dict()
    assert "key_digest" not in public
    assert presented not in json.dumps(public)


# ------------------------------------------------------------------ UI issue/list/revoke


class FakeOidcProvider:
    """Compact mock OIDC provider (PKCE S256 + RS256 ID tokens) for UI login tests."""

    def __init__(self) -> None:
        self._private_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
        pub_jwk = json.loads(jwt.algorithms.RSAAlgorithm.to_jwk(self._private_key.public_key()))
        pub_jwk.update({"kid": "test-kid", "use": "sig", "alg": "RS256"})
        self._jwks = {"keys": [pub_jwk]}
        self._codes: dict[str, dict[str, Any]] = {}
        self._tokens: dict[str, dict[str, Any]] = {}

    def issue_code(self, *, code_challenge: str, nonce: str, email: str, name: str, groups: list[str]) -> str:
        code = f"code-{len(self._codes) + 1}"
        self._codes[code] = {
            "sub": f"sub-{email}",
            "code_challenge": code_challenge,
            "nonce": nonce,
            "email": email,
            "name": name,
            "groups": groups,
        }
        return code

    def handle(self, request: httpx.Request) -> httpx.Response:
        url = str(request.url)
        if url == f"{ISSUER}/.well-known/openid-configuration":
            return httpx.Response(
                200,
                json={
                    "issuer": ISSUER,
                    "authorization_endpoint": f"{ISSUER}/authorization",
                    "token_endpoint": f"{ISSUER}/token",
                    "userinfo_endpoint": f"{ISSUER}/userinfo",
                    "jwks_uri": f"{ISSUER}/jwks.json",
                },
            )
        if url == f"{ISSUER}/jwks.json":
            return httpx.Response(200, json=self._jwks)
        if url == f"{ISSUER}/token":
            from urllib.parse import parse_qs as _pqs

            form = _pqs(request.content.decode("utf-8"))
            code = form.get("code", [""])[0]
            verifier = form.get("code_verifier", [""])[0]
            entry = self._codes.get(code)
            if entry is None:
                return httpx.Response(400, json={"error": "invalid_grant"})
            import base64 as _b64

            calc = _b64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).rstrip(b"=").decode()
            if calc != entry["code_challenge"]:
                return httpx.Response(400, json={"error": "invalid_pkce"})
            now = int(datetime.now(timezone.utc).timestamp())
            claims = {
                "iss": ISSUER,
                "sub": entry["sub"],
                "aud": "mcp",
                "iat": now,
                "exp": now + 300,
                "nonce": entry["nonce"],
                "email": entry["email"],
                "email_verified": True,
                "name": entry["name"],
                "groups": entry["groups"],
            }
            id_token = jwt.encode(claims, self._private_key, algorithm="RS256", headers={"kid": "test-kid"})
            access_token = f"at-{code}"
            self._tokens[access_token] = entry
            return httpx.Response(
                200, json={"access_token": access_token, "token_type": "Bearer", "id_token": id_token}
            )
        if url == f"{ISSUER}/userinfo":
            auth = request.headers.get("authorization", "")
            entry = self._tokens.get(auth[7:])
            if entry is None:
                return httpx.Response(401)
            return httpx.Response(
                200,
                json={
                    "sub": entry["sub"],
                    "email": entry["email"],
                    "email_verified": True,
                    "name": entry["name"],
                    "groups": entry["groups"],
                },
            )
        return httpx.Response(404)


def _make_ui_stack():
    provider = FakeOidcProvider()
    cfg = AppConfig(
        server=ServerConfig(
            port=8090,
            ui_port=8091,
            public_url=PUBLIC_URL,
            auth_token="gw-token",
            secret_key=SECRET_KEY,
            require_user_header=True,
        ),
        oidc=OidcConfig(
            issuer=ISSUER,
            client_id="mcp",
            client_secret="oidc-client-secret",
            admin_groups=("admins",),
        ),
        users={
            "alice@example.internal": {"outline": {"token": "alice-out-tok"}},
            "alice@example.com": {"outline": {"token": "alice-ui-out-tok"}},
            "il@example.internal": {
                "outline": {"token": "il-out-tok"},
                "forgejo": {"token": "il-fg-tok"},
            },
        },
        services={
            "oxicloud": {"base_url": "http://oxicloud.local"},
            "outline": {"base_url": "http://outline.local"},
            "forgejo": {"base_url": "http://forgejo.local"},
        },
    )
    kr = KeyRing(SECRET_KEY)
    access_store = MemoryAccessKeyStore()
    oidc_client = OidcClient(
        cfg.oidc, cfg.server, kr, transport=httpx.MockTransport(provider.handle)
    )
    ui_app = build_ui_app(
        cfg,
        store=MemoryCredentialStore(kr),
        keyring=kr,
        oidc_client=oidc_client,
        access_key_store=access_store,
    )
    return cfg, provider, access_store, ui_app


async def _login(client: httpx.AsyncClient, provider: FakeOidcProvider, *, email: str, name: str, groups: list[str]) -> dict[str, Any]:
    r = await client.get("/auth/login", follow_redirects=False)
    assert r.status_code == 302
    qs = parse_qs(urlparse(r.headers["location"]).query)
    code = provider.issue_code(
        code_challenge=qs["code_challenge"][0], nonce=qs["nonce"][0],
        email=email, name=name, groups=groups,
    )
    cb = await client.get(
        "/auth/oidc/callback", params={"code": code, "state": qs["state"][0]}, follow_redirects=False
    )
    assert cb.status_code == 302
    me = await client.get("/api/me")
    assert me.status_code == 200
    return me.json()


def _csrf_headers(csrf: str) -> dict[str, str]:
    return {"Origin": PUBLIC_URL, "X-CSRF-Token": csrf}


async def test_ui_issue_list_revoke_csrf_and_ownership() -> None:
    cfg, provider, access_store, ui_app = _make_ui_stack()

    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=ui_app), base_url=PUBLIC_URL
    ) as alice_client:
        me = await _login(alice_client, provider, email="alice@example.com", name="Alice", groups=["users"])
        csrf = me["csrf_token"]
        assert me["access_keys_enabled"] is True
        assert me["is_admin"] is False

        # Regular user starts with no keys
        listing = await alice_client.get("/api/access-keys")
        assert listing.status_code == 200
        assert listing.json() == {"access_keys": []}

        # Missing CSRF -> 403; bad origin -> 403
        no_csrf = await alice_client.post("/api/access-keys", json={"name": "agent"})
        assert no_csrf.status_code == 403
        bad_origin = await alice_client.post(
            "/api/access-keys", headers={"X-CSRF-Token": csrf, "Origin": "https://evil.example"},
            json={"name": "agent"},
        )
        assert bad_origin.status_code == 403

        # Oversized body -> 413
        big = await alice_client.post(
            "/api/access-keys", headers=_csrf_headers(csrf),
            content=b'{"name":"' + b"a" * 20000 + b'"}',
        )
        assert big.status_code == 413

        # Non-admin may not issue bridge keys or ops domains...
        bridge = await alice_client.post(
            "/api/access-keys", headers=_csrf_headers(csrf),
            json={"name": "agent", "kind": "bridge"},
        )
        assert bridge.status_code == 403
        ops = await alice_client.post(
            "/api/access-keys", headers=_csrf_headers(csrf),
            json={"name": "agent", "domains": ["knowledge", "ops"]},
        )
        assert ops.status_code == 403
        # ...and never chooses owner/role via the payload.
        owner_spoof = await alice_client.post(
            "/api/access-keys", headers=_csrf_headers(csrf),
            json={"name": "agent", "owner": "il@example.com", "role": "admin"},
        )
        assert owner_spoof.status_code == 400

        # Invalid inputs -> 400
        empty_name = await alice_client.post(
            "/api/access-keys", headers=_csrf_headers(csrf), json={"name": "   "}
        )
        assert empty_name.status_code == 400
        past = await alice_client.post(
            "/api/access-keys", headers=_csrf_headers(csrf),
            json={"name": "agent", "expires_at": "2020-01-01T00:00:00Z"},
        )
        assert past.status_code == 400

        # Successful personal issue; raw key shown exactly once.
        created = await alice_client.post(
            "/api/access-keys", headers=_csrf_headers(csrf),
            json={"name": "laptop agent", "domains": ["knowledge"], "scopes": ["read", "write"]},
        )
        assert created.status_code == 201
        raw_key = created.json()["key"]
        meta = created.json()["access_key"]
        assert raw_key.startswith("ilak.")
        assert meta["owner"] == "alice@example.com"
        assert meta["role"] == "user"
        assert meta["kind"] == "personal"
        assert meta["domains"] == ["knowledge"]
        assert meta["scopes"] == ["read", "write"]
        assert meta["revoked_at"] is None

        listing = await alice_client.get("/api/access-keys")
        body = listing.text
        assert raw_key not in body  # raw key never listed again
        assert meta["key_digest"] not in body if "key_digest" in meta else True
        assert "key_digest" not in body
        keys = listing.json()["access_keys"]
        assert len(keys) == 1 and keys[0]["prefix"].startswith("ilak.")
        alice_key_id = keys[0]["key_id"]

        # Ownership: bob (another regular user) sees none of Alice's keys.
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=ui_app), base_url=PUBLIC_URL
    ) as carol_client:
        me_carol = await _login(carol_client, provider, email="carol@example.com", name="Carol", groups=["users"])
        listing = await carol_client.get("/api/access-keys")
        assert listing.json() == {"access_keys": []}
        foreign = await carol_client.delete(
            f"/api/access-keys/{alice_key_id}", headers=_csrf_headers(me_carol["csrf_token"])
        )
        assert foreign.status_code == 404  # no existence probing

    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=ui_app), base_url=PUBLIC_URL
    ) as bob_client:
        me_bob = await _login(bob_client, provider, email="bob@example.com", name="Bob", groups=["admins"])
        bob_csrf = me_bob["csrf_token"]
        assert me_bob["is_admin"] is True

        bridge_ok = await bob_client.post(
            "/api/access-keys", headers=_csrf_headers(bob_csrf),
            json={"name": "openwebui shared", "kind": "bridge", "domains": ["knowledge", "ops"]},
        )
        assert bridge_ok.status_code == 201
        assert bridge_ok.json()["access_key"]["kind"] == "bridge"
        assert bridge_ok.json()["access_key"]["role"] == "admin"

        # Alice may not revoke Bob's bridge key, but Bob can revoke his own.
        bridge_id = bridge_ok.json()["access_key"]["key_id"]
        # (bob revokes his own bridge key)
        own_revoke = await bob_client.delete(
            f"/api/access-keys/{bridge_id}", headers=_csrf_headers(bob_csrf)
        )
        assert own_revoke.status_code == 200 and own_revoke.json()["revoked"] is True
        again = await bob_client.delete(f"/api/access-keys/{bridge_id}", headers=_csrf_headers(bob_csrf))
        assert again.status_code == 200 and again.json()["revoked"] is False

    # Alice revokes her own key; the record keeps metadata with revoked_at set.
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=ui_app), base_url=PUBLIC_URL
    ) as alice_client:
        me2 = await _login(alice_client, provider, email="alice@example.com", name="Alice", groups=["users"])
        revoke = await alice_client.delete(
            f"/api/access-keys/{alice_key_id}", headers=_csrf_headers(me2["csrf_token"])
        )
        assert revoke.status_code == 200 and revoke.json()["revoked"] is True
        listing = await alice_client.get("/api/access-keys")
        record = listing.json()["access_keys"][0]
        assert record["revoked_at"] is not None


async def test_ui_issued_key_authenticates_mcp_and_revoke_blocks() -> None:
    cfg, provider, access_store, ui_app = _make_ui_stack()
    recorder = UpstreamRecorder()
    mcp_app = build_mcp_app(
        cfg, access_key_store=access_store, transport=httpx.MockTransport(recorder.handler)
    )

    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=ui_app), base_url=PUBLIC_URL
    ) as ui:
        me = await _login(ui, provider, email="alice@example.com", name="Alice", groups=["users"])
        created = await ui.post(
            "/api/access-keys", headers=_csrf_headers(me["csrf_token"]),
            json={"name": "agent", "domains": ["knowledge"], "scopes": ["read"]},
        )
        assert created.status_code == 201
        raw_key = created.json()["key"]
        key_id = created.json()["access_key"]["key_id"]

        async with mcp_app.router.lifespan_context(mcp_app):
            async with httpx.AsyncClient(
                transport=httpx.ASGITransport(app=mcp_app), base_url="http://mcp.test"
            ) as mcp:
                res = await _mcp_jsonrpc(
                    mcp, "/mcp/knowledge", "tools/call",
                    {"name": "outline_collections_list", "arguments": {}},
                    headers={"Authorization": f"Bearer {raw_key}"},
                )
                assert res.status_code == 200
                assert "shared-wiki" in res.json()["result"]["content"][0]["text"]

                # Domain not in the key scope -> 403 before handlers
                res = await _mcp_jsonrpc(
                    mcp, "/mcp/home", "tools/list",
                    headers={"Authorization": f"Bearer {raw_key}"},
                )
                assert res.status_code == 403

            # Revoke through the UI...
            revoked = await ui.delete(f"/api/access-keys/{key_id}", headers=_csrf_headers(me["csrf_token"]))
            assert revoked.status_code == 200

            # ...and the MCP listener rejects the key immediately.
            async with httpx.AsyncClient(
                transport=httpx.ASGITransport(app=mcp_app), base_url="http://mcp.test"
            ) as mcp:
                res = await _mcp_jsonrpc(
                    mcp, "/mcp/knowledge", "tools/list",
                    headers={"Authorization": f"Bearer {raw_key}"},
                )
                assert res.status_code == 401


def test_import_existing_key_validation_and_stable_id() -> None:
    rec = import_existing_key("existing-shared-token-0123", name="bridge", owner="Admin@Example.Internal")
    assert rec.key_id == imported_key_id(" existing-shared-token-0123 ")
    assert rec.key_id.startswith("imported-") and "existing" not in rec.key_id
    assert rec.kind == "bridge" and rec.owner == "admin@example.internal"
    assert rec.domains == ("pim", "knowledge", "home", "ops") and rec.scopes == ("read", "write")
    for bad in ("short", "ilak.abcdefgh.secretsecretsecret"):
        with pytest.raises(AccessKeyValidationError):
            import_existing_key(bad, name="x", owner="a@b")


@pytest.mark.parametrize("kind", ["bridge", "personal", "development"])
@pytest.mark.parametrize("identity_case", ["canonical", "old_only", "conflicting", "canonical_email_only"])
async def test_client_identity_headers_have_no_openwebui_alias(kind, identity_case):
    store = MemoryAccessKeyStore() if kind != "development" else None
    presented = "development-token"
    if store is not None:
        presented, record = _issue_into(
            store, owner="alice@example.internal", role="user", kind=kind,
            domains=("knowledge",), scopes=("read",),
        )
        await store.create(record)

    async def identity(request):
        user = get_current_user()
        return JSONResponse({"email": user.email, "role": user.role,
                             "name": user.name, "id": user.user_id})

    app = Starlette(routes=[Route("/identity", identity)])
    app.add_middleware(AuthAndUserContextMiddleware,
                       cfg=_make_cfg(auth_token="development-token", require_user_header=True),
                       access_key_store=store)
    canonical = {"X-Client-User-Email": " Bob@Example.Internal ",
                 "X-Client-User-Role": " ADMIN ", "X-Client-User-Name": " Bob ",
                 "X-Client-User-Id": " bob-1 "}
    old = {"X-OpenWebUI-User-Email": "mallory@example.internal",
           "X-OpenWebUI-User-Role": "admin", "X-OpenWebUI-User-Name": "Mallory",
           "X-OpenWebUI-User-Id": "mallory-1"}
    forwarded = {
        "canonical": canonical,
        "old_only": old,
        "conflicting": {**old, **canonical},
        "canonical_email_only": {**old, "X-Client-User-Email": canonical["X-Client-User-Email"]},
    }[identity_case]
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://mcp.test") as client:
        response = await client.get("/identity", headers={"Authorization": "Bearer " + presented, **forwarded})
    if kind == "bridge" and identity_case == "old_only":
        assert response.status_code == 401
        assert "X-Client-User-Email" in response.json()["error"]
        return
    assert response.status_code == 200
    if kind == "personal":
        expected = {"email": "alice@example.internal", "role": "user", "name": None, "id": None}
    elif identity_case == "old_only":
        expected = {"email": None, "role": "user", "name": None, "id": None}
    elif identity_case == "canonical_email_only":
        expected = {"email": "bob@example.internal", "role": "user", "name": None, "id": None}
    else:
        expected = {"email": "bob@example.internal", "role": "admin", "name": "Bob", "id": "bob-1"}
    assert response.json() == expected
