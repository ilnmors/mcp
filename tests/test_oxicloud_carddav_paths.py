"""CardDAV paths follow v0.10.1's body UID lookup, not PUT filename or REST ID.

Source: AtalayaLabs/OxiCloud tag v0.10.1, carddav_handler.rs:
strip_username_prefix, handle_put, handle_get; carddav_adapter.rs emits UID hrefs.
"""
import uuid
from urllib.parse import quote

import httpx
import pytest
from starlette.testclient import TestClient

from test_oxicloud_paging import _app, _call

BOOK = "ae8ae236-709f-4939-b766-37ad589ac7f2"
REST_ID = "568ecf9c-3d82-4e3c-b006-9a934114db9f"
UID = "contact-123@client.example"


class CardDav0101:
    """Minimal wire model: PUT indexes body UID; GET indexes filename UID.

    Both username-prefixed and canonical book UUID paths are accepted upstream.
    The separate REST UUID is intentionally different from the vCard UID.
    """
    def __init__(self, protocol="carddav"):
        self.protocol = protocol
        self.suffix = ".vcf" if protocol == "carddav" else ".ics"
        self.cards = {}
        self.calls = []

    def handler(self, req):
        self.calls.append((req.method, req.url.path))
        if req.url.path == f"/api/address-books/{BOOK}/contacts":
            return httpx.Response(200, json=[{"id": REST_ID, "uid": uid, "full_name": "Person", "etag": "v1"} for uid in self.cards])
        parts = req.url.path.removeprefix(f"/{self.protocol}/").split("/")
        try:
            uuid.UUID(parts[0])
        except ValueError:
            parts = parts[1:]
        assert len(parts) == 2 and parts[0] == BOOK, req.url.path
        filename_uid = parts[1].removesuffix(self.suffix)
        if req.method == "PUT":
            body = req.content.decode()
            body_uid = next(line[4:] for line in body.splitlines() if line.startswith("UID:"))
            exists = body_uid in self.cards
            self.cards[body_uid] = body
            return httpx.Response(204 if exists else 201, headers={"ETag": '"v2"' if exists else '"v1"'})
        if filename_uid not in self.cards:
            return httpx.Response(404, json={"error": "contact not found by UID"})
        if req.method == "GET":
            return httpx.Response(200, text=self.cards[filename_uid], headers={"Content-Type": "text/vcard" if self.protocol == "carddav" else "text/calendar", "ETag": '"v1"'})
        assert req.method == "DELETE"
        del self.cards[filename_uid]
        return httpx.Response(204)


@pytest.mark.parametrize("prefixed", [False, True])
@pytest.mark.parametrize("resource_name", ["", "different-from-body-uid.vcf"])
def test_create_returns_reusable_uid_path_even_when_put_filename_differs(prefixed, resource_name):
    backend = CardDav0101()
    collection = f"/carddav/{'alice/' if prefixed else ''}{BOOK}/"
    # Reuse the isolated protocol-test mock configuration.
    app = _app(backend.handler)
    with TestClient(app) as client:
        created = _call(client, "oxicloud_contact_create", {"addressbook_path": collection, "name": "Person", "uid": UID, "resource_name": resource_name})
        canonical = collection + quote(UID, safe="") + ".vcf"
        assert created["resource_path"] == canonical
        read = _call(client, "oxicloud_contact_get", {"resource_path": created["resource_path"]})
        assert f"UID:{UID}" in read["content"]
        listed = _call(client, "oxicloud_contacts_list", {"addressbook_path": collection})["contacts"][0]
        assert listed["id"] == REST_ID and listed["uid"] == UID
        assert listed["resource_path"] == f"/carddav/{BOOK}/{quote(UID, safe='')}.vcf"
        updated = _call(client, "oxicloud_contact_update", {"resource_path": listed["resource_path"], "note": "Updated", "etag": listed["etag"]})
        assert updated["updated"] and "NOTE:Updated" in backend.cards[UID]
        # Username-prefixed hrefs also work: removing the prefix is not a repair
        # for a wrong filename, whereas changing a filename to its UID is.
        prefixed_path = f"/carddav/alice/{BOOK}/{UID}.vcf"
        assert _call(client, "oxicloud_contact_get", {"resource_path": prefixed_path})["content"]
        _call(client, "oxicloud_contact_get", {"resource_path": f"/carddav/{BOOK}/{REST_ID}.vcf"}, error=True)
        _call(client, "oxicloud_contact_delete", {"resource_path": created["resource_path"]})
    assert backend.cards == {}


@pytest.mark.parametrize("prefixed", [False, True])
@pytest.mark.parametrize("resource_name", ["", "different-from-body-uid.ics"])
def test_event_create_returns_reusable_uid_path_independent_of_put_name(prefixed, resource_name):
    backend = CardDav0101("caldav")
    collection = f"/caldav/{'alice/' if prefixed else ''}{BOOK}/"
    with TestClient(_app(backend.handler)) as client:
        created = _call(client, "oxicloud_event_create", {"calendar_path": collection,
            "summary": "Meeting", "start": "2026-12-01T10:00:00Z", "uid": UID, "resource_name": resource_name})
        assert created["resource_path"] == collection + quote(UID, safe="") + ".ics"
        read = _call(client, "oxicloud_event_get", {"resource_path": created["resource_path"]})
        assert "SUMMARY:Meeting" in read["content"]
        updated = _call(client, "oxicloud_event_update", {"resource_path": created["resource_path"], "summary": "Changed"})
        assert updated["updated"] and "SUMMARY:Changed" in backend.cards[UID]
        _call(client, "oxicloud_event_delete", {"resource_path": created["resource_path"]})
    assert backend.cards == {}


@pytest.mark.parametrize("name,arguments", [
    ("oxicloud_contact_create", {"addressbook_path": f"/carddav/{BOOK}/", "name": "Person"}),
    ("oxicloud_event_create", {"calendar_path": f"/caldav/{BOOK}/", "summary": "Event", "start": "2026-12-01"}),
])
def test_create_rejects_unaddressable_uid_before_any_upstream_write(name, arguments):
    def handler(req):
        raise AssertionError("Unsafe UID must be rejected before creation")
    with TestClient(_app(handler)) as client:
        _call(client, name, {**arguments, "uid": "unsafe/uid"}, error=True)
