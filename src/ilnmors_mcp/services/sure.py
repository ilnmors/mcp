"""Sure Finance adapter (per-user isolated; read tools plus REST writes).

Read coverage follows the official Sure ``0.7.6-hotfix.2`` API
(``config/routes.rb`` -> ``namespace :api``):

- accounts: ``GET /api/v1/accounts``, ``GET /api/v1/accounts/{id}``
- balances: ``GET /api/v1/balances``, ``GET /api/v1/balances/{id}``
- budgets: ``GET /api/v1/budgets``, ``GET /api/v1/budgets/{id}``
- categories: ``GET /api/v1/categories``, ``GET /api/v1/categories/{id}``
- transactions: ``GET/POST /api/v1/transactions``, ``GET/PATCH/DELETE .../{id}``
- transfers: ``GET /api/v1/transfers`` (list only)
- imports: ``GET /api/v1/imports``, ``POST /api/v1/imports`` (CSV/NDJSON file)

Sure 0.7.6-hotfix.2 has **no** API endpoint for savings goals (the ``Goal``
model and ``goals_controller`` are HTML-only, and the built-in MCP server only
exposes the write-side ``create_goal`` tool), so no goal read tool is provided
instead of guessing an endpoint. Lists are paginated by Sure with the
``page``/``per_page`` query parameters (1..100, default 25) and answer with a
``pagination`` block (``page``, ``per_page``, ``total_count``, ``total_pages``).

Capabilities the deployed REST API does **not** offer (never faked here):
account creation (``accounts`` is index/show only), direct transfer creation
(``transfers`` is index/show only), and budget updates (``budgets`` is
index/show only). Transaction imports go through the raw-byte transfer route
(``sure/import``) so CSV/NDJSON bytes never enter model messages.
"""

from __future__ import annotations

import math
import secrets
from typing import Any
from urllib.parse import quote

import httpx
from mcp.types import ToolAnnotations

from .. import transfers
from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, RequestUser, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error

# Allowlist of read-only MCP tool names when proxying Sure's built-in POST /mcp
_READONLY_MCP_TOOLS = frozenset(
    {
        "get_accounts",
        "get_transactions",
        "get_categories",
        "get_budgets",
    }
)

_MAX_NAME = 500
_MAX_NOTES = 5000
_MAX_PAGE = 100
_NATURES = frozenset({"expense", "outflow", "income", "inflow"})

# Transaction/NDJSON import. Verified against Sure 0.7.6-hotfix.2:
# Import::MAX_CSV_SIZE = 10 MiB and SureImport DEFAULT_MAX_NDJSON_SIZE_MB = 10.
# CSV media types from Import::ALLOWED_CSV_MIME_TYPES; NDJSON types from
# SureImport::ALLOWED_NDJSON_CONTENT_TYPES.
_IMPORT_TRANSFER_MAX_BYTES = 10 * 1024 * 1024
_IMPORT_CONTENT_TYPES = (
    "text/csv",
    "text/plain",
    "application/vnd.ms-excel",
    "application/csv",
    "application/x-ndjson",
    "application/ndjson",
    "application/json",
    "application/octet-stream",
)
# Permitted column-configuration form fields (imports_controller#import_config_params).
_IMPORT_CONFIG_FIELDS = (
    "date_col_label",
    "amount_col_label",
    "name_col_label",
    "category_col_label",
    "tags_col_label",
    "notes_col_label",
    "account_col_label",
    "qty_col_label",
    "ticker_col_label",
    "price_col_label",
    "entity_type_col_label",
    "currency_col_label",
    "exchange_operating_mic_col_label",
    "date_format",
    "number_format",
    "signage_convention",
    "col_sep",
    "amount_type_strategy",
    "amount_type_inflow_value",
    "rows_to_skip",
)


def is_enabled(cfg: AppConfig) -> bool:
    scfg = cfg.service_cfg("sure")
    return bool(scfg.get("base_url")) and cfg.has_any_user_for("sure", "token")


async def _get_user_token(cfg: AppConfig) -> str:
    email = require_user_email(cfg.server.require_user_header)
    return await _token_for_email(cfg, email)


async def _token_for_email(cfg: AppConfig, email: str | None) -> str:
    ucfg = await cfg.aget_user_service_cfg(email, "sure")
    token = resolve_secret(ucfg, "token") if ucfg else None
    if not token:
        raise PermissionDeniedError(f"Sure is not configured for user {email}.")
    return token


def _rest_headers(token: str) -> dict[str, str]:
    """Sure's REST API authenticates API keys with X-Api-Key, not Bearer."""
    return {"X-Api-Key": token, "Accept": "application/json"}


def _write_headers(token: str) -> dict[str, str]:
    return {**_rest_headers(token), "Content-Type": "application/json"}


def _body_id(value: str, field: str) -> str:
    text = str(value).strip()
    if not text:
        raise ValueError(f"{field} is required")
    if len(text) > 128:
        raise ValueError(f"{field} must be at most 128 characters")
    return text


def _path_id(value: str, field: str) -> str:
    return quote(_body_id(value, field), safe="")


def _require_text(value: str, field: str, max_len: int) -> str:
    text = str(value).strip()
    if not text:
        raise ValueError(f"{field} is required")
    if len(text) > max_len:
        raise ValueError(f"{field} must be at most {max_len} characters")
    return text


def _optional_text(value: str | None, field: str, max_len: int) -> str | None:
    if value is None:
        return None
    text = str(value).strip()
    if len(text) > max_len:
        raise ValueError(f"{field} must be at most {max_len} characters")
    return text


def _positive_amount(value: float) -> float:
    amount = float(value)
    if not math.isfinite(amount) or amount <= 0:
        raise ValueError("amount must be a positive number")
    return amount


def _page_number(value: int) -> int:
    try:
        page = int(value)
    except (TypeError, ValueError) as exc:
        raise ValueError("page must be a positive integer") from exc
    if page < 1:
        raise ValueError("page must be a positive integer")
    return page


def _per_page(value: int) -> int:
    try:
        number = int(value)
    except (TypeError, ValueError) as exc:
        raise ValueError(f"limit must be an integer between 1 and {_MAX_PAGE}") from exc
    if not 1 <= number <= _MAX_PAGE:
        raise ValueError(f"limit must be between 1 and {_MAX_PAGE}")
    return number


def _pagination(payload: Any, page: int, per_page: int) -> dict[str, int | None]:
    """Read Sure's ``pagination`` block and derive a deterministic next page."""
    block = payload.get("pagination") if isinstance(payload, dict) else None
    if not isinstance(block, dict):
        return {
            "page": page,
            "per_page": per_page,
            "total_count": None,
            "total_pages": None,
            "next_page": None,
        }
    try:
        current = int(block.get("page") or page)
    except (TypeError, ValueError):
        current = page
    try:
        total_pages = int(block.get("total_pages") or 0)
    except (TypeError, ValueError):
        total_pages = 0
    try:
        total_count = int(block.get("total_count") or 0)
    except (TypeError, ValueError):
        total_count = 0
    return {
        "page": current,
        "per_page": per_page,
        "total_count": total_count,
        "total_pages": total_pages,
        "next_page": current + 1 if total_pages and current < total_pages else None,
    }


def _list_envelope(payload: Any, rows_key: str, page: int, per_page: int) -> dict[str, Any]:
    rows = payload.get(rows_key) if isinstance(payload, dict) else None
    if not isinstance(rows, list):
        rows = []
    return {
        "count": len(rows),
        rows_key: rows,
        **_pagination(payload, page, per_page),
    }


def _with_next_page(payload: Any) -> Any:
    """Add ``next_page`` to an unmodified Sure list response (keeps all its fields)."""
    if not isinstance(payload, dict) or not isinstance(payload.get("pagination"), dict):
        return payload
    meta = _pagination(payload, 1, 25)
    enriched = dict(payload)
    enriched["next_page"] = meta["next_page"]
    return enriched


def _sure_mcp_result(payload: Any) -> dict[str, Any]:
    """Reject JSON-RPC/tool failures even when the HTTP request succeeded."""
    if not isinstance(payload, dict) or payload.get("error") is not None:
        raise ValueError("Sure MCP returned a JSON-RPC error or invalid response")
    result = payload.get("result")
    if not isinstance(result, dict) or result.get("isError"):
        raise ValueError("Sure MCP returned a tool error or invalid result")
    return result


def _body_message(resp: httpx.Response) -> str:
    try:
        payload = resp.json()
    except Exception:
        return (resp.text or "").strip()[:300]
    if isinstance(payload, dict):
        detail = payload.get("message") or payload.get("error") or payload.get("errors")
        if detail:
            return str(detail)[:300]
    return ""


def _raise_for_write(resp: httpx.Response) -> None:
    if 300 <= resp.status_code < 400:
        raise RuntimeError(f"HTTP {resp.status_code} redirect refused")
    if resp.status_code in (409, 412):
        detail = _body_message(resp) or "conflict"
        raise RuntimeError(f"HTTP {resp.status_code} conflict: {detail}")
    if resp.status_code >= 400:
        detail = _body_message(resp)
        raise RuntimeError(f"HTTP {resp.status_code}: {detail}" if detail else f"HTTP {resp.status_code}")
    resp.raise_for_status()


def _json_body(resp: httpx.Response) -> Any:
    if resp.status_code == 204 or not resp.content:
        return {}
    return resp.json()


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
            return _sure_mcp_result(resp.json())

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def sure_accounts_summary_get(page: int = 1, limit: int = 25) -> str:
        """Return financial accounts and balances visible to the logged-in user from Sure (strictly read-only).

        In REST mode ``page``/``limit`` are sent to Sure's paginated accounts endpoint
        (``limit`` <= 100) and the response keeps Sure's ``pagination`` block plus a
        computed ``next_page``. MCP mode calls ``get_accounts`` with native
        ``page``/``page_size`` pagination.
        """
        token = await _get_user_token(cfg)
        try:
            page_no = _page_number(page)
            per_page = _per_page(limit)
            if mode == "rest":
                async with make_async_client(
                    cfg.server, base_url=base_url, headers=_rest_headers(token), transport=transport
                ) as client:
                    resp = await client.get(
                        "/api/v1/accounts", params={"page": page_no, "per_page": per_page}
                    )
                    resp.raise_for_status()
                    return format_json(_with_next_page(resp.json()), max_chars=max_chars)
            res = await _call_sure_mcp(token, "get_accounts", {"page": page_no, "page_size": per_page})
            return format_json(res, max_chars=max_chars)
        except Exception as exc:
            return f"Error querying Sure accounts: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def sure_account_balances_list(
        account_id: str = "",
        start_date: str = "",
        end_date: str = "",
        currency: str = "",
        page: int = 1,
        limit: int = 25,
    ) -> str:
        """List Sure account balance snapshots (balance history) for the logged-in user (read-only).

        Uses the official ``GET /api/v1/balances`` endpoint of Sure 0.7.6-hotfix.2
        with optional ``account_id`` (UUID), ``start_date``/``end_date`` (YYYY-MM-DD)
        and ``currency`` filters. Returns one page plus Sure's totals and the next
        page number, or explicit zero-result metadata.
        """
        token = await _get_user_token(cfg)
        try:
            page_no = _page_number(page)
            per_page = _per_page(limit)
            params: dict[str, Any] = {"page": page_no, "per_page": per_page}
            if account_id.strip():
                params["account_id"] = _body_id(account_id, "account_id")
            if start_date.strip():
                params["start_date"] = _require_text(start_date, "start_date", 32)
            if end_date.strip():
                params["end_date"] = _require_text(end_date, "end_date", 32)
            if currency.strip():
                params["currency"] = currency.strip().upper()[:8]
        except ValueError as exc:
            return f"Error listing Sure account balances: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_rest_headers(token), transport=transport
            ) as client:
                resp = await client.get("/api/v1/balances", params=params)
                resp.raise_for_status()
                return format_json(
                    _list_envelope(resp.json(), "balances", page_no, per_page),
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing Sure account balances: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def sure_balance_get(balance_id: str) -> str:
        """Get one Sure balance snapshot by UUID for the logged-in user (read-only)."""
        token = await _get_user_token(cfg)
        try:
            balance = _path_id(balance_id, "balance_id")
        except ValueError as exc:
            return f"Error reading Sure balance: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_rest_headers(token), transport=transport
            ) as client:
                resp = await client.get(f"/api/v1/balances/{balance}")
                resp.raise_for_status()
                return format_json(resp.json(), max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Sure balance: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def sure_budgets_list(
        start_date: str = "", end_date: str = "", page: int = 1, limit: int = 25
    ) -> str:
        """List Sure budgets visible to the logged-in user (read-only).

        Uses the official ``GET /api/v1/budgets`` endpoint of Sure 0.7.6-hotfix.2
        (``start_date``/``end_date`` filter the budget period). Sure 0.7.6-hotfix.2
        does not expose a goals API, so there is no goal read tool.
        """
        token = await _get_user_token(cfg)
        try:
            page_no = _page_number(page)
            per_page = _per_page(limit)
            params: dict[str, Any] = {"page": page_no, "per_page": per_page}
            if start_date.strip():
                params["start_date"] = _require_text(start_date, "start_date", 32)
            if end_date.strip():
                params["end_date"] = _require_text(end_date, "end_date", 32)
        except ValueError as exc:
            return f"Error listing Sure budgets: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_rest_headers(token), transport=transport
            ) as client:
                resp = await client.get("/api/v1/budgets", params=params)
                resp.raise_for_status()
                return format_json(
                    _list_envelope(resp.json(), "budgets", page_no, per_page),
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing Sure budgets: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def sure_budget_get(budget_id: str) -> str:
        """Get one Sure budget by UUID for the logged-in user (read-only)."""
        token = await _get_user_token(cfg)
        try:
            budget = _path_id(budget_id, "budget_id")
        except ValueError as exc:
            return f"Error reading Sure budget: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_rest_headers(token), transport=transport
            ) as client:
                resp = await client.get(f"/api/v1/budgets/{budget}")
                resp.raise_for_status()
                return format_json(resp.json(), max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Sure budget: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def sure_transactions_query(
        start_date: str = "",
        end_date: str = "",
        category: str = "",
        search: str = "",
        limit: int = 30,
        page: int = 1,
        account_id: str = "",
        nature: str = "",
    ) -> str:
        """Query Sure transactions visible to the logged-in user by date range, category, or merchant (read-only).

        In REST mode the official paginated endpoint is used: ``page``/``limit``
        (limit <= 100), plus the native ``account_id`` and ``nature``
        (``income``/``expense``) filters. The response keeps Sure's ``pagination``
        block and gains a computed ``next_page``. MCP mode calls ``get_transactions``
        with native ``page``/``page_size`` pagination. In REST mode ``category`` is
        an exact category ID, sent as ``category_id``.
        """
        token = await _get_user_token(cfg)
        try:
            page_no = _page_number(page)
            lim = _per_page(limit)
            clean_nature = nature.strip().lower()
            if clean_nature and clean_nature not in ("income", "expense"):
                raise ValueError("nature must be 'income' or 'expense'")
        except ValueError as exc:
            return f"Error querying Sure transactions: {exc}"
        args: dict[str, Any] = {"per_page": lim}
        if start_date.strip():
            args["start_date"] = start_date.strip()
        if end_date.strip():
            args["end_date"] = end_date.strip()
        if category.strip():
            args["category"] = category.strip()
        if search.strip():
            args["search"] = search.strip()
        if page_no > 1:
            args["page"] = page_no
        try:
            if mode == "rest":
                if "category" in args:
                    args["category_id"] = args.pop("category")
                if account_id.strip():
                    args["account_id"] = _body_id(account_id, "account_id")
                if clean_nature:
                    args["type"] = clean_nature
                args["page"] = page_no
                async with make_async_client(
                    cfg.server, base_url=base_url, headers=_rest_headers(token), transport=transport
                ) as client:
                    resp = await client.get("/api/v1/transactions", params=args)
                    resp.raise_for_status()
                    return format_json(_with_next_page(resp.json()), max_chars=max_chars)
            args["page_size"] = args.pop("per_page")
            args["page"] = page_no
            res = await _call_sure_mcp(token, "get_transactions", args)
            return format_json(res, max_chars=max_chars)
        except Exception as exc:
            return f"Error querying Sure transactions: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def sure_account_get(account_id: str) -> str:
        """Get one Sure account visible to the logged-in user by UUID."""
        token = await _get_user_token(cfg)
        try:
            account = _body_id(account_id, "account_id")
        except ValueError as exc:
            return f"Error reading Sure account: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_rest_headers(token), transport=transport
            ) as client:
                resp = await client.get(f"/api/v1/accounts/{account}")
                resp.raise_for_status()
                return format_json(resp.json(), max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Sure account: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def sure_categories_list(limit: int = 50, page: int = 1) -> str:
        """List Sure transaction categories visible to the logged-in user (paginated, read-only).

        Uses ``GET /api/v1/categories`` with ``page``/``limit`` (<= 100); the
        response keeps Sure's ``pagination`` block plus a computed ``next_page``.
        """
        token = await _get_user_token(cfg)
        try:
            page_no = _page_number(page)
            per_page = _per_page(limit)
        except ValueError as exc:
            return f"Error listing Sure categories: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_rest_headers(token), transport=transport
            ) as client:
                resp = await client.get(
                    "/api/v1/categories", params={"page": page_no, "per_page": per_page}
                )
                resp.raise_for_status()
                return format_json(_with_next_page(resp.json()), max_chars=max_chars)
        except Exception as exc:
            return f"Error listing Sure categories: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def sure_category_get(category_id: str) -> str:
        """Get one Sure category visible to the logged-in user by UUID."""
        token = await _get_user_token(cfg)
        try:
            category = _path_id(category_id, "category_id")
        except ValueError as exc:
            return f"Error reading Sure category: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_rest_headers(token), transport=transport
            ) as client:
                resp = await client.get(f"/api/v1/categories/{category}")
                resp.raise_for_status()
                return format_json(resp.json(), max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Sure category: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=False,
            idempotentHint=False,
            openWorldHint=True,
        )
    )
    async def sure_category_create(
        name: str, color: str = "", icon: str = "", parent_id: str = ""
    ) -> str:
        """Create a Sure category for the logged-in user (REST write)."""
        token = await _get_user_token(cfg)
        try:
            clean_name = _require_text(name, "name", _MAX_NAME)
            payload: dict[str, Any] = {"name": clean_name}
            if color.strip():
                payload["color"] = color.strip()[:32]
            if icon.strip():
                payload["icon"] = icon.strip()[:64]
            if parent_id.strip():
                payload["parent_id"] = _body_id(parent_id, "parent_id")
        except ValueError as exc:
            return f"Error creating Sure category: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_write_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/v1/categories", json={"category": payload})
                _raise_for_write(resp)
                created = _json_body(resp)
                return format_json(
                    {"id": created.get("id") if isinstance(created, dict) else None, "category": created},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error creating Sure category: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def sure_transaction_get(transaction_id: str) -> str:
        """Get one Sure transaction visible to the logged-in user by UUID."""
        token = await _get_user_token(cfg)
        try:
            transaction = _path_id(transaction_id, "transaction_id")
        except ValueError as exc:
            return f"Error reading Sure transaction: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_rest_headers(token), transport=transport
            ) as client:
                resp = await client.get(f"/api/v1/transactions/{transaction}")
                resp.raise_for_status()
                return format_json(resp.json(), max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Sure transaction: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=False,
            idempotentHint=False,
            openWorldHint=True,
        )
    )
    async def sure_transaction_create(
        account_id: str,
        date: str,
        amount: float,
        name: str,
        nature: str = "expense",
        category_id: str = "",
        merchant_id: str = "",
        notes: str = "",
        currency: str = "",
    ) -> str:
        """Create a Sure transaction for the logged-in user (REST write)."""
        token = await _get_user_token(cfg)
        try:
            account = _body_id(account_id, "account_id")
            clean_date = _require_text(date, "date", 32)
            clean_name = _require_text(name, "name", _MAX_NAME)
            clean_nature = str(nature).strip().lower()
            if clean_nature not in _NATURES:
                raise ValueError("nature must be one of: expense, income, outflow, inflow")
            payload: dict[str, Any] = {
                "account_id": account,
                "date": clean_date,
                "amount": _positive_amount(amount),
                "name": clean_name,
                "nature": clean_nature,
            }
            if category_id.strip():
                payload["category_id"] = _body_id(category_id, "category_id")
            if merchant_id.strip():
                payload["merchant_id"] = _body_id(merchant_id, "merchant_id")
            if notes.strip():
                payload["notes"] = _require_text(notes, "notes", _MAX_NOTES)
            if currency.strip():
                payload["currency"] = currency.strip().upper()[:8]
        except ValueError as exc:
            return f"Error creating Sure transaction: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_write_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/v1/transactions", json={"transaction": payload})
                _raise_for_write(resp)
                created = _json_body(resp)
                return format_json(
                    {
                        "id": created.get("id") if isinstance(created, dict) else None,
                        "transaction": created,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error creating Sure transaction: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def sure_transaction_update(
        transaction_id: str,
        name: str | None = None,
        date: str | None = None,
        amount: float | None = None,
        nature: str = "",
        category_id: str | None = None,
        merchant_id: str | None = None,
        notes: str | None = None,
    ) -> str:
        """Update fields of a Sure transaction for the logged-in user (REST write)."""
        token = await _get_user_token(cfg)
        try:
            transaction = _path_id(transaction_id, "transaction_id")
            payload: dict[str, Any] = {}
            if name is not None:
                payload["name"] = _require_text(name, "name", _MAX_NAME)
            if date is not None:
                payload["date"] = _require_text(date, "date", 32)
            if amount is not None:
                payload["amount"] = _positive_amount(amount)
            if nature.strip():
                clean_nature = nature.strip().lower()
                if clean_nature not in _NATURES:
                    raise ValueError("nature must be one of: expense, income, outflow, inflow")
                payload["nature"] = clean_nature
            if category_id is not None:
                payload["category_id"] = _body_id(category_id, "category_id") if category_id.strip() else None
            if merchant_id is not None:
                payload["merchant_id"] = _body_id(merchant_id, "merchant_id") if merchant_id.strip() else None
            if notes is not None:
                payload["notes"] = _optional_text(notes, "notes", _MAX_NOTES)
            if not payload:
                raise ValueError("at least one field to update is required")
        except ValueError as exc:
            return f"Error updating Sure transaction: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_write_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.patch(
                    f"/api/v1/transactions/{transaction}", json={"transaction": payload}
                )
                _raise_for_write(resp)
                updated = _json_body(resp)
                return format_json(
                    {
                        "id": updated.get("id", transaction_id) if isinstance(updated, dict) else transaction_id,
                        "transaction": updated,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error updating Sure transaction: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def sure_transaction_delete(transaction_id: str) -> str:
        """Delete a Sure transaction for the logged-in user (REST write)."""
        token = await _get_user_token(cfg)
        try:
            transaction = _path_id(transaction_id, "transaction_id")
        except ValueError as exc:
            return f"Error deleting Sure transaction: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_rest_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(f"/api/v1/transactions/{transaction}")
                _raise_for_write(resp)
                body = _json_body(resp)
                return format_json(
                    {"id": transaction_id.strip(), "deleted": True, "result": body},
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error deleting Sure transaction: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def sure_transfers_list(
        status: str = "",
        account_id: str = "",
        start_date: str = "",
        end_date: str = "",
        page: int = 1,
        limit: int = 25,
    ) -> str:
        """List Sure transfers (linked outflow/inflow transaction pairs) for the logged-in user (read-only).

        Uses the official ``GET /api/v1/transfers`` endpoint of Sure 0.7.6-hotfix.2
        with the native ``status`` (e.g. ``pending``/``completed``), ``account_id``
        (UUID), and ``start_date``/``end_date`` (ISO 8601 date) filters. Returns one
        page plus Sure's totals and the next page number. Sure's REST API has no
        transfer-creation endpoint, so transfers cannot be created here.
        """
        token = await _get_user_token(cfg)
        try:
            page_no = _page_number(page)
            per_page = _per_page(limit)
            params: dict[str, Any] = {"page": page_no, "per_page": per_page}
            if status.strip():
                params["status"] = _require_text(status, "status", 64)
            if account_id.strip():
                params["account_id"] = _body_id(account_id, "account_id")
            if start_date.strip():
                params["start_date"] = _require_text(start_date, "start_date", 32)
            if end_date.strip():
                params["end_date"] = _require_text(end_date, "end_date", 32)
        except ValueError as exc:
            return f"Error listing Sure transfers: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_rest_headers(token), transport=transport
            ) as client:
                resp = await client.get("/api/v1/transfers", params=params)
                # Sure answers an invalid status/date filter with a 422 whose message
                # names the accepted values; surface it instead of a bare HTTP status.
                _raise_for_write(resp)
                return format_json(
                    _list_envelope(resp.json(), "transfers", page_no, per_page),
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing Sure transfers: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def sure_imports_list(
        status: str = "", type: str = "", page: int = 1, limit: int = 25
    ) -> str:
        """List Sure imports (CSV/NDJSON imports and their statuses) for the logged-in user (read-only).

        Uses the official ``GET /api/v1/imports`` endpoint of Sure 0.7.6-hotfix.2
        with the native ``status`` and ``type`` (e.g. ``TransactionImport``) filters.
        Sure answers with a ``data`` array plus a ``meta`` block; this is normalised
        to the shared envelope (``imports``, ``page``, ``total_count``, ``next_page``).
        File uploads go through the sure/import transfer kind instead.
        """
        token = await _get_user_token(cfg)
        try:
            page_no = _page_number(page)
            per_page = _per_page(limit)
            params: dict[str, Any] = {"page": page_no, "per_page": per_page}
            if status.strip():
                params["status"] = _require_text(status, "status", 64)
            if type.strip():
                params["type"] = _require_text(type, "type", 64)
        except ValueError as exc:
            return f"Error listing Sure imports: {exc}"
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_rest_headers(token), transport=transport
            ) as client:
                resp = await client.get("/api/v1/imports", params=params)
                resp.raise_for_status()
                payload = resp.json()
                rows = payload.get("data") if isinstance(payload, dict) else None
                if not isinstance(rows, list):
                    rows = []
                meta = payload.get("meta") if isinstance(payload, dict) else None
                try:
                    total_pages = int((meta or {}).get("total_pages") or 0)
                except (TypeError, ValueError):
                    total_pages = 0
                try:
                    total_count = int((meta or {}).get("total_count") or 0)
                except (TypeError, ValueError):
                    total_count = 0
                try:
                    next_page_raw = (meta or {}).get("next_page")
                    next_page = int(next_page_raw) if next_page_raw is not None else None
                except (TypeError, ValueError):
                    next_page = None
                return format_json(
                    {
                        "count": len(rows),
                        "imports": rows,
                        "page": page_no,
                        "per_page": per_page,
                        "total_count": total_count,
                        "total_pages": total_pages,
                        "next_page": next_page if (next_page and next_page > page_no) else None,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error listing Sure imports: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def sure_import_transfer_info_get() -> str:
        """Return the raw-byte upload endpoint, parameters and limits for sure/import uploads (read-only).

        Clients stream CSV (TransactionImport) or NDJSON (SureImport) files to
        ``POST /api/v1/imports`` outside model context through the transfer route;
        never paste a whole import file into a chat.
        """
        return transfers.transfer_info(
            "sure",
            "import",
            {
                "type": "Import type: TransactionImport (CSV, default) or SureImport (Sure NDJSON)",
                "account_id": "optional target account UUID for a CSV transaction import",
                "publish": "true to queue the import for processing immediately once configured",
                "columns": "optional column mapping fields (date_col_label, amount_col_label, name_col_label, category_col_label, tags_col_label, notes_col_label, account_col_label, currency_col_label, date_format, number_format, signage_convention, col_sep, rows_to_skip, ...)",
            },
        )

    async def _upload_import(
        handler_cfg: AppConfig,
        user: RequestUser,
        params: dict[str, str],
        filename: str | None,
        content_type: str,
        size: int,
        chunks: Any,
    ) -> dict[str, Any]:
        token = await _token_for_email(handler_cfg, user.email)
        import_type = (params.get("type") or "TransactionImport").strip() or "TransactionImport"
        if len(import_type) > 64:
            raise ValueError("type must be at most 64 characters")
        fields: dict[str, str] = {"type": import_type}
        account_id = (params.get("account_id") or "").strip()
        if account_id:
            fields["account_id"] = _body_id(account_id, "account_id")
        if (params.get("publish") or "").strip().lower() == "true":
            fields["publish"] = "true"
        for field in _IMPORT_CONFIG_FIELDS:
            value = (params.get(field) or "").strip()
            if value:
                fields[field] = value[:128]
        safe_name = (filename or "").replace("\\", "/").rsplit("/", 1)[-1].strip()
        if not safe_name:
            safe_name = "sure-import.ndjson" if import_type == "SureImport" else "import.csv"
        safe_name = safe_name.replace('"', "'")[:255]
        boundary = secrets.token_hex(16)

        async def body() -> Any:
            for name, value in fields.items():
                yield (
                    f'--{boundary}\r\nContent-Disposition: form-data; name="{name}"\r\n\r\n'
                    f"{value}\r\n"
                ).encode("utf-8")
            yield (
                f'--{boundary}\r\nContent-Disposition: form-data; name="file"; '
                f'filename="{safe_name}"\r\nContent-Type: {content_type}\r\n\r\n'
            ).encode("utf-8")
            async for chunk in chunks:
                if chunk:
                    yield chunk
            yield f"\r\n--{boundary}--\r\n".encode("utf-8")

        async with make_async_client(
            handler_cfg.server,
            base_url=base_url,
            headers=_write_headers(token),
            follow_redirects=False,
            transport=transport,
        ) as client:
            resp = await client.post(
                "/api/v1/imports",
                content=body(),
                headers={"Content-Type": f"multipart/form-data; boundary={boundary}"},
            )
            if resp.status_code in (401, 403):
                await resp.aclose()
                raise PermissionDeniedError(f"Sure denied the import upload (HTTP {resp.status_code}).")
            if resp.status_code >= 400:
                await resp.aclose()
                raise ValueError(f"Sure rejected the import upload (HTTP {resp.status_code}).")
            payload = resp.json()
            data = payload.get("data") if isinstance(payload, dict) else None
            if not isinstance(data, dict):
                raise ValueError("unexpected Sure import response shape")
            stats = data.get("stats") if isinstance(data.get("stats"), dict) else {}
            return {
                "id": data.get("id"),
                "type": data.get("type") or import_type,
                "status": data.get("status"),
                "rows_count": stats.get("rows_count"),
                "import": data,
            }

    transfers.register_upload(
        "sure",
        "import",
        _upload_import,
        domain="home",
        max_bytes=_IMPORT_TRANSFER_MAX_BYTES,
        content_types=_IMPORT_CONTENT_TYPES,
    )

    return True
