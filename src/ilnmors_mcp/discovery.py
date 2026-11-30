"""Small initial schemas with permission-preserving on-demand tool discovery."""
from __future__ import annotations

import json
from typing import Any

from mcp.server.fastmcp import FastMCP
from mcp.types import ToolAnnotations

from .context import PermissionDeniedError, get_current_user

_SERVICE_HINTS = {
    "oxicloud": "calendars, contacts and files",
    "kaneo": "TODO/Kanban workspaces, projects, columns and tasks",
    "outline": "wiki documents", "bookstack": "books, chapters and pages",
    "linkding": "bookmarks", "immich": "photos and albums",
    "sure": "personal finance", "tandoor": "recipes, meals and shopping",
    "mastodon": "social posts", "forgejo": "Git repositories and issues",
    "prometheus": "metrics", "loki": "logs",
}


def register(mcp: Any, max_chars: int) -> None:
    originals = frozenset(tool.name for tool in mcp._tool_manager.list_tools())
    services = ", ".join(sorted({name.split("_", 1)[0] for name in originals if name != "mcp_health_check"}))
    service_guide = "; ".join(name + "=" + _SERVICE_HINTS.get(name, name) for name in services.split(", "))
    example = services.split(", ")[0]

    @mcp.tool(structured_output=False, description=f"Find tools here: {service_guide}. Broad queries list names/descriptions; a single match returns argument schema. Example query={example}. Never use display_file or chat search to invoke a service. For overall health use mcp_health_check.", annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def tools_search(query: str = "", limit: int = 3, offset: int = 0, include_schema: bool | None = None):
        """Find available tools by English service/action keywords. Returns exact names and argument schemas. For overall service status use mcp_health_check directly."""
        if len(query) > 256 or offset < 0 or not 1 <= limit <= 10:
            raise ValueError("query <=256 characters, offset >=0 and limit 1..10 are required")
        user = get_current_user()
        aliases = {"kanoe": "kaneo", "카네오": "kaneo"}
        words = [aliases.get(word, word) for word in query.casefold().split()]
        tools = [t for t in await FastMCP.list_tools(mcp) if t.name in originals
                 and ("write" in user.scopes or (t.annotations and t.annotations.readOnlyHint is True))]
        matched = sorted((t for t in tools if all(w in (t.name + " " + (t.description or "")).casefold() for w in words)), key=lambda t: t.name)
        want_schema = include_schema if include_schema is not None else len(matched) == 1
        rows = []
        for tool in matched[offset:offset + limit]:
            row = tool.model_dump(mode="json", exclude_none=True)
            if not want_schema:
                row.pop("inputSchema", None)
                row.pop("outputSchema", None)
            candidate = {"tools": rows + [row], "matched": len(matched), "offset": offset,
                         "count": len(rows) + 1, "next_offset": offset + len(rows) + 1, "has_more": True}
            if len(json.dumps(candidate, ensure_ascii=False, separators=(",", ":"))) > max_chars - 128:
                if not rows:
                    raise ValueError("This schema exceeds the output budget; request include_schema=false or increase the server output budget")
                break
            rows.append(row)
        next_offset = offset + len(rows)
        more = next_offset < len(matched)
        # Budget by complete schema records; never shorten patterns/enums or skip
        # an undisclosed row while advancing its continuation.
        return json.dumps({"matched": len(matched), "count": len(rows), "offset": offset,
                           "has_more": more, "next_offset": next_offset if more else None,
                           "tools": rows}, ensure_ascii=False, separators=(",", ":"))

    async def dispatch(tool_name: str, arguments: dict[str, Any], read: bool):
        if tool_name not in originals or tool_name == "mcp_health_check":
            raise ValueError("Choose a service tool returned by tools_search; router recursion is not allowed")
        target = mcp._tool_manager.get_tool(tool_name)
        if target is None or target.annotations is None or target.annotations.readOnlyHint is not read:
            raise PermissionDeniedError("Use service_read only for read tools and service_write only for write tools")
        # Shared native dispatch rechecks the caller's scopes on the actual
        # target. It executes exactly once and preserves native isError output.
        return await mcp._dispatch(tool_name, arguments)

    @mcp.tool(structured_output=False, description=f"Run a read-only {services} tool found by tools_search. Pass its exact tool_name and schema-matching arguments.", annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True))
    async def service_read(tool_name: str, arguments: dict[str, Any]):
        """Run one read-only tool discovered via tools_search. Supply its exact tool_name and schema-matching arguments."""
        return await dispatch(tool_name, arguments, True)

    @mcp.tool(structured_output=False, description=f"Run a {services} write tool found by tools_search only for a user-requested change. Requires write scope. Pass exact tool_name and arguments.", annotations=ToolAnnotations(readOnlyHint=False, destructiveHint=True, idempotentHint=False))
    async def service_write(tool_name: str, arguments: dict[str, Any]):
        """Run one write tool discovered via tools_search, only when the user requested that change. Requires write scope."""
        return await dispatch(tool_name, arguments, False)
