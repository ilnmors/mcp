"""Extended Tandoor coverage: URL recipe import and raw recipe-image transfers (2.7.8 API)."""

from __future__ import annotations

import asyncio
import json
from typing import Any
from urllib.parse import quote

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.access_keys import MemoryAccessKeyStore
from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app
from test_access_keys import _issue_into

HOME = "/mcp/home"
AUTH = "tandoor-extended-token"


def _headers(email: str) -> dict[str, str]:
    return {
        "Authorization": f"Bearer {AUTH}",
        "X-OpenWebUI-User-Email": email,
        "X-OpenWebUI-User-Role": "admin",
        "Accept": "application/json, text/event-stream",
        "Content-Type": "application/json",
    }


def _make_cfg() -> AppConfig:
    return AppConfig(
        server=ServerConfig(auth_token=AUTH, require_user_header=True, default_max_chars=12000),
        users={
            "alice@example.internal": {"tandoor": {"token": "alice-tan"}},
            "bob@example.internal": {},
        },
        services={"tandoor": {"base_url": "http://tandoor.local"}},
    )


def _result(
    client: TestClient, email: str, name: str, arguments: dict[str, Any],
    headers: dict[str, str] | None = None,
) -> dict[str, Any]:
    resp = client.post(
        HOME + "/",
        headers=headers or _headers(email),
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": name, "arguments": arguments}},
    )
    assert resp.status_code == 200, resp.text
    payload = resp.json()
    assert "result" in payload, payload
    return payload["result"]


def _call(client: TestClient, email: str, name: str, arguments: dict[str, Any]) -> str:
    result = _result(client, email, name, arguments)
    assert result.get("isError") is False, result
    return result["content"][0]["text"]


def _error_call(client: TestClient, email: str, name: str, arguments: dict[str, Any]) -> str:
    result = _result(client, email, name, arguments)
    assert result.get("isError") is True, result
    text = result["content"][0]["text"]
    assert json.loads(text)["ok"] is False
    return text


def _json_call(client: TestClient, email: str, name: str, arguments: dict[str, Any]) -> Any:
    return json.loads(_call(client, email, name, arguments))


def _parse_multipart(content: bytes, content_type: str) -> dict[str, Any]:
    boundary = content_type.split("boundary=", 1)[1].split(";", 1)[0].encode()
    fields: dict[str, Any] = {}
    for part in content.split(b"--" + boundary):
        part = part.strip(b"\r\n")
        if not part or part == b"--":
            continue
        head, _, body = part.partition(b"\r\n\r\n")
        text = head.decode()
        name = text.split('name="', 1)[1].split('"', 1)[0]
        if 'filename="' in text:
            fields[name] = {
                "filename": text.split('filename="', 1)[1].split('"', 1)[0],
                "content_type": text.split("Content-Type: ", 1)[1].strip(),
                "body": body,
            }
        else:
            fields[name] = body.decode()
    return fields


_SCRAPED = {
    "recipe": {
        "steps": [
            {
                "instruction": "Preheat",
                "show_ingredients_table": True,
                "ingredients": [
                    {
                        "amount": 250.0,
                        "food": {"name": "Flour"},
                        "unit": {"name": "gram"},
                        "note": "",
                        "order": 0,
                        "original_text": "250 g flour",
                    },
                    {  # foodless ingredient cannot serialize upstream; dropped
                        "amount": 1.0,
                        "food": None,
                        "unit": None,
                        "note": "",
                        "order": 1,
                        "original_text": "bogus",
                    },
                ],
            },
            {"instruction": "Bake", "ingredients": []},
            "junk",  # non-dict rows are filtered
        ],
        "internal": True,
        "source_url": "https://recipes.example/pane",
        "name": "Pane casereccio",
        "description": "Traditional bread",
        "servings": 2,
        "servings_text": "2 loaves",
        "working_time": 60,
        "waiting_time": 300,
        "image_url": "https://recipes.example/img/pane.png",
        "keywords": [{"id": None, "label": "Bread", "name": "bread", "import_keyword": True}],
        "properties": [{"property_type": {"id": 1, "name": "calories"}, "property_amount": 250.0}],
    },
    "images": ["https://recipes.example/img/pane.png"],
    "duplicates": [{"id": 9, "name": "Pane (old)"}],
    "error": False,
    "msg": "",
}


def test_recipe_import_creates_parsed_recipe_and_attaches_image() -> None:
    records: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        records.append(request)
        if request.url.path == "/api/recipe-from-source/" and request.method == "POST":
            assert json.loads(request.content) == {"url": "https://recipes.example/pane"}
            assert request.headers["authorization"] == "Bearer alice-tan"
            return httpx.Response(200, json=_SCRAPED)
        if request.url.path == "/api/recipe/" and request.method == "POST":
            return httpx.Response(201, json={"id": 55, "name": "Pane casereccio", "servings": 2})
        if request.url.path == "/api/recipe/55/image/" and request.method == "PUT":
            fields = _parse_multipart(request.content, request.headers["content-type"])
            assert fields == {"image_url": "https://recipes.example/img/pane.png"}
            return httpx.Response(200, json={"image": "/media/recipes/full/pane.png", "image_url": None})
        return httpx.Response(404, json={"detail": f"unhandled {request.method} {request.url.path}"})

    app = build_app(_make_cfg(), transport=httpx.MockTransport(handler))
    with TestClient(app) as client:
        out = _json_call(
            client, "alice@example.internal", "tandoor_recipe_import",
            {"url": "https://recipes.example/pane"},
        )

    assert out == {
        "ok": True,
        "id": 55,
        "recipe": {"id": 55, "name": "Pane casereccio", "description": None,
                   "servings": 2, "working_time": None, "waiting_time": None},
        "source_url": "https://recipes.example/pane",
        "image_imported": True,
        "duplicates": [{"id": 9, "name": "Pane (old)"}],
    }
    assert [r.method for r in records] == ["POST", "POST", "PUT"]
    assert all(r.headers["authorization"] == "Bearer alice-tan" for r in records)


def test_recipe_import_payload_is_trimmed_to_upstream_limits() -> None:
    created: dict[str, Any] = {}

    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/api/recipe-from-source/":
            scraped = json.loads(json.dumps(_SCRAPED))
            scraped["recipe"]["name"] = "N" * 200
            scraped["recipe"]["description"] = "D" * 600
            scraped["recipe"]["servings_text"] = "S" * 60
            scraped["recipe"]["servings"] = 100_000
            scraped["recipe"]["source_url"] = ""
            scraped["recipe"]["working_time"] = 500_000
            scraped["recipe"]["image_url"] = None  # no second image attach in this test
            scraped["recipe"]["steps"] = [
                {"instruction": f"step {i}", "ingredients": []} for i in range(60)
            ]
            scraped["recipe"]["keywords"] = [{"id": None, "label": "k", "name": f"k{i}"} for i in range(60)]
            return httpx.Response(200, json=scraped)
        if request.url.path == "/api/recipe/" and request.method == "POST":
            created.update(json.loads(request.content))
            return httpx.Response(201, json={"id": 56})
        return httpx.Response(404)

    app = build_app(_make_cfg(), transport=httpx.MockTransport(handler))
    with TestClient(app) as client:
        out = _json_call(
            client, "alice@example.internal", "tandoor_recipe_import",
            {"url": "https://recipes.example/pane"},
        )

    assert out["id"] == 56 and out["image_imported"] is False
    assert created["name"] == "N" * 128
    assert created["description"] == "D" * 512
    assert created["servings_text"] == "S" * 32
    assert created["servings"] == 1000
    assert created["source_url"] == "https://recipes.example/pane"  # falls back to the import URL
    assert created["working_time"] == 100_000
    assert len(created["steps"]) == 50
    assert [s["order"] for s in created["steps"]] == list(range(50))
    assert created["steps"][0] == {"name": "", "instruction": "step 0", "order": 0, "ingredients": []}
    assert len(created["keywords"]) == 50


def test_recipe_import_share_url_branch_reports_upstream_id() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/api/recipe-from-source/":
            return httpx.Response(200, json={"recipe_id": 71, "images": [], "duplicates": [], "error": False, "msg": ""})
        return httpx.Response(404)

    app = build_app(_make_cfg(), transport=httpx.MockTransport(handler))
    with TestClient(app) as client:
        out = _json_call(
            client, "alice@example.internal", "tandoor_recipe_import",
            {"url": "https://tandoor.other/recipe/12/?share=12345678-1234-5678-1234-567812345678"},
        )
    assert out["ok"] is True
    assert out["id"] == 71 and out["imported_by_upstream"] is True


def test_recipe_import_errors_and_permission_checks() -> None:
    records: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        records.append(request)
        if request.url.path == "/api/recipe-from-source/":
            if request.headers["authorization"] == "Bearer bob-tan":
                return httpx.Response(401)
            return httpx.Response(400, json={"error": True, "msg": "Bad URL Schema."})
        return httpx.Response(404, json={"detail": "unhandled"})

    app = build_app(_make_cfg(), transport=httpx.MockTransport(handler))
    with TestClient(app) as client:
        bad_url = _error_call(client, "alice@example.internal", "tandoor_recipe_import", {"url": "not a url"})
        assert "url must be an absolute http(s) URL" in bad_url

        scrape_fail = _error_call(client, "alice@example.internal", "tandoor_recipe_import", {"url": "https://x.example/r"})
        assert "could not import from that URL" in scrape_fail
        assert "Bad URL Schema." in scrape_fail

        guest = _error_call(client, "bob@example.internal", "tandoor_recipe_import", {"url": "https://x.example/r"})
        assert "not configured for user bob@example.internal" in guest

        # No recipe create is ever attempted from a failed scrape.
        assert not any(r.method == "POST" and r.url.path == "/api/recipe/" for r in records)


def test_recipe_import_upstream_create_error_skips_image_attach() -> None:
    records: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        records.append(request)
        if request.url.path == "/api/recipe-from-source/":
            return httpx.Response(200, json=_SCRAPED)
        if request.url.path == "/api/recipe/":
            return httpx.Response(400, json={"detail": "over space limit"})
        return httpx.Response(404)

    app = build_app(_make_cfg(), transport=httpx.MockTransport(handler))
    with TestClient(app) as client:
        text = _error_call(client, "alice@example.internal", "tandoor_recipe_import", {"url": "https://recipes.example/pane"})
    assert "HTTP 400" in text
    assert [r.method for r in records] == ["POST", "POST"]  # no image PUT after failed create


def test_recipe_image_upload_via_transfer_route() -> None:
    store = MemoryAccessKeyStore()
    keys: dict[str, str] = {}
    for name, owner, scopes in [
        ("writer", "alice@example.internal", ("read", "write")),
        ("reader", "alice@example.internal", ("read",)),
        ("wronguser", "bob@example.internal", ("read", "write")),
    ]:
        key, record = _issue_into(store, owner=owner, role="user", kind="personal", domains=("home",), scopes=scopes)
        asyncio.run(store.create(record))
        keys[name] = key

    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "PUT" and request.url.path == "/api/recipe/77/image/":
            fields = _parse_multipart(request.content, request.headers["content-type"])
            assert request.headers["authorization"] == "Bearer alice-tan"
            assert fields["image"] == {"filename": "pasta.jpg", "content_type": "image/jpeg", "body": b"jpeg-bytes"}
            return httpx.Response(200, json={"image": "/media/recipes/full/pasta.jpg", "image_url": None})
        return httpx.Response(404)

    config = AppConfig(
        server=ServerConfig(auth_token=AUTH, require_user_header=True, default_role="user"),
        users={"alice@example.internal": {"tandoor": {"token": "alice-tan"}}, "bob@example.internal": {}},
        services={"tandoor": {"base_url": "http://tandoor.local"}},
    )
    with TestClient(build_app(config, transport=httpx.MockTransport(handler), access_key_store=store)) as client:
        upload = client.put(
            f"{HOME}/transfer/tandoor/recipe_image",
            params={"recipe_id": "77"},
            headers={
                **{"Authorization": f"Bearer {keys['writer']}"},
                "Content-Type": "image/jpeg",
                "X-File-Name": quote("pasta.jpg", safe=""),
            },
            content=b"jpeg-bytes",
        )
        assert upload.status_code == 200, upload.text
        assert upload.json() == {
            "ok": True, "id": 77, "image": "/media/recipes/full/pasta.jpg",
            "bytes": 10, "filename": "pasta.jpg",
        }

        reader = {"Authorization": f"Bearer {keys['reader']}", "Content-Type": "image/jpeg"}
        denied = client.put(f"{HOME}/transfer/tandoor/recipe_image", params={"recipe_id": "77"}, headers=reader, content=b"x")
        assert denied.status_code == 403 and denied.json()["error"] == "forbidden"

        wrong_user = client.put(
            f"{HOME}/transfer/tandoor/recipe_image", params={"recipe_id": "77"},
            headers={**{"Authorization": f"Bearer {keys['wronguser']}"}, "Content-Type": "image/jpeg"},
            content=b"x",
        )
        assert wrong_user.status_code == 403 and wrong_user.json()["error"] == "forbidden"

        missing = client.put(
            f"{HOME}/transfer/tandoor/recipe_image",
            headers={**{"Authorization": f"Bearer {keys['writer']}"}, "Content-Type": "image/jpeg"},
            content=b"x",
        )
        assert missing.status_code == 400 and missing.json()["error"] == "invalid_params"

        unsupported = client.put(
            f"{HOME}/transfer/tandoor/recipe_image", params={"recipe_id": "77"},
            headers={**{"Authorization": f"Bearer {keys['writer']}"}, "Content-Type": "text/plain"},
            content=b"x",
        )
        assert unsupported.status_code == 415 and unsupported.json()["error"] == "unsupported_media_type"


def test_recipe_image_upload_upstream_errors() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "PUT" and request.url.path == "/api/recipe/77/image/":
            return httpx.Response(400, json={"detail": "image not recognized"})
        return httpx.Response(404)

    config = AppConfig(
        server=ServerConfig(auth_token=AUTH, require_user_header=True, default_role="user"),
        users={"alice@example.internal": {"tandoor": {"token": "alice-tan"}}},
        services={"tandoor": {"base_url": "http://tandoor.local"}},
    )
    with TestClient(build_app(config, transport=httpx.MockTransport(handler))) as client:
        alice = {
            "Authorization": f"Bearer {AUTH}",
            "X-OpenWebUI-User-Email": "alice@example.internal",
            "X-OpenWebUI-User-Role": "admin",
            "Content-Type": "image/jpeg",
        }
        rejected = client.put(f"{HOME}/transfer/tandoor/recipe_image", params={"recipe_id": "77"}, headers=alice, content=b"bad")
        assert rejected.status_code == 400 and rejected.json()["error"] == "invalid_params"


def test_recipe_image_download_via_transfer_route() -> None:
    store = MemoryAccessKeyStore()
    keys: dict[str, str] = {}
    for name, owner, scopes in [
        ("reader", "alice@example.internal", ("read",)),
        ("writer", "alice@example.internal", ("read", "write")),
    ]:
        key, record = _issue_into(store, owner=owner, role="user", kind="personal", domains=("home",), scopes=scopes)
        asyncio.run(store.create(record))
        keys[name] = key

    def handler(request: httpx.Request) -> httpx.Response:
        if request.method == "GET" and request.url.path == "/api/recipe/77/":
            assert request.headers["authorization"] == "Bearer alice-tan"
            return httpx.Response(200, json={"id": 77, "name": "Pasta", "image": "/media/recipes/full/pasta.png"})
        if request.method == "GET" and request.url.path == "/media/recipes/full/pasta.png":
            assert request.headers["authorization"] == "Bearer alice-tan"
            return httpx.Response(200, content=b"png-bytes", headers={"Content-Type": "image/png", "ETag": '"e1"'})
        if request.method == "GET" and request.url.path == "/api/recipe/88/":
            return httpx.Response(200, json={"id": 88, "name": "No image", "image": None})
        if request.method == "GET" and request.url.path == "/api/recipe/99/":
            return httpx.Response(200, json={"id": 99, "name": "Foreign", "image": "https://evil.example/x.png"})
        return httpx.Response(404)

    config = AppConfig(
        server=ServerConfig(auth_token=AUTH, require_user_header=True, default_role="user"),
        users={"alice@example.internal": {"tandoor": {"token": "alice-tan"}}},
        services={"tandoor": {"base_url": "http://tandoor.local"}},
    )
    with TestClient(build_app(config, transport=httpx.MockTransport(handler), access_key_store=store)) as client:
        reader = {"Authorization": f"Bearer {keys['reader']}"}
        image = client.get(f"{HOME}/transfer/tandoor/recipe_image", params={"recipe_id": "77"}, headers=reader)
        assert image.status_code == 200 and image.content == b"png-bytes"
        assert image.headers["content-type"] == "image/png"
        assert image.headers["etag"] == '"e1"'
        assert "pasta.png" in image.headers["content-disposition"]

        no_image = client.get(f"{HOME}/transfer/tandoor/recipe_image", params={"recipe_id": "88"}, headers=reader)
        assert no_image.status_code == 400 and no_image.json()["error"] == "invalid_params"

        foreign = client.get(f"{HOME}/transfer/tandoor/recipe_image", params={"recipe_id": "99"}, headers=reader)
        assert foreign.status_code == 400 and foreign.json()["error"] == "invalid_params"

        missing_recipe = client.get(f"{HOME}/transfer/tandoor/recipe_image", params={"recipe_id": "55"}, headers=reader)
        assert missing_recipe.status_code == 404
        assert missing_recipe.json() == {"ok": False, "error": "download_failed", "status": 404}

        missing_param = client.get(f"{HOME}/transfer/tandoor/recipe_image", headers=reader)
        assert missing_param.status_code == 400 and missing_param.json()["error"] == "invalid_params"


def test_transfer_info_tool_and_annotations() -> None:
    app = build_app(_make_cfg(), transport=httpx.MockTransport(lambda r: httpx.Response(500)))
    with TestClient(app) as client:
        info = _json_call(client, "alice@example.internal", "tandoor_recipe_image_transfer_info_get", {})

        resp = client.post(
            HOME + "/",
            headers=_headers("alice@example.internal"),
            json={"jsonrpc": "2.0", "id": 1, "method": "tools/list"},
        )
        tools = {tool["name"]: tool for tool in resp.json()["result"]["tools"]}

    assert info["endpoint"] == "/mcp/home/transfer/tandoor/recipe_image"
    assert info["required_params"] == ["recipe_id"]
    assert info["upload"]["available"] is True
    assert info["upload"]["max_upload_bytes"] == 32 * 1024 * 1024
    assert set(info["upload"]["content_types"]) == {"image/jpeg", "image/png", "image/gif", "image/webp"}
    assert info["download"]["available"] is True
    assert "--service tandoor" in info["agent_client"] and "--kind recipe_image" in info["agent_client"]

    import_tool = tools["tandoor_recipe_import"]
    assert import_tool["annotations"]["readOnlyHint"] is False
    assert import_tool["annotations"]["destructiveHint"] is False
    assert import_tool["annotations"]["idempotentHint"] is False
    info_tool = tools["tandoor_recipe_image_transfer_info_get"]
    assert info_tool["annotations"]["readOnlyHint"] is True
    assert info_tool["annotations"]["destructiveHint"] is False


def test_reader_key_cannot_call_import_write_tool() -> None:
    store = MemoryAccessKeyStore()
    key, record = _issue_into(
        store, owner="alice@example.internal", role="user", kind="personal",
        domains=("home",), scopes=("read",),
    )
    asyncio.run(store.create(record))

    app = build_app(_make_cfg(), transport=httpx.MockTransport(lambda r: httpx.Response(500)), access_key_store=store)
    with TestClient(app) as client:
        result = _result(
            client, "alice@example.internal", "tandoor_recipe_import", {"url": "https://x.example/r"},
            headers={"Authorization": f"Bearer {key}", "Accept": "application/json, text/event-stream",
                     "Content-Type": "application/json"},
        )
        text = result["content"][0]["text"]
    assert result["isError"] is True
    assert "scopes do not permit" in text
