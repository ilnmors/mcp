"""Deterministic service/object/action vocabulary; existing tool IDs stay stable."""
import re

from .usage import SERVICE_DOMAINS

_ALIASES = {
    "files": "file", "bytes": "byte", "binary": "byte", "transactions": "transaction", "accounts": "account",
    "recipes": "recipe", "projects": "project", "tasks": "task", "workspaces": "workspace",
    "contacts": "contact", "calendars": "calendar", "collections": "collection", "documents": "document",
    "chapters": "chapter", "pages": "page", "books": "book", "bookmarks": "bookmark", "albums": "album",
    "assets": "asset", "repositories": "repo", "repository": "repo", "repos": "repo", "issues": "issue",
    "comments": "comment", "statuses": "status", "entries": "entry", "tags": "tag",
    "add": "create", "edit": "update", "remove": "delete", "find": "search",
    "kanoe": "kaneo", "kanban": "kaneo", "todo": "kaneo", "카네오": "kaneo", "칸반": "kaneo",
    "옥시클라우드": "oxicloud", "oxi": "oxicloud", "슈어": "sure", "마스토돈": "mastodon",
    "포지조": "forgejo", "포지오": "forgejo", "북스택": "bookstack", "링크딩": "linkding",
    "이믹": "immich", "이뮈치": "immich", "탄두르": "tandoor", "아웃라인": "outline",
    "프로메테우스": "prometheus", "로키": "loki", "파일": "file", "바이너리": "byte",
    "업로드": "upload", "다운로드": "download", "쓰기": "write", "읽기": "read",
    "생성": "create", "추가": "create", "작성": "create", "등록": "create", "수정": "update",
    "삭제": "delete", "검색": "search", "조회": "read", "목록": "list", "글": "status",
    "게시글": "status", "거래": "transaction", "계좌": "account", "프로젝트": "project",
    "작업": "task", "할일": "task", "레시피": "recipe", "식단": "mealplan", "장보기": "shopping",
    "문서": "document", "북마크": "bookmark", "저장소": "repo", "이슈": "issue",
}
_STOP = {"tool", "tools", "도구", "기능", "전체", "모든", "지원", "and", "or", "the"}
_VERBS = {"create", "update", "delete", "get", "list", "search", "edit"}


def _words(text):
    return {_ALIASES.get(w, w) for w in re.findall(r"[a-z0-9]+|[가-힣]+", text.casefold()) if w not in _STOP}


def query_services(query):
    return _words(query) & SERVICE_DOMAINS.keys()


def _canonical(name):
    parts = name.split("_")
    if len(parts) > 2 and parts[1] in _VERBS:
        return "_".join([parts[0], *parts[2:], parts[1]])
    return name


def describe(tool):
    read = bool(tool.annotations and tool.annotations.readOnlyHint is True)
    canonical = _canonical(tool.name)
    return {"display_name": canonical.replace("_", " ") + (" [read]" if read else " [write]"),
            "canonical_name": canonical, "aliases": [canonical] if canonical != tool.name else [],
            "access": "read" if read else "write",
            "call_via": "mcp_health_check" if tool.name == "mcp_health_check" else "service_read" if read else "service_write"}


def resolve_name(name, tools):
    exact = next((t.name for t in tools if t.name == name), None)
    if exact:
        return exact
    matches = [t.name for t in tools if _canonical(t.name) == name]
    return matches[0] if len(matches) == 1 else None


def search(tools, query):
    exact = resolve_name(query.strip().casefold(), tools)
    if exact:
        return [t for t in tools if t.name == exact]
    words = _words(query)
    services = words & SERVICE_DOMAINS.keys()
    terms = words - services
    if "write" in terms and ("도구" in query or "tools" in query):
        terms.discard("list")
    matches = []
    for tool in tools:
        if services and tool.name.split("_", 1)[0] not in services:
            continue
        access = "read" if tool.annotations and tool.annotations.readOnlyHint is True else "write"
        requested_access = terms & {"read", "write"}
        if len(requested_access) == 1 and access not in requested_access:
            continue
        indexed = _words(tool.name + " " + (tool.description or ""))
        indexed.update(("read", "write") if len(requested_access) == 2 else (access,))
        if tool.name.startswith("oxicloud_file_create_") or tool.name.startswith("oxicloud_file_update_") or tool.name == "oxicloud_file_transfer_info":
            indexed.update(("upload", "file"))
        if tool.name.startswith("oxicloud_files_read_") or tool.name in ("oxicloud_file_transfer_info", "forgejo_file_get"):
            indexed.update(("download", "file"))
        if terms <= indexed:
            matches.append(tool)
    return sorted(matches, key=lambda t: t.name)
