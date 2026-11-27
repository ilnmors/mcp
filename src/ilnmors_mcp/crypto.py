"""HKDF-SHA256 key derivation, AES-256-GCM credential encryption, and HMAC token signing."""

from __future__ import annotations

import base64
import hashlib
import hmac
import json
import os
import secrets
import time
from typing import Any, Literal

from cryptography.exceptions import InvalidTag
from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.ciphers.aead import AESGCM
from cryptography.hazmat.primitives.kdf.hkdf import HKDF

MIN_SECRET_KEY_BYTES = 32
_HKDF_SALT = b"ilnmors-mcp-hkdf-v1"
_BLOB_VERSION = b"\x01"
_NONCE_LEN = 12
_TAG_LEN = 16


class CryptoError(ValueError):
    """Raised when encryption/decryption or key validation fails."""


class TokenError(ValueError):
    """Raised when a signed session or OIDC state token is invalid or expired."""


def _b64u_encode(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")


def _b64u_decode(text: str) -> bytes:
    pad = "=" * (-len(text) % 4)
    try:
        return base64.urlsafe_b64decode((text + pad).encode("ascii"))
    except Exception as exc:
        raise TokenError("Malformed base64url token") from exc


def _derive_subkey(master: bytes, info: bytes) -> bytes:
    return HKDF(
        algorithm=hashes.SHA256(),
        length=32,
        salt=_HKDF_SALT,
        info=info,
    ).derive(master)


class KeyRing:
    """Derives domain-separated subkeys from a single >= 32-byte master secret_key."""

    def __init__(self, secret_key: str) -> None:
        raw = (secret_key or "").encode("utf-8")
        if len(raw) < MIN_SECRET_KEY_BYTES:
            raise CryptoError(
                f"server.secret_key must be at least {MIN_SECRET_KEY_BYTES} bytes."
            )
        self._cred_key = _derive_subkey(raw, b"ilnmors-mcp:v1:credentials")
        self._session_key = _derive_subkey(raw, b"ilnmors-mcp:v1:session")
        self._oidc_state_key = _derive_subkey(raw, b"ilnmors-mcp:v1:oidc-state")
        self._csrf_key = _derive_subkey(raw, b"ilnmors-mcp:v1:csrf")
        self._aesgcm = AESGCM(self._cred_key)

    @staticmethod
    def _aad(user_email: str, service: str) -> bytes:
        email_norm = user_email.strip().lower()
        svc_norm = service.strip().lower()
        if not email_norm or not svc_norm:
            raise CryptoError("user_email and service are required for AAD binding.")
        return f"v1:{email_norm}:{svc_norm}".encode("utf-8")

    def encrypt_credentials(
        self, user_email: str, service: str, payload: dict[str, str]
    ) -> bytes:
        """Encrypt a per-user service credential dict with AES-256-GCM + AAD(user_email:service)."""
        plaintext = json.dumps(payload, separators=(",", ":"), sort_keys=True).encode("utf-8")
        nonce = os.urandom(_NONCE_LEN)
        aad = self._aad(user_email, service)
        ciphertext = self._aesgcm.encrypt(nonce, plaintext, aad)
        return _BLOB_VERSION + nonce + ciphertext

    def decrypt_credentials(
        self, user_email: str, service: str, blob: bytes
    ) -> dict[str, str]:
        """Decrypt and verify AAD-bound credential payload. Rejects cross-user/service tampering."""
        if not isinstance(blob, (bytes, bytearray, memoryview)):
            raise CryptoError("Encrypted credential blob must be bytes.")
        raw = bytes(blob)
        if len(raw) < 1 + _NONCE_LEN + _TAG_LEN:
            raise CryptoError("Encrypted credential blob is truncated.")
        if raw[:1] != _BLOB_VERSION:
            raise CryptoError("Unsupported encrypted credential version.")
        nonce = raw[1 : 1 + _NONCE_LEN]
        ciphertext = raw[1 + _NONCE_LEN :]
        aad = self._aad(user_email, service)
        try:
            plaintext = self._aesgcm.decrypt(nonce, ciphertext, aad)
        except InvalidTag as exc:
            raise CryptoError("Credential authentication tag mismatch.") from exc
        try:
            parsed = json.loads(plaintext.decode("utf-8"))
        except Exception as exc:
            raise CryptoError("Decrypted credential payload is not valid JSON.") from exc
        if not isinstance(parsed, dict) or not all(
            isinstance(k, str) and isinstance(v, str) for k, v in parsed.items()
        ):
            raise CryptoError("Decrypted credential payload has invalid structure.")
        return parsed

    def _purpose_key(self, purpose: Literal["session", "oidc_state"]) -> bytes:
        if purpose == "session":
            return self._session_key
        if purpose == "oidc_state":
            return self._oidc_state_key
        raise TokenError(f"Unknown token purpose: {purpose!r}")

    def sign_token(
        self,
        purpose: Literal["session", "oidc_state"],
        data: dict[str, Any],
        ttl_seconds: int,
    ) -> str:
        """Create an HMAC-SHA256 signed compact token with iat, exp, and random jti."""
        if ttl_seconds <= 0:
            raise TokenError("ttl_seconds must be positive.")
        now = int(time.time())
        body = dict(data)
        body["iat"] = now
        body["exp"] = now + int(ttl_seconds)
        body.setdefault("jti", secrets.token_urlsafe(16))
        payload_b64 = _b64u_encode(
            json.dumps(body, separators=(",", ":"), sort_keys=True).encode("utf-8")
        )
        sig = hmac.new(
            self._purpose_key(purpose),
            payload_b64.encode("ascii"),
            hashlib.sha256,
        ).digest()
        return f"{payload_b64}.{_b64u_encode(sig)}"

    def verify_token(
        self,
        purpose: Literal["session", "oidc_state"],
        token: str,
        *,
        now: int | None = None,
    ) -> dict[str, Any]:
        """Verify HMAC signature and expiry of a signed token."""
        if not token or "." not in token:
            raise TokenError("Missing or malformed token.")
        parts = token.split(".")
        if len(parts) != 2:
            raise TokenError("Malformed token segments.")
        payload_b64, sig_b64 = parts
        expected_sig = hmac.new(
            self._purpose_key(purpose),
            payload_b64.encode("ascii"),
            hashlib.sha256,
        ).digest()
        supplied_sig = _b64u_decode(sig_b64)
        if not hmac.compare_digest(supplied_sig, expected_sig):
            raise TokenError("Invalid token signature.")
        try:
            body = json.loads(_b64u_decode(payload_b64).decode("utf-8"))
        except Exception as exc:
            raise TokenError("Corrupted token payload.") from exc
        if not isinstance(body, dict):
            raise TokenError("Invalid token payload type.")
        ts = int(time.time()) if now is None else int(now)
        exp = body.get("exp")
        iat = body.get("iat")
        if not isinstance(exp, int) or not isinstance(iat, int):
            raise TokenError("Missing token timestamps.")
        if ts >= exp:
            raise TokenError("Token has expired.")
        if iat > ts + 30:
            raise TokenError("Token issued in the future.")
        return body

    def csrf_token_for(self, session_jti: str) -> str:
        """Derive a per-session CSRF token bound to the active session's jti."""
        if not session_jti:
            raise TokenError("session_jti is required.")
        digest = hmac.new(
            self._csrf_key,
            session_jti.encode("utf-8"),
            hashlib.sha256,
        ).digest()
        return _b64u_encode(digest)

    def verify_csrf_token(self, session_jti: str, supplied: str | None) -> bool:
        if not session_jti or not supplied:
            return False
        expected = self.csrf_token_for(session_jti)
        return hmac.compare_digest(supplied.strip(), expected)
