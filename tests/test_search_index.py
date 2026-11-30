import httpx
from starlette.testclient import TestClient

from ilnmors_mcp import search_index
from ilnmors_mcp.server import build_app
from test_compact_catalog import _body, _call, _cfg, _no_http


def test_plural_prefix_includes_file_writes_and_preserves_exact_names():
    with TestClient(build_app(_cfg(), compact_catalog=True, transport=httpx.MockTransport(_no_http))) as c:
        rows = []; offset = 0
        while True:
            page = _body(_call(c, "pim", "tools_search", {"query": "oxicloud_files", "offset": offset}))
            rows.extend(page["tools"])
            if not page["has_more"]: break
            offset = page["next_offset"]
        names = {t["name"] for t in rows}
        assert {"oxicloud_file_create_bytes", "oxicloud_file_create_text", "oxicloud_file_update_bytes", "oxicloud_file_update_text", "oxicloud_file_delete", "oxicloud_files_list", "oxicloud_file_transfer_info"} <= names
        exact = _body(_call(c, "pim", "tools_search", {"query": "oxicloud_files_list"}))
        assert exact["matched"] == 1 and exact["tools"][0]["name"] == "oxicloud_files_list"
        assert "inputSchema" in exact["tools"][0]


def test_action_keywords_catalog_counts_and_read_write_filter():
    with TestClient(build_app(_cfg(), compact_catalog=True, transport=httpx.MockTransport(_no_http))) as c:
        for domain, query, wanted in [("pim", "OxiCloud 파일 업로드", "oxicloud_file_create_bytes"),
                                      ("home", "슈어 거래 추가", "sure_transaction_create"),
                                      ("home", "마스토돈 글 작성", "mastodon_status_create"),
                                      ("ops", "forgejo file create", "forgejo_file_create")]:
            result = _body(_call(c, domain, "tools_search", {"query": query, "access": "write"}))
            assert wanted in {t["name"] for t in result["tools"]}
            assert all(t["_meta"]["access"] == "write" for t in result["tools"])
        result = _body(_call(c, "home", "tools_search", {"query": "tandoor", "limit": 1}))
        assert result["service_counts"]["sure"]["write"] == 4
        assert result["service_counts"]["mastodon"]["write"] == 5
        assert result["has_more"] and "not the service inventory" in result["next_action"]
        result = _body(_call(c, "knowledge", "tools_search", {"query": "immich upload"}))
        assert result["matched"] == 0  # No invented media upload capability.


def test_consistent_alias_keeps_native_id_and_schema():
    with TestClient(build_app(_cfg(), compact_catalog=True, transport=httpx.MockTransport(_no_http))) as c:
        result = _body(_call(c, "knowledge", "tools_search", {"query": "linkding_bookmark_create"}))
        tool = result["tools"][0]
        assert result["matched"] == 1 and tool["name"] == "linkding_create_bookmark"
        assert tool["_meta"]["canonical_name"] == "linkding_bookmark_create"
        assert tool["_meta"]["call_via"] == "service_write" and "inputSchema" in tool
