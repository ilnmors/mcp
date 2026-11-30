"""Per-request user identity context and authorization guards."""

from __future__ import annotations

from contextvars import ContextVar
from dataclasses import dataclass

FULL_SCOPES = frozenset({"read", "write"})
FULL_DOMAINS = frozenset({"pim", "knowledge", "home", "ops"})


@dataclass(frozen=True)
class RequestUser:
    email: str | None = None
    name: str | None = None
    role: str = "user"
    user_id: str | None = None
    # Read/write scopes carried by the credential that produced this identity.
    # Defaults to full scopes so legacy shared-token and header-based callers
    # keep their existing behavior; issued access keys narrow them.
    scopes: frozenset[str] = FULL_SCOPES
    domains: frozenset[str] = FULL_DOMAINS
    # How the identity was established: "legacy" (shared token / headers),
    # "api-key-personal" or "api-key-bridge".
    auth_via: str = "legacy"

    @property
    def is_admin(self) -> bool:
        return self.role.strip().lower() in ("admin", "admins")


_CURRENT_USER: ContextVar[RequestUser] = ContextVar(
    "ilnmors_mcp_current_user", default=RequestUser()
)


def get_current_user() -> RequestUser:
    return _CURRENT_USER.get()


def set_current_user(user: RequestUser):
    return _CURRENT_USER.set(user)


def reset_current_user(token) -> None:
    _CURRENT_USER.reset(token)


class PermissionDeniedError(PermissionError):
    """Raised when the current user lacks access to a service or tool."""


def require_user_email(require_header: bool = True) -> str:
    user = get_current_user()
    if user.email:
        return user.email.strip().lower()
    if require_header:
        raise PermissionDeniedError(
            "User identity header (X-OpenWebUI-User-Email) is missing; "
            "refusing access to personal service data."
        )
    raise PermissionDeniedError("No user email configured for this request.")


def require_admin() -> RequestUser:
    user = get_current_user()
    if not user.is_admin:
        raise PermissionDeniedError(
            "Admin role (X-OpenWebUI-User-Role: admin) is required for /mcp/ops tools."
        )
    return user
