"""Small initial schemas with permission-preserving on-demand tool discovery."""
from __future__ import annotations

import json
from typing import Any, Literal

from mcp.server.fastmcp import FastMCP
from mcp.types import ToolAnnotations

from .context import PermissionDeniedError, get_current_user
from .usage import RoutingError, SERVICE_DOMAINS
from . import search_index

_SERVICE_HINTS = {
    "oxicloud": "calendars, contacts and files",
    "kaneo": "TODO/Kanban workspaces, projects, columns and tasks",
    "outline": "wiki documents", "bookstack": "books, chapters and pages",
    "linkding": "bookmarks", "immich": "photos and albums", "readur": "OCR documents, search and labels",
    "sure": "personal finance", "tandoor": "recipes, meals and shopping",
    "mastodon": "social posts", "forgejo": "Git repositories and issues",
    "prometheus": "metrics", "loki": "logs",
}


def register(mcp: Any, max_chars: int) -> None:
    originals = frozenset(tool.name for tool in mcp._tool_manager.list_tools())
    services = ", ".join(sorted({name.split("_", 1)[0] for name in originals if name != "mcp_health_check"}))
    service_guide = "; ".join(name + "=" + _SERVICE_HINTS.get(name, name) for name in services.split(", "))

    @mcp.tool(structured_output=False, description=f"Find tools here: {service_guide}. Search English/Korean service/object/action words; singular/plural and canonical aliases work. Use access=write for writes. service_counts is the complete visible inventory; filtered pages are NOT all capabilities. Search an exact returned name for arguments, then service_read/write. Never guess names/use display_file. Page with next_offset; zero matches broaden once then stop. Health: mcp_health_check.", annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def tools_search(query: str = "", limit: int = 10, offset: int = 0, include_schema: bool | None = None,
                           access: Literal["all", "read", "write"] = "all"):
        """Find available tools by English service/action keywords. Returns exact names and argument schemas. For overall service status use mcp_health_check directly."""
        if len(query) > 256 or offset < 0 or not 1 <= limit <= 10:
            raise ValueError("query <=256 characters, offset >=0 and limit 1..10 are required")
        user = get_current_user()
        tools = [t for t in await FastMCP.list_tools(mcp) if t.name in originals
                 and ("write" in user.scopes or (t.annotations and t.annotations.readOnlyHint is True))]
        catalog = {}
        for tool in tools:
            svc = tool.name.split("_", 1)[0]
            if svc not in SERVICE_DOMAINS:
                continue
            counts = catalog.setdefault(svc, {"read": 0, "write": 0})
            counts["read" if tool.annotations and tool.annotations.readOnlyHint is True else "write"] += 1
        eligible = [t for t in tools if access == "all" or search_index.describe(t)["access"] == access]
        matched = search_index.search(eligible, query)
        want_schema = include_schema if include_schema is not None else len(matched) == 1
        requested_service = next(iter(sorted(search_index.query_services(query))), None)
        if not matched:
            belongs = SERVICE_DOMAINS.get(requested_service)
            next_action = (f"{requested_service} belongs to /mcp/{belongs}. " if requested_service and requested_service not in services.split(", ") else "")
            next_action += "Broaden once to the service name in its available connector; if still empty, stop and report unavailable. Do not invent tool names or use file/chat tools."
        elif want_schema:
            next_action = "Use each returned exact name and inputSchema via service_read for readOnlyHint=true, otherwise service_write with write scope and user intent. Never guess arguments."
        else:
            next_action = "Search one returned exact name to get inputSchema, then use service_read/write. Continue catalog pages with next_offset only while has_more."
        next_action += " Filtered matches are not the service inventory; see service_counts. For all service tools search its name with access=all."
        def pack(rows, more=True, next_offset=None):
            return {"matched": len(matched), "count": len(rows), "offset": offset,
                    "has_more": more, "next_offset": next_offset, "tools": rows,
                    "service_counts": catalog, "caller_scopes": sorted(user.scopes),
                    "filter": {"query": query, "access": access}, "next_action": next_action}
        rows = []
        for tool in matched[offset:offset + limit]:
            row = tool.model_dump(mode="json", exclude_none=True)
            row["_meta"] = {**(row.get("_meta") or {}), **search_index.describe(tool)}
            if not want_schema:
                row.pop("inputSchema", None)
                row.pop("outputSchema", None)
            candidate = pack(rows + [row], next_offset=offset + len(rows) + 1)
            if len(json.dumps(candidate, ensure_ascii=False, separators=(",", ":"))) > max_chars - 128:
                if not rows:
                    raise ValueError("This schema exceeds the output budget; request include_schema=false or increase the server output budget")
                break
            rows.append(row)
        next_offset = offset + len(rows)
        more = next_offset < len(matched)
        # Budget by complete schema records; never shorten patterns/enums or skip
        # an undisclosed row while advancing its continuation.
        return json.dumps(pack(rows, more, next_offset if more else None), ensure_ascii=False, separators=(",", ":"))

    async def dispatch(tool_name: str, arguments: dict[str, Any], read: bool):
        tool_name = search_index.resolve_name(tool_name, [t for n in originals if (t := mcp._tool_manager.get_tool(n))]) or tool_name
        if tool_name not in originals or tool_name == "mcp_health_check":
            belongs = SERVICE_DOMAINS.get(tool_name.split("_", 1)[0])
            hint = (f"This service belongs to /mcp/{belongs}. " if belongs else "")
            raise RoutingError("Unknown or invalid router target; never route health/search/router tools.",
                hint + "Use tools_search in the exposed service connector, choose an exact returned service tool, inspect its schema, then correct once. If unavailable stop.")
        target = mcp._tool_manager.get_tool(tool_name)
        if target is None or target.annotations is None:
            raise RoutingError("Unclassified or unavailable target.", "Stop and report the unavailable tool.")
        target_read = target.annotations.readOnlyHint is True
        if not target_read and "write" not in get_current_user().scopes:
            raise PermissionDeniedError("The current access key scopes do not permit calling this tool.")
        if target_read is not read:
            correct = "service_read" if target_read else "service_write"
            raise RoutingError("Wrong read/write router.", f"Use {correct} with the same exact tool_name and schema-matching arguments; do not repeat this wrong router.", "wrong_router")
        # Shared native dispatch rechecks the caller's scopes on the actual
        # target. It executes exactly once and preserves native isError output.
        return await mcp._dispatch(tool_name, arguments)

    @mcp.tool(structured_output=False, description=f"Run a read-only {services} tool: first tools_search for the exact name/schema, then pass tool_name and arguments. On error follow next_action; never repeat unchanged failures or substitute file/chat tools.", annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def service_read(tool_name: str, arguments: dict[str, Any]):
        """Run one read-only tool discovered via tools_search. Supply its exact tool_name and schema-matching arguments."""
        return await dispatch(tool_name, arguments, True)

    @mcp.tool(structured_output=False, description=f"Run a {services} write tool only for a user-requested change and write scope. Discover exact name/schema first. Never repeat unchanged failures; verify state before retrying an uncertain write.", annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=False))
    async def service_write(tool_name: str, arguments: dict[str, Any]):
        """Run one write tool discovered via tools_search, only when the user requested that change. Requires write scope."""
        return await dispatch(tool_name, arguments, False)
