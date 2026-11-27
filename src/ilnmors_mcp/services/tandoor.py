"""Tandoor Recipes adapter (per-user isolated, read-only): recipes, meal plan, shopping list."""

from __future__ import annotations

from datetime import datetime, timedelta, timezone
from typing import Any

import httpx

from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error


def _extract_rows(payload: Any) -> list[dict[str, Any]]:
    """Support both Tandoor DRF paginated dicts ({results: [...]}) and plain lists."""
    if isinstance(payload, list):
        return [x for x in payload if isinstance(x, dict)]
    if isinstance(payload, dict) and isinstance(payload.get("results"), list):
        return [x for x in payload["results"] if isinstance(x, dict)]
    return []


def is_enabled(cfg: AppConfig) -> bool:
    scfg = cfg.service_cfg("tandoor")
    return bool(scfg.get("base_url")) and cfg.has_any_user_for("tandoor", "token")


async def _get_user_token(cfg: AppConfig) -> str:
    email = require_user_email(cfg.server.require_user_header)
    ucfg = await cfg.aget_user_service_cfg(email, "tandoor")
    token = resolve_secret(ucfg, "token") if ucfg else None
    if not token:
        raise PermissionDeniedError(f"Tandoor is not configured for user {email}.")
    return token


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("tandoor")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    @mcp.tool()
    async def tandoor_recipes_search(query: str = "", limit: int = 15) -> str:
        """Search Tandoor recipes visible to the logged-in user by name, ingredient, or keyword (read-only)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Accept": "application/json"}
        params: dict[str, Any] = {"page_size": max(1, min(limit, 30))}
        if query.strip():
            params["query"] = query.strip()
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get("/api/recipe/", params=params)
                resp.raise_for_status()
                results = [
                    {
                        "id": r.get("id"),
                        "name": r.get("name"),
                        "description": r.get("description"),
                        "rating": r.get("rating"),
                        "working_time": r.get("working_time"),
                        "waiting_time": r.get("waiting_time"),
                        "keywords": [k.get("name") for k in (r.get("keywords") or [])],
                    }
                    for r in _extract_rows(resp.json())
                ]
                return format_json({"count": len(results), "recipes": results}, max_chars=max_chars)
        except Exception as exc:
            return f"Error searching Tandoor recipes: {sanitize_error(exc, (token,))}"

    @mcp.tool()
    async def tandoor_recipe_get(recipe_id: int) -> str:
        """Get ingredients and steps for a Tandoor recipe visible to the logged-in user (read-only)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Accept": "application/json"}
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(f"/api/recipe/{int(recipe_id)}/")
                resp.raise_for_status()
                r = resp.json()
                steps = [
                    {
                        "name": s.get("name"),
                        "instruction": s.get("instruction"),
                        "ingredients": [
                            {
                                "food": (i.get("food") or {}).get("name"),
                                "amount": i.get("amount"),
                                "unit": (i.get("unit") or {}).get("name"),
                                "note": i.get("note"),
                            }
                            for i in (s.get("ingredients") or [])
                        ],
                    }
                    for s in (r.get("steps") or [])
                ]
                return format_json(
                    {
                        "id": r.get("id"),
                        "name": r.get("name"),
                        "servings": r.get("servings"),
                        "steps": steps,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error reading Tandoor recipe: {sanitize_error(exc, (token,))}"

    @mcp.tool()
    async def tandoor_mealplan_list(from_date: str = "", to_date: str = "") -> str:
        """List Tandoor meal plan entries visible to the logged-in user (default: today + 7 days, read-only)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Accept": "application/json"}
        today = datetime.now(timezone.utc).date()
        params = {
            "from_date": from_date.strip() or today.isoformat(),
            "to_date": to_date.strip() or (today + timedelta(days=7)).isoformat(),
        }
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get("/api/meal-plan/", params=params)
                resp.raise_for_status()
                plans = [
                    {
                        "id": p.get("id"),
                        "from_date": p.get("from_date"),
                        "to_date": p.get("to_date"),
                        "meal_type": (p.get("meal_type") or {}).get("name"),
                        "recipe": (p.get("recipe") or {}).get("name"),
                        "title": p.get("title"),
                        "note": p.get("note"),
                    }
                    for p in _extract_rows(resp.json())
                ]
                return format_json({"count": len(plans), "meal_plan": plans}, max_chars=max_chars)
        except Exception as exc:
            return f"Error querying Tandoor meal plan: {sanitize_error(exc, (token,))}"

    @mcp.tool()
    async def tandoor_shopping_list(checked: bool = False) -> str:
        """List items currently on the logged-in user's Tandoor shopping list (read-only)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Accept": "application/json"}
        try:
            async with make_async_client(
                cfg.server, base_url=base_url, headers=headers, transport=transport
            ) as client:
                resp = await client.get(
                    "/api/shopping-list-entry/", params={"checked": str(checked).lower()}
                )
                resp.raise_for_status()
                items = [
                    {
                        "id": e.get("id"),
                        "food": (e.get("food") or {}).get("name"),
                        "amount": e.get("amount"),
                        "unit": (e.get("unit") or {}).get("name"),
                        "checked": e.get("checked"),
                    }
                    for e in _extract_rows(resp.json())
                ]
                return format_json({"count": len(items), "items": items[:100]}, max_chars=max_chars)
        except Exception as exc:
            return f"Error querying Tandoor shopping list: {sanitize_error(exc, (token,))}"

    return True
