"""Stream files to and from internal MCP byte-transfer endpoints.

Legacy OxiCloud paths (``upload``/``download`` with a remote path) and the
generic registered-kind commands (``upload --service S --kind K`` /
``download --service S --kind K``) share the same streaming client.
"""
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
from urllib.parse import quote, unquote, urlencode, urlsplit, urlunsplit

import httpx


_KEY_ENV = "ILNMORS_MCP_ACCESS_KEY"
_EMAIL_ENV = "ILNMORS_MCP_USER_EMAIL"
_ROLE_ENV = "ILNMORS_MCP_USER_ROLE"
_CHUNK_SIZE = 64 * 1024
_STRONG_ETAG = re.compile(r'"[^"\r\n]+"')
# Mirrors the registry's server-side name rules; the registry stays authoritative.
_NAME_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{0,63}$")
_KNOWN_DOMAINS = ("pim", "knowledge", "home", "ops")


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


def _origin(base_url: str) -> str:
    """Validate an MCP base URL and return scheme://netloc/path (any /mcp/pim suffix stripped)."""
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
        return urlunsplit((parts.scheme, netloc, path, "", ""))
    except (ValueError, TypeError):
        raise TransferError("Invalid MCP base URL; use HTTPS or a local/internal HTTP URL without credentials, query, or fragment.") from None


def _endpoint(base_url: str, remote_path: str) -> str:
    return _origin(base_url) + "/mcp/pim/files/" + quote(_remote_path(remote_path), safe="/")


def _transfer_endpoint(base_url: str, domain: str, service: str, kind: str, params) -> str:
    """Build /mcp/<domain>/transfer/<service>/<kind>[?params] for a registered kind."""
    for value, label in ((domain, "domain"), (service, "service"), (kind, "kind")):
        if not isinstance(value, str) or not _NAME_RE.fullmatch(value):
            raise TransferError(f"Invalid transfer {label} name.")
    endpoint = _origin(base_url) + f"/mcp/{domain}/transfer/{service}/{kind}"
    if params:
        query = urlencode(list(params))
        if len(query) > 8192:
            raise TransferError("Transfer parameters are too long.")
        endpoint += "?" + query
    return endpoint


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


def _upload_attempt(
    endpoint: str, local_path: str | os.PathLike[str], headers: dict[str, str], client_factory,
    *, etag: str | None = None,
) -> tuple[int, dict | None, int, str, bool]:
    """One full PUT of a local regular file, freshly opened.

    Returns ``(status, parsed response dict or None, size, sha256 hex, sent_matched_local)``;
    raises TransferError only for local-open and connection failures so callers can
    inspect the HTTP status (e.g. to probe domains).
    """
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
        request_headers = dict(headers)
        request_headers.update({
            "Content-Type": mimetypes.guess_type(os.fspath(local_path))[0] or "application/octet-stream",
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
                response = client.put(endpoint, headers=request_headers, content=body_chunks())
        except (httpx.HTTPError, OSError):
            raise TransferError("Upload failed while connecting or transferring.") from None
        try:
            if len(response.content) > 4096:
                raise ValueError
            response_data = response.json()
            if not isinstance(response_data, dict):
                raise ValueError
        except (ValueError, json.JSONDecodeError):
            response_data = None
        sent_ok = sent_bytes == size and sent_digest.hexdigest() == digest.hexdigest()
        return response.status_code, response_data, size, digest.hexdigest(), sent_ok


def upload_file(
    base_url: str, remote_path: str, local_path: str | os.PathLike[str], *, key: str | None = None,
    key_file: str | os.PathLike[str] | None = None, etag: str | None = None,
    email: str | None = None, role: str | None = None, client_factory=httpx.Client,
) -> dict:
    if etag is not None and not _STRONG_ETAG.fullmatch(etag):
        raise TransferError("A current strong ETag is required for replacement.")
    endpoint = _endpoint(base_url, remote_path)
    headers = _credentials(_read_key_file(key_file) if key_file is not None else key, email, role)
    status, response_data, size, digest, sent_ok = _upload_attempt(
        endpoint, local_path, headers, client_factory, etag=etag)
    if status not in (200, 201):
        raise TransferError(f"Upload failed (HTTP {status}).")
    if not sent_ok:
        raise TransferError("Local file changed during upload; server response was not accepted.")
    if (response_data is None or response_data.get("ok") is not True
            or response_data.get("bytes") != size or response_data.get("sha256") != digest
            or (response_data.get("etag") is not None and not isinstance(response_data.get("etag"), str))):
        raise TransferError("Upload response did not match the transferred file.")
    return {
        "operation": "upload", "path": "/" + _remote_path(remote_path), "bytes": size,
        "sha256": digest, "etag": response_data.get("etag"),
    }


def _download_to(
    endpoint: str, local_path: str | os.PathLike[str], *, headers: dict[str, str],
    client_factory, overwrite: bool,
) -> tuple[int, dict]:
    """Stream a GET response into a private temp file and publish it atomically.

    Returns ``(status, {"bytes", "sha256", "etag"})`` without raising for HTTP
    error statuses (so callers can probe domains); connect/stream/local failures
    raise TransferError and never publish the temp file.
    """
    target = Path(local_path)
    parent = target.parent
    if not parent.is_dir():
        raise TransferError("Local destination directory does not exist.")
    request_headers = dict(headers)
    request_headers["Accept-Encoding"] = "identity"
    fd = -1
    temp_path = None
    digest = hashlib.sha256()
    total = 0
    etag = None
    status = 0
    try:
        fd, temp_name = tempfile.mkstemp(prefix=".mcp-download-", dir=parent)
        temp_path = Path(temp_name)
        with os.fdopen(fd, "wb") as output:
            fd = -1
            try:
                with client_factory(timeout=60.0, follow_redirects=False) as client:
                    with client.stream("GET", endpoint, headers=request_headers) as response:
                        status = response.status_code
                        if status == 200:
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
        if status != 200:
            return status, {"bytes": 0, "sha256": hashlib.sha256().hexdigest(), "etag": None}
        if overwrite:
            os.replace(temp_path, target)
        else:
            # A hard link publishes atomically and fails if another process created the target.
            os.link(temp_path, target)
            temp_path.unlink()
        temp_path = None
        return status, {"bytes": total, "sha256": digest.hexdigest(), "etag": etag}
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


def download_file(
    base_url: str, remote_path: str, local_path: str | os.PathLike[str], *, key: str | None = None,
    key_file: str | os.PathLike[str] | None = None, overwrite: bool = False,
    email: str | None = None, role: str | None = None, client_factory=httpx.Client,
) -> dict:
    endpoint = _endpoint(base_url, remote_path)
    headers = _credentials(_read_key_file(key_file) if key_file is not None else key, email, role)
    status, stats = _download_to(endpoint, local_path, headers=headers,
                                 client_factory=client_factory, overwrite=overwrite)
    if status != 200:
        raise TransferError(f"Download failed (HTTP {status}).")
    return {
        "operation": "download", "path": "/" + _remote_path(remote_path),
        "local_path": os.fspath(Path(local_path)), **stats,
    }


def _parse_params(items: list[str]) -> tuple[tuple[str, str], ...]:
    params = []
    for item in items or ():
        name, sep, value = item.partition("=")
        name = name.strip()
        if not sep or not _NAME_RE.fullmatch(name) or len(value) > 2048:
            raise TransferError("Invalid --param; use name=value.")
        params.append((name, value))
    return tuple(params)


def upload_kind(
    base_url: str, service: str, kind: str, local_path: str | os.PathLike[str], *, domain: str | None = None,
    params: tuple[tuple[str, str], ...] | None = None, filename: str | None = None, key: str | None = None,
    key_file: str | os.PathLike[str] | None = None, email: str | None = None, role: str | None = None,
    client_factory=httpx.Client,
) -> dict:
    """Upload a local file through a registered transfer kind.

    Without ``domain`` the known domains are probed in order; a 404 (kind not
    registered there) moves on to the next, any other answer is final.
    """
    headers = _credentials(_read_key_file(key_file) if key_file is not None else key, email, role)
    name = filename if filename is not None else os.path.basename(os.fspath(local_path))
    if name:
        headers = {**headers, "X-File-Name": quote(name, safe="")}
    domains = (domain,) if domain else _KNOWN_DOMAINS
    status, parsed, size, digest, sent_ok = 0, None, 0, "", True
    target_domain = domains[-1]
    for index, target_domain in enumerate(domains):
        endpoint = _transfer_endpoint(base_url, target_domain, service, kind, params or ())
        status, parsed, size, digest, sent_ok = _upload_attempt(endpoint, local_path, headers, client_factory)
        if status == 404 and index < len(domains) - 1:
            continue  # kind not registered on that domain; try the next one
        break
    if status not in (200, 201):
        raise TransferError(f"Upload failed (HTTP {status}).")
    if not sent_ok:
        raise TransferError("Local file changed during upload; server response was not accepted.")
    if parsed is None or parsed.get("ok") is not True:
        raise TransferError("Upload response was not accepted.")
    result = {"operation": "upload", "service": service, "kind": kind, "domain": target_domain,
              "bytes": size, "sha256": digest}
    for key_name, value in parsed.items():
        if key_name not in ("ok", "bytes", "sha256") and key_name not in result:
            result[key_name] = value
    return result


def download_kind(
    base_url: str, service: str, kind: str, local_path: str | os.PathLike[str], *, domain: str | None = None,
    params: tuple[tuple[str, str], ...] | None = None, overwrite: bool = False, key: str | None = None,
    key_file: str | os.PathLike[str] | None = None, email: str | None = None, role: str | None = None,
    client_factory=httpx.Client,
) -> dict:
    """Download a registered transfer kind into a local file (see upload_kind for domain probing)."""
    headers = _credentials(_read_key_file(key_file) if key_file is not None else key, email, role)
    domains = (domain,) if domain else _KNOWN_DOMAINS
    status, stats = 0, {}
    target_domain = domains[-1]
    for index, target_domain in enumerate(domains):
        endpoint = _transfer_endpoint(base_url, target_domain, service, kind, params or ())
        status, stats = _download_to(endpoint, local_path, headers=headers,
                                     client_factory=client_factory, overwrite=overwrite)
        if status == 404 and index < len(domains) - 1:
            continue
        break
    if status != 200:
        raise TransferError(f"Download failed (HTTP {status}).")
    return {
        "operation": "download", "service": service, "kind": kind, "domain": target_domain,
        "local_path": os.fspath(Path(local_path)), **stats,
    }


def _parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description="Stream files to or from MCP byte-transfer endpoints.")
    parser.add_argument("--url", required=True, help="MCP base URL, optionally ending in /mcp/pim")
    parser.add_argument("--key-file", help="Access key file; must have mode 0600 (or use ILNMORS_MCP_ACCESS_KEY)")
    subparsers = parser.add_subparsers(dest="command", required=True)
    upload = subparsers.add_parser(
        "upload", help="Upload a local file (legacy OxiCloud remote path, or a registered kind via --service/--kind)")
    upload.add_argument("paths", nargs="+", metavar="PATH")
    upload.add_argument("--service", help="Registered transfer service; enables generic mode")
    upload.add_argument("--kind", help="Registered transfer kind; enables generic mode")
    upload.add_argument("--domain", choices=_KNOWN_DOMAINS, help="Transfer domain; probed in order when omitted")
    upload.add_argument("--param", action="append", default=[], metavar="NAME=VALUE",
                        help="Transfer query parameter, repeatable (generic mode)")
    upload.add_argument("--filename", help="Remote filename hint (generic mode; defaults to the local basename)")
    upload.add_argument("--etag", help="Current strong ETag; required to replace an existing legacy remote file")
    download = subparsers.add_parser(
        "download", help="Download a remote file (legacy OxiCloud remote path, or a registered kind via --service/--kind)")
    download.add_argument("paths", nargs="+", metavar="PATH")
    download.add_argument("--service", help="Registered transfer service; enables generic mode")
    download.add_argument("--kind", help="Registered transfer kind; enables generic mode")
    download.add_argument("--domain", choices=_KNOWN_DOMAINS, help="Transfer domain; probed in order when omitted")
    download.add_argument("--param", action="append", default=[], metavar="NAME=VALUE",
                          help="Transfer query parameter, repeatable (generic mode)")
    download.add_argument("--overwrite", action="store_true", help="Atomically replace an existing local file")
    return parser


def main(argv: list[str] | None = None) -> int:
    args = _parser().parse_args(argv)
    try:
        key = _read_key_file(args.key_file) if args.key_file else None
        generic = args.service is not None or args.kind is not None
        legacy_extras = args.domain or args.param or getattr(args, "filename", None)
        if args.command == "upload":
            if generic:
                if not (args.service and args.kind):
                    raise TransferError("--service and --kind are required together.")
                if len(args.paths) != 1:
                    raise TransferError("Generic upload takes exactly one local file.")
                result = upload_kind(args.url, args.service, args.kind, args.paths[0], domain=args.domain,
                                     params=_parse_params(args.param), filename=args.filename, key=key)
            else:
                if legacy_extras:
                    raise TransferError("--domain, --param and --filename require --service and --kind.")
                if len(args.paths) != 2:
                    raise TransferError("Upload takes a local file and a remote path.")
                result = upload_file(args.url, args.paths[1], args.paths[0], key=key)
        else:
            if generic:
                if not (args.service and args.kind):
                    raise TransferError("--service and --kind are required together.")
                if len(args.paths) != 1:
                    raise TransferError("Generic download takes exactly one local file.")
                result = download_kind(args.url, args.service, args.kind, args.paths[0], domain=args.domain,
                                       params=_parse_params(args.param), overwrite=args.overwrite, key=key)
            else:
                if legacy_extras:
                    raise TransferError("--domain and --param require --service and --kind.")
                if len(args.paths) != 2:
                    raise TransferError("Download takes a remote path and a local file.")
                result = download_file(args.url, args.paths[0], args.paths[1], key=key, overwrite=args.overwrite)
        print(json.dumps(result, ensure_ascii=False, sort_keys=True))
        return 0
    except TransferError as exc:
        print(f"Error: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
