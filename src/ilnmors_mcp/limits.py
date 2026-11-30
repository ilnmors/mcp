"""Output size guards, safe text checks, and secret-redacting error formatting."""

from __future__ import annotations

import json
import re
from typing import Any

TEXT_EXTENSIONS = frozenset(
    {
        ".txt",
        ".md",
        ".markdown",
        ".rst",
        ".csv",
        ".tsv",
        ".json",
        ".yaml",
        ".yml",
        ".toml",
        ".ini",
        ".cfg",
        ".conf",
        ".log",
        ".xml",
        ".html",
        ".htm",
        ".ics",
        ".vcf",
        ".py",
        ".sh",
        ".sql",
        ".tex",
        ".org",
    }
)

TEXT_MIME_PREFIXES = ("text/",)
TEXT_MIME_EXACT = frozenset(
    {
        "application/json",
        "application/xml",
        "application/yaml",
        "application/x-yaml",
        "application/toml",
        "application/csv",
        "application/javascript",
    }
)

_SECRET_PATTERNS = (
    re.compile(r"(?i)(authorization:\s*(?:bearer|basic|token)\s+)[^\s\"']+"),
    re.compile(r"(?i)(password|passwd|token|api[_-]?key|secret)=([^\s&;\"']+)"),
    re.compile(r"(?i)(postgres(?:ql)?://[^:/\s]+:)[^@\s]+(@)"),
)


def truncate_text(text: str, max_chars: int = 6000) -> str:
    if max_chars <= 0 or len(text) <= max_chars:
        return text
    kept = text[: max(0, max_chars - 64)].rstrip()
    return f"{kept}\n\n[truncated: {len(text)} chars total, limit {max_chars}]"


def format_json(data: Any, max_chars: int = 6000) -> str:
    """Bound structured output without ever slicing through JSON syntax.

    Compact whitespace and shorten descriptive strings before removing rows, so
    resource IDs and page cursors survive ordinary large search results.
    """
    payload = json.loads(json.dumps(data, ensure_ascii=False, default=str))
    pretty = json.dumps(payload, ensure_ascii=False, indent=2)
    if max_chars <= 0 or len(pretty) <= max_chars:
        return pretty
    dump = lambda value: json.dumps(value, ensure_ascii=False, separators=(",", ":"))
    compact = dump(payload)
    if len(compact) <= max_chars:
        return compact
    if not isinstance(payload, dict):
        payload = {"data": payload}
    meta = payload.setdefault("_mcp_meta", {})
    if not isinstance(meta, dict):
        meta = {}; payload["_mcp_meta"] = meta
    meta.update(truncated=True, original_chars=len(pretty))
    protected = {"id", "uid", "url", "href", "path", "resource_path", "etag", "cursor", "next_cursor", "next_offset", "offset", "page", "limit", "total", "count", "has_more", "next", "pagination", "base64", "content_base64", "data_base64", "inputSchema", "outputSchema"}
    def shorten(value: Any, cap: int) -> None:
        if isinstance(value, dict):
            for key, child in list(value.items()):
                if key == "_mcp_meta" or key in protected:
                    continue
                if isinstance(child, str) and len(child) > cap:
                    value[key] = child[:max(0, cap - 14)] + " [shortened]"
                else:
                    shorten(child, cap)
        elif isinstance(value, list):
            for child in value:
                shorten(child, cap)
    for cap in (2048, 1024, 512, 256, 128, 64, 32):
        shorten(payload, cap)
        if len(dump(payload)) <= max_chars:
            return dump(payload)
    # Never drop rows while retaining the backend's next cursor: that silently
    # skips resources. Ask for the same page with a smaller limit instead.
    # Binary chunks likewise must remain byte-for-byte intact.
    if any(key in payload for key in ("base64", "content_base64", "data_base64")):
        payload = {"ok": False, "error": "output_limit", "detail": "Error: request a smaller binary chunk.", "_mcp_meta": {"truncated": True}}
    else:
        payload = {"ok": False, "error": "output_limit", "detail": "Error: retry this page with a smaller limit; do not advance its cursor.", "_mcp_meta": {"truncated": True, "retry_same_page": True}}
    fallback = dump(payload)
    if len(fallback) <= max_chars:
        return fallback
    return '{"truncated":true}' if max_chars >= 18 else "null"


def normalize_tool_output(value: str, max_chars: int = 6000, arguments: dict[str, Any] | None = None) -> tuple[str, bool]:
    """Common JSON envelope while retaining existing successful top-level fields."""
    text = value.strip()
    failed = text.startswith(("Error", "Refused", "PermissionDenied"))
    if failed:
        status = re.search(r"\b([45]\d\d)\b", text) if ("HTTPStatusError" in text or re.search(r"\bHTTP\s+[45]\d\d", text)) else None
        code = {"401": "upstream_unauthorized", "403": "upstream_forbidden", "404": "not_found", "409": "conflict", "412": "precondition_failed", "429": "rate_limited"}.get(status.group(1), "upstream_error") if status else "tool_error"
        # Adapter-authored diagnostics are already secret-redacted and often
        # explain a conflict/precondition. Replace only raw httpx exceptions,
        # which include implementation details and credential-bearing URLs.
        detail = f"Error: upstream service returned HTTP {status.group(1)}." if status and "HTTPStatusError" in text else text
        if "Timeout" in text or "timed out" in text.lower():
            code = "upstream_timeout"; detail = "Error: upstream service timed out."
        if "PermissionDeniedError" in text or "scopes do not permit" in text:
            code = "forbidden"
        elif "not configured for user" in text:
            code = "missing_credentials"
        result: dict[str, Any] = {"ok": False, "error": code, "detail": truncate_text(detail, 500)}
        if status:
            result["status"] = int(status.group(1))
    else:
        try:
            parsed = json.loads(text)
        except (ValueError, TypeError):
            parsed = {"detail": value}
        result = parsed if isinstance(parsed, dict) else {"data": parsed}
        result.setdefault("ok", not bool(result.get("error")))
        failed = result.get("ok") is False
        if result.get("count") == 0:
            meta = result.setdefault("_mcp_meta", {})
            if isinstance(meta, dict):
                meta["empty"] = True
                meta["filters_supplied"] = bool(arguments and any(arguments.get(k) not in (None, "", [], {}) for k in ("query", "search", "status", "tag", "category", "collection_id", "project_id", "host", "unit")))
        if isinstance(result.get("_mcp_meta"), dict) and result["_mcp_meta"].get("rows_omitted") and arguments:
            result["_mcp_meta"]["retry_same_page"] = True
    if failed:
        terminal = result.get("error") in {"upstream_unauthorized", "upstream_forbidden", "forbidden", "missing_credentials"}
        result["terminal"] = terminal or result.get("terminal") is True
        result.setdefault("next_action", {
            "upstream_unauthorized": "Stop. Fix the service credential before retrying.",
            "upstream_forbidden": "Stop. The service denied this operation; do not try other tools to bypass it.",
            "forbidden": "Stop. This key lacks permission; do not retry or switch tools to bypass it.",
            "missing_credentials": "Stop. Configure this user's service credential first.",
            "not_found": "Refresh the resource list once and use an exact returned ID/path; if absent, stop and report not found.",
            "conflict": "Inspect the existing resource and report the conflict; do not repeat the same write.",
            "precondition_failed": "Refresh the resource and ETag; do not overwrite a concurrent change without user intent.",
            "upstream_timeout": "Do not loop. Verify whether a write succeeded before any retry; otherwise report the timeout.",
            "rate_limited": "Stop this loop and report rate limiting; retry only after backoff.",
            "output_limit": "Retry the same page once with a smaller limit; preserve its cursor. If still too large, stop.",
        }.get(str(result.get("error")), "Inspect the exact tool schema and correct invalid arguments once. Never repeat an unchanged failure; verify state before retrying an uncertain write. If still failing, stop and report the error."))
        result.setdefault("repeat_unchanged", False)
        if result["terminal"]:
            result["next_action"] = "STOP TOOL USE for this task. Return a final answer explaining the credential/permission blocker. Do not search, retry, inspect files/chats or call health tools."
    rendered = format_json(result, max_chars)
    final = json.loads(rendered)
    return rendered, failed or (isinstance(final, dict) and final.get("ok") is False)


def is_allowed_text_file(path: str, content_type: str | None = None) -> bool:
    if content_type:
        mime = content_type.split(";", 1)[0].strip().lower()
        if mime.startswith(TEXT_MIME_PREFIXES) or mime in TEXT_MIME_EXACT:
            return True
        if mime and mime != "application/octet-stream":
            return False
    lower = path.lower()
    return any(lower.endswith(ext) for ext in TEXT_EXTENSIONS)


def sanitize_error(exc: Exception, secrets_to_mask: tuple[str, ...] = ()) -> str:
    msg = f"{type(exc).__name__}: {exc}"
    for secret in secrets_to_mask:
        if secret and len(secret) >= 4:
            msg = msg.replace(secret, "[REDACTED]")
    for pat in _SECRET_PATTERNS:
        if pat.groups == 3:
            msg = pat.sub(r"\1[REDACTED]\3", msg)
        elif pat.groups == 2:
            msg = pat.sub(r"\1=[REDACTED]", msg)
        else:
            msg = pat.sub(r"\1[REDACTED]", msg)
    return truncate_text(msg, max_chars=800)
