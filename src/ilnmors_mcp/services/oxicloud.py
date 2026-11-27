"""OxiCloud adapter (per-user isolated): CalDAV, CardDAV, and WebDAV (read-only)."""

from __future__ import annotations

import posixpath
import re
import xml.etree.ElementTree as ET
from datetime import datetime, timedelta, timezone
from typing import Any
from urllib.parse import quote, unquote

import httpx

from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, is_allowed_text_file, sanitize_error, truncate_text

_NS = {
    "d": "DAV:",
    "c": "urn:ietf:params:xml:ns:caldav",
    "card": "urn:ietf:params:xml:ns:carddav",
}


def _safe_rel_path(path: str) -> str:
    cleaned = posixpath.normpath("/" + (path or "").strip())
    if cleaned.startswith("/..") or "/../" in cleaned:
        raise ValueError("Invalid path traversal")
    return cleaned.lstrip("/")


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
            }
        )
    return entries


def _event_in_range(ev: dict[str, str], start_ymd: str, end_ymd: str) -> bool:
    dt = ev.get("dtstart", "")
    m = re.match(r"^(\d{4})(\d{2})(\d{2})", dt.replace("-", ""))
    if not m:
        return True
    ymd = f"{m.group(1)}-{m.group(2)}-{m.group(3)}"
    return start_ymd <= ymd <= end_ymd


async def _discover_dav_collections(
    client: httpx.AsyncClient,
    roots: list[str],
    kind: str,
) -> list[str]:
    """Discover CalDAV/CardDAV child collections via PROPFIND (Depth: 1), falling back gracefully."""
    propfind_xml = """<?xml version="1.0" encoding="utf-8" ?>
<d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:card="urn:ietf:params:xml:ns:carddav">
  <d:prop><d:displayname/><d:resourcetype/></d:prop>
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
            typed = [e["raw_href"] for e in entries if e.get(flag_key) and e.get("raw_href")]
            if typed:
                return typed
            # Fall back to non-self child directories if server omitted specialized resourcetype
            root_norm = unquote(root_path).rstrip("/")
            children = [
                e["raw_href"]
                for e in entries
                if e.get("is_dir")
                and e.get("raw_href")
                and e["href"].rstrip("/") != root_norm
            ]
            if children:
                return children
            return [root_path]
        except httpx.HTTPError:
            continue
    return [roots[0]]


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

    @mcp.tool()
    async def oxicloud_calendar_list(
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
            async with make_async_client(
                cfg.server, base_url=base_url, auth=(username, password), transport=transport
            ) as client:
                if calendar_path.strip():
                    targets = [calendar_path.strip()]
                else:
                    targets = await _discover_dav_collections(
                        client,
                        [f"{caldav_root}/{quote(username, safe='')}/", f"{caldav_root}/"],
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

    @mcp.tool()
    async def oxicloud_contacts_search(query: str, addressbook_path: str = "") -> str:
        """Search OxiCloud CardDAV contacts for the logged-in user by name, email, phone, or org."""
        username, password = await _get_user_auth(cfg)
        q = query.strip().lower()
        report_xml = """<?xml version="1.0" encoding="utf-8" ?>
<card:addressbook-query xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav">
  <d:prop><d:getetag/><card:address-data/></d:prop>
</card:addressbook-query>"""
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, auth=(username, password), transport=transport
            ) as client:
                if addressbook_path.strip():
                    targets = [addressbook_path.strip()]
                else:
                    targets = await _discover_dav_collections(
                        client,
                        [f"{carddav_root}/{quote(username, safe='')}/", f"{carddav_root}/"],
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

    @mcp.tool()
    async def oxicloud_files_list(path: str = "") -> str:
        """List files and folders in the logged-in user's OxiCloud WebDAV drive (read-only)."""
        username, password = await _get_user_auth(cfg)
        rel = _safe_rel_path(path)
        target = f"{webdav_root}/{quote(rel, safe='/')}" if rel else f"{webdav_root}/"
        body = """<?xml version="1.0" encoding="utf-8" ?>
<d:propfind xmlns:d="DAV:">
  <d:prop><d:displayname/><d:resourcetype/><d:getcontentlength/><d:getlastmodified/><d:getcontenttype/></d:prop>
</d:propfind>"""
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, auth=(username, password), transport=transport
            ) as client:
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

    @mcp.tool()
    async def oxicloud_files_read_text(path: str, limit_chars: int = 6000) -> str:
        """Read a small plain-text/Markdown/JSON/YAML file from the logged-in user's OxiCloud WebDAV drive."""
        username, password = await _get_user_auth(cfg)
        rel = _safe_rel_path(path)
        if not rel:
            return "Error: file path is required."
        if not is_allowed_text_file(rel):
            return f"Refused: '{rel}' is not an allowed text file extension (read-only text guard)."
        target = f"{webdav_root}/{quote(rel, safe='/')}"
        cap = max(256, min(int(limit_chars), max_chars))
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, auth=(username, password), transport=transport
            ) as client:
                async with client.stream("GET", target) as resp:
                    resp.raise_for_status()
                    ctype = resp.headers.get("content-type")
                    if not is_allowed_text_file(rel, ctype):
                        return f"Refused: content-type '{ctype}' is not text."
                    clen = resp.headers.get("content-length", "").strip()
                    if clen.isdigit() and int(clen) > max_bytes:
                        return f"Refused: file size {int(clen)} bytes exceeds limit {max_bytes} bytes."
                    buf = bytearray()
                    async for chunk in resp.aiter_bytes():
                        buf.extend(chunk)
                        if len(buf) > max_bytes:
                            return f"Refused: file size exceeds limit {max_bytes} bytes."
                    text = bytes(buf).decode("utf-8", errors="replace")
                    return truncate_text(text, max_chars=cap)
        except Exception as exc:
            return f"Error reading OxiCloud file: {sanitize_error(exc, (password,))}"

    return True
