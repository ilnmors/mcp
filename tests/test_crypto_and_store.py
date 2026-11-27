"""Unit tests for HKDF key derivation, AES-256-GCM AAD binding, validation, and dynamic store."""

from __future__ import annotations

import json
import time

import httpx
import pytest

from ilnmors_mcp.catalog import validate_credential_payload
from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.crypto import CryptoError, KeyRing, TokenError
from ilnmors_mcp.server import build_mcp_app, summarize_config
from ilnmors_mcp.store import MemoryCredentialStore

SECRET_A = "A" * 40
SECRET_B = "B" * 40


def test_keyring_rejects_short_secret() -> None:
    with pytest.raises(CryptoError):
        KeyRing("too-short")
    with pytest.raises(CryptoError):
        KeyRing("x" * 31)
    kr = KeyRing("x" * 32)
    assert kr is not None


def test_keyring_hkdf_domain_separation_and_aesgcm_aad() -> None:
    kr = KeyRing(SECRET_A)
    kr_other = KeyRing(SECRET_B)

    payload = {"token": "ol_api_super_secret"}
    blob1 = kr.encrypt_credentials("alice@example.com", "outline", payload)
    blob2 = kr.encrypt_credentials("alice@example.com", "outline", payload)

    # Fresh 96-bit random nonce on every write
    assert blob1 != blob2
    assert b"ol_api_super_secret" not in blob1

    # Matching user + service decrypts cleanly (case-insensitive email/service)
    assert kr.decrypt_credentials("ALICE@example.com", "Outline", blob1) == payload

    # Cross-user transplant MUST fail AAD authentication
    with pytest.raises(CryptoError):
        kr.decrypt_credentials("bob@example.com", "outline", blob1)

    # Cross-service transplant MUST fail AAD authentication
    with pytest.raises(CryptoError):
        kr.decrypt_credentials("alice@example.com", "linkding", blob1)

    # Wrong master key MUST fail
    with pytest.raises(CryptoError):
        kr_other.decrypt_credentials("alice@example.com", "outline", blob1)

    # Bit-flip tampering MUST fail
    tampered = bytearray(blob1)
    tampered[-1] ^= 0xFF
    with pytest.raises(CryptoError):
        kr.decrypt_credentials("alice@example.com", "outline", bytes(tampered))


def test_keyring_signed_tokens_purpose_isolation_and_csrf() -> None:
    kr = KeyRing(SECRET_A)
    state_tok = kr.sign_token("oidc_state", {"state": "abc"}, ttl_seconds=60)
    sess_tok = kr.sign_token("session", {"email": "alice@example.com"}, ttl_seconds=60)

    # Cross-purpose token substitution MUST fail (different HKDF subkeys)
    with pytest.raises(TokenError):
        kr.verify_token("session", state_tok)
    with pytest.raises(TokenError):
        kr.verify_token("oidc_state", sess_tok)

    # Valid verification succeeds
    sess = kr.verify_token("session", sess_tok)
    assert sess["email"] == "alice@example.com"
    assert isinstance(sess["jti"], str) and len(sess["jti"]) >= 16

    # Expiry check
    with pytest.raises(TokenError):
        kr.verify_token("session", sess_tok, now=int(time.time()) + 120)

    # Per-session CSRF token bound to jti
    csrf = kr.csrf_token_for(sess["jti"])
    assert kr.verify_csrf_token(sess["jti"], csrf) is True
    assert kr.verify_csrf_token("different-jti", csrf) is False
    assert kr.verify_csrf_token(sess["jti"], "forged") is False


def test_validate_credential_payload_blocks_header_injection_and_unknown_fields() -> None:
    # Valid
    assert validate_credential_payload("outline", {"token": " ol_valid_123 "}) == {
        "token": "ol_valid_123"
    }
    assert validate_credential_payload(
        "oxicloud", {"username": "alice", "app_password": "secret-pass"}
    ) == {"username": "alice", "app_password": "secret-pass"}
    assert validate_credential_payload("kaneo", {"api_key": "k_123", "workspace_id": ""}) == {
        "api_key": "k_123"
    }

    # Unknown service or unknown field
    with pytest.raises(ValueError, match="Unknown service"):
        validate_credential_payload("unknown_svc", {"token": "abc"})
    with pytest.raises(ValueError, match="Unsupported field"):
        validate_credential_payload("outline", {"token": "abc", "base_url": "http://127.0.0.1"})

    # Missing required field
    with pytest.raises(ValueError, match="required"):
        validate_credential_payload("bookstack", {"token_id": "only-id"})

    # CRLF / control char injection blocked
    with pytest.raises(ValueError, match="control characters"):
        validate_credential_payload("outline", {"token": "abc\r\nX-Injected: evil"})
    with pytest.raises(ValueError, match="control characters"):
        validate_credential_payload("outline", {"token": "abc\x00def"})

    # Over-length blocked
    with pytest.raises(ValueError, match="maximum length"):
        validate_credential_payload("outline", {"token": "a" * 5000})


async def _mcp_call(
    client: httpx.AsyncClient,
    endpoint: str,
    tool_name: str,
    arguments: dict,
    *,
    headers: dict[str, str],
) -> tuple[int, dict]:
    resp = await client.post(
        endpoint,
        headers={
            "Accept": "application/json, text/event-stream",
            "Content-Type": "application/json",
            **headers,
        },
        json={
            "jsonrpc": "2.0",
            "id": 1,
            "method": "tools/call",
            "params": {"name": tool_name, "arguments": arguments},
        },
    )
    return resp.status_code, resp.json()


@pytest.mark.asyncio
async def test_dynamic_store_runtime_add_rotate_delete_without_restart() -> None:
    kr = KeyRing(SECRET_A)
    store = MemoryCredentialStore(kr)
    seen_tokens: list[str] = []

    def backend(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/api/collections.list":
            auth = request.headers.get("authorization", "")
            seen_tokens.append(auth)
            return httpx.Response(200, json={"data": [{"id": "c1", "name": f"col-for-{auth}"}]})
        return httpx.Response(404)

    cfg = AppConfig(
        server=ServerConfig(auth_token="gw-tok", secret_key=SECRET_A, require_user_header=True),
        users={},
        services={"outline": {"base_url": "https://outline.test"}},
    )
    app = build_mcp_app(cfg, store=store, transport=httpx.MockTransport(backend))

    alice_hdr = {"Authorization": "Bearer gw-tok", "X-OpenWebUI-User-Email": "alice@test"}
    bob_hdr = {"Authorization": "Bearer gw-tok", "X-OpenWebUI-User-Email": "bob@test"}

    async with app.router.lifespan_context(app):
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=app), base_url="http://mcp.test"
        ) as client:
            # 1. Healthz reports postgresql/dynamic storage and outline registered even before any key exists
            hz = await client.get("/healthz")
            assert hz.status_code == 200
            assert "outline" in hz.json()["endpoints"]["/mcp/knowledge"]

            # 2. Before Alice adds a key, call is rejected
            st, body = await _mcp_call(
                client, "/mcp/knowledge", "outline_collections_list", {}, headers=alice_hdr
            )
            assert st == 200
            assert body["result"]["isError"] is True

            # 3. Alice adds her key dynamically at runtime -> works immediately without restart
            await store.upsert("alice@test", "outline", {"token": "alice-v1"})
            assert b"alice-v1" not in (store.raw_blob("alice@test", "outline") or b"")

            st, body = await _mcp_call(
                client, "/mcp/knowledge", "outline_collections_list", {}, headers=alice_hdr
            )
            assert st == 200
            assert body["result"].get("isError") is not True
            assert "Bearer alice-v1" in body["result"]["content"][0]["text"]

            # 4. Bob still cannot access Alice's key
            st, body = await _mcp_call(
                client, "/mcp/knowledge", "outline_collections_list", {}, headers=bob_hdr
            )
            assert st == 200
            assert body["result"]["isError"] is True

            # 5. Alice rotates her key -> immediately uses v2
            await store.upsert("alice@test", "outline", {"token": "alice-v2"})
            st, body = await _mcp_call(
                client, "/mcp/knowledge", "outline_collections_list", {}, headers=alice_hdr
            )
            assert "Bearer alice-v2" in body["result"]["content"][0]["text"]

            # 6. Alice deletes her key -> immediately blocked again
            assert await store.delete("alice@test", "outline") is True
            st, body = await _mcp_call(
                client, "/mcp/knowledge", "outline_collections_list", {}, headers=alice_hdr
            )
            assert body["result"]["isError"] is True

    assert seen_tokens == ["Bearer alice-v1", "Bearer alice-v2"]


def test_summarize_config_never_leaks_secret_key_and_warns_on_misconfig() -> None:
    cfg = AppConfig(
        server=ServerConfig(
            port=8090,
            ui_port=8091,
            public_url="http://insecure.local",
            auth_token="super-auth-tok",
            secret_key=SECRET_A,
        ),
        services={"outline": {"base_url": "http://outline:3004"}},
    )
    summary = summarize_config(cfg)
    dumped = json.dumps(summary)
    assert SECRET_A not in dumped
    assert "super-auth-tok" not in dumped
    assert summary["secret_key_valid"] is True
    assert summary["ui_bind"] == "127.0.0.1:8091"
    assert any("https://" in w for w in summary["warnings"])
