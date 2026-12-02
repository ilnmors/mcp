package services

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/limits"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
)

const (
	bookstackMaxName        = 255
	bookstackMaxDescription = 1_900
	bookstackMaxContent     = 200_000
	bookstackMaxTags        = 20
	bookstackMaxTagLen      = 128
	bookstackMaxSlug        = 255
	bookstackMaxURL         = 2_048
	bookstackMaxLimit       = 50
	bookstackMaxOffset      = 1_000_000
	bookstackMaxTreePages   = 500
	bookstackMaxImageName   = 180
	bookstackMaxLink        = 2_000
)

const (
	bookstackImageTransferMaxBytes      = 32 * 1024 * 1024
	bookstackAttachmentTransferMaxBytes = 64 * 1024 * 1024
)

var bookstackImageContentTypes = []string{"image/jpeg", "image/png", "image/gif", "image/webp", "image/avif"}

var (
	bookstackExportEntities    = map[string]string{"book": "books", "chapter": "chapters", "page": "pages"}
	bookstackExportOrder       = []string{"markdown", "plaintext", "html", "pdf", "zip"}
	bookstackExportTextFormats = []string{"markdown", "plaintext"}
	bookstackTagPattern        = regexp.MustCompile(`<[^>]+>`)
	bookstackNewlinePattern    = regexp.MustCompile(`\n{3,}`)
)

// BookstackEnabled reports whether the service and at least one credential are
// configured.
func BookstackEnabled(cfg *config.AppConfig, credStore store.CredentialStore) bool {
	return ServiceBaseURL(cfg, "bookstack") != "" &&
		HasAnyUserFor(cfg, credStore, "bookstack", "token_id", "token_secret")
}

type bookstackAdapter struct {
	cfg      *config.AppConfig
	creds    store.CredentialStore
	client   *http.Client
	base     string
	maxChars int
}

type bookstackTokens struct {
	ID     string
	Secret string
}

func (a *bookstackAdapter) tokens(ctx context.Context) (bookstackTokens, error) {
	creds, err := ResolveUserCreds(ctx, a.cfg, a.creds, "bookstack")
	if err != nil {
		return bookstackTokens{}, err
	}
	token := bookstackTokens{ID: CredValue(creds, "token_id"), Secret: CredValue(creds, "token_secret")}
	if token.ID == "" || token.Secret == "" {
		email, _ := RequireUserEmail(ctx, a.cfg)
		return bookstackTokens{}, &reqctx.PermissionDeniedError{Detail: fmt.Sprintf("BookStack is not configured for user %s.", email)}
	}
	return token, nil
}

func (a *bookstackAdapter) do(ctx context.Context, token bookstackTokens, method, path string, query url.Values, body any, noRedirect bool) (*HTTPResponse, error) {
	headers := http.Header{}
	headers.Set("Authorization", "Token "+token.ID+":"+token.Secret)
	return DoRequest(ctx, a.cfg, a.client, RequestOptions{
		Method:     method,
		BaseURL:    a.base,
		Path:       path,
		Query:      query,
		Headers:    headers,
		JSONBody:   body,
		NoRedirect: noRedirect,
	})
}

func (a *bookstackAdapter) getJSON(ctx context.Context, token bookstackTokens, path string, query url.Values, noRedirect bool) (any, error) {
	response, err := a.do(ctx, token, http.MethodGet, path, query, nil, noRedirect)
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	return response.JSON()
}

func (a *bookstackAdapter) writeJSON(ctx context.Context, token bookstackTokens, method, path string, body any) (any, error) {
	response, err := a.do(ctx, token, method, path, nil, body, true)
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	return response.JSON()
}

// ---------------------------------------------------------------------------
// Validation helpers
// ---------------------------------------------------------------------------

func bookstackCleanID(value int, label string) (int, error) {
	if value <= 0 {
		return 0, NewValueError("%s must be a positive integer.", label)
	}
	return value, nil
}

func bookstackCleanName(value, label string) (string, error) {
	cleaned := strings.TrimSpace(value)
	if cleaned == "" {
		return "", NewValueError("%s is required.", label)
	}
	if RuneLen(cleaned) > bookstackMaxName {
		return "", NewValueError("%s exceeds %d characters.", label, bookstackMaxName)
	}
	return cleaned, nil
}

func bookstackCleanText(value, label string, limit int) (string, error) {
	if RuneLen(value) > limit {
		return "", NewValueError("%s exceeds %d characters.", label, limit)
	}
	return value, nil
}

func bookstackParseTags(tags []string) ([]any, error) {
	if len(tags) > bookstackMaxTags {
		return nil, NewValueError("At most %d tags are allowed.", bookstackMaxTags)
	}
	parsed := make([]any, 0, len(tags))
	for _, raw := range tags {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		name, value, _ := strings.Cut(item, "=")
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, NewValueError("Tag names must not be empty.")
		}
		if RuneLen(name) > bookstackMaxTagLen || RuneLen(value) > bookstackMaxTagLen {
			return nil, NewValueError("Tag names and values must be at most %d characters.", bookstackMaxTagLen)
		}
		parsed = append(parsed, map[string]any{"name": name, "value": strings.TrimSpace(value)})
	}
	return parsed, nil
}

func bookstackContentField(content, format string) (map[string]any, error) {
	mode := strings.ToLower(strings.TrimSpace(format))
	if mode != "markdown" && mode != "html" {
		return nil, NewValueError("format must be 'markdown' or 'html'.")
	}
	cleaned, err := bookstackCleanText(content, "content", bookstackMaxContent)
	if err != nil {
		return nil, err
	}
	return map[string]any{mode: cleaned}, nil
}

func bookstackCleanInt(value int, label string, minimum, maximum int) (int, error) {
	if value < minimum || value > maximum {
		return 0, NewValueError("%s must be between %d and %d.", label, minimum, maximum)
	}
	return value, nil
}

func bookstackCleanSlug(value, label string) (string, error) {
	cleaned := strings.TrimSpace(value)
	if cleaned == "" {
		return "", NewValueError("%s is required.", label)
	}
	if RuneLen(cleaned) > bookstackMaxSlug {
		return "", NewValueError("%s exceeds %d characters.", label, bookstackMaxSlug)
	}
	if cleaned == "." || cleaned == ".." {
		return "", NewValueError("%s contains unsupported characters.", label)
	}
	for _, char := range cleaned {
		if char < 32 || unicode.IsSpace(char) || strings.ContainsRune("/\\?#", char) {
			return "", NewValueError("%s contains unsupported characters.", label)
		}
	}
	return cleaned, nil
}

type bookstackOrigin struct {
	Scheme string
	Host   string
	Port   int
}

func bookstackOriginOf(parts *url.URL) (bookstackOrigin, error) {
	origin := bookstackOrigin{
		Scheme: strings.ToLower(parts.Scheme),
		Host:   strings.ToLower(parts.Hostname()),
		Port:   80,
	}
	if origin.Scheme == "https" {
		origin.Port = 443
	}
	if raw := parts.Port(); raw != "" {
		port, err := strconv.Atoi(raw)
		if err != nil {
			return bookstackOrigin{}, NewValueError("url has an invalid port.")
		}
		origin.Port = port
	}
	return origin, nil
}

func bookstackUnquotePath(value string) string {
	decoded, err := url.PathUnescape(value)
	if err != nil {
		return value
	}
	return decoded
}

func bookstackParsePageURL(value, baseURL string) (string, string, error) {
	raw := strings.TrimSpace(value)
	if raw == "" {
		return "", "", NewValueError("url is required.")
	}
	if RuneLen(raw) > bookstackMaxURL {
		return "", "", NewValueError("url exceeds %d characters.", bookstackMaxURL)
	}
	parts, err := url.Parse(raw)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "invalid port") {
			return "", "", NewValueError("url has an invalid port.")
		}
		return "", "", NewValueError("url must start with http:// or https://.")
	}
	scheme := strings.ToLower(parts.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "", NewValueError("url must start with http:// or https://.")
	}
	if parts.User != nil {
		return "", "", NewValueError("url must not contain credentials.")
	}
	origin, err := bookstackOriginOf(parts)
	if err != nil {
		return "", "", err
	}
	baseParts, err := url.Parse(baseURL)
	if err != nil {
		return "", "", NewValueError("url must be on the configured BookStack origin.")
	}
	baseOrigin, err := bookstackOriginOf(baseParts)
	if err != nil || origin != baseOrigin {
		return "", "", NewValueError("url must be on the configured BookStack origin.")
	}
	basePath := strings.TrimRight(bookstackUnquotePath(baseParts.Path), "/")
	path := bookstackUnquotePath(parts.Path)
	if basePath != "" {
		if path != basePath && !strings.HasPrefix(path, basePath+"/") {
			return "", "", NewValueError("url must be under the configured BookStack base path.")
		}
		path = strings.TrimPrefix(path, basePath)
	}
	segments := make([]string, 0, 4)
	for _, segment := range strings.Split(path, "/") {
		if segment != "" {
			segments = append(segments, segment)
		}
	}
	if len(segments) != 4 || segments[0] != "books" || segments[2] != "page" {
		return "", "", NewValueError("url must look like /books/{book-slug}/page/{page-slug}.")
	}
	bookSlug, err := bookstackCleanSlug(segments[1], "book slug")
	if err != nil {
		return "", "", err
	}
	pageSlug, err := bookstackCleanSlug(segments[3], "page slug")
	if err != nil {
		return "", "", err
	}
	return bookSlug, pageSlug, nil
}

func bookstackListingMeta(body any, offset int) ([]any, any, any, any, error) {
	object, ok := ObjectValue(body)
	if !ok {
		return nil, nil, nil, nil, NewValueError("unexpected BookStack list response shape")
	}
	data, ok := ArrayValue(object["data"])
	if !ok {
		return nil, nil, nil, nil, NewValueError("unexpected BookStack list response shape")
	}
	var total any
	var totalValue int64
	if parsed, ok := IntegralValue(object["total"]); ok {
		total = parsed
		totalValue = parsed
	}
	var hasMore any
	var nextOffset any
	if total != nil {
		more := int64(offset+len(data)) < totalValue
		hasMore = more
		if more {
			nextOffset = offset + len(data)
		}
	}
	return data, total, hasMore, nextOffset, nil
}

func bookstackCleanExportFormat(value string, textOnly bool) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(value))
	allowed := bookstackExportTextFormats
	if !textOnly {
		allowed = bookstackExportOrder
	}
	for _, candidate := range allowed {
		if mode == candidate {
			return mode, nil
		}
	}
	return "", NewValueError("format must be one of: %s.", strings.Join(allowed, ", "))
}

// ---------------------------------------------------------------------------
// Response shaping helpers
// ---------------------------------------------------------------------------

func bookstackPageText(page map[string]any) string {
	text := ""
	if markdown, ok := ValueString(page["markdown"]); ok && markdown != "" {
		text = markdown
	} else {
		raw, ok := ValueString(page["html"])
		if !ok && page["html"] != nil {
			raw = PyString(page["html"])
		}
		text = html.UnescapeString(bookstackTagPattern.ReplaceAllString(raw, " "))
	}
	text = bookstackNewlinePattern.ReplaceAllString(text, "\n\n")
	return strings.TrimSpace(text)
}

func bookstackPageTreeEntry(page map[string]any) map[string]any {
	return map[string]any{
		"id":   page["id"],
		"name": page["name"],
		"slug": page["slug"],
		"url":  page["url"],
	}
}

func bookstackBookSummary(book map[string]any) map[string]any {
	return map[string]any{
		"id":          book["id"],
		"name":        book["name"],
		"slug":        book["slug"],
		"description": book["description"],
		"updated_at":  book["updated_at"],
	}
}

func bookstackChapterSummary(chapter map[string]any) map[string]any {
	return map[string]any{
		"id":          chapter["id"],
		"book_id":     chapter["book_id"],
		"name":        chapter["name"],
		"slug":        chapter["slug"],
		"description": chapter["description"],
		"priority":    chapter["priority"],
		"updated_at":  chapter["updated_at"],
	}
}

func bookstackPageSummary(page map[string]any) map[string]any {
	return map[string]any{
		"id":         page["id"],
		"book_id":    page["book_id"],
		"chapter_id": page["chapter_id"],
		"name":       page["name"],
		"slug":       page["slug"],
		"priority":   page["priority"],
		"draft":      page["draft"],
		"updated_at": page["updated_at"],
	}
}

func bookstackImageSummary(image map[string]any) map[string]any {
	return map[string]any{
		"id":          image["id"],
		"name":        image["name"],
		"url":         image["url"],
		"type":        image["type"],
		"uploaded_to": image["uploaded_to"],
		"updated_at":  image["updated_at"],
	}
}

func bookstackAttachmentSummary(attachment map[string]any) map[string]any {
	return map[string]any{
		"id":          attachment["id"],
		"name":        attachment["name"],
		"extension":   attachment["extension"],
		"uploaded_to": attachment["uploaded_to"],
		"external":    attachment["external"],
		"updated_at":  attachment["updated_at"],
	}
}

func bookstackShelfSummary(shelf map[string]any) map[string]any {
	return map[string]any{
		"id":          shelf["id"],
		"name":        shelf["name"],
		"slug":        shelf["slug"],
		"description": shelf["description"],
		"updated_at":  shelf["updated_at"],
	}
}

func bookstackIntList(args map[string]any, name, label string) ([]any, bool, error) {
	value, ok := ArgPresent(args, name)
	if !ok {
		return nil, false, nil
	}
	array, ok := ArrayValue(value)
	if !ok {
		return nil, true, NewValueError("%s must be a list of integers.", name)
	}
	cleaned := make([]any, 0, len(array))
	for _, item := range array {
		number, ok := IntValue(item)
		if !ok {
			return nil, true, NewValueError("%s must be a positive integer.", label)
		}
		cleanedID, err := bookstackCleanID(number, label)
		if err != nil {
			return nil, true, err
		}
		cleaned = append(cleaned, cleanedID)
	}
	return cleaned, true, nil
}

// ---------------------------------------------------------------------------
// Read tools
// ---------------------------------------------------------------------------

func (a *bookstackAdapter) search(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	query, err := StringArg(args, "query", "")
	if err != nil {
		return nil, err
	}
	count, err := IntArg(args, "count", 10)
	if err != nil {
		return nil, err
	}
	page, err := IntArg(args, "page", 1)
	if err != nil {
		return nil, err
	}
	pageCount, err := bookstackCleanInt(count, "count", 1, 25)
	if err != nil {
		return nil, err
	}
	pageNumber, err := bookstackCleanInt(page, "page", 1, bookstackMaxOffset)
	if err != nil {
		return nil, err
	}
	params := url.Values{"query": {query}, "count": {strconv.Itoa(pageCount)}}
	if pageNumber > 1 {
		params.Set("page", strconv.Itoa(pageNumber))
	}
	body, err := a.getJSON(ctx, token, "/api/search", params, false)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack search response shape")
	}
	data, ok := ArrayValue(object["data"])
	if !ok {
		return nil, NewValueError("unexpected BookStack search response shape")
	}
	items := make([]any, 0, len(data))
	for _, raw := range data {
		entry, ok := ObjectValue(raw)
		if !ok {
			continue
		}
		var preview any
		if previewHTML, ok := ObjectValue(entry["preview_html"]); ok {
			preview = previewHTML["content"]
		}
		items = append(items, map[string]any{
			"id":      entry["id"],
			"type":    entry["type"],
			"name":    entry["name"],
			"url":     entry["url"],
			"preview": preview,
		})
	}
	var total any
	var totalValue int64
	if parsed, ok := IntegralValue(object["total"]); ok {
		total = parsed
		totalValue = parsed
	}
	var hasMore any
	var nextPage any
	if total != nil {
		seenBefore := (pageNumber - 1) * pageCount
		more := int64(seenBefore+len(items)) < totalValue
		hasMore = more
		if more {
			nextPage = pageNumber + 1
		}
	}
	return FormatJSON(map[string]any{
		"query":     query,
		"count":     len(items),
		"total":     total,
		"has_more":  hasMore,
		"next_page": nextPage,
		"results":   items,
	}, a.maxChars), nil
}

func (a *bookstackAdapter) pageGet(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "page_id", 0)
	if err != nil {
		return nil, err
	}
	pageID, err := bookstackCleanID(rawID, "page_id")
	if err != nil {
		return nil, err
	}
	body, err := a.getJSON(ctx, token, "/api/pages/"+strconv.Itoa(pageID), nil, false)
	if err != nil {
		return nil, err
	}
	page, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack page response shape")
	}
	return FormatJSON(map[string]any{
		"id":         page["id"],
		"name":       page["name"],
		"updated_at": page["updated_at"],
		"content":    limits.TruncateText(bookstackPageText(page), a.maxChars-500),
	}, a.maxChars), nil
}

func (a *bookstackAdapter) pagesFind(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	slug, err := StringArg(args, "slug", "")
	if err != nil {
		return nil, err
	}
	rawURL, err := StringArg(args, "url", "")
	if err != nil {
		return nil, err
	}
	bookID, err := IntArg(args, "book_id", 0)
	if err != nil {
		return nil, err
	}
	hasSlug := strings.TrimSpace(slug) != ""
	hasURL := strings.TrimSpace(rawURL) != ""
	if hasSlug == hasURL {
		return nil, NewValueError("Provide exactly one of slug or url.")
	}
	if hasURL && bookID != 0 {
		return nil, NewValueError("book_id cannot be combined with url.")
	}
	var pageSlug, bookSlug string
	if hasURL {
		bookSlug, pageSlug, err = bookstackParsePageURL(rawURL, a.base)
		if err != nil {
			return nil, err
		}
	} else {
		pageSlug, err = bookstackCleanSlug(slug, "slug")
		if err != nil {
			return nil, err
		}
	}
	params := url.Values{"filter[slug]": {pageSlug}, "count": {"2"}}
	var resolvedBookID any
	if bookID != 0 {
		cleaned, err := bookstackCleanID(bookID, "book_id")
		if err != nil {
			return nil, err
		}
		resolvedBookID = cleaned
		params.Set("filter[book_id]", strconv.Itoa(cleaned))
	}
	if bookSlug != "" {
		bookBody, err := a.getJSON(ctx, token, "/api/books", url.Values{"filter[slug]": {bookSlug}, "count": {"2"}}, true)
		if err != nil {
			return nil, err
		}
		books, _, _, _, err := bookstackListingMeta(bookBody, 0)
		if err != nil {
			return nil, err
		}
		if len(books) == 0 {
			return FormatJSON(map[string]any{
				"found":     false,
				"reason":    "no visible book with that slug",
				"book_slug": bookSlug,
				"page_slug": pageSlug,
			}, a.maxChars), nil
		}
		if len(books) > 1 {
			return FormatJSON(map[string]any{
				"found":     false,
				"ambiguous": true,
				"reason":    "multiple books share that slug",
				"book_slug": bookSlug,
			}, a.maxChars), nil
		}
		first, _ := ObjectValue(books[0])
		number, ok := IntValue(first["id"])
		if !ok {
			return nil, NewValueError("book_id must be a positive integer.")
		}
		cleaned, err := bookstackCleanID(number, "book_id")
		if err != nil {
			return nil, err
		}
		resolvedBookID = cleaned
		params.Set("filter[book_id]", strconv.Itoa(cleaned))
	}
	pageBody, err := a.getJSON(ctx, token, "/api/pages", params, true)
	if err != nil {
		return nil, err
	}
	pages, _, _, _, err := bookstackListingMeta(pageBody, 0)
	if err != nil {
		return nil, err
	}
	if len(pages) == 0 {
		return FormatJSON(map[string]any{
			"found":     false,
			"reason":    "no visible page with that slug",
			"book_id":   resolvedBookID,
			"page_slug": pageSlug,
		}, a.maxChars), nil
	}
	if len(pages) > 1 {
		matches := make([]any, 0, 2)
		for _, raw := range pages {
			if len(matches) >= 2 {
				break
			}
			if entry, ok := ObjectValue(raw); ok {
				matches = append(matches, bookstackPageSummary(entry))
			}
		}
		return FormatJSON(map[string]any{
			"found":     false,
			"ambiguous": true,
			"reason":    "multiple pages share that slug; pass book_id",
			"matches":   matches,
		}, a.maxChars), nil
	}
	first, _ := ObjectValue(pages[0])
	number, ok := IntValue(first["id"])
	if !ok {
		return nil, NewValueError("page_id must be a positive integer.")
	}
	pageID, err := bookstackCleanID(number, "page_id")
	if err != nil {
		return nil, err
	}
	detailBody, err := a.getJSON(ctx, token, "/api/pages/"+strconv.Itoa(pageID), nil, true)
	if err != nil {
		return nil, err
	}
	page, ok := ObjectValue(detailBody)
	if !ok {
		return nil, NewValueError("unexpected BookStack page response shape")
	}
	return FormatJSON(map[string]any{
		"found":      true,
		"id":         page["id"],
		"name":       page["name"],
		"slug":       page["slug"],
		"book_id":    page["book_id"],
		"chapter_id": page["chapter_id"],
		"updated_at": page["updated_at"],
		"content":    limits.TruncateText(bookstackPageText(page), a.maxChars-500),
	}, a.maxChars), nil
}

func (a *bookstackAdapter) bookTree(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "book_id", 0)
	if err != nil {
		return nil, err
	}
	bookID, err := bookstackCleanID(rawID, "book_id")
	if err != nil {
		return nil, err
	}
	rawPages, err := IntArg(args, "max_pages", 100)
	if err != nil {
		return nil, err
	}
	budget, err := bookstackCleanInt(rawPages, "max_pages", 1, bookstackMaxTreePages)
	if err != nil {
		return nil, err
	}
	body, err := a.getJSON(ctx, token, "/api/books/"+strconv.Itoa(bookID), nil, false)
	if err != nil {
		return nil, err
	}
	book, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack book response shape")
	}
	contents, ok := ArrayValue(book["contents"])
	if !ok {
		return nil, NewValueError("unexpected BookStack book response shape")
	}
	remaining := budget
	totalPages := 0
	returnedPages := 0
	chapters := make([]any, 0)
	loosePages := make([]any, 0)
	for _, raw := range contents {
		item, ok := ObjectValue(raw)
		if !ok {
			continue
		}
		if kind, _ := ValueString(item["type"]); kind == "chapter" {
			pages, _ := ArrayValue(item["pages"])
			totalPages += len(pages)
			shown := make([]any, 0, len(pages))
			for _, rawPage := range pages {
				page, ok := ObjectValue(rawPage)
				if !ok || remaining <= 0 {
					continue
				}
				shown = append(shown, bookstackPageTreeEntry(page))
				remaining--
				returnedPages++
			}
			chapters = append(chapters, map[string]any{
				"id":            item["id"],
				"name":          item["name"],
				"slug":          item["slug"],
				"url":           item["url"],
				"page_count":    len(pages),
				"pages":         shown,
				"pages_omitted": len(pages) - len(shown),
			})
			continue
		}
		totalPages++
		if remaining > 0 {
			loosePages = append(loosePages, bookstackPageTreeEntry(item))
			remaining--
			returnedPages++
		}
	}
	hasMore := totalPages > returnedPages
	return FormatJSON(map[string]any{
		"book":           bookstackBookSummary(book),
		"chapter_count":  len(chapters),
		"total_pages":    totalPages,
		"returned_pages": returnedPages,
		"has_more":       hasMore,
		"truncated":      hasMore,
		"chapters":       chapters,
		"pages":          loosePages,
	}, a.maxChars), nil
}

func (a *bookstackAdapter) booksList(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawCount, err := IntArg(args, "count", 25)
	if err != nil {
		return nil, err
	}
	rawOffset, err := IntArg(args, "offset", 0)
	if err != nil {
		return nil, err
	}
	limit, err := bookstackCleanInt(rawCount, "count", 1, bookstackMaxLimit)
	if err != nil {
		return nil, err
	}
	offset, err := bookstackCleanInt(rawOffset, "offset", 0, bookstackMaxOffset)
	if err != nil {
		return nil, err
	}
	params := url.Values{"count": {strconv.Itoa(limit)}}
	if offset != 0 {
		params.Set("offset", strconv.Itoa(offset))
	}
	body, err := a.getJSON(ctx, token, "/api/books", params, false)
	if err != nil {
		return nil, err
	}
	data, total, hasMore, nextOffset, err := bookstackListingMeta(body, offset)
	if err != nil {
		return nil, err
	}
	books := make([]any, 0, len(data))
	for _, raw := range data {
		if book, ok := ObjectValue(raw); ok {
			books = append(books, bookstackBookSummary(book))
		}
	}
	return FormatJSON(map[string]any{
		"count":       len(books),
		"total":       total,
		"has_more":    hasMore,
		"next_offset": nextOffset,
		"books":       books,
	}, a.maxChars), nil
}

func (a *bookstackAdapter) bookGet(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "book_id", 0)
	if err != nil {
		return nil, err
	}
	bookID, err := bookstackCleanID(rawID, "book_id")
	if err != nil {
		return nil, err
	}
	body, err := a.getJSON(ctx, token, "/api/books/"+strconv.Itoa(bookID), nil, false)
	if err != nil {
		return nil, err
	}
	book, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack book response shape")
	}
	contents := make([]any, 0)
	items, _ := ArrayValue(book["contents"])
	for index, raw := range items {
		if index >= 50 {
			break
		}
		item, ok := ObjectValue(raw)
		if !ok {
			continue
		}
		entry := map[string]any{
			"type": item["type"],
			"id":   item["id"],
			"name": item["name"],
			"slug": item["slug"],
		}
		if kind, _ := ValueString(item["type"]); kind == "chapter" {
			pages := make([]any, 0)
			chapterPages, _ := ArrayValue(item["pages"])
			for pageIndex, rawPage := range chapterPages {
				if pageIndex >= 50 {
					break
				}
				page, ok := ObjectValue(rawPage)
				if !ok {
					continue
				}
				pages = append(pages, map[string]any{"id": page["id"], "name": page["name"], "slug": page["slug"]})
			}
			entry["pages"] = pages
		}
		contents = append(contents, entry)
	}
	return FormatJSON(map[string]any{"book": bookstackBookSummary(book), "contents": contents}, a.maxChars), nil
}

func (a *bookstackAdapter) chaptersList(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawCount, err := IntArg(args, "count", 25)
	if err != nil {
		return nil, err
	}
	rawOffset, err := IntArg(args, "offset", 0)
	if err != nil {
		return nil, err
	}
	bookID, err := IntArg(args, "book_id", 0)
	if err != nil {
		return nil, err
	}
	limit, err := bookstackCleanInt(rawCount, "count", 1, bookstackMaxLimit)
	if err != nil {
		return nil, err
	}
	offset, err := bookstackCleanInt(rawOffset, "offset", 0, bookstackMaxOffset)
	if err != nil {
		return nil, err
	}
	params := url.Values{"count": {strconv.Itoa(limit)}}
	if bookID != 0 {
		cleaned, err := bookstackCleanID(bookID, "book_id")
		if err != nil {
			return nil, err
		}
		params.Set("filter[book_id]", strconv.Itoa(cleaned))
	}
	if offset != 0 {
		params.Set("offset", strconv.Itoa(offset))
	}
	body, err := a.getJSON(ctx, token, "/api/chapters", params, false)
	if err != nil {
		return nil, err
	}
	data, total, hasMore, nextOffset, err := bookstackListingMeta(body, offset)
	if err != nil {
		return nil, err
	}
	chapters := make([]any, 0, len(data))
	for _, raw := range data {
		if chapter, ok := ObjectValue(raw); ok {
			chapters = append(chapters, bookstackChapterSummary(chapter))
		}
	}
	return FormatJSON(map[string]any{
		"count":       len(chapters),
		"total":       total,
		"has_more":    hasMore,
		"next_offset": nextOffset,
		"chapters":    chapters,
	}, a.maxChars), nil
}

func (a *bookstackAdapter) chapterGet(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "chapter_id", 0)
	if err != nil {
		return nil, err
	}
	chapterID, err := bookstackCleanID(rawID, "chapter_id")
	if err != nil {
		return nil, err
	}
	body, err := a.getJSON(ctx, token, "/api/chapters/"+strconv.Itoa(chapterID), nil, false)
	if err != nil {
		return nil, err
	}
	chapter, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack chapter response shape")
	}
	chapterPages, _ := ArrayValue(chapter["pages"])
	pages := make([]any, 0)
	for index, raw := range chapterPages {
		if index >= 50 {
			break
		}
		page, ok := ObjectValue(raw)
		if !ok {
			continue
		}
		pages = append(pages, map[string]any{"id": page["id"], "name": page["name"], "slug": page["slug"]})
	}
	return FormatJSON(map[string]any{
		"chapter":    bookstackChapterSummary(chapter),
		"page_count": len(chapterPages),
		"pages":      pages,
	}, a.maxChars), nil
}

func (a *bookstackAdapter) pagesList(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawCount, err := IntArg(args, "count", 25)
	if err != nil {
		return nil, err
	}
	rawOffset, err := IntArg(args, "offset", 0)
	if err != nil {
		return nil, err
	}
	bookID, err := IntArg(args, "book_id", 0)
	if err != nil {
		return nil, err
	}
	chapterID, err := IntArg(args, "chapter_id", 0)
	if err != nil {
		return nil, err
	}
	limit, err := bookstackCleanInt(rawCount, "count", 1, bookstackMaxLimit)
	if err != nil {
		return nil, err
	}
	offset, err := bookstackCleanInt(rawOffset, "offset", 0, bookstackMaxOffset)
	if err != nil {
		return nil, err
	}
	params := url.Values{"count": {strconv.Itoa(limit)}}
	if bookID != 0 {
		cleaned, err := bookstackCleanID(bookID, "book_id")
		if err != nil {
			return nil, err
		}
		params.Set("filter[book_id]", strconv.Itoa(cleaned))
	}
	if chapterID != 0 {
		cleaned, err := bookstackCleanID(chapterID, "chapter_id")
		if err != nil {
			return nil, err
		}
		params.Set("filter[chapter_id]", strconv.Itoa(cleaned))
	}
	if offset != 0 {
		params.Set("offset", strconv.Itoa(offset))
	}
	body, err := a.getJSON(ctx, token, "/api/pages", params, false)
	if err != nil {
		return nil, err
	}
	data, total, hasMore, nextOffset, err := bookstackListingMeta(body, offset)
	if err != nil {
		return nil, err
	}
	pages := make([]any, 0, len(data))
	for _, raw := range data {
		if page, ok := ObjectValue(raw); ok {
			pages = append(pages, bookstackPageSummary(page))
		}
	}
	return FormatJSON(map[string]any{
		"count":       len(pages),
		"total":       total,
		"has_more":    hasMore,
		"next_offset": nextOffset,
		"pages":       pages,
	}, a.maxChars), nil
}

// ---------------------------------------------------------------------------
// Write tools: books, chapters, pages
// ---------------------------------------------------------------------------

func (a *bookstackAdapter) bookCreate(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawName, err := StringArg(args, "name", "")
	if err != nil {
		return nil, err
	}
	description, err := StringArg(args, "description", "")
	if err != nil {
		return nil, err
	}
	tags, hasTags, err := StringSliceArg(args, "tags")
	if err != nil {
		return nil, err
	}
	name, err := bookstackCleanName(rawName, "name")
	if err != nil {
		return nil, err
	}
	payload := map[string]any{"name": name}
	if description != "" {
		cleaned, err := bookstackCleanText(description, "description", bookstackMaxDescription)
		if err != nil {
			return nil, err
		}
		payload["description"] = cleaned
	}
	if hasTags && len(tags) > 0 {
		parsed, err := bookstackParseTags(tags)
		if err != nil {
			return nil, err
		}
		payload["tags"] = parsed
	}
	body, err := a.writeJSON(ctx, token, http.MethodPost, "/api/books", payload)
	if err != nil {
		return nil, err
	}
	book, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack book response shape")
	}
	return FormatJSON(map[string]any{"created": true, "book": bookstackBookSummary(book)}, a.maxChars), nil
}

func (a *bookstackAdapter) bookUpdate(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "book_id", 0)
	if err != nil {
		return nil, err
	}
	bookID, err := bookstackCleanID(rawID, "book_id")
	if err != nil {
		return nil, err
	}
	payload := map[string]any{}
	if value, ok := ArgPresent(args, "name"); ok {
		if _, ok := ValueString(value); !ok {
			return nil, NewValueError("name must be a string.")
		}
		cleaned, err := bookstackCleanName(value.(string), "name")
		if err != nil {
			return nil, err
		}
		payload["name"] = cleaned
	}
	if value, ok := ArgPresent(args, "description"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("description must be a string.")
		}
		cleaned, err := bookstackCleanText(text, "description", bookstackMaxDescription)
		if err != nil {
			return nil, err
		}
		payload["description"] = cleaned
	}
	if tags, hasTags, err := StringSliceArg(args, "tags"); err != nil {
		return nil, err
	} else if hasTags {
		parsed, err := bookstackParseTags(tags)
		if err != nil {
			return nil, err
		}
		payload["tags"] = parsed
	}
	if len(payload) == 0 {
		return nil, NewValueError("Provide at least one field to update.")
	}
	body, err := a.writeJSON(ctx, token, http.MethodPut, "/api/books/"+strconv.Itoa(bookID), payload)
	if err != nil {
		return nil, err
	}
	book, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack book response shape")
	}
	return FormatJSON(map[string]any{"updated": true, "book": bookstackBookSummary(book)}, a.maxChars), nil
}

func (a *bookstackAdapter) bookDelete(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "book_id", 0)
	if err != nil {
		return nil, err
	}
	bookID, err := bookstackCleanID(rawID, "book_id")
	if err != nil {
		return nil, err
	}
	response, err := a.do(ctx, token, http.MethodDelete, "/api/books/"+strconv.Itoa(bookID), nil, nil, true)
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"deleted": true, "id": bookID}, a.maxChars), nil
}

func (a *bookstackAdapter) chapterCreate(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawBookID, err := IntArg(args, "book_id", 0)
	if err != nil {
		return nil, err
	}
	bookID, err := bookstackCleanID(rawBookID, "book_id")
	if err != nil {
		return nil, err
	}
	rawName, err := StringArg(args, "name", "")
	if err != nil {
		return nil, err
	}
	name, err := bookstackCleanName(rawName, "name")
	if err != nil {
		return nil, err
	}
	description, err := StringArg(args, "description", "")
	if err != nil {
		return nil, err
	}
	priority, hasPriority, err := IntArgPresent(args, "priority")
	if err != nil {
		return nil, err
	}
	tags, hasTags, err := StringSliceArg(args, "tags")
	if err != nil {
		return nil, err
	}
	payload := map[string]any{"book_id": bookID, "name": name}
	if description != "" {
		cleaned, err := bookstackCleanText(description, "description", bookstackMaxDescription)
		if err != nil {
			return nil, err
		}
		payload["description"] = cleaned
	}
	if hasPriority {
		payload["priority"] = priority
	}
	if hasTags && len(tags) > 0 {
		parsed, err := bookstackParseTags(tags)
		if err != nil {
			return nil, err
		}
		payload["tags"] = parsed
	}
	body, err := a.writeJSON(ctx, token, http.MethodPost, "/api/chapters", payload)
	if err != nil {
		return nil, err
	}
	chapter, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack chapter response shape")
	}
	return FormatJSON(map[string]any{"created": true, "chapter": bookstackChapterSummary(chapter)}, a.maxChars), nil
}

func (a *bookstackAdapter) chapterUpdate(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "chapter_id", 0)
	if err != nil {
		return nil, err
	}
	chapterID, err := bookstackCleanID(rawID, "chapter_id")
	if err != nil {
		return nil, err
	}
	payload := map[string]any{}
	if value, ok := ArgPresent(args, "book_id"); ok {
		number, ok := IntValue(value)
		if !ok {
			return nil, NewValueError("book_id must be an integer.")
		}
		cleaned, err := bookstackCleanID(number, "book_id")
		if err != nil {
			return nil, err
		}
		payload["book_id"] = cleaned
	}
	if value, ok := ArgPresent(args, "name"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("name must be a string.")
		}
		cleaned, err := bookstackCleanName(text, "name")
		if err != nil {
			return nil, err
		}
		payload["name"] = cleaned
	}
	if value, ok := ArgPresent(args, "description"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("description must be a string.")
		}
		cleaned, err := bookstackCleanText(text, "description", bookstackMaxDescription)
		if err != nil {
			return nil, err
		}
		payload["description"] = cleaned
	}
	if priority, hasPriority, err := IntArgPresent(args, "priority"); err != nil {
		return nil, err
	} else if hasPriority {
		payload["priority"] = priority
	}
	if tags, hasTags, err := StringSliceArg(args, "tags"); err != nil {
		return nil, err
	} else if hasTags {
		parsed, err := bookstackParseTags(tags)
		if err != nil {
			return nil, err
		}
		payload["tags"] = parsed
	}
	if len(payload) == 0 {
		return nil, NewValueError("Provide at least one field to update.")
	}
	body, err := a.writeJSON(ctx, token, http.MethodPut, "/api/chapters/"+strconv.Itoa(chapterID), payload)
	if err != nil {
		return nil, err
	}
	chapter, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack chapter response shape")
	}
	return FormatJSON(map[string]any{"updated": true, "chapter": bookstackChapterSummary(chapter)}, a.maxChars), nil
}

func (a *bookstackAdapter) chapterDelete(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "chapter_id", 0)
	if err != nil {
		return nil, err
	}
	chapterID, err := bookstackCleanID(rawID, "chapter_id")
	if err != nil {
		return nil, err
	}
	response, err := a.do(ctx, token, http.MethodDelete, "/api/chapters/"+strconv.Itoa(chapterID), nil, nil, true)
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"deleted": true, "id": chapterID}, a.maxChars), nil
}

func (a *bookstackAdapter) pageCreate(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawName, err := StringArg(args, "name", "")
	if err != nil {
		return nil, err
	}
	name, err := bookstackCleanName(rawName, "name")
	if err != nil {
		return nil, err
	}
	content, err := StringArg(args, "content", "")
	if err != nil {
		return nil, err
	}
	format, err := StringArg(args, "format", "markdown")
	if err != nil {
		return nil, err
	}
	payload := map[string]any{"name": name}
	fields, err := bookstackContentField(content, format)
	if err != nil {
		return nil, err
	}
	for key, value := range fields {
		payload[key] = value
	}
	bookID, err := IntArg(args, "book_id", 0)
	if err != nil {
		return nil, err
	}
	chapterID, err := IntArg(args, "chapter_id", 0)
	if err != nil {
		return nil, err
	}
	if chapterID != 0 && bookID != 0 {
		return nil, NewValueError("Provide book_id or chapter_id, not both.")
	}
	if chapterID != 0 {
		cleaned, err := bookstackCleanID(chapterID, "chapter_id")
		if err != nil {
			return nil, err
		}
		payload["chapter_id"] = cleaned
	} else if bookID != 0 {
		cleaned, err := bookstackCleanID(bookID, "book_id")
		if err != nil {
			return nil, err
		}
		payload["book_id"] = cleaned
	} else {
		return nil, NewValueError("Provide book_id or chapter_id.")
	}
	if priority, hasPriority, err := IntArgPresent(args, "priority"); err != nil {
		return nil, err
	} else if hasPriority {
		payload["priority"] = priority
	}
	if tags, hasTags, err := StringSliceArg(args, "tags"); err != nil {
		return nil, err
	} else if hasTags && len(tags) > 0 {
		parsed, err := bookstackParseTags(tags)
		if err != nil {
			return nil, err
		}
		payload["tags"] = parsed
	}
	body, err := a.writeJSON(ctx, token, http.MethodPost, "/api/pages", payload)
	if err != nil {
		return nil, err
	}
	page, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack page response shape")
	}
	return FormatJSON(map[string]any{"created": true, "page": bookstackPageSummary(page)}, a.maxChars), nil
}

func (a *bookstackAdapter) pageUpdate(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "page_id", 0)
	if err != nil {
		return nil, err
	}
	pageID, err := bookstackCleanID(rawID, "page_id")
	if err != nil {
		return nil, err
	}
	payload := map[string]any{}
	if value, ok := ArgPresent(args, "name"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("name must be a string.")
		}
		cleaned, err := bookstackCleanName(text, "name")
		if err != nil {
			return nil, err
		}
		payload["name"] = cleaned
	}
	if value, ok := ArgPresent(args, "content"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("content must be a string.")
		}
		format, err := StringArg(args, "format", "markdown")
		if err != nil {
			return nil, err
		}
		fields, err := bookstackContentField(text, format)
		if err != nil {
			return nil, err
		}
		for key, item := range fields {
			payload[key] = item
		}
	}
	rawBookID, hasBookID, err := IntArgPresent(args, "book_id")
	if err != nil {
		return nil, err
	}
	rawChapterID, hasChapterID, err := IntArgPresent(args, "chapter_id")
	if err != nil {
		return nil, err
	}
	if hasBookID && hasChapterID {
		return nil, NewValueError("Provide book_id or chapter_id, not both.")
	}
	if hasBookID {
		cleaned, err := bookstackCleanID(rawBookID, "book_id")
		if err != nil {
			return nil, err
		}
		payload["book_id"] = cleaned
	}
	if hasChapterID {
		cleaned, err := bookstackCleanID(rawChapterID, "chapter_id")
		if err != nil {
			return nil, err
		}
		payload["chapter_id"] = cleaned
	}
	if priority, hasPriority, err := IntArgPresent(args, "priority"); err != nil {
		return nil, err
	} else if hasPriority {
		payload["priority"] = priority
	}
	if tags, hasTags, err := StringSliceArg(args, "tags"); err != nil {
		return nil, err
	} else if hasTags {
		parsed, err := bookstackParseTags(tags)
		if err != nil {
			return nil, err
		}
		payload["tags"] = parsed
	}
	if len(payload) == 0 {
		return nil, NewValueError("Provide at least one field to update.")
	}
	body, err := a.writeJSON(ctx, token, http.MethodPut, "/api/pages/"+strconv.Itoa(pageID), payload)
	if err != nil {
		return nil, err
	}
	page, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack page response shape")
	}
	return FormatJSON(map[string]any{"updated": true, "page": bookstackPageSummary(page)}, a.maxChars), nil
}

func (a *bookstackAdapter) pageDelete(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "page_id", 0)
	if err != nil {
		return nil, err
	}
	pageID, err := bookstackCleanID(rawID, "page_id")
	if err != nil {
		return nil, err
	}
	response, err := a.do(ctx, token, http.MethodDelete, "/api/pages/"+strconv.Itoa(pageID), nil, nil, true)
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"deleted": true, "id": pageID}, a.maxChars), nil
}

// ---------------------------------------------------------------------------
// Images
// ---------------------------------------------------------------------------

func (a *bookstackAdapter) imagesList(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawCount, err := IntArg(args, "count", 25)
	if err != nil {
		return nil, err
	}
	rawOffset, err := IntArg(args, "offset", 0)
	if err != nil {
		return nil, err
	}
	limit, err := bookstackCleanInt(rawCount, "count", 1, bookstackMaxLimit)
	if err != nil {
		return nil, err
	}
	offset, err := bookstackCleanInt(rawOffset, "offset", 0, bookstackMaxOffset)
	if err != nil {
		return nil, err
	}
	params := url.Values{"count": {strconv.Itoa(limit)}}
	if offset != 0 {
		params.Set("offset", strconv.Itoa(offset))
	}
	body, err := a.getJSON(ctx, token, "/api/image-gallery", params, false)
	if err != nil {
		return nil, err
	}
	data, total, hasMore, nextOffset, err := bookstackListingMeta(body, offset)
	if err != nil {
		return nil, err
	}
	images := make([]any, 0, len(data))
	for _, raw := range data {
		if image, ok := ObjectValue(raw); ok {
			images = append(images, bookstackImageSummary(image))
		}
	}
	return FormatJSON(map[string]any{
		"count":       len(images),
		"total":       total,
		"has_more":    hasMore,
		"next_offset": nextOffset,
		"images":      images,
	}, a.maxChars), nil
}

func (a *bookstackAdapter) imageGet(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "image_id", 0)
	if err != nil {
		return nil, err
	}
	imageID, err := bookstackCleanID(rawID, "image_id")
	if err != nil {
		return nil, err
	}
	body, err := a.getJSON(ctx, token, "/api/image-gallery/"+strconv.Itoa(imageID), nil, false)
	if err != nil {
		return nil, err
	}
	image, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack image response shape")
	}
	var thumbs any
	if value, ok := ObjectValue(image["thumbs"]); ok {
		thumbs = value
	}
	var content any
	if value, ok := ObjectValue(image["content"]); ok {
		content = value
	}
	return FormatJSON(map[string]any{
		"image":   bookstackImageSummary(image),
		"thumbs":  thumbs,
		"content": content,
	}, a.maxChars), nil
}

func (a *bookstackAdapter) imageUpdate(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "image_id", 0)
	if err != nil {
		return nil, err
	}
	imageID, err := bookstackCleanID(rawID, "image_id")
	if err != nil {
		return nil, err
	}
	rawName, err := StringArg(args, "name", "")
	if err != nil {
		return nil, err
	}
	name, err := bookstackCleanName(rawName, "name")
	if err != nil {
		return nil, err
	}
	if RuneLen(name) > bookstackMaxImageName {
		return nil, NewValueError("name exceeds %d characters.", bookstackMaxImageName)
	}
	body, err := a.writeJSON(ctx, token, http.MethodPut, "/api/image-gallery/"+strconv.Itoa(imageID), map[string]any{"name": name})
	if err != nil {
		return nil, err
	}
	image, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack image response shape")
	}
	return FormatJSON(map[string]any{"updated": true, "image": bookstackImageSummary(image)}, a.maxChars), nil
}

func (a *bookstackAdapter) imageDelete(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "image_id", 0)
	if err != nil {
		return nil, err
	}
	imageID, err := bookstackCleanID(rawID, "image_id")
	if err != nil {
		return nil, err
	}
	response, err := a.do(ctx, token, http.MethodDelete, "/api/image-gallery/"+strconv.Itoa(imageID), nil, nil, true)
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"deleted": true, "id": imageID}, a.maxChars), nil
}

// ---------------------------------------------------------------------------
// Attachments
// ---------------------------------------------------------------------------

func (a *bookstackAdapter) attachmentsList(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawCount, err := IntArg(args, "count", 25)
	if err != nil {
		return nil, err
	}
	rawOffset, err := IntArg(args, "offset", 0)
	if err != nil {
		return nil, err
	}
	limit, err := bookstackCleanInt(rawCount, "count", 1, bookstackMaxLimit)
	if err != nil {
		return nil, err
	}
	offset, err := bookstackCleanInt(rawOffset, "offset", 0, bookstackMaxOffset)
	if err != nil {
		return nil, err
	}
	params := url.Values{"count": {strconv.Itoa(limit)}}
	if offset != 0 {
		params.Set("offset", strconv.Itoa(offset))
	}
	body, err := a.getJSON(ctx, token, "/api/attachments", params, false)
	if err != nil {
		return nil, err
	}
	data, total, hasMore, nextOffset, err := bookstackListingMeta(body, offset)
	if err != nil {
		return nil, err
	}
	attachments := make([]any, 0, len(data))
	for _, raw := range data {
		if attachment, ok := ObjectValue(raw); ok {
			attachments = append(attachments, bookstackAttachmentSummary(attachment))
		}
	}
	return FormatJSON(map[string]any{
		"count":       len(attachments),
		"total":       total,
		"has_more":    hasMore,
		"next_offset": nextOffset,
		"attachments": attachments,
	}, a.maxChars), nil
}

func (a *bookstackAdapter) attachmentGet(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "attachment_id", 0)
	if err != nil {
		return nil, err
	}
	attachmentID, err := bookstackCleanID(rawID, "attachment_id")
	if err != nil {
		return nil, err
	}
	body, err := a.getJSON(ctx, token, "/api/attachments/"+strconv.Itoa(attachmentID), nil, false)
	if err != nil {
		return nil, err
	}
	meta, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack attachment response shape")
	}
	content, hasContent := meta["content"]
	_, contentIsText := ValueString(content)
	foundContent := hasContent && contentIsText
	var link *string
	if foundContent && Truthy(meta["external"]) {
		text := content.(string)
		link = &text
	} else if !foundContent {
		text := ""
		if hasContent {
			text = PyString(content)
		}
		link = &text
	}
	result := map[string]any{
		"attachment": bookstackAttachmentSummary(meta),
		"links":      meta["links"],
	}
	if link == nil {
		result["file_content"] = "file bytes are streamed via the bookstack/attachment download transfer kind (GET, param id)"
	} else {
		result["external"] = true
		result["link"] = *link
	}
	return FormatJSON(result, a.maxChars), nil
}

func bookstackCleanAttachmentLink(value string, allowEmpty bool) (string, error) {
	link := strings.TrimSpace(value)
	if link == "" {
		if allowEmpty {
			return "", NewValueError("link must not be empty when provided.")
		}
		return "", NewValueError("link is required; upload file attachments through the bookstack/attachment transfer kind instead.")
	}
	if RuneLen(link) > bookstackMaxLink {
		return "", NewValueError("link exceeds %d characters.", bookstackMaxLink)
	}
	parts, err := url.Parse(link)
	if err != nil || (strings.ToLower(parts.Scheme) != "http" && strings.ToLower(parts.Scheme) != "https") || parts.Hostname() == "" {
		return "", NewValueError("link must be an absolute http(s) URL.")
	}
	return link, nil
}

func (a *bookstackAdapter) attachmentCreate(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawName, err := StringArg(args, "name", "")
	if err != nil {
		return nil, err
	}
	rawUploadedTo, err := IntArg(args, "uploaded_to", 0)
	if err != nil {
		return nil, err
	}
	rawLink, err := StringArg(args, "link", "")
	if err != nil {
		return nil, err
	}
	link, err := bookstackCleanAttachmentLink(rawLink, false)
	if err != nil {
		return nil, err
	}
	name, err := bookstackCleanName(rawName, "name")
	if err != nil {
		return nil, err
	}
	uploadedTo, err := bookstackCleanID(rawUploadedTo, "uploaded_to")
	if err != nil {
		return nil, err
	}
	payload := map[string]any{"name": name, "uploaded_to": uploadedTo, "link": link}
	body, err := a.writeJSON(ctx, token, http.MethodPost, "/api/attachments", payload)
	if err != nil {
		return nil, err
	}
	attachment, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack attachment response shape")
	}
	return FormatJSON(map[string]any{"created": true, "attachment": bookstackAttachmentSummary(attachment)}, a.maxChars), nil
}

func (a *bookstackAdapter) attachmentUpdate(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "attachment_id", 0)
	if err != nil {
		return nil, err
	}
	attachmentID, err := bookstackCleanID(rawID, "attachment_id")
	if err != nil {
		return nil, err
	}
	payload := map[string]any{}
	if value, ok := ArgPresent(args, "name"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("name must be a string.")
		}
		cleaned, err := bookstackCleanName(text, "name")
		if err != nil {
			return nil, err
		}
		payload["name"] = cleaned
	}
	if value, ok := ArgPresent(args, "uploaded_to"); ok {
		number, ok := IntValue(value)
		if !ok {
			return nil, NewValueError("uploaded_to must be an integer.")
		}
		cleaned, err := bookstackCleanID(number, "uploaded_to")
		if err != nil {
			return nil, err
		}
		payload["uploaded_to"] = cleaned
	}
	if value, ok := ArgPresent(args, "link"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("link must be a string.")
		}
		cleaned, err := bookstackCleanAttachmentLink(text, true)
		if err != nil {
			return nil, err
		}
		payload["link"] = cleaned
	}
	if len(payload) == 0 {
		return nil, NewValueError("Provide at least one field to update.")
	}
	body, err := a.writeJSON(ctx, token, http.MethodPut, "/api/attachments/"+strconv.Itoa(attachmentID), payload)
	if err != nil {
		return nil, err
	}
	attachment, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack attachment response shape")
	}
	return FormatJSON(map[string]any{"updated": true, "attachment": bookstackAttachmentSummary(attachment)}, a.maxChars), nil
}

func (a *bookstackAdapter) attachmentDelete(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "attachment_id", 0)
	if err != nil {
		return nil, err
	}
	attachmentID, err := bookstackCleanID(rawID, "attachment_id")
	if err != nil {
		return nil, err
	}
	response, err := a.do(ctx, token, http.MethodDelete, "/api/attachments/"+strconv.Itoa(attachmentID), nil, nil, true)
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"deleted": true, "id": attachmentID}, a.maxChars), nil
}

// ---------------------------------------------------------------------------
// Shelves
// ---------------------------------------------------------------------------

func (a *bookstackAdapter) shelvesList(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawCount, err := IntArg(args, "count", 25)
	if err != nil {
		return nil, err
	}
	rawOffset, err := IntArg(args, "offset", 0)
	if err != nil {
		return nil, err
	}
	limit, err := bookstackCleanInt(rawCount, "count", 1, bookstackMaxLimit)
	if err != nil {
		return nil, err
	}
	offset, err := bookstackCleanInt(rawOffset, "offset", 0, bookstackMaxOffset)
	if err != nil {
		return nil, err
	}
	params := url.Values{"count": {strconv.Itoa(limit)}}
	if offset != 0 {
		params.Set("offset", strconv.Itoa(offset))
	}
	body, err := a.getJSON(ctx, token, "/api/shelves", params, false)
	if err != nil {
		return nil, err
	}
	data, total, hasMore, nextOffset, err := bookstackListingMeta(body, offset)
	if err != nil {
		return nil, err
	}
	shelves := make([]any, 0, len(data))
	for _, raw := range data {
		if shelf, ok := ObjectValue(raw); ok {
			shelves = append(shelves, bookstackShelfSummary(shelf))
		}
	}
	return FormatJSON(map[string]any{
		"count":       len(shelves),
		"total":       total,
		"has_more":    hasMore,
		"next_offset": nextOffset,
		"shelves":     shelves,
	}, a.maxChars), nil
}

func (a *bookstackAdapter) shelfGet(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "shelf_id", 0)
	if err != nil {
		return nil, err
	}
	shelfID, err := bookstackCleanID(rawID, "shelf_id")
	if err != nil {
		return nil, err
	}
	body, err := a.getJSON(ctx, token, "/api/shelves/"+strconv.Itoa(shelfID), nil, false)
	if err != nil {
		return nil, err
	}
	shelf, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack shelf response shape")
	}
	shelfBooks, _ := ArrayValue(shelf["books"])
	books := make([]any, 0)
	for index, raw := range shelfBooks {
		if index >= 100 {
			break
		}
		book, ok := ObjectValue(raw)
		if !ok {
			continue
		}
		books = append(books, map[string]any{"id": book["id"], "name": book["name"], "slug": book["slug"]})
	}
	return FormatJSON(map[string]any{
		"shelf":      bookstackShelfSummary(shelf),
		"book_count": len(shelfBooks),
		"books":      books,
	}, a.maxChars), nil
}

func (a *bookstackAdapter) shelfCreate(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawName, err := StringArg(args, "name", "")
	if err != nil {
		return nil, err
	}
	name, err := bookstackCleanName(rawName, "name")
	if err != nil {
		return nil, err
	}
	description, err := StringArg(args, "description", "")
	if err != nil {
		return nil, err
	}
	tags, hasTags, err := StringSliceArg(args, "tags")
	if err != nil {
		return nil, err
	}
	books, hasBooks, err := bookstackIntList(args, "books", "books entry")
	if err != nil {
		return nil, err
	}
	payload := map[string]any{"name": name}
	if description != "" {
		cleaned, err := bookstackCleanText(description, "description", bookstackMaxDescription)
		if err != nil {
			return nil, err
		}
		payload["description"] = cleaned
	}
	if hasTags && len(tags) > 0 {
		parsed, err := bookstackParseTags(tags)
		if err != nil {
			return nil, err
		}
		payload["tags"] = parsed
	}
	if hasBooks && len(books) > 0 {
		payload["books"] = books
	}
	body, err := a.writeJSON(ctx, token, http.MethodPost, "/api/shelves", payload)
	if err != nil {
		return nil, err
	}
	shelf, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack shelf response shape")
	}
	return FormatJSON(map[string]any{"created": true, "shelf": bookstackShelfSummary(shelf)}, a.maxChars), nil
}

func (a *bookstackAdapter) shelfUpdate(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "shelf_id", 0)
	if err != nil {
		return nil, err
	}
	shelfID, err := bookstackCleanID(rawID, "shelf_id")
	if err != nil {
		return nil, err
	}
	payload := map[string]any{}
	if value, ok := ArgPresent(args, "name"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("name must be a string.")
		}
		cleaned, err := bookstackCleanName(text, "name")
		if err != nil {
			return nil, err
		}
		payload["name"] = cleaned
	}
	if value, ok := ArgPresent(args, "description"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("description must be a string.")
		}
		cleaned, err := bookstackCleanText(text, "description", bookstackMaxDescription)
		if err != nil {
			return nil, err
		}
		payload["description"] = cleaned
	}
	if tags, hasTags, err := StringSliceArg(args, "tags"); err != nil {
		return nil, err
	} else if hasTags {
		parsed, err := bookstackParseTags(tags)
		if err != nil {
			return nil, err
		}
		payload["tags"] = parsed
	}
	if books, hasBooks, err := bookstackIntList(args, "books", "books entry"); err != nil {
		return nil, err
	} else if hasBooks {
		payload["books"] = books
	}
	if len(payload) == 0 {
		return nil, NewValueError("Provide at least one field to update.")
	}
	body, err := a.writeJSON(ctx, token, http.MethodPut, "/api/shelves/"+strconv.Itoa(shelfID), payload)
	if err != nil {
		return nil, err
	}
	shelf, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected BookStack shelf response shape")
	}
	return FormatJSON(map[string]any{"updated": true, "shelf": bookstackShelfSummary(shelf)}, a.maxChars), nil
}

func (a *bookstackAdapter) shelfDelete(ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
	rawID, err := IntArg(args, "shelf_id", 0)
	if err != nil {
		return nil, err
	}
	shelfID, err := bookstackCleanID(rawID, "shelf_id")
	if err != nil {
		return nil, err
	}
	response, err := a.do(ctx, token, http.MethodDelete, "/api/shelves/"+strconv.Itoa(shelfID), nil, nil, true)
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"deleted": true, "id": shelfID}, a.maxChars), nil
}

// ---------------------------------------------------------------------------
// Exports
// ---------------------------------------------------------------------------

func (a *bookstackAdapter) exportText(ctx context.Context, token bookstackTokens, entity, idName string, args map[string]any) (any, error) {
	rawID, err := IntArg(args, idName, 0)
	if err != nil {
		return nil, err
	}
	entityID, err := bookstackCleanID(rawID, idName)
	if err != nil {
		return nil, err
	}
	rawFormat, err := StringArg(args, "format", "markdown")
	if err != nil {
		return nil, err
	}
	exportFormat, err := bookstackCleanExportFormat(rawFormat, true)
	if err != nil {
		return nil, err
	}
	rawOffset, err := IntArg(args, "offset", 0)
	if err != nil {
		return nil, err
	}
	offset, err := bookstackCleanInt(rawOffset, "offset", 0, bookstackMaxOffset)
	if err != nil {
		return nil, err
	}
	segment, ok := bookstackExportEntities[entity]
	if !ok {
		return nil, NewValueError("type must be one of: book, chapter, page.")
	}
	response, err := a.do(ctx, token, http.MethodGet, "/api/"+segment+"/"+strconv.Itoa(entityID)+"/export/"+exportFormat, nil, nil, false)
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	runes := []rune(string(response.Body))
	total := len(runes)
	chunk := a.maxChars - 600
	if chunk < 500 {
		chunk = 500
	}
	start := offset
	if start > total {
		start = total
	}
	end := start + chunk
	if end > total {
		end = total
	}
	piece := string(runes[start:end])
	returned := len([]rune(piece))
	hasMore := offset+returned < total
	var nextOffset any
	if hasMore {
		nextOffset = offset + returned
	}
	return FormatJSON(map[string]any{
		"id":          entityID,
		"type":        entity,
		"format":      exportFormat,
		"total_chars": total,
		"offset":      offset,
		"returned":    returned,
		"has_more":    hasMore,
		"next_offset": nextOffset,
		"text":        piece,
	}, a.maxChars), nil
}

// ---------------------------------------------------------------------------
// Registration
// ---------------------------------------------------------------------------

type bookstackToolSpec struct {
	name        string
	description string
	prefix      string
	readOnly    bool
	destructive bool
	idempotent  bool
	openWorld   bool
	required    []string
	properties  map[string]any
	handler     func(*bookstackAdapter, context.Context, bookstackTokens, map[string]any) (any, error)
	transfer    *TransferInfo
}

func bookstackIntArray(description string) map[string]any {
	return map[string]any{
		"type":        []string{"array", "null"},
		"description": description,
		"items":       map[string]any{"type": "integer"},
	}
}

// RegisterBookstack ports the per-user BookStack adapter.
func RegisterBookstack(cat *catalog.Catalog, cfg *config.AppConfig, credStore store.CredentialStore, httpClient *http.Client) *catalog.Catalog {
	RegisterCredentialSpec("bookstack", "BookStack", "token_id", "token_secret")
	if cfg == nil || !BookstackEnabled(cfg, credStore) {
		return cat
	}
	adapter := &bookstackAdapter{
		cfg:      cfg,
		creds:    credStore,
		client:   httpClient,
		base:     ServiceBaseURL(cfg, "bookstack"),
		maxChars: MaxChars(cfg),
	}
	imageInfo := TransferInfo{
		Service:       "bookstack",
		Kind:          "image",
		Domain:        "knowledge",
		Upload:        true,
		MaxUploadSize: bookstackImageTransferMaxBytes,
		ContentTypes:  bookstackImageContentTypes,
		Params: map[string]string{
			"uploaded_to": "BookStack page id the image is attached to (required)",
			"type":        "gallery or drawio (default gallery)",
			"name":        "optional display name, max 180 characters",
		},
	}
	attachmentInfo := TransferInfo{
		Service:       "bookstack",
		Kind:          "attachment",
		Domain:        "knowledge",
		Upload:        true,
		Download:      true,
		MaxUploadSize: bookstackAttachmentTransferMaxBytes,
		Params: map[string]string{
			"uploaded_to": "BookStack page id the attachment is added to (required for upload)",
			"name":        "optional attachment name, max 255 characters (default: filename)",
			"id":          "attachment id (required for download)",
		},
	}
	exportInfo := TransferInfo{
		Service:  "bookstack",
		Kind:     "export",
		Domain:   "knowledge",
		Download: true,
		Params: map[string]string{
			"type":   "book, chapter or page (required)",
			"id":     "numeric book/chapter/page id (required)",
			"format": "markdown, plaintext, html, pdf or zip (required)",
		},
	}
	specs := bookstackToolSpecs(imageInfo, attachmentInfo, exportInfo)
	tools := make([]catalog.ToolDef, 0, len(specs))
	for _, spec := range specs {
		spec := spec
		tools = append(tools, Tool(spec.name, spec.description, spec.readOnly, spec.destructive, spec.idempotent, spec.openWorld,
			SchemaObject(spec.required, spec.properties), func(ctx context.Context, args map[string]any) (any, error) {
				if spec.transfer != nil {
					return BuildTransferInfoJSON(*spec.transfer), nil
				}
				token, err := adapter.tokens(ctx)
				if err != nil {
					return nil, err
				}
				value, err := spec.handler(adapter, ctx, token, args)
				if err != nil {
					return ErrorResult(spec.prefix, err), nil
				}
				return value, nil
			}))
	}
	return AppendTools(cat, tools...)
}

func bookstackToolSpecs(imageInfo, attachmentInfo, exportInfo TransferInfo) []bookstackToolSpec {
	return []bookstackToolSpec{
		{name: "bookstack_search", description: "Search BookStack books, chapters, and pages; page is the 1-based result page (read-only).", prefix: "Error searching BookStack", readOnly: true, idempotent: true, openWorld: true, required: []string{"query"}, properties: map[string]any{
			"query": PropString("Search text."),
			"count": PropIntDefault("Results per page (1..25).", 10),
			"page":  PropIntDefault("1-based result page.", 1),
		}, handler: (*bookstackAdapter).search},
		{name: "bookstack_page_get", description: "Read a BookStack page visible to the logged-in user by numeric ID (read-only).", prefix: "Error reading BookStack page", readOnly: true, idempotent: true, openWorld: true, required: []string{"page_id"}, properties: map[string]any{
			"page_id": PropInt("Positive page ID."),
		}, handler: (*bookstackAdapter).pageGet},
		{name: "bookstack_pages_find", description: "Read a page by slug or by a same-origin BookStack page URL; provide exactly one of slug/url (read-only).", prefix: "Error finding BookStack page", readOnly: true, idempotent: true, openWorld: true, required: []string{}, properties: map[string]any{
			"slug":    PropStringDefault("Page slug.", ""),
			"url":     PropStringDefault("Same-origin BookStack page URL.", ""),
			"book_id": PropIntDefault("Optional book scope.", 0),
		}, handler: (*bookstackAdapter).pagesFind},
		{name: "bookstack_book_tree_get", description: "Read a book's full chapter/page tree, bounded by max_pages (read-only).", prefix: "Error reading BookStack book tree", readOnly: true, idempotent: true, openWorld: true, required: []string{"book_id"}, properties: map[string]any{
			"book_id":   PropInt("Positive book ID."),
			"max_pages": PropIntDefault("Maximum pages to return (1..500).", 100),
		}, handler: (*bookstackAdapter).bookTree},
		{name: "bookstack_books_list", description: "List BookStack books visible to the logged-in user with offset/count paging (read-only).", prefix: "Error listing BookStack books", readOnly: true, idempotent: true, openWorld: true, required: []string{}, properties: map[string]any{
			"count":  PropIntDefault("Page size (1..50).", 25),
			"offset": PropIntDefault("Pagination offset.", 0),
		}, handler: (*bookstackAdapter).booksList},
		{name: "bookstack_book_get", description: "Read a BookStack book and its top-level contents (read-only).", prefix: "Error reading BookStack book", readOnly: true, idempotent: true, openWorld: true, required: []string{"book_id"}, properties: map[string]any{
			"book_id": PropInt("Positive book ID."),
		}, handler: (*bookstackAdapter).bookGet},
		{name: "bookstack_chapters_list", description: "List BookStack chapters, optionally scoped to one book, with offset/count paging (read-only).", prefix: "Error listing BookStack chapters", readOnly: true, idempotent: true, openWorld: true, required: []string{}, properties: map[string]any{
			"book_id": PropIntDefault("Optional book ID filter.", 0),
			"count":   PropIntDefault("Page size (1..50).", 25),
			"offset":  PropIntDefault("Pagination offset.", 0),
		}, handler: (*bookstackAdapter).chaptersList},
		{name: "bookstack_chapter_get", description: "Read a BookStack chapter and its page list (read-only).", prefix: "Error reading BookStack chapter", readOnly: true, idempotent: true, openWorld: true, required: []string{"chapter_id"}, properties: map[string]any{
			"chapter_id": PropInt("Positive chapter ID."),
		}, handler: (*bookstackAdapter).chapterGet},
		{name: "bookstack_pages_list", description: "List BookStack pages, optionally scoped to a book or chapter, with offset/count paging (read-only).", prefix: "Error listing BookStack pages", readOnly: true, idempotent: true, openWorld: true, required: []string{}, properties: map[string]any{
			"book_id":    PropIntDefault("Optional book ID filter.", 0),
			"chapter_id": PropIntDefault("Optional chapter ID filter.", 0),
			"count":      PropIntDefault("Page size (1..50).", 25),
			"offset":     PropIntDefault("Pagination offset.", 0),
		}, handler: (*bookstackAdapter).pagesList},
		{name: "bookstack_book_create", description: `Create a BookStack book. Tags use "Name=Value" or "Name" strings.`, openWorld: true, prefix: "Error creating BookStack book", required: []string{"name"}, properties: map[string]any{
			"name":        PropString("Book name."),
			"description": PropStringDefault("Optional description.", ""),
			"tags":        PropStringArrayNull("Optional tags."),
		}, handler: (*bookstackAdapter).bookCreate},
		{name: "bookstack_book_update", description: `Update a BookStack book; omitted fields are unchanged, description="" clears it.`, openWorld: true, prefix: "Error updating BookStack book", destructive: true, idempotent: true, required: []string{"book_id"}, properties: map[string]any{
			"book_id":     PropInt("Positive book ID."),
			"name":        PropStringNull("Replacement name."),
			"description": PropStringNull("Replacement description."),
			"tags":        PropStringArrayNull("Replacement tags."),
		}, handler: (*bookstackAdapter).bookUpdate},
		{name: "bookstack_book_delete", description: "Delete a BookStack book (moves it to the recycle bin).", openWorld: true, prefix: "Error deleting BookStack book", destructive: true, idempotent: true, required: []string{"book_id"}, properties: map[string]any{
			"book_id": PropInt("Positive book ID."),
		}, handler: (*bookstackAdapter).bookDelete},
		{name: "bookstack_chapter_create", description: "Create a BookStack chapter inside a book.", openWorld: true, prefix: "Error creating BookStack chapter", required: []string{"book_id", "name"}, properties: map[string]any{
			"book_id":     PropInt("Positive parent book ID."),
			"name":        PropString("Chapter name."),
			"description": PropStringDefault("Optional description.", ""),
			"priority":    PropIntNull("Optional sort priority."),
			"tags":        PropStringArrayNull("Optional tags."),
		}, handler: (*bookstackAdapter).chapterCreate},
		{name: "bookstack_chapter_update", description: `Update a BookStack chapter; book_id moves it, description="" clears it.`, openWorld: true, prefix: "Error updating BookStack chapter", destructive: true, idempotent: true, required: []string{"chapter_id"}, properties: map[string]any{
			"chapter_id":  PropInt("Positive chapter ID."),
			"book_id":     PropIntNull("Move the chapter to this book."),
			"name":        PropStringNull("Replacement name."),
			"description": PropStringNull("Replacement description."),
			"priority":    PropIntNull("Replacement sort priority."),
			"tags":        PropStringArrayNull("Replacement tags."),
		}, handler: (*bookstackAdapter).chapterUpdate},
		{name: "bookstack_chapter_delete", description: "Delete a BookStack chapter (moves it to the recycle bin).", openWorld: true, prefix: "Error deleting BookStack chapter", destructive: true, idempotent: true, required: []string{"chapter_id"}, properties: map[string]any{
			"chapter_id": PropInt("Positive chapter ID."),
		}, handler: (*bookstackAdapter).chapterDelete},
		{name: "bookstack_page_create", description: "Create a BookStack page in a book or chapter. format: markdown|html.", openWorld: true, prefix: "Error creating BookStack page", required: []string{"name", "content"}, properties: map[string]any{
			"name":       PropString("Page name."),
			"content":    PropString("Page body."),
			"book_id":    PropIntDefault("Parent book ID (or use chapter_id).", 0),
			"chapter_id": PropIntDefault("Parent chapter ID (or use book_id).", 0),
			"format":     PropStringDefault("Content format: markdown or html.", "markdown"),
			"priority":   PropIntNull("Optional sort priority."),
			"tags":       PropStringArrayNull("Optional tags."),
		}, handler: (*bookstackAdapter).pageCreate},
		{name: "bookstack_page_update", description: "Update a BookStack page; book_id/chapter_id move it, content replaces the body.", openWorld: true, prefix: "Error updating BookStack page", destructive: true, idempotent: true, required: []string{"page_id"}, properties: map[string]any{
			"page_id":    PropInt("Positive page ID."),
			"name":       PropStringNull("Replacement name."),
			"content":    PropStringNull("Replacement body."),
			"format":     PropStringDefault("Content format: markdown or html.", "markdown"),
			"book_id":    PropIntNull("Move the page to this book."),
			"chapter_id": PropIntNull("Move the page to this chapter."),
			"priority":   PropIntNull("Replacement sort priority."),
			"tags":       PropStringArrayNull("Replacement tags."),
		}, handler: (*bookstackAdapter).pageUpdate},
		{name: "bookstack_page_delete", description: "Delete a BookStack page (moves it to the recycle bin).", openWorld: true, prefix: "Error deleting BookStack page", destructive: true, idempotent: true, required: []string{"page_id"}, properties: map[string]any{
			"page_id": PropInt("Positive page ID."),
		}, handler: (*bookstackAdapter).pageDelete},
		{name: "bookstack_images_list", description: "List BookStack gallery and drawio images visible to the logged-in user, with offset/count paging (read-only).", prefix: "Error listing BookStack images", readOnly: true, idempotent: true, openWorld: true, required: []string{}, properties: map[string]any{
			"count":  PropIntDefault("Page size (1..50).", 25),
			"offset": PropIntDefault("Pagination offset.", 0),
		}, handler: (*bookstackAdapter).imagesList},
		{name: "bookstack_image_get", description: "Read a BookStack image's details, including embed content and thumbnail links (read-only).", prefix: "Error reading BookStack image", readOnly: true, idempotent: true, openWorld: true, required: []string{"image_id"}, properties: map[string]any{
			"image_id": PropInt("Positive image ID."),
		}, handler: (*bookstackAdapter).imageGet},
		{name: "bookstack_image_update", description: "Rename a BookStack gallery or drawio image (replacing the image file is upstream-only).", openWorld: true, prefix: "Error updating BookStack image", destructive: true, idempotent: true, required: []string{"image_id", "name"}, properties: map[string]any{
			"image_id": PropInt("Positive image ID."),
			"name":     PropString("New display name (at most 180 characters)."),
		}, handler: (*bookstackAdapter).imageUpdate},
		{name: "bookstack_image_delete", description: "Delete a BookStack gallery or drawio image (page content keeps its broken reference).", openWorld: true, prefix: "Error deleting BookStack image", destructive: true, idempotent: true, required: []string{"image_id"}, properties: map[string]any{
			"image_id": PropInt("Positive image ID."),
		}, handler: (*bookstackAdapter).imageDelete},
		{name: "bookstack_image_transfer_info_get", description: "Return the raw-byte upload endpoint, parameters and limits for bookstack/image uploads (read-only).", readOnly: true, idempotent: true, openWorld: true, required: []string{}, properties: map[string]any{}, transfer: &imageInfo},
		{name: "bookstack_attachments_list", description: "List BookStack attachments visible to the logged-in user, with offset/count paging (read-only).", prefix: "Error listing BookStack attachments", readOnly: true, idempotent: true, openWorld: true, required: []string{}, properties: map[string]any{
			"count":  PropIntDefault("Page size (1..50).", 25),
			"offset": PropIntDefault("Pagination offset.", 0),
		}, handler: (*bookstackAdapter).attachmentsList},
		{name: "bookstack_attachment_get", description: "Read a BookStack attachment; link attachments return their link, file attachments point at the download transfer kind (read-only).", prefix: "Error reading BookStack attachment", readOnly: true, idempotent: true, openWorld: true, required: []string{"attachment_id"}, properties: map[string]any{
			"attachment_id": PropInt("Positive attachment ID."),
		}, handler: (*bookstackAdapter).attachmentGet},
		{name: "bookstack_attachment_create", description: "Create a BookStack link attachment on a page. File attachments are uploaded through the bookstack/attachment transfer kind instead.", openWorld: true, prefix: "Error creating BookStack attachment", required: []string{"name", "uploaded_to", "link"}, properties: map[string]any{
			"name":        PropString("Attachment name."),
			"uploaded_to": PropInt("Page ID the attachment is added to."),
			"link":        PropString("Absolute http(s) URL."),
		}, handler: (*bookstackAdapter).attachmentCreate},
		{name: "bookstack_attachment_update", description: "Update a BookStack attachment; uploaded_to moves it to another page (replacing the file is upstream-only).", openWorld: true, prefix: "Error updating BookStack attachment", destructive: true, idempotent: true, required: []string{"attachment_id"}, properties: map[string]any{
			"attachment_id": PropInt("Positive attachment ID."),
			"name":          PropStringNull("Replacement name."),
			"uploaded_to":   PropIntNull("Move the attachment to this page."),
			"link":          PropStringNull("Replacement link."),
		}, handler: (*bookstackAdapter).attachmentUpdate},
		{name: "bookstack_attachment_delete", description: "Delete a BookStack attachment and its stored file.", openWorld: true, prefix: "Error deleting BookStack attachment", destructive: true, idempotent: true, required: []string{"attachment_id"}, properties: map[string]any{
			"attachment_id": PropInt("Positive attachment ID."),
		}, handler: (*bookstackAdapter).attachmentDelete},
		{name: "bookstack_attachment_transfer_info_get", description: "Return the raw-byte endpoints, parameters and limits for bookstack/attachment upload and download (read-only).", readOnly: true, idempotent: true, openWorld: true, required: []string{}, properties: map[string]any{}, transfer: &attachmentInfo},
		{name: "bookstack_shelves_list", description: "List BookStack shelves visible to the logged-in user, with offset/count paging (read-only).", prefix: "Error listing BookStack shelves", readOnly: true, idempotent: true, openWorld: true, required: []string{}, properties: map[string]any{
			"count":  PropIntDefault("Page size (1..50).", 25),
			"offset": PropIntDefault("Pagination offset.", 0),
		}, handler: (*bookstackAdapter).shelvesList},
		{name: "bookstack_shelf_get", description: "Read a BookStack shelf with its visible book list (read-only).", prefix: "Error reading BookStack shelf", readOnly: true, idempotent: true, openWorld: true, required: []string{"shelf_id"}, properties: map[string]any{
			"shelf_id": PropInt("Positive shelf ID."),
		}, handler: (*bookstackAdapter).shelfGet},
		{name: "bookstack_shelf_create", description: `Create a BookStack shelf. Tags use "Name=Value" strings; books lists book IDs added in order.`, openWorld: true, prefix: "Error creating BookStack shelf", required: []string{"name"}, properties: map[string]any{
			"name":        PropString("Shelf name."),
			"description": PropStringDefault("Optional description.", ""),
			"tags":        PropStringArrayNull("Optional tags."),
			"books":       bookstackIntArray("Optional book IDs added in order."),
		}, handler: (*bookstackAdapter).shelfCreate},
		{name: "bookstack_shelf_update", description: "Update a BookStack shelf; books replaces the shelf's book assignment (empty list clears it).", openWorld: true, prefix: "Error updating BookStack shelf", destructive: true, idempotent: true, required: []string{"shelf_id"}, properties: map[string]any{
			"shelf_id":    PropInt("Positive shelf ID."),
			"name":        PropStringNull("Replacement name."),
			"description": PropStringNull("Replacement description."),
			"tags":        PropStringArrayNull("Replacement tags."),
			"books":       bookstackIntArray("Replacement book IDs; an empty list clears the shelf."),
		}, handler: (*bookstackAdapter).shelfUpdate},
		{name: "bookstack_shelf_delete", description: "Delete a BookStack shelf (its books are not deleted).", openWorld: true, prefix: "Error deleting BookStack shelf", destructive: true, idempotent: true, required: []string{"shelf_id"}, properties: map[string]any{
			"shelf_id": PropInt("Positive shelf ID."),
		}, handler: (*bookstackAdapter).shelfDelete},
		{name: "bookstack_book_export_get", description: "Read a BookStack book's export as markdown or plaintext, in bounded chunks; continue with next_offset (read-only).", prefix: "Error exporting BookStack book", readOnly: true, idempotent: true, openWorld: true, required: []string{"book_id"}, properties: map[string]any{
			"book_id": PropInt("Positive book ID."),
			"format":  PropStringDefault("markdown or plaintext.", "markdown"),
			"offset":  PropIntDefault("Character offset to continue from.", 0),
		}, handler: func(a *bookstackAdapter, ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
			return a.exportText(ctx, token, "book", "book_id", args)
		}},
		{name: "bookstack_chapter_export_get", description: "Read a BookStack chapter's export as markdown or plaintext, in bounded chunks; continue with next_offset (read-only).", prefix: "Error exporting BookStack chapter", readOnly: true, idempotent: true, openWorld: true, required: []string{"chapter_id"}, properties: map[string]any{
			"chapter_id": PropInt("Positive chapter ID."),
			"format":     PropStringDefault("markdown or plaintext.", "markdown"),
			"offset":     PropIntDefault("Character offset to continue from.", 0),
		}, handler: func(a *bookstackAdapter, ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
			return a.exportText(ctx, token, "chapter", "chapter_id", args)
		}},
		{name: "bookstack_page_export_get", description: "Read a BookStack page's export as markdown or plaintext, in bounded chunks; continue with next_offset (read-only).", prefix: "Error exporting BookStack page", readOnly: true, idempotent: true, openWorld: true, required: []string{"page_id"}, properties: map[string]any{
			"page_id": PropInt("Positive page ID."),
			"format":  PropStringDefault("markdown or plaintext.", "markdown"),
			"offset":  PropIntDefault("Character offset to continue from.", 0),
		}, handler: func(a *bookstackAdapter, ctx context.Context, token bookstackTokens, args map[string]any) (any, error) {
			return a.exportText(ctx, token, "page", "page_id", args)
		}},
		{name: "bookstack_export_transfer_info_get", description: "Return the raw-byte download endpoint, parameters and formats for bookstack/export downloads (read-only).", readOnly: true, idempotent: true, openWorld: true, required: []string{}, properties: map[string]any{}, transfer: &exportInfo},
	}
}

var _ ServiceRegistrar = RegisterBookstack
