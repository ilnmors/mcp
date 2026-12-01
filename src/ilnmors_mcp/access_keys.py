"""Issued MCP API access keys (Bearer) for MCP clients.

Keys are presented as ``ilak.<key_id>.<secret>`` where the secret is 256 bits of
os-random material. Only the SHA-256 digest of the presented key is persisted,
together with a random non-secret key id and display prefix. The raw key is
returned exactly once at creation time.

Identity (owner/role), domain scope and read/write scopes live exclusively on
the stored record, so MCP callers can never self-escalate through forwarded
headers. Personal keys authenticate as the stored owner; trusted-bridge keys
(admin-issued, for trusted clients) derive identity from forwarded
X-Client-User-* headers but require a real forwarded email.

The principal/scopes model is deliberately kept simple so a future OAuth
resource-server layer can reuse it.
"""

from __future__ import annotations

import abc
import asyncio
import hashlib
import hmac
import secrets
from dataclasses import dataclass, replace
from datetime import datetime, timedelta, timezone
from typing import TYPE_CHECKING, Any, Sequence

from .store import PostgresConnMixin

if TYPE_CHECKING:
    from .config import DatabaseConfig

_KEY_TAG = "ilak"
_KEY_ID_BYTES = 8  # ~11 url-safe chars; non-secret lookup id embedded in the key
_KEY_SECRET_BYTES = 32  # 256-bit random secret
_MAX_PRESENTED_LEN = 256
_MIN_KEY_LENGTH = len(f"{_KEY_TAG}..") + 8
_MAX_NAME_LEN = 100
_MAX_EXPIRY_DAYS = 3650

KIND_PERSONAL = "personal"
KIND_BRIDGE = "bridge"
ALLOWED_KINDS = (KIND_PERSONAL, KIND_BRIDGE)
ALLOWED_DOMAINS = ("pim", "knowledge", "home", "ops")
ALLOWED_SCOPES = ("read", "write")
DEFAULT_DOMAINS: tuple[str, ...] = ("pim", "knowledge", "home")
DEFAULT_SCOPES: tuple[str, ...] = ("read",)


class AccessKeyValidationError(ValueError):
    """Raised when an access-key issue request is malformed."""


class AccessKeyForbidden(PermissionError):
    """Raised when the requesting user may not issue the requested key kind/scope."""


def hash_presented_key(presented: str) -> str:
    """Return the SHA-256 hex digest of a presented key (never persisted in reverse)."""
    return hashlib.sha256(presented.encode("utf-8")).hexdigest()


def generate_access_key() -> tuple[str, str, str, str]:
    """Create a fresh key.

    Returns ``(presented_key, key_id, prefix, digest)``. The presented key must
    be shown to the user exactly once; only the digest may be stored.
    """
    key_id = secrets.token_urlsafe(_KEY_ID_BYTES)
    secret = secrets.token_urlsafe(_KEY_SECRET_BYTES)
    presented = f"{_KEY_TAG}.{key_id}.{secret}"
    prefix = f"{_KEY_TAG}.{key_id}"
    return presented, key_id, prefix, hash_presented_key(presented)


def split_presented_key(raw: str | None) -> tuple[str, str] | None:
    """Parse a presented key into ``(key_id, normalized_key)``.

    Returns None for anything that is not shaped like an issued access key
    (legacy shared tokens, empty strings, garbage), so callers can fall back to
    legacy authentication safely.
    """
    if not raw:
        return None
    value = raw.strip()
    if not _MIN_KEY_LENGTH <= len(value) <= _MAX_PRESENTED_LEN:
        return None
    parts = value.split(".")
    if len(parts) != 3 or parts[0] != _KEY_TAG:
        return None
    key_id, secret = parts[1], parts[2]
    if not key_id or not secret or len(key_id) > 64 or len(secret) > 128:
        return None
    return key_id, value


IMPORTED_KEY_ID_PREFIX = "imported-"


def imported_key_id(presented: str) -> str:
    """Stable lookup id for an imported key that is not shaped like an issued key.

    Existing bearer values (such as the former shared OpenWebUI token) can be stored as
    records without changing the value clients send. The id is derived from the digest,
    so the secret itself is never stored or revealed.
    """
    return IMPORTED_KEY_ID_PREFIX + hash_presented_key(presented.strip())[:24]


def import_existing_key(
    presented: str,
    *,
    name: str,
    owner: str,
    role: str = "admin",
    kind: str = KIND_BRIDGE,
    domains: Sequence[str] = ALLOWED_DOMAINS,
    scopes: Sequence[str] = ALLOWED_SCOPES,
) -> AccessKeyRecord:
    """Build a record for an existing key value (only its digest is kept)."""
    value = presented.strip()
    if len(value) < 16 or len(value) > _MAX_PRESENTED_LEN or _has_control_chars(value):
        raise AccessKeyValidationError("imported key must be 16-256 printable characters")
    if split_presented_key(value) is not None:
        raise AccessKeyValidationError("issued ilak keys are created through the UI, not imported")
    if kind not in ALLOWED_KINDS:
        raise AccessKeyValidationError(f"kind must be one of {ALLOWED_KINDS}")
    if not set(domains) <= set(ALLOWED_DOMAINS) or not set(scopes) <= set(ALLOWED_SCOPES):
        raise AccessKeyValidationError("unknown domain or scope")
    return AccessKeyRecord(
        key_id=imported_key_id(value),
        prefix="imported",
        key_digest=hash_presented_key(value),
        name=name,
        owner=owner.strip().lower(),
        role=role,
        kind=kind,
        domains=tuple(domains),
        scopes=tuple(scopes),
        created_at=datetime.now(timezone.utc),
    )


def digest_matches(record: AccessKeyRecord, presented: str) -> bool:
    """Constant-time comparison of the stored digest against the presented key."""
    return hmac.compare_digest(record.key_digest, hash_presented_key(presented))


@dataclass(frozen=True)
class AccessKeySpec:
    """Validated issue request for an access key."""

    name: str
    kind: str
    domains: tuple[str, ...]
    scopes: tuple[str, ...]
    expires_at: datetime | None


def _clean_scope_list(
    raw: Any,
    *,
    allowed: Sequence[str],
    label: str,
    default: tuple[str, ...],
    singular: str,
) -> tuple[str, ...]:
    if raw is None:
        return default
    if isinstance(raw, str):
        items = [part.strip().lower() for part in raw.replace(",", " ").split()]
    elif isinstance(raw, (list, tuple)):
        items = [str(part).strip().lower() for part in raw]
    else:
        raise AccessKeyValidationError(f"{label} must be a list.")
    cleaned: list[str] = []
    for item in items:
        if item not in allowed:
            raise AccessKeyValidationError(f"Unsupported {singular}: {item!r}")
        if item not in cleaned:
            cleaned.append(item)
    if not cleaned:
        raise AccessKeyValidationError(f"At least one {singular} is required.")
    return tuple(cleaned)


def _normalize_expiry(raw: Any, *, now: datetime) -> datetime | None:
    if raw is None or (isinstance(raw, str) and not raw.strip()):
        return None
    if isinstance(raw, datetime):
        parsed = raw
    elif isinstance(raw, str):
        try:
            parsed = datetime.fromisoformat(raw.strip().replace("Z", "+00:00"))
        except ValueError as exc:
            raise AccessKeyValidationError("expires_at must be an ISO 8601 datetime.") from exc
    else:
        raise AccessKeyValidationError("expires_at must be an ISO 8601 datetime string.")
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=timezone.utc)
    parsed = parsed.astimezone(timezone.utc)
    if parsed <= now:
        raise AccessKeyValidationError("expires_at must be in the future.")
    if parsed > now + timedelta(days=_MAX_EXPIRY_DAYS):
        raise AccessKeyValidationError(
            f"expires_at may be at most {_MAX_EXPIRY_DAYS} days in the future."
        )
    return parsed


def _has_control_chars(value: str) -> bool:
    return any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in value)


def validate_issue_request(
    *,
    name: Any,
    kind: Any = None,
    domains: Any = None,
    scopes: Any = None,
    expires_at: Any = None,
    is_admin: bool,
    now: datetime | None = None,
) -> AccessKeySpec:
    """Validate an issue request; owner/role always come from the UI session, never the payload."""
    moment = now or datetime.now(timezone.utc)

    if not isinstance(name, str):
        raise AccessKeyValidationError("name must be a string.")
    cleaned_name = name.strip()
    if not cleaned_name:
        raise AccessKeyValidationError("name is required.")
    if len(cleaned_name) > _MAX_NAME_LEN:
        raise AccessKeyValidationError(f"name exceeds {_MAX_NAME_LEN} characters.")
    if _has_control_chars(cleaned_name):
        raise AccessKeyValidationError("name contains forbidden control characters.")

    kind_value = KIND_PERSONAL if kind is None else str(kind).strip().lower()
    if kind_value not in ALLOWED_KINDS:
        raise AccessKeyValidationError(f"Unsupported kind: {kind_value!r}")
    if kind_value == KIND_BRIDGE and not is_admin:
        raise AccessKeyForbidden("Only admins may issue trusted-bridge (shared OpenWebUI) keys.")

    domain_values = _clean_scope_list(
        domains,
        allowed=ALLOWED_DOMAINS,
        label="domains",
        default=DEFAULT_DOMAINS,
        singular="domain",
    )
    if "ops" in domain_values and not is_admin:
        raise AccessKeyForbidden("Only admins may issue keys with the ops domain.")

    scope_values = _clean_scope_list(
        scopes,
        allowed=ALLOWED_SCOPES,
        label="scopes",
        default=DEFAULT_SCOPES,
        singular="scope",
    )

    return AccessKeySpec(
        name=cleaned_name,
        kind=kind_value,
        domains=domain_values,
        scopes=scope_values,
        expires_at=_normalize_expiry(expires_at, now=moment),
    )


@dataclass(frozen=True)
class AccessKeyRecord:
    """Stored metadata for one issued key. The raw key is never stored."""

    key_id: str
    prefix: str
    key_digest: str
    name: str
    owner: str
    role: str
    kind: str
    domains: tuple[str, ...]
    scopes: tuple[str, ...]
    created_at: datetime
    expires_at: datetime | None = None
    revoked_at: datetime | None = None
    last_used_at: datetime | None = None

    def is_revoked(self) -> bool:
        return self.revoked_at is not None

    def is_expired(self, now: datetime | None = None) -> bool:
        if self.expires_at is None:
            return False
        moment = now or datetime.now(timezone.utc)
        return moment >= self.expires_at

    def is_active(self, now: datetime | None = None) -> bool:
        return not self.is_revoked() and not self.is_expired(now)

    @property
    def is_admin_role(self) -> bool:
        return self.role.strip().lower() in ("admin", "admins")

    def to_public_dict(self) -> dict[str, Any]:
        """Serialize for UI/API listing. Contains no digest and never the raw key."""

        def _iso(value: datetime | None) -> str | None:
            return value.astimezone(timezone.utc).isoformat() if value else None

        return {
            "key_id": self.key_id,
            "prefix": self.prefix,
            "name": self.name,
            "owner": self.owner,
            "role": self.role,
            "kind": self.kind,
            "domains": list(self.domains),
            "scopes": list(self.scopes),
            "created_at": _iso(self.created_at),
            "expires_at": _iso(self.expires_at),
            "revoked_at": _iso(self.revoked_at),
            "last_used_at": _iso(self.last_used_at),
        }


class AccessKeyStore(abc.ABC):
    """Abstract persistence for issued access keys (digest-only)."""

    @abc.abstractmethod
    async def initialize(self) -> None:
        """Create required schema if not present."""

    @abc.abstractmethod
    async def close(self) -> None:
        """Release underlying connections cleanly."""

    @abc.abstractmethod
    async def create(self, record: AccessKeyRecord) -> None:
        """Persist a newly issued key record."""

    @abc.abstractmethod
    async def get(self, key_id: str) -> AccessKeyRecord | None:
        """Fetch one record by key id."""

    @abc.abstractmethod
    async def list_for_owner(self, owner: str) -> list[AccessKeyRecord]:
        """List all records (active and revoked) for one owner, newest first."""

    @abc.abstractmethod
    async def revoke(self, key_id: str) -> bool:
        """Mark a key revoked. Returns True when the key transitioned to revoked."""

    @abc.abstractmethod
    async def touch_last_used(self, key_id: str) -> None:
        """Update the last_used timestamp for a key."""


class MemoryAccessKeyStore(AccessKeyStore):
    """In-memory access-key store for tests and no-database deployments."""

    def __init__(self) -> None:
        self._rows: dict[str, AccessKeyRecord] = {}

    async def initialize(self) -> None:
        return None

    async def close(self) -> None:
        return None

    async def create(self, record: AccessKeyRecord) -> None:
        self._rows[record.key_id] = record

    async def get(self, key_id: str) -> AccessKeyRecord | None:
        return self._rows.get(key_id)

    async def list_for_owner(self, owner: str) -> list[AccessKeyRecord]:
        email = owner.strip().lower()
        return sorted(
            (r for r in self._rows.values() if r.owner == email),
            key=lambda r: (r.created_at, r.key_id),
            reverse=True,
        )

    async def revoke(self, key_id: str) -> bool:
        record = self._rows.get(key_id)
        if record is None or record.revoked_at is not None:
            return False
        self._rows[key_id] = replace(
            record, revoked_at=datetime.now(timezone.utc)
        )
        return True

    async def touch_last_used(self, key_id: str) -> None:
        record = self._rows.get(key_id)
        if record is None:
            return
        self._rows[key_id] = replace(record, last_used_at=datetime.now(timezone.utc))


_SCHEMA_SQL = """
CREATE TABLE IF NOT EXISTS api_access_keys (
    key_id TEXT PRIMARY KEY,
    key_prefix TEXT NOT NULL,
    key_digest TEXT NOT NULL,
    name TEXT NOT NULL,
    owner TEXT NOT NULL,
    role TEXT NOT NULL,
    kind TEXT NOT NULL,
    domains TEXT NOT NULL,
    scopes TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ,
    revoked_at TIMESTAMPTZ,
    last_used_at TIMESTAMPTZ
);
"""

_OWNER_INDEX_SQL = """
CREATE INDEX IF NOT EXISTS api_access_keys_owner_idx ON api_access_keys (owner);
"""


def _join_list(values: Sequence[str]) -> str:
    return ",".join(values)


def _split_list(raw: Any) -> tuple[str, ...]:
    return tuple(part for part in str(raw).split(",") if part)


def _record_from_row(row: Sequence[Any]) -> AccessKeyRecord:
    (
        key_id,
        prefix,
        digest,
        name,
        owner,
        role,
        kind,
        domains,
        scopes,
        created_at,
        expires_at,
        revoked_at,
        last_used_at,
    ) = row
    return AccessKeyRecord(
        key_id=str(key_id),
        prefix=str(prefix),
        key_digest=str(digest),
        name=str(name),
        owner=str(owner),
        role=str(role),
        kind=str(kind),
        domains=_split_list(domains),
        scopes=_split_list(scopes),
        created_at=created_at.astimezone(timezone.utc),
        expires_at=expires_at.astimezone(timezone.utc) if expires_at else None,
        revoked_at=revoked_at.astimezone(timezone.utc) if revoked_at else None,
        last_used_at=last_used_at.astimezone(timezone.utc) if last_used_at else None,
    )


class PostgresAccessKeyStore(PostgresConnMixin, AccessKeyStore):
    """PostgreSQL access-key store using the same backend as PostgresCredentialStore.

    Creates its own table with IF NOT EXISTS; existing user_credentials rows are
    never touched.
    """

    def __init__(self, db_cfg: "DatabaseConfig") -> None:
        self._db_cfg = db_cfg
        self._lock = asyncio.Lock()
        self._conn: Any = None

    async def initialize(self) -> None:
        async def _op(conn: Any) -> None:
            async with conn.cursor() as cur:
                await cur.execute(_SCHEMA_SQL)
                await cur.execute(_OWNER_INDEX_SQL)

        await self._run_with_retry(_op)

    async def create(self, record: AccessKeyRecord) -> None:
        async def _op(conn: Any) -> None:
            async with conn.cursor() as cur:
                await cur.execute(
                    """
                    INSERT INTO api_access_keys (
                        key_id, key_prefix, key_digest, name, owner, role, kind,
                        domains, scopes, created_at, expires_at, revoked_at, last_used_at
                    )
                    VALUES (%s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)
                    ON CONFLICT (key_id) DO NOTHING
                    """,
                    (
                        record.key_id,
                        record.prefix,
                        record.key_digest,
                        record.name,
                        record.owner,
                        record.role,
                        record.kind,
                        _join_list(record.domains),
                        _join_list(record.scopes),
                        record.created_at,
                        record.expires_at,
                        record.revoked_at,
                        record.last_used_at,
                    ),
                )

        await self._run_with_retry(_op)

    async def get(self, key_id: str) -> AccessKeyRecord | None:
        async def _op(conn: Any) -> AccessKeyRecord | None:
            async with conn.cursor() as cur:
                await cur.execute(
                    "SELECT key_id, key_prefix, key_digest, name, owner, role, kind, "
                    "domains, scopes, created_at, expires_at, revoked_at, last_used_at "
                    "FROM api_access_keys WHERE key_id = %s",
                    (key_id,),
                )
                row = await cur.fetchone()
                return _record_from_row(row) if row else None

        return await self._run_with_retry(_op)

    async def list_for_owner(self, owner: str) -> list[AccessKeyRecord]:
        email = owner.strip().lower()

        async def _op(conn: Any) -> list[AccessKeyRecord]:
            async with conn.cursor() as cur:
                await cur.execute(
                    "SELECT key_id, key_prefix, key_digest, name, owner, role, kind, "
                    "domains, scopes, created_at, expires_at, revoked_at, last_used_at "
                    "FROM api_access_keys WHERE owner = %s ORDER BY created_at DESC, key_id",
                    (email,),
                )
                rows = await cur.fetchall()
                return [_record_from_row(row) for row in rows]

        return await self._run_with_retry(_op)

    async def revoke(self, key_id: str) -> bool:
        async def _op(conn: Any) -> bool:
            async with conn.cursor() as cur:
                await cur.execute(
                    "UPDATE api_access_keys SET revoked_at = NOW() "
                    "WHERE key_id = %s AND revoked_at IS NULL",
                    (key_id,),
                )
                return (cur.rowcount or 0) > 0

        return bool(await self._run_with_retry(_op))

    async def touch_last_used(self, key_id: str) -> None:
        async def _op(conn: Any) -> None:
            async with conn.cursor() as cur:
                await cur.execute(
                    "UPDATE api_access_keys SET last_used_at = NOW() WHERE key_id = %s",
                    (key_id,),
                )

        await self._run_with_retry(_op)
