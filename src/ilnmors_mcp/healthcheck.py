"""Small, local-only health probe for the MCP server container."""

from __future__ import annotations

import json
import sys
from typing import Any

import httpx

from .config import load_config

_MAX_BODY_BYTES = 4096
_REQUEST_TIMEOUT = 2.0


def _healthy(client: Any, port: int) -> bool:
    url = f"http://127.0.0.1:{port}/healthz"
    with client.stream("GET", url) as response:
        if response.status_code != 200:
            return False
        content_length = response.headers.get("content-length")
        if content_length:
            try:
                if int(content_length) > _MAX_BODY_BYTES:
                    return False
            except ValueError:
                pass
        body = bytearray()
        for chunk in response.iter_bytes(chunk_size=1024):
            body.extend(chunk)
            if len(body) > _MAX_BODY_BYTES:
                return False
    try:
        payload = json.loads(body)
    except (UnicodeDecodeError, json.JSONDecodeError):
        return False
    return isinstance(payload, dict) and payload.get("status") == "ok"


def main() -> int:
    """Probe only the configured local internal and optional UI health endpoints."""
    try:
        config = load_config()
        ports = [config.server.port]
        if config.server.ui_port is not None:
            ports.append(config.server.ui_port)
        with httpx.Client(timeout=_REQUEST_TIMEOUT, follow_redirects=False) as client:
            if not all(_healthy(client, port) for port in ports):
                raise RuntimeError
    except Exception:
        # Deliberately omit exception, URL, response data, and configuration details.
        print("MCP healthcheck failed", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
