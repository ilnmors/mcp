"""Service-agnostic registry for authenticated raw-byte transfers (internal listener only).

Services register an upload and/or download handler for a named kind
(e.g. ``outline/attachment``). One generic route per domain serves them:

    GET  /mcp/<domain>/transfer/<service>/<kind>?<params>   (download, read scope)
    PUT  /mcp/<domain>/transfer/<service>/<kind>?<params>   (upload, write scope)

Bytes never enter model messages: uploads are spooled and size-checked before a
handler runs, downloads stream from the handler's async byte iterator. Handlers
run under the service's per-user credentials exactly like the service tools do.
"""
from __future__ import annotations

import json
import re
import tempfile
from collections.abc import AsyncIterator, Awaitable, Callable
from dataclasses import dataclass, field
from typing import Any
from urllib.parse import quote, unquote

import httpx
from starlette.requests import Request
from starlette.responses import JSONResponse, Response, StreamingResponse
from starlette.routing import Route

from .config import AppConfig
from .context import PermissionDeniedError, RequestUser, get_current_user

DEFAULT_MAX_BYTES = 512 * 1024 * 1024
_MIME = re.compile(r"[a-zA-Z0-9!#$&^_.+-]+/[a-zA-Z0-9!#$&^_.+-]+")
# Single-component media range (``text/*``) or an exact media type.
_CONTENT_TYPE_PATTERN = re.compile(r"^[a-zA-Z0-9!#$&^_.+-]+/(?:\*|[a-zA-Z0-9!#$&^_.+-]+)$")
_NAME = re.compile(r"^[a-z0-9][a-z0-9._-]{0,63}$")
_DOMAINS = ("pim", "knowledge", "home", "ops")
# Handler-supplied response headers that may pass through (never a caller body).
_DOWNLOAD_HEADERS = frozenset({"etag", "content-range", "accept-ranges", "last-modified"})
_CHUNK = 65536

UploadHandler = Callable[
    [AppConfig, RequestUser, dict[str, str], str | None, str, int, AsyncIterator[bytes]],
    Awaitable[dict[str, Any]],
]
DownloadHandler = Callable[[AppConfig, RequestUser, dict[str, str]], Awaitable["DownloadResponse"]]


@dataclass
class DownloadResponse:
    """What a download handler returns: metadata plus an async byte iterator.

    ``chunks`` is streamed to the client; ``headers`` may carry pass-through
    metadata (ETag, Content-Range, Accept-Ranges, Last-Modified).
    """

    chunks: AsyncIterator[bytes]
    status: int = 200
    content_type: str = "application/octet-stream"
    content_length: int | None = None
    filename: str | None = None
    headers: dict[str, str] = field(default_factory=dict)


@dataclass(frozen=True)
class UploadRegistration:
    service: str
    kind: str
    domain: str
    max_bytes: int
    content_types: tuple[str, ...] | None
    handler: UploadHandler


@dataclass(frozen=True)
class DownloadRegistration:
    service: str
    kind: str
    domain: str
    handler: DownloadHandler


_UPLOADS: dict[tuple[str, str], UploadRegistration] = {}
_DOWNLOADS: dict[tuple[str, str], DownloadRegistration] = {}


def _check_name(value: str, label: str) -> str:
    if not isinstance(value, str) or not _NAME.fullmatch(value):
        raise ValueError(f"Invalid transfer {label}: {value!r}")
    return value


def _check_domain(domain: str) -> str:
    if domain not in _DOMAINS:
        raise ValueError(f"Invalid transfer domain: {domain!r}")
    return domain


def register_upload(
    service: str,
    kind: str,
    handler: UploadHandler,
    *,
    domain: str,
    max_bytes: int = DEFAULT_MAX_BYTES,
    content_types: tuple[str, ...] | list[str] | None = None,
) -> None:
    """Register an upload handler for ``service``/``kind`` under a domain.

    The handler is called as ``handler(cfg, user, params, filename, content_type,
    size, chunks)`` where ``chunks`` is an async iterator over the spooled body
    and ``size`` its total length. It must return a JSON-serialisable dict.
    ``content_types`` is an allow-list of exact types or ``type/*`` ranges;
    ``None`` accepts any well-formed media type.
    """
    _check_name(service, "service")
    _check_name(kind, "kind")
    _check_domain(domain)
    if not callable(handler):
        raise ValueError("Transfer upload handler must be callable")
    if not isinstance(max_bytes, int) or max_bytes <= 0:
        raise ValueError("Transfer max_bytes must be a positive integer")
    patterns: tuple[str, ...] | None = None
    if content_types is not None:
        patterns = tuple(str(item).lower() for item in content_types)
        if not patterns or any(not _CONTENT_TYPE_PATTERN.fullmatch(item) for item in patterns):
            raise ValueError("Transfer content_types must be exact types or type/* ranges")
    _UPLOADS[(service, kind)] = UploadRegistration(
        service=service, kind=kind, domain=domain, max_bytes=max_bytes,
        content_types=patterns, handler=handler,
    )


def register_download(service: str, kind: str, handler: DownloadHandler, *, domain: str) -> None:
    """Register a download handler for ``service``/``kind`` under a domain.

    The handler is called as ``handler(cfg, user, params)`` and must return a
    :class:`DownloadResponse` whose chunks stream to the client.
    """
    _check_name(service, "service")
    _check_name(kind, "kind")
    _check_domain(domain)
    if not callable(handler):
        raise ValueError("Transfer download handler must be callable")
    _DOWNLOADS[(service, kind)] = DownloadRegistration(
        service=service, kind=kind, domain=domain, handler=handler,
    )


def unregister(service: str, kind: str) -> None:
    """Remove both registrations for ``service``/``kind`` (test isolation)."""
    _UPLOADS.pop((service, kind), None)
    _DOWNLOADS.pop((service, kind), None)


def clear() -> None:
    """Remove every registration (test isolation)."""
    _UPLOADS.clear()
    _DOWNLOADS.clear()


def get_upload(service: str, kind: str) -> UploadRegistration | None:
    return _UPLOADS.get((service, kind))


def get_download(service: str, kind: str) -> DownloadRegistration | None:
    return _DOWNLOADS.get((service, kind))


def transfer_info(service: str, kind: str, params_doc: dict[str, str] | None = None) -> str:
    """Build the JSON response for a discoverable ``*_transfer_info_get`` tool.

    Returns the endpoint, method, required params, limits and the CLI usage so
    clients move bytes over the raw routes instead of model messages.
    """
    _check_name(service, "service")
    _check_name(kind, "kind")
    upload = _UPLOADS.get((service, kind))
    download = _DOWNLOADS.get((service, kind))
    if upload is None and download is None:
        raise ValueError(f"No transfer registered for service {service!r} kind {kind!r}.")
    domain = (upload or download).domain
    params = {str(name): str(text) for name, text in (params_doc or {}).items()}
    cli_usage = (
        f"ilnmors-mcp-file --url <MCP-origin> upload --service {service} --kind {kind} "
        f"--domain {domain} [--param name=value] <local-file>, or download --service {service} "
        f"--kind {kind} --domain {domain} [--param name=value] <local-file>"
    )
    info: dict[str, Any] = {
        "endpoint": f"/mcp/{domain}/transfer/{service}/{kind}",
        "authentication": "same Bearer key and identity as this MCP connection",
        "required_params": sorted(params),
        "params": params,
        "download": {"method": "GET", "available": download is not None},
        "upload": {"method": "PUT", "available": upload is not None, "body": "raw bytes",
                   "filename": "filename query param or X-File-Name header (optional)"},
        "agent_client": cli_usage,
    }
    if upload is not None:
        info["upload"]["max_upload_bytes"] = upload.max_bytes
        info["upload"]["content_types"] = list(upload.content_types or ("any well-formed media type",))
    return json.dumps(info, ensure_ascii=False, sort_keys=True)


def _safe_filename(raw: str | None) -> str | None:
    """Reduce a caller-supplied filename to a safe single component."""
    if not raw:
        return None
    try:
        decoded = unquote(raw)
    except (ValueError, UnicodeError):
        return None
    decoded = decoded.replace("\\", "/").rsplit("/", 1)[-1]
    cleaned = "".join(ch for ch in decoded if ord(ch) >= 0x20 and ch != "\x7f").strip().lstrip(".")
    return cleaned[:255] or None


def _filename_of(request: Request) -> str | None:
    header = request.headers.get("x-file-name")
    if header is None:
        header = request.query_params.get("filename")
    return _safe_filename(header)


def _type_allowed(media: str, patterns: tuple[str, ...]) -> bool:
    for pattern in patterns:
        regex = re.escape(pattern).replace(r"\*", "[^/]+")
        if re.fullmatch(regex, media):
            return True
    return False


def _error(error: str, status: int) -> JSONResponse:
    return JSONResponse({"ok": False, "error": error}, status_code=status)


def _clean_header(value: Any) -> str | None:
    text = str(value).strip()
    if not text or any(ord(ch) < 0x20 or ch == "\x7f" for ch in text):
        return None
    return text


def _handler_response(result: Any) -> dict[str, Any] | None:
    """Accept a handler result that is a JSON-serialisable dict."""
    if not isinstance(result, dict):
        return None
    try:
        json.dumps(result)
    except (TypeError, ValueError):
        return None
    payload = dict(result)
    payload.setdefault("ok", True)
    return payload


async def _handle_upload(cfg: AppConfig, reg: UploadRegistration, user: RequestUser,
                         params: dict[str, str], filename: str | None, request: Request) -> Response:
    mime = request.headers.get("content-type", "application/octet-stream")
    media = mime.split(";", 1)[0].strip().lower()
    if not _MIME.fullmatch(media):
        return _error("invalid_content_type", 400)
    if reg.content_types is not None and not _type_allowed(media, reg.content_types):
        return _error("unsupported_media_type", 415)
    declared = request.headers.get("content-length")
    if declared is not None and (not declared.isdigit() or int(declared) > reg.max_bytes):
        # Rejected on the declared header before reading any body bytes.
        return _error("invalid_or_excessive_length", 413)
    spool = tempfile.SpooledTemporaryFile(max_size=1024 * 1024, mode="w+b")
    try:
        length = 0
        async for chunk in request.stream():
            length += len(chunk)
            if length > reg.max_bytes:
                # Abort mid-stream instead of buffering the excess.
                return _error("payload_too_large", 413)
            spool.write(chunk)
        if declared is not None and length != int(declared):
            return _error("length_mismatch", 400)
        spool.seek(0)

        async def chunks() -> AsyncIterator[bytes]:
            while chunk := spool.read(_CHUNK):
                yield chunk

        try:
            result = await reg.handler(cfg, user, params, filename, media, length, chunks())
        except PermissionDeniedError:
            return _error("forbidden", 403)
        except ValueError:
            return _error("invalid_params", 400)
        except (httpx.HTTPError, OSError):
            return _error("transfer_failed", 502)
        payload = _handler_response(result)
        if payload is None:
            return _error("transfer_failed", 502)
        return JSONResponse(payload, status_code=200)
    finally:
        spool.close()


async def _handle_download(cfg: AppConfig, reg: DownloadRegistration, user: RequestUser,
                           params: dict[str, str]) -> Response:
    try:
        result = await reg.handler(cfg, user, params)
    except PermissionDeniedError:
        return _error("forbidden", 403)
    except ValueError:
        return _error("invalid_params", 400)
    except (httpx.HTTPError, OSError):
        return _error("transfer_failed", 502)
    status = getattr(result, "status", None)
    if not isinstance(status, int) or status not in (200, 206):
        reported = status if isinstance(status, int) and 400 <= status <= 599 else 502
        return JSONResponse({"ok": False, "error": "download_failed", "status": reported}, status_code=reported)
    chunks = getattr(result, "chunks", None)
    if chunks is None or not hasattr(chunks, "__aiter__"):
        return _error("transfer_failed", 502)
    media = getattr(result, "content_type", None)
    if not isinstance(media, str) or not _MIME.fullmatch(media):
        media = "application/octet-stream"
    outgoing = {"Cache-Control": "no-store", "X-Content-Type-Options": "nosniff", "Content-Type": media}
    length = getattr(result, "content_length", None)
    if isinstance(length, int) and length >= 0:
        outgoing["Content-Length"] = str(length)
    name = _safe_filename(getattr(result, "filename", None))
    if name:
        outgoing["Content-Disposition"] = "attachment; filename*=UTF-8''" + quote(name, safe="")
    else:
        outgoing["Content-Disposition"] = "attachment"
    extra = getattr(result, "headers", None)
    if isinstance(extra, dict):
        for key, value in extra.items():
            clean = _clean_header(value)
            if isinstance(key, str) and key.lower() in _DOWNLOAD_HEADERS and clean:
                outgoing[key] = clean
    return StreamingResponse(chunks, status_code=status, headers=outgoing)


async def _handle_transfer(cfg: AppConfig, request: Request) -> Response:
    user = get_current_user()
    domain = request.path_params["domain"]
    service = request.path_params["service"]
    kind = request.path_params["kind"]
    forwarded = (request.headers.get("x-openwebui-user-email") or "").strip().lower()
    if user.auth_via == "api-key-personal" and forwarded and forwarded != user.email:
        # Refuse companion transfers into a different personal key owner's storage.
        return _error("identity_mismatch", 403)
    required = "write" if request.method == "PUT" else "read"
    if domain not in user.domains or (required not in user.scopes and "write" not in user.scopes):
        return _error("forbidden", 403)
    if request.method == "PUT":
        reg: UploadRegistration | DownloadRegistration | None = _UPLOADS.get((service, kind))
    else:
        reg = _DOWNLOADS.get((service, kind))
    if reg is None or reg.domain != domain:
        return _error("not_found", 404)
    params = {key: value for key, value in request.query_params.items()}
    if request.method == "PUT":
        return await _handle_upload(cfg, reg, user, params, _filename_of(request), request)
    return await _handle_download(cfg, reg, user, params)


def routes(cfg: AppConfig) -> list[Route]:
    """One generic transfer route serving every registered service and kind."""

    async def transfer(request: Request) -> Response:
        return await _handle_transfer(cfg, request)

    return [
        Route("/mcp/{domain}/transfer/{service}/{kind}", transfer, methods=["GET", "PUT"]),
    ]
