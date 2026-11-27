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
    rendered = json.dumps(data, ensure_ascii=False, indent=2, default=str)
    return truncate_text(rendered, max_chars=max_chars)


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
