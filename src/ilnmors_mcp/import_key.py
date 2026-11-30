"""Store an existing bearer value as an access-key record (only its digest is kept).

    printf %s "$KEY" | ilnmors-mcp-import-key --name "Open WebUI bridge" --owner admin@example

Reads the key from stdin so it never appears in arguments or logs. Used to move a client
that already holds a key (such as the former shared OpenWebUI token) onto stored keys
without changing the value the client sends. New keys are issued in the self-service UI.
"""

from __future__ import annotations

import argparse
import asyncio
import sys

from .access_keys import (
    ALLOWED_DOMAINS,
    ALLOWED_KINDS,
    ALLOWED_SCOPES,
    AccessKeyValidationError,
    PostgresAccessKeyStore,
    import_existing_key,
)
from .config import load_config


async def _run(args: argparse.Namespace, presented: str) -> int:
    cfg = load_config(args.config)
    if not cfg.database.is_configured():
        print("database is not configured", file=sys.stderr)
        return 2
    record = import_existing_key(
        presented, name=args.name, owner=args.owner, role=args.role, kind=args.kind,
        domains=args.domains.split(","), scopes=args.scopes.split(","),
    )
    store = PostgresAccessKeyStore(cfg.database)
    await store.initialize()
    try:
        existing = await store.get(record.key_id)
        if existing is not None and existing.is_active():
            print(f"already stored: {record.key_id} ({existing.kind}, {existing.name})")
            return 0
        if existing is not None:
            print(f"{record.key_id} exists but is revoked or expired; not reactivated", file=sys.stderr)
            return 3
        await store.create(record)
        print(f"stored {record.key_id} kind={record.kind} owner={record.owner} "
              f"domains={','.join(record.domains)} scopes={','.join(record.scopes)}")
        return 0
    finally:
        await store.close()


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--name", required=True)
    p.add_argument("--owner", required=True, help="admin who owns the record (shown in the UI)")
    p.add_argument("--role", default="admin")
    p.add_argument("--kind", default="bridge", choices=ALLOWED_KINDS)
    p.add_argument("--domains", default=",".join(ALLOWED_DOMAINS))
    p.add_argument("--scopes", default=",".join(ALLOWED_SCOPES))
    p.add_argument("--config", default=None)
    args = p.parse_args()
    presented = sys.stdin.read().strip()
    try:
        return asyncio.run(_run(args, presented))
    except AccessKeyValidationError as exc:
        print(f"invalid: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
