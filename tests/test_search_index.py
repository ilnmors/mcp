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
        assert {"oxicloud_file_bytes_create", "oxicloud_file_text_create", "oxicloud_file_bytes_update", "oxicloud_file_text_update", "oxicloud_file_delete", "oxicloud_files_list", "oxicloud_file_transfer_info_get"} <= names
        exact = _body(_call(c, "pim", "tools_search", {"query": "oxicloud_files_list"}))
        assert exact["matched"] == 1 and exact["tools"][0]["name"] == "oxicloud_files_list"
        assert "inputSchema" in exact["tools"][0]


def test_action_keywords_catalog_counts_and_read_write_filter():
    with TestClient(build_app(_cfg(), compact_catalog=True, transport=httpx.MockTransport(_no_http))) as c:
        for domain, query, wanted in [("pim", "OxiCloud 파일 업로드", "oxicloud_file_bytes_create"),
                                      ("home", "슈어 거래 추가", "sure_transaction_create"),
                                      ("home", "마스토돈 글 작성", "mastodon_status_create"),
                                      ("ops", "forgejo file create", "forgejo_file_create")]:
            result = _body(_call(c, domain, "tools_search", {"query": query, "access": "write"}))
            assert wanted in {t["name"] for t in result["tools"]}
            assert all(t["_meta"]["access"] == "write" for t in result["tools"])
        result = _body(_call(c, "home", "tools_search", {"query": "tandoor", "limit": 1}))
        assert result["service_counts"]["sure"]["write"] == 4
        assert result["service_counts"]["mastodon"]["write"] == 8
        assert result["has_more"] and "not the service inventory" in result["next_action"]
        result = _body(_call(c, "knowledge", "tools_search", {"query": "immich upload"}))
        assert "immich_asset_transfer_info_get" in {t["name"] for t in result["tools"]}  # real upload kind


def test_exact_tool_name_returns_native_id_and_schema():
    with TestClient(build_app(_cfg(), compact_catalog=True, transport=httpx.MockTransport(_no_http))) as c:
        result = _body(_call(c, "knowledge", "tools_search", {"query": "linkding_bookmark_create"}))
        tool = result["tools"][0]
        assert result["matched"] == 1 and tool["name"] == "linkding_bookmark_create"
        assert tool["_meta"]["call_via"] == "service_write" and "inputSchema" in tool


def test_stage3_korean_and_english_queries_find_new_tools():
    cfg = _cfg()
    cfg.users["il@example.internal"]["readur"] = {"api_key": "readur_pat_test-only"}
    cfg.services["readur"] = {"base_url": "http://readur.local"}
    cases = [
        ("knowledge", "아웃라인 첨부 업로드", "outline_attachment_transfer_info_get"),
        ("knowledge", "아웃라인 문서 이동", "outline_document_move"),
        ("knowledge", "아웃라인 댓글", "outline_comments_list"),
        ("knowledge", "아웃라인 공유", "outline_share_create"),
        ("knowledge", "아웃라인 템플릿", "outline_templates_list"),
        ("knowledge", "아웃라인 리비전", "outline_revisions_list"),
        ("knowledge", "북스택 책장 목록", "bookstack_shelves_list"),
        ("knowledge", "링크딩 번들 만들기", "linkding_bundle_create"),
        ("knowledge", "리더 OCR 텍스트", "readur_document_ocr_text_get"),
        ("knowledge", "리더 라벨", "readur_labels_list"),
        ("knowledge", "이미치 사진 업로드", "immich_asset_transfer_info_get"),
        ("knowledge", "immich original download", "immich_original_transfer_info_get"),
        ("ops", "포제요 PR 병합", "forgejo_pull_merge"),
        ("ops", "forgejo milestone create", "forgejo_milestone_create"),
        ("ops", "포제요 릴리스 첨부 업로드", "forgejo_release_transfer_info_get"),
        ("home", "마스토돈 팔로우", "mastodon_account_follow"),
        ("home", "마스토돈 알림", "mastodon_notifications_list"),
        ("home", "마스토돈 미디어 업로드", "mastodon_media_transfer_info_get"),
        ("home", "슈어 이체", "sure_transfers_list"),
        ("pim", "카네오 댓글", "kaneo_comments_list"),
        ("pim", "옥시클라우드 휴지통", "oxicloud_trash_items_list"),
        ("pim", "옥시클라우드 공유", "oxicloud_shares_list"),
    ]
    with TestClient(build_app(cfg, compact_catalog=True, transport=httpx.MockTransport(_no_http))) as c:
        for domain, query, wanted in cases:
            result = _body(_call(c, domain, "tools_search", {"query": query, "limit": 10}))
            assert wanted in {t["name"] for t in result["tools"]}, (query, [t["name"] for t in result["tools"]])
