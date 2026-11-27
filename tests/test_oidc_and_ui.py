"""Security and functional tests for hardened OIDC (PKCE + JWKS) and public Web UI (:8091)."""

from __future__ import annotations

import base64
import hashlib
import json
import time
from urllib.parse import parse_qs, urlparse

import httpx
import jwt
import pytest
from cryptography.hazmat.primitives.asymmetric import rsa

from ilnmors_mcp.config import AppConfig, OidcConfig, ServerConfig
from ilnmors_mcp.crypto import KeyRing
from ilnmors_mcp.oidc import OidcClient
from ilnmors_mcp.store import MemoryCredentialStore
from ilnmors_mcp.ui import build_ui_app

SECRET_KEY = "S" * 48
ISSUER = "https://auth.example.com"
PUBLIC_URL = "https://mcp.example.com"


class FakeAutheliaProvider:
    """In-memory mock OIDC provider with real RSA-2048 JWKS signing and PKCE S256 verification."""

    def __init__(self) -> None:
        self.private_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
        pub_jwk = json.loads(jwt.algorithms.RSAAlgorithm.to_jwk(self.private_key.public_key()))
        pub_jwk["kid"] = "test-kid-1"
        pub_jwk["use"] = "sig"
        pub_jwk["alg"] = "RS256"
        self.jwks = {"keys": [pub_jwk]}

        self.codes: dict[str, dict] = {}
        self.access_tokens: dict[str, dict] = {}
        self.tamper_alg: str | None = None
        self.tamper_nonce: str | None = None
        self.tamper_userinfo_sub: str | None = None

    def issue_code(
        self,
        *,
        code_challenge: str,
        nonce: str,
        email: str,
        name: str,
        groups: list[str],
        email_verified: bool = True,
    ) -> str:
        code = f"code-{len(self.codes) + 1}"
        self.codes[code] = {
            "sub": f"sub-{email}",
            "code_challenge": code_challenge,
            "nonce": nonce,
            "email": email,
            "name": name,
            "groups": groups,
            "email_verified": email_verified,
        }
        return code

    def handle(self, request: httpx.Request) -> httpx.Response:
        url = str(request.url)
        if url == f"{ISSUER}/.well-known/openid-configuration":
            return httpx.Response(
                200,
                json={
                    "issuer": ISSUER,
                    "authorization_endpoint": f"{ISSUER}/api/oidc/authorization",
                    "token_endpoint": f"{ISSUER}/api/oidc/token",
                    "userinfo_endpoint": f"{ISSUER}/api/oidc/userinfo",
                    "jwks_uri": f"{ISSUER}/jwks.json",
                },
            )
        if url == f"{ISSUER}/jwks.json":
            return httpx.Response(200, json=self.jwks)
        if url == f"{ISSUER}/api/oidc/token":
            form = parse_qs(request.content.decode("utf-8"))
            code = form.get("code", [""])[0]
            verifier = form.get("code_verifier", [""])[0]
            entry = self.codes.get(code)
            if not entry:
                return httpx.Response(400, json={"error": "invalid_grant"})
            # Verify PKCE S256
            calc = (
                base64.urlsafe_b64encode(hashlib.sha256(verifier.encode("ascii")).digest())
                .rstrip(b"=")
                .decode("ascii")
            )
            if calc != entry["code_challenge"]:
                return httpx.Response(400, json={"error": "invalid_pkce"})

            now = int(time.time())
            claims = {
                "iss": ISSUER,
                "sub": entry["sub"],
                "aud": "mcp",
                "iat": now,
                "exp": now + 300,
                "nonce": self.tamper_nonce if self.tamper_nonce is not None else entry["nonce"],
                "email": entry["email"],
                "email_verified": entry["email_verified"],
                "name": entry["name"],
                "groups": entry["groups"],
            }
            if self.tamper_alg == "none":
                header_b64 = base64.urlsafe_b64encode(b'{"alg":"none","typ":"JWT"}').rstrip(b"=").decode()
                body_b64 = base64.urlsafe_b64encode(json.dumps(claims).encode()).rstrip(b"=").decode()
                id_token = f"{header_b64}.{body_b64}."
            elif self.tamper_alg == "HS256":
                id_token = jwt.encode(claims, "symmetric-attack-key-32-bytes-00", algorithm="HS256")
            else:
                id_token = jwt.encode(
                    claims,
                    self.private_key,
                    algorithm="RS256",
                    headers={"kid": "test-kid-1"},
                )
            at = f"at-{code}"
            self.access_tokens[at] = entry
            return httpx.Response(
                200,
                json={
                    "access_token": at,
                    "token_type": "Bearer",
                    "id_token": id_token,
                },
            )
        if url == f"{ISSUER}/api/oidc/userinfo":
            auth = request.headers.get("authorization", "")
            at = auth[7:] if auth.startswith("Bearer ") else ""
            entry = self.access_tokens.get(at)
            if not entry:
                return httpx.Response(401)
            return httpx.Response(
                200,
                json={
                    "sub": self.tamper_userinfo_sub or entry["sub"],
                    "email": entry["email"],
                    "email_verified": entry["email_verified"],
                    "name": entry["name"],
                    "groups": entry["groups"],
                },
            )
        return httpx.Response(404)


def _make_ui_stack(
    provider: FakeAutheliaProvider,
    backend_handler=None,
) -> tuple[AppConfig, KeyRing, MemoryCredentialStore, object]:
    cfg = AppConfig(
        server=ServerConfig(
            port=8090,
            ui_port=8091,
            public_url=PUBLIC_URL,
            auth_token="gw-token",
            secret_key=SECRET_KEY,
        ),
        oidc=OidcConfig(
            issuer=ISSUER,
            client_id="mcp",
            client_secret="oidc-client-secret",
            admin_groups=("admins",),
        ),
        services={
            "outline": {"base_url": "http://outline.internal:3004"},
            "linkding": {"base_url": "http://linkding.internal:9090"},
            "forgejo": {"base_url": "http://forgejo.internal:3001"},
        },
    )
    kr = KeyRing(SECRET_KEY)
    store = MemoryCredentialStore(kr)
    oidc_client = OidcClient(
        cfg.oidc, cfg.server, kr, transport=httpx.MockTransport(provider.handle)
    )

    def default_backend(req: httpx.Request) -> httpx.Response:
        if backend_handler is not None:
            return backend_handler(req)
        if req.url.host == "outline.internal" and req.url.path == "/api/auth.info":
            if req.headers.get("authorization") == "Bearer valid-outline-tok":
                return httpx.Response(200, json={"data": {"user": "alice"}})
            return httpx.Response(401, text="SECRET_UPSTREAM_BODY_DO_NOT_LEAK")
        return httpx.Response(404)

    ui_app = build_ui_app(
        cfg,
        store=store,
        keyring=kr,
        oidc_client=oidc_client,
        transport=httpx.MockTransport(default_backend),
    )
    return cfg, kr, store, ui_app


async def _login_via_oidc(
    client: httpx.AsyncClient,
    provider: FakeAutheliaProvider,
    *,
    email: str,
    name: str,
    groups: list[str],
    email_verified: bool = True,
) -> tuple[httpx.Response, str]:
    login_resp = await client.get("/auth/login", follow_redirects=False)
    assert login_resp.status_code == 302
    set_cookie = login_resp.headers.get("set-cookie", "")
    assert "__Host-mcp_oidc=" in set_cookie
    assert "HttpOnly" in set_cookie
    assert "Secure" in set_cookie
    assert "samesite=lax" in set_cookie.lower()

    parsed = urlparse(login_resp.headers["location"])
    qs = parse_qs(parsed.query)
    assert qs["code_challenge_method"] == ["S256"]
    assert qs["redirect_uri"] == [f"{PUBLIC_URL}/auth/oidc/callback"]

    code = provider.issue_code(
        code_challenge=qs["code_challenge"][0],
        nonce=qs["nonce"][0],
        email=email,
        name=name,
        groups=groups,
        email_verified=email_verified,
    )
    cb_resp = await client.get(
        "/auth/oidc/callback",
        params={"code": code, "state": qs["state"][0]},
        follow_redirects=False,
    )
    if cb_resp.status_code != 302:
        return cb_resp, ""

    me = await client.get("/api/me")
    assert me.status_code == 200
    return cb_resp, me.json()["csrf_token"]


@pytest.mark.asyncio
async def test_ui_physical_isolation_headers_static_and_minimal_healthz() -> None:
    provider = FakeAutheliaProvider()
    _, _, _, ui_app = _make_ui_stack(provider)

    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=ui_app), base_url=PUBLIC_URL
    ) as client:
        # 1. /mcp/* routes MUST NOT exist on the public UI listener (physical port split)
        for path in ("/mcp/pim", "/mcp/knowledge", "/mcp/home", "/mcp/ops"):
            r_get = await client.get(path)
            r_post = await client.post(path, json={"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
            assert r_get.status_code == 404
            assert r_post.status_code == 404

        # 2. Public /healthz is minimal and leaks zero internal metadata
        hz = await client.get("/healthz")
        assert hz.status_code == 200
        assert hz.json() == {"status": "ok"}

        # 3. Strict security headers (zero unsafe-inline CSP)
        idx = await client.get("/")
        assert idx.status_code == 200
        csp = idx.headers["content-security-policy"]
        assert "unsafe-inline" not in csp
        assert "script-src 'self'" in csp
        assert "frame-ancestors 'none'" in csp
        assert idx.headers["x-frame-options"] == "DENY"
        assert idx.headers["x-content-type-options"] == "nosniff"
        assert idx.headers["referrer-policy"] == "no-referrer"
        assert idx.headers["cache-control"] == "no-store"

        # 4. Static assets + favicon work and traversal is blocked
        assert (await client.get("/static/app.css")).status_code == 200
        assert (await client.get("/static/app.js")).status_code == 200
        fav1 = await client.get("/static/favicon.svg")
        fav2 = await client.get("/favicon.ico")
        assert fav1.status_code == 200 and fav1.headers["content-type"] == "image/svg+xml"
        assert fav2.status_code == 200 and fav2.headers["content-type"] == "image/svg+xml"
        assert (await client.get("/static/../config.py")).status_code == 404
        assert (await client.get("/static/unknown.js")).status_code == 404


@pytest.mark.asyncio
async def test_oidc_pkce_login_crud_csrf_isolation_and_connection_test() -> None:
    provider = FakeAutheliaProvider()
    _, _, store, ui_app = _make_ui_stack(provider)

    # --- Regular user (Alice) ---
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=ui_app), base_url=PUBLIC_URL
    ) as alice:
        cb, csrf = await _login_via_oidc(
            alice, provider, email="alice@example.com", name="Alice", groups=["users"]
        )
        assert cb.status_code == 302
        cookies_hdr = "\n".join(cb.headers.get_list("set-cookie"))
        assert "__Host-mcp_session=" in cookies_hdr
        assert "HttpOnly" in cookies_hdr
        assert "Secure" in cookies_hdr

        # Regular user sees outline + linkding, NOT admin-only forgejo
        keys_resp = await alice.get("/api/keys")
        assert keys_resp.status_code == 200
        svc_names = [s["service"] for s in keys_resp.json()["services"]]
        assert svc_names == ["outline", "linkding"]

        # Regular user blocked from forgejo even with valid CSRF
        fg = await alice.put(
            "/api/keys/forgejo",
            headers={"Origin": PUBLIC_URL, "X-CSRF-Token": csrf},
            json={"token": "fg-secret"},
        )
        assert fg.status_code == 403

        # CSRF & Origin protections
        no_csrf = await alice.put(
            "/api/keys/outline",
            headers={"Origin": PUBLIC_URL},
            json={"token": "valid-outline-tok"},
        )
        assert no_csrf.status_code == 403

        bad_origin = await alice.put(
            "/api/keys/outline",
            headers={"Origin": "https://evil.example", "X-CSRF-Token": csrf},
            json={"token": "valid-outline-tok"},
        )
        assert bad_origin.status_code == 403

        bad_logout = await alice.post("/auth/logout", headers={"Origin": PUBLIC_URL})
        assert bad_logout.status_code == 403

        # CRLF header injection blocked
        crlf = await alice.put(
            "/api/keys/outline",
            headers={"Origin": PUBLIC_URL, "X-CSRF-Token": csrf},
            json={"token": "tok\r\nX-Bad: 1"},
        )
        assert crlf.status_code == 400

        # Oversized body blocked with 413
        big = await alice.put(
            "/api/keys/outline",
            headers={"Origin": PUBLIC_URL, "X-CSRF-Token": csrf},
            content=b'{"token":"' + (b"a" * 20000) + b'"}',
        )
        assert big.status_code == 413

        # Valid save: never echoes secret back
        put_ok = await alice.put(
            "/api/keys/outline",
            headers={"Origin": PUBLIC_URL, "X-CSRF-Token": csrf},
            json={"token": "valid-outline-tok"},
        )
        assert put_ok.status_code == 200
        assert "valid-outline-tok" not in put_ok.text
        assert put_ok.json()["configured"] is True

        # GET /api/keys shows configured=True, never plaintext secret
        after = await alice.get("/api/keys")
        assert "valid-outline-tok" not in after.text
        ol_entry = [s for s in after.json()["services"] if s["service"] == "outline"][0]
        assert ol_entry["configured"] is True
        assert ol_entry["updated_at"]

        # Connection test using saved credentials (empty body) -> OK
        t_ok = await alice.post(
            "/api/keys/outline/test",
            headers={"Origin": PUBLIC_URL, "X-CSRF-Token": csrf},
            json={},
        )
        assert t_ok.status_code == 200
        assert t_ok.json() == {"ok": True, "status": "ok", "http_status": 200}

        # Connection test with bad token -> sanitized error (never leaks upstream body!)
        t_bad = await alice.post(
            "/api/keys/outline/test",
            headers={"Origin": PUBLIC_URL, "X-CSRF-Token": csrf},
            json={"token": "wrong-tok"},
        )
        assert t_bad.status_code == 200
        assert t_bad.json() == {"ok": False, "status": "unauthorized", "http_status": 401}
        assert "SECRET_UPSTREAM_BODY_DO_NOT_LEAK" not in t_bad.text

        # Logout with valid CSRF succeeds and clears session
        lo = await alice.post(
            "/auth/logout",
            headers={"Origin": PUBLIC_URL, "X-CSRF-Token": csrf},
        )
        assert lo.status_code == 200
        assert (await alice.get("/api/me")).status_code == 401

    # --- Second user (Bob, admin) sees Forgejo and NEVER sees Alice's keys ---
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=ui_app), base_url=PUBLIC_URL
    ) as bob:
        cb, bob_csrf = await _login_via_oidc(
            bob, provider, email="bob@example.com", name="Bob Admin", groups=["admins"]
        )
        assert cb.status_code == 302
        keys_resp = await bob.get("/api/keys")
        svcs = {s["service"]: s for s in keys_resp.json()["services"]}
        assert set(svcs.keys()) == {"outline", "linkding", "forgejo"}
        assert svcs["outline"]["configured"] is False  # Isolated from Alice!

        # Bob testing outline without saving his own key fails cleanly
        bob_test = await bob.post(
            "/api/keys/outline/test",
            headers={"Origin": PUBLIC_URL, "X-CSRF-Token": bob_csrf},
            json={},
        )
        assert bob_test.status_code == 400
        assert bob_test.json()["status"] == "not_configured"

        # Bob as admin CAN save Forgejo key
        fg_ok = await bob.put(
            "/api/keys/forgejo",
            headers={"Origin": PUBLIC_URL, "X-CSRF-Token": bob_csrf},
            json={"token": "bob-forgejo-tok"},
        )
        assert fg_ok.status_code == 200
        assert await store.get("bob@example.com", "forgejo") == {"token": "bob-forgejo-tok"}

        # Rate limit on /test (12 per 60s; Bob already used 1 above -> 11 more succeed, 13th returns 429)
        for _ in range(11):
            r = await bob.post(
                "/api/keys/outline/test",
                headers={"Origin": PUBLIC_URL, "X-CSRF-Token": bob_csrf},
                json={"token": "wrong-tok"},
            )
            assert r.status_code == 200
        r13 = await bob.post(
            "/api/keys/outline/test",
            headers={"Origin": PUBLIC_URL, "X-CSRF-Token": bob_csrf},
            json={"token": "wrong-tok"},
        )
        assert r13.status_code == 429


@pytest.mark.asyncio
async def test_oidc_attack_defenses() -> None:
    for mode in ("alg_none", "alg_hs256", "bad_nonce", "sub_mismatch", "unverified_email"):
        provider = FakeAutheliaProvider()
        if mode == "alg_none":
            provider.tamper_alg = "none"
        elif mode == "alg_hs256":
            provider.tamper_alg = "HS256"
        elif mode == "bad_nonce":
            provider.tamper_nonce = "wrong-nonce"
        elif mode == "sub_mismatch":
            provider.tamper_userinfo_sub = "different-subject"

        _, _, _, ui_app = _make_ui_stack(provider)
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=ui_app), base_url=PUBLIC_URL
        ) as client:
            cb, _ = await _login_via_oidc(
                client,
                provider,
                email="attacker@example.com",
                name="Attacker",
                groups=["admins"],
                email_verified=(mode != "unverified_email"),
            )
            assert cb.status_code == 401, f"Expected 401 for OIDC attack mode={mode}"
            assert (await client.get("/api/me")).status_code == 401

    # Provider error query param must NOT reflect raw HTML/XSS
    provider = FakeAutheliaProvider()
    _, _, _, ui_app = _make_ui_stack(provider)
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=ui_app), base_url=PUBLIC_URL
    ) as client:
        r = await client.get(
            "/auth/oidc/callback",
            params={"error": "<script>alert(1)</script>"},
        )
        assert r.status_code == 400
        assert "<script>" not in r.text


def test_oidc_group_env_var_overrides(tmp_path, monkeypatch) -> None:
    from ilnmors_mcp.config import load_config

    cfg_file = tmp_path / "config.yaml"
    cfg_file.write_text(
        "oidc:\n  issuer: https://auth.example.com\n  client_id: mcp\n  client_secret: sec\n",
        encoding="utf-8",
    )
    monkeypatch.setenv("ILNMORS_MCP_OIDC_GROUPS_CLAIM", "roles")
    monkeypatch.setenv("ILNMORS_MCP_OIDC_ALLOWED_GROUPS", "Ops, Staff")
    monkeypatch.setenv("ILNMORS_MCP_OIDC_ADMIN_GROUPS", "Ops")

    cfg = load_config(cfg_file)
    assert cfg.oidc.groups_claim == "roles"
    assert cfg.oidc.allowed_groups == ("ops", "staff")
    assert cfg.oidc.admin_groups == ("ops",)
