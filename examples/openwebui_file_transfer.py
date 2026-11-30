"""
title: OxiCloud Attached File Transfer
author: il
version: 0.1.0
description: Stream authorized chat attachments to OxiCloud and save downloads as OpenWebUI files.
requirements: httpx,pydantic

Install this source as an administrator-managed OpenWebUI Workspace Tool.
Reuse an accessible matching PIM bearer connection or configure an explicit
revocable MCP bridge key with pim read/write scopes. The raw gateway must reject
a personal key when its owner differs from the forwarded OpenWebUI identity. This companion
uses OpenWebUI v0.13.5's file APIs; it never accepts a local filesystem path.
"""
import asyncio
import hashlib
import json
import os
import re
import tempfile
from pathlib import Path
from typing import Any
from urllib.parse import quote, unquote, urlsplit

import httpx
from pydantic import BaseModel, Field, SecretStr
from starlette.datastructures import Headers, UploadFile

_CHUNK = 65536
_MIME = re.compile(r"[A-Za-z0-9!#$&^_.+-]+/[A-Za-z0-9!#$&^_.+-]+")


class _TransferError(ValueError):
    pass


class Tools:
    class Valves(BaseModel):
        MCP_BASE_URL: str = Field(default_factory=lambda: os.getenv("ILNMORS_MCP_BASE_URL", ""), description="Administrator-configured internal MCP origin, e.g. http://mcp:8090")
        MCP_BRIDGE_KEY: SecretStr = Field(default_factory=lambda: SecretStr(os.getenv("ILNMORS_MCP_BRIDGE_KEY", "")), description="Revocable bridge key with pim read/write scopes; never a personal user key")
        MAX_TRANSFER_BYTES: int = Field(default=512 * 1024 * 1024, ge=1, le=512 * 1024 * 1024)
        HTTP_TIMEOUT_SECONDS: float = Field(default=300, gt=0, le=3600)

    def __init__(self):
        self.valves = self.Valves()

    def _endpoint(self, path: str) -> tuple[str, str]:
        base = self.valves.MCP_BASE_URL.rstrip("/")
        parsed = urlsplit(base)
        try:
            parsed.port
        except ValueError as exc:
            raise _TransferError("Invalid administrator MCP base URL.") from exc
        if parsed.scheme not in ("http", "https") or not parsed.hostname or parsed.username is not None or parsed.password is not None or parsed.query or parsed.fragment or any(ord(c) <= 32 or ord(c) == 127 for c in base):
            raise _TransferError("Configure an HTTP(S) MCP base URL without credentials, query, or fragment.")
        rel = path.strip().lstrip("/")
        for _ in range(5):
            decoded = unquote(rel)
            if decoded == rel:
                break
            rel = decoded
        if not rel or any(part in ("", ".", "..") for part in rel.split("/")) or any(c in rel for c in ("\\", "?", "#")) or "://" in rel or any(ord(c) < 32 or ord(c) == 127 for c in rel):
            raise _TransferError("Use an OxiCloud file path without traversal, URLs, or control characters.")
        return base + "/mcp/pim/files/" + quote(rel, safe="/"), rel

    async def _identity(self, injected: dict | None):
        from open_webui.models.users import Users

        user_id = (injected or {}).get("id")
        if not isinstance(user_id, str) or not user_id:
            raise _TransferError("An authenticated OpenWebUI user is required.")
        user = await Users.get_user_by_id(user_id)
        if user is None or not user.email or user.role not in ("user", "admin"):
            raise _TransferError("An active authenticated OpenWebUI user is required.")
        return user

    async def _headers(self, user, request=None) -> dict[str, str]:
        key = self.valves.MCP_BRIDGE_KEY.get_secret_value().strip()
        if not key and request is not None:
            from open_webui.models.config import Config
            from open_webui.utils.access_control import has_connection_access
            from open_webui.utils.tools import build_tool_server_headers

            wanted = self.valves.MCP_BASE_URL.rstrip("/") + "/mcp/pim"
            for connection in await Config.get("tool_server.connections", []):
                if not isinstance(connection, dict) or connection.get("type") != "mcp" or str(connection.get("url", "")).rstrip("/") != wanted:
                    continue
                if not (connection.get("config") or {}).get("enable") or connection.get("auth_type", "bearer") != "bearer":
                    continue
                if not await has_connection_access(user, connection):
                    continue
                existing, _ = await build_tool_server_headers(connection, request, user)
                authorization = next((v for k, v in existing.items() if k.lower() == "authorization"), "")
                if isinstance(authorization, str) and authorization.startswith("Bearer "):
                    key = authorization[7:].strip()
                    break
        if not key or any(ord(c) <= 32 or ord(c) > 126 for c in key):
            raise _TransferError("Configure the administrator MCP bridge key or an accessible matching PIM bearer connection.")
        if any(ord(c) < 32 or ord(c) > 126 for c in user.email):
            raise _TransferError("The authenticated user email cannot be forwarded.")
        return {"Authorization": "Bearer " + key, "X-OpenWebUI-User-Email": user.email,
                "X-OpenWebUI-User-Role": user.role, "Accept-Encoding": "identity"}

    def _client(self):
        return httpx.AsyncClient(follow_redirects=False, timeout=self.valves.HTTP_TIMEOUT_SECONDS)

    async def upload_attachment_to_oxicloud(self, attachment_id: str, path: str, etag: str = "", __files__: list | None = None, __user__: dict | None = None, __request__: Any = None) -> str:
        """Upload an actual attached file to OxiCloud without sending its bytes to the model.

        attachment_id must come from the current chat's attachments. path is the
        destination in OxiCloud. Omit etag to create; provide the exact current
        strong quoted ETag only when replacing an existing file was requested.
        """
        try:
            allowed = set()
            for item in __files__ or []:
                if isinstance(item, dict):
                    candidate = item.get("id") or (item.get("file", {}).get("id") if isinstance(item.get("file"), dict) else None)
                    if isinstance(candidate, str):
                        allowed.add(candidate)
            if attachment_id not in allowed:
                raise _TransferError("Select a file ID from the current chat's attachments.")
            user = await self._identity(__user__)
            from open_webui.models.files import Files
            from open_webui.storage.provider import Storage
            from open_webui.utils.access_control.files import has_access_to_file

            file = await Files.get_file_by_id(attachment_id)
            if file is None or not (file.user_id == user.id or user.role == "admin" or await has_access_to_file(attachment_id, "read", user)):
                raise _TransferError("The attachment is unavailable or access is denied.")
            if not file.path:
                raise _TransferError("The attachment's original bytes are unavailable.")
            endpoint, rel = self._endpoint(path)
            headers = await self._headers(user, __request__)
            if etag:
                if not re.fullmatch(r'"[\x21\x23-\x7e]*"', etag):
                    raise _TransferError("Replacement requires a specific strong quoted ETag.")
                headers["If-Match"] = etag
            else:
                headers["If-None-Match"] = "*"
            mime = str((file.meta or {}).get("content_type") or "application/octet-stream")
            if not _MIME.fullmatch(mime):
                raise _TransferError("The attachment has an unsupported content type.")
            headers["Content-Type"] = mime
            local = await asyncio.to_thread(Storage.get_file, file.path)
            with await asyncio.to_thread(open, local, "rb") as source:
                length = (await asyncio.to_thread(os.fstat, source.fileno())).st_size
                if length > self.valves.MAX_TRANSFER_BYTES:
                    raise _TransferError("The attachment exceeds the configured transfer limit.")
                headers["Content-Length"] = str(length)
                digest, sent = hashlib.sha256(), 0
                async def chunks():
                    nonlocal sent
                    while chunk := await asyncio.to_thread(source.read, _CHUNK):
                        sent += len(chunk)
                        if sent > self.valves.MAX_TRANSFER_BYTES:
                            raise _TransferError("The attachment exceeds the configured transfer limit.")
                        digest.update(chunk)
                        yield chunk
                async with self._client() as client:
                    async with client.stream("PUT", endpoint, headers=headers, content=chunks()) as response:
                        if response.status_code not in (200, 201):
                            raise _TransferError(f"Upload failed (HTTP {response.status_code}).")
                        body = bytearray()
                        async for chunk in response.aiter_bytes():
                            body.extend(chunk)
                            if len(body) > 65536:
                                raise _TransferError("The transfer endpoint returned excessive metadata.")
                        result = json.loads(body)
            if not isinstance(result, dict) or not result.get("ok") or result.get("bytes") != sent or result.get("sha256") != digest.hexdigest():
                raise _TransferError("The transfer endpoint returned inconsistent upload metadata.")
            return json.dumps({"ok": True, "path": "/" + rel, "bytes": sent, "sha256": digest.hexdigest(), "etag": result.get("etag")})
        except _TransferError as exc:
            return json.dumps({"ok": False, "error": str(exc)})
        except Exception:
            return json.dumps({"ok": False, "error": "Attachment upload failed; no file bytes or credentials are included in this response."})

    async def download_oxicloud_file(self, path: str, __user__: dict | None = None, __request__: Any = None, __event_emitter__: Any = None) -> str:
        """Download an OxiCloud file into OpenWebUI and return an actual file attachment link.

        The model receives file metadata and a download link, never file bytes.
        """
        try:
            if __request__ is None:
                raise _TransferError("The OpenWebUI request context is required to save a download.")
            user = await self._identity(__user__)
            endpoint, rel = self._endpoint(path)
            headers = await self._headers(user, __request__)
            from open_webui.routers.files import upload_file_handler

            with tempfile.TemporaryFile(mode="w+b") as temporary:
                digest, received = hashlib.sha256(), 0
                async with self._client() as client:
                    async with client.stream("GET", endpoint, headers=headers) as response:
                        if response.status_code != 200:
                            raise _TransferError(f"Download failed (HTTP {response.status_code}).")
                        declared = response.headers.get("content-length")
                        if declared is not None and (not declared.isdigit() or int(declared) > self.valves.MAX_TRANSFER_BYTES):
                            raise _TransferError("The download exceeds the configured transfer limit.")
                        mime = response.headers.get("content-type", "application/octet-stream").split(";", 1)[0]
                        if not _MIME.fullmatch(mime):
                            mime = "application/octet-stream"
                        async for chunk in response.aiter_bytes():
                            received += len(chunk)
                            if received > self.valves.MAX_TRANSFER_BYTES:
                                raise _TransferError("The download exceeds the configured transfer limit.")
                            digest.update(chunk)
                            await asyncio.to_thread(temporary.write, chunk)
                        if declared is not None and received != int(declared):
                            raise _TransferError("The download ended with an unexpected byte count.")
                await asyncio.to_thread(temporary.seek, 0)
                file = UploadFile(temporary, filename=Path(rel).name, size=received, headers=Headers({"content-type": mime}))
                saved = await upload_file_handler(request=__request__, file=file, metadata=None, process=False,
                    process_in_background=False, user=user, background_tasks=None, db=None)
            saved_id = saved.get("id") if isinstance(saved, dict) else getattr(saved, "id", None)
            if not isinstance(saved_id, str) or not saved_id:
                raise _TransferError("OpenWebUI did not return a saved file ID.")
            url = "/api/v1/files/" + quote(saved_id, safe="") + "/content?attachment=true"
            metadata = {"type": "file", "id": saved_id, "name": Path(rel).name, "url": url}
            if __event_emitter__ is not None:
                try:
                    await __event_emitter__({"type": "files", "data": {"files": [metadata]}})
                except Exception:
                    pass  # The saved file remains reachable through the returned link.
            return json.dumps({"ok": True, "file_id": saved_id, "filename": Path(rel).name, "download_url": url,
                "bytes": received, "sha256": digest.hexdigest()})
        except _TransferError as exc:
            return json.dumps({"ok": False, "error": str(exc)})
        except Exception:
            return json.dumps({"ok": False, "error": "File download failed; no file bytes or credentials are included in this response."})
