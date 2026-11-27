"""Unit tests for config loading, secret redaction, DAV parsers, and per-user isolation."""

from __future__ import annotations

from pathlib import Path

import pytest

from ilnmors_mcp.config import AppConfig, ServerConfig, load_config, resolve_secret
from ilnmors_mcp.context import (
    PermissionDeniedError,
    RequestUser,
    require_admin,
    require_user_email,
    reset_current_user,
    set_current_user,
)
from ilnmors_mcp.limits import is_allowed_text_file, sanitize_error, truncate_text
from ilnmors_mcp.services.oxicloud import (
    _safe_rel_path,
    parse_ics_events,
    parse_propfind_entries,
    parse_vcards,
)


def test_secret_resolution_file_and_env(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    sec = tmp_path / "tok.secret"
    sec.write_text("  super-secret-value \n", encoding="utf-8")
    monkeypatch.setenv("TEST_API_TOKEN", "env-secret-123")

    assert resolve_secret({"token_file": str(sec)}, "token") == "super-secret-value"
    assert resolve_secret({"token": "${TEST_API_TOKEN}"}, "token") == "env-secret-123"
    assert resolve_secret({"token": "   "}, "token") is None


def test_config_user_isolation_never_falls_back(tmp_path: Path) -> None:
    cfg_file = tmp_path / "config.yaml"
    cfg_file.write_text(
        """
server:
  port: 8099
users:
  il@example.internal:
    linkding:
      token: "il-secret-token"
services:
  linkding:
    base_url: "http://linkding.local"
""",
        encoding="utf-8",
    )
    cfg = load_config(cfg_file)
    assert cfg.server.port == 8099
    assert cfg.user_service_cfg("IL@example.internal", "linkding") == {"token": "il-secret-token"}
    assert cfg.user_service_cfg("family@example.internal", "linkding") is None
    assert cfg.user_service_cfg(None, "linkding") is None


def test_context_guards() -> None:
    tok = set_current_user(RequestUser(email="family@example.internal", role="user"))
    try:
        assert require_user_email() == "family@example.internal"
        with pytest.raises(PermissionDeniedError):
            require_admin()
    finally:
        reset_current_user(tok)

    tok_admin = set_current_user(RequestUser(email="il@example.internal", role="admin"))
    try:
        assert require_admin().is_admin
    finally:
        reset_current_user(tok_admin)

    tok_anon = set_current_user(RequestUser())
    try:
        with pytest.raises(PermissionDeniedError):
            require_user_email(require_header=True)
    finally:
        reset_current_user(tok_anon)


def test_limits_truncation_text_guard_and_redaction() -> None:
    out = truncate_text("a" * 500, max_chars=120)
    assert len(out) <= 120
    assert "[truncated: 500 chars total" in out

    assert is_allowed_text_file("notes/todo.md")
    assert is_allowed_text_file("data/export.json", "application/json; charset=utf-8")
    assert not is_allowed_text_file("photos/vacation.jpg")
    assert not is_allowed_text_file("archive.zip", "application/zip")
    assert not is_allowed_text_file("notes/trick.md", "application/pdf")

    err = RuntimeError("GET https://db?token=abc123 Authorization: Bearer mysecret postgres://u:pw99@infra/db")
    cleaned = sanitize_error(err, ("mysecret",))
    assert "mysecret" not in cleaned
    assert "abc123" not in cleaned
    assert "pw99" not in cleaned


def test_oxicloud_parsers_and_path_guard() -> None:
    ics = (
        "BEGIN:VCALENDAR\r\n"
        "BEGIN:VEVENT\r\n"
        "SUMMARY:Dentist\r\n"
        " Appointment\r\n"
        "DTSTART:20261128T090000Z\r\n"
        "DTEND:20261128T100000Z\r\n"
        "LOCATION:Seoul\r\n"
        "END:VEVENT\r\n"
        "END:VCALENDAR\r\n"
    )
    events = parse_ics_events(ics)
    assert len(events) == 1
    assert events[0]["summary"] == "DentistAppointment"
    assert events[0]["location"] == "Seoul"

    vcf = "BEGIN:VCARD\nFN:Jane Doe\nEMAIL:jane@example.com\nTEL:010-1234-5678\nEND:VCARD\n"
    cards = parse_vcards(vcf)
    assert cards[0]["name"] == "Jane Doe"
    assert cards[0]["emails"] == ["jane@example.com"]

    xml = """<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:">
  <d:response>
    <d:href>/webdav/notes/</d:href>
    <d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype><d:displayname>notes</d:displayname></d:prop></d:propstat>
  </d:response>
  <d:response>
    <d:href>/webdav/notes/hello.md</d:href>
    <d:propstat><d:prop><d:resourcetype/><d:getcontentlength>42</d:getcontentlength><d:getcontenttype>text/markdown</d:getcontenttype></d:prop></d:propstat>
  </d:response>
</d:multistatus>"""
    entries = parse_propfind_entries(xml)
    assert len(entries) == 2
    assert entries[0]["is_dir"] is True
    assert entries[1]["name"] == "hello.md"
    assert entries[1]["size"] == 42

    assert _safe_rel_path("/notes/hello.md") == "notes/hello.md"
    assert _safe_rel_path("../../etc/passwd") == "etc/passwd"


def test_check_config_summary_never_leaks_secrets(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    from ilnmors_mcp.server import main as cli_main

    sec = tmp_path / "outline.secret"
    sec.write_text("ultra-secret-outline-tok\n", encoding="utf-8")
    cfg_file = tmp_path / "config.yaml"
    cfg_file.write_text(
        f"""
server:
  host: "127.0.0.1"
  port: 8090
  auth_token: "ultra-secret-bearer"
  require_user_header: false
  default_user: "il@example.internal"
users:
  il@example.internal:
    outline:
      token_file: "{sec}"
services:
  outline:
    base_url: "https://outline.example.internal"
""",
        encoding="utf-8",
    )
    cli_main(["--config", str(cfg_file), "--check-config"])
    out = capsys.readouterr().out
    assert "ultra-secret-outline-tok" not in out
    assert "ultra-secret-bearer" not in out
    assert '"outline"' in out
    assert '"il@example.internal"' in out
    assert '"bearer_auth_enabled": true' in out
