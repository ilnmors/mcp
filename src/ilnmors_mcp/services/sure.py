"""Sure Finance adapter (per-user isolated, strictly read-only wrapper)."""

from __future__ import annotations

from typing import Any

import httpx

from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error

# Allowlist of read-only MCP tool names when proxying Sure's built-in POST /mcp
_READONLY_MCP_TOOLS = frozenset(
    {
        "get_accounts",
        "list_accounts",
        "get_transactions",
        "list_transactions",
        "get_categories",
        "list_categories",
        "get_budgets",
    }
)


def is_enabled(cfg: AppConfig) -> bool:
    scfg = cfg.service_cfg("sure")
    return bool(scfg.get("base_url")) and cfg.has_any_user_for("sure", "token")


async def _get_user_token(cfg: AppConfig) -> str:
    email = require_user_email(cfg.server.require_user_header)
    ucfg = await cfg.aget_user_service_cfg(email, "sure")
    token = resolve_secret(ucfg, "token") if ucfg else None
    if not token:
        raise PermissionDeniedError(f"Sure is not configured for user {email}.")
    return token


def _rest_headers(token: str) -> dict[str, str]:
    """Sure's REST API authenticates API keys with X-Api-Key, not Bearer."""
    return {"X-Api-Key": token, "Accept": "application/json"}


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    scfg = cfg.service_cfg("sure")
    base_url = str(scfg["base_url"]).rstrip("/")
    mode = str(scfg.get("mode", "mcp")).strip().lower()
    max_chars = cfg.server.default_max_chars

    async def _call_sure_mcp(token: str, tool_name: str, arguments: dict[str, Any]) -> Any:
        if tool_name not in _READONLY_MCP_TOOLS:
            raise PermissionError(f"Sure tool {tool_name!r} is not in read-only allowlist")
        headers = {
            "Authorization": f"Bearer {token}",
            "Content-Type": "application/json",
            "Accept": "application/json, text/event-stream",
        }
        payload = {
            "jsonrpc": "2.0",
            "id": 1,
            "method": "tools/call",
            "params": {"name": tool_name, "arguments": arguments},
        }
        async with make_async_client(
            cfg.server, base_url=base_url, headers=headers, transport=transport
        ) as client:
            resp = await client.post("/mcp", json=payload)
            resp.raise_for_status()
            return resp.json().get("result", resp.json())

    @mcp.tool()
    async def sure_accounts_summary() -> str:
        """Return financial accounts and balances visible to the logged-in user from Sure (strictly read-only)."""
        token = await _get_user_token(cfg)
        try:
            if mode == "rest":
                async with make_async_client(
                    cfg.server, base_url=base_url, headers=_rest_headers(token), transport=transport
                ) as client:
                    resp = await client.get("/api/v1/accounts")
                    resp.raise_for_status()
                    return format_json(resp.json(), max_chars=max_chars)
            res = await _call_sure_mcp(token, "list_accounts", {})
            return format_json(res, max_chars=max_chars)
        except Exception as exc:
            return f"Error querying Sure accounts: {sanitize_error(exc, (token,))}"

    @mcp.tool()
    async def sure_transactions_query(
        start_date: str = "",
        end_date: str = "",
        category: str = "",
        search: str = "",
        limit: int = 30,
    ) -> str:
        """Query Sure transactions visible to the logged-in user by date range, category, or merchant (read-only)."""
        token = await _get_user_token(cfg)
        lim = max(1, min(limit, 100))
        args: dict[str, Any] = {"per_page": lim}
        if start_date.strip():
            args["start_date"] = start_date.strip()
        if end_date.strip():
            args["end_date"] = end_date.strip()
        if category.strip():
            args["category"] = category.strip()
        if search.strip():
            args["search"] = search.strip()
        try:
            if mode == "rest":
                async with make_async_client(
                    cfg.server, base_url=base_url, headers=_rest_headers(token), transport=transport
                ) as client:
                    resp = await client.get("/api/v1/transactions", params=args)
                    resp.raise_for_status()
                    return format_json(resp.json(), max_chars=max_chars)
            res = await _call_sure_mcp(token, "list_transactions", args)
            return format_json(res, max_chars=max_chars)
        except Exception as exc:
            return f"Error querying Sure transactions: {sanitize_error(exc, (token,))}"

    return True
