"""Deterministic service/object/action vocabulary for tool search."""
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
    # Stage-3 resources and actions (English plurals, Korean words).
    "pulls": "pull", "pr": "pull", "prs": "pull", "풀리퀘스트": "pull", "풀리퀘": "pull", "병합": "merge", "머지": "merge",
    "reviews": "review", "리뷰": "review", "승인": "approve", "labels": "label", "라벨": "label", "레이블": "label", "꼬리표": "label",
    "milestones": "milestone", "마일스톤": "milestone", "releases": "release", "릴리스": "release", "릴리즈": "release",
    "logs": "log", "로그": "log", "첨부": "attachment", "첨부파일": "attachment", "attachments": "attachment",
    "이동": "move", "댓글": "comment", "코멘트": "comment", "답글": "reply", "공유": "share", "shares": "share",
    "템플릿": "template", "templates": "template", "리비전": "revision", "revisions": "revision", "버전": "revision", "이력": "revision",
    "책장": "shelf", "서가": "shelf", "shelves": "shelf", "bookshelf": "shelf", "미디어": "media", "알림": "notification",
    "notifications": "notification", "팔로우": "follow", "언팔로우": "unfollow", "번들": "bundle", "bundles": "bundle",
    "휴지통": "trash", "복원": "restore", "복구": "restore", "내보내기": "export", "exports": "export", "가져오기": "import",
    "임포트": "import", "imports": "import", "이체": "transfer", "transfers": "transfer", "이미지": "image", "images": "image",
    "썸네일": "thumbnail", "thumbnails": "thumbnail", "사진": "asset", "자산": "asset", "스냅샷": "asset", "원본": "original",
    "인물": "person", "people": "person", "persons": "person", "링크": "link", "ocr": "ocr", "텍스트": "text",
    "리더": "readur", "포제요": "forgejo", "이미치": "immich", "알림지우기": "notification", "만들기": "create", "만들다": "create", "붙이기": "assign", "떼기": "remove",
}
_STOP = {"tool", "tools", "도구", "기능", "전체", "모든", "지원", "and", "or", "the"}
_VERBS = {"create", "update", "delete", "get", "list", "search", "edit"}


_OXCLOUD_UPLOAD_TOOLS = frozenset({"oxicloud_file_bytes_create", "oxicloud_file_text_create",
                                   "oxicloud_file_bytes_update", "oxicloud_file_text_update",
                                   "oxicloud_file_transfer_info_get"})
_OXCLOUD_DOWNLOAD_TOOLS = frozenset({"oxicloud_file_bytes_read", "oxicloud_file_text_read",
                                     "oxicloud_file_transfer_info_get", "forgejo_file_get"})


def _words(text):
    return {_ALIASES.get(w, w) for w in re.findall(r"[a-z0-9]+|[가-힣]+", text.casefold()) if w not in _STOP}


def query_services(query):
    return _words(query) & SERVICE_DOMAINS.keys()


def describe(tool):
    read = bool(tool.annotations and tool.annotations.readOnlyHint is True)
    return {"display_name": tool.name.replace("_", " ") + (" [read]" if read else " [write]"),
            "access": "read" if read else "write",
            "call_via": "mcp_health_check" if tool.name == "mcp_health_check" else "service_read" if read else "service_write"}


def resolve_name(name, tools):
    return next((t.name for t in tools if t.name == name), None)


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
        if tool.name in _OXCLOUD_UPLOAD_TOOLS:
            indexed.update(("upload", "file"))
        if tool.name == "forgejo_release_transfer_info_get":
            indexed.update(("attachment", "upload", "file"))
        if tool.name in _OXCLOUD_DOWNLOAD_TOOLS:
            indexed.update(("download", "file"))
        if terms <= indexed:
            matches.append(tool)
    return sorted(matches, key=lambda t: t.name)
