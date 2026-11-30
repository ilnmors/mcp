"""Stage 3-2 tests for /mcp/knowledge, /mcp/home, and /mcp/ops (all remaining 10 adapters)."""

from __future__ import annotations

import json

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app


def _all_mock_handler(request: httpx.Request) -> httpx.Response:
    url = str(request.url)
    path = request.url.path
    method = request.method

    # --- /mcp/knowledge ---
    if "outline.local" in url:
        if path == "/api/collections.list":
            return httpx.Response(200, json={"data": [{"id": "col1", "name": "Homelab", "description": "Docs"}]})
        if path == "/api/documents.search":
            return httpx.Response(
                200,
                json={"data": [{"context": "Setup <b>MCP</b>", "document": {"id": "doc1", "title": "MCP Guide", "collectionId": "col1"}}]},
            )
        if path == "/api/documents.info":
            return httpx.Response(200, json={"data": {"id": "doc1", "title": "MCP Guide", "text": "# Guide\nRead-only first"}})

    if "bookstack.local" in url:
        if path == "/api/search":
            return httpx.Response(200, json={"data": [{"id": 42, "type": "page", "name": "Network Map", "url": "https://bs/42"}]})
        if path == "/api/pages/42":
            return httpx.Response(200, json={"id": 42, "name": "Network Map", "html": "<p>vmm &amp; app &lt;LAN&gt;</p>"})

    if "linkding.local" in url and path == "/api/bookmarks/":
        return httpx.Response(
            200,
            json={"results": [{"id": 9, "title": "FastMCP Docs", "url": "https://gofastmcp.com", "tag_names": ["mcp"], "unread": True}]},
        )

    if "immich.local" in url:
        if path == "/api/search/smart":
            return httpx.Response(
                200,
                json={"assets": {"items": [{"id": "a1", "originalFileName": "seoul.jpg", "type": "IMAGE", "exifInfo": {"city": "Seoul"}}]}},
            )
        if path == "/api/albums":
            return httpx.Response(200, json=[{"id": "alb1", "albumName": "Jeju 2026", "assetCount": 25}])
        if path == "/api/assets/statistics":
            return httpx.Response(200, json={"images": 1200, "videos": 45, "total": 1245})

    # --- /mcp/home ---
    if "sure.local" in url:
        if path == "/mcp":
            assert "text/event-stream" in request.headers.get("accept", "")
            body = json.loads(request.content)
            tname = body["params"]["name"]
            if tname == "get_accounts":
                return httpx.Response(200, json={"jsonrpc": "2.0", "id": 1, "result": {"accounts": [{"name": "il) KB Checking"}]}})
            if tname == "get_transactions":
                return httpx.Response(200, json={"jsonrpc": "2.0", "id": 1, "result": {"transactions": [{"name": "GS25", "amount": 4500}]}})
        if path == "/api/v1/accounts":
            assert request.headers.get("x-api-key") == "sure-tok"
            return httpx.Response(200, json={"accounts": [{"name": "REST Checking"}]})
        if path == "/api/v1/transactions":
            assert request.headers.get("x-api-key") == "sure-tok"
            return httpx.Response(200, json={"transactions": [{"name": "REST GS25", "amount": 4500}]})

    if "tandoor.local" in url:
        if path == "/api/recipe/":
            return httpx.Response(200, json={"results": [{"id": 10, "name": "Doenjang Jjigae", "keywords": [{"name": "korean"}]}]})
        if path == "/api/recipe/10/":
            return httpx.Response(
                200,
                json={"id": 10, "name": "Doenjang Jjigae", "servings": 2, "steps": [{"name": "Boil", "instruction": "Simmer 15m", "ingredients": [{"food": {"name": "Tofu"}, "amount": 1, "unit": {"name": "pack"}}]}]},
            )
        if path == "/api/meal-plan/":
            # Test DRF paginated dict response
            return httpx.Response(
                200,
                json={"count": 1, "results": [{"id": 1, "from_date": "2026-11-28", "meal_type": {"name": "Dinner"}, "recipe": {"name": "Doenjang Jjigae"}}]},
            )
        if path == "/api/shopping-list-entry/":
            return httpx.Response(
                200,
                json={"count": 1, "results": [{"id": 3, "food": {"name": "Tofu"}, "amount": 2, "unit": {"name": "pack"}, "checked": False}]},
            )

    if "mastodon.local" in url:
        if path == "/api/v2/search":
            return httpx.Response(
                200,
                json={"statuses": [{"id": "s1", "account": {"acct": "il"}, "content": "<p>Linux &amp; Surface!</p>"}]},
            )
        if path == "/api/v1/bookmarks":
            return httpx.Response(
                200,
                json=[{"id": "s2", "account": {"acct": "dev"}, "content": "<p>Saved &quot;post&quot;</p>"}],
            )

    # --- /mcp/ops ---
    if "forgejo.local" in url:
        if path == "/api/v1/user/repos":
            return httpx.Response(200, json=[{"full_name": "il/mcp", "private": True, "open_issues_count": 1}])
        if path == "/api/v1/repos/il/mcp/issues":
            return httpx.Response(200, json=[{"number": 1, "title": "Add tests", "state": "open", "pull_request": None}])
        if path == "/api/v1/repos/il/mcp/commits":
            return httpx.Response(
                200,
                json=[
                    {"sha": "abcdef1234567890", "commit": {"message": "feat(mcp): init\n\nbody", "committer": {"date": "2026-11-27"}}},
                    {"sha": "1111111111111111", "commit": {"message": "", "committer": {"date": "2026-11-27"}}},
                ],
            )

    if "prometheus.local" in url:
        if path == "/api/v1/query":
            return httpx.Response(200, json={"data": {"resultType": "vector", "result": [{"metric": {"instance": "app"}, "value": [1, "1"]}]}})
        if path == "/api/v1/alerts":
            return httpx.Response(200, json={"data": {"alerts": []}})
        if path == "/api/v1/targets":
            return httpx.Response(
                200,
                json={"data": {"activeTargets": [{"labels": {"job": "node", "instance": "vmm"}, "health": "up"}, {"labels": {"job": "blackbox", "instance": "test"}, "health": "down", "lastError": "timeout"}]}},
            )

    if "loki.local" in url and path == "/loki/api/v1/query_range":
        q = request.url.params.get("query", "")
        assert request.headers.get("x-scope-orgid") == "ilnmors.internal"
        assert 'unit!~"(?i).*openwebui.*"' in q
        assert 'service_name!~"(?i).*quartermaster.*"' in q
        return httpx.Response(
            200,
            json={"data": {"result": [{"stream": {"host": "infra", "unit": "caddy"}, "values": [["1700000000", "ERROR upstream timeout"]]}]}},
        )

    return httpx.Response(404, json={"error": f"unhandled {method} {url}"})


def _make_full_cfg(sure_mode: str = "mcp") -> AppConfig:
    return AppConfig(
        server=ServerConfig(
            auth_token="stage32-token",
            require_user_header=False,
            default_user="il@example.internal",
            default_role="admin",
        ),
        users={
            "il@example.internal": {
                "outline": {"token": "out-tok"},
                "bookstack": {"token_id": "bs-id", "token_secret": "bs-sec"},
                "linkding": {"token": "ld-tok"},
                "immich": {"api_key": "im-key"},
                "sure": {"token": "sure-tok"},
                "tandoor": {"token": "tan-tok"},
                "mastodon": {"token": "ma-tok"},
                "forgejo": {"token": "fg-tok"},
            }
        },
        services={
            "outline": {"base_url": "http://outline.local"},
            "bookstack": {"base_url": "http://bookstack.local"},
            "linkding": {"base_url": "http://linkding.local"},
            "immich": {"base_url": "http://immich.local"},
            "sure": {"base_url": "http://sure.local", "mode": sure_mode},
            "tandoor": {"base_url": "http://tandoor.local"},
            "mastodon": {"base_url": "http://mastodon.local"},
            "forgejo": {"base_url": "http://forgejo.local"},
            "prometheus": {"base_url": "http://prometheus.local"},
            # Intentionally omit openwebui/quartermaster to verify hardcoded defaults are ALWAYS merged in
            "loki": {"base_url": "http://loki.local", "tenant": "ilnmors.internal", "excluded_units": ["vaultwarden"]},
        },
    )


def _call(client: TestClient, endpoint: str, name: str, arguments: dict) -> str:
    resp = client.post(
        endpoint,
        headers={
            "Authorization": "Bearer stage32-token",
            "Accept": "application/json, text/event-stream",
            "Content-Type": "application/json",
        },
        json={"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": {"name": name, "arguments": arguments}},
    )
    assert resp.status_code == 200
    return resp.json()["result"]["content"][0]["text"]


def test_knowledge_adapters_all() -> None:
    app = build_app(_make_full_cfg(), transport=httpx.MockTransport(_all_mock_handler))
    with TestClient(app) as client:
        assert "Homelab" in _call(client, "/mcp/knowledge", "outline_collections_list", {})
        assert "MCP Guide" in _call(client, "/mcp/knowledge", "outline_documents_search", {"query": "MCP"})
        assert "Read-only first" in _call(client, "/mcp/knowledge", "outline_document_get", {"document_id": "doc1"})
        assert "required" in _call(client, "/mcp/knowledge", "outline_document_get", {"document_id": "  "})

        assert "Network Map" in _call(client, "/mcp/knowledge", "bookstack_search", {"query": "Network"})
        bs_page = _call(client, "/mcp/knowledge", "bookstack_page_get", {"page_id": 42})
        assert "vmm & app <LAN>" in bs_page

        assert "FastMCP Docs" in _call(client, "/mcp/knowledge", "linkding_bookmarks_search", {"tag": "mcp", "unread_only": True})

        assert "Seoul" in _call(client, "/mcp/knowledge", "immich_assets_search", {"query": "seoul"})
        assert "Jeju 2026" in _call(client, "/mcp/knowledge", "immich_albums_list", {})
        assert "1245" in _call(client, "/mcp/knowledge", "immich_statistics_get", {})


def test_home_adapters_all() -> None:
    app = build_app(_make_full_cfg("mcp"), transport=httpx.MockTransport(_all_mock_handler))
    with TestClient(app) as client:
        assert "KB Checking" in _call(client, "/mcp/home", "sure_accounts_summary_get", {})
        assert "GS25" in _call(client, "/mcp/home", "sure_transactions_query", {"search": "GS25"})

        assert "Doenjang Jjigae" in _call(client, "/mcp/home", "tandoor_recipes_search", {"query": "Doenjang"})
        assert "Simmer 15m" in _call(client, "/mcp/home", "tandoor_recipe_get", {"recipe_id": 10})
        assert "Dinner" in _call(client, "/mcp/home", "tandoor_mealplans_list", {"from_date": "2026-11-28", "to_date": "2026-11-30"})
        assert "Tofu" in _call(client, "/mcp/home", "tandoor_shopping_entries_list", {"checked": False})

        assert "Linux & Surface!" in _call(client, "/mcp/home", "mastodon_search", {"query": "Surface"})
        assert 'Saved \\"post\\"' in _call(client, "/mcp/home", "mastodon_bookmarks_list", {})

    app_rest = build_app(_make_full_cfg("rest"), transport=httpx.MockTransport(_all_mock_handler))
    with TestClient(app_rest) as client:
        assert "REST Checking" in _call(client, "/mcp/home", "sure_accounts_summary_get", {})
        assert "REST GS25" in _call(client, "/mcp/home", "sure_transactions_query", {"search": "GS25"})


def test_ops_adapters_all() -> None:
    app = build_app(_make_full_cfg(), transport=httpx.MockTransport(_all_mock_handler))
    with TestClient(app) as client:
        assert "il/mcp" in _call(client, "/mcp/ops", "forgejo_repos_list", {})
        assert "Add tests" in _call(client, "/mcp/ops", "forgejo_issues_list", {"owner": "il", "repo": "mcp"})
        commits = _call(client, "/mcp/ops", "forgejo_commits_list", {"owner": "il", "repo": "mcp"})
        assert "feat(mcp): init" in commits

        assert "vector" in _call(client, "/mcp/ops", "prometheus_query", {"promql": "up"})
        assert '"count": 0' in _call(client, "/mcp/ops", "prometheus_alerts_list", {})
        down = _call(client, "/mcp/ops", "prometheus_down_targets_list", {})
        assert "blackbox" in down and "vmm" not in down

        # Default excluded units (openwebui, quartermaster) AND custom (vaultwarden) must all be blocked
        assert "excluded" in _call(client, "/mcp/ops", "loki_errors_query", {"unit": "quartermaster"}).lower()
        assert "excluded" in _call(client, "/mcp/ops", "loki_errors_query", {"unit": "vaultwarden"}).lower()
        loki_ok = _call(client, "/mcp/ops", "loki_errors_query", {"host": "infra", "unit": "caddy"})
        assert "ERROR upstream timeout" in loki_ok
