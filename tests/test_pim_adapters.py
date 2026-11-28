"""Stage 3-1 tests for /mcp/pim adapters (OxiCloud DAV + Kaneo)."""

from __future__ import annotations

import json

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app


def _pim_mock_handler(request: httpx.Request) -> httpx.Response:
    url = str(request.url)
    path = request.url.path
    method = request.method

    # --- OxiCloud ---
    if "oxicloud.local" in url:
        # CalDAV PROPFIND discovery -> child calendar collection
        if method == "PROPFIND" and path == "/caldav/il/":
            xml = """<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:response><d:href>/caldav/il/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>/caldav/il/personal/</d:href><d:propstat><d:prop><d:displayname>Personal</d:displayname><d:resourcetype><d:collection/><c:calendar/></d:resourcetype></d:prop></d:propstat></d:response>
</d:multistatus>"""
            return httpx.Response(207, text=xml, headers={"content-type": "application/xml"})

        if method == "REPORT" and path == "/caldav/il/personal/":
            xml = """<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:response><d:href>/caldav/il/personal/e1.ics</d:href><d:propstat><d:prop><c:calendar-data>BEGIN:VCALENDAR
BEGIN:VEVENT
SUMMARY:Homelab Backup Check
DTSTART:20261128T100000Z
DTEND:20261128T110000Z
LOCATION:Home
END:VEVENT
END:VCALENDAR</c:calendar-data></d:prop></d:propstat></d:response>
</d:multistatus>"""
            return httpx.Response(207, text=xml, headers={"content-type": "application/xml"})

        # CardDAV PROPFIND discovery -> child addressbook collection
        if method == "PROPFIND" and path == "/carddav/il/":
            xml = """<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav">
  <d:response><d:href>/carddav/il/contacts/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/><card:addressbook/></d:resourcetype></d:prop></d:propstat></d:response>
</d:multistatus>"""
            return httpx.Response(207, text=xml, headers={"content-type": "application/xml"})

        if method == "REPORT" and path == "/carddav/il/contacts/":
            xml = """<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav">
  <d:response><d:href>/carddav/il/contacts/c1.vcf</d:href><d:propstat><d:prop><card:address-data>BEGIN:VCARD
FN:Kim Minji
ORG:Family
EMAIL:minji@example.com
TEL:010-9999-0000
END:VCARD</card:address-data></d:prop></d:propstat></d:response>
</d:multistatus>"""
            return httpx.Response(207, text=xml, headers={"content-type": "application/xml"})

        # WebDAV nested text file & oversized streaming file
        if method == "GET" and path == "/webdav/notes/2026/todo.md":
            return httpx.Response(200, text="- Ship ilnmors-mcp", headers={"content-type": "text/markdown"})
        if method == "GET" and path == "/webdav/notes/huge.txt":
            # Streamed body exceeding 1024-byte test cap without content-length
            return httpx.Response(200, text="X" * 2048, headers={"content-type": "text/plain"})
        if method == "GET" and path == "/webdav/notes/declared-huge.txt":
            return httpx.Response(
                200,
                text="tiny",
                headers={"content-type": "text/plain", "content-length": "9999999"},
            )

    # --- Kaneo ---
    if "kaneo.local" in url:
        if method == "GET" and path == "/api/workspace":
            return httpx.Response(200, json=[{"id": "ws-1", "name": "Homelab"}])
        if method == "GET" and path == "/api/project" and request.url.params.get("workspaceId") == "ws-1":
            return httpx.Response(200, json=[{"id": "proj-1", "name": "MCP Gateway", "slug": "mcp"}])
        if method == "GET" and path == "/api/task/tasks/proj-1":
            return httpx.Response(
                200,
                json={
                    "data": {
                        "id": "proj-1",
                        "name": "MCP Gateway",
                        "columns": [
                            {
                                "id": "todo",
                                "name": "to-do",
                                "tasks": [
                                    {"id": "t1", "number": 1, "title": "Verify OxiCloud DAV", "status": "to-do", "priority": "high"}
                                ],
                            },
                            {
                                "id": "done",
                                "name": "done",
                                "tasks": [
                                    {"id": "t2", "number": 2, "title": "Write README", "status": "done", "priority": "medium"}
                                ],
                            },
                        ],
                    },
                    "pagination": {"total": 2, "page": 1, "pageSize": 50},
                },
            )
        if method == "GET" and path == "/api/task/t1":
            return httpx.Response(200, json={"id": "t1", "title": "Verify OxiCloud DAV", "description": "CalDAV/CardDAV/WebDAV"})

    return httpx.Response(404, json={"error": f"unhandled {method} {url}"})


def _make_pim_cfg() -> AppConfig:
    return AppConfig(
        server=ServerConfig(
            auth_token="pim-test-token",
            require_user_header=False,
            default_user="il@example.internal",
            default_role="admin",
        ),
        users={
            "il@example.internal": {
                "oxicloud": {"username": "il", "app_password": "secret-app-password"},
                "kaneo": {"api_key": "kaneo-secret"},
            }
        },
        services={
            "oxicloud": {"base_url": "http://oxicloud.local", "webdav_max_bytes": 1024},
            "kaneo": {"base_url": "http://kaneo.local"},
        },
    )


def _call_pim(client: TestClient, name: str, arguments: dict) -> str:
    resp = client.post(
        "/mcp/pim",
        headers={
            "Authorization": "Bearer pim-test-token",
            "Accept": "application/json, text/event-stream",
            "Content-Type": "application/json",
        },
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": name, "arguments": arguments}},
    )
    assert resp.status_code == 200
    return json.dumps(resp.json())


def test_oxicloud_caldav_carddav_discovery_and_streaming_guards() -> None:
    app = build_app(_make_pim_cfg(), transport=httpx.MockTransport(_pim_mock_handler))
    with TestClient(app) as client:
        cal = _call_pim(client, "oxicloud_calendar_list", {"start_date": "2026-11-27", "end_date": "2026-11-30"})
        assert "Homelab Backup Check" in cal

        contacts = _call_pim(client, "oxicloud_contacts_search", {"query": "minji"})
        assert "Kim Minji" in contacts
        assert "010-9999-0000" in contacts

        nested = _call_pim(client, "oxicloud_files_read_text", {"path": "notes/2026/todo.md"})
        assert "Ship ilnmors-mcp" in nested

        oversized_stream = _call_pim(client, "oxicloud_files_read_text", {"path": "notes/huge.txt"})
        assert "exceeds limit 1024" in oversized_stream

        oversized_hdr = _call_pim(client, "oxicloud_files_read_text", {"path": "notes/declared-huge.txt"})
        assert "exceeds limit 1024" in oversized_hdr

        binary_refused = _call_pim(client, "oxicloud_files_read_text", {"path": "photos/cat.png"})
        assert "not an allowed text file extension" in binary_refused


def test_kaneo_workspace_discovery_and_board_normalization() -> None:
    app = build_app(_make_pim_cfg(), transport=httpx.MockTransport(_pim_mock_handler))
    with TestClient(app) as client:
        projects = _call_pim(client, "kaneo_projects_list", {})
        assert "MCP Gateway" in projects
        assert "ws-1" in projects

        tasks_all = _call_pim(client, "kaneo_tasks_list", {"project_id": "proj-1"})
        assert "Verify OxiCloud DAV" in tasks_all
        assert "Write README" in tasks_all

        tasks_todo = _call_pim(client, "kaneo_tasks_list", {"project_id": "proj-1", "status": "to-do"})
        assert "Verify OxiCloud DAV" in tasks_todo
        assert "Write README" not in tasks_todo

        detail = _call_pim(client, "kaneo_task_get", {"task_id": "t1"})
        assert "CalDAV/CardDAV/WebDAV" in detail
