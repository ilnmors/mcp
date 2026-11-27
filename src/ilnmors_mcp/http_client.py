"""Shared httpx async client factory with internal CA trust."""

from __future__ import annotations

import ssl
from pathlib import Path

import httpx

from .config import ServerConfig


def build_ssl_context(ca_bundle: str | None) -> ssl.SSLContext | bool:
    if ca_bundle and Path(ca_bundle).is_file():
        ctx = ssl.create_default_context()
        ctx.load_verify_locations(cafile=ca_bundle)
        return ctx
    return True


def make_async_client(
    server: ServerConfig,
    *,
    base_url: str = "",
    headers: dict[str, str] | None = None,
    auth: httpx.Auth | tuple[str, str] | None = None,
    follow_redirects: bool = True,
    transport: httpx.AsyncBaseTransport | None = None,
) -> httpx.AsyncClient:
    kwargs: dict = {
        "timeout": httpx.Timeout(server.http_timeout_seconds),
        "follow_redirects": follow_redirects,
        "headers": headers or {},
        "verify": build_ssl_context(server.ca_bundle),
    }
    if base_url:
        kwargs["base_url"] = base_url.rstrip("/")
    if auth is not None:
        kwargs["auth"] = auth
    if transport is not None:
        kwargs["transport"] = transport
    return httpx.AsyncClient(**kwargs)
