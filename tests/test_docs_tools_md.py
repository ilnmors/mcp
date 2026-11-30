"""docs/tools.md must list exactly the registered tools of every domain."""
import re
from pathlib import Path

import httpx
from starlette.testclient import TestClient

from ilnmors_mcp import transfers
from ilnmors_mcp.server import build_app
from test_compact_catalog import DOMAINS, _cfg, _no_http, _rpc

DOC = Path(__file__).resolve().parent.parent / "docs" / "tools.md"


def _documented():
    sections, current = {}, None
    for line in DOC.read_text(encoding="utf-8").splitlines():
        heading = re.match(r"## /mcp/(\w+)$", line)
        if heading:
            current = sections.setdefault(heading.group(1), [])
        elif line.startswith("## "):
            current = None
        elif current is not None:
            row = re.match(r"\| `([a-z0-9_]+)` \|", line)
            if row:
                current.append(row.group(1))
    return sections


def test_tools_md_lists_exactly_the_registered_tools():
    cfg = _cfg()
    cfg.users["il@example.internal"]["readur"] = {"api_key": "readur_pat_test-only"}
    cfg.services["readur"] = {"base_url": "http://readur.local"}
    app = build_app(cfg, compact_catalog=False, transport=httpx.MockTransport(_no_http))
    with TestClient(app) as client:
        registered = {d: [t["name"] for t in _rpc(client, d, "tools/list")["result"]["tools"]] for d in DOMAINS}
    documented = _documented()
    assert set(documented) == set(DOMAINS)
    for domain in DOMAINS:
        assert len(documented[domain]) == len(set(documented[domain])), f"duplicate row in {domain}"
        assert sorted(documented[domain]) == sorted(registered[domain]), domain
    # Every non-health tool appears in exactly one domain.
    flat = [n for d in DOMAINS for n in documented[d] if n != "mcp_health_check"]
    assert len(flat) == len(set(flat))
    # Every registered transfer kind is described in the "Transfer kinds" section.
    text = DOC.read_text(encoding="utf-8")
    kinds = text.split("## Transfer kinds", 1)[1].split("\n## ", 1)[0]
    for service, kind in set(transfers._UPLOADS) | set(transfers._DOWNLOADS):
        assert f"`{service}/{kind}`" in kinds, (service, kind)
