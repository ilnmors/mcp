"""Hardened OIDC Authorization Code Flow with PKCE (S256) and JWKS ID-token verification."""

from __future__ import annotations

import base64
import hashlib
import hmac
import secrets
import time
from dataclasses import dataclass
from typing import Any
from urllib.parse import urlencode

import httpx
import jwt

from .config import OidcConfig, ServerConfig
from .crypto import KeyRing, TokenError
from .http_client import make_async_client

# Explicitly allow asymmetric JWS algorithms only (blocks alg=none and HS* key-confusion attacks).
_ALLOWED_ID_TOKEN_ALGS = frozenset({"RS256", "RS384", "RS512", "ES256", "ES384", "ES512", "PS256"})
_DISCOVERY_TTL_SECONDS = 3600
_JWKS_TTL_SECONDS = 3600
_STATE_TTL_SECONDS = 300


class OidcError(RuntimeError):
    """Raised when OIDC login or callback verification fails."""


@dataclass(frozen=True)
class AuthenticatedUser:
    email: str
    name: str
    groups: tuple[str, ...]
    is_admin: bool


def _b64u_encode(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")


def _pkce_challenge_s256(verifier: str) -> str:
    digest = hashlib.sha256(verifier.encode("ascii")).digest()
    return _b64u_encode(digest)


class OidcClient:
    """OIDC Relying Party for Authelia (Authorization Code + PKCE S256 + JWKS verify)."""

    def __init__(
        self,
        oidc_cfg: OidcConfig,
        server_cfg: ServerConfig,
        keyring: KeyRing,
        *,
        transport: httpx.AsyncBaseTransport | None = None,
    ) -> None:
        if not oidc_cfg.is_configured():
            raise OidcError("OIDC configuration is incomplete (issuer, client_id, client_secret).")
        if not server_cfg.public_url:
            raise OidcError("server.public_url is required when OIDC is enabled.")
        self._oidc = oidc_cfg
        self._server = server_cfg
        self._keyring = keyring
        self._transport = transport
        self._discovery: dict[str, Any] | None = None
        self._discovery_exp: float = 0.0
        self._jwks: list[dict[str, Any]] | None = None
        self._jwks_exp: float = 0.0

    @property
    def redirect_uri(self) -> str:
        return f"{str(self._server.public_url).rstrip('/')}/auth/oidc/callback"

    async def _get_discovery(self, *, force: bool = False) -> dict[str, Any]:
        now = time.monotonic()
        if not force and self._discovery is not None and now < self._discovery_exp:
            return self._discovery
        issuer = str(self._oidc.issuer).rstrip("/")
        url = f"{issuer}/.well-known/openid-configuration"
        try:
            async with make_async_client(
                self._server, follow_redirects=False, transport=self._transport
            ) as client:
                resp = await client.get(url, headers={"Accept": "application/json"})
                resp.raise_for_status()
                doc = resp.json()
        except Exception as exc:
            raise OidcError("Failed to fetch OIDC discovery document.") from exc

        for req in ("issuer", "authorization_endpoint", "token_endpoint", "jwks_uri"):
            if not isinstance(doc.get(req), str) or not doc[req].strip():
                raise OidcError(f"OIDC discovery missing required field: {req}")
        if str(doc["issuer"]).rstrip("/") != issuer:
            raise OidcError("OIDC discovery issuer does not match configured issuer.")
        self._discovery = doc
        self._discovery_exp = now + _DISCOVERY_TTL_SECONDS
        return doc

    async def _get_jwks(self, jwks_uri: str, *, force: bool = False) -> list[dict[str, Any]]:
        now = time.monotonic()
        if not force and self._jwks is not None and now < self._jwks_exp:
            return self._jwks
        try:
            async with make_async_client(
                self._server, follow_redirects=False, transport=self._transport
            ) as client:
                resp = await client.get(jwks_uri, headers={"Accept": "application/json"})
                resp.raise_for_status()
                data = resp.json()
        except Exception as exc:
            raise OidcError("Failed to fetch OIDC JWKS.") from exc

        keys = data.get("keys")
        if not isinstance(keys, list) or not keys:
            raise OidcError("OIDC JWKS response contains no keys.")
        self._jwks = [k for k in keys if isinstance(k, dict)]
        self._jwks_exp = now + _JWKS_TTL_SECONDS
        return self._jwks

    async def _verify_id_token(
        self,
        id_token: str,
        *,
        discovery: dict[str, Any],
        expected_nonce: str,
    ) -> dict[str, Any]:
        try:
            header = jwt.get_unverified_header(id_token)
        except Exception as exc:
            raise OidcError("Malformed ID token header.") from exc

        alg = str(header.get("alg") or "")
        if alg not in _ALLOWED_ID_TOKEN_ALGS:
            raise OidcError(f"Rejected unsupported ID token algorithm: {alg!r}")

        kid = header.get("kid")
        jwks_uri = str(discovery["jwks_uri"])
        keys = await self._get_jwks(jwks_uri, force=False)
        jwk_dict = self._select_jwk(keys, kid)
        if jwk_dict is None:
            # Key rotation fallback: refresh JWKS once
            keys = await self._get_jwks(jwks_uri, force=True)
            jwk_dict = self._select_jwk(keys, kid)
        if jwk_dict is None:
            raise OidcError("No matching signing key found in JWKS.")

        try:
            signing_key = jwt.PyJWK.from_dict(jwk_dict).key
            claims = jwt.decode(
                id_token,
                key=signing_key,
                algorithms=[alg],
                audience=str(self._oidc.client_id),
                issuer=str(discovery["issuer"]),
                leeway=30,
                options={
                    "require": ["sub", "iss", "aud", "exp", "iat"],
                    "verify_signature": True,
                    "verify_exp": True,
                    "verify_iat": True,
                    "verify_iss": True,
                    "verify_aud": True,
                },
            )
        except Exception as exc:
            raise OidcError("ID token signature or claim verification failed.") from exc

        token_nonce = claims.get("nonce")
        if not isinstance(token_nonce, str) or not hmac.compare_digest(
            token_nonce, expected_nonce
        ):
            raise OidcError("ID token nonce mismatch.")
        return claims

    @staticmethod
    def _select_jwk(keys: list[dict[str, Any]], kid: Any) -> dict[str, Any] | None:
        sig_keys = [k for k in keys if k.get("use", "sig") == "sig"]
        if kid is not None:
            for k in sig_keys:
                if k.get("kid") == kid:
                    return k
            return None
        return sig_keys[0] if len(sig_keys) == 1 else None

    async def start_login(self) -> tuple[str, str]:
        """Generate authorization URL + signed short-lived OIDC state cookie value."""
        discovery = await self._get_discovery()
        state = _b64u_encode(secrets.token_bytes(32))
        nonce = _b64u_encode(secrets.token_bytes(32))
        code_verifier = _b64u_encode(secrets.token_bytes(48))
        code_challenge = _pkce_challenge_s256(code_verifier)

        params = {
            "response_type": "code",
            "client_id": str(self._oidc.client_id),
            "redirect_uri": self.redirect_uri,
            "scope": " ".join(self._oidc.scopes),
            "state": state,
            "nonce": nonce,
            "code_challenge": code_challenge,
            "code_challenge_method": "S256",
        }
        auth_url = f"{discovery['authorization_endpoint']}?{urlencode(params)}"
        state_cookie = self._keyring.sign_token(
            "oidc_state",
            {
                "state": state,
                "nonce": nonce,
                "verifier": code_verifier,
            },
            ttl_seconds=_STATE_TTL_SECONDS,
        )
        return auth_url, state_cookie

    async def handle_callback(
        self,
        *,
        code: str,
        state: str,
        state_cookie: str,
    ) -> AuthenticatedUser:
        """Verify state cookie, exchange code with PKCE verifier, verify ID token + userinfo."""
        if not code or not state or not state_cookie:
            raise OidcError("Missing OIDC callback parameters.")

        try:
            saved = self._keyring.verify_token("oidc_state", state_cookie)
        except TokenError as exc:
            raise OidcError("OIDC login state expired or invalid.") from exc

        expected_state = str(saved.get("state") or "")
        expected_nonce = str(saved.get("nonce") or "")
        code_verifier = str(saved.get("verifier") or "")
        if (
            not expected_state
            or not expected_nonce
            or not code_verifier
            or not hmac.compare_digest(state, expected_state)
        ):
            raise OidcError("OIDC state mismatch.")

        discovery = await self._get_discovery()
        form_data: dict[str, str] = {
            "grant_type": "authorization_code",
            "code": code,
            "redirect_uri": self.redirect_uri,
            "code_verifier": code_verifier,
        }
        auth: tuple[str, str] | None = None
        if self._oidc.auth_method == "client_secret_basic":
            auth = (str(self._oidc.client_id), str(self._oidc.client_secret))
        else:
            form_data["client_id"] = str(self._oidc.client_id)
            form_data["client_secret"] = str(self._oidc.client_secret)

        try:
            async with make_async_client(
                self._server, auth=auth, follow_redirects=False, transport=self._transport
            ) as client:
                token_resp = await client.post(
                    str(discovery["token_endpoint"]),
                    data=form_data,
                    headers={"Accept": "application/json"},
                )
                token_resp.raise_for_status()
                token_data = token_resp.json()
        except Exception as exc:
            raise OidcError("OIDC token exchange failed.") from exc

        id_token = token_data.get("id_token")
        access_token = token_data.get("access_token")
        if not isinstance(id_token, str) or not id_token:
            raise OidcError("OIDC token response missing id_token.")

        claims = await self._verify_id_token(
            id_token, discovery=discovery, expected_nonce=expected_nonce
        )

        merged: dict[str, Any] = dict(claims)
        userinfo_endpoint = discovery.get("userinfo_endpoint")
        if isinstance(userinfo_endpoint, str) and userinfo_endpoint and isinstance(access_token, str) and access_token:
            try:
                async with make_async_client(
                    self._server,
                    headers={
                        "Authorization": f"Bearer {access_token}",
                        "Accept": "application/json",
                    },
                    follow_redirects=False,
                    transport=self._transport,
                ) as client:
                    ui_resp = await client.get(userinfo_endpoint)
                    ui_resp.raise_for_status()
                    ui_data = ui_resp.json()
            except Exception as exc:
                raise OidcError("OIDC userinfo request failed.") from exc

            if not isinstance(ui_data, dict):
                raise OidcError("Invalid OIDC userinfo payload.")
            ui_sub = ui_data.get("sub")
            if ui_sub is not None and str(ui_sub) != str(claims["sub"]):
                raise OidcError("OIDC userinfo subject does not match ID token subject.")
            merged.update(ui_data)

        if merged.get("email_verified") is False:
            raise OidcError("User email is not verified by OIDC provider.")

        email = str(merged.get("email") or "").strip().lower()
        if not email or "@" not in email:
            raise OidcError("OIDC provider did not return a valid email claim.")

        name = str(
            merged.get("name") or merged.get("preferred_username") or email
        ).strip()
        raw_groups = merged.get(self._oidc.groups_claim)
        if isinstance(raw_groups, list):
            groups = tuple(sorted({str(g).strip().lower() for g in raw_groups if str(g).strip()}))
        elif isinstance(raw_groups, str) and raw_groups.strip():
            groups = (raw_groups.strip().lower(),)
        else:
            groups = ()

        allowed_group_set = set(self._oidc.allowed_groups)
        if allowed_group_set and not (set(groups) & allowed_group_set):
            raise OidcError("User is not a member of any allowed OIDC group.")

        admin_group_set = set(self._oidc.admin_groups)
        is_admin = bool(admin_group_set and (set(groups) & admin_group_set))
        return AuthenticatedUser(email=email, name=name, groups=groups, is_admin=is_admin)
