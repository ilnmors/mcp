"""Stream files to and from the internal OxiCloud MCP byte-transfer endpoint."""
from __future__ import annotations

import argparse
import hashlib
import ipaddress
import json
import mimetypes
import os
import posixpath
import re
import stat
import sys
import tempfile
from pathlib import Path
from urllib.parse import quote, unquote, urlsplit, urlunsplit

import httpx


_KEY_ENV = "ILNMORS_MCP_ACCESS_KEY"
_EMAIL_ENV = "ILNMORS_MCP_USER_EMAIL"
_ROLE_ENV = "ILNMORS_MCP_USER_ROLE"
_CHUNK_SIZE = 64 * 1024
_STRONG_ETAG = re.compile(r'"[^"\r\n]+"')


class TransferError(Exception):
    """Safe-to-print CLI error; never contains a URL, response body, or credential."""


def _remote_path(value: str) -> str:
    if not isinstance(value, str) or not value.strip():
        raise TransferError("Invalid remote path.")
    path = value.strip()
    if (len(path) > 2048 or "\r" in path or "\n" in path or "\x00" in path
            or "://" in path or path.startswith("//") or "?" in path or "#" in path or "\\" in path
            or re.search(r"%(?:2f|5c)", path, re.IGNORECASE)):
        raise TransferError("Invalid remote path.")
    decoded = path
    for _ in range(5):
        next_path = unquote(decoded)
        if next_path == decoded:
            break
        decoded = next_path
    else:
        if unquote(decoded) != decoded:
            raise TransferError("Invalid remote path.")
    if ("://" in decoded or decoded.startswith("//") or "?" in decoded or "#" in decoded
            or "\\" in decoded or any(ord(char) < 0x20 or ord(char) == 0x7f for char in decoded)):
        raise TransferError("Invalid remote path.")
    raw_parts = decoded.lstrip("/").split("/")
    if not raw_parts or any(part in ("", ".", "..") for part in raw_parts):
        raise TransferError("Invalid remote path.")
    normalized = posixpath.normpath("/".join(raw_parts))
    if normalized in ("", ".", "..") or normalized.startswith("../") or normalized.startswith("/"):
        raise TransferError("Invalid remote path.")
    return normalized


def _endpoint(base_url: str, remote_path: str) -> str:
    try:
        parts = urlsplit(base_url)
        if (parts.scheme not in ("http", "https") or not parts.hostname or parts.username is not None
                or parts.password is not None or parts.query or parts.fragment):
            raise ValueError
        # Plain HTTP is accepted only for an explicitly named local/internal endpoint.
        host = parts.hostname.lower().rstrip(".")
        try:
            loopback = ipaddress.ip_address(host).is_loopback
        except ValueError:
            loopback = False
        loopback_or_internal = loopback or (
            host == "localhost" or host.endswith(".localhost") or host == "host.containers.internal"
            or host.endswith(".internal")
        )
        if parts.scheme == "http" and not loopback_or_internal:
            raise ValueError
        netloc = parts.netloc
        if not netloc:
            raise ValueError
        path = parts.path.rstrip("/")
        if path.endswith("/mcp/pim"):
            path = path[:-len("/mcp/pim")]
        endpoint_path = path + "/mcp/pim/files/" + quote(_remote_path(remote_path), safe="/")
        return urlunsplit((parts.scheme, netloc, endpoint_path, "", ""))
    except (ValueError, TypeError):
        raise TransferError("Invalid MCP base URL; use HTTPS or a local/internal HTTP URL without credentials, query, or fragment.") from None


def _credentials(key: str | None, email: str | None, role: str | None) -> dict[str, str]:
    access_key = key if key is not None else os.environ.get(_KEY_ENV, "")
    access_key = access_key.strip()
    if not access_key or any(ch in access_key for ch in "\r\n"):
        raise TransferError(f"Set {_KEY_ENV} or provide --key-file.")
    headers = {"Authorization": f"Bearer {access_key}"}
    forwarded_email = email if email is not None else os.environ.get(_EMAIL_ENV)
    forwarded_role = role if role is not None else os.environ.get(_ROLE_ENV)
    for name, value in (("X-OpenWebUI-User-Email", forwarded_email), ("X-OpenWebUI-User-Role", forwarded_role)):
        if value is not None:
            if len(value) > 320 or any(ch in value for ch in "\r\n"):
                raise TransferError("Invalid forwarded identity header.")
            headers[name] = value
    return headers


def _read_key_file(path: str | os.PathLike[str] | None) -> str | None:
    if path is None:
        return None
    try:
        nofollow = getattr(os, "O_NOFOLLOW", 0)
        if not nofollow:
            raise TransferError("This platform cannot securely open key files.")
        fd = os.open(path, os.O_RDONLY | nofollow)
        try:
            info = os.fstat(fd)
            if not stat.S_ISREG(info.st_mode) or stat.S_IMODE(info.st_mode) != 0o600:
                raise TransferError("Key file must be a regular file with mode 0600.")
            with os.fdopen(fd, "r", encoding="utf-8") as stream:
                fd = -1
                key = stream.read(4097)
        finally:
            if fd >= 0:
                os.close(fd)
        if len(key) > 4096:
            raise TransferError("Key file is too large.")
        return key
    except TransferError:
        raise
    except (OSError, UnicodeError):
        raise TransferError("Unable to read key file.") from None


def upload_file(
    base_url: str, remote_path: str, local_path: str | os.PathLike[str], *, key: str | None = None,
    key_file: str | os.PathLike[str] | None = None, etag: str | None = None,
    email: str | None = None, role: str | None = None, client_factory=httpx.Client,
) -> dict:
    endpoint = _endpoint(base_url, remote_path)
    if etag is not None and not _STRONG_ETAG.fullmatch(etag):
        raise TransferError("A current strong ETag is required for replacement.")
    try:
        source = open(local_path, "rb")
    except OSError:
        raise TransferError("Unable to open local file.") from None
    with source:
        info = os.fstat(source.fileno())
        if not stat.S_ISREG(info.st_mode):
            raise TransferError("Local upload source must be a regular file.")
        size = info.st_size
        digest = hashlib.sha256()
        while chunk := source.read(_CHUNK_SIZE):
            digest.update(chunk)
        source.seek(0)
        mime = mimetypes.guess_type(os.fspath(local_path))[0] or "application/octet-stream"
        headers = _credentials(_read_key_file(key_file) if key_file is not None else key, email, role)
        headers.update({
            "Content-Type": mime,
            "Content-Length": str(size),
            "If-Match" if etag is not None else "If-None-Match": etag if etag is not None else "*",
        })
        sent_digest = hashlib.sha256()
        sent_bytes = 0

        def body_chunks():
            nonlocal sent_bytes
            while chunk := source.read(_CHUNK_SIZE):
                sent_bytes += len(chunk)
                sent_digest.update(chunk)
                yield chunk

        try:
            with client_factory(timeout=60.0, follow_redirects=False) as client:
                response = client.put(endpoint, headers=headers, content=body_chunks())
        except (httpx.HTTPError, OSError):
            raise TransferError("Upload failed while connecting or transferring.") from None
        if response.status_code not in (200, 201):
            raise TransferError(f"Upload failed (HTTP {response.status_code}).")
        if sent_bytes != size or sent_digest.hexdigest() != digest.hexdigest():
            raise TransferError("Local file changed during upload; server response was not accepted.")
        try:
            if len(response.content) > 4096:
                raise ValueError
            response_data = response.json()
            if (not isinstance(response_data, dict) or response_data.get("ok") is not True
                    or response_data.get("bytes") != size or response_data.get("sha256") != digest.hexdigest()
                    or (response_data.get("etag") is not None and not isinstance(response_data.get("etag"), str))):
                raise ValueError
        except (ValueError, json.JSONDecodeError):
            raise TransferError("Upload response did not match the transferred file.") from None
        return {
            "operation": "upload", "path": "/" + _remote_path(remote_path), "bytes": size,
            "sha256": digest.hexdigest(), "etag": response_data.get("etag"),
        }


def download_file(
    base_url: str, remote_path: str, local_path: str | os.PathLike[str], *, key: str | None = None,
    key_file: str | os.PathLike[str] | None = None, overwrite: bool = False,
    email: str | None = None, role: str | None = None, client_factory=httpx.Client,
) -> dict:
    endpoint = _endpoint(base_url, remote_path)
    target = Path(local_path)
    parent = target.parent
    if not parent.is_dir():
        raise TransferError("Local destination directory does not exist.")
    headers = _credentials(_read_key_file(key_file) if key_file is not None else key, email, role)
    headers["Accept-Encoding"] = "identity"
    fd = -1
    temp_path = None
    digest = hashlib.sha256()
    total = 0
    try:
        fd, temp_name = tempfile.mkstemp(prefix=".mcp-download-", dir=parent)
        temp_path = Path(temp_name)
        with os.fdopen(fd, "wb") as output:
            fd = -1
            try:
                with client_factory(timeout=60.0, follow_redirects=False) as client:
                    with client.stream("GET", endpoint, headers=headers) as response:
                        if response.status_code != 200:
                            raise TransferError(f"Download failed (HTTP {response.status_code}).")
                        if response.headers.get("content-encoding", "identity").lower() != "identity":
                            raise TransferError("Download response was unexpectedly encoded.")
                        expected = response.headers.get("content-length")
                        if expected is not None and (not expected.isdigit()):
                            raise TransferError("Download returned an invalid length.")
                        etag = response.headers.get("etag")
                        for chunk in response.iter_raw(_CHUNK_SIZE):
                            if chunk:
                                output.write(chunk)
                                digest.update(chunk)
                                total += len(chunk)
                        output.flush()
                        os.fsync(output.fileno())
                        if expected is not None and total != int(expected):
                            raise TransferError("Download length did not match the server response.")
            except TransferError:
                raise
            except (httpx.HTTPError, OSError):
                raise TransferError("Download failed while connecting or transferring.") from None
        if overwrite:
            os.replace(temp_path, target)
        else:
            # A hard link publishes atomically and fails if another process created the target.
            os.link(temp_path, target)
            temp_path.unlink()
        temp_path = None
        return {
            "operation": "download", "path": "/" + _remote_path(remote_path),
            "local_path": os.fspath(target), "bytes": total, "sha256": digest.hexdigest(), "etag": etag,
        }
    except FileExistsError:
        raise TransferError("Local destination already exists; use --overwrite to replace it.") from None
    except TransferError:
        raise
    except OSError:
        raise TransferError("Unable to publish the downloaded file.") from None
    finally:
        if fd >= 0:
            os.close(fd)
        if temp_path is not None:
            try:
                temp_path.unlink()
            except OSError:
                pass


def _parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description="Stream files to or from the internal OxiCloud MCP endpoint.")
    parser.add_argument("--url", required=True, help="MCP base URL, optionally ending in /mcp/pim")
    parser.add_argument("--key-file", help="Access key file; must have mode 0600 (or use ILNMORS_MCP_ACCESS_KEY)")
    subparsers = parser.add_subparsers(dest="command", required=True)
    upload = subparsers.add_parser("upload", help="Upload a local file")
    upload.add_argument("local_file")
    upload.add_argument("remote_path")
    upload.add_argument("--etag", help="Current strong ETag; required to replace an existing remote file")
    download = subparsers.add_parser("download", help="Download a remote file")
    download.add_argument("remote_path")
    download.add_argument("local_file")
    download.add_argument("--overwrite", action="store_true", help="Atomically replace an existing local file")
    return parser


def main(argv: list[str] | None = None) -> int:
    args = _parser().parse_args(argv)
    try:
        key = _read_key_file(args.key_file) if args.key_file else None
        if args.command == "upload":
            result = upload_file(args.url, args.remote_path, args.local_file, key=key)
        else:
            result = download_file(args.url, args.remote_path, args.local_file, key=key, overwrite=args.overwrite)
        print(json.dumps(result, ensure_ascii=False, sort_keys=True))
        return 0
    except TransferError as exc:
        print(f"Error: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
