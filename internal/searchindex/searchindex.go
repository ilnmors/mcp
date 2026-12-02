// Package searchindex implements the deterministic service/object/action
// vocabulary used by tools_search.
//
// Queries and tool names are reduced to lowercase tokens, English plurals and
// actions are folded to canonical forms, and Korean service/action words map to
// the same canonical tokens as their English equivalents (카네오 → kaneo,
// 칸반 → kaneo, 작업 → task, 검색 → search, ...).
package searchindex

import (
	"sort"
	"strings"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/usage"
)

// aliases folds plurals, service names and Korean words to canonical tokens.
var aliases = map[string]string{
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
	// Stage-3 resources and actions (English plurals, Korean words).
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

// stop words never contribute a search term.
var stop = reqctx.NewStringSet("tool", "tools", "도구", "기능", "전체", "모든", "지원", "and", "or", "the")

// verbs documents the action vocabulary; tokenisation already folds them.
var verbs = reqctx.NewStringSet("create", "update", "delete", "get", "list", "search", "edit")

var oxicloudUploadTools = reqctx.NewStringSet(
	"oxicloud_file_bytes_create", "oxicloud_file_text_create",
	"oxicloud_file_bytes_update", "oxicloud_file_text_update",
	"oxicloud_file_transfer_info_get",
)

var oxicloudDownloadTools = reqctx.NewStringSet(
	"oxicloud_file_bytes_read", "oxicloud_file_text_read",
	"oxicloud_file_transfer_info_get", "forgejo_file_get",
)

// serviceVocabulary returns the known service names as a set.
func serviceVocabulary() reqctx.StringSet {
	services := make(reqctx.StringSet, len(usage.ServiceDomains))
	for service := range usage.ServiceDomains {
		services[service] = struct{}{}
	}
	return services
}

// Words tokenises text into canonical tokens: lowercase latin/digit runs and
// Hangul runs, aliases folded and stop words dropped.
func Words(text string) reqctx.StringSet {
	out := reqctx.NewStringSet()
	var current strings.Builder
	kind := byte(0)

	flush := func() {
		if current.Len() == 0 {
			return
		}
		token := current.String()
		current.Reset()
		if stop.Has(token) {
			return
		}
		if canonical, ok := aliases[token]; ok {
			token = canonical
		}
		out[token] = struct{}{}
	}

	for _, r := range strings.ToLower(text) {
		var next byte
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			next = 'l'
		case r >= 0xAC00 && r <= 0xD7A3:
			next = 'h'
		}
		if next == 0 {
			flush()
			kind = 0
			continue
		}
		if kind != 0 && kind != next {
			flush()
		}
		kind = next
		current.WriteRune(r)
	}
	flush()
	return out
}

// QueryServices returns the known services named in query, in ascending order.
func QueryServices(query string) []string {
	return Words(query).Intersect(serviceVocabulary()).Sorted()
}

// Description is the derived presentation metadata attached to a tool row.
type Description struct {
	DisplayName string `json:"display_name"`
	Access      string `json:"access"`
	CallVia     string `json:"call_via"`
}

// DescribeName derives presentation metadata from a tool name and its
// read-only hint.
func DescribeName(name string, readOnly bool) Description {
	access := catalog.AccessWrite
	if readOnly {
		access = catalog.AccessRead
	}
	via := catalog.ReadToolName
	if access == catalog.AccessWrite {
		via = catalog.WriteToolName
	}
	if name == catalog.HealthToolName {
		via = catalog.HealthToolName
	}
	display := strings.ReplaceAll(name, "_", " ")
	if readOnly {
		display += " [read]"
	} else {
		display += " [write]"
	}
	return Description{DisplayName: display, Access: access, CallVia: via}
}

// Describe derives presentation metadata for tool.
func Describe(tool catalog.ToolDef) Description {
	return DescribeName(tool.Name, tool.ReadOnly)
}

// ResolveName returns the exact tool name matching name case-insensitively.
func ResolveName(name string, tools []catalog.ToolDef) (string, bool) {
	folded := strings.ToLower(strings.TrimSpace(name))
	for _, tool := range tools {
		if strings.ToLower(tool.Name) == folded {
			return tool.Name, true
		}
	}
	return "", false
}

// Search returns the tools matching query, sorted by name.
//
// An exact tool name resolves to that single tool. Otherwise the query is
// split into service and object/action terms; services narrow the candidate
// set and terms must all be present in a tool's indexed name and description.
func Search(tools []catalog.ToolDef, query string) []catalog.ToolDef {
	if name, ok := ResolveName(query, tools); ok {
		for _, tool := range tools {
			if tool.Name == name {
				return []catalog.ToolDef{tool}
			}
		}
	}

	words := Words(query)
	services := words.Intersect(serviceVocabulary())
	terms := words.Difference(services)
	if terms.Has(catalog.AccessWrite) && (strings.Contains(query, "도구") || strings.Contains(query, "tools")) {
		terms = terms.Difference(reqctx.NewStringSet("list"))
	}
	requestedAccess := terms.Intersect(reqctx.NewStringSet(catalog.AccessRead, catalog.AccessWrite))

	matches := make([]catalog.ToolDef, 0, len(tools))
	for _, tool := range tools {
		if services.Len() > 0 && !services.Has(tool.ServiceName()) {
			continue
		}
		access := tool.Access()
		if requestedAccess.Len() == 1 && !requestedAccess.Has(access) {
			continue
		}
		indexed := Words(tool.Name + " " + tool.Description)
		if requestedAccess.Len() == 2 {
			indexed.Add(catalog.AccessRead, catalog.AccessWrite)
		} else {
			indexed.Add(access)
		}
		if oxicloudUploadTools.Has(tool.Name) {
			indexed.Add("upload", "file")
		}
		if tool.Name == "forgejo_release_transfer_info_get" {
			indexed.Add("attachment", "upload", "file")
		}
		if oxicloudDownloadTools.Has(tool.Name) {
			indexed.Add("download", "file")
		}
		if indexed.ContainsAll(terms) {
			matches = append(matches, tool)
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].Name < matches[j].Name })
	return matches
}
