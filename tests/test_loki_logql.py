"""All stream selectors receive privacy guards, including metric expressions."""

import json

import pytest

from ilnmors_mcp.services.loki import _guard_logql
from test_monitoring_writes import call, client_for
import httpx


@pytest.mark.parametrize("query", [
    '{job="system"} |= "failed"',
    'sum(rate({job="system"}[5m]))',
    'sum(rate({job="a"}[5m])) + sum(rate({job="b"}[5m]))',
    '{job="a{b}c"} |~ `literal {brace}`',
    '{job="a\\\"}b"} |= "x"',
])
def test_every_real_selector_is_guarded_and_quoted_braces_are_preserved(query):
    guarded = _guard_logql(query, ("openwebui", "quartermaster"))
    count = 2 if 'job="b"' in query else 1
    for label in ("unit", "container_name", "service_name"):
        assert guarded.count(label + '!~"(?i).*openwebui.*"') == count
        assert guarded.count(label + '!~"(?i).*quartermaster.*"') == count
    if "literal {brace}" in query:
        assert '`literal {brace}`' in guarded


@pytest.mark.parametrize("query", ["", "1+1", '{job="a"', '{job="a"}}', '{job="a",}', '{job="a}', '{{job="a"}}'])
def test_malformed_or_selector_free_queries_are_refused(query):
    with pytest.raises(ValueError):
        _guard_logql(query, ("openwebui",))


def test_logql_uses_fixed_read_endpoint_tenant_and_guarded_query():
    seen = []
    def handler(request):
        seen.append(request)
        assert request.method == "GET" and request.url.path == "/loki/api/v1/query_range"
        assert request.headers["x-scope-orgid"] == "lab"
        assert 'unit!~"(?i).*openwebui.*"' in request.url.params["query"]
        assert int(request.url.params["start"]) < int(request.url.params["end"])
        return httpx.Response(200, json={"status": "success", "data": {"resultType": "matrix", "result": []}})
    with client_for(handler) as client:
        result = json.loads(call(client, "loki_logql_query", {"query": 'sum(rate({job="system"}[5m]))'}))
        assert result["data"]["resultType"] == "matrix"
        assert result["ok"] is True
        assert json.loads(call(client, "loki_logql_query", {"query": "1+1"}))["ok"] is False
    assert len(seen) == 1
