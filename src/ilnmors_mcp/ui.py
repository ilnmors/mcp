"""Hardened public-facing OIDC self-service key management Web UI ASGI app (port 8091)."""

from __future__ import annotations

import collections
import hmac
import importlib.resources
import json
import time
from datetime import datetime, timezone
from typing import Any
from urllib.parse import urlparse

import httpx
from starlette.applications import Starlette
from starlette.middleware.base import BaseHTTPMiddleware
from starlette.requests import Request
from starlette.responses import HTMLResponse, JSONResponse, RedirectResponse, Response
from starlette.routing import Route

from .access_keys import (
    AccessKeyForbidden,
    AccessKeyRecord,
    AccessKeyStore,
    AccessKeyValidationError,
    generate_access_key,
    validate_issue_request,
)
from .catalog import (
    SERVICE_CATALOG,
    configured_user_services,
    test_service_connection,
    validate_credential_payload,
)
from .config import AppConfig
from .crypto import KeyRing, TokenError
from .oidc import OidcClient, OidcError
from .store import CredentialStore

MAX_MUTATION_BODY_BYTES = 16 * 1024

_CSP_HEADER = (
    "default-src 'none'; "
    "script-src 'self'; "
    "style-src 'self'; "
    "img-src 'self' data:; "
    "connect-src 'self'; "
    "form-action 'self'; "
    "frame-ancestors 'none'; "
    "base-uri 'none'"
)

_STATIC_FILES: dict[str, tuple[str, str]] = {
    "app.css": ("text/css; charset=utf-8", "app.css"),
    "app.js": ("application/javascript; charset=utf-8", "app.js"),
    "favicon.svg": ("image/svg+xml", "favicon.svg"),
}

_INDEX_HTML = """<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>ilnmors-mcp</title>
  <link rel="icon" type="image/svg+xml" href="/static/favicon.svg">
  <link rel="stylesheet" href="/static/app.css">
</head>
<body>
  <header class="topbar">
    <div class="topbar-inner">
      <a class="brand" href="/">
        <img class="brand-icon" src="/static/favicon.svg" alt="" width="24" height="24">
        <span class="brand-title">ilnmors-mcp</span>
      </a>
      <div id="user-controls" class="user-controls"></div>
    </div>
  </header>
  <main class="container">
    <section id="banner" class="banner hidden" role="status" aria-live="polite"></section>
    <section id="login-view" class="card login-card hidden">
      <img class="login-icon" src="/static/favicon.svg" alt="" width="48" height="48">
      <h1>ilnmors-mcp</h1>
      <a class="btn btn-primary btn-block" href="/auth/login">Sign in with Authelia</a>
    </section>
    <section id="dashboard-view" class="hidden">
      <div class="dash-head">
        <div class="dash-title-row">
          <h1>API Keys</h1>
          <span id="summary-pill" class="summary-pill"></span>
        </div>
        <div id="domain-tabs" class="domain-tabs" role="tablist" aria-label="Filter by domain"></div>
      </div>
      <section id="access-keys-section" class="domain-section hidden">
        <h2 class="domain-heading">MCP Access Keys</h2>
        <p class="access-keys-hint">
          Bearer keys that MCP clients (agents, OpenWebUI connections) use on the internal
          /mcp endpoints. Personal keys act as you; admins can also issue shared bridge keys.
        </p>
        <div id="access-key-created" class="card hidden"></div>
        <div id="access-keys-list" class="access-key-list"></div>
        <form id="access-key-form" class="card" autocomplete="off"></form>
      </section>
      <div id="services-root" class="services-root"></div>
    </section>
  </main>
  <script src="/static/app.js" defer></script>
</body>
</html>
"""

_AUTH_ERROR_HTML = """<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Sign-in Error — ilnmors-mcp</title>
  <link rel="icon" type="image/svg+xml" href="/static/favicon.svg">
  <link rel="stylesheet" href="/static/app.css">
</head>
<body>
  <main class="container">
    <section class="card login-card">
      <img class="login-icon" src="/static/favicon.svg" alt="" width="48" height="48">
      <h1>Sign-in failed</h1>
      <p class="error-note">Session expired or verification failed.</p>
      <a class="btn btn-primary btn-block" href="/auth/login">Try again</a>
    </section>
  </main>
</body>
</html>
"""


class SlidingWindowRateLimiter:
    """Bounded in-memory sliding-window rate limiter (prevents abuse & memory exhaustion)."""

    def __init__(self, max_requests: int, window_seconds: int, max_keys: int = 4096) -> None:
        self._max_requests = max_requests
        self._window = float(window_seconds)
        self._max_keys = max_keys
        self._buckets: dict[str, collections.deque[float]] = {}

    def allow(self, key: str) -> bool:
        now = time.monotonic()
        cutoff = now - self._window
        if len(self._buckets) >= self._max_keys and key not in self._buckets:
            # Evict expired buckets first; if still full, evict oldest bucket.
            stale = [k for k, dq in self._buckets.items() if not dq or dq[-1] < cutoff]
            for k in stale:
                self._buckets.pop(k, None)
            if len(self._buckets) >= self._max_keys:
                self._buckets.pop(next(iter(self._buckets)), None)

        dq = self._buckets.setdefault(key, collections.deque())
        while dq and dq[0] < cutoff:
            dq.popleft()
        if len(dq) >= self._max_requests:
            return False
        dq.append(now)
        return True


class SecurityHeadersMiddleware(BaseHTTPMiddleware):
    """Apply strict security headers to every Web UI response."""

    async def dispatch(self, request: Request, call_next) -> Response:
        response = await call_next(request)
        response.headers["Content-Security-Policy"] = _CSP_HEADER
        response.headers["X-Content-Type-Options"] = "nosniff"
        response.headers["X-Frame-Options"] = "DENY"
        response.headers["Referrer-Policy"] = "no-referrer"
        response.headers["Permissions-Policy"] = (
            "camera=(), microphone=(), geolocation=(), payment=()"
        )
        if request.url.path.startswith("/static/") or request.url.path == "/favicon.ico":
            response.headers.setdefault("Cache-Control", "public, max-age=300")
        else:
            response.headers["Cache-Control"] = "no-store"
            response.headers["Pragma"] = "no-cache"
        return response


def _is_https_public(cfg: AppConfig) -> bool:
    return bool(cfg.server.public_url and cfg.server.public_url.lower().startswith("https://"))


def _expected_origin(cfg: AppConfig, request: Request) -> str:
    if cfg.server.public_url:
        parsed = urlparse(cfg.server.public_url)
        if parsed.scheme and parsed.netloc:
            return f"{parsed.scheme.lower()}://{parsed.netloc.lower()}"
    return f"{request.url.scheme.lower()}://{request.url.netloc.lower()}"


def _client_ip_key(request: Request) -> str:
    xff = (request.headers.get("x-forwarded-for") or "").strip()
    if xff:
        first = xff.split(",")[0].strip()
        if first:
            return first[:64]
    if request.client and request.client.host:
        return str(request.client.host)[:64]
    return "unknown"


def _load_static_asset(filename: str) -> bytes:
    pkg = importlib.resources.files("ilnmors_mcp").joinpath("static", filename)
    return pkg.read_bytes()


def build_ui_app(
    cfg: AppConfig,
    *,
    store: CredentialStore,
    keyring: KeyRing,
    oidc_client: OidcClient,
    access_key_store: AccessKeyStore | None = None,
    transport: httpx.AsyncBaseTransport | None = None,
) -> Starlette:
    """Build the hardened Web UI ASGI app (mounted on server.ui_port, ZERO /mcp/* routes)."""
    use_secure_cookies = _is_https_public(cfg)
    session_cookie_name = "__Host-mcp_session" if use_secure_cookies else "mcp_session"
    state_cookie_name = "__Host-mcp_oidc" if use_secure_cookies else "mcp_oidc"
    session_ttl = cfg.oidc.session_ttl_seconds

    auth_limiter = SlidingWindowRateLimiter(max_requests=20, window_seconds=60)
    mutate_limiter = SlidingWindowRateLimiter(max_requests=30, window_seconds=60)
    test_limiter = SlidingWindowRateLimiter(max_requests=12, window_seconds=60)

    static_cache: dict[str, tuple[str, bytes]] = {
        name: (ctype, _load_static_asset(fname))
        for name, (ctype, fname) in _STATIC_FILES.items()
    }

    def _get_session(request: Request) -> dict[str, Any] | None:
        raw = request.cookies.get(session_cookie_name)
        if not raw:
            return None
        try:
            data = keyring.verify_token("session", raw)
        except TokenError:
            return None
        email = data.get("email")
        jti = data.get("jti")
        if not isinstance(email, str) or not email or not isinstance(jti, str) or not jti:
            return None
        return data

    def _check_csrf_and_origin(request: Request, session: dict[str, Any]) -> JSONResponse | None:
        expected_origin = _expected_origin(cfg, request)
        origin = (request.headers.get("origin") or "").strip().lower()
        if origin:
            if not hmac.compare_digest(origin, expected_origin):
                return JSONResponse({"error": "invalid origin"}, status_code=403)
        else:
            fetch_site = (request.headers.get("sec-fetch-site") or "").strip().lower()
            if fetch_site and fetch_site != "same-origin":
                return JSONResponse({"error": "cross-site request blocked"}, status_code=403)

        supplied_csrf = request.headers.get("x-csrf-token")
        if not keyring.verify_csrf_token(str(session["jti"]), supplied_csrf):
            return JSONResponse({"error": "invalid csrf token"}, status_code=403)
        return None

    async def _read_json_body(request: Request) -> tuple[dict[str, Any] | None, JSONResponse | None]:
        clen = (request.headers.get("content-length") or "").strip()
        if clen.isdigit() and int(clen) > MAX_MUTATION_BODY_BYTES:
            return None, JSONResponse({"error": "payload too large"}, status_code=413)
        body = await request.body()
        if len(body) > MAX_MUTATION_BODY_BYTES:
            return None, JSONResponse({"error": "payload too large"}, status_code=413)
        if not body.strip():
            return {}, None
        try:
            parsed = json.loads(body.decode("utf-8"))
        except Exception:
            return None, JSONResponse({"error": "invalid json"}, status_code=400)
        if not isinstance(parsed, dict):
            return None, JSONResponse({"error": "json object required"}, status_code=400)
        return parsed, None

    def _clear_cookie(resp: Response, name: str) -> None:
        resp.delete_cookie(
            key=name,
            path="/",
            secure=use_secure_cookies,
            httponly=True,
            samesite="lax",
        )

    async def healthz(_request: Request) -> JSONResponse:
        # Public listener exposes minimal health only (no version, auth mode, or service list).
        return JSONResponse({"status": "ok"})

    async def index(_request: Request) -> HTMLResponse:
        return HTMLResponse(_INDEX_HTML)

    async def favicon(_request: Request) -> Response:
        ctype, content = static_cache["favicon.svg"]
        return Response(content=content, media_type=ctype)

    async def static_asset(request: Request) -> Response:
        name = request.path_params.get("name", "")
        entry = static_cache.get(name)
        if entry is None:
            return Response(status_code=404)
        ctype, content = entry
        return Response(content=content, media_type=ctype)

    async def auth_login(request: Request) -> Response:
        if not auth_limiter.allow(_client_ip_key(request)):
            return JSONResponse({"error": "too many requests"}, status_code=429)
        try:
            auth_url, state_cookie = await oidc_client.start_login()
        except OidcError:
            return HTMLResponse(_AUTH_ERROR_HTML, status_code=502)
        resp = RedirectResponse(url=auth_url, status_code=302)
        resp.set_cookie(
            key=state_cookie_name,
            value=state_cookie,
            max_age=300,
            path="/",
            secure=use_secure_cookies,
            httponly=True,
            samesite="lax",
        )
        return resp

    async def auth_callback(request: Request) -> Response:
        if not auth_limiter.allow(_client_ip_key(request)):
            return JSONResponse({"error": "too many requests"}, status_code=429)

        if request.query_params.get("error"):
            err_resp = HTMLResponse(_AUTH_ERROR_HTML, status_code=400)
            _clear_cookie(err_resp, state_cookie_name)
            return err_resp

        code = (request.query_params.get("code") or "").strip()
        state = (request.query_params.get("state") or "").strip()
        state_cookie = request.cookies.get(state_cookie_name) or ""

        try:
            user = await oidc_client.handle_callback(
                code=code, state=state, state_cookie=state_cookie
            )
        except OidcError:
            err_resp = HTMLResponse(_AUTH_ERROR_HTML, status_code=401)
            _clear_cookie(err_resp, state_cookie_name)
            return err_resp

        session_token = keyring.sign_token(
            "session",
            {
                "email": user.email,
                "name": user.name,
                "groups": list(user.groups),
                "is_admin": user.is_admin,
            },
            ttl_seconds=session_ttl,
        )
        resp = RedirectResponse(url="/", status_code=302)
        _clear_cookie(resp, state_cookie_name)
        resp.set_cookie(
            key=session_cookie_name,
            value=session_token,
            max_age=session_ttl,
            path="/",
            secure=use_secure_cookies,
            httponly=True,
            samesite="lax",
        )
        return resp

    async def auth_logout(request: Request) -> JSONResponse:
        session = _get_session(request)
        if session is None:
            resp = JSONResponse({"ok": True})
            _clear_cookie(resp, session_cookie_name)
            return resp
        err = _check_csrf_and_origin(request, session)
        if err is not None:
            return err
        resp = JSONResponse({"ok": True})
        _clear_cookie(resp, session_cookie_name)
        return resp

    async def api_me(request: Request) -> JSONResponse:
        session = _get_session(request)
        if session is None:
            return JSONResponse({"authenticated": False}, status_code=401)
        return JSONResponse(
            {
                "authenticated": True,
                "email": session["email"],
                "name": session.get("name") or session["email"],
                "is_admin": bool(session.get("is_admin", False)),
                "access_keys_enabled": access_key_store is not None,
                "csrf_token": keyring.csrf_token_for(str(session["jti"])),
            }
        )

    async def api_list_keys(request: Request) -> JSONResponse:
        session = _get_session(request)
        if session is None:
            return JSONResponse({"error": "unauthorized"}, status_code=401)
        email = str(session["email"])
        is_admin = bool(session.get("is_admin", False))
        saved = await store.list_configured(email)
        items = [
            spec.to_public_dict(
                configured=spec.name in saved,
                updated_at=saved.get(spec.name),
            )
            for spec in configured_user_services(cfg, is_admin=is_admin)
        ]
        return JSONResponse({"services": items})

    def _resolve_target_service(
        service_name: str, *, is_admin: bool
    ) -> tuple[str | None, JSONResponse | None]:
        name = service_name.strip().lower()
        spec = SERVICE_CATALOG.get(name)
        if spec is None or not cfg.service_cfg(name).get("base_url"):
            return None, JSONResponse({"error": "unknown service"}, status_code=404)
        if spec.admin_only and not is_admin:
            return None, JSONResponse({"error": "forbidden"}, status_code=403)
        return name, None

    async def api_put_key(request: Request) -> JSONResponse:
        session = _get_session(request)
        if session is None:
            return JSONResponse({"error": "unauthorized"}, status_code=401)
        err = _check_csrf_and_origin(request, session)
        if err is not None:
            return err
        email = str(session["email"])
        is_admin = bool(session.get("is_admin", False))
        if not mutate_limiter.allow(email):
            return JSONResponse({"error": "too many requests"}, status_code=429)

        service, svc_err = _resolve_target_service(
            request.path_params.get("service", ""), is_admin=is_admin
        )
        if svc_err is not None or service is None:
            return svc_err or JSONResponse({"error": "unknown service"}, status_code=404)

        body, body_err = await _read_json_body(request)
        if body_err is not None or body is None:
            return body_err or JSONResponse({"error": "invalid json"}, status_code=400)

        try:
            cleaned = validate_credential_payload(service, body)
        except ValueError as exc:
            return JSONResponse({"error": str(exc)}, status_code=400)

        updated_at = await store.upsert(email, service, cleaned)
        return JSONResponse(
            {
                "service": service,
                "configured": True,
                "updated_at": updated_at,
            }
        )

    async def api_delete_key(request: Request) -> JSONResponse:
        session = _get_session(request)
        if session is None:
            return JSONResponse({"error": "unauthorized"}, status_code=401)
        err = _check_csrf_and_origin(request, session)
        if err is not None:
            return err
        email = str(session["email"])
        is_admin = bool(session.get("is_admin", False))
        if not mutate_limiter.allow(email):
            return JSONResponse({"error": "too many requests"}, status_code=429)

        service, svc_err = _resolve_target_service(
            request.path_params.get("service", ""), is_admin=is_admin
        )
        if svc_err is not None or service is None:
            return svc_err or JSONResponse({"error": "unknown service"}, status_code=404)

        deleted = await store.delete(email, service)
        return JSONResponse(
            {
                "service": service,
                "configured": False,
                "deleted": deleted,
            }
        )

    async def api_test_key(request: Request) -> JSONResponse:
        session = _get_session(request)
        if session is None:
            return JSONResponse({"error": "unauthorized"}, status_code=401)
        err = _check_csrf_and_origin(request, session)
        if err is not None:
            return err
        email = str(session["email"])
        is_admin = bool(session.get("is_admin", False))
        if not test_limiter.allow(email):
            return JSONResponse({"error": "too many requests"}, status_code=429)

        service, svc_err = _resolve_target_service(
            request.path_params.get("service", ""), is_admin=is_admin
        )
        if svc_err is not None or service is None:
            return svc_err or JSONResponse({"error": "unknown service"}, status_code=404)

        body, body_err = await _read_json_body(request)
        if body_err is not None or body is None:
            return body_err or JSONResponse({"error": "invalid json"}, status_code=400)

        if body:
            try:
                creds = validate_credential_payload(service, body)
            except ValueError as exc:
                return JSONResponse({"error": str(exc)}, status_code=400)
        else:
            stored = await store.get(email, service)
            if not stored:
                return JSONResponse(
                    {"ok": False, "status": "not_configured", "http_status": None},
                    status_code=400,
                )
            creds = stored

        result = await test_service_connection(cfg, service, creds, transport=transport)
        return JSONResponse(result)

    # --- Issued MCP API access keys (Bearer for MCP clients) ---

    def _require_access_key_store(request: Request, session: dict[str, Any] | None):
        if session is None:
            return JSONResponse({"error": "unauthorized"}, status_code=401)
        if access_key_store is None:
            return JSONResponse({"error": "access keys are not enabled"}, status_code=404)
        return None

    async def api_list_access_keys(request: Request) -> JSONResponse:
        session = _get_session(request)
        guard = _require_access_key_store(request, session)
        if guard is not None:
            return guard
        email = str(session["email"])  # type: ignore[index]
        records = await access_key_store.list_for_owner(email)  # type: ignore[union-attr]
        return JSONResponse(
            {"access_keys": [record.to_public_dict() for record in records]}
        )

    async def api_create_access_key(request: Request) -> JSONResponse:
        session = _get_session(request)
        guard = _require_access_key_store(request, session)
        if guard is not None:
            return guard
        err = _check_csrf_and_origin(request, session)  # type: ignore[arg-type]
        if err is not None:
            return err
        email = str(session["email"])  # type: ignore[index]
        is_admin = bool(session.get("is_admin", False))  # type: ignore[union-attr]
        if not mutate_limiter.allow(email):
            return JSONResponse({"error": "too many requests"}, status_code=429)

        body, body_err = await _read_json_body(request)
        if body_err is not None or body is None:
            return body_err or JSONResponse({"error": "invalid json"}, status_code=400)

        # Owner and role are derived from the validated OIDC session only; the
        # request payload may never choose them.
        supported = {"name", "kind", "domains", "scopes", "expires_at"}
        unknown = sorted(set(body.keys()) - supported)
        if unknown:
            return JSONResponse(
                {"error": f"Unsupported field(s): {', '.join(unknown)}"}, status_code=400
            )

        try:
            spec = validate_issue_request(
                name=body.get("name"),
                kind=body.get("kind"),
                domains=body.get("domains"),
                scopes=body.get("scopes"),
                expires_at=body.get("expires_at"),
                is_admin=is_admin,
            )
        except AccessKeyForbidden as exc:
            return JSONResponse({"error": str(exc)}, status_code=403)
        except (AccessKeyValidationError, ValueError) as exc:
            return JSONResponse({"error": str(exc)}, status_code=400)

        presented, key_id, prefix, digest = generate_access_key()
        record = AccessKeyRecord(
            key_id=key_id,
            prefix=prefix,
            key_digest=digest,
            name=spec.name,
            owner=email,
            role="admin" if is_admin else "user",
            kind=spec.kind,
            domains=spec.domains,
            scopes=spec.scopes,
            created_at=datetime.now(timezone.utc),
            expires_at=spec.expires_at,
        )
        await access_key_store.create(record)  # type: ignore[union-attr]
        return JSONResponse(
            {
                "created": True,
                # The raw key is returned exactly once and never stored or listed again.
                "key": presented,
                "access_key": record.to_public_dict(),
            },
            status_code=201,
        )

    async def api_revoke_access_key(request: Request) -> JSONResponse:
        session = _get_session(request)
        guard = _require_access_key_store(request, session)
        if guard is not None:
            return guard
        err = _check_csrf_and_origin(request, session)  # type: ignore[arg-type]
        if err is not None:
            return err
        email = str(session["email"])  # type: ignore[index]
        is_admin = bool(session.get("is_admin", False))  # type: ignore[union-attr]
        if not mutate_limiter.allow(email):
            return JSONResponse({"error": "too many requests"}, status_code=429)

        key_id = str(request.path_params.get("key_id", "")).strip()
        record = await access_key_store.get(key_id)  # type: ignore[union-attr]
        if record is None or (record.owner != email and not is_admin):
            # 404 for both unknown and foreign keys (no existence probing).
            return JSONResponse({"error": "unknown key"}, status_code=404)
        changed = await access_key_store.revoke(key_id)  # type: ignore[union-attr]
        return JSONResponse(
            {"revoked": changed, "already_revoked": record.revoked_at is not None, "key_id": key_id}
        )

    app = Starlette(
        routes=[
            Route("/healthz", healthz, methods=["GET"]),
            Route("/", index, methods=["GET"]),
            Route("/favicon.ico", favicon, methods=["GET"]),
            Route("/static/{name}", static_asset, methods=["GET"]),
            Route("/auth/login", auth_login, methods=["GET"]),
            Route("/auth/oidc/callback", auth_callback, methods=["GET"]),
            Route("/auth/logout", auth_logout, methods=["POST"]),
            Route("/api/me", api_me, methods=["GET"]),
            Route("/api/keys", api_list_keys, methods=["GET"]),
            Route("/api/keys/{service}", api_put_key, methods=["PUT"]),
            Route("/api/keys/{service}", api_delete_key, methods=["DELETE"]),
            Route("/api/keys/{service}/test", api_test_key, methods=["POST"]),
            Route("/api/access-keys", api_list_access_keys, methods=["GET"]),
            Route("/api/access-keys", api_create_access_key, methods=["POST"]),
            Route("/api/access-keys/{key_id}", api_revoke_access_key, methods=["DELETE"]),
        ]
    )
    app.add_middleware(SecurityHeadersMiddleware)
    return app
