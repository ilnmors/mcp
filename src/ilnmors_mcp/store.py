"""Encrypted per-user credential storage (PostgreSQL + encrypted in-memory test store)."""

from __future__ import annotations

import abc
import asyncio
from datetime import datetime, timezone
from typing import TYPE_CHECKING, Any

import psycopg

from .crypto import KeyRing

if TYPE_CHECKING:
    from .config import DatabaseConfig


_SCHEMA_SQL = """
CREATE TABLE IF NOT EXISTS user_credentials (
    user_email TEXT NOT NULL,
    service TEXT NOT NULL,
    encrypted_payload BYTEA NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_email, service)
);
"""


def _norm(value: str) -> str:
    return value.strip().lower()


class PostgresConnMixin:
    """Shared psycopg 3 async connection handling for PostgreSQL-backed stores.

    Expects `_db_cfg`, `_lock` and `_conn` attributes on the concrete store and
    provides retry-once-on-reconnect semantics for every operation.
    """

    _db_cfg: "DatabaseConfig"
    _lock: asyncio.Lock
    _conn: "psycopg.AsyncConnection[Any] | None"

    def _connect_kwargs(self) -> dict[str, Any]:
        if self._db_cfg.dsn:
            return {
                "conninfo": self._db_cfg.dsn,
                "autocommit": True,
                "connect_timeout": 5,
                "options": "-c statement_timeout=5000",
            }
        kwargs: dict[str, Any] = {
            "host": self._db_cfg.host,
            "port": self._db_cfg.port,
            "dbname": self._db_cfg.name,
            "user": self._db_cfg.user,
            "password": self._db_cfg.password,
            "sslmode": self._db_cfg.sslmode or "verify-full",
            "autocommit": True,
            "connect_timeout": 5,
            "options": "-c statement_timeout=5000",
        }
        if self._db_cfg.sslrootcert:
            kwargs["sslrootcert"] = self._db_cfg.sslrootcert
        return kwargs

    async def _ensure_conn(self) -> psycopg.AsyncConnection[Any]:
        if self._conn is not None and not self._conn.closed:
            return self._conn
        self._conn = await psycopg.AsyncConnection.connect(**self._connect_kwargs())
        return self._conn

    async def _reset_conn(self) -> None:
        if self._conn is not None:
            try:
                await self._conn.close()
            except Exception:
                pass
            self._conn = None

    async def _run_with_retry(self, op):
        async with self._lock:
            for attempt in range(2):
                try:
                    conn = await self._ensure_conn()
                    return await op(conn)
                except (psycopg.OperationalError, psycopg.InterfaceError):
                    await self._reset_conn()
                    if attempt == 1:
                        raise

    async def close(self) -> None:
        """Release underlying connections cleanly."""
        async with self._lock:
            await self._reset_conn()


class CredentialStore(abc.ABC):
    """Abstract interface for per-user encrypted credential stores."""

    is_dynamic: bool = True

    @abc.abstractmethod
    async def initialize(self) -> None:
        """Create required schema if not present."""

    @abc.abstractmethod
    async def close(self) -> None:
        """Release underlying connections cleanly."""

    @abc.abstractmethod
    async def get(self, user_email: str, service: str) -> dict[str, str] | None:
        """Fetch and decrypt credentials for `(user_email, service)` only."""

    @abc.abstractmethod
    async def list_configured(self, user_email: str) -> dict[str, str]:
        """Return `{service: updated_at_iso}` for `user_email` without returning secrets."""

    @abc.abstractmethod
    async def upsert(self, user_email: str, service: str, payload: dict[str, str]) -> str:
        """Encrypt and save credentials for `(user_email, service)`, returning updated_at ISO."""

    @abc.abstractmethod
    async def delete(self, user_email: str, service: str) -> bool:
        """Delete credentials for `(user_email, service)`. Returns True if a row was removed."""

    @abc.abstractmethod
    async def ping(self) -> bool:
        """Return True if store is reachable."""


class MemoryCredentialStore(CredentialStore):
    """In-memory store that still exercises real AES-256-GCM encryption + AAD binding."""

    is_dynamic: bool = True

    def __init__(self, keyring: KeyRing) -> None:
        self._keyring = keyring
        self._rows: dict[tuple[str, str], tuple[bytes, datetime]] = {}

    async def initialize(self) -> None:
        return None

    async def close(self) -> None:
        return None

    async def get(self, user_email: str, service: str) -> dict[str, str] | None:
        email = _norm(user_email)
        svc = _norm(service)
        row = self._rows.get((email, svc))
        if row is None:
            return None
        blob, _ = row
        return self._keyring.decrypt_credentials(email, svc, blob)

    async def list_configured(self, user_email: str) -> dict[str, str]:
        email = _norm(user_email)
        return {
            svc: updated_at.isoformat()
            for (row_email, svc), (_, updated_at) in sorted(self._rows.items())
            if row_email == email
        }

    async def upsert(self, user_email: str, service: str, payload: dict[str, str]) -> str:
        email = _norm(user_email)
        svc = _norm(service)
        blob = self._keyring.encrypt_credentials(email, svc, payload)
        now = datetime.now(timezone.utc)
        self._rows[(email, svc)] = (blob, now)
        return now.isoformat()

    async def delete(self, user_email: str, service: str) -> bool:
        key = (_norm(user_email), _norm(service))
        return self._rows.pop(key, None) is not None

    async def ping(self) -> bool:
        return True

    def raw_blob(self, user_email: str, service: str) -> bytes | None:
        """Test helper exposing stored ciphertext to verify at-rest encryption and AAD checks."""
        row = self._rows.get((_norm(user_email), _norm(service)))
        return row[0] if row else None


class PostgresCredentialStore(PostgresConnMixin, CredentialStore):
    """PostgreSQL encrypted per-user credential store using psycopg 3 AsyncConnection."""

    is_dynamic: bool = True

    def __init__(self, db_cfg: DatabaseConfig, keyring: KeyRing) -> None:
        self._db_cfg = db_cfg
        self._keyring = keyring
        self._lock = asyncio.Lock()
        self._conn: psycopg.AsyncConnection[Any] | None = None

    async def initialize(self) -> None:
        async def _op(conn: psycopg.AsyncConnection[Any]) -> None:
            async with conn.cursor() as cur:
                await cur.execute(_SCHEMA_SQL)

        await self._run_with_retry(_op)

    async def get(self, user_email: str, service: str) -> dict[str, str] | None:
        email = _norm(user_email)
        svc = _norm(service)

        async def _op(conn: psycopg.AsyncConnection[Any]) -> bytes | None:
            async with conn.cursor() as cur:
                await cur.execute(
                    "SELECT encrypted_payload FROM user_credentials "
                    "WHERE user_email = %s AND service = %s",
                    (email, svc),
                )
                row = await cur.fetchone()
                return bytes(row[0]) if row else None

        blob = await self._run_with_retry(_op)
        if blob is None:
            return None
        return self._keyring.decrypt_credentials(email, svc, blob)

    async def list_configured(self, user_email: str) -> dict[str, str]:
        email = _norm(user_email)

        async def _op(conn: psycopg.AsyncConnection[Any]) -> dict[str, str]:
            async with conn.cursor() as cur:
                await cur.execute(
                    "SELECT service, updated_at FROM user_credentials "
                    "WHERE user_email = %s ORDER BY service",
                    (email,),
                )
                rows = await cur.fetchall()
                result: dict[str, str] = {}
                for svc, updated_at in rows:
                    ts = (
                        updated_at.astimezone(timezone.utc).isoformat()
                        if isinstance(updated_at, datetime)
                        else str(updated_at)
                    )
                    result[str(svc)] = ts
                return result

        return await self._run_with_retry(_op)

    async def upsert(self, user_email: str, service: str, payload: dict[str, str]) -> str:
        email = _norm(user_email)
        svc = _norm(service)
        blob = self._keyring.encrypt_credentials(email, svc, payload)

        async def _op(conn: psycopg.AsyncConnection[Any]) -> str:
            async with conn.cursor() as cur:
                await cur.execute(
                    """
                    INSERT INTO user_credentials (user_email, service, encrypted_payload, updated_at)
                    VALUES (%s, %s, %s, NOW())
                    ON CONFLICT (user_email, service)
                    DO UPDATE SET
                        encrypted_payload = EXCLUDED.encrypted_payload,
                        updated_at = NOW()
                    RETURNING updated_at
                    """,
                    (email, svc, blob),
                )
                row = await cur.fetchone()
                ts = row[0] if row else datetime.now(timezone.utc)
                return (
                    ts.astimezone(timezone.utc).isoformat()
                    if isinstance(ts, datetime)
                    else str(ts)
                )

        return await self._run_with_retry(_op)

    async def delete(self, user_email: str, service: str) -> bool:
        email = _norm(user_email)
        svc = _norm(service)

        async def _op(conn: psycopg.AsyncConnection[Any]) -> bool:
            async with conn.cursor() as cur:
                await cur.execute(
                    "DELETE FROM user_credentials WHERE user_email = %s AND service = %s",
                    (email, svc),
                )
                return (cur.rowcount or 0) > 0

        return await self._run_with_retry(_op)

    async def ping(self) -> bool:
        async def _op(conn: psycopg.AsyncConnection[Any]) -> bool:
            async with conn.cursor() as cur:
                await cur.execute("SELECT 1")
                return await cur.fetchone() is not None

        try:
            return bool(await self._run_with_retry(_op))
        except Exception:
            return False
