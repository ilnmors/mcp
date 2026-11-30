"""Protocol output remains parseable and never silently skips a result page."""

import base64
import json

import pytest

from ilnmors_mcp.limits import format_json, normalize_tool_output


def test_large_bookmark_page_keeps_ids_cursors_and_valid_json():
    rows = [{"id": i, "title": f"Episode {i}", "description": "설명" * 2000,
             "url": f"https://example.test/episode/{i}"} for i in range(300, 330)]
    data = json.loads(format_json({"count": 30, "results": rows, "next_offset": 30}))
    assert [r["id"] for r in data["results"]] == list(range(300, 330))
    assert data["next_offset"] == 30
    assert data["_mcp_meta"]["truncated"] is True
    assert len(format_json({"count": 30, "results": rows, "next_offset": 30})) <= 6000


def test_oversize_page_fails_explicitly_instead_of_skipping_rows():
    rows = [{"id": "id" + str(i) * 500, "title": "x"} for i in range(40)]
    rendered, error = normalize_tool_output(json.dumps({"results": rows, "next_cursor": "next"}))
    data = json.loads(rendered)
    assert error is True
    assert data["error"] == "output_limit"
    assert data["_mcp_meta"]["retry_same_page"] is True
    assert "next_cursor" not in data


@pytest.mark.parametrize("budget", [4, 18, 80, 200, 6000])
def test_every_supported_output_budget_returns_complete_json(budget):
    text = format_json({"rows": [{"id": "x" * 7000}], "notes": "한글" * 9000}, budget)
    json.loads(text)
    assert len(text) <= budget


def test_binary_chunk_is_either_intact_or_an_explicit_error():
    encoded = base64.b64encode(bytes(range(256)) * 20).decode()
    data = json.loads(format_json({"base64": encoded, "next_offset": 5120}))
    assert data["ok"] is False
    assert data["error"] == "output_limit"
    assert "base64" not in data


def test_http_error_contract_preserves_safe_diagnostics_without_raw_httpx():
    text, error = normalize_tool_output("Error updating item: RuntimeError: HTTP 409 conflict: duplicate external id")
    data = json.loads(text)
    assert error is True
    assert data["error"] == "conflict" and data["status"] == 409
    assert "duplicate external id" in data["detail"]
    text, error = normalize_tool_output("Error: HTTPStatusError: Client error '403 Forbidden' for url 'https://user:password@private/'")
    data = json.loads(text)
    assert error is True and data["error"] == "upstream_forbidden"
    assert "private" not in data["detail"] and "password" not in data["detail"]


def test_validation_numbers_are_not_mistaken_for_http_status():
    text, _ = normalize_tool_output("Error: title must be at most 512 characters")
    assert json.loads(text)["error"] == "tool_error"
    assert "status" not in json.loads(text)


def test_empty_result_is_success_with_observable_filter_metadata():
    text, error = normalize_tool_output('{"count": 0, "results": []}', arguments={"query": "missing"})
    data = json.loads(text)
    assert error is False and data["ok"] is True
    assert data["_mcp_meta"] == {"empty": True, "filters_supplied": True}
