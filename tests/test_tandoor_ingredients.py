"""Protocol tests for Tandoor structured recipe ingredients against exact 2.7.8 payloads."""

from __future__ import annotations

import json
from typing import Any

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app

HOME = "/mcp/home"


def _headers(email: str, role: str = "admin") -> dict[str, str]:
    return {
        "Authorization": "Bearer tandoor-test",
        "X-OpenWebUI-User-Email": email,
        "X-OpenWebUI-User-Role": role,
        "Accept": "application/json, text/event-stream",
        "Content-Type": "application/json",
    }


def _make_cfg() -> AppConfig:
    return AppConfig(
        server=ServerConfig(
            auth_token="tandoor-test",
            require_user_header=True,
            default_max_chars=12000,
        ),
        users={
            "alice@example.internal": {"tandoor": {"token": "alice-tan"}},
            "bob@example.internal": {"tandoor": {"token": "bob-tan"}},
            "guest@example.internal": {},
        },
        services={"tandoor": {"base_url": "http://tandoor.local"}},
    )


def _call_result(
    client: TestClient, email: str, name: str, arguments: dict[str, Any]
) -> dict[str, Any]:
    resp = client.post(
        HOME + "/",
        headers=_headers(email),
        json={
            "jsonrpc": "2.0",
            "id": 1,
            "method": "tools/call",
            "params": {"name": name, "arguments": arguments},
        },
    )
    assert resp.status_code == 200, resp.text
    payload = resp.json()
    assert "result" in payload, payload
    return payload["result"]


def _call(client: TestClient, email: str, name: str, arguments: dict[str, Any]) -> str:
    result = _call_result(client, email, name, arguments)
    assert result.get("isError") is False, result
    return result["content"][0]["text"]


def _error_call(client: TestClient, email: str, name: str, arguments: dict[str, Any]) -> str:
    result = _call_result(client, email, name, arguments)
    assert result.get("isError") is True, result
    text = result["content"][0]["text"]
    assert json.loads(text)["ok"] is False
    return text


def _json_call(client: TestClient, email: str, name: str, arguments: dict[str, Any]) -> Any:
    return json.loads(_call(client, email, name, arguments))


def _last(records: list[httpx.Request], method: str, path: str) -> httpx.Request:
    matches = [r for r in records if r.method == method and r.url.path == path]
    assert matches, [(r.method, r.url.path) for r in records]
    return matches[-1]


def test_structured_create_sends_exact_nested_payload_and_user_token() -> None:
    records: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        records.append(request)
        if request.url.path == "/api/recipe/" and request.method == "POST":
            return httpx.Response(201, json={"id": 101, "name": "Bread", "servings": 4})
        return httpx.Response(404, json={"detail": f"unhandled {request.method} {request.url.path}"})

    app = build_app(_make_cfg(), transport=httpx.MockTransport(handler))
    with TestClient(app) as client:
        out = _json_call(
            client,
            "alice@example.internal",
            "tandoor_recipe_create",
            {
                "name": "Bread",
                "description": "",
                "servings": 4,
                "structured_steps": [
                    {
                        "name": "",
                        "instruction": "Mix",
                        "time": 5,
                        "show_as_header": False,
                        "ingredients": [
                            {"food": "Flour", "unit": "gram", "amount": 250, "note": "sifted"},
                            {
                                "food": "Salt",
                                "unit": None,
                                "amount": 0,
                                "no_amount": True,
                                "note": "",
                            },
                        ],
                    },
                    {"instruction": "Bake", "ingredients": []},
                ],
            },
        )
        assert out["id"] == 101

        req = _last(records, "POST", "/api/recipe/")
        assert req.headers["authorization"] == "Bearer alice-tan"
        assert req.headers["accept"] == "application/json"
        assert req.headers["content-type"] == "application/json"
        assert json.loads(req.content) == {
            "name": "Bread",
            "description": "",
            "servings": 4,
            "steps": [
                {
                    "order": 0,
                    "name": "",
                    "instruction": "Mix",
                    "time": 5,
                    "show_as_header": False,
                    "ingredients": [
                        {
                            "order": 0,
                            "food": {"name": "Flour"},
                            "unit": {"name": "gram"},
                            "amount": 250.0,
                            "note": "sifted",
                        },
                        {
                            "order": 1,
                            "food": {"name": "Salt"},
                            "unit": None,
                            "amount": 0.0,
                            "note": "",
                            "no_amount": True,
                        },
                    ],
                },
                {"order": 1, "instruction": "Bake", "ingredients": []},
            ],
        }
        assert len(records) == 1


def test_structured_update_keeps_nested_ids_and_clears_zero_false_and_empty() -> None:
    records: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        records.append(request)
        if request.url.path == "/api/recipe/55/" and request.method == "GET":
            return httpx.Response(
                200,
                json={
                    "id": 55,
                    "name": "Bread",
                    "steps": [
                        {"id": 501, "ingredients": [{"id": 601}, {"id": 602}]},
                        {"id": 502, "ingredients": [{"id": 603}]},
                    ],
                },
            )
        if request.url.path == "/api/recipe/55/" and request.method == "PATCH":
            return httpx.Response(200, json={"id": 55, "name": "Bread"})
        return httpx.Response(404, json={"detail": "unhandled"})

    app = build_app(_make_cfg(), transport=httpx.MockTransport(handler))
    with TestClient(app) as client:
        _call(
            client,
            "alice@example.internal",
            "tandoor_recipe_update",
            {
                "recipe_id": 55,
                "structured_steps": [
                    {
                        "id": 501,
                        "instruction": "Mix well",
                        "time": 0,
                        "show_as_header": False,
                        "ingredients": [
                            {
                                "id": 601,
                                "unit": None,
                                "is_header": False,
                                "amount": 0,
                                "note": "",
                                "no_amount": False,
                            },
                            {"food": "Yeast", "unit": "sachet", "amount": 1},
                        ],
                    },
                    {"id": 502, "name": "Rest", "ingredients": []},
                ],
            },
        )

        assert [r.method for r in records] == ["GET", "PATCH"]
        assert records[0].headers["authorization"] == "Bearer alice-tan"
        req = _last(records, "PATCH", "/api/recipe/55/")
        assert json.loads(req.content) == {
            "steps": [
                {
                    "order": 0,
                    "id": 501,
                    "instruction": "Mix well",
                    "time": 0,
                    "show_as_header": False,
                    "ingredients": [
                        {
                            "order": 0,
                            "id": 601,
                            "unit": None,
                            "is_header": False,
                            "amount": 0.0,
                            "note": "",
                            "no_amount": False,
                        },
                        {
                            "order": 1,
                            "food": {"name": "Yeast"},
                            "unit": {"name": "sachet"},
                            "amount": 1.0,
                        },
                    ],
                },
                {"order": 1, "id": 502, "name": "Rest", "ingredients": []},
            ]
        }


def test_update_rejects_steps_and_ingredients_owned_by_another_recipe() -> None:
    records: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        records.append(request)
        if request.url.path == "/api/recipe/55/" and request.method == "GET":
            return httpx.Response(
                200,
                json={
                    "id": 55,
                    "steps": [{"id": 501, "ingredients": [{"id": 601}]}],
                },
            )
        if request.method == "PATCH":
            return httpx.Response(200, json={"id": 55})
        return httpx.Response(404, json={"detail": "unhandled"})

    app = build_app(_make_cfg(), transport=httpx.MockTransport(handler))
    with TestClient(app) as client:
        foreign_step = _error_call(
            client,
            "alice@example.internal",
            "tandoor_recipe_update",
            {"recipe_id": 55, "structured_steps": [{"id": 999, "instruction": "x"}]},
        )
        assert "does not belong to this recipe" in foreign_step

        foreign_ingredient = _error_call(
            client,
            "alice@example.internal",
            "tandoor_recipe_update",
            {
                "recipe_id": 55,
                "structured_steps": [
                    {"id": 501, "ingredients": [{"id": 777, "note": "x"}]}
                ],
            },
        )
        assert "ingredient id 777 does not belong to step id 501" in foreign_ingredient

        duplicate = _error_call(
            client,
            "alice@example.internal",
            "tandoor_recipe_update",
            {
                "recipe_id": 55,
                "structured_steps": [
                    {"id": 501, "instruction": "a"},
                    {"id": 501, "instruction": "b"},
                ],
            },
        )
        assert "duplicate step id 501" in duplicate

        assert [r.method for r in records] == ["GET", "GET", "GET"]
        assert not any(r.method == "PATCH" for r in records)


def test_create_validation_rejects_ambiguous_ids_and_incomplete_ingredients() -> None:
    records: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        records.append(request)
        return httpx.Response(201, json={"id": 1})

    app = build_app(_make_cfg(), transport=httpx.MockTransport(handler))
    with TestClient(app) as client:
        both = _error_call(
            client,
            "alice@example.internal",
            "tandoor_recipe_create",
            {"name": "x", "steps": ["a"], "structured_steps": [{"instruction": "b"}]},
        )
        assert "either steps or structured_steps" in both

        both_update = _error_call(
            client,
            "alice@example.internal",
            "tandoor_recipe_update",
            {
                "recipe_id": 55,
                "steps": ["a"],
                "structured_steps": [{"instruction": "b"}],
            },
        )
        assert "either steps or structured_steps" in both_update

        nested_id = _error_call(
            client,
            "alice@example.internal",
            "tandoor_recipe_create",
            {"name": "x", "structured_steps": [{"id": 5, "instruction": "b"}]},
        )
        assert "step id is not allowed when creating" in nested_id

        ingredient_id = _error_call(
            client,
            "alice@example.internal",
            "tandoor_recipe_create",
            {
                "name": "x",
                "structured_steps": [
                    {"instruction": "b", "ingredients": [{"id": 6, "food": "Flour", "amount": 1}]}
                ],
            },
        )
        assert "ingredient id is not allowed when creating" in ingredient_id

        missing_food = _error_call(
            client,
            "alice@example.internal",
            "tandoor_recipe_create",
            {
                "name": "x",
                "structured_steps": [
                    {"instruction": "b", "ingredients": [{"unit": "g", "amount": 1}]}
                ],
            },
        )
        assert "food is required" in missing_food

        missing_amount = _error_call(
            client,
            "alice@example.internal",
            "tandoor_recipe_create",
            {
                "name": "x",
                "structured_steps": [
                    {"instruction": "b", "ingredients": [{"food": "Flour"}]}
                ],
            },
        )
        assert "amount is required" in missing_amount

        header_food = _error_call(
            client,
            "alice@example.internal",
            "tandoor_recipe_create",
            {
                "name": "x",
                "structured_steps": [
                    {
                        "instruction": "b",
                        "ingredients": [
                            {"is_header": True, "food": "Flour", "amount": 0}
                        ],
                    }
                ],
            },
        )
        assert "header ingredient cannot have food" in header_food

        # Unknown nested fields are rejected by the discovered schema before any HTTP call.
        unknown = _call_result(
            client,
            "alice@example.internal",
            "tandoor_recipe_create",
            {"name": "x", "structured_steps": [{"instruction": "b", "bogus": 1}]},
        )
        assert unknown["isError"] is True
        assert "Extra inputs are not permitted" in unknown["content"][0]["text"]

        assert records == []


def test_recipe_get_returns_step_and_ingredient_ids_and_flags() -> None:
    records: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        records.append(request)
        if request.url.path == "/api/recipe/77/":
            return httpx.Response(
                200,
                json={
                    "id": 77,
                    "name": "Bread",
                    "servings": 4,
                    "steps": [
                        {
                            "id": 501,
                            "name": "Dough",
                            "instruction": "Mix",
                            "time": 5,
                            "show_as_header": False,
                            "ingredients": [
                                {
                                    "id": 601,
                                    "food": {"id": 9, "name": "Flour"},
                                    "amount": "250.00",
                                    "unit": {"id": 3, "name": "gram"},
                                    "note": "sifted",
                                    "no_amount": False,
                                    "is_header": False,
                                }
                            ],
                        }
                    ],
                },
            )
        return httpx.Response(404)

    app = build_app(_make_cfg(), transport=httpx.MockTransport(handler))
    with TestClient(app) as client:
        out = _json_call(
            client, "alice@example.internal", "tandoor_recipe_get", {"recipe_id": 77}
        )
        assert out == {
            "ok": True,
            "id": 77,
            "name": "Bread",
            "servings": 4,
            "steps": [
                {
                    "id": 501,
                    "name": "Dough",
                    "instruction": "Mix",
                    "time": 5,
                    "show_as_header": False,
                    "ingredients": [
                        {
                            "id": 601,
                            "food": "Flour",
                            "amount": "250.00",
                            "unit": "gram",
                            "note": "sifted",
                            "no_amount": False,
                            "is_header": False,
                        }
                    ],
                }
            ],
        }
        assert records[0].headers["authorization"] == "Bearer alice-tan"


def test_food_and_unit_search_payload_and_per_user_tokens() -> None:
    records: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        records.append(request)
        if request.url.path == "/api/food/":
            return httpx.Response(
                200,
                json={
                    "count": 1,
                    "results": [{"id": 9, "name": "Flour", "plural_name": None}],
                },
            )
        if request.url.path == "/api/unit/":
            return httpx.Response(
                200,
                json={"count": 1, "results": [{"id": 3, "name": "gram", "plural_name": "grams"}]},
            )
        return httpx.Response(404, json={"detail": "unhandled"})

    app = build_app(_make_cfg(), transport=httpx.MockTransport(handler))
    with TestClient(app) as client:
        foods = _json_call(
            client,
            "alice@example.internal",
            "tandoor_foods_search",
            {"query": "flour", "limit": 5},
        )
        assert foods == {"ok": True, "count": 1, "page": 1, "page_size": 5, "total": 1,
                         "next_page": None, "foods": [{"id": 9, "name": "Flour", "plural_name": None}]}
        req = _last(records, "GET", "/api/food/")
        assert req.headers["authorization"] == "Bearer alice-tan"
        assert dict(req.url.params) == {
            "page_size": "5",
            "page": "1",
            "simple": "true",
            "query": "flour",
        }

        units = _json_call(
            client, "bob@example.internal", "tandoor_units_search", {"limit": 5}
        )
        assert units == {
            "ok": True,
            "count": 1,
            "page": 1,
            "page_size": 5,
            "total": 1,
            "next_page": None,
            "units": [{"id": 3, "name": "gram", "plural_name": "grams"}],
        }
        req = _last(records, "GET", "/api/unit/")
        assert req.headers["authorization"] == "Bearer bob-tan"
        assert dict(req.url.params) == {"page_size": "5", "page": "1"}


def test_plain_steps_update_sends_required_ingredient_lists() -> None:
    records: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        records.append(request)
        if request.url.path == "/api/recipe/55/" and request.method == "PATCH":
            return httpx.Response(200, json={"id": 55, "name": "Bread"})
        return httpx.Response(404, json={"detail": "unhandled"})

    app = build_app(_make_cfg(), transport=httpx.MockTransport(handler))
    with TestClient(app) as client:
        _call(
            client,
            "alice@example.internal",
            "tandoor_recipe_update",
            {"recipe_id": 55, "steps": ["Boil", "Serve"]},
        )
        assert [r.method for r in records] == ["PATCH"]
        assert json.loads(records[0].content) == {
            "steps": [
                {"name": "", "instruction": "Boil", "order": 0, "ingredients": []},
                {"name": "", "instruction": "Serve", "order": 1, "ingredients": []},
            ]
        }


def test_redirects_are_refused_for_reads_and_writes() -> None:
    records: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        records.append(request)
        return httpx.Response(307, headers={"Location": "http://elsewhere.local/collect"})

    app = build_app(_make_cfg(), transport=httpx.MockTransport(handler))
    with TestClient(app) as client:
        read = _error_call(
            client, "alice@example.internal", "tandoor_recipe_get", {"recipe_id": 1}
        )
        assert "redirect refused" in read

        write = _error_call(
            client,
            "alice@example.internal",
            "tandoor_recipe_create",
            {"name": "x", "steps": ["a"]},
        )
        assert "redirect refused" in write

        search = _error_call(
            client, "alice@example.internal", "tandoor_foods_search", {"query": "x"}
        )
        assert "redirect refused" in search

        assert [r.method for r in records] == ["GET", "POST", "GET"]
        assert all(r.url.host == "tandoor.local" for r in records)


def test_write_errors_are_sanitized_and_guest_is_denied() -> None:
    records: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        records.append(request)
        return httpx.Response(400, json={"detail": "rejected alice-tan token"})

    app = build_app(_make_cfg(), transport=httpx.MockTransport(handler))
    with TestClient(app) as client:
        out = _error_call(
            client,
            "alice@example.internal",
            "tandoor_recipe_create",
            {"name": "x", "steps": ["a"]},
        )
        assert "HTTP 400" in out
        assert "alice-tan" not in out
        assert "[REDACTED]" in out

        before = len(records)
        denied = _call_result(
            client,
            "guest@example.internal",
            "tandoor_recipe_create",
            {"name": "x"},
        )
        assert denied["isError"] is True
        assert "not configured for user guest@example.internal" in denied["content"][0]["text"]
        assert len(records) == before


def test_structured_tool_annotations_and_schema_are_discoverable() -> None:
    app = build_app(_make_cfg(), transport=httpx.MockTransport(lambda r: httpx.Response(500)))
    with TestClient(app) as client:
        resp = client.post(
            HOME + "/",
            headers=_headers("alice@example.internal"),
            json={"jsonrpc": "2.0", "id": 1, "method": "tools/list"},
        )
        tools = {tool["name"]: tool for tool in resp.json()["result"]["tools"]}

        for name in ("tandoor_foods_search", "tandoor_units_search", "tandoor_recipe_get"):
            annotations = tools[name]["annotations"]
            assert annotations["readOnlyHint"] is True
            assert annotations["destructiveHint"] is False
            assert annotations["idempotentHint"] is True
            assert annotations["openWorldHint"] is True

        create = tools["tandoor_recipe_create"]
        assert create["annotations"]["readOnlyHint"] is False
        assert create["annotations"]["destructiveHint"] is False
        update = tools["tandoor_recipe_update"]
        assert update["annotations"]["readOnlyHint"] is False
        assert update["annotations"]["destructiveHint"] is True

        schema = create["inputSchema"]
        step_schema = schema["$defs"]["TandoorStepInput"]
        ingredient_schema = schema["$defs"]["TandoorIngredientInput"]
        assert step_schema["additionalProperties"] is False
        assert ingredient_schema["additionalProperties"] is False
        assert set(step_schema["properties"]) == {
            "id",
            "name",
            "instruction",
            "time",
            "show_as_header",
            "ingredients",
        }
        assert set(ingredient_schema["properties"]) == {
            "id",
            "food",
            "unit",
            "amount",
            "note",
            "no_amount",
            "is_header",
        }
        assert "structured_steps" in schema["properties"]
        assert "steps" in schema["properties"]
