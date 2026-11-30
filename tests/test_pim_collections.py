"""Collection and path-operation tests for the OxiCloud DAV adapter, mocked at HTTP level."""

from __future__ import annotations

import base64
import json
from typing import Any

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app

TOKEN = "pim-collections-token"
ALICE = "alice@example.internal"
BOB = "bob@example.internal"

_SECRET = "SECRET-UPSTREAM-BODY"


class MockCollections:
    """Minimal CalDAV/CardDAV/WebDAV server for collection mutation tests."""

    def __init__(self) -> None:
        self.requests: list[httpx.Request] = []
        self.folders = {"/webdav/notes", "/webdav/archive", "/webdav/projects"}
        self.files = {
            "/webdav/notes/todo.md",
            "/webdav/notes/taken.md",
            "/webdav/archive/todo-copy.md",
        }

    def __call__(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        if request.url.host != "oxicloud.local":
            return httpx.Response(404, text=_SECRET)
        return self._dav(request)

    def _dav(self, request: httpx.Request) -> httpx.Response:
        method = request.method
        path = request.url.path
        username = _basic_username(request)
        if not username:
            return httpx.Response(401, text=_SECRET)

        if method == "PROPFIND" and path in {f"/caldav/{username}/", f"/carddav/{username}/"}:
            if path.startswith("/caldav/"):
                child, label, kind = f"/caldav/{username}/personal/", "Personal", "<c:calendar/>"
            else:
                child, label, kind = f"/carddav/{username}/contacts/", "Contacts", "<card:addressbook/>"
            xml = f"""<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:card="urn:ietf:params:xml:ns:carddav">
  <d:response><d:href>{path}</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>{child}</d:href><d:propstat><d:prop><d:displayname>{label}</d:displayname><d:resourcetype><d:collection/>{kind}</d:resourcetype></d:prop></d:propstat></d:response>
</d:multistatus>"""
            return httpx.Response(207, text=xml, headers={"content-type": "application/xml"})

        if method == "MKCALENDAR":
            if path.endswith("/redirect/"):
                return httpx.Response(307, headers={"location": "http://evil.local/steal"})
            if path.endswith("/dup/"):
                return httpx.Response(405, text=_SECRET)
            if path.startswith(f"/caldav/{username}/"):
                return httpx.Response(201)
            return httpx.Response(404, text=_SECRET)

        if method == "MKCOL" and path.startswith("/carddav/"):
            if path.startswith(f"/carddav/{username}/"):
                return httpx.Response(201)
            return httpx.Response(404, text=_SECRET)

        if method == "MKCOL" and path.startswith("/webdav/"):
            if path.rstrip("/") in self.folders:
                return httpx.Response(405, text=_SECRET)
            parent = path.rstrip("/").rsplit("/", 1)[0]
            if parent not in self.folders and parent != "/webdav":
                return httpx.Response(409, text=_SECRET)
            self.folders.add(path.rstrip("/"))
            return httpx.Response(201)

        if method == "PROPPATCH":
            if path.endswith("/denied/"):
                xml = f"""<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
  <d:response><d:href>{path}</d:href><d:propstat><d:prop><d:displayname/></d:prop>
    <d:status>HTTP/1.1 403 Forbidden</d:status></d:propstat></d:response>
</d:multistatus>"""
                return httpx.Response(207, text=xml, headers={"content-type": "application/xml"})
            xml = f"""<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
  <d:response><d:href>{path}</d:href><d:propstat><d:prop><d:displayname/></d:prop>
    <d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>"""
            return httpx.Response(207, text=xml, headers={"content-type": "application/xml"})

        if method == "DELETE":
            if path == "/webdav/redirect/":
                return httpx.Response(307, headers={"location": "http://evil.local/steal"})
            if path == "/webdav/busy/":
                return httpx.Response(409, text=_SECRET)
            if path == "/webdav/partial/":
                xml = """<?xml version="1.0"?>
<d:multistatus xmlns:d="DAV:">
  <d:response><d:href>/webdav/partial/locked</d:href>
    <d:status>HTTP/1.1 423 Locked</d:status></d:response>
</d:multistatus>"""
                return httpx.Response(207, text=xml, headers={"content-type": "application/xml"})
            if path.startswith("/caldav/") or path.startswith("/carddav/") or path.startswith("/webdav/"):
                return httpx.Response(204)
            return httpx.Response(404, text=_SECRET)

        if method in {"MOVE", "COPY"} and path.startswith("/webdav/"):
            if path == "/webdav/redirect.md":
                return httpx.Response(307, headers={"location": "http://evil.local/steal"})
            destination = request.headers.get("destination", "")
            dest_path = httpx.URL(destination).path if destination else ""
            overwrite = request.headers.get("overwrite", "F")
            dest_exists = dest_path in self.files or dest_path.rstrip("/") in self.folders
            if dest_exists and overwrite == "F":
                return httpx.Response(412, text=_SECRET)
            if dest_path.startswith("/webdav/missing/"):
                return httpx.Response(409, text=_SECRET)
            self.files.add(dest_path)
            if dest_exists:
                return httpx.Response(204, headers={"etag": '"moved-v2"'})
            return httpx.Response(201, headers={"etag": '"moved-v1"'})

        return httpx.Response(404, text=_SECRET)


def _basic_username(request: httpx.Request) -> str:
    auth = request.headers.get("authorization", "")
    if not auth.lower().startswith("basic "):
        return ""
    try:
        return base64.b64decode(auth[6:]).decode("utf-8").split(":", 1)[0]
    except Exception:
        return ""


def _basic_password(request: httpx.Request) -> str:
    auth = request.headers.get("authorization", "")
    if not auth.lower().startswith("basic "):
        return ""
    try:
        return base64.b64decode(auth[6:]).decode("utf-8").split(":", 1)[1]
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
            ALICE: {"oxicloud": {"username": "alice", "app_password": "alice-app-password"}},
            BOB: {"oxicloud": {"username": "bob", "app_password": "bob-app-password"}},
        },
        services={
            "oxicloud": {
                "base_url": "http://oxicloud.local",
                "webdav_max_bytes": 4096,
            }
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


def _mutations(mock: MockCollections) -> list[httpx.Request]:
    return [
        r
        for r in mock.requests
        if r.method in {"PUT", "POST", "PATCH", "DELETE", "MKCALENDAR", "MKCOL", "PROPPATCH", "MOVE", "COPY"}
    ]


def test_collection_tools_have_accurate_annotations() -> None:
    mock = MockCollections()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        tools = _tools(client)

    expected = {
        "oxicloud_calendar_create": (False, False),
        "oxicloud_calendar_rename": (True, True),
        "oxicloud_calendar_delete": (True, True),
        "oxicloud_addressbook_create": (False, False),
        "oxicloud_addressbook_rename": (True, True),
        "oxicloud_addressbook_delete": (True, True),
        "oxicloud_folder_create": (False, False),
        "oxicloud_folder_delete": (True, True),
        "oxicloud_move": (True, True),
        "oxicloud_copy": (False, True),
    }
    for name, (destructive, idempotent) in expected.items():
        annotations = tools[name].get("annotations") or {}
        assert annotations.get("readOnlyHint") is False, name
        assert annotations.get("openWorldHint") is True, name
        assert annotations.get("destructiveHint") is destructive, name
        assert annotations.get("idempotentHint") is idempotent, name

    for name in ("oxicloud_calendar_collections", "oxicloud_addressbooks_list", "oxicloud_files_stat"):
        assert (tools[name].get("annotations") or {}).get("readOnlyHint") is True, name


def test_calendar_collection_create_rename_delete_wire_format() -> None:
    mock = MockCollections()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        created = _json(
            _call(
                client,
                "oxicloud_calendar_create",
                {"collection_path": "/caldav/alice/work/", "display_name": "Work & Focus"},
            )
        )
        assert created["created"] is True
        assert created["requested_path"] == "/caldav/alice/work/"
        assert created["display_name"] == "Work & Focus"
        assert "oxicloud_calendar_collections" in created["note"]

        req = _mutations(mock)[-1]
        assert req.method == "MKCALENDAR"
        assert req.url.path == "/caldav/alice/work/"
        assert req.headers["content-type"] == "application/xml; charset=utf-8"
        assert _basic_username(req) == "alice"
        assert _basic_password(req) == "alice-app-password"
        body = req.content.decode("utf-8")
        assert "<c:mkcalendar" in body
        assert "<d:set><d:prop><d:displayname>Work &amp; Focus</d:displayname></d:prop></d:set>" in body
        assert 'xmlns:c="urn:ietf:params:xml:ns:caldav"' in body

        renamed = _json(
            _call(
                client,
                "oxicloud_calendar_rename",
                {"collection_path": "/caldav/alice/personal/", "display_name": "Personal 2027"},
            )
        )
        assert renamed["updated"] is True
        assert renamed["collection_path"] == "/caldav/alice/personal/"
        assert renamed["display_name"] == "Personal 2027"
        req = _mutations(mock)[-1]
        assert req.method == "PROPPATCH"
        assert req.url.path == "/caldav/alice/personal/"
        body = req.content.decode("utf-8")
        assert "<d:propertyupdate" in body
        assert "<d:set><d:prop><d:displayname>Personal 2027</d:displayname></d:prop></d:set>" in body

        deleted = _json(
            _call(client, "oxicloud_calendar_delete", {"collection_path": "/caldav/alice/personal/"})
        )
        assert deleted["deleted"] is True
        assert deleted["collection_path"] == "/caldav/alice/personal/"
        req = _mutations(mock)[-1]
        assert req.method == "DELETE"
        assert req.url.path == "/caldav/alice/personal/"
        assert "if-match" not in req.headers

        duplicate = _call(
            client,
            "oxicloud_calendar_create",
            {"collection_path": "/caldav/alice/dup/", "display_name": "Dup"},
        )
        assert "405" in duplicate
        assert "already exists" in duplicate
        assert "SECRET" not in duplicate

        redirect = _call(
            client,
            "oxicloud_calendar_create",
            {"collection_path": "/caldav/alice/redirect/", "display_name": "Redirect"},
        )
        assert "redirect" in redirect.lower()
        assert "SECRET" not in redirect


def test_addressbook_collection_uses_extended_mkcol_and_proppatch() -> None:
    mock = MockCollections()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        created = _json(
            _call(
                client,
                "oxicloud_addressbook_create",
                {"collection_path": "/carddav/alice/friends/", "display_name": "Friends"},
            )
        )
        assert created["created"] is True
        assert created["requested_path"] == "/carddav/alice/friends/"
        req = _mutations(mock)[-1]
        assert req.method == "MKCOL"
        assert req.url.path == "/carddav/alice/friends/"
        body = req.content.decode("utf-8")
        assert "<d:mkcol" in body
        assert '<d:resourcetype><d:collection/><card:addressbook/></d:resourcetype>' in body
        assert "<d:displayname>Friends</d:displayname>" in body

        renamed = _json(
            _call(
                client,
                "oxicloud_addressbook_rename",
                {"collection_path": "/carddav/alice/friends/", "display_name": "Close Friends"},
            )
        )
        assert renamed["updated"] is True
        assert renamed["display_name"] == "Close Friends"
        req = _mutations(mock)[-1]
        assert req.method == "PROPPATCH"
        assert req.url.path == "/carddav/alice/friends/"
        assert "<d:displayname>Close Friends</d:displayname>" in req.content.decode("utf-8")

        deleted = _json(
            _call(
                client,
                "oxicloud_addressbook_delete",
                {"collection_path": "/carddav/alice/friends/"},
            )
        )
        assert deleted["deleted"] is True
        req = _mutations(mock)[-1]
        assert req.method == "DELETE"
        assert req.url.path == "/carddav/alice/friends/"


def test_dav_roots_are_protected_from_collection_mutation() -> None:
    mock = MockCollections()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        before = len(mock.requests)
        cases = [
            ("oxicloud_calendar_delete", {"collection_path": "/caldav/"}, "protected"),
            ("oxicloud_calendar_delete", {"collection_path": "/caldav/alice/"}, "protected"),
            ("oxicloud_calendar_rename", {"collection_path": "/caldav/alice/", "display_name": "X"}, "protected"),
            ("oxicloud_calendar_create", {"collection_path": "/caldav/alice/", "display_name": "X"}, "protected"),
            ("oxicloud_addressbook_delete", {"collection_path": "/carddav/"}, "protected"),
            ("oxicloud_addressbook_delete", {"collection_path": "/carddav/alice/"}, "protected"),
            ("oxicloud_addressbook_rename", {"collection_path": "/carddav/alice/", "display_name": "X"}, "protected"),
            ("oxicloud_folder_delete", {"path": ""}, "WebDAV root"),
            ("oxicloud_folder_delete", {"path": "/"}, "WebDAV root"),
            ("oxicloud_folder_create", {"path": "//"}, "WebDAV root"),
        ]
        for name, arguments, expected in cases:
            result = _call(client, name, arguments)
            assert expected in result, (name, result)
            assert "SECRET" not in result
        assert len([r for r in mock.requests[before:] if r.method in {"DELETE", "MKCALENDAR", "MKCOL", "PROPPATCH"}]) == 0

        # The other user's home is protected for that authenticated user too.
        bob = _call(
            client,
            "oxicloud_calendar_delete",
            {"collection_path": "/caldav/bob/"},
            email=BOB,
        )
        assert "protected" in bob


def test_proppatch_and_delete_multistatus_failures_are_reported() -> None:
    mock = MockCollections()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        rename_failed = _call(
            client,
            "oxicloud_calendar_rename",
            {"collection_path": "/caldav/alice/denied/", "display_name": "Nope"},
        )
        assert "403" in rename_failed
        assert "not applied" in rename_failed
        assert "SECRET" not in rename_failed

        delete_failed = _call(client, "oxicloud_folder_delete", {"path": "partial"})
        assert "423" in delete_failed
        assert "not applied" in delete_failed
        assert "SECRET" not in delete_failed


def test_folder_create_delete_and_move_copy_headers() -> None:
    mock = MockCollections()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        created = _json(_call(client, "oxicloud_folder_create", {"path": "projects/2027"}))
        assert created["created"] is True
        assert created["path"] == "/projects/2027"
        req = _mutations(mock)[-1]
        assert req.method == "MKCOL"
        assert req.url.path == "/webdav/projects/2027/"
        assert req.content == b""
        assert _basic_username(req) == "alice"

        existing = _call(client, "oxicloud_folder_create", {"path": "notes"})
        assert "405" in existing and "already exists" in existing
        missing_parent = _call(client, "oxicloud_folder_create", {"path": "missing/child"})
        assert "409" in missing_parent and "SECRET" not in missing_parent

        deleted = _json(_call(client, "oxicloud_folder_delete", {"path": "projects/2027"}))
        assert deleted["deleted"] is True
        req = _mutations(mock)[-1]
        assert req.method == "DELETE"
        assert req.url.path == "/webdav/projects/2027/"

        busy = _call(client, "oxicloud_folder_delete", {"path": "busy"})
        assert "409" in busy and "SECRET" not in busy

        moved = _json(
            _call(
                client,
                "oxicloud_move",
                {"source_path": "notes/todo.md", "destination_path": "archive/todo.md"},
            )
        )
        assert moved["moved"] is True
        assert moved["source_path"] == "/notes/todo.md"
        assert moved["destination_path"] == "/archive/todo.md"
        assert moved["overwritten"] is False
        assert moved["etag"] == '"moved-v1"'
        req = _mutations(mock)[-1]
        assert req.method == "MOVE"
        assert req.url.path == "/webdav/notes/todo.md"
        assert req.headers["destination"] == "http://oxicloud.local/webdav/archive/todo.md"
        assert req.headers["overwrite"] == "F"
        assert req.content == b""

        moved_over = _json(
            _call(
                client,
                "oxicloud_move",
                {
                    "source_path": "/notes/todo.md",
                    "destination_path": "/archive/todo.md",
                    "overwrite": True,
                },
            )
        )
        assert moved_over["overwritten"] is True
        assert moved_over["etag"] == '"moved-v2"'
        req = _mutations(mock)[-1]
        assert req.headers["overwrite"] == "T"
        assert req.headers["destination"] == "http://oxicloud.local/webdav/archive/todo.md"

        conflict = _call(
            client,
            "oxicloud_move",
            {"source_path": "notes/todo.md", "destination_path": "notes/taken.md"},
        )
        assert "412" in conflict
        assert "already exists" in conflict
        assert "SECRET" not in conflict

        copied = _json(
            _call(
                client,
                "oxicloud_copy",
                {"source_path": "notes", "destination_path": "archive/notes"},
            )
        )
        assert copied["copied"] is True
        req = _mutations(mock)[-1]
        assert req.method == "COPY"
        assert req.url.path == "/webdav/notes"
        assert req.headers["destination"] == "http://oxicloud.local/webdav/archive/notes"
        assert req.headers["overwrite"] == "F"
        assert req.headers["depth"] == "infinity"

        copied_file = _json(
            _call(
                client,
                "oxicloud_copy",
                {
                    "source_path": "notes/todo.md",
                    "destination_path": "archive/todo-copy.md",
                    "overwrite": True,
                },
            )
        )
        assert copied_file["copied"] is True
        assert copied_file["overwritten"] is True
        req = _mutations(mock)[-1]
        assert req.headers["destination"] == "http://oxicloud.local/webdav/archive/todo-copy.md"
        assert req.headers["overwrite"] == "T"


def test_move_copy_reject_overlap_traversal_and_foreign_destinations() -> None:
    mock = MockCollections()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        before = len([r for r in mock.requests if r.method in {"MOVE", "COPY"}])

        same = _call(
            client,
            "oxicloud_move",
            {"source_path": "notes/todo.md", "destination_path": "/notes/todo.md"},
        )
        assert "same resource" in same

        into_self = _call(
            client,
            "oxicloud_move",
            {"source_path": "notes", "destination_path": "notes/sub"},
        )
        assert "overlap" in into_self

        onto_ancestor = _call(
            client,
            "oxicloud_copy",
            {"source_path": "notes/todo.md", "destination_path": "notes"},
        )
        assert "overlap" in onto_ancestor

        traversal = _call(
            client,
            "oxicloud_move",
            {"source_path": "notes/todo.md", "destination_path": "../etc/passwd"},
        )
        assert "traversal" in traversal.lower() or "forbidden" in traversal.lower()

        encoded = _call(
            client,
            "oxicloud_copy",
            {"source_path": "notes/todo.md", "destination_path": "notes/%2e%2e/escape.md"},
        )
        assert "traversal" in encoded.lower()

        absolute = _call(
            client,
            "oxicloud_move",
            {"source_path": "notes/todo.md", "destination_path": "https://evil.local/webdav/x.md"},
        )
        assert "absolute URL" in absolute

        query = _call(
            client,
            "oxicloud_copy",
            {"source_path": "notes/todo.md", "destination_path": "notes/x.md?y=1"},
        )
        assert "query" in query.lower()

        redirect = _call(
            client,
            "oxicloud_move",
            {"source_path": "redirect.md", "destination_path": "archive/x.md"},
        )
        assert "redirect" in redirect.lower()
        assert "SECRET" not in redirect

        after = len([r for r in mock.requests if r.method in {"MOVE", "COPY"}])
        assert after == before + 1  # only the redirect case reached the server


def test_collection_mutations_use_each_users_credentials_and_paths() -> None:
    mock = MockCollections()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        alice = _json(
            _call(
                client,
                "oxicloud_calendar_create",
                {"collection_path": "/caldav/alice/team/", "display_name": "Team"},
            )
        )
        assert alice["created"] is True
        alice_req = _mutations(mock)[-1]
        assert alice_req.url.path == "/caldav/alice/team/"
        assert _basic_username(alice_req) == "alice"
        assert _basic_password(alice_req) == "alice-app-password"

        bob = _json(
            _call(
                client,
                "oxicloud_calendar_create",
                {"collection_path": "/caldav/bob/team/", "display_name": "Team"},
                email=BOB,
            )
        )
        assert bob["created"] is True
        bob_req = _mutations(mock)[-1]
        assert bob_req.url.path == "/caldav/bob/team/"
        assert _basic_username(bob_req) == "bob"
        assert _basic_password(bob_req) == "bob-app-password"

        bob_folder = _json(
            _call(client, "oxicloud_folder_create", {"path": "bob-drive"}, email=BOB)
        )
        assert bob_folder["created"] is True
        bob_req = _mutations(mock)[-1]
        assert bob_req.url.path == "/webdav/bob-drive/"
        assert _basic_username(bob_req) == "bob"

        alice_books = _json(_call(client, "oxicloud_addressbook_create", {"collection_path": "/carddav/alice/books/"}))
        assert alice_books["display_name"] == "books"
        assert _basic_username(_mutations(mock)[-1]) == "alice"


def test_collection_discovery_read_path_still_works() -> None:
    mock = MockCollections()
    app = build_app(_make_cfg(), transport=httpx.MockTransport(mock))
    with TestClient(app) as client:
        alice = _json(_call(client, "oxicloud_calendar_collections", {}))
        assert alice["count"] == 1
        assert alice["calendars"][0]["path"] == "/caldav/alice/personal/"

        bob = _json(_call(client, "oxicloud_addressbooks_list", {}, email=BOB))
        assert bob["addressbooks"][0]["path"] == "/carddav/bob/contacts/"

        propfinds = [r for r in mock.requests if r.method == "PROPFIND"]
        assert propfinds[0].url.path == "/caldav/alice/"
        assert _basic_username(propfinds[0]) == "alice"
        assert propfinds[1].url.path == "/carddav/bob/"
        assert _basic_username(propfinds[1]) == "bob"
