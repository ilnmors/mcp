"""Tandoor Recipes adapter (per-user isolated; reads plus recipe/meal-plan/shopping writes).

Also exposes: URL recipe import (write) and raw-byte recipe-image transfers
(``tandoor/recipe_image`` kind on the generic /mcp/home transfer route).
"""

from __future__ import annotations

import math
import posixpath
from collections.abc import AsyncIterator
from datetime import datetime, timedelta, timezone
from typing import Any
from urllib.parse import parse_qs, urlsplit

import httpx
from mcp.types import ToolAnnotations
from pydantic import BaseModel, ConfigDict, Field

from .. import transfers
from ..config import AppConfig, resolve_secret
from ..context import PermissionDeniedError, RequestUser, require_user_email
from ..http_client import make_async_client
from ..limits import format_json, sanitize_error

_MAX_NAME = 128
_MAX_DESCRIPTION = 512
_MAX_NOTE = 4000
_MAX_STEPS = 50
_MAX_STEP_TEXT = 5000
_MAX_INGREDIENTS = 200
_MAX_INGREDIENT_NOTE = 256
_MAX_AMOUNT = 1_000_000_000.0
# Tandoor's scraper response (RecipeFromSourceResponseSerializer) lists at most
# one recipe plus bounded keyword/property lists; cap what we forward on create.
_MAX_IMPORT_KEYWORDS = 50
_MAX_IMPORT_PROPERTIES = 50
_MAX_IMPORT_DUPLICATES = 20
# Tandoor 2.7.8 accepts recipe images as .png/.jpg/.jpeg/.gif/.webp
# (cookbook.helper.image_processing.is_file_type_allowed(image_only=True)).
_IMAGE_TRANSFER_MAX_BYTES = 32 * 1024 * 1024
_IMAGE_MIME_TYPES = ("image/jpeg", "image/png", "image/gif", "image/webp")
_IMAGE_EXT_BY_TYPE = {
    "image/jpeg": ".jpg",
    "image/png": ".png",
    "image/gif": ".gif",
    "image/webp": ".webp",
}
_CONTENT_TYPE_BY_EXT = {
    ".png": "image/png",
    ".jpg": "image/jpeg",
    ".jpeg": "image/jpeg",
    ".gif": "image/gif",
    ".webp": "image/webp",
}


class TandoorIngredientInput(BaseModel):
    """Ingredient inside a structured recipe step; food and unit are exact names."""

    model_config = ConfigDict(extra="forbid", allow_inf_nan=False)

    id: int | None = Field(
        default=None, description="Existing ingredient id to update (updates only; never on create)"
    )
    food: str | None = Field(
        default=None, description="Food name, matched or created by Tandoor; null clears/omits food"
    )
    unit: str | None = Field(
        default=None, description="Unit name, matched or created by Tandoor; null clears/omits unit"
    )
    amount: float | None = Field(
        default=None,
        description="Amount (0 is valid); required for new non-header ingredients",
    )
    note: str | None = Field(default=None, description="Ingredient note; empty string clears it")
    no_amount: bool | None = Field(
        default=None, description="No specific amount, e.g. salt to taste; false clears it"
    )
    is_header: bool | None = Field(
        default=None, description="Use as an ingredient group header; false clears it"
    )


class TandoorStepInput(BaseModel):
    """Recipe step with optional ingredients; omitted fields keep existing values on update."""

    model_config = ConfigDict(extra="forbid")

    id: int | None = Field(
        default=None, description="Existing step id to update (updates only; never on create)"
    )
    name: str | None = Field(default=None, description="Optional step name")
    instruction: str | None = Field(default=None, description="Step instruction")
    time: int | None = Field(default=None, description="Step time in minutes")
    show_as_header: bool | None = Field(
        default=None, description="Display the step as a section header; false clears it"
    )
    ingredients: list[TandoorIngredientInput] | None = Field(
        default=None,
        description=(
            "Ingredients for this step. [] clears the step's ingredients; when omitted on an "
            "existing step the current ingredients are kept."
        ),
    )


def _extract_rows(payload: Any) -> list[dict[str, Any]]:
    """Support both Tandoor DRF paginated dicts ({results: [...]}) and plain lists."""
    if isinstance(payload, list):
        return [x for x in payload if isinstance(x, dict)]
    if isinstance(payload, dict) and isinstance(payload.get("results"), list):
        return [x for x in payload["results"] if isinstance(x, dict)]
    return []


def _page_metadata(payload: Any, page: int, page_size: int) -> dict[str, Any]:
    """Expose upstream totals and navigation without following untrusted next URLs."""
    total = payload.get("count") if isinstance(payload, dict) else len(_extract_rows(payload))
    next_page = None
    if isinstance(payload, dict) and payload.get("next"):
        try:
            next_page = int(parse_qs(urlsplit(str(payload["next"])).query)["page"][0])
        except (KeyError, TypeError, ValueError):
            next_page = page + 1
    return {"page": page, "page_size": page_size, "total": total, "next_page": next_page}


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


def _write_headers(token: str) -> dict[str, str]:
    return {
        "Authorization": f"Bearer {token}",
        "Accept": "application/json",
        "Content-Type": "application/json",
    }


def _path_id(value: int, field: str) -> int:
    try:
        number = int(value)
    except (TypeError, ValueError) as exc:
        raise ValueError(f"{field} must be a positive integer") from exc
    if number <= 0:
        raise ValueError(f"{field} must be a positive integer")
    return number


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


def _bounded_int(value: int, field: str, minimum: int, maximum: int) -> int:
    try:
        number = int(value)
    except (TypeError, ValueError) as exc:
        raise ValueError(f"{field} must be an integer") from exc
    if not minimum <= number <= maximum:
        raise ValueError(f"{field} must be between {minimum} and {maximum}")
    return number


def _positive_amount(value: float) -> float:
    amount = float(value)
    if not math.isfinite(amount) or amount <= 0:
        raise ValueError("amount must be a positive number")
    return amount


def _amount_value(value: float | None, field: str) -> float:
    if value is None:
        raise ValueError(f"{field} must be a number between 0 and {_MAX_AMOUNT:g}")
    amount = float(value)
    if not math.isfinite(amount) or amount < 0 or amount > _MAX_AMOUNT:
        raise ValueError(f"{field} must be a number between 0 and {_MAX_AMOUNT:g}")
    return amount


def _plain_steps_payload(
    steps: list[str], *, include_empty_ingredients: bool = True
) -> list[dict[str, Any]]:
    """Build instruction-only step payloads.

    Tandoor 2.7.8 StepSerializer requires an ``ingredients`` list for new steps.
    Both create and replacement step lists include the required empty list.
    """
    if len(steps) > _MAX_STEPS:
        raise ValueError(f"steps must contain at most {_MAX_STEPS} items")
    payload: list[dict[str, Any]] = []
    for index, instruction in enumerate(steps):
        text = _require_text(instruction, "step instruction", _MAX_STEP_TEXT)
        entry: dict[str, Any] = {"name": "", "instruction": text, "order": index}
        if include_empty_ingredients:
            entry["ingredients"] = []
        payload.append(entry)
    return payload


def _existing_recipe_steps(recipe: Any) -> dict[int, set[int]]:
    """Map step id -> ingredient ids from a recipe read, for ownership checks on update."""
    mapping: dict[int, set[int]] = {}
    if not isinstance(recipe, dict):
        return mapping
    for step in recipe.get("steps") or []:
        if not isinstance(step, dict) or step.get("id") is None:
            continue
        try:
            step_id = int(step["id"])
        except (TypeError, ValueError):
            continue
        ingredient_ids: set[int] = set()
        for ingredient in step.get("ingredients") or []:
            if isinstance(ingredient, dict) and ingredient.get("id") is not None:
                try:
                    ingredient_ids.add(int(ingredient["id"]))
                except (TypeError, ValueError):
                    continue
        mapping[step_id] = ingredient_ids
    return mapping


def _ingredient_entry(
    item: TandoorIngredientInput,
    *,
    order: int,
    step_label: str,
    existing_ids: set[int] | None,
    seen_ids: set[int],
    creating: bool,
) -> dict[str, Any]:
    """Build one bounded nested ingredient payload; omitted fields stay untouched on update."""
    supplied = item.model_fields_set
    ingredient_id: int | None = None
    if item.id is not None:
        if creating:
            raise ValueError("ingredient id is not allowed when creating a recipe")
        ingredient_id = _path_id(item.id, f"{step_label} ingredient id")
        if existing_ids is None or ingredient_id not in existing_ids:
            raise ValueError(f"ingredient id {ingredient_id} does not belong to {step_label}")
        if ingredient_id in seen_ids:
            raise ValueError(f"duplicate ingredient id {ingredient_id} in {step_label}")
        seen_ids.add(ingredient_id)
    new = ingredient_id is None
    header = bool(item.is_header) if "is_header" in supplied else False

    entry: dict[str, Any] = {"order": order}
    if ingredient_id is not None:
        entry["id"] = ingredient_id

    if "food" in supplied:
        entry["food"] = (
            None
            if item.food is None
            else {"name": _require_text(item.food, "ingredient food", _MAX_NAME)}
        )
    elif new:
        entry["food"] = None

    if "unit" in supplied:
        entry["unit"] = (
            None
            if item.unit is None
            else {"name": _require_text(item.unit, "ingredient unit", _MAX_NAME)}
        )
    elif new:
        entry["unit"] = None

    if "amount" in supplied:
        entry["amount"] = _amount_value(item.amount, "ingredient amount")
    elif new:
        if header or item.no_amount is True:
            entry["amount"] = 0
        else:
            raise ValueError(f"{step_label} ingredient amount is required for a new ingredient")

    if "note" in supplied:
        entry["note"] = _optional_text(item.note, "ingredient note", _MAX_INGREDIENT_NOTE) or ""
    if "no_amount" in supplied:
        entry["no_amount"] = bool(item.no_amount)
    if "is_header" in supplied:
        entry["is_header"] = bool(item.is_header)

    if new:
        if header:
            if entry.get("food") is not None:
                raise ValueError(f"{step_label} header ingredient cannot have food")
            if entry.get("unit") is not None:
                raise ValueError(f"{step_label} header ingredient cannot have unit")
            if "amount" in supplied and entry["amount"] != 0:
                raise ValueError(f"{step_label} header ingredient amount must be 0")
        elif entry.get("food") is None:
            raise ValueError(f"{step_label} ingredient food is required")
    return entry


def _structured_steps_payload(
    steps: list[TandoorStepInput],
    *,
    creating: bool,
    existing: dict[int, set[int]] | None = None,
) -> list[dict[str, Any]]:
    """Build bounded nested steps/ingredients; step/ingredient fields stay within Tandoor 2.7.8 serializers."""
    if len(steps) > _MAX_STEPS:
        raise ValueError(f"structured_steps must contain at most {_MAX_STEPS} items")
    payload: list[dict[str, Any]] = []
    seen_step_ids: set[int] = set()
    for index, step in enumerate(steps):
        supplied = step.model_fields_set
        entry: dict[str, Any] = {"order": index}
        step_id: int | None = None
        if step.id is not None:
            if creating:
                raise ValueError("step id is not allowed when creating a recipe")
            step_id = _path_id(step.id, "step id")
            if existing is None or step_id not in existing:
                raise ValueError(f"step id {step_id} does not belong to this recipe")
            if step_id in seen_step_ids:
                raise ValueError(f"duplicate step id {step_id}")
            seen_step_ids.add(step_id)
            entry["id"] = step_id
        label = f"step id {step_id}" if step_id is not None else f"step {index + 1}"

        if "name" in supplied:
            entry["name"] = _optional_text(step.name, "step name", _MAX_NAME) or ""
        if "instruction" in supplied:
            entry["instruction"] = (
                _optional_text(step.instruction, "step instruction", _MAX_STEP_TEXT) or ""
            )
        if "time" in supplied:
            entry["time"] = _bounded_int(step.time, "step time", 0, 100_000)
        if "show_as_header" in supplied:
            entry["show_as_header"] = bool(step.show_as_header)

        if step.ingredients is None:
            if step_id is None:
                entry["ingredients"] = []
        else:
            if len(step.ingredients) > _MAX_INGREDIENTS:
                raise ValueError(f"{label} must contain at most {_MAX_INGREDIENTS} ingredients")
            if step_id is None and any(item.id is not None for item in step.ingredients):
                if creating:
                    raise ValueError("ingredient id is not allowed when creating a recipe")
                raise ValueError(f"{label} ingredient id requires an existing step id")
            existing_ids = (
                existing.get(step_id) if existing is not None and step_id is not None else None
            )
            seen_ingredient_ids: set[int] = set()
            entry["ingredients"] = [
                _ingredient_entry(
                    item,
                    order=ingredient_order,
                    step_label=label,
                    existing_ids=existing_ids,
                    seen_ids=seen_ingredient_ids,
                    creating=creating,
                )
                for ingredient_order, item in enumerate(step.ingredients)
            ]

        if step_id is None and not entry.get("name") and not entry.get("instruction"):
            raise ValueError(f"{label} needs a name or instruction")
        payload.append(entry)
    return payload


def _refuse_redirect(resp: httpx.Response) -> None:
    if 300 <= resp.status_code < 400:
        raise RuntimeError(f"HTTP {resp.status_code} redirect refused")


def _raise_for_read(resp: httpx.Response) -> None:
    _refuse_redirect(resp)
    resp.raise_for_status()


def _body_message(resp: httpx.Response) -> str:
    try:
        payload = resp.json()
    except Exception:
        return (resp.text or "").strip()[:300]
    if isinstance(payload, dict):
        detail = payload.get("detail") or payload.get("message") or payload.get("error")
        if detail:
            return str(detail)[:300]
    if isinstance(payload, list):
        return str(payload)[:300]
    return ""


def _raise_for_write(resp: httpx.Response) -> None:
    _refuse_redirect(resp)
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


def _recipe_summary(recipe: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": recipe.get("id"),
        "name": recipe.get("name"),
        "description": recipe.get("description"),
        "servings": recipe.get("servings"),
        "working_time": recipe.get("working_time"),
        "waiting_time": recipe.get("waiting_time"),
    }


async def _empty_chunks() -> AsyncIterator[bytes]:
    if False:
        yield b""


def _import_url(value: str) -> str:
    text = _require_text(value, "url", 4096)
    split = urlsplit(text)
    if split.scheme not in ("http", "https") or not split.netloc:
        raise ValueError("url must be an absolute http(s) URL")
    return text


def _import_recipe_payload(parsed: Any, source_url: str) -> dict[str, Any]:
    """Turn a recipe-from-source response recipe into a bounded POST /api/recipe/ payload.

    Tandoor's own frontend posts the scraped ``recipe`` object back to the create
    endpoint unchanged; here it is trimmed to the module's and the 2.7.8 model
    limits (Recipe.name 128, description 512, servings_text 32, source_url 1024)
    so an overlong scrape cannot fail the create.
    """
    if not isinstance(parsed, dict):
        raise ValueError("Tandoor returned no parsable recipe for that URL")
    name = str(parsed.get("name") or "").strip()
    if not name:
        raise ValueError("Tandoor's scraper returned no recipe name")
    servings = parsed.get("servings")
    if not isinstance(servings, int) or isinstance(servings, bool):
        try:
            servings = int(servings)
        except (TypeError, ValueError):
            servings = 1
    payload: dict[str, Any] = {
        "name": name[:_MAX_NAME],
        "description": str(parsed.get("description") or "").strip()[:_MAX_DESCRIPTION],
        "servings": min(max(servings, 1), 1000),
        "source_url": (str(parsed.get("source_url") or "").strip() or source_url)[:1024],
        "steps": [],
    }
    working = parsed.get("working_time")
    if isinstance(working, int) and not isinstance(working, bool) and working > 0:
        payload["working_time"] = min(working, 100_000)
    waiting = parsed.get("waiting_time")
    if isinstance(waiting, int) and not isinstance(waiting, bool) and waiting > 0:
        payload["waiting_time"] = min(waiting, 100_000)
    servings_text = str(parsed.get("servings_text") or "").strip()
    if servings_text:
        payload["servings_text"] = servings_text[:32]
    if isinstance(parsed.get("internal"), bool):
        payload["internal"] = parsed["internal"]

    steps: list[dict[str, Any]] = []
    raw_steps = parsed.get("steps")
    if isinstance(raw_steps, list):
        for index, step in enumerate(s for s in raw_steps if isinstance(s, dict)):
            if index >= _MAX_STEPS:
                break
            entry: dict[str, Any] = {
                "name": str(step.get("name") or "").strip()[:_MAX_NAME],
                "instruction": str(step.get("instruction") or ""),
                "order": index,
                "ingredients": [],
            }
            raw_ingredients = step.get("ingredients")
            if isinstance(raw_ingredients, list):
                ingredients = []
                for item in raw_ingredients:
                    if len(ingredients) >= _MAX_INGREDIENTS:
                        break
                    if isinstance(item, dict) and str((item.get("food") or {}).get("name") or "").strip():
                        ingredients.append(item)
                entry["ingredients"] = ingredients
            if entry["name"] or entry["instruction"] or entry["ingredients"]:
                steps.append(entry)
    payload["steps"] = steps

    keywords = [k for k in (parsed.get("keywords") or []) if isinstance(k, dict)]
    if keywords:
        payload["keywords"] = keywords[:_MAX_IMPORT_KEYWORDS]
    properties = [p for p in (parsed.get("properties") or []) if isinstance(p, dict)]
    if properties:
        payload["properties"] = properties[:_MAX_IMPORT_PROPERTIES]
    return payload


def _mealplan_summary(plan: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": plan.get("id"),
        "from_date": plan.get("from_date"),
        "to_date": plan.get("to_date"),
        "meal_type": (plan.get("meal_type") or {}).get("name") if isinstance(plan.get("meal_type"), dict) else plan.get("meal_type_name"),
        "recipe": (plan.get("recipe") or {}).get("name") if isinstance(plan.get("recipe"), dict) else plan.get("recipe_name"),
        "title": plan.get("title"),
        "note": plan.get("note"),
        "servings": plan.get("servings"),
    }


def _shopping_summary(entry: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": entry.get("id"),
        "food": (entry.get("food") or {}).get("name") if isinstance(entry.get("food"), dict) else None,
        "amount": entry.get("amount"),
        "unit": (entry.get("unit") or {}).get("name") if isinstance(entry.get("unit"), dict) else None,
        "checked": entry.get("checked"),
    }


def register(mcp: Any, cfg: AppConfig, transport: httpx.AsyncBaseTransport | None = None) -> bool:
    if not is_enabled(cfg):
        return False

    base_url = str(cfg.service_cfg("tandoor")["base_url"]).rstrip("/")
    max_chars = cfg.server.default_max_chars

    async def _lookup_name(client: httpx.AsyncClient, path: str, label: str) -> str:
        resp = await client.get(path)
        _raise_for_read(resp)
        payload = resp.json()
        name = str(payload.get("name") or "").strip() if isinstance(payload, dict) else ""
        if not name:
            raise RuntimeError(f"{label} name not found")
        return name

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def tandoor_recipes_search(query: str = "", limit: int = 15, page: int = 1) -> str:
        """Search Tandoor recipes visible to the logged-in user by name, ingredient, or keyword (read-only)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Accept": "application/json"}
        page = max(1, page)
        page_size = max(1, min(limit, 100))
        params: dict[str, Any] = {"page_size": page_size, "page": page}
        if query.strip():
            params["query"] = query.strip()
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.get("/api/recipe/", params=params)
                _raise_for_read(resp)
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
                return format_json({"count": len(results), "recipes": results, **_page_metadata(resp.json(), page, page_size)}, max_chars=max_chars)
        except Exception as exc:
            return f"Error searching Tandoor recipes: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def tandoor_recipe_get(recipe_id: int) -> str:
        """Get ingredients and steps for a Tandoor recipe visible to the logged-in user (read-only)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Accept": "application/json"}
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.get(f"/api/recipe/{int(recipe_id)}/")
                _raise_for_read(resp)
                r = resp.json()
                steps = [
                    {
                        "id": s.get("id"),
                        "name": s.get("name"),
                        "instruction": s.get("instruction"),
                        "time": s.get("time"),
                        "show_as_header": s.get("show_as_header"),
                        "ingredients": [
                            {
                                "id": i.get("id"),
                                "food": (i.get("food") or {}).get("name"),
                                "amount": i.get("amount"),
                                "unit": (i.get("unit") or {}).get("name"),
                                "note": i.get("note"),
                                "no_amount": i.get("no_amount"),
                                "is_header": i.get("is_header"),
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

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def tandoor_foods_search(query: str = "", limit: int = 15, page: int = 1) -> str:
        """Find Tandoor foods visible to the logged-in user by name (read-only).

        Use the returned exact names as recipe ingredient "food" values; Tandoor matches
        an existing food with that name or creates it when the user may do so.
        """
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Accept": "application/json"}
        page = max(1, page)
        page_size = max(1, min(limit, 200))
        params: dict[str, Any] = {"page_size": page_size, "page": page, "simple": "true"}
        if query.strip():
            params["query"] = query.strip()
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.get("/api/food/", params=params)
                _raise_for_read(resp)
                foods = [
                    {
                        "id": row.get("id"),
                        "name": row.get("name"),
                        "plural_name": row.get("plural_name"),
                    }
                    for row in _extract_rows(resp.json())
                ]
                return format_json({"count": len(foods), "foods": foods, **_page_metadata(resp.json(), page, page_size)}, max_chars=max_chars)
        except Exception as exc:
            return f"Error searching Tandoor foods: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def tandoor_units_search(query: str = "", limit: int = 15, page: int = 1) -> str:
        """Find Tandoor units visible to the logged-in user by name (read-only).

        Use the returned exact names as recipe ingredient "unit" values.
        """
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Accept": "application/json"}
        page = max(1, page)
        page_size = max(1, min(limit, 200))
        params: dict[str, Any] = {"page_size": page_size, "page": page}
        if query.strip():
            params["query"] = query.strip()
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.get("/api/unit/", params=params)
                _raise_for_read(resp)
                units = [
                    {
                        "id": row.get("id"),
                        "name": row.get("name"),
                        "plural_name": row.get("plural_name"),
                    }
                    for row in _extract_rows(resp.json())
                ]
                return format_json({"count": len(units), "units": units, **_page_metadata(resp.json(), page, page_size)}, max_chars=max_chars)
        except Exception as exc:
            return f"Error searching Tandoor units: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def tandoor_mealplans_list(from_date: str = "", to_date: str = "", limit: int = 50, page: int = 1) -> str:
        """List Tandoor meal plan entries visible to the logged-in user (default: today + 7 days, read-only)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Accept": "application/json"}
        page = max(1, page)
        page_size = max(1, min(limit, 200))
        today = datetime.now(timezone.utc).date()
        params = {
            "page": page,
            "page_size": page_size,
            "from_date": from_date.strip() or today.isoformat(),
            "to_date": to_date.strip() or (today + timedelta(days=7)).isoformat(),
        }
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.get("/api/meal-plan/", params=params)
                _raise_for_read(resp)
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
                return format_json({"count": len(plans), "meal_plan": plans, **_page_metadata(resp.json(), page, page_size)}, max_chars=max_chars)
        except Exception as exc:
            return f"Error querying Tandoor meal plan: {sanitize_error(exc, (token,))}"

    async def _shopping_page(checked: bool | None, limit: int, page: int, mealplan_id: int | None = None) -> str:
        token = await _get_user_token(cfg)
        try:
            page = max(1, page)
            page_size = max(1, min(limit, 200))
            params = {"page": page, "page_size": page_size}
            if mealplan_id is not None:
                params["mealplan"] = _path_id(mealplan_id, "mealplan_id")
            async with make_async_client(
                cfg.server, base_url=base_url, headers=_write_headers(token),
                follow_redirects=False, transport=transport,
            ) as client:
                resp = await client.get("/api/shopping-list-entry/", params=params)
                _raise_for_read(resp)
                payload = resp.json()
                rows = _extract_rows(payload)
                items = [_shopping_summary(row) for row in rows
                         if checked is None or row.get("checked") == checked]
                result = {"count": len(items), "items": items,
                          **_page_metadata(payload, page, page_size),
                          "checked": checked, "checked_filter_scope": "page" if checked is not None else None,
                          "unfiltered_page_count": len(rows),
                          "total_scope": "before_checked_filter"}
                if mealplan_id is not None:
                    result["mealplan_id"] = mealplan_id
                return format_json(result, max_chars=max_chars)
        except Exception as exc:
            return f"Error querying Tandoor shopping list: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def tandoor_shopping_entries_list(checked: bool | None = False, limit: int = 100, page: int = 1) -> str:
        """Read a shopping page. checked filters this page only; total is unfiltered.

        Continue with next_page even when no items match. Use checked=null for all states.
        """
        return await _shopping_page(checked, limit, page)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def tandoor_mealplan_shopping_entries_list(mealplan_id: int, checked: bool | None = None, limit: int = 100, page: int = 1) -> str:
        """Read existing shopping entries linked to one meal plan using the native filter.

        This does not generate or aggregate ingredients. checked filters this page only;
        total is before that filter, so continue with next_page even after zero matches.
        """
        return await _shopping_page(checked, limit, page, mealplan_id)

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def tandoor_mealplan_get(mealplan_id: int) -> str:
        """Get one Tandoor meal plan entry visible to the logged-in user (read-only)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Accept": "application/json"}
        try:
            plan_id = _path_id(mealplan_id, "mealplan_id")
        except ValueError as exc:
            return f"Error reading Tandoor meal plan: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.get(f"/api/meal-plan/{plan_id}/")
                _raise_for_read(resp)
                return format_json(_mealplan_summary(resp.json()), max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Tandoor meal plan: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def tandoor_shopping_entry_get(entry_id: int) -> str:
        """Get one Tandoor shopping list entry for the logged-in user (read-only)."""
        token = await _get_user_token(cfg)
        headers = {"Authorization": f"Bearer {token}", "Accept": "application/json"}
        try:
            item_id = _path_id(entry_id, "entry_id")
        except ValueError as exc:
            return f"Error reading Tandoor shopping entry: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=headers,
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.get(f"/api/shopping-list-entry/{item_id}/")
                _raise_for_read(resp)
                return format_json(_shopping_summary(resp.json()), max_chars=max_chars)
        except Exception as exc:
            return f"Error reading Tandoor shopping entry: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=False,
            idempotentHint=False,
            openWorldHint=True,
        )
    )
    async def tandoor_recipe_create(
        name: str,
        description: str = "",
        servings: int = 1,
        working_time: int = 0,
        waiting_time: int = 0,
        steps: list[str] | None = None,
        structured_steps: list[TandoorStepInput] | None = None,
    ) -> str:
        """Create a Tandoor recipe for the logged-in user (write).

        Steps can be plain instruction strings (``steps``) or structured steps with
        ingredients (``structured_steps``); provide only one of the two. Ingredient
        food/unit values are exact names, discoverable with tandoor_foods_search and
        tandoor_units_search; Tandoor matches or creates them by name.
        """
        token = await _get_user_token(cfg)
        try:
            if steps is not None and structured_steps is not None:
                raise ValueError("provide either steps or structured_steps, not both")
            clean_name = _require_text(name, "name", _MAX_NAME)
            clean_description = _optional_text(description, "description", _MAX_DESCRIPTION) or ""
            clean_servings = _bounded_int(servings, "servings", 1, 1000)
            clean_work = _bounded_int(working_time, "working_time", 0, 100_000)
            clean_wait = _bounded_int(waiting_time, "waiting_time", 0, 100_000)
            if structured_steps is not None:
                step_payload = _structured_steps_payload(structured_steps, creating=True)
            else:
                step_payload = _plain_steps_payload(steps or [])
            payload: dict[str, Any] = {
                "name": clean_name,
                "description": clean_description,
                "servings": clean_servings,
                "steps": step_payload,
            }
            if working_time:
                payload["working_time"] = clean_work
            if waiting_time:
                payload["waiting_time"] = clean_wait
        except ValueError as exc:
            return f"Error creating Tandoor recipe: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_write_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/recipe/", json=payload)
                _raise_for_write(resp)
                created = _json_body(resp)
                return format_json(
                    {
                        "id": created.get("id") if isinstance(created, dict) else None,
                        "recipe": _recipe_summary(created) if isinstance(created, dict) else created,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error creating Tandoor recipe: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def tandoor_recipe_update(
        recipe_id: int,
        name: str | None = None,
        description: str | None = None,
        servings: int = 0,
        working_time: int = -1,
        waiting_time: int = -1,
        steps: list[str] | None = None,
        structured_steps: list[TandoorStepInput] | None = None,
    ) -> str:
        """Update a Tandoor recipe for the logged-in user (write).

        ``steps`` replaces all steps with plain instructions; ``structured_steps``
        replaces the step list with steps and ingredients. Provide only one of the
        two. Existing step/ingredient ids (from tandoor_recipe_get) are updated in
        place and must belong to this recipe; omit ingredient fields to keep them,
        use []/""/0/false to clear ingredients/note/amount/flags.
        """
        token = await _get_user_token(cfg)
        try:
            if steps is not None and structured_steps is not None:
                raise ValueError("provide either steps or structured_steps, not both")
            rid = _path_id(recipe_id, "recipe_id")
            payload: dict[str, Any] = {}
            if name is not None:
                payload["name"] = _require_text(name, "name", _MAX_NAME)
            if description is not None:
                payload["description"] = _optional_text(description, "description", _MAX_DESCRIPTION)
            if servings:
                payload["servings"] = _bounded_int(servings, "servings", 1, 1000)
            if working_time >= 0:
                payload["working_time"] = _bounded_int(working_time, "working_time", 0, 100_000)
            if waiting_time >= 0:
                payload["waiting_time"] = _bounded_int(waiting_time, "waiting_time", 0, 100_000)
            plain_steps = (
                _plain_steps_payload(steps, include_empty_ingredients=True)
                if steps is not None
                else None
            )
            steps_given = steps is not None or structured_steps is not None
            if not payload and not steps_given:
                raise ValueError("at least one field to update is required")
        except ValueError as exc:
            return f"Error updating Tandoor recipe: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_write_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                if plain_steps is not None:
                    payload["steps"] = plain_steps
                elif structured_steps is not None:
                    existing: dict[int, set[int]] | None = None
                    if any(step.id is not None for step in structured_steps):
                        recipe_resp = await client.get(f"/api/recipe/{rid}/")
                        _raise_for_read(recipe_resp)
                        existing = _existing_recipe_steps(recipe_resp.json())
                    payload["steps"] = _structured_steps_payload(
                        structured_steps, creating=False, existing=existing
                    )
                resp = await client.patch(f"/api/recipe/{rid}/", json=payload)
                _raise_for_write(resp)
                updated = _json_body(resp)
                return format_json(
                    {
                        "id": updated.get("id", rid) if isinstance(updated, dict) else rid,
                        "recipe": _recipe_summary(updated) if isinstance(updated, dict) else updated,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error updating Tandoor recipe: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def tandoor_recipe_delete(recipe_id: int) -> str:
        """Delete a Tandoor recipe owned/visible to the logged-in user (write)."""
        token = await _get_user_token(cfg)
        try:
            rid = _path_id(recipe_id, "recipe_id")
        except ValueError as exc:
            return f"Error deleting Tandoor recipe: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_write_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(f"/api/recipe/{rid}/")
                _raise_for_write(resp)
                return format_json({"id": rid, "deleted": True}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting Tandoor recipe: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=False,
            idempotentHint=False,
            openWorldHint=True,
        )
    )
    async def tandoor_recipe_import(url: str) -> str:
        """Import a recipe from a recipe website URL into Tandoor for the logged-in user (write).

        The deployed Tandoor scrapes the page (recipe-from-source), the parsed recipe
        is created, and its main image is attached when the scrape returned one. The
        response also lists already-existing recipes in the same space with the same
        source URL (duplicates); check them before importing the same site twice.
        """
        token = await _get_user_token(cfg)
        try:
            clean_url = _import_url(url)
        except ValueError as exc:
            return f"Error importing Tandoor recipe: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_write_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                scraped = await client.post("/api/recipe-from-source/", json={"url": clean_url})
                try:
                    scrape_body = _json_body(scraped)
                except ValueError:
                    scrape_body = None
                if isinstance(scrape_body, dict) and scrape_body.get("error"):
                    detail = str(scrape_body.get("msg") or "").strip()[:200]
                    raise RuntimeError(
                        "Tandoor could not import from that URL" + (f": {detail}" if detail else "")
                    )
                _raise_for_write(scraped)
                parsed = scrape_body.get("recipe") if isinstance(scrape_body, dict) else None
                if not parsed:
                    # A Tandoor share URL is imported server-side: the response then
                    # carries only the created recipe's id (RecipeFromSourceResponseSerializer).
                    upstream_id = scrape_body.get("recipe_id") if isinstance(scrape_body, dict) else None
                    if isinstance(upstream_id, int) and upstream_id > 0:
                        result: dict[str, Any] = {
                            "id": upstream_id,
                            "recipe": None,
                            "imported_by_upstream": True,
                            "source_url": clean_url,
                        }
                        return format_json(result, max_chars=max_chars)
                    raise RuntimeError("Tandoor could not parse a recipe from that URL")
                duplicates = [
                    {"id": d.get("id"), "name": d.get("name")}
                    for d in (scrape_body.get("duplicates") or [])[:_MAX_IMPORT_DUPLICATES]
                    if isinstance(d, dict)
                ]
                payload = _import_recipe_payload(parsed, clean_url)
                created_resp = await client.post("/api/recipe/", json=payload)
                _raise_for_write(created_resp)
                created = _json_body(created_resp)
                recipe_id = created.get("id") if isinstance(created, dict) else None
                result: dict[str, Any] = {
                    "id": recipe_id,
                    "recipe": _recipe_summary(created) if isinstance(created, dict) else created,
                    "source_url": payload.get("source_url"),
                    "image_imported": False,
                }
                if duplicates:
                    result["duplicates"] = duplicates
                # Tandoor's own import flow attaches the scraped image in a second
                # PUT /api/recipe/{id}/image/ call with the image_url form field.
                image_url = str(parsed.get("image_url") or "").strip()
                if recipe_id and image_url:
                    boundary = "ilnmors-tandoor-import"
                    image_resp = await client.put(
                        f"/api/recipe/{int(recipe_id)}/image/",
                        content=(
                            f'--{boundary}\r\nContent-Disposition: form-data; name="image_url"\r\n\r\n'
                            f"{image_url[:4096]}\r\n--{boundary}--\r\n"
                        ).encode(),
                        headers={"Content-Type": f"multipart/form-data; boundary={boundary}"},
                    )
                    if image_resp.status_code < 400:
                        result["image_imported"] = True
                    else:
                        result["image_error"] = f"HTTP {image_resp.status_code}"
                return format_json(result, max_chars=max_chars)
        except Exception as exc:
            return f"Error importing Tandoor recipe: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=False,
            idempotentHint=False,
            openWorldHint=True,
        )
    )
    async def tandoor_mealplan_create(
        from_date: str,
        meal_type_id: int,
        recipe_id: int = 0,
        to_date: str = "",
        title: str = "",
        note: str = "",
        servings: int = 1,
        add_to_shopping: bool = False,
    ) -> str:
        """Add a Tandoor meal plan entry for the logged-in user (write)."""
        token = await _get_user_token(cfg)
        try:
            clean_from = _require_text(from_date, "from_date", 64)
            meal_type = _path_id(meal_type_id, "meal_type_id")
            clean_recipe = _path_id(recipe_id, "recipe_id") if recipe_id else 0
            clean_servings = _bounded_int(servings, "servings", 1, 1000)
            extra: dict[str, Any] = {}
            if to_date.strip():
                extra["to_date"] = _require_text(to_date, "to_date", 64)
            if title.strip():
                extra["title"] = _require_text(title, "title", 64)
            if note.strip():
                extra["note"] = _require_text(note, "note", _MAX_NOTE)
            if add_to_shopping:
                extra["addshopping"] = True
        except ValueError as exc:
            return f"Error creating Tandoor meal plan: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_write_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                # Tandoor's nested serializers expect the display name alongside
                # the id; always fetch the authoritative name from the server.
                clean_meal_name = await _lookup_name(client, f"/api/meal-type/{meal_type}/", "meal type")
                payload: dict[str, Any] = {
                    "from_date": clean_from,
                    "meal_type": {"id": meal_type, "name": clean_meal_name},
                    "servings": clean_servings,
                    **extra,
                }
                if clean_recipe:
                    clean_recipe_name = await _lookup_name(client, f"/api/recipe/{clean_recipe}/", "recipe")
                    payload["recipe"] = {"id": clean_recipe, "name": clean_recipe_name}
                resp = await client.post("/api/meal-plan/", json=payload)
                _raise_for_write(resp)
                created = _json_body(resp)
                return format_json(
                    {
                        "id": created.get("id") if isinstance(created, dict) else None,
                        "meal_plan": _mealplan_summary(created) if isinstance(created, dict) else created,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error creating Tandoor meal plan: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def tandoor_mealplan_update(
        mealplan_id: int,
        from_date: str | None = None,
        to_date: str | None = None,
        meal_type_id: int = 0,
        recipe_id: int = 0,
        title: str | None = None,
        note: str | None = None,
        servings: int = 0,
    ) -> str:
        """Update a Tandoor meal plan entry for the logged-in user (write)."""
        token = await _get_user_token(cfg)
        try:
            plan_id = _path_id(mealplan_id, "mealplan_id")
            payload: dict[str, Any] = {}
            if from_date is not None:
                payload["from_date"] = _require_text(from_date, "from_date", 64)
            if to_date is not None:
                payload["to_date"] = _require_text(to_date, "to_date", 64)
            meal_type = _path_id(meal_type_id, "meal_type_id") if meal_type_id else 0
            clean_recipe = _path_id(recipe_id, "recipe_id") if recipe_id else 0
            if title is not None:
                payload["title"] = _optional_text(title, "title", 64)
            if note is not None:
                payload["note"] = _optional_text(note, "note", _MAX_NOTE)
            if servings:
                payload["servings"] = _bounded_int(servings, "servings", 1, 1000)
            if not payload and not meal_type and not clean_recipe:
                raise ValueError("at least one field to update is required")
        except ValueError as exc:
            return f"Error updating Tandoor meal plan: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_write_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                if meal_type:
                    meal_name = await _lookup_name(client, f"/api/meal-type/{meal_type}/", "meal type")
                    payload["meal_type"] = {"id": meal_type, "name": meal_name}
                if clean_recipe:
                    clean_recipe_name = await _lookup_name(client, f"/api/recipe/{clean_recipe}/", "recipe")
                    payload["recipe"] = {"id": clean_recipe, "name": clean_recipe_name}
                resp = await client.patch(f"/api/meal-plan/{plan_id}/", json=payload)
                _raise_for_write(resp)
                updated = _json_body(resp)
                return format_json(
                    {
                        "id": updated.get("id", plan_id) if isinstance(updated, dict) else plan_id,
                        "meal_plan": _mealplan_summary(updated) if isinstance(updated, dict) else updated,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error updating Tandoor meal plan: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def tandoor_mealplan_delete(mealplan_id: int) -> str:
        """Delete a Tandoor meal plan entry for the logged-in user (write)."""
        token = await _get_user_token(cfg)
        try:
            plan_id = _path_id(mealplan_id, "mealplan_id")
        except ValueError as exc:
            return f"Error deleting Tandoor meal plan: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_write_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(f"/api/meal-plan/{plan_id}/")
                _raise_for_write(resp)
                return format_json({"id": plan_id, "deleted": True}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting Tandoor meal plan: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=False,
            idempotentHint=False,
            openWorldHint=True,
        )
    )
    async def tandoor_shopping_entry_create(
        food_name: str, amount: float, unit_name: str = ""
    ) -> str:
        """Add an item to the logged-in user's Tandoor shopping list (write)."""
        token = await _get_user_token(cfg)
        try:
            clean_food = _require_text(food_name, "food_name", _MAX_NAME)
            clean_amount = _positive_amount(amount)
            payload: dict[str, Any] = {
                "food": {"name": clean_food},
                "amount": clean_amount,
            }
            if unit_name.strip():
                payload["unit"] = {"name": _require_text(unit_name, "unit_name", _MAX_NAME)}
        except ValueError as exc:
            return f"Error adding Tandoor shopping entry: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_write_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.post("/api/shopping-list-entry/", json=payload)
                _raise_for_write(resp)
                created = _json_body(resp)
                return format_json(
                    {
                        "id": created.get("id") if isinstance(created, dict) else None,
                        "entry": _shopping_summary(created) if isinstance(created, dict) else created,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error adding Tandoor shopping entry: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def tandoor_shopping_entry_update(
        entry_id: int, checked: bool | None = None, amount: float | None = None
    ) -> str:
        """Update a Tandoor shopping entry, including its checked state (write)."""
        token = await _get_user_token(cfg)
        try:
            item_id = _path_id(entry_id, "entry_id")
            payload: dict[str, Any] = {}
            if checked is not None:
                payload["checked"] = bool(checked)
            if amount is not None:
                payload["amount"] = _positive_amount(amount)
            if not payload:
                raise ValueError("checked or amount is required")
        except ValueError as exc:
            return f"Error updating Tandoor shopping entry: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_write_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.patch(f"/api/shopping-list-entry/{item_id}/", json=payload)
                _raise_for_write(resp)
                updated = _json_body(resp)
                return format_json(
                    {
                        "id": updated.get("id", item_id) if isinstance(updated, dict) else item_id,
                        "entry": _shopping_summary(updated) if isinstance(updated, dict) else updated,
                    },
                    max_chars=max_chars,
                )
        except Exception as exc:
            return f"Error updating Tandoor shopping entry: {sanitize_error(exc, (token,))}"

    @mcp.tool(
        annotations=ToolAnnotations(
            readOnlyHint=False,
            destructiveHint=True,
            idempotentHint=True,
            openWorldHint=True,
        )
    )
    async def tandoor_shopping_entry_delete(entry_id: int) -> str:
        """Delete a Tandoor shopping list entry for the logged-in user (write)."""
        token = await _get_user_token(cfg)
        try:
            item_id = _path_id(entry_id, "entry_id")
        except ValueError as exc:
            return f"Error deleting Tandoor shopping entry: {exc}"
        try:
            async with make_async_client(
                cfg.server,
                base_url=base_url,
                headers=_write_headers(token),
                follow_redirects=False,
                transport=transport,
            ) as client:
                resp = await client.delete(f"/api/shopping-list-entry/{item_id}/")
                _raise_for_write(resp)
                return format_json({"id": item_id, "deleted": True}, max_chars=max_chars)
        except Exception as exc:
            return f"Error deleting Tandoor shopping entry: {sanitize_error(exc, (token,))}"

    @mcp.tool(annotations=ToolAnnotations(readOnlyHint=True, destructiveHint=False, idempotentHint=True, openWorldHint=True))
    async def tandoor_recipe_image_transfer_info_get() -> str:
        """Get the authenticated raw upload/download endpoints for a Tandoor recipe image; bytes never pass through model messages."""
        return transfers.transfer_info("tandoor", "recipe_image", {
            "recipe_id": "required Tandoor recipe id",
        })

    async def _recipe_image_upload_handler(
        handler_cfg: AppConfig,
        user: RequestUser,
        params: dict[str, str],
        filename: str | None,
        content_type: str,
        size: int,
        chunks: AsyncIterator[bytes],
    ) -> dict[str, Any]:
        """Multipart-upload spooled image bytes to PUT /api/recipe/{id}/image/ with the caller's token."""
        token = await _get_user_token(handler_cfg)
        raw_id = (params.get("recipe_id") or "").strip()
        if not raw_id:
            raise ValueError("recipe_id is required")
        recipe_id = _path_id(raw_id, "recipe_id")
        upload_name = filename or "recipe" + _IMAGE_EXT_BY_TYPE.get(content_type, ".jpg")
        data = bytearray()
        async for chunk in chunks:
            data.extend(chunk)
        # No default Content-Type here: httpx must set the multipart boundary itself.
        async with make_async_client(
            handler_cfg.server,
            base_url=base_url,
            headers={"Authorization": f"Bearer {token}", "Accept": "application/json"},
            follow_redirects=False,
            transport=transport,
        ) as client:
            resp = await client.put(
                f"/api/recipe/{recipe_id}/image/",
                files={"image": (upload_name, bytes(data), content_type or "application/octet-stream")},
            )
        if resp.status_code in (401, 403):
            raise PermissionDeniedError(f"Tandoor rejected the image upload (HTTP {resp.status_code}).")
        if 400 <= resp.status_code < 500:
            raise ValueError(f"Tandoor rejected the image upload (HTTP {resp.status_code}).")
        _raise_for_write(resp)
        body = _json_body(resp)
        if not isinstance(body, dict):
            raise ValueError("unexpected Tandoor image upload response shape")
        return {
            "id": recipe_id,
            "image": body.get("image"),
            "bytes": size,
            "filename": upload_name,
        }

    async def _recipe_image_download_handler(
        handler_cfg: AppConfig, user: RequestUser, params: dict[str, str]
    ) -> transfers.DownloadResponse:
        """Stream the recipe's image file from Tandoor media with the caller's token."""
        token = await _get_user_token(handler_cfg)
        raw_id = (params.get("recipe_id") or "").strip()
        if not raw_id:
            raise ValueError("recipe_id is required")
        recipe_id = _path_id(raw_id, "recipe_id")
        async with make_async_client(
            handler_cfg.server,
            base_url=base_url,
            headers={"Authorization": f"Bearer {token}", "Accept": "application/json"},
            follow_redirects=False,
            transport=transport,
        ) as client:
            resp = await client.get(f"/api/recipe/{recipe_id}/")
            if resp.status_code != 200:
                # Surface the upstream status (404, 401, …) as a download failure.
                return transfers.DownloadResponse(chunks=_empty_chunks(), status=resp.status_code)
            recipe = resp.json()
        image_path = str((recipe.get("image") or "")).strip() if isinstance(recipe, dict) else ""
        if not image_path:
            raise ValueError(f"recipe {recipe_id} has no image")
        # RecipeSerializer.get_image returns MEDIA_URL + the stored file path, or a
        # full storage URL (S3). Follow only same-host locations; never arbitrary hosts.
        split = urlsplit(image_path)
        base = urlsplit(base_url)
        if split.scheme or split.netloc:
            if split.scheme not in ("http", "https") or (split.hostname or "") != (base.hostname or ""):
                raise ValueError("recipe image is not served by the configured Tandoor host")
            path = split.path + (f"?{split.query}" if split.query else "")
        else:
            path = image_path if image_path.startswith("/") else f"/{image_path}"
        media_client = make_async_client(
            cfg.server,
            base_url=base_url,
            headers={"Authorization": f"Bearer {token}", "Accept": "image/*"},
            follow_redirects=False,
            transport=transport,
        )
        try:
            media_resp = await media_client.send(media_client.build_request("GET", path), stream=True)
        except Exception:
            await media_client.aclose()
            raise
        if media_resp.status_code != 200:
            status = media_resp.status_code
            await media_resp.aclose()
            await media_client.aclose()
            return transfers.DownloadResponse(chunks=_empty_chunks(), status=status)
        media_type = (media_resp.headers.get("content-type") or "").split(";", 1)[0].strip()
        extension = posixpath.splitext(split.path)[1].lower()
        if not media_type.startswith("image/"):
            media_type = _CONTENT_TYPE_BY_EXT.get(extension, "application/octet-stream")
        length_header = media_resp.headers.get("content-length")
        passthrough = {
            name: media_resp.headers[name]
            for name in ("etag", "last-modified")
            if media_resp.headers.get(name)
        }

        async def chunks() -> AsyncIterator[bytes]:
            try:
                async for chunk in media_resp.aiter_bytes():
                    yield chunk
            finally:
                await media_resp.aclose()
                await media_client.aclose()

        return transfers.DownloadResponse(
            chunks=chunks(),
            content_type=media_type or "application/octet-stream",
            content_length=int(length_header) if length_header and length_header.isdigit() else None,
            filename=posixpath.basename(split.path) or f"recipe-{recipe_id}.jpg",
            headers=passthrough,
        )

    transfers.register_upload(
        "tandoor",
        "recipe_image",
        _recipe_image_upload_handler,
        domain="home",
        max_bytes=_IMAGE_TRANSFER_MAX_BYTES,
        content_types=_IMAGE_MIME_TYPES,
    )
    transfers.register_download("tandoor", "recipe_image", _recipe_image_download_handler, domain="home")

    return True
