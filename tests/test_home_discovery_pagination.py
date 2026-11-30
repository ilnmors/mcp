"""Mock-only discovery pagination tests for Tandoor and Mastodon."""
import json
import httpx
import pytest
from starlette.testclient import TestClient
from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app


def _app(handler):
    cfg = AppConfig(server=ServerConfig(auth_token="test", require_user_header=True, default_max_chars=16000),
        users={"a@example.internal": {"tandoor": {"token": "tan"}, "mastodon": {"token": "ma"}}},
        services={"tandoor": {"base_url": "http://tandoor.test"}, "mastodon": {"base_url": "http://mastodon.test"}})
    return build_app(cfg, transport=httpx.MockTransport(handler))


def _call(client, name, args):
    response = client.post("/mcp/home/", headers={"Authorization": "Bearer test", "X-OpenWebUI-User-Email": "a@example.internal",
        "X-OpenWebUI-User-Role": "admin", "Accept": "application/json, text/event-stream"},
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": name, "arguments": args}})
    assert response.status_code == 200
    result = response.json()["result"]
    assert not result.get("isError"), result
    return json.loads(result["content"][0]["text"])


@pytest.mark.parametrize("name,path,key", [
    ("tandoor_recipes_search", "/api/recipe/", "recipes"), ("tandoor_foods_search", "/api/food/", "foods"),
    ("tandoor_units_search", "/api/unit/", "units"), ("tandoor_mealplans_list", "/api/meal-plan/", "meal_plan")])
def test_tandoor_pages_preserve_total_and_omit_empty_query(name, path, key):
    def handler(req):
        assert req.url.path == path
        assert req.headers["authorization"] == "Bearer tan"
        assert "query" not in req.url.params
        assert req.url.params["page_size"] == "1"
        page = int(req.url.params["page"])
        return httpx.Response(200, json={"count": 2, "next": f"http://tandoor.test{path}?page=2" if page == 1 else None,
            "results": [{"id": page, "name": "item"}]})
    with TestClient(_app(handler)) as client:
        first = _call(client, name, {"limit": 1})
        second = _call(client, name, {"limit": 1, "page": first["next_page"]})
    assert first["total"] == second["total"] == 2
    assert first["page"] == 1 and second["page"] == 2
    assert first[key][0]["id"] == 1 and second[key][0]["id"] == 2
    assert second["next_page"] is None


def test_tandoor_page_local_checked_filter_and_mealplan_native_filter():
    def handler(req):
        assert "checked" not in req.url.params
        assert req.url.params["mealplan"] == "7"
        page = int(req.url.params["page"])
        return httpx.Response(200, json={"count": 2, "next": "http://tandoor.test/?page=2" if page == 1 else None,
            "results": [{"id": page, "checked": page == 1}]})
    with TestClient(_app(handler)) as client:
        first = _call(client, "tandoor_mealplan_shopping_entries_list", {"mealplan_id": 7, "checked": False, "limit": 1})
        second = _call(client, "tandoor_mealplan_shopping_entries_list", {"mealplan_id": 7, "checked": False, "limit": 1, "page": first["next_page"]})
    assert first["count"] == 0 and first["total"] == 2 and first["next_page"] == 2
    assert first["checked_filter_scope"] == "page"
    assert first["total_scope"] == "before_checked_filter"
    assert second["count"] == 1 and second["items"][0]["id"] == 2


def test_tandoor_empty_shopping_and_plain_step_create():
    def handler(req):
        if req.method == "POST":
            assert json.loads(req.content)["steps"] == [{"name": "", "instruction": "Mix", "order": 0, "ingredients": []}]
            return httpx.Response(201, json={"id": 9})
        assert "checked" not in req.url.params
        return httpx.Response(200, json={"count": 0, "next": None, "results": []})
    with TestClient(_app(handler)) as client:
        result = _call(client, "tandoor_shopping_entries_list", {"checked": None})
        assert result["count"] == result["total"] == 0
        assert result["next_page"] is None
        assert _call(client, "tandoor_recipe_create", {"name": "Soup", "steps": ["Mix"]})["id"] == 9


@pytest.mark.parametrize("name,path,key,local", [
    ("mastodon_home_statuses_list", "/api/v1/timelines/home", "statuses", False),
    ("mastodon_local_statuses_list", "/api/v1/timelines/public", "statuses", True),
    ("mastodon_public_statuses_list", "/api/v1/timelines/public", "statuses", False),
    ("mastodon_bookmarks_list", "/api/v1/bookmarks", "bookmarks", False)])
def test_mastodon_opaque_link_cursors_and_empty_page(name, path, key, local):
    def handler(req):
        assert req.url.path == path
        assert req.headers["authorization"] == "Bearer ma"
        assert (req.url.params.get("local") == "true") == local
        assert req.url.params["limit"] == "40"
        if req.url.params.get("max_id") == "opaque-bookmark-5":
            assert req.url.params["since_id"] == "3" and req.url.params["min_id"] == "4"
            return httpx.Response(200, json=[])
        return httpx.Response(200, json=[{"id": "99", "content": "<p>Hello</p>"}], headers={"Link":
            f'<http://mastodon.test{path}?max_id=opaque-bookmark-5>; rel="next", <http://mastodon.test{path}?min_id=opaque-new>; rel="prev"'})
    with TestClient(_app(handler)) as client:
        first = _call(client, name, {"limit": 100})
        second = _call(client, name, {"limit": 100, "max_id": first["next_max_id"], "since_id": "3", "min_id": "4"})
    assert first[key][0]["content"] == "Hello"
    assert first["next_max_id"] == "opaque-bookmark-5" and first["prev_min_id"] == "opaque-new"
    assert second["count"] == 0 and second["next_max_id"] is None and second["prev_min_id"] is None
