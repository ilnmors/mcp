"""Tests for sure/tandoor/mastodon/forgejo write tools through the real MCP protocol."""

from __future__ import annotations

import base64
import json
from typing import Any
from urllib.parse import parse_qs

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app

HOME = "/mcp/home"
OPS = "/mcp/ops"


def _headers(email: str, role: str = "admin") -> dict[str, str]:
    return {
        "Authorization": "Bearer write-token",
        "X-OpenWebUI-User-Email": email,
        "X-OpenWebUI-User-Role": role,
        "Accept": "application/json, text/event-stream",
        "Content-Type": "application/json",
    }


def _call(client: TestClient, endpoint: str, email: str, name: str, arguments: dict[str, Any], role: str = "admin") -> str:
    resp = client.post(
        endpoint + "/",
        headers=_headers(email, role),
        json={
            "jsonrpc": "2.0",
            "id": 1,
            "method": "tools/call",
            "params": {"name": name, "arguments": arguments},
        },
    )
    assert resp.status_code == 200, resp.text
    return resp.json()["result"]["content"][0]["text"]


def _make_cfg() -> AppConfig:
    return AppConfig(
        server=ServerConfig(
            auth_token="write-token",
            require_user_header=True,
            default_max_chars=12000,
        ),
        users={
            "alice@example.internal": {
                "sure": {"token": "alice-sure"},
                "tandoor": {"token": "alice-tan"},
                "mastodon": {"token": "alice-ma"},
                "forgejo": {"token": "alice-fg"},
            },
            "bob@example.internal": {
                "sure": {"token": "bob-sure"},
                "tandoor": {"token": "bob-tan"},
                "mastodon": {"token": "bob-ma"},
                "forgejo": {"token": "bob-fg"},
            },
        },
        services={
            "sure": {"base_url": "http://sure.local", "mode": "mcp"},
            "tandoor": {"base_url": "http://tandoor.local"},
            "mastodon": {"base_url": "http://mastodon.local"},
            "forgejo": {"base_url": "http://forgejo.local"},
        },
    )


def _handler(records: list[httpx.Request]):
    def handle(request: httpx.Request) -> httpx.Response:
        records.append(request)
        path = request.url.path
        method = request.method
        url = str(request.url)

        if "sure.local" in url:
            if path == "/mcp":
                return httpx.Response(
                    200,
                    json={"jsonrpc": "2.0", "id": 1, "result": {"accounts": [{"name": "MCP Checking"}]}},
                )
            assert request.headers.get("x-api-key") in ("alice-sure", "bob-sure")
            who = "Alice" if request.headers.get("x-api-key") == "alice-sure" else "Bob"
            if path == "/api/v1/accounts/acc-1":
                return httpx.Response(200, json={"id": "acc-1", "name": f"{who} Checking"})
            if path == "/api/v1/categories":
                if method == "POST":
                    return httpx.Response(201, json={"id": "cat-new", "name": "Food"})
                return httpx.Response(200, json={"categories": [{"id": "cat-1", "name": "Food"}]})
            if path == "/api/v1/categories/cat-1":
                return httpx.Response(200, json={"id": "cat-1", "name": "Food"})
            if path == "/api/v1/transactions":
                return httpx.Response(201, json={"id": "tx-new", "name": "Groceries"})
            if path == "/api/v1/transactions/tx-new":
                if method == "PATCH":
                    return httpx.Response(200, json={"id": "tx-new", "name": "Updated"})
                if method == "DELETE":
                    return httpx.Response(204)
                return httpx.Response(200, json={"id": "tx-new", "name": "Groceries"})
            return httpx.Response(404, json={"error": f"unhandled sure {method} {path}"})

        if "tandoor.local" in url:
            assert request.headers.get("authorization") in ("Bearer alice-tan", "Bearer bob-tan")
            if path == "/api/recipe/":
                return httpx.Response(201, json={"id": 101, "name": "Soup", "servings": 2})
            if path == "/api/meal-type/2/":
                return httpx.Response(200, json={"id": 2, "name": "Dinner"})
            if path == "/api/recipe/101/":
                if method == "GET":
                    return httpx.Response(200, json={"id": 101, "name": "Soup"})
                if method == "PATCH":
                    return httpx.Response(200, json={"id": 101, "name": "Better Soup", "servings": 3})
                if method == "DELETE":
                    return httpx.Response(204)
                return httpx.Response(404)
            if path == "/api/meal-plan/":
                return httpx.Response(
                    201,
                    json={
                        "id": 201,
                        "from_date": "2026-11-30",
                        "meal_type": {"id": 2, "name": "Dinner"},
                        "recipe": {"id": 101, "name": "Soup"},
                        "servings": 2,
                    },
                )
            if path == "/api/meal-plan/201/":
                if method == "PATCH":
                    return httpx.Response(
                        200,
                        json={"id": 201, "title": "Friday dinner", "meal_type": {"id": 2, "name": "Dinner"}},
                    )
                if method == "DELETE":
                    return httpx.Response(204)
                return httpx.Response(404)
            if path == "/api/shopping-list-entry/":
                return httpx.Response(201, json={"id": 301, "food": {"name": "Tofu"}, "amount": 2, "checked": False})
            if path == "/api/shopping-list-entry/301/":
                if method == "PATCH":
                    return httpx.Response(200, json={"id": 301, "food": {"name": "Tofu"}, "amount": 2, "checked": True})
                if method == "DELETE":
                    return httpx.Response(204)
                return httpx.Response(404)
            return httpx.Response(404, json={"error": f"unhandled tandoor {method} {path}"})

        if "mastodon.local" in url:
            assert request.headers.get("authorization") in ("Bearer alice-ma", "Bearer bob-ma")
            if path == "/api/v1/statuses" and method == "POST":
                return httpx.Response(
                    200,
                    json={
                        "id": "s-new",
                        "created_at": "2026-11-29T00:00:00Z",
                        "visibility": "unlisted",
                        "content": "<p>Hello</p>",
                        "account": {"acct": "alice"},
                        "favourited": False,
                        "bookmarked": False,
                    },
                )
            if path == "/api/v1/statuses/s-new":
                if method == "PUT":
                    return httpx.Response(
                        200,
                        json={
                            "id": "s-new",
                            "edited_at": "2026-11-29T00:01:00Z",
                            "visibility": "unlisted",
                            "content": "<p>Edited</p>",
                            "account": {"acct": "alice"},
                            "favourited": False,
                            "bookmarked": False,
                        },
                    )
                if method == "DELETE":
                    return httpx.Response(200, json={"id": "s-new", "text": "Edited"})
                return httpx.Response(
                    200,
                    json={
                        "id": "s-new",
                        "visibility": "unlisted",
                        "content": "<p>Hello</p>",
                        "account": {"acct": "alice"},
                        "favourited": True,
                        "bookmarked": True,
                    },
                )
            for action in ("bookmark", "unbookmark", "favourite", "unfavourite"):
                if path == f"/api/v1/statuses/s-new/{action}":
                    return httpx.Response(
                        200,
                        json={
                            "id": "s-new",
                            "content": "<p>Hello</p>",
                            "account": {"acct": "alice"},
                            "favourited": action == "favourite",
                            "bookmarked": action == "bookmark",
                        },
                    )
            return httpx.Response(404, json={"error": f"unhandled mastodon {method} {path}"})

        if "forgejo.local" in url:
            assert request.headers.get("authorization") in ("token alice-fg", "token bob-fg")
            if path == "/api/v1/user/repos" and method == "POST":
                return httpx.Response(201, json={"id": 11, "full_name": "alice/mcp-demo", "private": True})
            if path == "/api/v1/repos/il/mcp":
                return httpx.Response(200, json={"id": 12, "full_name": "il/mcp", "default_branch": "main"})
            if path == "/api/v1/repos/il/mcp/issues" and method == "POST":
                return httpx.Response(201, json={"id": 41, "number": 1, "title": "Bug", "state": "open"})
            if path == "/api/v1/repos/il/mcp/issues/1":
                if method == "PATCH":
                    return httpx.Response(200, json={"id": 41, "number": 1, "title": "Bug", "state": "closed"})
                if method == "DELETE":
                    return httpx.Response(204)
                return httpx.Response(200, json={"id": 41, "number": 1, "title": "Bug", "state": "open"})
            if path == "/api/v1/repos/il/mcp/issues/1/comments" and method == "POST":
                return httpx.Response(201, json={"id": 55, "body": "Looks good"})
            if path == "/api/v1/repos/il/mcp/issues/comments/55":
                if method == "PATCH":
                    return httpx.Response(200, json={"id": 55, "body": "Updated comment"})
                if method == "DELETE":
                    return httpx.Response(204)
            if "/contents/" in path:
                if method == "GET":
                    if path.endswith("dir"):
                        return httpx.Response(
                            200,
                            json=[{"name": "a.md", "path": "dir/a.md", "type": "file", "size": 3, "sha": "s1"}],
                        )
                    return httpx.Response(
                        200,
                        json={
                            "name": "hello world.md",
                            "path": "docs/hello world.md",
                            "sha": "blob-sha",
                            "size": 5,
                            "type": "file",
                            "encoding": "base64",
                            "content": base64.b64encode(b"hello").decode("ascii"),
                        },
                    )
                if method == "POST":
                    return httpx.Response(
                        201,
                        json={"content": {"path": "docs/hello world.md", "sha": "new-sha"}, "commit": {"sha": "commit-1"}},
                    )
                if method == "PUT":
                    return httpx.Response(
                        200,
                        json={"content": {"path": "docs/hello world.md", "sha": "updated-sha"}, "commit": {"sha": "commit-2"}},
                    )
                if method == "DELETE":
                    return httpx.Response(204)
            return httpx.Response(404, json={"error": f"unhandled forgejo {method} {path}"})

        return httpx.Response(404, json={"error": f"unhandled {method} {url}"})

    return handle


def _last(records: list[httpx.Request], method: str, path: str) -> httpx.Request:
    matches = [r for r in records if r.method == method and r.url.path == path]
    assert matches, f"no {method} {path} in {[f'{r.method} {r.url.path}' for r in records]}"
    return matches[-1]


def test_sure_writes_use_rest_and_keep_mcp_reads() -> None:
    records: list[httpx.Request] = []
    app = build_app(_make_cfg(), transport=httpx.MockTransport(_handler(records)))
    with TestClient(app) as client:
        # Existing read stays on Sure's MCP endpoint even while writes use REST.
        assert "MCP Checking" in _call(client, HOME, "alice@example.internal", "sure_accounts_summary_get", {})
        mcp_req = [r for r in records if r.url.path == "/mcp"]
        assert len(mcp_req) == 1 and json.loads(mcp_req[0].content)["params"]["name"] == "get_accounts"

        # Per-user isolation on REST reads.
        assert "Alice Checking" in _call(client, HOME, "alice@example.internal", "sure_account_get", {"account_id": "acc-1"})
        assert "Bob Checking" in _call(client, HOME, "bob@example.internal", "sure_account_get", {"account_id": "acc-1"})
        assert _last(records, "GET", "/api/v1/accounts/acc-1").headers["x-api-key"] == "bob-sure"

        created = _call(
            client,
            HOME,
            "alice@example.internal",
            "sure_transaction_create",
            {
                "account_id": "acc-1",
                "date": "2026-11-28",
                "amount": 75.5,
                "name": "Groceries",
                "nature": "expense",
                "category_id": "cat-1",
                "notes": "weekly",
                "currency": "usd",
            },
        )
        assert "tx-new" in created
        req = _last(records, "POST", "/api/v1/transactions")
        assert req.headers["x-api-key"] == "alice-sure"
        assert json.loads(req.content) == {
            "transaction": {
                "account_id": "acc-1",
                "date": "2026-11-28",
                "amount": 75.5,
                "name": "Groceries",
                "nature": "expense",
                "category_id": "cat-1",
                "notes": "weekly",
                "currency": "USD",
            }
        }

        updated = _call(
            client,
            HOME,
            "alice@example.internal",
            "sure_transaction_update",
            {"transaction_id": "tx-new", "name": "Updated", "category_id": ""},
        )
        assert "Updated" in updated
        req = _last(records, "PATCH", "/api/v1/transactions/tx-new")
        assert json.loads(req.content) == {"transaction": {"name": "Updated", "category_id": None}}

        deleted = _call(
            client, HOME, "alice@example.internal", "sure_transaction_delete", {"transaction_id": "tx-new"}
        )
        assert "deleted" in deleted
        assert _last(records, "DELETE", "/api/v1/transactions/tx-new")

        cat = _call(
            client,
            HOME,
            "alice@example.internal",
            "sure_category_create",
            {"name": "Food", "color": "#fff", "parent_id": "cat-root"},
        )
        assert "cat-new" in cat
        req = _last(records, "POST", "/api/v1/categories")
        assert json.loads(req.content) == {
            "category": {"name": "Food", "color": "#fff", "parent_id": "cat-root"}
        }

        # A user without Sure credentials gets a clear error and no REST call.
        before = len(records)
        denied = _call(client, HOME, "guest@example.internal", "sure_transaction_create", {
            "account_id": "acc-1", "date": "2026-11-28", "amount": 1, "name": "x"
        })
        assert "not configured for user guest@example.internal" in denied
        assert len(records) == before


def test_tandoor_writes_paths_payloads_and_checked_state() -> None:
    records: list[httpx.Request] = []
    app = build_app(_make_cfg(), transport=httpx.MockTransport(_handler(records)))
    with TestClient(app) as client:
        recipe = _call(
            client,
            HOME,
            "alice@example.internal",
            "tandoor_recipe_create",
            {"name": "Soup", "description": "Warm", "servings": 2, "steps": ["Boil water", "Add tofu"]},
        )
        assert "101" in recipe
        req = _last(records, "POST", "/api/recipe/")
        assert req.headers["authorization"] == "Bearer alice-tan"
        assert json.loads(req.content) == {
            "name": "Soup",
            "description": "Warm",
            "servings": 2,
            "steps": [
                {"name": "", "instruction": "Boil water", "order": 0, "ingredients": []},
                {"name": "", "instruction": "Add tofu", "order": 1, "ingredients": []},
            ],
        }

        assert "Better Soup" in _call(
            client, HOME, "alice@example.internal", "tandoor_recipe_update",
            {"recipe_id": 101, "name": "Better Soup", "servings": 3},
        )
        req = _last(records, "PATCH", "/api/recipe/101/")
        assert json.loads(req.content) == {"name": "Better Soup", "servings": 3}

        assert "deleted" in _call(
            client, HOME, "alice@example.internal", "tandoor_recipe_delete", {"recipe_id": 101}
        )
        assert _last(records, "DELETE", "/api/recipe/101/")

        plan = _call(
            client,
            HOME,
            "alice@example.internal",
            "tandoor_mealplan_create",
            {
                "from_date": "2026-11-30T18:00:00Z",
                "meal_type_id": 2,
                "recipe_id": 101,
                "servings": 2,
                "note": "family",
                "add_to_shopping": True,
            },
        )
        assert "201" in plan
        req = _last(records, "POST", "/api/meal-plan/")
        assert json.loads(req.content) == {
            "from_date": "2026-11-30T18:00:00Z",
            "meal_type": {"id": 2, "name": "Dinner"},
            "servings": 2,
            "recipe": {"id": 101, "name": "Soup"},
            "note": "family",
            "addshopping": True,
        }

        assert "Friday dinner" in _call(
            client, HOME, "alice@example.internal", "tandoor_mealplan_update",
            {"mealplan_id": 201, "title": "Friday dinner"},
        )
        assert json.loads(_last(records, "PATCH", "/api/meal-plan/201/").content) == {
            "title": "Friday dinner"
        }

        _call(
            client, HOME, "alice@example.internal", "tandoor_mealplan_update",
            {"mealplan_id": 201, "meal_type_id": 2},
        )
        assert json.loads(_last(records, "PATCH", "/api/meal-plan/201/").content) == {
            "meal_type": {"id": 2, "name": "Dinner"}
        }

        assert "deleted" in _call(
            client, HOME, "alice@example.internal", "tandoor_mealplan_delete", {"mealplan_id": 201}
        )
        assert _last(records, "DELETE", "/api/meal-plan/201/")

        entry = _call(
            client,
            HOME,
            "bob@example.internal",
            "tandoor_shopping_entry_create",
            {"food_name": "Tofu", "amount": 2, "unit_name": "pack"},
        )
        assert "301" in entry
        req = _last(records, "POST", "/api/shopping-list-entry/")
        assert req.headers["authorization"] == "Bearer bob-tan"
        assert json.loads(req.content) == {
            "food": {"name": "Tofu"},
            "amount": 2.0,
            "unit": {"name": "pack"},
        }

        checked = _call(
            client, HOME, "bob@example.internal", "tandoor_shopping_entry_update",
            {"entry_id": 301, "checked": True},
        )
        assert '"checked": true' in checked
        assert json.loads(_last(records, "PATCH", "/api/shopping-list-entry/301/").content) == {
            "checked": True
        }

        assert "deleted" in _call(
            client, HOME, "bob@example.internal", "tandoor_shopping_entry_delete", {"entry_id": 301}
        )
        assert _last(records, "DELETE", "/api/shopping-list-entry/301/")


def test_mastodon_status_writes_form_payloads_and_reactions() -> None:
    records: list[httpx.Request] = []
    app = build_app(_make_cfg(), transport=httpx.MockTransport(_handler(records)))
    with TestClient(app) as client:
        created = _call(
            client,
            HOME,
            "alice@example.internal",
            "mastodon_status_create",
            {
                "status": "Hello",
                "visibility": "unlisted",
                "spoiler_text": "cw",
                "sensitive": True,
                "idempotency_key": "idem-1",
                "language": "en",
            },
        )
        assert "s-new" in created
        req = _last(records, "POST", "/api/v1/statuses")
        assert req.headers["authorization"] == "Bearer alice-ma"
        assert req.headers["idempotency-key"] == "idem-1"
        assert req.headers["content-type"].startswith("application/x-www-form-urlencoded")
        form = parse_qs(req.content.decode())
        assert form == {
            "status": ["Hello"],
            "visibility": ["unlisted"],
            "spoiler_text": ["cw"],
            "sensitive": ["true"],
            "language": ["en"],
        }

        assert "Hello" in _call(
            client, HOME, "bob@example.internal", "mastodon_status_get", {"status_id": "s-new"}
        )
        assert _last(records, "GET", "/api/v1/statuses/s-new").headers["authorization"] == "Bearer bob-ma"

        edited = _call(
            client,
            HOME,
            "alice@example.internal",
            "mastodon_status_update",
            {"status_id": "s-new", "status": "Edited", "spoiler_text": "", "sensitive": False},
        )
        assert "Edited" in edited
        req = _last(records, "PUT", "/api/v1/statuses/s-new")
        assert parse_qs(req.content.decode(), keep_blank_values=True) == {
            "status": ["Edited"],
            "spoiler_text": [""],
            "sensitive": ["false"],
        }

        for action, tool, arg in (
            ("bookmark", "mastodon_status_bookmark", {"bookmarked": True}),
            ("unbookmark", "mastodon_status_bookmark", {"bookmarked": False}),
            ("favourite", "mastodon_status_favourite", {"favourited": True}),
            ("unfavourite", "mastodon_status_favourite", {"favourited": False}),
        ):
            _call(client, HOME, "alice@example.internal", tool, {"status_id": "s-new", **arg})
            assert _last(records, "POST", f"/api/v1/statuses/s-new/{action}")

        assert "deleted" in _call(
            client, HOME, "alice@example.internal", "mastodon_status_delete", {"status_id": "s-new"}
        )
        assert _last(records, "DELETE", "/api/v1/statuses/s-new")

        before = len(records)
        bad = _call(
            client, HOME, "alice@example.internal", "mastodon_status_create",
            {"status": "x", "visibility": "world"},
        )
        assert "visibility" in bad
        assert len(records) == before


def test_forgejo_writes_files_issues_and_admin_boundary() -> None:
    records: list[httpx.Request] = []
    app = build_app(_make_cfg(), transport=httpx.MockTransport(_handler(records)))
    with TestClient(app) as client:
        assert "mcp-demo" in _call(
            client, OPS, "alice@example.internal", "forgejo_repo_create",
            {"name": "mcp-demo", "description": "Demo", "private": True},
        )
        assert json.loads(_last(records, "POST", "/api/v1/user/repos").content) == {
            "name": "mcp-demo", "description": "Demo", "private": True, "auto_init": True
        }

        assert "il/mcp" in _call(
            client, OPS, "bob@example.internal", "forgejo_repo_get", {"owner": "il", "repo": "mcp"}
        )
        assert _last(records, "GET", "/api/v1/repos/il/mcp").headers["authorization"] == "token bob-fg"

        issue = _call(
            client, OPS, "alice@example.internal", "forgejo_issue_create",
            {"owner": "il", "repo": "mcp", "title": "Bug", "body": "details", "labels": [3]},
        )
        assert '"number": 1' in issue
        assert json.loads(_last(records, "POST", "/api/v1/repos/il/mcp/issues").content) == {
            "title": "Bug", "body": "details", "labels": [3]
        }

        assert "closed" in _call(
            client, OPS, "alice@example.internal", "forgejo_issue_update",
            {"owner": "il", "repo": "mcp", "index": 1, "state": "closed"},
        )
        assert json.loads(_last(records, "PATCH", "/api/v1/repos/il/mcp/issues/1").content) == {
            "state": "closed"
        }

        assert "55" in _call(
            client, OPS, "alice@example.internal", "forgejo_issue_comment_create",
            {"owner": "il", "repo": "mcp", "index": 1, "body": "Looks good"},
        )
        assert json.loads(_last(records, "POST", "/api/v1/repos/il/mcp/issues/1/comments").content) == {
            "body": "Looks good"
        }

        assert "Updated comment" in _call(
            client, OPS, "alice@example.internal", "forgejo_issue_comment_update",
            {"owner": "il", "repo": "mcp", "comment_id": 55, "body": "Updated comment"},
        )
        assert json.loads(_last(records, "PATCH", "/api/v1/repos/il/mcp/issues/comments/55").content) == {
            "body": "Updated comment"
        }

        assert "deleted" in _call(
            client, OPS, "alice@example.internal", "forgejo_issue_comment_delete",
            {"owner": "il", "repo": "mcp", "comment_id": 55},
        )
        assert _last(records, "DELETE", "/api/v1/repos/il/mcp/issues/comments/55")

        created_file = _call(
            client, OPS, "alice@example.internal", "forgejo_file_create",
            {"owner": "il", "repo": "mcp", "path": "docs/hello world.md", "content": "hello", "message": "add"},
        )
        assert "new-sha" in created_file
        req = [r for r in records if r.method == "POST" and "/contents/" in r.url.path][-1]
        assert b"hello%20world.md" in req.url.raw_path
        assert json.loads(req.content) == {
            "content": base64.b64encode(b"hello").decode("ascii"),
            "message": "add",
        }

        updated_file = _call(
            client, OPS, "alice@example.internal", "forgejo_file_update",
            {
                "owner": "il",
                "repo": "mcp",
                "path": "docs/hello world.md",
                "content": "updated",
                "message": "edit",
                "sha": "blob-sha",
            },
        )
        assert "updated-sha" in updated_file
        req = [r for r in records if r.method == "PUT" and "/contents/" in r.url.path][-1]
        assert json.loads(req.content) == {
            "content": base64.b64encode(b"updated").decode("ascii"),
            "message": "edit",
            "sha": "blob-sha",
        }

        read_file = _call(
            client, OPS, "alice@example.internal", "forgejo_file_get",
            {"owner": "il", "repo": "mcp", "path": "docs/hello world.md"},
        )
        assert "hello" in read_file

        assert "deleted" in _call(
            client, OPS, "alice@example.internal", "forgejo_file_delete",
            {
                "owner": "il",
                "repo": "mcp",
                "path": "docs/hello world.md",
                "message": "remove",
                "sha": "blob-sha",
            },
        )
        req = [r for r in records if r.method == "DELETE" and "/contents/" in r.url.path][-1]
        assert json.loads(req.content) == {"message": "remove", "sha": "blob-sha"}

        # Non-admin traffic never reaches Forgejo.
        before = len(records)
        resp = client.post(
            OPS + "/",
            headers=_headers("alice@example.internal", role="user"),
            json={"jsonrpc": "2.0", "id": 1, "method": "tools/list"},
        )
        assert resp.status_code == 403
        assert len(records) == before

        # Empty IDs are rejected before an HTTP call is made.
        before = len(records)
        bad = _call(client, OPS, "alice@example.internal", "forgejo_issue_get", {"owner": " ", "repo": "mcp", "index": 1})
        assert "owner is required" in bad
        assert len(records) == before


def test_write_failures_are_sanitized_conflicts_and_redirects_not_followed() -> None:
    def conflict_handler(request: httpx.Request) -> httpx.Response:
        if request.url.path.startswith("/api/v1/transactions/"):
            return httpx.Response(409, json={"message": "duplicate external id"})
        return httpx.Response(412, json={"message": "sha does not match"})

    app = build_app(_make_cfg(), transport=httpx.MockTransport(conflict_handler))
    with TestClient(app) as client:
        sure = _call(
            client, HOME, "alice@example.internal", "sure_transaction_update",
            {"transaction_id": "tx-conflict", "name": "x"},
        )
        assert "409" in sure and "duplicate external id" in sure
        assert "alice-sure" not in sure

        forgejo = _call(
            client, OPS, "alice@example.internal", "forgejo_file_update",
            {
                "owner": "il",
                "repo": "mcp",
                "path": "docs/a.md",
                "content": "x",
                "message": "edit",
                "sha": "old-sha",
            },
        )
        assert "412" in forgejo and "sha does not match" in forgejo
        assert "alice-fg" not in forgejo

    redirects: list[httpx.Request] = []

    def redirect_handler(request: httpx.Request) -> httpx.Response:
        redirects.append(request)
        return httpx.Response(307, headers={"Location": "http://elsewhere.local/collect"})

    app = build_app(_make_cfg(), transport=httpx.MockTransport(redirect_handler))
    with TestClient(app) as client:
        out = _call(
            client, HOME, "alice@example.internal", "sure_transaction_create",
            {"account_id": "acc", "date": "2026-11-29", "amount": 1, "name": "x"},
        )
        assert "redirect refused" in out
        assert len(redirects) == 1
        assert redirects[0].method == "POST"


def _tools(client: TestClient, endpoint: str, email: str, role: str = "admin") -> dict[str, dict[str, Any]]:
    resp = client.post(
        endpoint + "/",
        headers=_headers(email, role),
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/list"},
    )
    assert resp.status_code == 200, resp.text
    return {tool["name"]: tool for tool in resp.json()["result"]["tools"]}


def test_new_mutations_expose_accurate_annotations() -> None:
    app = build_app(_make_cfg(), transport=httpx.MockTransport(lambda request: httpx.Response(500)))
    with TestClient(app) as client:
        home = _tools(client, HOME, "alice@example.internal")
        ops = _tools(client, OPS, "alice@example.internal")

        expected_home = {
            "sure_category_create": (False, False, False),
            "sure_transaction_create": (False, False, False),
            "sure_transaction_update": (False, True, True),
            "sure_transaction_delete": (False, True, True),
            "tandoor_recipe_create": (False, False, False),
            "tandoor_recipe_update": (False, True, True),
            "tandoor_recipe_delete": (False, True, True),
            "tandoor_mealplan_create": (False, False, False),
            "tandoor_mealplan_update": (False, True, True),
            "tandoor_mealplan_delete": (False, True, True),
            "tandoor_shopping_entry_create": (False, False, False),
            "tandoor_shopping_entry_update": (False, True, True),
            "tandoor_shopping_entry_delete": (False, True, True),
            "mastodon_status_create": (False, False, False),
            "mastodon_status_update": (False, True, True),
            "mastodon_status_delete": (False, True, True),
            "mastodon_status_bookmark": (False, False, True),
            "mastodon_status_favourite": (False, False, True),
        }
        for name, (read_only, destructive, idempotent) in expected_home.items():
            annotations = home[name]["annotations"]
            assert annotations["readOnlyHint"] is read_only
            assert annotations["destructiveHint"] is destructive
            assert annotations["idempotentHint"] is idempotent
            assert annotations["openWorldHint"] is True

        expected_ops = {
            "forgejo_repo_create": (False, False, False),
            "forgejo_repo_update": (False, True, True),
            "forgejo_repo_delete": (False, True, True),
            "forgejo_issue_create": (False, False, False),
            "forgejo_issue_update": (False, True, True),
            "forgejo_issue_delete": (False, True, True),
            "forgejo_issue_comment_create": (False, False, False),
            "forgejo_issue_comment_update": (False, True, True),
            "forgejo_issue_comment_delete": (False, True, True),
            "forgejo_file_create": (False, False, False),
            "forgejo_file_update": (False, True, False),
            "forgejo_file_delete": (False, True, True),
        }
        for name, (read_only, destructive, idempotent) in expected_ops.items():
            annotations = ops[name]["annotations"]
            assert annotations["readOnlyHint"] is read_only
            assert annotations["destructiveHint"] is destructive
            assert annotations["idempotentHint"] is idempotent
            assert annotations["openWorldHint"] is True

        # Existing read tool names remain available for compatibility.
        assert "sure_accounts_summary_get" in home
        assert "tandoor_recipes_search" in home
        assert "mastodon_bookmarks_list" in home
        assert "forgejo_repos_list" in ops
