"""Authenticated byte transport outside model messages (internal listener only)."""
from __future__ import annotations

import hashlib
import json
import re
import tempfile
from urllib.parse import quote

import httpx
from mcp.types import ToolAnnotations
from starlette.background import BackgroundTask
from starlette.requests import Request
from starlette.responses import JSONResponse, StreamingResponse
from starlette.routing import Route

from .config import AppConfig
from .context import PermissionDeniedError, get_current_user
from .http_client import make_async_client
from .services.oxicloud import _get_user_auth, _strict_rel_path, is_enabled

DEFAULT_MAX_BYTES = 512 * 1024 * 1024
_MIME = re.compile(r"[a-zA-Z0-9!#$&^_.+-]+/[a-zA-Z0-9!#$&^_.+-]+")


def register(mcp, cfg: AppConfig) -> None:
    if not is_enabled(cfg):
        return

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def oxicloud_file_transfer_info_get(path: str) -> str:
        """Get authenticated raw upload/download endpoints for a file. Clients transfer bytes outside model context; never paste file base64 into a chat. Open WebUI attachments need the companion file-transfer toolkit."""
        rel = _strict_rel_path(path)
        await _get_user_auth(cfg)
        endpoint = "/mcp/pim/files/" + quote(rel, safe="/")
        return json.dumps({"path": "/" + rel, "endpoint": endpoint,
            "authentication": "same Bearer key and identity as this MCP connection",
            "openwebui_companion": {"toolkit": "homelab_file_transfer", "upload": "upload_attachment_to_oxicloud", "download": "download_oxicloud_file"},
            "agent_client": "ilnmors-mcp-file --url <MCP-origin> upload <local-file> <remote-path>, or download <remote-path> <local-file>",
            "download": {"method": "GET", "optional_headers": ["Range", "If-Match"]},
            "upload": {"method": "PUT", "body": "raw bytes", "content_type": "file MIME type",
                       "required_condition": "If-None-Match: * to create, or current If-Match ETag to replace"},
            "max_upload_bytes": int(cfg.service_cfg("oxicloud").get("transfer_max_bytes", DEFAULT_MAX_BYTES))})


def routes(cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> list[Route]:
    if not is_enabled(cfg):
        return []
    scfg = cfg.service_cfg("oxicloud")
    max_bytes = int(scfg.get("transfer_max_bytes", DEFAULT_MAX_BYTES))

    async def transfer(request: Request):
        user = get_current_user()
        forwarded = (request.headers.get("x-openwebui-user-email") or "").strip().lower()
        if user.auth_via == "api-key-personal" and forwarded and forwarded != user.email:
            # Refuse companion transfers into a different personal key owner's drive.
            return JSONResponse({"ok": False, "error": "identity_mismatch"}, status_code=403)
        required = "write" if request.method == "PUT" else "read"
        if "pim" not in user.domains or (required not in user.scopes and "write" not in user.scopes):
            return JSONResponse({"ok": False, "error": "forbidden"}, status_code=403)
        try:
            rel = _strict_rel_path(request.path_params["path"])
            username, password = await _get_user_auth(cfg)
        except (ValueError, PermissionDeniedError):
            return JSONResponse({"ok": False, "error": "invalid_path_or_credentials"}, status_code=400)
        target = str(scfg.get("webdav_path", "/webdav")).rstrip("/") + "/" + quote(rel, safe="/")
        client = make_async_client(cfg.server, base_url=str(scfg["base_url"]),
                                   auth=(username, password), follow_redirects=False, transport=transport)
        if request.method == "PUT":
            try:
                match = request.headers.get("if-match", "")
                create = request.headers.get("if-none-match", "")
                if not ((create == "*" and not match) or (re.fullmatch(r'"[\x21\x23-\x7e]*"', match) and not create)):
                    return JSONResponse({"ok": False, "error": "precondition_required"}, status_code=428)
                mime = request.headers.get("content-type", "application/octet-stream")
                if not _MIME.fullmatch(mime):
                    return JSONResponse({"ok": False, "error": "invalid_content_type"}, status_code=400)
                declared = request.headers.get("content-length")
                if declared is not None and (not declared.isdigit() or int(declared) > max_bytes):
                    return JSONResponse({"ok": False, "error": "invalid_or_excessive_length"}, status_code=413)
                # Spool privately outside the backed-up workspace. Validate the
                # full body before making any backend mutation.
                with tempfile.SpooledTemporaryFile(max_size=1024 * 1024, mode="w+b") as spool:
                    length, digest = 0, hashlib.sha256()
                    async for chunk in request.stream():
                        length += len(chunk)
                        if length > max_bytes:
                            return JSONResponse({"ok": False, "error": "payload_too_large"}, status_code=413)
                        spool.write(chunk)
                        digest.update(chunk)
                    if declared is not None and length != int(declared):
                        return JSONResponse({"ok": False, "error": "length_mismatch"}, status_code=400)
                    spool.seek(0)
                    async def chunks():
                        while chunk := spool.read(65536):
                            yield chunk
                    headers = {"Content-Type": mime, "Content-Length": str(length)}
                    headers["If-Match" if match else "If-None-Match"] = match or "*"
                    response = await client.put(target, headers=headers, content=chunks())
                if response.status_code not in (200, 201, 204):
                    return JSONResponse({"ok": False, "error": "upstream_transfer_failed", "status": response.status_code},
                                        status_code=response.status_code if response.status_code in (401, 403, 404, 409, 412, 507) else 502)
                return JSONResponse({"ok": True, "path": "/" + rel, "bytes": length,
                                     "sha256": digest.hexdigest(), "etag": response.headers.get("etag")}, status_code=201 if create else 200)
            except (httpx.HTTPError, OSError):
                return JSONResponse({"ok": False, "error": "transfer_failed"}, status_code=502)
            finally:
                await client.aclose()
        headers = {}
        for name in ("range", "if-match"):
            value = request.headers.get(name)
            if value:
                headers[name] = value
        if "range" in headers and not re.fullmatch(r"bytes=\d+-\d*", headers["range"]):
            await client.aclose()
            return JSONResponse({"ok": False, "error": "invalid_range"}, status_code=400)
        try:
            response = await client.send(client.build_request("GET", target, headers=headers), stream=True)
            if response.status_code not in (200, 206):
                status = response.status_code
                await response.aclose()
                await client.aclose()
                return JSONResponse({"ok": False, "error": "upstream_transfer_failed", "status": status},
                                    status_code=status if status in (401, 403, 404, 412, 416) else 502)
        except httpx.HTTPError:
            await client.aclose()
            return JSONResponse({"ok": False, "error": "transfer_failed"}, status_code=502)
        async def close():
            await response.aclose()
            await client.aclose()
        async def content():
            try:
                iterator = response.aiter_bytes() if response.is_stream_consumed else response.aiter_raw()
                async for chunk in iterator:
                    yield chunk
            finally:
                await close()
        outgoing = {name: response.headers[name] for name in
                    ("content-length", "content-type", "content-range", "etag", "accept-ranges", "content-encoding") if name in response.headers}
        outgoing.update({"Cache-Control": "no-store", "X-Content-Type-Options": "nosniff",
                         "Content-Disposition": "attachment; filename*=UTF-8''" + quote(rel.rsplit("/", 1)[-1], safe="")})
        return StreamingResponse(content(), status_code=response.status_code, headers=outgoing,
                                 background=BackgroundTask(close))

    return [Route("/mcp/pim/files/{path:path}", transfer, methods=["GET", "PUT"])]
