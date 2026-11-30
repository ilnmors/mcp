"""OxiCloud adapter (per-user isolated): CalDAV, CardDAV, and WebDAV, plus share-link and trash REST coverage (0.10.1)."""

from __future__ import annotations

import base64
import binascii
import hashlib
import json
import posixpath
import re
import uuid
import xml.etree.ElementTree as ET
from collections import deque
from datetime import datetime, timedelta, timezone
from typing import Any
from urllib.parse import quote, unquote, urlsplit

import httpx
from mcp import types as mcp_types

from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, is_allowed_text_file, sanitize_error, truncate_text

_NS = {
    "d": "DAV:",
    "c": "urn:ietf:params:xml:ns:caldav",
    "card": "urn:ietf:params:xml:ns:carddav",
}

_MAX_PATH_CHARS = 2048
_MAX_RESOURCE_NAME_CHARS = 128
_MAX_FIELD_CHARS = 4096
_MAX_ETAG_CHARS = 512
_REDIRECT_STATUSES = frozenset({301, 302, 303, 307, 308})
_RESOURCE_NAME_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]*$")
_DATE_ONLY_RE = re.compile(r"^\d{4}-\d{2}-\d{2}$")
_COLLECTION_ID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._@-]{0,127}$")

# Filename search budgets. OxiCloud rejects Depth: infinity, so searching walks
# Depth: 1 PROPFIND responses breadth-first inside an explicit, bounded scope.
_SEARCH_MAX_DEPTH = 8
_SEARCH_MAX_DIRECTORIES = 200
_SEARCH_MAX_ENTRIES = 5000
_SEARCH_MAX_OFFSET = 1000
_SEARCH_MAX_LIMIT = 100

# Ranged reads. OxiCloud 0.10.1 serves 206 for WebDAV GET (range_requests.rs).
_MAX_BYTE_OFFSET = 2_000_000_000
_MAX_BINARY_CHUNK = 4096
_DEFAULT_BINARY_CHUNK = 3072
_PROPFIND_BODY = """<?xml version="1.0" encoding="utf-8" ?>
<d:propfind xmlns:d="DAV:">
  <d:prop><d:displayname/><d:resourcetype/><d:getcontentlength/><d:getlastmodified/><d:getcontenttype/><d:getetag/></d:prop>
</d:propfind>"""


def _read_annotations() -> mcp_types.ToolAnnotations:
    return mcp_types.ToolAnnotations(readOnlyHint=True, openWorldHint=True)


def _write_annotations(*, destructive: bool, idempotent: bool) -> mcp_types.ToolAnnotations:
    return mcp_types.ToolAnnotations(
        readOnlyHint=False,
        destructiveHint=destructive,
        idempotentHint=idempotent,
        openWorldHint=True,
    )


def _safe_rel_path(path: str) -> str:
    cleaned = posixpath.normpath("/" + (path or "").strip())
    if cleaned.startswith("/..") or "/../" in cleaned:
        raise ValueError("Invalid path traversal")
    return cleaned.lstrip("/")


def _strict_rel_path(path: str) -> str:
    """Strict relative WebDAV path for writes: no URLs, traversal, CR/LF or query injection."""
    decoded = _decode_dav_path(path, "path")
    rel = decoded.lstrip("/")
    normalized = posixpath.normpath(rel)
    if not normalized or normalized in (".", "..") or normalized.startswith("../"):
        raise ValueError("Invalid path traversal")
    if normalized.startswith("/"):
        raise ValueError("Invalid absolute path")
    return normalized


def _has_control_chars(text: str) -> bool:
    return any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in text)


def _server_href_path(href: str) -> str:
    """Turn a server-provided DAV href into a path; user-supplied URLs are validated separately."""
    text = (href or "").strip()
    if text.startswith(("http://", "https://")):
        return urlsplit(text).path or "/"
    return text


def _decode_dav_path(value: str, field: str) -> str:
    """Reject URLs, traversal (including encoded variants), CR/LF and query/fragment injection."""
    if not isinstance(value, str) or not value.strip():
        raise ValueError(f"{field} is required.")
    raw = value.strip()
    if len(raw) > _MAX_PATH_CHARS:
        raise ValueError(f"{field} exceeds {_MAX_PATH_CHARS} characters.")
    if "\r" in raw or "\n" in raw or "\x00" in raw:
        raise ValueError(f"{field} contains forbidden control characters.")
    if "://" in raw or raw.startswith("//"):
        raise ValueError(f"{field} must be a DAV path, not an absolute URL.")
    if "?" in raw or "#" in raw:
        raise ValueError(f"{field} must not contain a query string or fragment.")
    if "\\" in raw:
        raise ValueError(f"{field} must use forward slashes only.")
    lowered = raw.lower()
    if "%2f" in lowered or "%5c" in lowered:
        raise ValueError(f"{field} must not contain percent-encoded path separators.")

    decoded = raw
    for _ in range(5):
        nxt = unquote(decoded)
        if nxt == decoded:
            break
        decoded = nxt
    if "://" in decoded or decoded.startswith("//"):
        raise ValueError(f"{field} must be a DAV path, not an absolute URL.")
    if "?" in decoded or "#" in decoded:
        raise ValueError(f"{field} must not contain a query string or fragment.")
    if "\\" in decoded or _has_control_chars(decoded):
        raise ValueError(f"{field} contains forbidden characters.")
    for segment in decoded.split("/"):
        if segment in (".", ".."):
            raise ValueError(f"{field} contains path traversal segments.")
    return decoded


def _normalize_dav_path(value: str, field: str) -> str:
    decoded = _decode_dav_path(value, field)
    if not decoded.startswith("/"):
        decoded = "/" + decoded
    normalized = posixpath.normpath(decoded)
    if normalized.startswith("//"):
        raise ValueError(f"{field} is invalid.")
    return "/" if normalized == "/." else normalized


def _require_within(path: str, root: str, field: str) -> str:
    root_norm = _normalize_dav_path(root, "configured DAV root").rstrip("/")
    normalized = _normalize_dav_path(path, field)
    if normalized.rstrip("/") != root_norm and not normalized.startswith(root_norm + "/"):
        raise ValueError(f"{field} is outside the configured DAV root {root_norm}/.")
    return normalized


def _collection_target(value: str, root: str, field: str = "collection_path") -> str:
    normalized = _require_within(value, root, field)
    return normalized.rstrip("/") + "/"


def _resource_target(value: str, root: str, suffix: str, field: str) -> str:
    normalized = _require_within(value, root, field)
    name = normalized.rstrip("/").rsplit("/", 1)[-1]
    if not name or name in (".", ".."):
        raise ValueError(f"{field} must name a resource, not a collection.")
    if not name.lower().endswith(suffix):
        raise ValueError(f"{field} must end with {suffix}.")
    return normalized


def _uid_resource_path(collection: str, uid: str, suffix: str, root: str) -> str:
    """OxiCloud indexes DAV resources by body UID, independent of the PUT name."""
    if not uid or any(char in uid for char in ("/", "\\", "\x00", "\r", "\n")):
        raise ValueError("uid must be a single safe DAV path segment.")
    path = collection.rstrip("/") + "/" + quote(uid, safe="") + suffix
    _resource_target(path, root, suffix, "uid resource path")
    return path


def _resource_name(value: str, suffix: str) -> str:
    name = (value or "").strip()
    if not name:
        return f"{uuid.uuid4().hex}{suffix}"
    if len(name) > _MAX_RESOURCE_NAME_CHARS or not _RESOURCE_NAME_RE.fullmatch(name):
        raise ValueError(
            f"resource_name must be 1-{_MAX_RESOURCE_NAME_CHARS} characters of "
            "letters, digits, dot, underscore or hyphen."
        )
    if not name.lower().endswith(suffix):
        raise ValueError(f"resource_name must end with {suffix}.")
    return name


def _xml_text(value: str) -> str:
    return value.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")


def _mkcalendar_xml(display_name: str) -> bytes:
    return (
        '<?xml version="1.0" encoding="utf-8" ?>\n'
        '<c:mkcalendar xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">\n'
        f"  <d:set><d:prop><d:displayname>{_xml_text(display_name)}</d:displayname></d:prop></d:set>\n"
        "</c:mkcalendar>"
    ).encode("utf-8")


def _mkaddressbook_xml(display_name: str) -> bytes:
    return (
        '<?xml version="1.0" encoding="utf-8" ?>\n'
        '<d:mkcol xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav">\n'
        "  <d:set><d:prop>\n"
        "    <d:resourcetype><d:collection/><card:addressbook/></d:resourcetype>\n"
        f"    <d:displayname>{_xml_text(display_name)}</d:displayname>\n"
        "  </d:prop></d:set>\n"
        "</d:mkcol>"
    ).encode("utf-8")


def _proppatch_displayname_xml(display_name: str) -> bytes:
    return (
        '<?xml version="1.0" encoding="utf-8" ?>\n'
        '<d:propertyupdate xmlns:d="DAV:">\n'
        f"  <d:set><d:prop><d:displayname>{_xml_text(display_name)}</d:displayname></d:prop></d:set>\n"
        "</d:propertyupdate>"
    ).encode("utf-8")


def _collection_mutation_target(value: str, root: str, username: str, field: str) -> str:
    """Collection target for create/rename/delete; never the service or user DAV home."""
    target = _collection_target(value, root, field).rstrip("/")
    service_root = _normalize_dav_path(root, "configured DAV root").rstrip("/")
    protected = {service_root}
    if username and "/" not in username:
        protected.add(f"{service_root}/{username.strip('/')}")
    if target in protected:
        raise ValueError(
            f"{field} is the protected DAV root {target}/ and cannot be created, renamed or deleted."
        )
    return target + "/"


def _mutable_webdav_rel(value: str) -> str:
    """Relative WebDAV path for a mutation; the drive root itself is never mutable."""
    if not (value or "").strip().strip("/"):
        raise ValueError("The WebDAV root itself cannot be created, moved, copied or deleted.")
    return _strict_rel_path(value)


def _dav_absolute_url(base_url: str, path: str) -> str:
    parts = urlsplit(base_url)
    if parts.scheme not in ("http", "https") or not parts.netloc:
        raise ValueError("Configured OxiCloud base_url must be an absolute http(s) URL.")
    return f"{parts.scheme}://{parts.netloc}{quote(path, safe='/')}"


def _check_destination(url: str, base_url: str, root: str) -> str:
    """Destination must be same-origin and inside the configured DAV root."""
    base = urlsplit(base_url)
    dest = urlsplit(url)
    if (dest.scheme, dest.netloc) != (base.scheme, base.netloc):
        raise ValueError("Destination must use the same origin as the configured OxiCloud base_url.")
    if dest.query or dest.fragment:
        raise ValueError("Destination must not contain a query string or fragment.")
    return _require_within(unquote(dest.path), root, "destination_path")


def _guard_move_copy(source: str, destination: str) -> None:
    if source == destination:
        raise ValueError("source_path and destination_path are the same resource.")
    if destination.startswith(source + "/") or source.startswith(destination + "/"):
        raise ValueError(
            "source_path and destination_path overlap; a folder cannot be moved or copied "
            "into itself or onto its own ancestor."
        )


def _check_multistatus(resp: httpx.Response, action: str) -> None:
    """Fail when a 207 Multi-Status body reports any non-2xx status."""
    if not (resp.text or "").strip():
        raise ValueError(f"Refused: {action} returned an empty multistatus response.")
    try:
        root = ET.fromstring(resp.text)
    except ET.ParseError as exc:
        raise ValueError(f"Refused: {action} returned an unreadable multistatus response.") from exc
    failures = sorted(
        {
            status.split()[1]
            for status in (node.text or "" for node in root.iter("{DAV:}status"))
            if len(status.split()) > 1 and not status.split()[1].startswith("2")
        }
    )
    if failures:
        raise ValueError(
            f"Refused: {action} was not applied; the server reported HTTP {', '.join(failures)}."
        )


def _check_create_response(resp: httpx.Response, action: str) -> httpx.Response:
    if resp.status_code == 405:
        raise ValueError(
            f"Refused: {action} was rejected with HTTP 405; the collection already exists "
            "or the server does not allow that method here."
        )
    return _check_write_response(resp, action)


def _etag_value(value: str) -> str:
    etag = (value or "").strip()
    if not etag:
        return ""
    if len(etag) > _MAX_ETAG_CHARS or _has_control_chars(etag) or any(ord(c) > 0x7E for c in etag):
        raise ValueError("etag contains forbidden characters.")
    return etag


def _single_line(value: str, field: str, max_chars: int = _MAX_FIELD_CHARS, *, required: bool = False) -> str:
    text = (value or "").strip()
    if required and not text:
        raise ValueError(f"{field} is required.")
    if len(text) > max_chars:
        raise ValueError(f"{field} exceeds {max_chars} characters.")
    if _has_control_chars(text):
        raise ValueError(f"{field} contains forbidden control characters.")
    return text


def _multiline(value: str, field: str, max_chars: int = 16384) -> str:
    text = value or ""
    if len(text) > max_chars:
        raise ValueError(f"{field} exceeds {max_chars} characters.")
    text = text.replace("\r\n", "\n").replace("\r", "\n")
    if "\x00" in text or any(ord(c) < 0x20 and c != "\n" and c != "\t" for c in text):
        raise ValueError(f"{field} contains binary control characters.")
    return text


def _text_content(value: str, field: str, max_bytes: int) -> bytes:
    text = _multiline(value, field, max_chars=max_bytes)
    if not text.strip():
        raise ValueError(f"{field} must not be empty.")
    try:
        data = text.encode("utf-8")
    except UnicodeEncodeError as exc:
        raise ValueError(f"{field} is not valid UTF-8 text.") from exc
    if len(data) > max_bytes:
        raise ValueError(f"{field} exceeds the {max_bytes}-byte text limit.")
    return data


def _ics_dt(value: str, field: str) -> tuple[str, str, bool]:
    """Return (iCalendar value, property params, is_datetime) for an ISO-8601 date/datetime."""
    text = _single_line(value, field, 64, required=True)
    if _DATE_ONLY_RE.fullmatch(text):
        try:
            datetime.strptime(text, "%Y-%m-%d")
        except ValueError as exc:
            raise ValueError(f"{field} must be a valid YYYY-MM-DD date.") from exc
        return text.replace("-", ""), ";VALUE=DATE", False
    try:
        parsed = datetime.fromisoformat(text.replace("Z", "+00:00"))
    except ValueError as exc:
        raise ValueError(f"{field} must be an ISO-8601 date or datetime.") from exc
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=timezone.utc)
    return parsed.astimezone(timezone.utc).strftime("%Y%m%dT%H%M%SZ"), "", True


def _ics_escape(value: str) -> str:
    return (
        value.replace("\\", "\\\\")
        .replace(";", "\\;")
        .replace(",", "\\,")
        .replace("\n", "\\n")
    )


def _vcard_escape(value: str) -> str:
    return value.replace("\\", "\\\\").replace(";", "\\;").replace(",", "\\,").replace("\n", "\\n")


def _unfold_ical(text: str) -> list[str]:
    lines: list[str] = []
    for raw in text.replace("\r\n", "\n").replace("\r", "\n").split("\n"):
        if raw.startswith((" ", "\t")) and lines:
            lines[-1] += raw[1:]
        else:
            lines.append(raw)
    return lines


def parse_ics_events(ics_text: str) -> list[dict[str, str]]:
    """Minimal RFC 5545 VEVENT extractor (pure Python, zero C dependencies)."""
    events: list[dict[str, str]] = []
    cur: dict[str, str] | None = None
    for line in _unfold_ical(ics_text):
        upper = line.upper()
        if upper == "BEGIN:VEVENT":
            cur = {}
            continue
        if upper == "END:VEVENT":
            if cur is not None:
                events.append(cur)
                cur = None
            continue
        if cur is None or ":" not in line:
            continue
        prop, val = line.split(":", 1)
        key = prop.split(";", 1)[0].upper()
        if key in ("SUMMARY", "DTSTART", "DTEND", "LOCATION", "DESCRIPTION", "UID"):
            cleaned = (
                val.replace("\\n", "\n")
                .replace("\\,", ",")
                .replace("\\;", ";")
                .strip()
            )
            cur[key.lower()] = cleaned
    return events


def parse_vcards(vcf_text: str) -> list[dict[str, Any]]:
    """Minimal RFC 6350 VCARD extractor (pure Python)."""
    cards: list[dict[str, Any]] = []
    cur: dict[str, Any] | None = None
    for line in _unfold_ical(vcf_text):
        upper = line.upper()
        if upper == "BEGIN:VCARD":
            cur = {"emails": [], "phones": []}
            continue
        if upper == "END:VCARD":
            if cur is not None:
                cards.append(cur)
                cur = None
            continue
        if cur is None or ":" not in line:
            continue
        prop, val = line.split(":", 1)
        key = prop.split(";", 1)[0].upper()
        val = val.strip()
        if key == "FN":
            cur["name"] = val
        elif key == "ORG":
            cur["org"] = val.replace(";", " ").strip()
        elif key == "EMAIL" and val:
            cur["emails"].append(val)
        elif key == "TEL" and val:
            cur["phones"].append(val)
        elif key == "NOTE" and val:
            cur["note"] = val.replace("\\n", "\n")
    return cards


def parse_propfind_entries(xml_text: str) -> list[dict[str, Any]]:
    root = ET.fromstring(xml_text)
    entries: list[dict[str, Any]] = []
    for resp in root.findall("d:response", _NS):
        href = resp.findtext("d:href", default="", namespaces=_NS)
        prop = resp.find("d:propstat/d:prop", _NS)
        if prop is None:
            continue
        resourcetype = prop.find("d:resourcetype", _NS)
        is_dir = resourcetype is not None and resourcetype.find("d:collection", _NS) is not None
        is_calendar = resourcetype is not None and resourcetype.find("c:calendar", _NS) is not None
        is_addressbook = (
            resourcetype is not None and resourcetype.find("card:addressbook", _NS) is not None
        )
        display = prop.findtext("d:displayname", default="", namespaces=_NS).strip()
        size_txt = prop.findtext("d:getcontentlength", default="", namespaces=_NS).strip()
        modified = prop.findtext("d:getlastmodified", default="", namespaces=_NS).strip()
        ctype = prop.findtext("d:getcontenttype", default="", namespaces=_NS).strip()
        etag = prop.findtext("d:getetag", default="", namespaces=_NS).strip()
        name = display or unquote(href.rstrip("/").rsplit("/", 1)[-1])
        entries.append(
            {
                "name": name,
                "href": unquote(href),
                "raw_href": href,
                "is_dir": is_dir,
                "is_calendar": is_calendar,
                "is_addressbook": is_addressbook,
                "size": int(size_txt) if size_txt.isdigit() else None,
                "content_type": ctype or None,
                "modified": modified or None,
                "etag": etag or None,
            }
        )
    return entries


class _RangeNotSatisfiable(Exception):
    """Upstream answered 416; carries the total size when the server reported one."""

    def __init__(self, total: int | None) -> None:
        self.total = total
        super().__init__("requested byte range is not satisfiable")


def _parse_content_range(value: str) -> tuple[int | None, int | None, int | None]:
    """Parse `bytes start-end/total` or `bytes */total` into (start, end, total)."""
    match = re.fullmatch(
        r"bytes\s+(?:(\d+)-(\d+)|\*)/(\d+|\*)",
        (value or "").strip(),
        re.IGNORECASE,
    )
    if not match:
        return None, None, None
    start = int(match.group(1)) if match.group(1) is not None else None
    end = int(match.group(2)) if match.group(2) is not None else None
    total = int(match.group(3)) if match.group(3) != "*" else None
    return start, end, total


def _decode_complete_utf8(data: bytes) -> tuple[str, int]:
    """Decode the longest complete UTF-8 prefix; a split tail sequence is not an error."""
    try:
        return data.decode("utf-8"), len(data)
    except UnicodeDecodeError as exc:
        if exc.end >= len(data) and (len(data) - exc.start) <= 3:
            prefix = data[: exc.start]
            try:
                return prefix.decode("utf-8"), exc.start
            except UnicodeDecodeError as inner:
                raise ValueError("upstream body is not valid UTF-8 text") from inner
        raise ValueError("upstream body is not valid UTF-8 text") from exc


async def _read_byte_window(
    client: httpx.AsyncClient,
    target: str,
    *,
    offset: int,
    want_bytes: int,
    max_full_bytes: int,
    probe_back: int = 0,
) -> dict[str, Any]:
    """Read a bounded byte window with HTTP Range, falling back to a bounded full read.

    Returns `data`, the byte position it starts at (`data_start`), `total` when the
    server reported it, `range_supported`, `content_type` and `etag`. When the
    backend ignores Range (200), at most `max_full_bytes` are read and the caller
    slices locally; a bigger file is refused instead of being loaded in full.
    """
    start = max(0, offset - max(0, probe_back))
    end_exclusive = offset + want_bytes + probe_back + 8
    range_header = f"bytes={start}-{end_exclusive - 1}"
    async with client.stream(
        "GET",
        target,
        headers={"Range": range_header, "Accept-Encoding": "identity"},
    ) as resp:
        if resp.status_code in _REDIRECT_STATUSES:
            raise ValueError(
                f"Refused: upstream redirected with HTTP {resp.status_code}; DAV redirects are not followed."
            )
        total: int | None = None
        data_start = 0
        range_supported = False
        if resp.status_code == 416:
            _, _, total = _parse_content_range(resp.headers.get("content-range", ""))
            if total is None:
                clen = resp.headers.get("content-length", "").strip()
                total = int(clen) if clen.isdigit() else None
            raise _RangeNotSatisfiable(total)
        if resp.status_code == 206:
            cr_start, _, cr_total = _parse_content_range(resp.headers.get("content-range", ""))
            if cr_total is None:
                raise ValueError("Refused: upstream returned a partial response without a total size.")
            total = cr_total
            data_start = cr_start if cr_start is not None else start
            range_supported = True
            cap = want_bytes + probe_back + 16
        else:
            resp.raise_for_status()
            clen = resp.headers.get("content-length", "").strip()
            total = int(clen) if clen.isdigit() else None
            if total is not None and total > max_full_bytes:
                raise ValueError(
                    f"Refused: file size {total} bytes exceeds limit {max_full_bytes} bytes; "
                    "the backend ignored the Range request, so pagination is unavailable."
                )
            cap = (max_full_bytes + 1) if total is None else min(total, max_full_bytes)
            if offset > cap:
                raise _RangeNotSatisfiable(total)
        buf = bytearray()
        async for chunk in resp.aiter_bytes():
            if not chunk:
                continue
            remaining = cap - len(buf)
            if remaining <= 0:
                break
            buf.extend(chunk[:remaining])
            if len(buf) >= cap:
                break
        if total is None and not range_supported and len(buf) > max_full_bytes:
            raise ValueError(
                f"Refused: file size exceeds limit {max_full_bytes} bytes; "
                "the backend ignored the Range request, so pagination is unavailable."
            )
        ctype = resp.headers.get("content-type")
        etag = _etag_value(resp.headers.get("etag", ""))
    return {
        "data": bytes(buf),
        "data_start": data_start,
        "total": total,
        "range_supported": range_supported,
        "content_type": ctype,
        "etag": etag,
    }


def _collection_id_from_path(path: str, root: str, field: str) -> str:
    """Return the leaf address book/calendar id of a validated DAV collection path."""
    target = _collection_target(path, root, field).rstrip("/")
    rel = target[len(root.rstrip("/")) :].strip("/")
    if not rel:
        raise ValueError(f"{field} must name a collection below {root}/.")
    collection_id = rel.rsplit("/", 1)[-1]
    if not _COLLECTION_ID_RE.fullmatch(collection_id):
        raise ValueError(f"{field} contains an unsupported collection id.")
    return collection_id


def _quoted_etag(value: Any) -> str | None:
    etag = str(value or "").strip()
    if not etag:
        return None
    if len(etag) > _MAX_ETAG_CHARS or _has_control_chars(etag) or any(ord(c) > 0x7E for c in etag):
        return None
    return etag if etag.startswith('"') else f'"{etag}"'


def _contact_resource_path(carddav_root: str, book_id: str, uid: str) -> str | None:
    """CardDAV path for a contact UID, or None when the UID cannot form a safe path segment."""
    if not uid or len(uid) > 256 or any(ch in uid for ch in ("/", "\\", "\x00", "\r", "\n")):
        return None
    return f"{carddav_root}/{quote(book_id, safe='')}/{quote(uid, safe='')}.vcf"


def _contact_summary(
    contact: dict[str, Any],
    *,
    carddav_root: str,
    book_id: str,
    book_path: str,
) -> dict[str, Any]:
    uid = str(contact.get("uid") or "").strip()
    notes = str(contact.get("notes") or "")
    return {
        "id": contact.get("id"),
        "uid": uid or None,
        "resource_path": _contact_resource_path(carddav_root, book_id, uid),
        "etag": _quoted_etag(contact.get("etag")),
        "addressbook_id": book_id,
        "addressbook_path": book_path,
        "name": contact.get("full_name"),
        "first_name": contact.get("first_name"),
        "last_name": contact.get("last_name"),
        "nickname": contact.get("nickname"),
        "org": contact.get("organization"),
        "title": contact.get("title"),
        "emails": [
            str(item.get("email"))
            for item in (contact.get("email") or [])
            if isinstance(item, dict) and item.get("email")
        ],
        "phones": [
            str(item.get("number"))
            for item in (contact.get("phone") or [])
            if isinstance(item, dict) and item.get("number")
        ],
        "addresses": [
            {
                "street": item.get("street"),
                "city": item.get("city"),
                "state": item.get("state"),
                "postal_code": item.get("postal_code"),
                "country": item.get("country"),
                "type": item.get("type"),
            }
            for item in (contact.get("address") or [])
            if isinstance(item, dict)
        ],
        "birthday": contact.get("birthday"),
        "anniversary": contact.get("anniversary"),
        "notes": notes[:500] + ("…" if len(notes) > 500 else "") if notes else None,
    }


def _group_summary(group: dict[str, Any], *, book_path: str) -> dict[str, Any]:
    return {
        "id": group.get("id"),
        "name": group.get("name"),
        "address_book_id": group.get("address_book_id"),
        "addressbook_path": book_path,
        "members_count": group.get("members_count"),
    }


def _contact_haystack(contact: dict[str, Any]) -> str:
    emails = " ".join(
        str(item.get("email"))
        for item in (contact.get("email") or [])
        if isinstance(item, dict) and item.get("email")
    )
    phones = " ".join(
        str(item.get("number"))
        for item in (contact.get("phone") or [])
        if isinstance(item, dict) and item.get("number")
    )
    return " ".join(
        [
            str(contact.get("full_name") or ""),
            str(contact.get("nickname") or ""),
            str(contact.get("organization") or ""),
            str(contact.get("title") or ""),
            emails,
            phones,
        ]
    ).lower()


def _event_in_range(ev: dict[str, str], start_ymd: str, end_ymd: str) -> bool:
    dt = ev.get("dtstart", "")
    m = re.match(r"^(\d{4})(\d{2})(\d{2})", dt.replace("-", ""))
    if not m:
        return True
    ymd = f"{m.group(1)}-{m.group(2)}-{m.group(3)}"
    return start_ymd <= ymd <= end_ymd


async def _discover_dav_collection_entries(
    client: httpx.AsyncClient,
    roots: list[str],
    kind: str,
) -> list[dict[str, Any]]:
    """Discover CalDAV/CardDAV child collections via PROPFIND (Depth: 1), falling back gracefully."""
    propfind_xml = """<?xml version="1.0" encoding="utf-8" ?>
<d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:card="urn:ietf:params:xml:ns:carddav">
  <d:prop><d:displayname/><d:resourcetype/><d:getetag/></d:prop>
</d:propfind>"""
    flag_key = "is_calendar" if kind == "calendar" else "is_addressbook"

    for root_path in roots:
        try:
            resp = await client.request(
                "PROPFIND",
                root_path,
                content=propfind_xml.encode("utf-8"),
                headers={"Depth": "1", "Content-Type": "application/xml; charset=utf-8"},
            )
            if resp.status_code in (404, 405):
                continue
            resp.raise_for_status()
            entries = parse_propfind_entries(resp.text)
            typed = [e for e in entries if e.get(flag_key) and e.get("raw_href")]
            if typed:
                return typed
            # Fall back to non-self child directories if server omitted specialized resourcetype
            root_norm = unquote(root_path).rstrip("/")
            children = [
                e
                for e in entries
                if e.get("is_dir")
                and e.get("raw_href")
                and e["href"].rstrip("/") != root_norm
            ]
            if children:
                return children
            return [{"raw_href": root_path, "href": unquote(root_path), "name": ""}]
        except httpx.HTTPError:
            continue
    return [{"raw_href": roots[0], "href": unquote(roots[0]), "name": ""}]


async def _discover_dav_collections(
    client: httpx.AsyncClient,
    roots: list[str],
    kind: str,
) -> list[str]:
    entries = await _discover_dav_collection_entries(client, roots, kind)
    return [str(e["raw_href"]) for e in entries if e.get("raw_href")]


async def _listed_collections(
    client: httpx.AsyncClient,
    roots: list[str],
    kind: str,
    dav_root: str,
    field: str,
) -> list[dict[str, str]]:
    entries = await _discover_dav_collection_entries(client, roots, kind)
    collections: list[dict[str, str]] = []
    seen: set[str] = set()
    for entry in entries:
        raw = _server_href_path(str(entry.get("raw_href") or ""))
        if not raw:
            continue
        try:
            path = _collection_target(raw, dav_root, field)
        except ValueError:
            continue
        if path in seen:
            continue
        seen.add(path)
        name = str(entry.get("name") or "").strip() or path.rstrip("/").rsplit("/", 1)[-1]
        collections.append({"path": path, "name": name})
    return collections[:50]


async def _fetch_dav_text(
    client: httpx.AsyncClient,
    target: str,
    max_bytes: int,
    *,
    expected_suffix: str,
) -> tuple[str, str]:
    async with client.stream("GET", target) as resp:
        if resp.status_code in _REDIRECT_STATUSES:
            raise ValueError(
                f"Refused: upstream redirected with HTTP {resp.status_code}; DAV redirects are not followed."
            )
        resp.raise_for_status()
        ctype = resp.headers.get("content-type")
        if ctype and not is_allowed_text_file(target, ctype):
            raise ValueError(f"Refused: content-type '{ctype}' is not text.")
        clen = resp.headers.get("content-length", "").strip()
        if clen.isdigit() and int(clen) > max_bytes:
            raise ValueError(f"Refused: resource size {int(clen)} bytes exceeds limit {max_bytes} bytes.")
        buf = bytearray()
        async for chunk in resp.aiter_bytes():
            buf.extend(chunk)
            if len(buf) > max_bytes:
                raise ValueError(f"Refused: resource size exceeds limit {max_bytes} bytes.")
        etag = _etag_value(resp.headers.get("etag", ""))
    text = bytes(buf).decode("utf-8", errors="replace")
    if not text.strip():
        raise ValueError("Refused: upstream resource is empty.")
    if expected_suffix == ".ics" and "BEGIN:VCALENDAR" not in text.upper():
        raise ValueError("Refused: resource is not an iCalendar document.")
    if expected_suffix == ".vcf" and "BEGIN:VCARD" not in text.upper():
        raise ValueError("Refused: resource is not a vCard document.")
    return text, etag


def _check_write_response(
    resp: httpx.Response,
    action: str,
    allowed: tuple[int, ...] = (200, 201, 204),
) -> httpx.Response:
    if resp.status_code in _REDIRECT_STATUSES:
        raise ValueError(
            f"Refused: upstream redirected with HTTP {resp.status_code}; writes never follow redirects."
        )
    if resp.status_code == 412:
        raise ValueError(f"Refused: {action} precondition failed (HTTP 412); the resource changed or already exists.")
    if resp.status_code == 409:
        raise ValueError(f"Refused: {action} conflicted with the current server state (HTTP 409).")
    if resp.status_code not in allowed:
        resp.raise_for_status()
        raise ValueError(f"Unexpected HTTP {resp.status_code} while trying to {action}.")
    return resp


def _build_ics(
    *,
    summary: str,
    start: str,
    end: str,
    description: str,
    location: str,
    uid: str,
) -> str:
    dtstart, dtstart_params, _ = _ics_dt(start, "start")
    lines = [
        "BEGIN:VCALENDAR",
        "VERSION:2.0",
        "PRODID:-//ilnmors-mcp//OxiCloud CalDAV//EN",
        "BEGIN:VEVENT",
        f"UID:{_ics_escape(uid)}",
        f"DTSTAMP:{datetime.now(timezone.utc).strftime('%Y%m%dT%H%M%SZ')}",
        f"DTSTART{dtstart_params}:{dtstart}",
        f"SUMMARY:{_ics_escape(summary)}",
    ]
    if end:
        dtend, dtend_params, _ = _ics_dt(end, "end")
        lines.append(f"DTEND{dtend_params}:{dtend}")
    if description:
        lines.append(f"DESCRIPTION:{_ics_escape(description)}")
    if location:
        lines.append(f"LOCATION:{_ics_escape(location)}")
    lines.extend(["END:VEVENT", "END:VCALENDAR"])
    return "\r\n".join(lines) + "\r\n"


def _replace_event_props(ics_text: str, replacement_lines: dict[str, str]) -> str:
    """Replace or add full VEVENT property lines in the first VEVENT, preserving everything else."""
    lines = _unfold_ical(ics_text)
    if not any(line.upper() == "BEGIN:VEVENT" for line in lines):
        raise ValueError("Refused: existing resource has no VEVENT component.")
    out: list[str] = []
    in_first_event = False
    first_done = False
    seen: set[str] = set()
    for line in lines:
        upper = line.upper()
        if upper == "BEGIN:VEVENT" and not first_done:
            in_first_event = True
            out.append(line)
            continue
        if upper == "END:VEVENT" and in_first_event:
            for key, full_line in replacement_lines.items():
                if key not in seen:
                    out.append(full_line)
            in_first_event = False
            first_done = True
            out.append(line)
            continue
        if in_first_event and ":" in line:
            key = line.split(":", 1)[0].split(";", 1)[0].upper()
            if key in replacement_lines:
                if key in seen:
                    continue
                out.append(replacement_lines[key])
                seen.add(key)
                continue
        out.append(line)
    return "\r\n".join(out) + "\r\n"


def _replace_vcard_props(vcf_text: str, replacements: dict[str, list[str]]) -> str:
    """Replace or add vCard properties, preserving unmanaged lines and additional cards."""
    lines = _unfold_ical(vcf_text)
    if not any(line.upper() == "BEGIN:VCARD" for line in lines):
        raise ValueError("Refused: existing resource has no VCARD component.")
    managed = {key.upper() for key in replacements}
    out: list[str] = []
    in_first_card = False
    first_done = False
    inserted = False
    for line in lines:
        upper = line.upper()
        if upper == "BEGIN:VCARD" and not first_done:
            in_first_card = True
            out.append(line)
            continue
        if upper == "END:VCARD" and in_first_card:
            if not inserted:
                for key, values in replacements.items():
                    for value in values:
                        out.append(f"{key}:{value}")
            in_first_card = False
            first_done = True
            out.append(line)
            continue
        if in_first_card and ":" in line:
            key = line.split(":", 1)[0].split(";", 1)[0].upper()
            if key in managed:
                if not inserted:
                    for repl_key, values in replacements.items():
                        for value in values:
                            out.append(f"{repl_key}:{value}")
                    inserted = True
                continue
        out.append(line)
    result = "\r\n".join(out) + "\r\n"
    if not re.search(r"(?m)^FN(?:;[^:\r\n]*)?:", result, re.IGNORECASE):
        raise ValueError("Refused: vCard update would remove the required FN property.")
    return result


def is_enabled(cfg: AppConfig) -> bool:
    scfg = cfg.service_cfg("oxicloud")
    return bool(scfg.get("base_url")) and cfg.has_any_user_for("oxicloud", "app_password")


async def _get_user_auth(cfg: AppConfig) -> tuple[str, str]:
    email = require_user_email(cfg.server.require_user_header)
    ucfg = await cfg.aget_user_service_cfg(email, "oxicloud")
    if not ucfg:
        raise PermissionDeniedError(f"OxiCloud is not configured for user {email}.")
    username = str(ucfg.get("username") or "").strip()
    password = resolve_secret(ucfg, "app_password")
    if not username or not password:
        raise PermissionDeniedError(f"OxiCloud credentials incomplete for user {email}.")
    return username, password


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    scfg = cfg.service_cfg("oxicloud")
    base_url = str(scfg["base_url"]).rstrip("/")
    webdav_root = str(scfg.get("webdav_path", "/webdav")).rstrip("/")
    caldav_root = str(scfg.get("caldav_path", "/caldav")).rstrip("/")
    carddav_root = str(scfg.get("carddav_path", "/carddav")).rstrip("/")
    max_bytes = int(scfg.get("webdav_max_bytes", 524288))
    max_chars = cfg.server.default_max_chars

    def _dav_client(username: str, password: str, *, follow_redirects: bool = False) -> httpx.AsyncClient:
        return make_async_client(
            cfg.server,
            base_url=base_url,
            auth=(username, password),
            transport=transport,
            follow_redirects=follow_redirects,
        )

    def _dav_target(path: str) -> str:
        return quote(path, safe="/")

    def _discovery_roots(username: str, dav_root: str) -> list[str]:
        return [f"{dav_root}/{quote(username, safe='')}/", f"{dav_root}/"]

    @mcp.tool(annotations=_read_annotations())
    async def oxicloud_events_list(
        start_date: str = "",
        end_date: str = "",
        calendar_path: str = "",
    ) -> str:
        """List OxiCloud CalDAV events for the logged-in user between YYYY-MM-DD dates (default: today + 7 days)."""
        username, password = await _get_user_auth(cfg)
        today = datetime.now(timezone.utc).date()
        start_ymd = start_date.strip() or today.isoformat()
        end_ymd = end_date.strip() or (today + timedelta(days=7)).isoformat()
        start_ics = start_ymd.replace("-", "") + "T000000Z"
        end_ics = end_ymd.replace("-", "") + "T235959Z"
        report_xml = f"""<?xml version="1.0" encoding="utf-8" ?>
<c:calendar-query xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:prop><d:getetag/><c:calendar-data/></d:prop>
  <c:filter>
    <c:comp-filter name="VCALENDAR">
      <c:comp-filter name="VEVENT">
        <c:time-range start="{start_ics}" end="{end_ics}"/>
      </c:comp-filter>
    </c:comp-filter>
  </c:filter>
</c:calendar-query>"""
        try:
            async with _dav_client(username, password, follow_redirects=True) as client:
                if calendar_path.strip():
                    targets = [calendar_path.strip()]
                else:
                    targets = await _discover_dav_collections(
                        client,
                        _discovery_roots(username, caldav_root),
                        kind="calendar",
                    )

                events: list[dict[str, str]] = []
                for target in targets[:10]:
                    resp = await client.request(
                        "REPORT",
                        target,
                        content=report_xml.encode("utf-8"),
                        headers={"Depth": "1", "Content-Type": "application/xml; charset=utf-8"},
                    )
                    resp.raise_for_status()
                    root = ET.fromstring(resp.text)
                    for cd in root.findall(".//c:calendar-data", _NS):
                        if cd.text:
                            for ev in parse_ics_events(cd.text):
                                if _event_in_range(ev, start_ymd, end_ymd):
                                    events.append(ev)
                events.sort(key=lambda e: e.get("dtstart", ""))
                return format_json(
                    {
                        "start": start_ymd,
                        "end": end_ymd,
                        "calendars_queried": len(targets[:10]),
                        "count": len(events),
                        "events": events[:50],
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error querying OxiCloud calendar: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_read_annotations())
    async def oxicloud_contacts_search(query: str, addressbook_path: str = "") -> str:
        """Search OxiCloud CardDAV contacts for the logged-in user by name, email, phone, or org."""
        username, password = await _get_user_auth(cfg)
        q = query.strip().lower()
        report_xml = """<?xml version="1.0" encoding="utf-8" ?>
<card:addressbook-query xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav">
  <d:prop><d:getetag/><card:address-data/></d:prop>
</card:addressbook-query>"""
        try:
            async with _dav_client(username, password, follow_redirects=True) as client:
                if addressbook_path.strip():
                    targets = [addressbook_path.strip()]
                else:
                    targets = await _discover_dav_collections(
                        client,
                        _discovery_roots(username, carddav_root),
                        kind="addressbook",
                    )

                matches: list[dict[str, Any]] = []
                for target in targets[:10]:
                    resp = await client.request(
                        "REPORT",
                        target,
                        content=report_xml.encode("utf-8"),
                        headers={"Depth": "1", "Content-Type": "application/xml; charset=utf-8"},
                    )
                    resp.raise_for_status()
                    root = ET.fromstring(resp.text)
                    for ad in root.findall(".//card:address-data", _NS):
                        if not ad.text:
                            continue
                        for card in parse_vcards(ad.text):
                            hay = " ".join(
                                [
                                    str(card.get("name", "")),
                                    str(card.get("org", "")),
                                    " ".join(card.get("emails", [])),
                                    " ".join(card.get("phones", [])),
                                    str(card.get("note", "")),
                                ]
                            ).lower()
                            if not q or q in hay:
                                matches.append(card)
                return format_json(
                    {
                        "query": query,
                        "addressbooks_queried": len(targets[:10]),
                        "count": len(matches),
                        "contacts": matches[:30],
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error querying OxiCloud contacts: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_read_annotations())
    async def oxicloud_files_list(path: str = "") -> str:
        """List files and folders in the logged-in user's OxiCloud WebDAV drive (read-only)."""
        username, password = await _get_user_auth(cfg)
        rel = _safe_rel_path(path)
        target = f"{webdav_root}/{quote(rel, safe='/')}" if rel else f"{webdav_root}/"
        body = """<?xml version="1.0" encoding="utf-8" ?>
<d:propfind xmlns:d="DAV:">
  <d:prop><d:displayname/><d:resourcetype/><d:getcontentlength/><d:getlastmodified/><d:getcontenttype/><d:getetag/></d:prop>
</d:propfind>"""
        try:
            async with _dav_client(username, password, follow_redirects=True) as client:
                resp = await client.request(
                    "PROPFIND",
                    target,
                    content=body.encode("utf-8"),
                    headers={"Depth": "1", "Content-Type": "application/xml; charset=utf-8"},
                )
                resp.raise_for_status()
                raw_entries = parse_propfind_entries(resp.text)
                if raw_entries and raw_entries[0]["href"].rstrip("/") == unquote(target).rstrip("/"):
                    raw_entries = raw_entries[1:]
                entries = [
                    {
                        "name": e["name"],
                        "href": e["href"],
                        "is_dir": e["is_dir"],
                        "size": e["size"],
                        "content_type": e["content_type"],
                        "modified": e["modified"],
                    }
                    for e in raw_entries[:100]
                ]
                return format_json(
                    {"path": "/" + rel, "count": len(entries), "entries": entries},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing OxiCloud WebDAV: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_read_annotations())
    async def oxicloud_file_text_read(
        path: str,
        limit_chars: int = 6000,
        offset: int = 0,
    ) -> str:
        """Read one bounded UTF-8 text page; continue from `next_offset` (bytes) until `has_more` is false."""
        username, password = await _get_user_auth(cfg)
        rel = _safe_rel_path(path)
        if not rel:
            return "Error: file path is required."
        if not is_allowed_text_file(rel):
            return f"Refused: '{rel}' is not an allowed text file extension (read-only text guard)."
        target = f"{webdav_root}/{quote(rel, safe='/')}"
        cap_chars = max(256, min(int(limit_chars), max_chars))
        byte_offset = int(offset)
        if byte_offset < 0 or byte_offset > _MAX_BYTE_OFFSET:
            return f"Error: offset must be between 0 and {_MAX_BYTE_OFFSET}."
        span = min(max_bytes, cap_chars * 4 + 16)
        budget = max(512, max_chars - 256)
        try:
            async with _dav_client(username, password, follow_redirects=True) as client:
                window = await _read_byte_window(
                    client,
                    target,
                    offset=byte_offset,
                    want_bytes=span,
                    max_full_bytes=max_bytes,
                    probe_back=3 if byte_offset > 0 else 0,
                )
                ctype = window["content_type"]
                if not is_allowed_text_file(rel, ctype):
                    return f"Refused: content-type '{ctype}' is not text."
                data: bytes = window["data"]
                data_start: int = window["data_start"]
                total: int | None = window["total"]
                index = byte_offset - data_start
                if index < 0:
                    raise ValueError("upstream returned a byte window that does not cover the requested offset")
                if total is not None and byte_offset > total:
                    return (
                        f"Error: offset {byte_offset} is beyond the end of the file "
                        f"({total} bytes)."
                    )
                if index >= len(data):
                    if total is not None and byte_offset == total:
                        return format_json(
                            {
                                "path": "/" + rel,
                                "content": "",
                                "offset": byte_offset,
                                "next_offset": None,
                                "has_more": False,
                                "truncated": False,
                                "eof": True,
                                "total_bytes": total,
                                "chars_returned": 0,
                                "etag": window["etag"] or None,
                                "range_supported": window["range_supported"],
                                "pagination_mode": "range" if window["range_supported"] else "local-slice",
                            },
                            max_chars=max_chars,
                        )
                    raise ValueError(
                        f"offset {byte_offset} is beyond the returned byte window; "
                        "restart from offset 0 or use the previous next_offset."
                    )
                if byte_offset > 0 and (data[index] & 0xC0) == 0x80:
                    return (
                        f"Error: offset {byte_offset} is not on a UTF-8 character boundary; "
                        "use the next_offset reported by the previous page."
                    )
                text, _ = _decode_complete_utf8(data[index:])
                avail_bytes = len(data) - index
                if not text and total in (0, None) and avail_bytes == 0:
                    return "Refused: upstream resource is empty."

                def _payload(chars: int) -> tuple[dict[str, Any], int, bool]:
                    content = text[:chars]
                    returned_bytes = len(content.encode("utf-8"))
                    next_offset = byte_offset + returned_bytes
                    if total is not None:
                        has_more = next_offset < total
                    else:
                        window_full = len(data) >= (span + (3 if byte_offset > 0 else 0))
                        has_more = returned_bytes < avail_bytes or window_full
                    body = {
                        "path": "/" + rel,
                        "content": content,
                        "offset": byte_offset,
                        "next_offset": next_offset if has_more else None,
                        "has_more": has_more,
                        "truncated": has_more,
                        "eof": not has_more,
                        "total_bytes": total,
                        "chars_returned": len(content),
                        "bytes_returned": returned_bytes,
                        "limit_chars": cap_chars,
                        "etag": window["etag"] or None,
                        "range_supported": window["range_supported"],
                        "pagination_mode": "range" if window["range_supported"] else "local-slice",
                    }
                    return body, next_offset, has_more

                chars = cap_chars
                while True:
                    body, _, _ = _payload(chars)
                    rendered = json.dumps(body, ensure_ascii=False, indent=2, default=str)
                    if len(rendered) <= budget:
                        return rendered
                    if chars <= 64:
                        return "Error: the output character budget is too small to return even 64 characters."
                    chars = max(64, chars - max(64, (len(rendered) - budget) // 2))
        except _RangeNotSatisfiable as exc:
            if exc.total is not None and byte_offset >= exc.total:
                return f"Error: offset {byte_offset} is at or beyond the end of the file ({exc.total} bytes)."
            return (
                f"Error: the backend could not satisfy byte range {byte_offset}+; "
                "chunked reads require a backend that supports HTTP Range."
            )
        except Exception as exc:
            return f"Error reading OxiCloud file: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_read_annotations())
    async def oxicloud_file_bytes_read(
        path: str,
        offset: int = 0,
        length: int = _DEFAULT_BINARY_CHUNK,
    ) -> str:
        """Download one bounded binary chunk (base64) from the WebDAV drive; continue from `next_offset`."""
        username, password = await _get_user_auth(cfg)
        try:
            rel = _strict_rel_path(path)
            if "/" not in rel:
                pass  # a file at the drive root is valid
            byte_offset = int(offset)
            if byte_offset < 0 or byte_offset > _MAX_BYTE_OFFSET:
                return f"Error: offset must be between 0 and {_MAX_BYTE_OFFSET}."
            requested = max(1, min(int(length), _MAX_BINARY_CHUNK))
            budget = max(512, max_chars - 1200)
            max_chunk = max(128, (budget * 3) // 4)
            want = min(requested, max_chunk)
            target = f"{webdav_root}/{quote(rel, safe='/')}"
            async with _dav_client(username, password, follow_redirects=True) as client:
                window = await _read_byte_window(
                    client,
                    target,
                    offset=byte_offset,
                    want_bytes=want,
                    max_full_bytes=max_bytes,
                )
                data: bytes = window["data"]
                data_start: int = window["data_start"]
                total: int | None = window["total"]
                index = byte_offset - data_start
                if index < 0:
                    raise ValueError("upstream returned a byte window that does not cover the requested offset")
                if total is not None and byte_offset > total:
                    return f"Error: offset {byte_offset} is beyond the end of the file ({total} bytes)."
                if index >= len(data):
                    if total is not None and byte_offset == total:
                        chunk = b""
                    else:
                        return (
                            f"Error: offset {byte_offset} is beyond the returned byte window; "
                            "restart from offset 0 or use the previous next_offset."
                        )
                else:
                    chunk = data[index : index + want]
                next_offset = byte_offset + len(chunk)
                has_more = (next_offset < total) if total is not None else len(chunk) >= want
                ctype = str(window["content_type"] or "").split(";", 1)[0].strip()
                payload = {
                    "path": "/" + rel,
                    "filename": rel.rsplit("/", 1)[-1],
                    "mime_type": ctype or "application/octet-stream",
                    "etag": window["etag"] or None,
                    "offset": byte_offset,
                    "next_offset": next_offset if has_more else None,
                    "has_more": has_more,
                    "eof": not has_more,
                    "total_bytes": total,
                    "length": len(chunk),
                    "requested_length": requested,
                    "encoding": "base64",
                    "content_base64": base64.b64encode(chunk).decode("ascii"),
                    "range_supported": window["range_supported"],
                    "pagination_mode": "range" if window["range_supported"] else "local-slice",
                }
                rendered = json.dumps(payload, ensure_ascii=False, indent=2, default=str)
                if len(rendered) > max_chars:
                    return (
                        "Error: the encoded chunk does not fit the output budget; "
                        "request a smaller length."
                    )
                return rendered
        except _RangeNotSatisfiable as exc:
            if exc.total is not None and int(offset) >= exc.total:
                return f"Error: offset {int(offset)} is at or beyond the end of the file ({exc.total} bytes)."
            return (
                "Error: the backend could not satisfy the requested byte range; "
                "chunked downloads require a backend that supports HTTP Range."
            )
        except Exception as exc:
            return f"Error reading OxiCloud file bytes: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_read_annotations())
    async def oxicloud_files_search(
        query: str,
        path: str = "",
        max_depth: int = 3,
        max_directories: int = 50,
        limit: int = 25,
        offset: int = 0,
    ) -> str:
        """Search file and folder names under an explicit, bounded WebDAV scope (Depth: 1 walk)."""
        username, password = await _get_user_auth(cfg)
        try:
            name_query = _single_line(query, "query", 128, required=True).casefold()
            rel = _strict_rel_path(path) if (path or "").strip() else ""
            depth_limit = max(1, min(int(max_depth), _SEARCH_MAX_DEPTH))
            directory_limit = max(1, min(int(max_directories), _SEARCH_MAX_DIRECTORIES))
            page_limit = max(1, min(int(limit), _SEARCH_MAX_LIMIT))
            page_offset = max(0, min(int(offset), _SEARCH_MAX_OFFSET))
            need = page_offset + page_limit + 1
            scope = "/" + rel if rel else "/"

            async with _dav_client(username, password, follow_redirects=True) as client:
                queue: deque[tuple[str, int]] = deque([(rel, 0)])
                matches: list[dict[str, Any]] = []
                directories_scanned = 0
                entries_scanned = 0
                depth_limited = False

                while queue and directories_scanned < directory_limit and len(matches) < need:
                    if entries_scanned >= _SEARCH_MAX_ENTRIES:
                        break
                    current_rel, current_depth = queue.popleft()
                    target = (
                        f"{webdav_root}/{quote(current_rel, safe='/')}/"
                        if current_rel
                        else f"{webdav_root}/"
                    )
                    resp = await client.request(
                        "PROPFIND",
                        target,
                        content=_PROPFIND_BODY.encode("utf-8"),
                        headers={"Depth": "1", "Content-Type": "application/xml; charset=utf-8"},
                    )
                    if resp.status_code == 404:
                        if current_rel == rel:
                            raise ValueError(f"search scope '{scope}' was not found")
                        continue
                    if resp.status_code in (403, 405):
                        if current_rel == rel:
                            raise ValueError(f"search scope '{scope}' cannot be listed (HTTP {resp.status_code})")
                        continue
                    resp.raise_for_status()
                    directories_scanned += 1
                    self_path = unquote(target).rstrip("/")
                    children: list[tuple[str, dict[str, Any]]] = []
                    for entry in parse_propfind_entries(resp.text):
                        href = str(entry.get("href") or "")
                        if not href or href.rstrip("/") == self_path:
                            continue
                        try:
                            inside = _require_within(href, webdav_root, "search result path")
                        except ValueError:
                            # A server href outside the configured root is never returned.
                            continue
                        child_rel = inside.lstrip("/")
                        if not child_rel.startswith(webdav_root.strip("/") + "/") and child_rel != webdav_root.strip("/"):
                            continue
                        child_rel = child_rel[len(webdav_root.strip("/")) :].lstrip("/")
                        if not child_rel:
                            continue
                        # Depth: 1 responses may only contain immediate children of
                        # the queried directory, preserving the requested search scope.
                        if posixpath.dirname(child_rel) != current_rel:
                            continue
                        children.append((child_rel, entry))
                    children.sort(key=lambda item: item[0])
                    for child_rel, entry in children:
                        entries_scanned += 1
                        if entries_scanned > _SEARCH_MAX_ENTRIES:
                            break
                        child_name = child_rel.rsplit("/", 1)[-1]
                        if name_query in child_name.casefold():
                            matches.append(
                                {
                                    "path": "/" + child_rel,
                                    "name": child_name,
                                    "is_dir": bool(entry.get("is_dir")),
                                    "size": entry.get("size"),
                                    "content_type": entry.get("content_type"),
                                    "modified": entry.get("modified"),
                                    "etag": entry.get("etag"),
                                }
                            )
                            if len(matches) >= need:
                                break
                        if entry.get("is_dir"):
                            if current_depth + 1 < depth_limit:
                                queue.append((child_rel, current_depth + 1))
                            else:
                                depth_limited = True
                    if len(matches) >= need:
                        break

            page = matches[page_offset : page_offset + page_limit]
            has_more = len(matches) > page_offset + len(page)
            if has_more:
                stopped_reason = "page_full"
            elif queue and (directories_scanned >= directory_limit or entries_scanned >= _SEARCH_MAX_ENTRIES):
                stopped_reason = "budget"
            else:
                stopped_reason = "complete"
            scan_truncated = stopped_reason == "budget"
            payload = {
                "query": query.strip(),
                "scope": scope,
                "max_depth": depth_limit,
                "max_directories": directory_limit,
                "directories_scanned": directories_scanned,
                "entries_scanned": entries_scanned,
                "offset": page_offset,
                "limit": page_limit,
                "count": len(page),
                "matches_found": len(matches),
                "has_more": has_more,
                "next_offset": page_offset + len(page) if has_more else None,
                "scan_truncated": scan_truncated,
                "depth_limited": depth_limited,
                "scope_complete": stopped_reason == "complete" and not depth_limited,
                "stopped_reason": stopped_reason,
                "results": page,
            }
            return format_json(payload, max_chars=max_chars)
        except Exception as exc:
            return f"Error searching OxiCloud files: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_read_annotations())
    async def oxicloud_calendars_list() -> str:
        """List the logged-in user's CalDAV calendar collections with usable collection paths."""
        username, password = await _get_user_auth(cfg)
        try:
            async with _dav_client(username, password) as client:
                collections = await _listed_collections(
                    client,
                    _discovery_roots(username, caldav_root),
                    "calendar",
                    caldav_root,
                    "calendar collection path",
                )
            return format_json(
                {"count": len(collections), "calendars": collections[:50]},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error listing OxiCloud calendars: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_read_annotations())
    async def oxicloud_events_find(
        calendar_path: str = "",
        uid: str = "",
        start_date: str = "",
        end_date: str = "",
        limit: int = 50,
    ) -> str:
        """Find CalDAV events with resource paths and ETags for later update or delete."""
        username, password = await _get_user_auth(cfg)
        try:
            uid_want = _single_line(uid, "uid", 128)
            start_ymd = _single_line(start_date, "start_date", 32) or "0000-01-01"
            end_ymd = _single_line(end_date, "end_date", 32) or "9999-12-31"
            if start_ymd != "0000-01-01" and not _DATE_ONLY_RE.fullmatch(start_ymd):
                raise ValueError("start_date must be YYYY-MM-DD.")
            if end_ymd != "9999-12-31" and not _DATE_ONLY_RE.fullmatch(end_ymd):
                raise ValueError("end_date must be YYYY-MM-DD.")
            cap = max(1, min(int(limit), 100))
            report_xml = """<?xml version="1.0" encoding="utf-8" ?>
<c:calendar-query xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:prop><d:getetag/><c:calendar-data/></d:prop>
  <c:filter><c:comp-filter name="VCALENDAR"><c:comp-filter name="VEVENT"/></c:comp-filter></c:filter>
</c:calendar-query>"""
            async with _dav_client(username, password) as client:
                if calendar_path.strip():
                    targets = [
                        _collection_target(calendar_path, caldav_root, "calendar_path")
                    ]
                else:
                    collections = await _listed_collections(
                        client,
                        _discovery_roots(username, caldav_root),
                        "calendar",
                        caldav_root,
                        "calendar collection path",
                    )
                    targets = [c["path"] for c in collections]

                found: list[dict[str, Any]] = []
                for target in targets[:10]:
                    resp = await client.request(
                        "REPORT",
                        _dav_target(target),
                        content=report_xml.encode("utf-8"),
                        headers={"Depth": "1", "Content-Type": "application/xml; charset=utf-8"},
                    )
                    resp.raise_for_status()
                    root = ET.fromstring(resp.text)
                    for node in root.findall("d:response", _NS):
                        href = node.findtext("d:href", default="", namespaces=_NS)
                        etag = node.findtext("d:propstat/d:prop/d:getetag", default="", namespaces=_NS).strip()
                        cd = node.find("d:propstat/d:prop/c:calendar-data", _NS)
                        if not href or cd is None or not cd.text:
                            continue
                        try:
                            resource_path = _resource_target(
                                _server_href_path(href), caldav_root, ".ics", "event resource path"
                            )
                        except ValueError:
                            continue
                        for ev in parse_ics_events(cd.text):
                            if uid_want and str(ev.get("uid", "")) != uid_want:
                                continue
                            if not _event_in_range(ev, start_ymd, end_ymd):
                                continue
                            found.append(
                                {
                                    "resource_path": resource_path,
                                    "etag": etag or None,
                                    "uid": ev.get("uid"),
                                    "summary": ev.get("summary"),
                                    "dtstart": ev.get("dtstart"),
                                    "dtend": ev.get("dtend"),
                                    "location": ev.get("location"),
                                    "calendar_path": target,
                                }
                            )
                            if len(found) >= cap:
                                break
                        if len(found) >= cap:
                            break
                    if len(found) >= cap:
                        break
            return format_json(
                {"count": len(found), "limit": cap, "events": found[:cap]},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error finding OxiCloud events: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_read_annotations())
    async def oxicloud_event_get(resource_path: str) -> str:
        """Read a raw iCalendar event and its ETag from the logged-in user's CalDAV calendars."""
        username, password = await _get_user_auth(cfg)
        try:
            target = _resource_target(resource_path, caldav_root, ".ics", "resource_path")
            async with _dav_client(username, password) as client:
                content, etag = await _fetch_dav_text(
                    client, _dav_target(target), max_bytes, expected_suffix=".ics"
                )
            return format_json(
                {
                    "resource_path": target,
                    "etag": etag or None,
                    "content": truncate_text(content, max_chars=max_chars),
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error reading OxiCloud event: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_read_annotations())
    async def oxicloud_addressbooks_list() -> str:
        """List the logged-in user's CardDAV address books with usable collection paths."""
        username, password = await _get_user_auth(cfg)
        try:
            async with _dav_client(username, password) as client:
                books = await _listed_collections(
                    client,
                    _discovery_roots(username, carddav_root),
                    "addressbook",
                    carddav_root,
                    "address book path",
                )
            enriched: list[dict[str, Any]] = []
            for book in books[:50]:
                entry: dict[str, Any] = dict(book)
                try:
                    entry["id"] = _collection_id_from_path(
                        str(book.get("path") or ""), carddav_root, "address book path"
                    )
                except ValueError:
                    entry["id"] = None
                enriched.append(entry)
            return format_json({"count": len(enriched), "addressbooks": enriched}, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing OxiCloud address books: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_read_annotations())
    async def oxicloud_contacts_find(
        addressbook_path: str = "",
        query: str = "",
        limit: int = 50,
    ) -> str:
        """Find CardDAV contacts with resource paths and ETags for later update or delete."""
        username, password = await _get_user_auth(cfg)
        try:
            q = _single_line(query, "query", 200).lower()
            cap = max(1, min(int(limit), 100))
            report_xml = """<?xml version="1.0" encoding="utf-8" ?>
<card:addressbook-query xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav">
  <d:prop><d:getetag/><card:address-data/></d:prop>
</card:addressbook-query>"""
            async with _dav_client(username, password) as client:
                if addressbook_path.strip():
                    targets = [
                        _collection_target(addressbook_path, carddav_root, "addressbook_path")
                    ]
                else:
                    books = await _listed_collections(
                        client,
                        _discovery_roots(username, carddav_root),
                        "addressbook",
                        carddav_root,
                        "address book path",
                    )
                    targets = [b["path"] for b in books]

                found: list[dict[str, Any]] = []
                for target in targets[:10]:
                    resp = await client.request(
                        "REPORT",
                        _dav_target(target),
                        content=report_xml.encode("utf-8"),
                        headers={"Depth": "1", "Content-Type": "application/xml; charset=utf-8"},
                    )
                    resp.raise_for_status()
                    root = ET.fromstring(resp.text)
                    for node in root.findall("d:response", _NS):
                        href = node.findtext("d:href", default="", namespaces=_NS)
                        etag = node.findtext("d:propstat/d:prop/d:getetag", default="", namespaces=_NS).strip()
                        ad = node.find("d:propstat/d:prop/card:address-data", _NS)
                        if not href or ad is None or not ad.text:
                            continue
                        try:
                            resource_path = _resource_target(
                                _server_href_path(href), carddav_root, ".vcf", "contact resource path"
                            )
                        except ValueError:
                            continue
                        for card in parse_vcards(ad.text):
                            hay = " ".join(
                                [
                                    str(card.get("name", "")),
                                    str(card.get("org", "")),
                                    " ".join(card.get("emails", [])),
                                    " ".join(card.get("phones", [])),
                                    str(card.get("note", "")),
                                ]
                            ).lower()
                            if q and q not in hay:
                                continue
                            found.append(
                                {
                                    "resource_path": resource_path,
                                    "etag": etag or None,
                                    "name": card.get("name"),
                                    "org": card.get("org"),
                                    "emails": card.get("emails", []),
                                    "phones": card.get("phones", []),
                                    "addressbook_path": target,
                                }
                            )
                            if len(found) >= cap:
                                break
                        if len(found) >= cap:
                            break
                    if len(found) >= cap:
                        break
            return format_json(
                {"count": len(found), "limit": cap, "contacts": found[:cap]},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error finding OxiCloud contacts: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_read_annotations())
    async def oxicloud_contact_get(resource_path: str) -> str:
        """Read a raw vCard contact and its ETag from the logged-in user's CardDAV address books."""
        username, password = await _get_user_auth(cfg)
        try:
            target = _resource_target(resource_path, carddav_root, ".vcf", "resource_path")
            async with _dav_client(username, password) as client:
                content, etag = await _fetch_dav_text(
                    client, _dav_target(target), max_bytes, expected_suffix=".vcf"
                )
            return format_json(
                {
                    "resource_path": target,
                    "etag": etag or None,
                    "content": truncate_text(content, max_chars=max_chars),
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error reading OxiCloud contact: {sanitize_error(exc, (password,))}"

    async def _rest_list(
        client: httpx.AsyncClient,
        path: str,
        *,
        action: str,
        params: dict[str, Any] | None = None,
    ) -> list[dict[str, Any]]:
        resp = await client.get(path, params=params or None)
        if resp.status_code == 404:
            raise ValueError(f"{action}: the address book was not found")
        resp.raise_for_status()
        data = resp.json()
        if not isinstance(data, list):
            raise ValueError(f"{action}: upstream returned an unexpected response shape")
        return [item for item in data if isinstance(item, dict)]

    async def _contact_books(
        client: httpx.AsyncClient,
        addressbook_path: str,
        username: str,
    ) -> list[dict[str, str]]:
        if addressbook_path.strip():
            path = _collection_target(addressbook_path, carddav_root, "addressbook_path")
            name = path.rstrip("/").rsplit("/", 1)[-1]
            return [{"path": path, "name": name}]
        return await _listed_collections(
            client,
            _discovery_roots(username, carddav_root),
            "addressbook",
            carddav_root,
            "address book path",
        )

    @mcp.tool(annotations=_read_annotations())
    async def oxicloud_contacts_list(
        addressbook_path: str = "",
        group: str = "",
        category: str = "",
        query: str = "",
        limit: int = 25,
        offset: int = 0,
    ) -> str:
        """List full CardDAV contacts with resource IDs, paths and ETags; filter by contact group (category)."""
        username, password = await _get_user_auth(cfg)
        try:
            q = _single_line(query, "query", 200)
            group_filter = _single_line(group or category, "group", 128)
            page_limit = max(1, min(int(limit), 100))
            page_offset = max(0, min(int(offset), 5000))
            async with _dav_client(username, password, follow_redirects=True) as client:
                books = await _contact_books(client, addressbook_path, username)
                if not books:
                    raise ValueError("No CardDAV address books were discovered for this user.")
                books = books[:10]
                contacts: list[dict[str, Any]] = []
                seen: set[tuple[str, str]] = set()
                total: int | None = None
                scan_truncated = False
                groups_matched = 0
                group_filtered = bool(group_filter)

                def _collect(rows: list[dict[str, Any]], book: dict[str, str], book_id: str) -> None:
                    for row in rows:
                        if q and q.lower() not in _contact_haystack(row):
                            continue
                        key = (book_id, str(row.get("id") or row.get("uid") or ""))
                        if key in seen:
                            continue
                        seen.add(key)
                        contacts.append(
                            _contact_summary(
                                row,
                                carddav_root=carddav_root,
                                book_id=book_id,
                                book_path=book["path"],
                            )
                        )

                if group_filter:
                    wanted = group_filter.casefold()
                    candidates: list[tuple[dict[str, Any], dict[str, str], str, list[dict[str, Any]]]] = []
                    for book in books:
                        book_id = _collection_id_from_path(book["path"], carddav_root, "addressbook_path")
                        groups = await _rest_list(
                            client,
                            f"/api/address-books/{quote(book_id, safe='')}/groups",
                            action="listing contact groups",
                        )
                        for item in groups:
                            name = str(item.get("name") or "")
                            if str(item.get("id") or "") == group_filter or name.casefold() == wanted:
                                candidates.append((item, book, book_id, groups))
                    groups_matched = len(candidates)
                    if not candidates:
                        available: list[str] = []
                        for book in books:
                            book_id = _collection_id_from_path(book["path"], carddav_root, "addressbook_path")
                            groups = await _rest_list(
                                client,
                                f"/api/address-books/{quote(book_id, safe='')}/groups",
                                action="listing contact groups",
                            )
                            available.extend(str(g.get("name") or "") for g in groups)
                        names = ", ".join(sorted({n for n in available if n})[:20]) or "none"
                        raise ValueError(
                            f"contact group '{group_filter}' was not found; available groups: {names}"
                        )
                    for item, book, book_id, _ in candidates:
                        group_id = str(item.get("id") or "")
                        rows = await _rest_list(
                            client,
                            f"/api/address-books/{quote(book_id, safe='')}/groups/"
                            f"{quote(group_id, safe='')}/contacts",
                            action="listing contacts in the group",
                        )
                        _collect(rows, book, book_id)
                    total = len(contacts)
                    page = contacts[page_offset : page_offset + page_limit]
                    has_more = page_offset + len(page) < total
                    next_offset = page_offset + len(page) if has_more else None
                elif addressbook_path.strip():
                    book = books[0]
                    book_id = _collection_id_from_path(book["path"], carddav_root, "addressbook_path")
                    rows = await _rest_list(
                        client,
                        f"/api/address-books/{quote(book_id, safe='')}/contacts",
                        action="listing contacts",
                        params={
                            "limit": page_limit + 1,
                            "offset": page_offset,
                            **({"search": q} if q else {}),
                        },
                    )
                    total = None
                    _collect(rows[:page_limit], book, book_id)
                    page = contacts
                    has_more = len(rows) > page_limit
                    next_offset = page_offset + len(page) if has_more else None
                else:
                    cap = min(500, page_offset + page_limit + 1)
                    for book in books:
                        book_id = _collection_id_from_path(book["path"], carddav_root, "addressbook_path")
                        rows = await _rest_list(
                            client,
                            f"/api/address-books/{quote(book_id, safe='')}/contacts",
                            action="listing contacts",
                            params={"limit": cap, **({"search": q} if q else {})},
                        )
                        if len(rows) >= cap:
                            scan_truncated = True
                        _collect(rows, book, book_id)
                    total = None if scan_truncated else len(contacts)
                    page = contacts[page_offset : page_offset + page_limit]
                    has_more = (page_offset + len(page) < len(contacts)) or scan_truncated
                    next_offset = page_offset + len(page) if has_more else None

            payload = {
                "addressbook_path": addressbook_path.strip() or None,
                "group": group_filter or None,
                "group_filtered": group_filtered,
                "groups_matched": groups_matched,
                "query": q or None,
                "count": len(page),
                "offset": page_offset,
                "limit": page_limit,
                "total": total,
                "has_more": has_more,
                "next_offset": next_offset,
                "books_queried": len(books),
                "scan_truncated": scan_truncated,
                "contacts": page,
            }
            return format_json(payload, max_chars=max_chars)
        except Exception as exc:
            return f"Error listing OxiCloud contacts: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_read_annotations())
    async def oxicloud_contact_groups_list(
        addressbook_path: str = "",
        limit: int = 50,
        offset: int = 0,
    ) -> str:
        """List OxiCloud contact groups (categories) per address book with their group IDs."""
        username, password = await _get_user_auth(cfg)
        try:
            page_limit = max(1, min(int(limit), 100))
            page_offset = max(0, min(int(offset), 1000))
            async with _dav_client(username, password, follow_redirects=True) as client:
                books = await _contact_books(client, addressbook_path, username)
                if not books:
                    raise ValueError("No CardDAV address books were discovered for this user.")
                groups: list[dict[str, Any]] = []
                for book in books[:10]:
                    book_id = _collection_id_from_path(book["path"], carddav_root, "addressbook_path")
                    if book_id == "system":
                        continue
                    rows = await _rest_list(
                        client,
                        f"/api/address-books/{quote(book_id, safe='')}/groups",
                        action="listing contact groups",
                    )
                    groups.extend(_group_summary(row, book_path=book["path"]) for row in rows)
            page = groups[page_offset : page_offset + page_limit]
            return format_json(
                {
                    "addressbook_path": addressbook_path.strip() or None,
                    "count": len(page),
                    "total": len(groups),
                    "offset": page_offset,
                    "limit": page_limit,
                    "has_more": page_offset + len(page) < len(groups),
                    "next_offset": page_offset + len(page) if page_offset + len(page) < len(groups) else None,
                    "books_queried": len(books[:10]),
                    "groups": page,
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error listing OxiCloud contact groups: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_read_annotations())
    async def oxicloud_file_stat_get(path: str) -> str:
        """Get size, content type, modification time and ETag for a WebDAV file (read-only)."""
        username, password = await _get_user_auth(cfg)
        try:
            rel = _strict_rel_path(path)
            target = f"{webdav_root}/{quote(rel, safe='/')}"
            body = """<?xml version="1.0" encoding="utf-8" ?>
<d:propfind xmlns:d="DAV:">
  <d:prop><d:displayname/><d:resourcetype/><d:getcontentlength/><d:getlastmodified/><d:getcontenttype/><d:getetag/></d:prop>
</d:propfind>"""
            async with _dav_client(username, password) as client:
                resp = await client.request(
                    "PROPFIND",
                    target,
                    content=body.encode("utf-8"),
                    headers={"Depth": "0", "Content-Type": "application/xml; charset=utf-8"},
                )
                resp.raise_for_status()
                entries = parse_propfind_entries(resp.text)
                if not entries:
                    raise ValueError("Upstream returned no properties for this path.")
                entry = entries[0]
            return format_json(
                {
                    "path": "/" + rel,
                    "etag": entry.get("etag"),
                    "size": entry.get("size"),
                    "content_type": entry.get("content_type"),
                    "modified": entry.get("modified"),
                    "is_dir": entry.get("is_dir"),
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error stating OxiCloud file: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=False, idempotent=False))
    async def oxicloud_event_create(
        calendar_path: str,
        summary: str,
        start: str,
        end: str = "",
        description: str = "",
        location: str = "",
        uid: str = "",
        resource_name: str = "",
    ) -> str:
        """Create a CalDAV event with If-None-Match: * and return its UID-based path.

        resource_name selects the initial PUT URL; OxiCloud subsequently addresses
        the stored event by its body UID, so the returned path may differ.
        """
        username, password = await _get_user_auth(cfg)
        try:
            collection = _collection_target(calendar_path, caldav_root, "calendar_path")
            title = _single_line(summary, "summary", 512, required=True)
            desc = _multiline(description, "description", 4096)
            room = _single_line(location, "location", 512)
            event_uid = _single_line(uid, "uid", 128) or f"{uuid.uuid4()}@ilnmors-mcp"
            canonical_path = _uid_resource_path(collection, event_uid, ".ics", caldav_root)
            name = _resource_name(resource_name, ".ics")
            if not name.lower().endswith(".ics"):
                raise ValueError("resource_name must end with .ics.")
            body = _build_ics(
                summary=title,
                start=start,
                end=end,
                description=desc,
                location=room,
                uid=event_uid,
            )
            if len(body.encode("utf-8")) > max_bytes:
                raise ValueError(f"event body exceeds the {max_bytes}-byte text limit.")
            target = _collection_target(collection, caldav_root, "calendar_path").rstrip("/") + "/" + quote(name, safe="")
            async with _dav_client(username, password) as client:
                resp = await client.request(
                    "PUT",
                    _dav_target(target),
                    content=body.encode("utf-8"),
                    headers={
                        "Content-Type": "text/calendar; charset=utf-8",
                        "If-None-Match": "*",
                    },
                )
                _check_write_response(resp, "create event")
                etag = _etag_value(resp.headers.get("etag", ""))
            return format_json(
                {
                    "created": True,
                    "resource_path": canonical_path,
                    "uid": event_uid,
                    "etag": etag or None,
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error creating OxiCloud event: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def oxicloud_event_update(
        resource_path: str,
        summary: str | None = None,
        start: str | None = None,
        end: str | None = None,
        description: str | None = None,
        location: str | None = None,
        etag: str = "",
    ) -> str:
        """Update event fields in place, preserving unmanaged iCalendar properties; sends If-Match when etag is given."""
        username, password = await _get_user_auth(cfg)
        try:
            target = _resource_target(resource_path, caldav_root, ".ics", "resource_path")
            if all(value is None for value in (summary, start, end, description, location)):
                raise ValueError("Provide at least one field to update.")
            lines: dict[str, str] = {}
            if summary is not None:
                value = _ics_escape(_single_line(summary, "summary", 512, required=True))
                lines["SUMMARY"] = f"SUMMARY:{value}"
            if start is not None:
                dtstart, params, _ = _ics_dt(start, "start")
                lines["DTSTART"] = f"DTSTART{params}:{dtstart}"
            if end is not None:
                dtend, params, _ = _ics_dt(end, "end")
                lines["DTEND"] = f"DTEND{params}:{dtend}"
            if description is not None:
                value = _ics_escape(_multiline(description, "description", 4096))
                lines["DESCRIPTION"] = f"DESCRIPTION:{value}"
            if location is not None:
                value = _ics_escape(_single_line(location, "location", 512))
                lines["LOCATION"] = f"LOCATION:{value}"
            headers: dict[str, str] = {"Content-Type": "text/calendar; charset=utf-8"}
            match = _etag_value(etag)
            if match:
                headers["If-Match"] = match
            async with _dav_client(username, password) as client:
                current, current_etag = await _fetch_dav_text(
                    client, _dav_target(target), max_bytes, expected_suffix=".ics"
                )
                updated = _replace_event_props(current, lines)
                if len(updated.encode("utf-8")) > max_bytes:
                    raise ValueError(f"event body exceeds the {max_bytes}-byte text limit.")
                resp = await client.request(
                    "PUT",
                    _dav_target(target),
                    content=updated.encode("utf-8"),
                    headers=headers,
                )
                _check_write_response(resp, "update event")
                new_etag = _etag_value(resp.headers.get("etag", "")) or current_etag
            return format_json(
                {
                    "updated": True,
                    "resource_path": target,
                    "etag": new_etag or None,
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error updating OxiCloud event: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def oxicloud_event_delete(resource_path: str, etag: str = "") -> str:
        """Delete a CalDAV event, sending If-Match when an ETag is supplied."""
        username, password = await _get_user_auth(cfg)
        try:
            target = _resource_target(resource_path, caldav_root, ".ics", "resource_path")
            headers: dict[str, str] = {}
            match = _etag_value(etag)
            if match:
                headers["If-Match"] = match
            async with _dav_client(username, password) as client:
                resp = await client.request("DELETE", _dav_target(target), headers=headers)
                _check_write_response(resp, "delete event")
            return format_json(
                {"deleted": True, "resource_path": target},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error deleting OxiCloud event: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=False, idempotent=False))
    async def oxicloud_contact_create(
        addressbook_path: str,
        name: str,
        email: str = "",
        phone: str = "",
        org: str = "",
        note: str = "",
        uid: str = "",
        resource_name: str = "",
    ) -> str:
        """Create a CardDAV contact with If-None-Match: * and return its UID-based path.

        resource_name selects the initial PUT URL; OxiCloud subsequently addresses
        the stored contact by its body UID, so the returned path may differ.
        """
        username, password = await _get_user_auth(cfg)
        try:
            collection = _collection_target(addressbook_path, carddav_root, "addressbook_path")
            full_name = _single_line(name, "name", 512, required=True)
            email_value = _single_line(email, "email", 320)
            phone_value = _single_line(phone, "phone", 128)
            org_value = _single_line(org, "org", 512)
            note_value = _multiline(note, "note", 4096)
            card_uid = _single_line(uid, "uid", 128) or str(uuid.uuid4())
            canonical_path = _uid_resource_path(collection, card_uid, ".vcf", carddav_root)
            resource = _resource_name(resource_name, ".vcf")
            lines = [
                "BEGIN:VCARD",
                "VERSION:4.0",
                f"UID:{_vcard_escape(card_uid)}",
                f"FN:{_vcard_escape(full_name)}",
            ]
            if org_value:
                lines.append(f"ORG:{_vcard_escape(org_value)}")
            if email_value:
                lines.append(f"EMAIL:{_vcard_escape(email_value)}")
            if phone_value:
                lines.append(f"TEL:{_vcard_escape(phone_value)}")
            if note_value:
                lines.append(f"NOTE:{_vcard_escape(note_value)}")
            lines.append("END:VCARD")
            body = "\r\n".join(lines) + "\r\n"
            if len(body.encode("utf-8")) > max_bytes:
                raise ValueError(f"contact body exceeds the {max_bytes}-byte text limit.")
            target = collection.rstrip("/") + "/" + quote(resource, safe="")
            async with _dav_client(username, password) as client:
                resp = await client.request(
                    "PUT",
                    _dav_target(target),
                    content=body.encode("utf-8"),
                    headers={
                        "Content-Type": "text/vcard; charset=utf-8",
                        "If-None-Match": "*",
                    },
                )
                _check_write_response(resp, "create contact")
                etag = _etag_value(resp.headers.get("etag", ""))
            return format_json(
                {
                    "created": True,
                    "resource_path": canonical_path,
                    "uid": card_uid,
                    "etag": etag or None,
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error creating OxiCloud contact: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def oxicloud_contact_update(
        resource_path: str,
        name: str | None = None,
        email: str | None = None,
        phone: str | None = None,
        org: str | None = None,
        note: str | None = None,
        etag: str = "",
    ) -> str:
        """Update contact fields in place, preserving unmanaged vCard properties; sends If-Match when etag is given."""
        username, password = await _get_user_auth(cfg)
        try:
            target = _resource_target(resource_path, carddav_root, ".vcf", "resource_path")
            if all(value is None for value in (name, email, phone, org, note)):
                raise ValueError("Provide at least one field to update.")
            replacements: dict[str, list[str]] = {}
            if name is not None:
                replacements["FN"] = [_vcard_escape(_single_line(name, "name", 512, required=True))]
            if email is not None:
                value = _single_line(email, "email", 320)
                replacements["EMAIL"] = [_vcard_escape(value)] if value else []
            if phone is not None:
                value = _single_line(phone, "phone", 128)
                replacements["TEL"] = [_vcard_escape(value)] if value else []
            if org is not None:
                value = _single_line(org, "org", 512)
                replacements["ORG"] = [_vcard_escape(value)] if value else []
            if note is not None:
                value = _multiline(note, "note", 4096)
                replacements["NOTE"] = [_vcard_escape(value)] if value else []
            headers: dict[str, str] = {"Content-Type": "text/vcard; charset=utf-8"}
            match = _etag_value(etag)
            if match:
                headers["If-Match"] = match
            async with _dav_client(username, password) as client:
                current, current_etag = await _fetch_dav_text(
                    client, _dav_target(target), max_bytes, expected_suffix=".vcf"
                )
                # Keep existing FN when callers only change other fields.
                if "FN" not in replacements:
                    for card in parse_vcards(current):
                        if card.get("name"):
                            replacements["FN"] = [_vcard_escape(str(card["name"]))]
                        break
                updated = _replace_vcard_props(current, replacements)
                if len(updated.encode("utf-8")) > max_bytes:
                    raise ValueError(f"contact body exceeds the {max_bytes}-byte text limit.")
                resp = await client.request(
                    "PUT",
                    _dav_target(target),
                    content=updated.encode("utf-8"),
                    headers=headers,
                )
                _check_write_response(resp, "update contact")
                new_etag = _etag_value(resp.headers.get("etag", "")) or current_etag
            return format_json(
                {
                    "updated": True,
                    "resource_path": target,
                    "etag": new_etag or None,
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error updating OxiCloud contact: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def oxicloud_contact_delete(resource_path: str, etag: str = "") -> str:
        """Delete a CardDAV contact, sending If-Match when an ETag is supplied."""
        username, password = await _get_user_auth(cfg)
        try:
            target = _resource_target(resource_path, carddav_root, ".vcf", "resource_path")
            headers: dict[str, str] = {}
            match = _etag_value(etag)
            if match:
                headers["If-Match"] = match
            async with _dav_client(username, password) as client:
                resp = await client.request("DELETE", _dav_target(target), headers=headers)
                _check_write_response(resp, "delete contact")
            return format_json(
                {"deleted": True, "resource_path": target},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error deleting OxiCloud contact: {sanitize_error(exc, (password,))}"

    async def _write_binary_file(path: str, content_base64: str, mime_type: str, etag: str | None) -> str:
        username, password = await _get_user_auth(cfg)
        try:
            rel = _strict_rel_path(path)
            encoded_limit = 4 * ((max_bytes + 2) // 3)
            if len(content_base64) > encoded_limit:
                raise ValueError(f"content_base64 exceeds the {encoded_limit}-character encoded input limit.")
            try:
                data = base64.b64decode(content_base64, validate=True)
            except (ValueError, binascii.Error) as exc:
                raise ValueError("content_base64 must be strict standard base64 without whitespace.") from exc
            if base64.b64encode(data).decode("ascii") != content_base64:
                raise ValueError("content_base64 must use canonical base64 padding.")
            if len(data) > max_bytes:
                raise ValueError(f"binary content exceeds the {max_bytes}-byte limit.")
            # A media type only, with no parameters or control characters, is
            # sufficient for binary uploads and cannot inject another header.
            if len(mime_type) > 255 or not re.fullmatch(r"[A-Za-z0-9!#$&^_.+-]+/[A-Za-z0-9!#$&^_.+-]+", mime_type):
                raise ValueError("mime_type must be a plain ASCII type/subtype without parameters or control characters.")
            headers = {"Content-Type": mime_type}
            if etag is None:
                headers["If-None-Match"] = "*"
            else:
                match = _etag_value(etag)
                if not match or match == "*" or not re.fullmatch(r'"[\x21\x23-\x7e]*"', match):
                    raise ValueError("etag must be a specific strong quoted ETag from a previous read.")
                headers["If-Match"] = match
            target = f"{webdav_root}/{quote(rel, safe='/')}"
            async with _dav_client(username, password) as client:
                resp = await client.request("PUT", target, content=data, headers=headers)
                _check_write_response(resp, "write binary file")
                new_etag = _etag_value(resp.headers.get("etag", ""))
            return format_json({"path": "/" + rel, "etag": new_etag or None,
                                "bytes": len(data), "sha256": hashlib.sha256(data).hexdigest()}, max_chars=max_chars)
        except Exception as exc:
            return f"Error writing OxiCloud binary file: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=False, idempotent=False))
    async def oxicloud_file_bytes_create(path: str, content_base64: str, mime_type: str = "application/octet-stream") -> str:
        """Create a binary file from strict base64 with If-None-Match: *; never overwrite.

        Payload bytes must fit the configured webdav_max_bytes limit. mime_type
        is a plain type/subtype.
        """
        return await _write_binary_file(path, content_base64, mime_type, None)

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def oxicloud_file_bytes_update(path: str, content_base64: str, etag: str, mime_type: str = "application/octet-stream") -> str:
        """Replace a binary file from strict base64 using a required strong quoted ETag.

        Sends If-Match, refusing a changed resource. Payload bytes must fit the
        configured webdav_max_bytes limit; mime_type is a plain type/subtype.
        """
        return await _write_binary_file(path, content_base64, mime_type, etag)

    @mcp.tool(annotations=_write_annotations(destructive=False, idempotent=False))
    async def oxicloud_file_text_create(path: str, content: str) -> str:
        """Create a UTF-8 text file under the WebDAV root with If-None-Match: * (never overwrites)."""
        username, password = await _get_user_auth(cfg)
        try:
            rel = _strict_rel_path(path)
            if not is_allowed_text_file(rel):
                raise ValueError(f"'{rel}' is not an allowed text file extension.")
            data = _text_content(content, "content", max_bytes)
            target = f"{webdav_root}/{quote(rel, safe='/')}"
            async with _dav_client(username, password) as client:
                resp = await client.request(
                    "PUT",
                    target,
                    content=data,
                    headers={
                        "Content-Type": "text/plain; charset=utf-8",
                        "If-None-Match": "*",
                    },
                )
                _check_write_response(resp, "create text file")
                etag = _etag_value(resp.headers.get("etag", ""))
            return format_json(
                {"created": True, "path": "/" + rel, "etag": etag or None},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error creating OxiCloud text file: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def oxicloud_file_text_update(path: str, content: str, etag: str = "") -> str:
        """Replace a UTF-8 text file, sending If-Match when an ETag is supplied."""
        username, password = await _get_user_auth(cfg)
        try:
            rel = _strict_rel_path(path)
            if not is_allowed_text_file(rel):
                raise ValueError(f"'{rel}' is not an allowed text file extension.")
            data = _text_content(content, "content", max_bytes)
            target = f"{webdav_root}/{quote(rel, safe='/')}"
            headers: dict[str, str] = {"Content-Type": "text/plain; charset=utf-8"}
            match = _etag_value(etag)
            if match:
                headers["If-Match"] = match
            async with _dav_client(username, password) as client:
                resp = await client.request("PUT", target, content=data, headers=headers)
                _check_write_response(resp, "update text file")
                new_etag = _etag_value(resp.headers.get("etag", ""))
            return format_json(
                {"updated": True, "path": "/" + rel, "etag": new_etag or None},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error updating OxiCloud text file: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def oxicloud_file_delete(path: str, etag: str = "") -> str:
        """Delete a WebDAV file, sending If-Match when an ETag is supplied."""
        username, password = await _get_user_auth(cfg)
        try:
            rel = _strict_rel_path(path)
            target = f"{webdav_root}/{quote(rel, safe='/')}"
            headers: dict[str, str] = {}
            match = _etag_value(etag)
            if match:
                headers["If-Match"] = match
            async with _dav_client(username, password) as client:
                resp = await client.request("DELETE", target, headers=headers)
                _check_write_response(resp, "delete file")
            return format_json({"deleted": True, "path": "/" + rel}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting OxiCloud file: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=False, idempotent=False))
    async def oxicloud_calendar_create(collection_path: str, display_name: str = "") -> str:
        """Create a CalDAV calendar with MKCALENDAR inside the user's calendar home (never overwrites)."""
        username, password = await _get_user_auth(cfg)
        try:
            target = _collection_mutation_target(
                collection_path, caldav_root, username, "collection_path"
            )
            name = _single_line(display_name, "display_name", 256) or target.rstrip("/").rsplit("/", 1)[-1]
            body = _mkcalendar_xml(name)
            async with _dav_client(username, password) as client:
                resp = await client.request(
                    "MKCALENDAR",
                    _dav_target(target),
                    content=body,
                    headers={"Content-Type": "application/xml; charset=utf-8"},
                )
                _check_create_response(resp, "create calendar")
            return format_json(
                {
                    "created": True,
                    "requested_path": target,
                    "display_name": name,
                    "note": (
                        "OxiCloud assigns the new calendar id; run oxicloud_calendars_list "
                        "to read the created collection path."
                    ),
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error creating OxiCloud calendar: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def oxicloud_calendar_rename(collection_path: str, display_name: str) -> str:
        """Set a CalDAV calendar display name with PROPPATCH (metadata only; the URL path is unchanged)."""
        username, password = await _get_user_auth(cfg)
        try:
            target = _collection_mutation_target(
                collection_path, caldav_root, username, "collection_path"
            )
            name = _single_line(display_name, "display_name", 256, required=True)
            async with _dav_client(username, password) as client:
                resp = await client.request(
                    "PROPPATCH",
                    _dav_target(target),
                    content=_proppatch_displayname_xml(name),
                    headers={"Content-Type": "application/xml; charset=utf-8"},
                )
                _check_write_response(resp, "rename calendar", allowed=(200, 204, 207))
                if resp.status_code == 207:
                    _check_multistatus(resp, "rename calendar")
            return format_json(
                {"updated": True, "collection_path": target, "display_name": name},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error renaming OxiCloud calendar: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def oxicloud_calendar_delete(collection_path: str) -> str:
        """Delete a CalDAV calendar collection and everything in it (the calendar home itself is protected)."""
        username, password = await _get_user_auth(cfg)
        try:
            target = _collection_mutation_target(
                collection_path, caldav_root, username, "collection_path"
            )
            async with _dav_client(username, password) as client:
                resp = await client.request("DELETE", _dav_target(target))
                _check_write_response(resp, "delete calendar", allowed=(200, 204, 207))
                if resp.status_code == 207:
                    _check_multistatus(resp, "delete calendar")
            return format_json(
                {"deleted": True, "collection_path": target},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error deleting OxiCloud calendar: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=False, idempotent=False))
    async def oxicloud_addressbook_create(collection_path: str, display_name: str = "") -> str:
        """Create a CardDAV address book with an extended MKCOL (never overwrites)."""
        username, password = await _get_user_auth(cfg)
        try:
            target = _collection_mutation_target(
                collection_path, carddav_root, username, "collection_path"
            )
            name = _single_line(display_name, "display_name", 256) or target.rstrip("/").rsplit("/", 1)[-1]
            body = _mkaddressbook_xml(name)
            async with _dav_client(username, password) as client:
                resp = await client.request(
                    "MKCOL",
                    _dav_target(target),
                    content=body,
                    headers={"Content-Type": "application/xml; charset=utf-8"},
                )
                _check_create_response(resp, "create address book")
            return format_json(
                {
                    "created": True,
                    "requested_path": target,
                    "display_name": name,
                    "note": (
                        "OxiCloud assigns the new address book id; run oxicloud_addressbooks_list "
                        "to read the created collection path."
                    ),
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error creating OxiCloud address book: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def oxicloud_addressbook_rename(collection_path: str, display_name: str) -> str:
        """Set a CardDAV address book display name with PROPPATCH (metadata only; the URL path is unchanged)."""
        username, password = await _get_user_auth(cfg)
        try:
            target = _collection_mutation_target(
                collection_path, carddav_root, username, "collection_path"
            )
            name = _single_line(display_name, "display_name", 256, required=True)
            async with _dav_client(username, password) as client:
                resp = await client.request(
                    "PROPPATCH",
                    _dav_target(target),
                    content=_proppatch_displayname_xml(name),
                    headers={"Content-Type": "application/xml; charset=utf-8"},
                )
                _check_write_response(resp, "rename address book", allowed=(200, 204, 207))
                if resp.status_code == 207:
                    _check_multistatus(resp, "rename address book")
            return format_json(
                {"updated": True, "collection_path": target, "display_name": name},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error renaming OxiCloud address book: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def oxicloud_addressbook_delete(collection_path: str) -> str:
        """Delete a CardDAV address book and its contacts (the address book home itself is protected)."""
        username, password = await _get_user_auth(cfg)
        try:
            target = _collection_mutation_target(
                collection_path, carddav_root, username, "collection_path"
            )
            async with _dav_client(username, password) as client:
                resp = await client.request("DELETE", _dav_target(target))
                _check_write_response(resp, "delete address book", allowed=(200, 204, 207))
                if resp.status_code == 207:
                    _check_multistatus(resp, "delete address book")
            return format_json(
                {"deleted": True, "collection_path": target},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error deleting OxiCloud address book: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=False, idempotent=False))
    async def oxicloud_folder_create(path: str) -> str:
        """Create a WebDAV folder with MKCOL under the user's drive root (never overwrites)."""
        username, password = await _get_user_auth(cfg)
        try:
            rel = _mutable_webdav_rel(path)
            target = f"{webdav_root}/{quote(rel, safe='/')}/"
            async with _dav_client(username, password) as client:
                resp = await client.request("MKCOL", target)
                _check_create_response(resp, "create folder")
            return format_json({"created": True, "path": "/" + rel}, max_chars=max_chars)
        except Exception as exc:
            return f"Error creating OxiCloud folder: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def oxicloud_folder_delete(path: str) -> str:
        """Delete a WebDAV folder and its contents recursively (the drive root itself is protected)."""
        username, password = await _get_user_auth(cfg)
        try:
            rel = _mutable_webdav_rel(path)
            target = f"{webdav_root}/{quote(rel, safe='/')}/"
            async with _dav_client(username, password) as client:
                resp = await client.request("DELETE", target)
                _check_write_response(resp, "delete folder", allowed=(200, 204, 207))
                if resp.status_code == 207:
                    _check_multistatus(resp, "delete folder")
            return format_json({"deleted": True, "path": "/" + rel}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting OxiCloud folder: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def oxicloud_move(source_path: str, destination_path: str, overwrite: bool = False) -> str:
        """Move or rename a WebDAV file/folder with MOVE; Destination stays on the configured origin and root."""
        username, password = await _get_user_auth(cfg)
        try:
            source_rel = _mutable_webdav_rel(source_path)
            destination_rel = _mutable_webdav_rel(destination_path)
            _guard_move_copy(source_rel, destination_rel)
            source = f"{webdav_root}/{quote(source_rel, safe='/')}"
            destination = f"{webdav_root}/{quote(destination_rel, safe='/')}"
            destination_url = _dav_absolute_url(base_url, destination)
            _check_destination(destination_url, base_url, webdav_root)
            async with _dav_client(username, password) as client:
                resp = await client.request(
                    "MOVE",
                    source,
                    headers={
                        "Destination": destination_url,
                        "Overwrite": "T" if overwrite else "F",
                    },
                )
                _check_write_response(resp, "move file or folder", allowed=(201, 204))
                etag = _etag_value(resp.headers.get("etag", ""))
            return format_json(
                {
                    "moved": True,
                    "source_path": "/" + source_rel,
                    "destination_path": "/" + destination_rel,
                    "overwritten": bool(overwrite and resp.status_code == 204),
                    "etag": etag or None,
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error moving OxiCloud file or folder: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=False, idempotent=True))
    async def oxicloud_copy(source_path: str, destination_path: str, overwrite: bool = False) -> str:
        """Copy a WebDAV file/folder with COPY; Destination stays on the configured origin and root."""
        username, password = await _get_user_auth(cfg)
        try:
            source_rel = _mutable_webdav_rel(source_path)
            destination_rel = _mutable_webdav_rel(destination_path)
            _guard_move_copy(source_rel, destination_rel)
            source = f"{webdav_root}/{quote(source_rel, safe='/')}"
            destination = f"{webdav_root}/{quote(destination_rel, safe='/')}"
            destination_url = _dav_absolute_url(base_url, destination)
            _check_destination(destination_url, base_url, webdav_root)
            async with _dav_client(username, password) as client:
                resp = await client.request(
                    "COPY",
                    source,
                    headers={
                        "Destination": destination_url,
                        "Overwrite": "T" if overwrite else "F",
                        "Depth": "infinity",
                    },
                )
                _check_write_response(resp, "copy file or folder", allowed=(201, 204))
                etag = _etag_value(resp.headers.get("etag", ""))
            return format_json(
                {
                    "copied": True,
                    "source_path": "/" + source_rel,
                    "destination_path": "/" + destination_rel,
                    "overwritten": bool(overwrite and resp.status_code == 204),
                    "etag": etag or None,
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error copying OxiCloud file or folder: {sanitize_error(exc, (password,))}"

    # --- Share links (REST /api/shares, verified against OxiCloud v0.10.1) --

    _SHARE_ITEM_TYPES = ("file", "folder")

    @mcp.tool(annotations=_read_annotations())
    async def oxicloud_shares_list(
        item_id: str = "",
        item_type: str = "",
        limit: int = 25,
        page: int = 1,
    ) -> str:
        """List the logged-in user's OxiCloud share links with their URLs (read-only).

        Uses ``GET /api/shares`` (page/per_page paging). Pass item_id together with
        item_type ("file" or "folder") to list only the shares of one item; that
        upstream variant is unpaged and returns every share of the item.
        """
        username, password = await _get_user_auth(cfg)
        try:
            page_limit = max(1, min(int(limit), 100))
            page_no = max(1, int(page))
            params: dict[str, Any] = {}
            item_filter = bool((item_id or "").strip())
            if item_filter:
                kind = (item_type or "").strip().lower()
                if kind not in _SHARE_ITEM_TYPES:
                    raise ValueError("item_type must be 'file' or 'folder' when item_id is given.")
                params["item_id"] = _single_line(item_id, "item_id", 128, required=True)
                params["item_type"] = kind
            else:
                params["page"] = page_no
                params["per_page"] = page_limit + 1
            async with _dav_client(username, password) as client:
                resp = await client.get("/api/shares", params=params)
                resp.raise_for_status()
                rows = resp.json()
                if not isinstance(rows, list):
                    raise ValueError("upstream returned an unexpected shares response shape")
                rows = [row for row in rows if isinstance(row, dict)]
            if item_filter:
                # The upstream per-item variant is unpaged; return everything it sent.
                page_rows = rows
                has_more = False
            else:
                page_rows = rows[:page_limit]
                has_more = len(rows) > page_limit
            shares = [
                {
                    "id": row.get("id"),
                    "item_id": row.get("item_id"),
                    "item_name": row.get("item_name"),
                    "item_type": row.get("item_type"),
                    "token": row.get("token"),
                    "url": row.get("url"),
                    "has_password": row.get("has_password"),
                    "expires_at": row.get("expires_at"),
                    "created_at": row.get("created_at"),
                    "created_by": row.get("created_by"),
                    "access_count": row.get("access_count"),
                    "max_downloads": row.get("max_downloads"),
                    "download_count": row.get("download_count"),
                }
                for row in page_rows
                if isinstance(row, dict)
            ]
            return format_json(
                {
                    "item_id": item_id.strip() or None,
                    "count": len(shares),
                    "limit": page_limit,
                    "page": page_no,
                    "has_more": has_more,
                    "next_page": page_no + 1 if has_more else None,
                    "shares": shares,
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error listing OxiCloud shares: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=False, idempotent=False))
    async def oxicloud_share_create(
        item_id: str,
        item_type: str,
        item_name: str = "",
        password: str = "",
        expires_at: str = "",
        max_downloads: int = 0,
    ) -> str:
        """Create an OxiCloud share link for a file or folder and return its public URL.

        item_type is "file" or "folder"; item_id is the resource UUID. password,
        expires_at (RFC 3339 datetime or epoch seconds) and max_downloads
        (positive integer, 0 = unlimited) are optional.
        """
        username, password_auth = await _get_user_auth(cfg)
        try:
            body: dict[str, Any] = {
                "item_id": _single_line(item_id, "item_id", 128, required=True),
                "item_type": _single_line(item_type, "item_type", 16, required=True).lower(),
            }
            if body["item_type"] not in _SHARE_ITEM_TYPES:
                raise ValueError("item_type must be 'file' or 'folder'.")
            name_value = _single_line(item_name, "item_name", 512)
            if name_value:
                body["item_name"] = name_value
            password_value = _single_line(password, "password", 256)
            if password_value:
                body["password"] = password_value
            expires_value = _single_line(expires_at, "expires_at", 64)
            if expires_value:
                if expires_value.isdigit():
                    body["expires_at"] = int(expires_value)
                else:
                    try:
                        datetime.fromisoformat(expires_value.replace("Z", "+00:00"))
                    except ValueError as exc:
                        raise ValueError(
                            "expires_at must be epoch seconds or an ISO-8601/RFC 3339 datetime."
                        ) from exc
                    body["expires_at"] = expires_value
            if int(max_downloads) < 0:
                raise ValueError("max_downloads must be a non-negative integer (0 = unlimited).")
            if int(max_downloads) > 0:
                body["max_downloads"] = int(max_downloads)
        except ValueError as exc:
            return f"Error creating OxiCloud share: {exc}"
        try:
            async with _dav_client(username, password_auth) as client:
                resp = await client.post("/api/shares", json=body)
                _check_write_response(resp, "create share", allowed=(200, 201))
                share = resp.json()
            return format_json(
                {
                    "created": True,
                    "id": share.get("id") if isinstance(share, dict) else None,
                    "url": share.get("url") if isinstance(share, dict) else None,
                    "share": share,
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error creating OxiCloud share: {sanitize_error(exc, (password_auth,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def oxicloud_share_delete(share_id: str) -> str:
        """Revoke an OxiCloud share link by its share ID; the underlying file or folder is kept."""
        username, password = await _get_user_auth(cfg)
        try:
            share = _single_line(share_id, "share_id", 64, required=True)
            try:
                uuid.UUID(share)
            except ValueError as exc:
                raise ValueError("share_id must be a share UUID.") from exc
        except (ValueError, AttributeError) as exc:
            return f"Error deleting OxiCloud share: {exc}"
        try:
            async with _dav_client(username, password) as client:
                resp = await client.delete(f"/api/shares/{quote(share, safe='')}")
                _check_write_response(resp, "delete share", allowed=(200, 204))
            return format_json({"deleted": True, "id": share}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting OxiCloud share: {sanitize_error(exc, (password,))}"

    # --- Trash (REST /api/trash, verified against OxiCloud v0.10.1) ---------

    @mcp.tool(annotations=_read_annotations())
    async def oxicloud_trash_items_list(
        limit: int = 50,
        cursor: str = "",
        order_by: str = "",
        resource_types: str = "",
        reverse: bool = False,
    ) -> str:
        """List the logged-in user's OxiCloud trashed files and folders (cursor-paged, read-only).

        Uses ``GET /api/trash/resources``. Follow ``next_cursor`` until ``has_more``
        is false; pass the opaque ``cursor`` back unchanged and keep ``order_by``
        and ``reverse`` stable across pages (upstream refuses a cursor whose sort
        changed). order_by is one of expires_at (default), trashed_at, name, type,
        size; resource_types filters ("file", "folder" or "file,folder").
        """
        username, password = await _get_user_auth(cfg)
        try:
            page_limit = max(1, min(int(limit), 200))
            params: dict[str, Any] = {"limit": page_limit}
            cursor_value = _single_line(cursor, "cursor", 512)
            if cursor_value:
                params["cursor"] = cursor_value
            order_value = _single_line(order_by, "order_by", 32)
            if order_value:
                if order_value not in ("expires_at", "trashed_at", "name", "type", "size"):
                    raise ValueError(
                        "order_by must be one of: expires_at, trashed_at, name, type, size."
                    )
                params["order_by"] = order_value
            types_value = _single_line(resource_types, "resource_types", 64)
            if types_value:
                kinds = [part.strip().lower() for part in types_value.split(",") if part.strip()]
                if not kinds or any(kind not in _SHARE_ITEM_TYPES for kind in kinds):
                    raise ValueError("resource_types must be 'file', 'folder' or 'file,folder'.")
                params["resource_types"] = ",".join(kinds)
            if reverse:
                params["reverse"] = "true"
            async with _dav_client(username, password, follow_redirects=True) as client:
                resp = await client.get("/api/trash/resources", params=params)
                resp.raise_for_status()
                payload = resp.json()
                if not isinstance(payload, dict) or not isinstance(payload.get("items"), list):
                    raise ValueError("upstream returned an unexpected trash response shape")
                items = [item for item in payload["items"] if isinstance(item, dict)]
                next_cursor = payload.get("next_cursor")
            return format_json(
                {
                    "count": len(items),
                    "limit": page_limit,
                    "cursor": cursor_value or None,
                    "next_cursor": next_cursor if isinstance(next_cursor, str) and next_cursor else None,
                    "has_more": bool(next_cursor),
                    "items": items,
                },
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error listing OxiCloud trash: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=False, idempotent=False))
    async def oxicloud_trash_item_restore(trash_id: str) -> str:
        """Restore one OxiCloud trashed item to its original location by its trash/resource id."""
        username, password = await _get_user_auth(cfg)
        try:
            trash = _single_line(trash_id, "trash_id", 64, required=True)
            try:
                uuid.UUID(trash)
            except ValueError as exc:
                raise ValueError("trash_id must be a trashed item UUID.") from exc
        except (ValueError, AttributeError) as exc:
            return f"Error restoring OxiCloud trash item: {exc}"
        try:
            async with _dav_client(username, password) as client:
                resp = await client.post(f"/api/trash/{quote(trash, safe='')}/restore")
                _check_write_response(resp, "restore trash item", allowed=(200,))
                body = resp.json() if resp.content else {}
            return format_json(
                {"restored": True, "id": trash, "result": body if isinstance(body, dict) else {}},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error restoring OxiCloud trash item: {sanitize_error(exc, (password,))}"

    @mcp.tool(annotations=_write_annotations(destructive=True, idempotent=True))
    async def oxicloud_trash_empty() -> str:
        """Permanently empty the logged-in user's OxiCloud trash (destroys every trashed item; irreversible)."""
        username, password = await _get_user_auth(cfg)
        try:
            async with _dav_client(username, password) as client:
                resp = await client.delete("/api/trash/empty")
                _check_write_response(resp, "empty trash", allowed=(200, 204))
                body = resp.json() if resp.content else {}
            return format_json(
                {"emptied": True, "result": body if isinstance(body, dict) else {}},
                max_chars=max_chars,
            )
        except Exception as exc:
            return f"Error emptying OxiCloud trash: {sanitize_error(exc, (password,))}"

    return True
