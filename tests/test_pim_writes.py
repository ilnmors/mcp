"""Write-path tests for the PIM adapters (OxiCloud DAV + Kaneo), mocked at HTTP level."""

from __future__ import annotations

import base64
import json
from urllib.parse import quote
from typing import Any

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app

TOKEN = "pim-writes-token"
ALICE = "alice@example.internal"
BOB = "bob@example.internal"


class MockPim:
    def __init__(self) -> None:
        self.requests: list[httpx.Request] = []
        self.created_dav_paths: set[str] = set()

    def __call__(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        host = request.url.host
        if host == "oxicloud.local":
            return self._oxicloud(request)
        if host == "kaneo.local":
            return self._kaneo(request)
        return httpx.Response(404, text="SECRET-UPSTREAM-BODY")

    def _oxicloud(self, request: httpx.Request) -> httpx.Response:
        method = request.method
        path = request.url.path
        username = _basic_username(request)

        if method == "PROPFIND" and path in {f"/caldav/{username}/", f"/carddav/{username}/"}:
            if path.startswith("/caldav/"):
                child = f"/caldav/{username}/personal/"
                child_name = "Personal"
                extra = '<c:calendar/>'
            else:
                child = f"/carddav/{username}/contacts/"
                child_name = "Contacts"
                extra = '<card:addressbook/>'
            xml = f"""<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:card="urn:ietf:params:xml:ns:carddav">
  <d:response><d:href>{path}</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>{child}</d:href><d:propstat><d:prop><d:displayname>{child_name}</d:displayname><d:resourcetype><d:collection/>{extra}</d:resourcetype></d:prop></d:propstat></d:response>
</d:multistatus>"""
            return httpx.Response(207, text=xml, headers={"content-type": "application/xml"})

        if method == "PROPFIND" and path == "/webdav/notes/todo.md":
            xml = """<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
  <d:response><d:href>/webdav/notes/todo.md</d:href><d:propstat><d:prop>
    <d:resourcetype/><d:getcontentlength>21</d:getcontentlength>
    <d:getcontenttype>text/markdown</d:getcontenttype><d:getetag>"todo-v1"</d:getetag>
    <d:getlastmodified>Sun, 29 Nov 2026 10:00:00 GMT</d:getlastmodified>
  </d:prop></d:propstat></d:response>
</d:multistatus>"""
            return httpx.Response(207, text=xml, headers={"content-type": "application/xml"})

        if method == "REPORT" and path.startswith("/caldav/"):
            xml = """<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:response><d:href>/caldav/%s/personal/e1.ics</d:href><d:propstat><d:prop>
    <d:getetag>"e1-v1"</d:getetag>
    <c:calendar-data>BEGIN:VCALENDAR
VERSION:2.0
BEGIN:VEVENT
UID:e1
SUMMARY:Planning
DTSTART:20261201T090000Z
END:VEVENT
END:VCALENDAR</c:calendar-data>
  </d:prop></d:propstat></d:response>
</d:multistatus>""" % username
            return httpx.Response(207, text=xml, headers={"content-type": "application/xml"})

        if method == "REPORT" and path.startswith("/carddav/"):
            xml = """<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav">
  <d:response><d:href>/carddav/%s/contacts/c1.vcf</d:href><d:propstat><d:prop>
    <d:getetag>"c1-v1"</d:getetag>
    <card:address-data>BEGIN:VCARD
VERSION:4.0
UID:c1
FN:Kim Minji
ORG:Family
EMAIL:minji@example.com
TEL:010-9999-0000
END:VCARD</card:address-data>
  </d:prop></d:propstat></d:response>
</d:multistatus>""" % username
            return httpx.Response(207, text=xml, headers={"content-type": "application/xml"})

        if method == "GET" and path == "/caldav/alice/personal/e1.ics":
            body = (
                "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:e1\r\n"
                "SUMMARY:Planning\r\nDTSTART:20261201T090000Z\r\n"
                "DESCRIPTION:Keep me\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
            )
            return httpx.Response(
                200, text=body, headers={"content-type": "text/calendar; charset=utf-8", "etag": '"e1-v1"'}
            )

        if method == "GET" and path == "/carddav/alice/contacts/c1.vcf":
            body = (
                "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:c1\r\nFN:Kim Minji\r\n"
                "ORG:Family\r\nNOTE:Keep this note\r\nEND:VCARD\r\n"
            )
            return httpx.Response(
                200, text=body, headers={"content-type": "text/vcard; charset=utf-8", "etag": '"c1-v1"'}
            )

        if method == "GET" and path == "/webdav/notes/todo.md":
            return httpx.Response(
                200, text="- Ship ilnmors-mcp", headers={"content-type": "text/markdown", "etag": '"todo-v1"'}
            )

        if method == "PUT" and path == "/caldav/alice/personal/e1.ics":
            if request.headers.get("if-none-match") == "*":
                if path in self.created_dav_paths:
                    return httpx.Response(412, text="SECRET-UPSTREAM-BODY")
                self.created_dav_paths.add(path)
                return httpx.Response(201, headers={"etag": '"e1-v1"'})
            if request.headers.get("if-match") == '"e1-v1"':
                return httpx.Response(200, headers={"etag": '"e1-v2"'})
            return httpx.Response(412, text="SECRET-UPSTREAM-BODY")

        if method == "DELETE" and path == "/caldav/alice/personal/e1.ics":
            if request.headers.get("if-match") in (None, '"e1-v1"', '"e1-v2"'):
                return httpx.Response(204)
            return httpx.Response(412)

        if method == "PUT" and path == "/carddav/alice/contacts/c2.vcf":
            if request.headers.get("if-none-match") == "*":
                return httpx.Response(201, headers={"etag": '"c2-v1"'})
            return httpx.Response(412)

        if method == "PUT" and path == "/carddav/alice/contacts/c1.vcf":
            if request.headers.get("if-match") == '"c1-v1"':
                return httpx.Response(200, headers={"etag": '"c1-v2"'})
            return httpx.Response(412)

        if method == "DELETE" and path.startswith("/carddav/alice/contacts/"):
            return httpx.Response(204)

        if method == "PUT" and path == "/webdav/notes/new.md":
            if request.headers.get("if-none-match") == "*":
                return httpx.Response(201, headers={"etag": '"new-v1"'})
            return httpx.Response(412)

        if method == "PUT" and path == "/webdav/notes/todo.md":
            if request.headers.get("if-match") == '"todo-v1"':
                return httpx.Response(200, headers={"etag": '"todo-v2"'})
            return httpx.Response(412)

        if method == "DELETE" and path == "/webdav/notes/todo.md":
            return httpx.Response(204)

        if method == "PUT" and path == "/caldav/alice/personal/redirect.ics":
            return httpx.Response(307, headers={"location": "http://evil.local/steal"})

        if method == "PUT" and path.startswith("/caldav/") and path.endswith(".ics"):
            return httpx.Response(201, headers={"etag": '"generic-v1"'})

        return httpx.Response(404, text="SECRET-UPSTREAM-BODY")

    def _kaneo(self, request: httpx.Request) -> httpx.Response:
        method = request.method
        path = request.url.path
        api_key = request.headers.get("x-api-key", "")

        if method == "GET" and path == "/api/workspace":
            if api_key == "key-b":
                return httpx.Response(200, json=[{"id": "ws-b", "name": "Bob Workspace", "slug": "bob"}])
            return httpx.Response(200, json=[{"id": "ws-a", "name": "Alice Workspace", "slug": "alice"}])

        if method == "POST" and path == "/api/project/":
            body = json.loads(request.content)
            if body.get("slug") == "taken":
                return httpx.Response(409, text="SECRET-UPSTREAM-BODY")
            return httpx.Response(
                200,
                json={
                    "id": "p-new",
                    "name": body["name"],
                    "slug": body["slug"],
                    "workspaceId": body["workspaceId"],
                    "icon": body["icon"],
                    "description": None,
                    "isPublic": False,
                },
            )

        if method == "GET" and path == "/api/project/p1":
            return httpx.Response(
                200,
                json={
                    "id": "p1",
                    "name": "Old Project",
                    "slug": "old-project",
                    "icon": "rocket",
                    "description": "Existing description",
                    "isPublic": False,
                    "workspaceId": "ws-a",
                },
            )

        if method == "PUT" and path == "/api/project/p1":
            body = json.loads(request.content)
            return httpx.Response(200, json={"id": "p1", "workspaceId": "ws-a", **body})

        if method == "DELETE" and path == "/api/project/p1":
            return httpx.Response(200, json={"id": "p1", "workspaceId": "ws-a", "slug": "old-project"})

        if method == "GET" and path == "/api/task/tasks/p1":
            return httpx.Response(
                200,
                json={
                    "data": {
                        "id": "p1",
                        "name": "Old Project",
                        "slug": "old-project",
                        "columns": [
                            {
                                "id": "to-do",
                                "slug": "to-do",
                                "name": "To Do",
                                "tasks": [{"id": "t1", "title": "Existing", "status": "to-do"}],
                            },
                            {
                                "id": "done",
                                "slug": "done",
                                "name": "Done",
                                "tasks": [],
                            },
                        ],
                    },
                    "pagination": {"total": 1, "page": 1, "pageSize": 50},
                },
            )

        if method == "POST" and path == "/api/task/p1":
            body = json.loads(request.content)
            return httpx.Response(200, json={"id": "t-new", "projectId": "p1", **body})

        if method == "PATCH" and path == "/api/task/t1":
            body = json.loads(request.content)
            return httpx.Response(
                200,
                json={
                    "id": "t1",
                    "projectId": "p1",
                    "title": "Existing",
                    "status": "to-do",
                    "priority": "no-priority",
                    "dueDate": None,
                    "userId": None,
                    **body,
                },
            )

        if method == "PUT" and path == "/api/task/status/t1":
            body = json.loads(request.content)
            return httpx.Response(200, json={"id": "t1", "projectId": "p1", "status": body["status"]})

        if method == "PUT" and path == "/api/task/move/t1":
            body = json.loads(request.content)
            return httpx.Response(
                200,
                json={
                    "task": {"id": "t1", "projectId": body["destinationProjectId"]},
                    "sourceProjectId": "p1",
                    "destinationProjectId": body["destinationProjectId"],
                },
            )

        if method == "PUT" and path == "/api/task/assignee/t1":
            body = json.loads(request.content)
            return httpx.Response(200, json={"id": "t1", "projectId": "p1", "userId": body["userId"]})

        if method == "PUT" and path == "/api/task/due-date/t1":
            body = json.loads(request.content)
            return httpx.Response(200, json={"id": "t1", "projectId": "p1", "dueDate": body["dueDate"]})

        if method == "DELETE" and path == "/api/task/t1":
            return httpx.Response(200, json={"id": "t1", "projectId": "p1", "title": "Existing"})

        if method == "DELETE" and path == "/api/task/t204":
            return httpx.Response(204)

        if method == "DELETE" and path == "/api/task/redirect":
            return httpx.Response(307, headers={"location": "http://evil.local/steal"})

        if method == "GET" and path == "/api/task/t1":
            return httpx.Response(200, json={"id": "t1", "title": "Existing", "description": "Read me"})

        if method == "GET" and path == "/api/project":
            return httpx.Response(200, json=[{"id": "p1", "name": "Old Project", "slug": "old-project"}])

        if method == "GET" and path == "/api/task/tasks/p1":
            return httpx.Response(200, json={"columns": []})

        return httpx.Response(404, text="SECRET-UPSTREAM-BODY")


def _basic_username(request: httpx.Request) -> str:
    auth = request.headers.get("authorization", "")
    if not auth.lower().startswith("basic "):
        return ""
    try:
        return base64.b64decode(auth[6:]).decode("utf-8").split(":", 1)[0]
    except Exception:
        return ""


def _make_cfg() -> AppConfig:
    return AppConfig(
        server=ServerConfig(
            auth_token=TOKEN,
            require_user_header=True,
            default_max_chars=12000,
        ),
        users={
            ALICE: {
                "oxicloud": {"username": "alice", "app_password": "alice-app-password"},
                "kaneo": {"api_key": "key-a", "workspace_id": "ws-a"},
            },
            BOB: {
                "oxicloud": {"username": "bob", "app_password": "bob-app-password"},
                "kaneo": {"api_key": "key-b", "workspace_id": "ws-b"},
            },
        },
        services={
            "oxicloud": {
                "base_url": "http://oxicloud.local",
                "webdav_max_bytes": 4096,
            },
            "kaneo": {"base_url": "http://kaneo.local"},
        },
    )


def _rpc(client: TestClient, payload: dict[str, Any], email: str = ALICE) -> dict[str, Any]:
    resp = client.post(
        "/mcp/pim",
        headers={
            "Authorization": f"Bearer {TOKEN}",
            "x-openwebui-user-email": email,
            "x-openwebui-user-role": "user",
            "Accept": "application/json, text/event-stream",
            "Content-Type": "application/json",
        },
        json=payload,
    )
    assert resp.status_code == 200
    return resp.json()


def _call(client: TestClient, name: str, arguments: dict[str, Any], email: str = ALICE) -> str:
    data = _rpc(
        client,
        {
            "jsonrpc": "2.0",
            "id": 1,
            "method": "tools/call",
            "params": {"name": name, "arguments": arguments},
        },
        email=email,
    )
    return data["result"]["content"][0]["text"]


def _tools(client: TestClient) -> dict[str, dict[str, Any]]:
    data = _rpc(client, {"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": {}})
    return {tool["name"]: tool for tool in data["result"]["tools"]}


def _json(text: str) -> Any:
    return json.loads(text)


def _write_requests(mock: MockPim) -> list[httpx.Request]:
    return [r for r in mock.requests if r.method in {"PUT", "POST", "PATCH", "DELETE"}]


def test_new_write_tools_have_explicit_mutation_annotations() -> None:
    mock = MockPim()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        tools = _tools(client)

    expected = {
        "oxicloud_event_create": (False, False),
        "oxicloud_event_update": (True, True),
        "oxicloud_event_delete": (True, True),
        "oxicloud_contact_create": (False, False),
        "oxicloud_contact_update": (True, True),
        "oxicloud_contact_delete": (True, True),
        "oxicloud_file_create_text": (False, False),
        "oxicloud_file_update_text": (True, True),
        "oxicloud_file_delete": (True, True),
        "kaneo_project_create": (False, False),
        "kaneo_project_update": (True, True),
        "kaneo_project_delete": (True, True),
        "kaneo_task_create": (False, False),
        "kaneo_task_update": (True, True),
        "kaneo_task_move": (True, True),
        "kaneo_task_assign": (True, True),
        "kaneo_task_set_due_date": (True, True),
        "kaneo_task_delete": (True, True),
    }
    for name, (destructive, idempotent) in expected.items():
        annotations = tools[name].get("annotations") or {}
        assert annotations.get("readOnlyHint") is False, name
        assert annotations.get("openWorldHint") is True, name
        assert annotations.get("destructiveHint") is destructive, name
        assert annotations.get("idempotentHint") is idempotent, name

    for name in (
        "oxicloud_calendar_list",
        "oxicloud_calendar_collections",
        "oxicloud_events_find",
        "oxicloud_event_get",
        "oxicloud_addressbooks_list",
        "oxicloud_contacts_find",
        "oxicloud_contact_get",
        "oxicloud_files_stat",
        "kaneo_workspaces_list",
        "kaneo_projects_list",
        "kaneo_tasks_list",
        "kaneo_task_get",
    ):
        annotations = tools[name].get("annotations") or {}
        assert annotations.get("readOnlyHint") is True, name


def test_oxicloud_event_create_update_delete_exact_paths_and_headers() -> None:
    mock = MockPim()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        created = _json(
            _call(
                client,
                "oxicloud_event_create",
                {
                    "calendar_path": "/caldav/alice/personal/",
                    "summary": "Deep work",
                    "start": "2026-12-01T09:00:00Z",
                    "end": "2026-12-01T10:00:00Z",
                    "description": "Focus block",
                    "location": "Office",
                    "uid": "event-1",
                    "resource_name": "e1.ics",
                },
            )
        )
        assert created["created"] is True
        assert created["resource_path"] == "/caldav/alice/personal/event-1.ics"
        assert created["etag"] == '"e1-v1"'

        create_req = _write_requests(mock)[-1]
        assert create_req.method == "PUT"
        assert create_req.url.path == "/caldav/alice/personal/e1.ics"
        assert create_req.headers["if-none-match"] == "*"
        assert "if-match" not in create_req.headers
        body = create_req.content.decode("utf-8")
        assert "BEGIN:VCALENDAR" in body
        assert "UID:event-1" in body
        assert "SUMMARY:Deep work" in body
        assert "DTSTART:20261201T090000Z" in body
        assert "DTEND:20261201T100000Z" in body
        assert "DESCRIPTION:Focus block" in body

        updated = _json(
            _call(
                client,
                "oxicloud_event_update",
                {
                    "resource_path": "/caldav/alice/personal/e1.ics",
                    "summary": "Changed",
                    "location": "Home",
                    "etag": '"e1-v1"',
                },
            )
        )
        assert updated["updated"] is True
        assert updated["etag"] == '"e1-v2"'
        update_req = _write_requests(mock)[-1]
        assert update_req.url.path == "/caldav/alice/personal/e1.ics"
        assert update_req.headers["if-match"] == '"e1-v1"'
        update_body = update_req.content.decode("utf-8")
        assert "SUMMARY:Changed" in update_body
        assert "DESCRIPTION:Keep me" in update_body
        assert "UID:e1" in update_body
        assert "LOCATION:Home" in update_body

        deleted = _json(
            _call(
                client,
                "oxicloud_event_delete",
                {"resource_path": "/caldav/alice/personal/e1.ics", "etag": '"e1-v2"'},
            )
        )
        assert deleted["deleted"] is True
        delete_req = _write_requests(mock)[-1]
        assert delete_req.method == "DELETE"
        assert delete_req.headers["if-match"] == '"e1-v2"'

        conflict = _call(
            client,
            "oxicloud_event_create",
            {
                "calendar_path": "/caldav/alice/personal/",
                "summary": "Duplicate",
                "start": "2026-12-02",
                "resource_name": "e1.ics",
            },
        )
        assert "412" in conflict
        assert "already exists" in conflict
        assert "SECRET" not in conflict

        redirect = _call(
            client,
            "oxicloud_event_create",
            {
                "calendar_path": "/caldav/alice/personal/",
                "summary": "Redirected",
                "start": "2026-12-02",
                "resource_name": "redirect.ics",
            },
        )
        assert "redirect" in redirect.lower()
        assert "SECRET" not in redirect


def test_oxicloud_contact_and_file_writes_preserve_raw_and_handle_204() -> None:
    mock = MockPim()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        created = _json(
            _call(
                client,
                "oxicloud_contact_create",
                {
                    "addressbook_path": "/carddav/alice/contacts/",
                    "name": "Lee Jiwon",
                    "email": "jiwon@example.com",
                    "phone": "010-1111-2222",
                    "org": "Friends",
                    "resource_name": "c2.vcf",
                },
            )
        )
        assert created["created"] is True
        assert created["resource_path"] == "/carddav/alice/contacts/" + quote(created["uid"], safe="") + ".vcf"
        req = _write_requests(mock)[-1]
        assert req.method == "PUT"
        assert req.headers["if-none-match"] == "*"
        vcf = req.content.decode("utf-8")
        assert "BEGIN:VCARD" in vcf
        assert "FN:Lee Jiwon" in vcf
        assert "EMAIL:jiwon@example.com" in vcf
        assert "TEL:010-1111-2222" in vcf

        updated = _json(
            _call(
                client,
                "oxicloud_contact_update",
                {
                    "resource_path": "/carddav/alice/contacts/c1.vcf",
                    "name": "Kim Minji Updated",
                    "etag": '"c1-v1"',
                },
            )
        )
        assert updated["updated"] is True
        req = _write_requests(mock)[-1]
        assert req.url.path == "/carddav/alice/contacts/c1.vcf"
        assert req.headers["if-match"] == '"c1-v1"'
        vcf = req.content.decode("utf-8")
        assert "FN:Kim Minji Updated" in vcf
        assert "NOTE:Keep this note" in vcf

        deleted = _json(
            _call(
                client,
                "oxicloud_contact_delete",
                {"resource_path": "/carddav/alice/contacts/c1.vcf", "etag": '"c1-v2"'},
            )
        )
        assert deleted["deleted"] is True

        file_created = _json(
            _call(
                client,
                "oxicloud_file_create_text",
                {"path": "notes/new.md", "content": "# New note\n"},
            )
        )
        assert file_created["created"] is True
        req = _write_requests(mock)[-1]
        assert req.url.path == "/webdav/notes/new.md"
        assert req.headers["if-none-match"] == "*"
        assert req.headers["content-type"].startswith("text/plain")

        file_updated = _json(
            _call(
                client,
                "oxicloud_file_update_text",
                {"path": "/notes/todo.md", "content": "- done\n", "etag": '"todo-v1"'},
            )
        )
        assert file_updated["updated"] is True
        req = _write_requests(mock)[-1]
        assert req.url.path == "/webdav/notes/todo.md"
        assert req.headers["if-match"] == '"todo-v1"'

        file_deleted = _json(
            _call(client, "oxicloud_file_delete", {"path": "notes/todo.md", "etag": '"todo-v2"'})
        )
        assert file_deleted["deleted"] is True
        req = _write_requests(mock)[-1]
        assert req.method == "DELETE"
        assert req.url.path == "/webdav/notes/todo.md"
        assert req.headers["if-match"] == '"todo-v2"'

        stat = _json(_call(client, "oxicloud_files_stat", {"path": "notes/todo.md"}))
        assert stat["etag"] == '"todo-v1"'
        assert stat["size"] == 21

        read = _call(client, "oxicloud_files_read_text", {"path": "notes/todo.md"})
        assert "Ship ilnmors-mcp" in read


def test_oxicloud_rejects_unsafe_paths_and_content_without_upstream_writes() -> None:
    mock = MockPim()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        before = len(_write_requests(mock))

        absolute = _call(
            client,
            "oxicloud_event_create",
            {
                "calendar_path": "https://evil.local/caldav/x/",
                "summary": "Nope",
                "start": "2026-12-01",
            },
        )
        assert "absolute URL" in absolute

        traversal = _call(
            client,
            "oxicloud_event_create",
            {
                "calendar_path": "/caldav/alice/personal/%2e%2e/other/",
                "summary": "Nope",
                "start": "2026-12-01",
            },
        )
        assert "traversal" in traversal.lower()

        resource_traversal = _call(
            client,
            "oxicloud_event_delete",
            {"resource_path": "/caldav/alice/personal/%2e%2e/e1.ics"},
        )
        assert "traversal" in resource_traversal.lower()

        query = _call(
            client,
            "oxicloud_event_delete",
            {"resource_path": "/caldav/alice/personal/e1.ics?x=1"},
        )
        assert "query" in query.lower()

        fragment = _call(
            client,
            "oxicloud_event_get",
            {"resource_path": "/caldav/alice/personal/e1.ics#frag"},
        )
        assert "query" in fragment.lower() or "fragment" in fragment.lower()

        crlf = _call(
            client,
            "oxicloud_file_create_text",
            {"path": "notes/bad\r\nX-Injected: yes.md", "content": "x"},
        )
        assert "control" in crlf.lower() or "forbidden" in crlf.lower()

        encoded_crlf = _call(
            client,
            "oxicloud_file_create_text",
            {"path": "notes/%0d%0aX.md", "content": "x"},
        )
        assert "forbidden" in encoded_crlf.lower()

        rel_traversal = _call(
            client,
            "oxicloud_file_create_text",
            {"path": "notes/%2e%2e/secret.md", "content": "x"},
        )
        assert "traversal" in rel_traversal.lower()

        binary = _call(
            client,
            "oxicloud_file_create_text",
            {"path": "notes/data.md", "content": "ok\x00bad"},
        )
        assert "binary" in binary.lower() or "control" in binary.lower()

        oversized = _call(
            client,
            "oxicloud_file_create_text",
            {"path": "notes/big.md", "content": "X" * 5000},
        )
        assert "exceeds" in oversized.lower()

        wrong_ext = _call(
            client,
            "oxicloud_file_create_text",
            {"path": "photos/cat.png", "content": "not an image"},
        )
        assert "not an allowed text file extension" in wrong_ext

        empty = _call(
            client,
            "oxicloud_file_update_text",
            {"path": "notes/todo.md", "content": ""},
        )
        assert "empty" in empty.lower()

        assert len(_write_requests(mock)) == before


def test_oxicloud_per_user_discovery_and_writes_use_each_users_dav_root() -> None:
    mock = MockPim()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        alice_collections = _json(_call(client, "oxicloud_calendar_collections", {}))
        assert alice_collections["calendars"][0]["path"] == "/caldav/alice/personal/"

        bob_collections = _json(
            _call(client, "oxicloud_calendar_collections", {}, email=BOB)
        )
        assert bob_collections["calendars"][0]["path"] == "/caldav/bob/personal/"

        alice_propfind = [r for r in mock.requests if r.method == "PROPFIND"][0]
        bob_propfind = [r for r in mock.requests if r.method == "PROPFIND"][1]
        assert alice_propfind.url.path == "/caldav/alice/"
        assert bob_propfind.url.path == "/caldav/bob/"
        assert _basic_username(alice_propfind) == "alice"
        assert _basic_username(bob_propfind) == "bob"

        bob_created = _json(
            _call(
                client,
                "oxicloud_event_create",
                {
                    "calendar_path": "/caldav/bob/personal/",
                    "summary": "Bob event",
                    "start": "2026-12-03",
                    "resource_name": "bob.ics",
                },
                email=BOB,
            )
        )
        assert "error" not in bob_created
        assert bob_created["resource_path"] == "/caldav/bob/personal/" + quote(bob_created["uid"], safe="") + ".ics"


def test_kaneo_project_crud_uses_official_endpoints_and_payloads() -> None:
    mock = MockPim()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        workspaces = _json(_call(client, "kaneo_workspaces_list", {}))
        assert workspaces["workspaces"][0]["id"] == "ws-a"

        created = _json(
            _call(
                client,
                "kaneo_project_create",
                {"name": "New Project", "slug": "new-project"},
            )
        )
        assert created["project"]["id"] == "p-new"
        assert created["project"]["workspaceId"] == "ws-a"
        req = _write_requests(mock)[-1]
        assert req.method == "POST"
        assert req.url.path == "/api/project/"
        assert json.loads(req.content) == {
            "name": "New Project",
            "workspaceId": "ws-a",
            "icon": "",
            "slug": "new-project",
        }
        assert req.headers["x-api-key"] == "key-a"

        updated = _json(
            _call(
                client,
                "kaneo_project_update",
                {"project_id": "p1", "name": "Renamed Project", "is_public": True},
            )
        )
        assert updated["updated"] is True
        req = _write_requests(mock)[-1]
        assert req.method == "PUT"
        assert req.url.path == "/api/project/p1"
        assert json.loads(req.content) == {
            "name": "Renamed Project",
            "icon": "rocket",
            "slug": "old-project",
            "description": "Existing description",
            "isPublic": True,
        }

        deleted = _json(_call(client, "kaneo_project_delete", {"project_id": "p1"}))
        assert deleted["deleted"] is True
        req = _write_requests(mock)[-1]
        assert req.method == "DELETE"
        assert req.url.path == "/api/project/p1"

        conflict = _call(
            client,
            "kaneo_project_create",
            {"name": "Taken", "slug": "taken"},
        )
        assert "409" in conflict
        assert "conflict" in conflict.lower() or "conflicted" in conflict.lower()
        assert "SECRET" not in conflict


def test_kaneo_task_crud_and_dedicated_field_endpoints() -> None:
    mock = MockPim()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        created = _json(
            _call(
                client,
                "kaneo_task_create",
                {"project_id": "p1", "title": "Write tests"},
            )
        )
        assert created["task"]["id"] == "t-new"
        assert created["task"]["status"] == "to-do"
        req = _write_requests(mock)[-1]
        assert req.method == "POST"
        assert req.url.path == "/api/task/p1"
        assert json.loads(req.content) == {
            "title": "Write tests",
            "description": "",
            "priority": "no-priority",
            "status": "to-do",
        }

        created_full = _json(
            _call(
                client,
                "kaneo_task_create",
                {
                    "project_id": "p1",
                    "title": "Full task",
                    "description": "Details",
                    "status": "done",
                    "priority": "high",
                    "due_date": "2026-12-05",
                    "assignee_id": "user-9",
                },
            )
        )
        assert created_full["task"]["priority"] == "high"
        req = _write_requests(mock)[-1]
        assert json.loads(req.content) == {
            "title": "Full task",
            "description": "Details",
            "priority": "high",
            "status": "done",
            "dueDate": "2026-12-05",
            "userId": "user-9",
        }

        updated = _json(
            _call(
                client,
                "kaneo_task_update",
                {"task_id": "t1", "title": "Renamed task", "priority": "urgent"},
            )
        )
        assert updated["task"]["title"] == "Renamed task"
        req = _write_requests(mock)[-1]
        assert req.method == "PATCH"
        assert req.url.path == "/api/task/t1"
        assert json.loads(req.content) == {"title": "Renamed task", "priority": "urgent"}

        moved = _json(
            _call(client, "kaneo_task_move", {"task_id": "t1", "status": "done"})
        )
        assert moved["moved"] is True
        req = _write_requests(mock)[-1]
        assert req.method == "PUT"
        assert req.url.path == "/api/task/status/t1"
        assert json.loads(req.content) == {"status": "done"}

        moved_project = _json(
            _call(
                client,
                "kaneo_task_move",
                {"task_id": "t1", "project_id": "p2", "status": "to-do"},
            )
        )
        assert moved_project["requested_project_id"] == "p2"
        req = _write_requests(mock)[-1]
        assert req.method == "PUT"
        assert req.url.path == "/api/task/move/t1"
        assert json.loads(req.content) == {
            "destinationProjectId": "p2",
            "destinationStatus": "to-do",
        }

        assigned = _json(
            _call(client, "kaneo_task_assign", {"task_id": "t1", "assignee_id": "user-9"})
        )
        assert assigned["updated"] is True
        req = _write_requests(mock)[-1]
        assert req.url.path == "/api/task/assignee/t1"
        assert json.loads(req.content) == {"userId": "user-9"}

        unassigned = _json(_call(client, "kaneo_task_assign", {"task_id": "t1"}))
        assert unassigned["updated"] is True
        req = _write_requests(mock)[-1]
        assert json.loads(req.content) == {"userId": None}

        due = _json(
            _call(
                client,
                "kaneo_task_set_due_date",
                {"task_id": "t1", "due_date": "2026-12-31T09:00:00Z"},
            )
        )
        assert due["updated"] is True
        req = _write_requests(mock)[-1]
        assert req.url.path == "/api/task/due-date/t1"
        assert json.loads(req.content) == {"dueDate": "2026-12-31T09:00:00Z"}

        cleared = _json(_call(client, "kaneo_task_set_due_date", {"task_id": "t1"}))
        assert cleared["updated"] is True
        req = _write_requests(mock)[-1]
        assert json.loads(req.content) == {"dueDate": None}

        deleted = _json(_call(client, "kaneo_task_delete", {"task_id": "t1"}))
        assert deleted["deleted"] is True
        req = _write_requests(mock)[-1]
        assert req.method == "DELETE"
        assert req.url.path == "/api/task/t1"

        before = len(mock.requests)
        empty = _call(client, "kaneo_task_update", {"task_id": "", "title": "x"})
        assert "task_id" in empty and "required" in empty
        no_fields = _call(client, "kaneo_task_update", {"task_id": "t1"})
        assert "at least one" in no_fields
        assert len(mock.requests) == before


def test_kaneo_handles_204_and_refuses_write_redirects() -> None:
    mock = MockPim()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        deleted = _json(_call(client, "kaneo_task_delete", {"task_id": "t204"}))
        assert deleted["deleted"] is True
        assert deleted["task_id"] == "t204"

        redirect = _call(client, "kaneo_task_delete", {"task_id": "redirect"})
        assert "redirect" in redirect.lower()
        assert "SECRET" not in redirect
        redirect_requests = [r for r in mock.requests if r.url.path == "/api/task/redirect"]
        assert len(redirect_requests) == 1


def test_kaneo_per_user_isolation_and_existing_reads_still_work() -> None:
    mock = MockPim()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        alice = _json(
            _call(client, "kaneo_project_create", {"name": "Alice Project", "slug": "alice-p"})
        )
        assert alice["project"]["workspaceId"] == "ws-a"
        alice_req = _write_requests(mock)[-1]
        assert alice_req.headers["x-api-key"] == "key-a"

        bob = _json(
            _call(
                client,
                "kaneo_project_create",
                {"name": "Bob Project", "slug": "bob-p"},
                email=BOB,
            )
        )
        assert bob["project"]["workspaceId"] == "ws-b"
        bob_req = _write_requests(mock)[-1]
        assert bob_req.headers["x-api-key"] == "key-b"

        projects = _call(client, "kaneo_projects_list", {})
        assert "Old Project" in projects
        tasks = _call(client, "kaneo_tasks_list", {"project_id": "p1"})
        assert "Existing" in tasks
        detail = _call(client, "kaneo_task_get", {"task_id": "t1"})
        assert "Read me" in detail
