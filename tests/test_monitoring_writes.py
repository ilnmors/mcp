"""Exercise monitoring mutations through MCP routing without live writes."""
import json
import httpx
from starlette.testclient import TestClient
from ilnmors_mcp.config import AppConfig, ServerConfig
from ilnmors_mcp.server import build_app


def client_for(handler, role="admin"):
    cfg = AppConfig(server=ServerConfig(auth_token="test", require_user_header=False,
        default_user="admin@example.test", default_role=role), services={
        "prometheus": {"base_url": "https://prometheus.test"},
        "loki": {"base_url": "https://loki.test", "tenant": "lab"}})
    return TestClient(build_app(cfg, transport=httpx.MockTransport(handler)))


def rpc(client, method, params):
    return client.post("/mcp/ops", headers={"Authorization": "Bearer test",
        "Accept": "application/json, text/event-stream"},
        json={"jsonrpc": "2.0", "id": 1, "method": method, "params": params})


def call(client, name, args):
    r = rpc(client, "tools/call", {"name": name, "arguments": args})
    assert r.status_code == 200
    return r.json()["result"]["content"][0]["text"]


def test_prometheus_admin_contracts_and_annotations():
    seen = []
    def handler(r):
        seen.append(r); assert r.method == "POST"
        if r.url.path.endswith("snapshot"):
            assert r.url.params["skip_head"] == "true"
            return httpx.Response(200, json={"data": {"name": "snapshot-1"}})
        if r.url.path.endswith("delete_series"):
            assert r.url.params.get_list("match[]") == ['up{job="test"}', 'test_metric']
            assert r.url.params["start"] == "1" and r.url.params["end"] == "2"
        return httpx.Response(204)
    with client_for(handler) as c:
        assert "snapshot-1" in call(c, "prometheus_snapshot_create", {"skip_head": True})
        assert '"success": true' in call(c, "prometheus_series_delete", {"selectors": ['up{job="test"}', 'test_metric'], "start": "1", "end": "2"})
        assert '"success": true' in call(c, "prometheus_tombstones_clean", {})
        tools = {x["name"]: x for x in rpc(c, "tools/list", {}).json()["result"]["tools"]}
        assert tools["prometheus_series_delete"]["annotations"]["readOnlyHint"] is False
        assert tools["prometheus_series_delete"]["annotations"]["destructiveHint"] is True
        assert tools["prometheus_query"]["annotations"]["readOnlyHint"] is True
    assert len(seen) == 3


def test_regular_user_cannot_write_monitoring():
    def handler(r): raise AssertionError("unauthorized upstream call")
    with client_for(handler, "user") as c:
        assert rpc(c, "tools/call", {"name": "loki_logs_write", "arguments": {"labels": {"job": "mcp"}, "lines": ["hello"]}}).status_code == 403


def test_prometheus_range_metadata_and_filtered_alerts():
    seen = []
    def handler(request):
        seen.append(request)
        assert request.method == "GET"
        if request.url.path.endswith("query_range"):
            assert request.url.params["query"] == "up"
            assert float(request.url.params["step"]) == 60
            return httpx.Response(200, json={"status": "success", "data": {
                "resultType": "matrix", "result": [{"metric": {"job": "lab"}, "values": [[0, "1"], [60, "0"]]}]}})
        if request.url.path.endswith("alerts"):
            return httpx.Response(200, json={"data": {"alerts": [
                {"state": "pending", "labels": {"alertname": "CPU"}},
                {"state": "firing", "labels": {"alertname": "CPU"}},
                {"state": "firing", "labels": {"alertname": "Disk"}}]}})
        assert request.url.params.get_list("match[]") == ['up{job="lab"}']
        assert request.url.params["start"] == "0"
        return httpx.Response(200, json={"status": "success", "data": ["lab"]})
    with client_for(handler) as client:
        data = json.loads(call(client, "prometheus_range_query", {"promql": "up", "start": "0", "end": "60"}))
        assert data["data"]["result"][0]["values"] == [[0, "1"], [60, "0"]]
        for name, extra in (("prometheus_labels_list", {}), ("prometheus_label_values_list", {"label": "job"}), ("prometheus_series_list", {})):
            result = json.loads(call(client, name, {"selectors": ['up{job="lab"}'], "start": "0", **extra}))
            assert result["data"] == ["lab"]
        alerts = json.loads(call(client, "prometheus_alerts_list", {"state": "firing", "alertname": "CPU"}))
        assert alerts["count"] == 1 and alerts["alerts"][0]["state"] == "firing"
    assert len(seen) == 5


def test_prometheus_invalid_ranges_and_metadata_never_reach_upstream():
    def handler(request):
        raise AssertionError("invalid input reached upstream")
    with client_for(handler) as client:
        invalid = [
            ("prometheus_range_query", {"promql": "up", "start": "0", "end": "100000", "step_seconds": 1}),
            ("prometheus_range_query", {"promql": "up", "start": "60", "end": "0"}),
            ("prometheus_range_query", {"promql": "up", "start": "0", "end": "60", "step_seconds": 0}),
            ("prometheus_range_query", {"promql": "up", "start": "2026-11-30", "end": "60"}),
            ("prometheus_label_values_list", {"label": "../series"}),
            ("prometheus_series_list", {"selectors": []}),
            ("prometheus_alerts_list", {"state": "unknown"}),
        ]
        for name, arguments in invalid:
            response = rpc(client, "tools/call", {"name": name, "arguments": arguments}).json()["result"]
            assert response["isError"] is True
            assert json.loads(response["content"][0]["text"])["ok"] is False


def test_loki_push_and_private_query_filters():
    seen = []
    def handler(r):
        seen.append(r); assert r.headers["x-scope-orgid"] == "lab"
        if r.method == "POST":
            assert r.url.path == "/loki/api/v1/push"
            assert json.loads(r.content) == {"streams": [{"stream": {"job": "mcp"}, "values": [["1000000000000000000", "one"], ["1000000000000000001", "two"]]}]}
            return httpx.Response(204)
        q = r.url.params["query"]
        assert "openwebui" in q and "quartermaster" in q
        assert q.endswith(" |= " + json.dumps('hello" | json'))
        return httpx.Response(200, json={"data": {"result": []}})
    with client_for(handler) as c:
        assert '"count": 2' in call(c, "loki_logs_write", {"labels": {"job": "mcp"}, "lines": ["one", "two"], "timestamp_ns": "1000000000000000000"})
        assert '"count": 0' in call(c, "loki_logs_query", {"contains": 'hello" | json'})
        assert "Error:" in call(c, "loki_logs_write", {"labels": {"unit": "quartermaster.service"}, "lines": ["private"]})
        assert "Error:" in call(c, "loki_logs_write", {"labels": {"invalid-label": "x"}, "lines": ["x"]})
    assert len(seen) == 2


def test_invalid_arguments_and_disabled_admin_api():
    seen = []
    def handler(r): seen.append(r); return httpx.Response(503)
    with client_for(handler) as c:
        assert "Error:" in call(c, "prometheus_series_delete", {"selectors": [], "start": "1", "end": "2"})
        assert "enable-admin-api" in call(c, "prometheus_snapshot_create", {})
    assert len(seen) == 1
