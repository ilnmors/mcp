package services

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/limits"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
)

const (
	forgejoMaxTitle         = 255
	forgejoMaxBody          = 20_000
	forgejoMaxDescription   = 2_048
	forgejoMaxCommitMessage = 500
	forgejoMaxFileBytes     = 100_000
	forgejoMaxLabels        = 20
	forgejoMaxTextFetch     = 2_000_000
	forgejoMaxInt           = 2_147_483_647
)

const forgejoReleaseAssetMaxBytes int64 = 512 * 1024 * 1024

var (
	forgejoMergeStyles = map[string]struct{}{
		"merge": {}, "rebase": {}, "rebase-merge": {}, "squash": {},
		"fast-forward-only": {}, "manually-merged": {},
	}
	forgejoReviewEvents = map[string]struct{}{
		"APPROVED": {}, "REQUEST_CHANGES": {}, "COMMENT": {}, "PENDING": {},
	}
	forgejoLabelColorPattern = regexp.MustCompile(`^#?[0-9a-fA-F]{6}$`)
	forgejoLinkNextPattern   = regexp.MustCompile(`rel\s*=\s*"?next"?`)
)

// ForgejoEnabled reports whether the service and at least one credential are
// configured.
func ForgejoEnabled(cfg *config.AppConfig, credStore store.CredentialStore) bool {
	return ServiceBaseURL(cfg, "forgejo") != "" && HasAnyUserFor(cfg, credStore, "forgejo", "token")
}

type forgejoAdapter struct {
	cfg      *config.AppConfig
	creds    store.CredentialStore
	client   *http.Client
	base     string
	maxChars int
}

// forgejoUncaughtError marks a validation error the Python adapter raises
// before any request instead of rendering as a tool result string.
type forgejoUncaughtError struct{ Err error }

func (e *forgejoUncaughtError) Error() string { return e.Err.Error() }

func (e *forgejoUncaughtError) Unwrap() error { return e.Err }

// credentials resolves the per-user Forgejo token after the caller passed the
// admin gate.
func (a *forgejoAdapter) credentials(ctx context.Context) (string, error) {
	creds, err := ResolveUserCreds(ctx, a.cfg, a.creds, "forgejo")
	if err != nil {
		return "", err
	}
	value := CredValue(creds, "token")
	if value == "" {
		email, _ := RequireUserEmail(ctx, a.cfg)
		return "", &reqctx.PermissionDeniedError{Detail: fmt.Sprintf("Forgejo is not configured for user %s.", email)}
	}
	return value, nil
}

func (a *forgejoAdapter) do(ctx context.Context, token, method, path string, query url.Values, body any, noRedirect bool) (*HTTPResponse, error) {
	headers := http.Header{}
	headers.Set("Authorization", "token "+token)
	headers.Set("Accept", "application/json")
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

func (a *forgejoAdapter) get(ctx context.Context, token, path string, query url.Values, noRedirect bool) (any, error) {
	response, err := a.do(ctx, token, http.MethodGet, path, query, nil, noRedirect)
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	return response.JSON()
}

func (a *forgejoAdapter) send(ctx context.Context, token, method, path string, body any) (any, error) {
	response, err := a.do(ctx, token, method, path, nil, body, true)
	if err != nil {
		return nil, err
	}
	if err := forgejoWriteError(response); err != nil {
		return nil, err
	}
	return forgejoJSONBody(response)
}

// ---------------------------------------------------------------------------
// Validation and response helpers
// ---------------------------------------------------------------------------

func forgejoQuote(value string) string {
	const unreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~"
	var builder strings.Builder
	for index := 0; index < len(value); index++ {
		char := value[index]
		if strings.IndexByte(unreserved, char) >= 0 {
			builder.WriteByte(char)
			continue
		}
		fmt.Fprintf(&builder, "%%%02X", char)
	}
	return builder.String()
}

func forgejoOwnerRepo(value, field string) (string, error) {
	text := strings.TrimSpace(value)
	if text == "" {
		return "", NewValueError("%s is required", field)
	}
	if text == "." || text == ".." || strings.ContainsAny(text, "/\\") || RuneLen(text) > 100 {
		return "", NewValueError("%s must be a single path-safe segment", field)
	}
	return forgejoQuote(text), nil
}

func forgejoRepoBase(owner, repo string) (string, error) {
	ownerPart, err := forgejoOwnerRepo(owner, "owner")
	if err != nil {
		return "", err
	}
	repoPart, err := forgejoOwnerRepo(repo, "repo")
	if err != nil {
		return "", err
	}
	return "/api/v1/repos/" + ownerPart + "/" + repoPart, nil
}

func forgejoFilePath(value string) (string, error) {
	text := strings.TrimLeft(strings.TrimSpace(value), "/")
	if text == "" {
		return "", NewValueError("path is required")
	}
	if RuneLen(text) > 500 {
		return "", NewValueError("path must be at most 500 characters")
	}
	parts := strings.Split(text, "/")
	quoted := make([]string, len(parts))
	for index, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", NewValueError("path must not contain empty, '.' or '..' segments")
		}
		quoted[index] = forgejoQuote(part)
	}
	return strings.Join(quoted, "/"), nil
}

func forgejoPositiveInt(value any, field string, maximum int) (int, error) {
	number, ok := IntValue(value)
	if !ok {
		return 0, NewValueError("%s must be a positive integer", field)
	}
	if number < 1 || number > maximum {
		return 0, NewValueError("%s must be between 1 and %d", field, maximum)
	}
	return number, nil
}

func forgejoNonNegativeInt(value any, field string) (int, error) {
	number, ok := IntValue(value)
	if !ok {
		return 0, NewValueError("%s must be a non-negative integer", field)
	}
	if number < 0 || number > 10_000_000 {
		return 0, NewValueError("%s must be between 0 and %d", field, 10_000_000)
	}
	return number, nil
}

func forgejoRequireText(value, field string, maxLen int) (string, error) {
	text := strings.TrimSpace(value)
	if text == "" {
		return "", NewValueError("%s is required", field)
	}
	if RuneLen(text) > maxLen {
		return "", NewValueError("%s must be at most %d characters", field, maxLen)
	}
	return text, nil
}

func forgejoBoundedBody(value, field string) (string, error) {
	if RuneLen(value) > forgejoMaxBody {
		return "", NewValueError("%s must be at most %d characters", field, forgejoMaxBody)
	}
	return value, nil
}

func forgejoClampLimit(limit, maximum int) int {
	if limit < 1 {
		return 1
	}
	if limit > maximum {
		return maximum
	}
	return limit
}

func forgejoTruncateRunes(value string, maximum int) string {
	runes := []rune(value)
	if len(runes) <= maximum {
		return value
	}
	return string(runes[:maximum])
}

func forgejoArgList(args map[string]any, name string) ([]any, bool, error) {
	value, ok := ArgPresent(args, name)
	if !ok {
		return nil, false, nil
	}
	array, ok := ArrayValue(value)
	if !ok {
		if direct, directOK := value.([]string); directOK {
			out := make([]any, len(direct))
			for index, item := range direct {
				out[index] = item
			}
			return out, true, nil
		}
		return nil, true, NewValueError("%s must be a list", name)
	}
	return array, true, nil
}

func forgejoLabelIDs(args map[string]any, name string) ([]any, error) {
	array, present, err := forgejoArgList(args, name)
	if err != nil {
		return nil, err
	}
	if !present {
		return []any{}, nil
	}
	if len(array) > forgejoMaxLabels {
		return nil, NewValueError("labels must contain at most %d ids", forgejoMaxLabels)
	}
	out := make([]any, 0, len(array))
	for _, item := range array {
		label, err := forgejoPositiveInt(item, "label id", forgejoMaxInt)
		if err != nil {
			return nil, err
		}
		out = append(out, label)
	}
	return out, nil
}

func forgejoAssigneeLogins(args map[string]any, name string) ([]any, error) {
	array, present, err := forgejoArgList(args, name)
	if err != nil {
		return nil, err
	}
	if !present {
		return []any{}, nil
	}
	if len(array) > 10 {
		return nil, NewValueError("assignees must contain at most %d names", 10)
	}
	out := make([]any, 0, len(array))
	for _, item := range array {
		text, ok := ValueString(item)
		if !ok {
			return nil, NewValueError("assignee must be a string")
		}
		cleaned, err := forgejoRequireText(text, "assignee", 100)
		if err != nil {
			return nil, err
		}
		out = append(out, cleaned)
	}
	return out, nil
}

func forgejoIntArgPresent(args map[string]any, name string) (int, bool, error) {
	value, ok := ArgPresent(args, name)
	if !ok {
		return 0, false, nil
	}
	number, ok := IntValue(value)
	if !ok {
		return 0, true, NewValueError("%s must be an integer", name)
	}
	return number, true, nil
}

// forgejoBodyMessage mirrors the bounded upstream error detail.
func forgejoBodyMessage(response *HTTPResponse) string {
	payload, err := response.JSON()
	if err != nil {
		return forgejoTruncateRunes(strings.TrimSpace(string(response.Body)), 300)
	}
	object, ok := ObjectValue(payload)
	if !ok {
		return ""
	}
	detail := FirstTruthy(object["message"], object["error"], object["errors"])
	if Truthy(detail) {
		return forgejoTruncateRunes(PyString(detail), 300)
	}
	return ""
}

// forgejoWriteError mirrors _raise_for_write.
func forgejoWriteError(response *HTTPResponse) error {
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return &RuntimeError{Message: fmt.Sprintf("HTTP %d redirect refused", response.StatusCode)}
	}
	if response.StatusCode == 409 || response.StatusCode == 412 {
		detail := forgejoBodyMessage(response)
		if detail == "" {
			detail = "conflict"
		}
		return &RuntimeError{Message: fmt.Sprintf("HTTP %d conflict: %s", response.StatusCode, detail)}
	}
	if response.StatusCode >= 400 {
		detail := forgejoBodyMessage(response)
		if detail != "" {
			return &RuntimeError{Message: fmt.Sprintf("HTTP %d: %s", response.StatusCode, detail)}
		}
		return &RuntimeError{Message: fmt.Sprintf("HTTP %d", response.StatusCode)}
	}
	return nil
}

func forgejoJSONBody(response *HTTPResponse) (any, error) {
	if response.StatusCode == 204 || len(response.Body) == 0 {
		return map[string]any{}, nil
	}
	return response.JSON()
}

func forgejoLinkNextPage(headers []string) (int, bool) {
	for _, value := range headers {
		for _, part := range strings.Split(value, ",") {
			part = strings.TrimSpace(part)
			if !forgejoLinkNextPattern.MatchString(part) {
				continue
			}
			start := strings.IndexByte(part, '<')
			end := strings.IndexByte(part, '>')
			if start < 0 || end <= start {
				continue
			}
			parsed, err := url.Parse(part[start+1 : end])
			if err != nil {
				continue
			}
			values := parsed.Query()["page"]
			if len(values) == 0 {
				continue
			}
			number, err := strconv.Atoi(values[0])
			if err != nil {
				continue
			}
			return number, true
		}
	}
	return 0, false
}

func forgejoPageInfo(response *HTTPResponse, page, size, count int, total any) map[string]any {
	var totalValue any
	var numeric int64
	valid := false
	if total == nil {
		if raw := strings.TrimSpace(response.Header.Get("X-Total-Count")); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil {
				numeric = int64(parsed)
				totalValue = numeric
				valid = true
			}
		}
	} else if parsed, ok := IntegralValue(total); ok {
		numeric = parsed
		totalValue = parsed
		valid = true
	} else {
		totalValue = total
	}
	nextPage, hasLink := forgejoLinkNextPage(response.Header.Values("Link"))
	var next any
	if hasLink && nextPage > page {
		next = nextPage
	}
	var more any
	switch {
	case valid && numeric >= 0:
		more = int64(page*size) < numeric
		if next == nil && more.(bool) {
			next = page + 1
		}
	case next != nil:
		more = true
	default:
		if count < size {
			more = false
		}
		if count == size {
			next = page + 1
		}
	}
	return map[string]any{
		"page":      page,
		"limit":     size,
		"total":     totalValue,
		"has_more":  more,
		"next_page": next,
	}
}

func forgejoFileSummary(data map[string]any, maxChars int) map[string]any {
	var text any
	if content, ok := ValueString(data["content"]); ok && data["encoding"] == "base64" {
		decoded, err := base64.StdEncoding.DecodeString(content)
		if err == nil && len(decoded) > 0 && utf8.Valid(decoded) {
			text = limits.TruncateText(string(decoded), maxChars-800)
		}
	}
	return map[string]any{
		"name":     data["name"],
		"path":     data["path"],
		"sha":      data["sha"],
		"size":     data["size"],
		"type":     data["type"],
		"html_url": data["html_url"],
		"content":  text,
	}
}

func forgejoTextChunk(text string, offset, chunkSize int, field string) map[string]any {
	runes := []rune(text)
	total := len(runes)
	start := offset
	if start > total {
		start = total
	}
	end := start + chunkSize
	if end > total {
		end = total
	}
	chunk := string(runes[start:end])
	size := len([]rune(chunk))
	hasMore := offset+size < total
	var nextOffset any
	if hasMore {
		nextOffset = offset + size
	}
	return map[string]any{
		"offset":      offset,
		"chunk_chars": size,
		"total_chars": total,
		"has_more":    hasMore,
		"next_offset": nextOffset,
		field:         chunk,
	}
}

func forgejoRepoSummary(repo map[string]any) map[string]any {
	return map[string]any{
		"id":                repo["id"],
		"full_name":         repo["full_name"],
		"private":           repo["private"],
		"description":       repo["description"],
		"default_branch":    repo["default_branch"],
		"html_url":          repo["html_url"],
		"open_issues_count": repo["open_issues_count"],
	}
}

func forgejoIssueSummary(issue map[string]any) map[string]any {
	return map[string]any{
		"id":       issue["id"],
		"number":   issue["number"],
		"title":    issue["title"],
		"state":    issue["state"],
		"body":     issue["body"],
		"html_url": issue["html_url"],
		"is_pr":    issue["pull_request"] != nil,
	}
}

func forgejoCommentSummary(comment map[string]any) map[string]any {
	return map[string]any{
		"id":         comment["id"],
		"body":       comment["body"],
		"created_at": comment["created_at"],
		"updated_at": comment["updated_at"],
		"html_url":   comment["html_url"],
	}
}

func forgejoUserLogin(value any) any {
	object, ok := ObjectValue(value)
	if !ok {
		return nil
	}
	return object["login"]
}

func forgejoPullSummary(pr map[string]any, includeBody bool) map[string]any {
	base, _ := ObjectValue(pr["base"])
	head, _ := ObjectValue(pr["head"])
	assignees := make([]any, 0)
	if rows, ok := ArrayValue(pr["assignees"]); ok {
		for _, raw := range rows {
			if assignee, ok := ObjectValue(raw); ok {
				assignees = append(assignees, assignee["login"])
			}
		}
	}
	labels := make([]any, 0)
	if rows, ok := ArrayValue(pr["labels"]); ok {
		for _, raw := range rows {
			if label, ok := ObjectValue(raw); ok {
				labels = append(labels, label["name"])
			}
		}
	}
	var milestone any
	if object, ok := ObjectValue(pr["milestone"]); ok {
		milestone = object["title"]
	}
	var body any
	if includeBody {
		body = pr["body"]
	}
	return map[string]any{
		"number":        pr["number"],
		"title":         pr["title"],
		"state":         pr["state"],
		"body":          body,
		"draft":         pr["draft"],
		"merged":        pr["merged"],
		"mergeable":     pr["mergeable"],
		"head_ref":      head["ref"],
		"base_ref":      base["ref"],
		"user":          forgejoUserLogin(pr["user"]),
		"assignees":     assignees,
		"labels":        labels,
		"milestone":     milestone,
		"changed_files": pr["changed_files"],
		"html_url":      pr["html_url"],
		"created_at":    pr["created_at"],
		"updated_at":    pr["updated_at"],
	}
}

func forgejoReviewSummary(review map[string]any) map[string]any {
	return map[string]any{
		"id":             review["id"],
		"state":          review["state"],
		"body":           review["body"],
		"user":           forgejoUserLogin(review["user"]),
		"official":       review["official"],
		"stale":          review["stale"],
		"dismissed":      review["dismissed"],
		"commit_id":      review["commit_id"],
		"comments_count": review["comments_count"],
		"submitted_at":   review["submitted_at"],
		"html_url":       review["html_url"],
	}
}

func forgejoLabelSummary(label map[string]any) map[string]any {
	return map[string]any{
		"id":          label["id"],
		"name":        label["name"],
		"color":       label["color"],
		"description": label["description"],
		"exclusive":   label["exclusive"],
		"is_archived": label["is_archived"],
		"url":         label["url"],
	}
}

func forgejoMilestoneSummary(milestone map[string]any) map[string]any {
	return map[string]any{
		"id":            milestone["id"],
		"title":         milestone["title"],
		"description":   milestone["description"],
		"state":         milestone["state"],
		"due_on":        milestone["due_on"],
		"open_issues":   milestone["open_issues"],
		"closed_issues": milestone["closed_issues"],
	}
}

func forgejoReleaseSummary(release map[string]any) map[string]any {
	assets := make([]any, 0)
	if rows, ok := ArrayValue(release["assets"]); ok {
		for _, raw := range rows {
			if asset, ok := ObjectValue(raw); ok {
				assets = append(assets, map[string]any{
					"id":                   asset["id"],
					"name":                 asset["name"],
					"size":                 asset["size"],
					"browser_download_url": asset["browser_download_url"],
				})
			}
		}
	}
	return map[string]any{
		"id":               release["id"],
		"tag_name":         release["tag_name"],
		"name":             release["name"],
		"body":             release["body"],
		"draft":            release["draft"],
		"prerelease":       release["prerelease"],
		"target_commitish": release["target_commitish"],
		"assets":           assets,
		"html_url":         release["html_url"],
		"created_at":       release["created_at"],
	}
}

func forgejoChangedFileSummary(file map[string]any) map[string]any {
	return map[string]any{
		"filename":          file["filename"],
		"status":            file["status"],
		"additions":         file["additions"],
		"deletions":         file["deletions"],
		"changes":           file["changes"],
		"previous_filename": file["previous_filename"],
		"html_url":          file["html_url"],
	}
}

func forgejoFileWriteSummary(payload any) map[string]any {
	object, ok := ObjectValue(payload)
	if !ok {
		return map[string]any{"file": payload}
	}
	content, _ := ObjectValue(object["content"])
	commit, _ := ObjectValue(object["commit"])
	return map[string]any{
		"path":       content["path"],
		"sha":        content["sha"],
		"commit_sha": commit["sha"],
		"html_url":   content["html_url"],
	}
}

func forgejoFirstLine(text string) string {
	if text == "" {
		return ""
	}
	if index := strings.IndexAny(text, "\r\n"); index >= 0 {
		return text[:index]
	}
	return text
}

func forgejoCopyValues(values url.Values) url.Values {
	out := url.Values{}
	for key, items := range values {
		for _, item := range items {
			out.Add(key, item)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Generic repository reads
// ---------------------------------------------------------------------------

func (a *forgejoAdapter) readRepoCollection(ctx context.Context, token, owner, repo, suffix, collection string, page, limit int, extra url.Values, tree bool) (any, error) {
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	path += suffix
	pageNumber, err := forgejoPositiveInt(page, "page", 1_000_000)
	if err != nil {
		return nil, err
	}
	size := forgejoClampLimit(limit, 100)
	params := forgejoCopyValues(extra)
	if collection != "" {
		params.Set("page", strconv.Itoa(pageNumber))
		if tree {
			params.Set("per_page", strconv.Itoa(size))
		} else {
			params.Set("limit", strconv.Itoa(size))
		}
	}
	response, err := a.do(ctx, token, http.MethodGet, path, params, nil, true)
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	body, err := response.JSON()
	if err != nil {
		return nil, err
	}
	if collection == "" {
		object, ok := ObjectValue(body)
		if !ok {
			return nil, NewValueError("unexpected Forgejo object response")
		}
		return FormatJSON(object, a.maxChars), nil
	}
	var rows []any
	result := map[string]any{}
	var total any
	if object, ok := ObjectValue(body); ok {
		rows, ok = ArrayValue(object[collection])
		if !ok {
			return nil, NewValueError("unexpected Forgejo %s response", collection)
		}
		result = object
		total = object["total_count"]
	} else {
		var ok bool
		rows, ok = ArrayValue(body)
		if !ok {
			return nil, NewValueError("unexpected Forgejo %s response", collection)
		}
		result[collection] = rows
	}
	result["repo"] = owner + "/" + repo
	result["count"] = len(rows)
	for key, value := range forgejoPageInfo(response, pageNumber, size, len(rows), total) {
		result[key] = value
	}
	return FormatJSON(result, a.maxChars), nil
}

// pagedArrayWithResponse lists one array endpoint and adds the upstream page
// metadata (x-total-count and Link rel=next).
func (a *forgejoAdapter) pagedArrayWithResponse(ctx context.Context, token, owner, repo, suffix, rowsKey string, page, limit, maxLimit int, shape func(map[string]any) map[string]any, extra url.Values) (any, error) {
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	path += suffix
	pageNumber, err := forgejoPositiveInt(page, "page", 1_000_000)
	if err != nil {
		return nil, err
	}
	size := forgejoClampLimit(limit, maxLimit)
	params := forgejoCopyValues(extra)
	params.Set("page", strconv.Itoa(pageNumber))
	params.Set("limit", strconv.Itoa(size))
	response, err := a.do(ctx, token, http.MethodGet, path, params, nil, false)
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	body, err := response.JSON()
	if err != nil {
		return nil, err
	}
	rows, ok := ArrayValue(body)
	if !ok {
		return nil, NewValueError("unexpected Forgejo %s response", rowsKey)
	}
	shaped := make([]any, 0, len(rows))
	for _, raw := range rows {
		if row, ok := ObjectValue(raw); ok {
			shaped = append(shaped, shape(row))
		}
	}
	result := map[string]any{
		"repo":  owner + "/" + repo,
		"count": len(shaped),
		rowsKey: shaped,
	}
	for key, value := range forgejoPageInfo(response, pageNumber, size, len(shaped), nil) {
		result[key] = value
	}
	return FormatJSON(result, a.maxChars), nil
}

// ---------------------------------------------------------------------------
// Repositories
// ---------------------------------------------------------------------------

func (a *forgejoAdapter) reposList(ctx context.Context, token string, args map[string]any) (any, error) {
	rawLimit, err := IntArg(args, "limit", 30)
	if err != nil {
		return nil, err
	}
	rawPage, err := IntArg(args, "page", 1)
	if err != nil {
		return nil, err
	}
	page, err := forgejoPositiveInt(rawPage, "page", 1_000_000)
	if err != nil {
		return nil, err
	}
	size := forgejoClampLimit(rawLimit, 50)
	response, err := a.do(ctx, token, http.MethodGet, "/api/v1/user/repos", url.Values{"limit": {strconv.Itoa(size)}, "page": {strconv.Itoa(page)}}, nil, false)
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	body, err := response.JSON()
	if err != nil {
		return nil, err
	}
	rows, ok := ArrayValue(body)
	if !ok {
		return nil, NewValueError("unexpected Forgejo repos response")
	}
	repos := make([]any, 0, len(rows))
	for _, raw := range rows {
		repo, ok := ObjectValue(raw)
		if !ok {
			continue
		}
		repos = append(repos, map[string]any{
			"full_name":         repo["full_name"],
			"private":           repo["private"],
			"description":       repo["description"],
			"default_branch":    repo["default_branch"],
			"updated_at":        repo["updated_at"],
			"open_issues_count": repo["open_issues_count"],
		})
	}
	result := map[string]any{"count": len(repos), "repos": repos}
	for key, value := range forgejoPageInfo(response, page, size, len(repos), nil) {
		result[key] = value
	}
	return FormatJSON(result, a.maxChars), nil
}

func (a *forgejoAdapter) repoGet(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	body, err := a.get(ctx, token, path, nil, false)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected Forgejo object response")
	}
	return FormatJSON(forgejoRepoSummary(object), a.maxChars), nil
}

func (a *forgejoAdapter) repoCreate(ctx context.Context, token string, args map[string]any) (any, error) {
	rawName, err := StringArg(args, "name", "")
	if err != nil {
		return nil, err
	}
	description, err := StringArg(args, "description", "")
	if err != nil {
		return nil, err
	}
	private, err := BoolArg(args, "private", true)
	if err != nil {
		return nil, err
	}
	autoInit, err := BoolArg(args, "auto_init", true)
	if err != nil {
		return nil, err
	}
	defaultBranch, err := StringArg(args, "default_branch", "")
	if err != nil {
		return nil, err
	}
	name, err := forgejoRequireText(rawName, "name", 100)
	if err != nil {
		return nil, err
	}
	if strings.ContainsAny(name, "/\\") {
		return nil, NewValueError("name must not contain path separators")
	}
	if RuneLen(description) > forgejoMaxDescription {
		return nil, NewValueError("description must be at most %d characters", forgejoMaxDescription)
	}
	payload := map[string]any{
		"name":        name,
		"description": description,
		"private":     private,
		"auto_init":   autoInit,
	}
	if strings.TrimSpace(defaultBranch) != "" {
		cleaned, err := forgejoRequireText(defaultBranch, "default_branch", 100)
		if err != nil {
			return nil, err
		}
		payload["default_branch"] = cleaned
	}
	created, err := a.send(ctx, token, http.MethodPost, "/api/v1/user/repos", payload)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(created)
	var id any
	var summary any = created
	if ok {
		id = object["id"]
		summary = forgejoRepoSummary(object)
	}
	return FormatJSON(map[string]any{"id": id, "repo": summary}, a.maxChars), nil
}

func (a *forgejoAdapter) repoUpdate(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{}
	if value, ok := ArgPresent(args, "description"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("description must be a string")
		}
		if RuneLen(text) > forgejoMaxDescription {
			return nil, NewValueError("description must be at most %d characters", forgejoMaxDescription)
		}
		payload["description"] = text
	}
	if _, present, err := BoolArgPresent(args, "private"); err != nil {
		return nil, err
	} else if present {
		flag, _ := BoolValue(valueOrNil(args, "private"))
		payload["private"] = flag
	}
	if _, present, err := BoolArgPresent(args, "archived"); err != nil {
		return nil, err
	} else if present {
		flag, _ := BoolValue(valueOrNil(args, "archived"))
		payload["archived"] = flag
	}
	if value, ok := ArgPresent(args, "default_branch"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("default_branch must be a string")
		}
		cleaned, err := forgejoRequireText(text, "default_branch", 100)
		if err != nil {
			return nil, err
		}
		payload["default_branch"] = cleaned
	}
	if len(payload) == 0 {
		return nil, NewValueError("at least one field to update is required")
	}
	updated, err := a.send(ctx, token, http.MethodPatch, path, payload)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(updated)
	var id any
	var summary any = updated
	if ok {
		id = object["id"]
		summary = forgejoRepoSummary(object)
	}
	return FormatJSON(map[string]any{"id": id, "repo": summary}, a.maxChars), nil
}

func valueOrNil(args map[string]any, name string) any {
	if value, ok := ArgPresent(args, name); ok {
		return value
	}
	return nil
}

func (a *forgejoAdapter) repoDelete(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	response, err := a.do(ctx, token, http.MethodDelete, path, nil, nil, true)
	if err != nil {
		return nil, err
	}
	if err := forgejoWriteError(response); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"repo": strings.TrimSpace(owner) + "/" + strings.TrimSpace(repo), "deleted": true}, a.maxChars), nil
}

// ---------------------------------------------------------------------------
// Issues and comments
// ---------------------------------------------------------------------------

func (a *forgejoAdapter) issuesList(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	state, err := StringArg(args, "state", "open")
	if err != nil {
		return nil, err
	}
	rawLimit, err := IntArg(args, "limit", 20)
	if err != nil {
		return nil, err
	}
	rawPage, err := IntArg(args, "page", 1)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	if state != "open" && state != "closed" && state != "all" {
		return nil, NewValueError("state must be open, closed, or all")
	}
	page, err := forgejoPositiveInt(rawPage, "page", 1_000_000)
	if err != nil {
		return nil, err
	}
	size := forgejoClampLimit(rawLimit, 30)
	query := url.Values{"state": {state}, "limit": {strconv.Itoa(size)}, "page": {strconv.Itoa(page)}}
	response, err := a.do(ctx, token, http.MethodGet, path+"/issues", query, nil, false)
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	body, err := response.JSON()
	if err != nil {
		return nil, err
	}
	rows, ok := ArrayValue(body)
	if !ok {
		return nil, NewValueError("unexpected Forgejo issues response")
	}
	issues := make([]any, 0, len(rows))
	for _, raw := range rows {
		issue, ok := ObjectValue(raw)
		if !ok {
			continue
		}
		issues = append(issues, map[string]any{
			"number":     issue["number"],
			"title":      issue["title"],
			"state":      issue["state"],
			"is_pr":      issue["pull_request"] != nil,
			"updated_at": issue["updated_at"],
		})
	}
	result := map[string]any{"repo": owner + "/" + repo, "count": len(issues), "issues": issues}
	for key, value := range forgejoPageInfo(response, page, size, len(issues), nil) {
		result[key] = value
	}
	return FormatJSON(result, a.maxChars), nil
}

func (a *forgejoAdapter) issueGet(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	index, err := forgejoPositiveInt(valueOrNil(args, "index"), "index", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	body, err := a.get(ctx, token, fmt.Sprintf("%s/issues/%d", path, index), nil, false)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected Forgejo issue response")
	}
	return FormatJSON(forgejoIssueSummary(object), a.maxChars), nil
}

func (a *forgejoAdapter) issueCreate(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	rawTitle, err := StringArg(args, "title", "")
	if err != nil {
		return nil, err
	}
	body, err := StringArg(args, "body", "")
	if err != nil {
		return nil, err
	}
	title, err := forgejoRequireText(rawTitle, "title", forgejoMaxTitle)
	if err != nil {
		return nil, err
	}
	message, err := forgejoBoundedBody(body, "body")
	if err != nil {
		return nil, err
	}
	payload := map[string]any{"title": title, "body": message}
	if labels, present, err := forgejoArgList(args, "labels"); err != nil {
		return nil, err
	} else if present && len(labels) > 0 {
		ids, err := forgejoLabelIDs(args, "labels")
		if err != nil {
			return nil, err
		}
		payload["labels"] = ids
	}
	created, err := a.send(ctx, token, http.MethodPost, path+"/issues", payload)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(created)
	var id, number, summary any = nil, nil, created
	if ok {
		id = object["id"]
		number = object["number"]
		summary = forgejoIssueSummary(object)
	}
	return FormatJSON(map[string]any{"id": id, "number": number, "issue": summary}, a.maxChars), nil
}

func (a *forgejoAdapter) issueUpdate(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	index, err := forgejoPositiveInt(valueOrNil(args, "index"), "index", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{}
	if value, ok := ArgPresent(args, "title"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("title must be a string")
		}
		cleaned, err := forgejoRequireText(text, "title", forgejoMaxTitle)
		if err != nil {
			return nil, err
		}
		payload["title"] = cleaned
	}
	if value, ok := ArgPresent(args, "body"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("body must be a string")
		}
		cleaned, err := forgejoBoundedBody(text, "body")
		if err != nil {
			return nil, err
		}
		payload["body"] = cleaned
	}
	state, err := StringArg(args, "state", "")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(state) != "" {
		cleaned := strings.ToLower(strings.TrimSpace(state))
		if cleaned != "open" && cleaned != "closed" {
			return nil, NewValueError("state must be 'open' or 'closed'")
		}
		payload["state"] = cleaned
	}
	if len(payload) == 0 {
		return nil, NewValueError("at least one field to update is required")
	}
	updated, err := a.send(ctx, token, http.MethodPatch, fmt.Sprintf("%s/issues/%d", path, index), payload)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(updated)
	number := any(index)
	summary := any(updated)
	if ok {
		if value, exists := object["number"]; exists {
			number = value
		}
		summary = forgejoIssueSummary(object)
	}
	return FormatJSON(map[string]any{"number": number, "issue": summary}, a.maxChars), nil
}

func (a *forgejoAdapter) issueDelete(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	index, err := forgejoPositiveInt(valueOrNil(args, "index"), "index", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	response, err := a.do(ctx, token, http.MethodDelete, fmt.Sprintf("%s/issues/%d", path, index), nil, nil, true)
	if err != nil {
		return nil, err
	}
	if err := forgejoWriteError(response); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"repo": strings.TrimSpace(owner) + "/" + strings.TrimSpace(repo), "index": index, "deleted": true}, a.maxChars), nil
}

func (a *forgejoAdapter) issueCommentCreate(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	index, err := forgejoPositiveInt(valueOrNil(args, "index"), "index", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	rawBody, err := StringArg(args, "body", "")
	if err != nil {
		return nil, err
	}
	body, err := forgejoRequireText(rawBody, "body", forgejoMaxBody)
	if err != nil {
		return nil, err
	}
	created, err := a.send(ctx, token, http.MethodPost, fmt.Sprintf("%s/issues/%d/comments", path, index), map[string]any{"body": body})
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(created)
	var id, summary any = nil, created
	if ok {
		id = object["id"]
		summary = forgejoCommentSummary(object)
	}
	return FormatJSON(map[string]any{"id": id, "comment": summary}, a.maxChars), nil
}

func (a *forgejoAdapter) issueCommentUpdate(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	commentID, err := forgejoPositiveInt(valueOrNil(args, "comment_id"), "comment_id", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	rawBody, err := StringArg(args, "body", "")
	if err != nil {
		return nil, err
	}
	body, err := forgejoRequireText(rawBody, "body", forgejoMaxBody)
	if err != nil {
		return nil, err
	}
	updated, err := a.send(ctx, token, http.MethodPatch, fmt.Sprintf("%s/issues/comments/%d", path, commentID), map[string]any{"body": body})
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(updated)
	id := any(commentID)
	summary := any(updated)
	if ok {
		if value, exists := object["id"]; exists {
			id = value
		}
		summary = forgejoCommentSummary(object)
	}
	return FormatJSON(map[string]any{"id": id, "comment": summary}, a.maxChars), nil
}

func (a *forgejoAdapter) issueCommentDelete(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	commentID, err := forgejoPositiveInt(valueOrNil(args, "comment_id"), "comment_id", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	response, err := a.do(ctx, token, http.MethodDelete, fmt.Sprintf("%s/issues/comments/%d", path, commentID), nil, nil, true)
	if err != nil {
		return nil, err
	}
	if err := forgejoWriteError(response); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"repo": strings.TrimSpace(owner) + "/" + strings.TrimSpace(repo), "id": commentID, "deleted": true}, a.maxChars), nil
}

// ---------------------------------------------------------------------------
// Files and commits
// ---------------------------------------------------------------------------

func (a *forgejoAdapter) fileGet(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	rawPath, err := StringArg(args, "path", "")
	if err != nil {
		return nil, err
	}
	ref, err := StringArg(args, "ref", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	filePath, err := forgejoFilePath(rawPath)
	if err != nil {
		return nil, err
	}
	var query url.Values
	if strings.TrimSpace(ref) != "" {
		query = url.Values{"ref": {strings.TrimSpace(ref)}}
	}
	body, err := a.get(ctx, token, path+"/contents/"+filePath, query, false)
	if err != nil {
		return nil, err
	}
	if rows, ok := ArrayValue(body); ok {
		entries := make([]any, 0)
		for index, raw := range rows {
			if index >= 100 {
				break
			}
			entry, ok := ObjectValue(raw)
			if !ok {
				continue
			}
			entries = append(entries, map[string]any{
				"name": entry["name"],
				"path": entry["path"],
				"type": entry["type"],
				"size": entry["size"],
				"sha":  entry["sha"],
			})
		}
		return FormatJSON(map[string]any{"path": strings.TrimSpace(rawPath), "count": len(entries), "entries": entries}, a.maxChars), nil
	}
	object, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected Forgejo file response")
	}
	return FormatJSON(forgejoFileSummary(object, a.maxChars), a.maxChars), nil
}

func (a *forgejoAdapter) fileCreate(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	rawPath, err := StringArg(args, "path", "")
	if err != nil {
		return nil, err
	}
	content, err := StringArg(args, "content", "")
	if err != nil {
		return nil, err
	}
	rawMessage, err := StringArg(args, "message", "")
	if err != nil {
		return nil, err
	}
	branch, err := StringArg(args, "branch", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	filePath, err := forgejoFilePath(rawPath)
	if err != nil {
		return nil, err
	}
	if len([]byte(content)) > forgejoMaxFileBytes {
		return nil, NewValueError("content must be at most %d bytes", forgejoMaxFileBytes)
	}
	message, err := forgejoRequireText(rawMessage, "message", forgejoMaxCommitMessage)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{
		"content": base64.StdEncoding.EncodeToString([]byte(content)),
		"message": message,
	}
	if trimmed := strings.TrimSpace(branch); trimmed != "" {
		payload["branch"] = forgejoTruncateRunes(trimmed, 100)
	}
	created, err := a.send(ctx, token, http.MethodPost, path+"/contents/"+filePath, payload)
	if err != nil {
		return nil, err
	}
	return FormatJSON(forgejoFileWriteSummary(created), a.maxChars), nil
}

func (a *forgejoAdapter) fileUpdate(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	rawPath, err := StringArg(args, "path", "")
	if err != nil {
		return nil, err
	}
	content, err := StringArg(args, "content", "")
	if err != nil {
		return nil, err
	}
	rawMessage, err := StringArg(args, "message", "")
	if err != nil {
		return nil, err
	}
	rawSHA, err := StringArg(args, "sha", "")
	if err != nil {
		return nil, err
	}
	branch, err := StringArg(args, "branch", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	filePath, err := forgejoFilePath(rawPath)
	if err != nil {
		return nil, err
	}
	sha, err := forgejoRequireText(rawSHA, "sha", 64)
	if err != nil {
		return nil, err
	}
	if len([]byte(content)) > forgejoMaxFileBytes {
		return nil, NewValueError("content must be at most %d bytes", forgejoMaxFileBytes)
	}
	message, err := forgejoRequireText(rawMessage, "message", forgejoMaxCommitMessage)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{
		"content": base64.StdEncoding.EncodeToString([]byte(content)),
		"message": message,
		"sha":     sha,
	}
	if trimmed := strings.TrimSpace(branch); trimmed != "" {
		payload["branch"] = forgejoTruncateRunes(trimmed, 100)
	}
	updated, err := a.send(ctx, token, http.MethodPut, path+"/contents/"+filePath, payload)
	if err != nil {
		return nil, err
	}
	return FormatJSON(forgejoFileWriteSummary(updated), a.maxChars), nil
}

func (a *forgejoAdapter) fileDelete(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	rawPath, err := StringArg(args, "path", "")
	if err != nil {
		return nil, err
	}
	rawMessage, err := StringArg(args, "message", "")
	if err != nil {
		return nil, err
	}
	rawSHA, err := StringArg(args, "sha", "")
	if err != nil {
		return nil, err
	}
	branch, err := StringArg(args, "branch", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	filePath, err := forgejoFilePath(rawPath)
	if err != nil {
		return nil, err
	}
	sha, err := forgejoRequireText(rawSHA, "sha", 64)
	if err != nil {
		return nil, err
	}
	message, err := forgejoRequireText(rawMessage, "message", forgejoMaxCommitMessage)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{"message": message, "sha": sha}
	if trimmed := strings.TrimSpace(branch); trimmed != "" {
		payload["branch"] = forgejoTruncateRunes(trimmed, 100)
	}
	if _, err := a.send(ctx, token, http.MethodDelete, path+"/contents/"+filePath, payload); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"path": strings.TrimSpace(rawPath), "sha": strings.TrimSpace(rawSHA), "deleted": true}, a.maxChars), nil
}

func (a *forgejoAdapter) commitsList(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	rawLimit, err := IntArg(args, "limit", 10)
	if err != nil {
		return nil, err
	}
	rawPage, err := IntArg(args, "page", 1)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	page, err := forgejoPositiveInt(rawPage, "page", 1_000_000)
	if err != nil {
		return nil, err
	}
	size := forgejoClampLimit(rawLimit, 25)
	query := url.Values{"limit": {strconv.Itoa(size)}, "page": {strconv.Itoa(page)}}
	response, err := a.do(ctx, token, http.MethodGet, path+"/commits", query, nil, false)
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	body, err := response.JSON()
	if err != nil {
		return nil, err
	}
	rows, ok := ArrayValue(body)
	if !ok {
		return nil, NewValueError("unexpected Forgejo commits response")
	}
	commits := make([]any, 0, len(rows))
	for _, raw := range rows {
		commit, ok := ObjectValue(raw)
		if !ok {
			continue
		}
		commitInfo, _ := ObjectValue(commit["commit"])
		message, _ := ValueString(commitInfo["message"])
		committer, _ := ObjectValue(commitInfo["committer"])
		sha := ""
		if value, exists := commit["sha"]; exists {
			sha = PyString(value)
		}
		commits = append(commits, map[string]any{
			"sha":     sha,
			"message": forgejoFirstLine(message),
			"date":    committer["date"],
		})
	}
	result := map[string]any{"repo": owner + "/" + repo, "count": len(commits), "commits": commits}
	for key, value := range forgejoPageInfo(response, page, size, len(commits), nil) {
		result[key] = value
	}
	return FormatJSON(result, a.maxChars), nil
}

// ---------------------------------------------------------------------------
// Branches, tags, releases, trees, Actions reads
// ---------------------------------------------------------------------------

func (a *forgejoAdapter) readRepoList(ctx context.Context, token string, args map[string]any, suffix, collection string) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	rawPage, err := IntArg(args, "page", 1)
	if err != nil {
		return nil, err
	}
	rawLimit, err := IntArg(args, "limit", 30)
	if err != nil {
		return nil, err
	}
	return a.readRepoCollection(ctx, token, owner, repo, suffix, collection, rawPage, rawLimit, nil, false)
}

func (a *forgejoAdapter) readRepoObject(ctx context.Context, token string, args map[string]any, suffix string) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	rawPage, err := IntArg(args, "page", 1)
	if err != nil {
		return nil, err
	}
	rawLimit, err := IntArg(args, "limit", 30)
	if err != nil {
		return nil, err
	}
	return a.readRepoCollection(ctx, token, owner, repo, suffix, "", rawPage, rawLimit, nil, false)
}

func (a *forgejoAdapter) branchesList(ctx context.Context, token string, args map[string]any) (any, error) {
	return a.readRepoList(ctx, token, args, "/branches", "branches")
}

func (a *forgejoAdapter) tagsList(ctx context.Context, token string, args map[string]any) (any, error) {
	return a.readRepoList(ctx, token, args, "/tags", "tags")
}

func (a *forgejoAdapter) releasesList(ctx context.Context, token string, args map[string]any) (any, error) {
	return a.readRepoList(ctx, token, args, "/releases", "releases")
}

func (a *forgejoAdapter) treeEntriesList(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	rawSHA, err := StringArg(args, "sha", "")
	if err != nil {
		return nil, err
	}
	sha, err := forgejoRequireText(rawSHA, "sha", 200)
	if err != nil {
		return nil, &forgejoUncaughtError{Err: err}
	}
	recursive, err := BoolArg(args, "recursive", false)
	if err != nil {
		return nil, err
	}
	rawPage, err := IntArg(args, "page", 1)
	if err != nil {
		return nil, err
	}
	rawLimit, err := IntArg(args, "limit", 50)
	if err != nil {
		return nil, err
	}
	extra := url.Values{"recursive": {strconv.FormatBool(recursive)}}
	return a.readRepoCollection(ctx, token, owner, repo, "/git/trees/"+forgejoQuote(sha), "tree", rawPage, rawLimit, extra, true)
}

func (a *forgejoAdapter) actionsRunsList(ctx context.Context, token string, args map[string]any) (any, error) {
	return a.readRepoList(ctx, token, args, "/actions/runs", "workflow_runs")
}

func (a *forgejoAdapter) actionsRunGet(ctx context.Context, token string, args map[string]any) (any, error) {
	runID, err := forgejoPositiveInt(valueOrNil(args, "run_id"), "run_id", forgejoMaxInt)
	if err != nil {
		return nil, &forgejoUncaughtError{Err: err}
	}
	return a.readRepoObject(ctx, token, args, fmt.Sprintf("/actions/runs/%d", runID))
}

func (a *forgejoAdapter) actionsRunJobsList(ctx context.Context, token string, args map[string]any) (any, error) {
	runID, err := forgejoPositiveInt(valueOrNil(args, "run_id"), "run_id", forgejoMaxInt)
	if err != nil {
		return nil, &forgejoUncaughtError{Err: err}
	}
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	rawPage, err := IntArg(args, "page", 1)
	if err != nil {
		return nil, err
	}
	rawLimit, err := IntArg(args, "limit", 30)
	if err != nil {
		return nil, err
	}
	return a.readRepoCollection(ctx, token, owner, repo, fmt.Sprintf("/actions/runs/%d/jobs", runID), "jobs", rawPage, rawLimit, nil, false)
}

// ---------------------------------------------------------------------------
// Pull requests
// ---------------------------------------------------------------------------

func (a *forgejoAdapter) pullsList(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	state, err := StringArg(args, "state", "open")
	if err != nil {
		return nil, err
	}
	rawLimit, err := IntArg(args, "limit", 20)
	if err != nil {
		return nil, err
	}
	rawPage, err := IntArg(args, "page", 1)
	if err != nil {
		return nil, err
	}
	return a.pagedArrayWithResponse(ctx, token, owner, repo, "/pulls", "pull_requests", rawPage, rawLimit, 30,
		func(pr map[string]any) map[string]any { return forgejoPullSummary(pr, false) },
		url.Values{"state": {state}})
}

func (a *forgejoAdapter) pullGet(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	index, err := forgejoPositiveInt(valueOrNil(args, "index"), "index", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	body, err := a.get(ctx, token, fmt.Sprintf("%s/pulls/%d", path, index), nil, false)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected Forgejo pull request response")
	}
	return FormatJSON(forgejoPullSummary(object, true), a.maxChars), nil
}

func (a *forgejoAdapter) pullCreate(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	rawTitle, err := StringArg(args, "title", "")
	if err != nil {
		return nil, err
	}
	rawHead, err := StringArg(args, "head", "")
	if err != nil {
		return nil, err
	}
	rawBase, err := StringArg(args, "base", "")
	if err != nil {
		return nil, err
	}
	rawBody, err := StringArg(args, "body", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	title, err := forgejoRequireText(rawTitle, "title", forgejoMaxTitle)
	if err != nil {
		return nil, err
	}
	head, err := forgejoRequireText(rawHead, "head", 300)
	if err != nil {
		return nil, err
	}
	base, err := forgejoRequireText(rawBase, "base", 300)
	if err != nil {
		return nil, err
	}
	body, err := forgejoBoundedBody(rawBody, "body")
	if err != nil {
		return nil, err
	}
	payload := map[string]any{"title": title, "head": head, "base": base, "body": body}
	if assignees, present, err := forgejoArgList(args, "assignees"); err != nil {
		return nil, err
	} else if present && len(assignees) > 0 {
		logins, err := forgejoAssigneeLogins(args, "assignees")
		if err != nil {
			return nil, err
		}
		payload["assignees"] = logins
	}
	if rawLabels, present, err := forgejoArgList(args, "labels"); err != nil {
		return nil, err
	} else if present && len(rawLabels) > 0 {
		ids, err := forgejoLabelIDs(args, "labels")
		if err != nil {
			return nil, err
		}
		payload["labels"] = ids
	}
	if milestone, present, err := forgejoIntArgPresent(args, "milestone"); err != nil {
		return nil, err
	} else if present {
		cleaned, err := forgejoPositiveInt(milestone, "milestone", forgejoMaxInt)
		if err != nil {
			return nil, err
		}
		payload["milestone"] = cleaned
	}
	created, err := a.send(ctx, token, http.MethodPost, path+"/pulls", payload)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(created)
	var number, summary any = nil, created
	if ok {
		number = object["number"]
		summary = forgejoPullSummary(object, true)
	}
	return FormatJSON(map[string]any{"number": number, "pull_request": summary}, a.maxChars), nil
}

func (a *forgejoAdapter) pullUpdate(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	index, err := forgejoPositiveInt(valueOrNil(args, "index"), "index", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{}
	if value, ok := ArgPresent(args, "title"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("title must be a string")
		}
		cleaned, err := forgejoRequireText(text, "title", forgejoMaxTitle)
		if err != nil {
			return nil, err
		}
		payload["title"] = cleaned
	}
	if value, ok := ArgPresent(args, "body"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("body must be a string")
		}
		cleaned, err := forgejoBoundedBody(text, "body")
		if err != nil {
			return nil, err
		}
		payload["body"] = cleaned
	}
	state, err := StringArg(args, "state", "")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(state) != "" {
		cleaned := strings.ToLower(strings.TrimSpace(state))
		if cleaned != "open" && cleaned != "closed" {
			return nil, NewValueError("state must be 'open' or 'closed'")
		}
		payload["state"] = cleaned
	}
	base, err := StringArg(args, "base", "")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(base) != "" {
		cleaned, err := forgejoRequireText(base, "base", 300)
		if err != nil {
			return nil, err
		}
		payload["base"] = cleaned
	}
	if _, present, err := forgejoArgList(args, "assignees"); err != nil {
		return nil, err
	} else if present {
		logins, err := forgejoAssigneeLogins(args, "assignees")
		if err != nil {
			return nil, err
		}
		payload["assignees"] = logins
	}
	if _, present, err := forgejoArgList(args, "labels"); err != nil {
		return nil, err
	} else if present {
		ids, err := forgejoLabelIDs(args, "labels")
		if err != nil {
			return nil, err
		}
		payload["labels"] = ids
	}
	if milestone, present, err := forgejoIntArgPresent(args, "milestone"); err != nil {
		return nil, err
	} else if present {
		cleaned, err := forgejoPositiveInt(milestone, "milestone", forgejoMaxInt)
		if err != nil {
			return nil, err
		}
		payload["milestone"] = cleaned
	}
	if len(payload) == 0 {
		return nil, NewValueError("at least one field to update is required")
	}
	updated, err := a.send(ctx, token, http.MethodPatch, fmt.Sprintf("%s/pulls/%d", path, index), payload)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(updated)
	number := any(index)
	summary := any(updated)
	if ok {
		if value, exists := object["number"]; exists {
			number = value
		}
		summary = forgejoPullSummary(object, true)
	}
	return FormatJSON(map[string]any{"number": number, "pull_request": summary}, a.maxChars), nil
}

func (a *forgejoAdapter) pullFilesList(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	index, err := forgejoPositiveInt(valueOrNil(args, "index"), "index", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	rawLimit, err := IntArg(args, "limit", 20)
	if err != nil {
		return nil, err
	}
	rawPage, err := IntArg(args, "page", 1)
	if err != nil {
		return nil, err
	}
	return a.pagedArrayWithResponse(ctx, token, owner, repo, fmt.Sprintf("/pulls/%d/files", index), "files", rawPage, rawLimit, 50,
		forgejoChangedFileSummary, nil)
}

func (a *forgejoAdapter) pullDiffGet(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	index, err := forgejoPositiveInt(valueOrNil(args, "index"), "index", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	rawOffset, err := IntArg(args, "offset", 0)
	if err != nil {
		return nil, err
	}
	offset, err := forgejoNonNegativeInt(rawOffset, "offset")
	if err != nil {
		return nil, err
	}
	chunkSize, err := IntArg(args, "chunk_size", 0)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	response, err := a.do(ctx, token, http.MethodGet, fmt.Sprintf("%s/pulls/%d.diff", path, index), nil, nil, false)
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	runes := []rune(string(response.Body))
	truncatedFetch := false
	if len(runes) > forgejoMaxTextFetch {
		runes = runes[:forgejoMaxTextFetch]
		truncatedFetch = true
	}
	text := string(runes)
	budget := a.maxChars - 800
	if budget < 200 {
		budget = 200
	}
	size := budget
	if chunkSize > 0 {
		size = chunkSize
		if size < 200 {
			size = 200
		}
		if size > budget {
			size = budget
		}
	}
	result := map[string]any{
		"repo":            owner + "/" + repo,
		"index":           index,
		"truncated_fetch": truncatedFetch,
	}
	for key, value := range forgejoTextChunk(text, offset, size, "content") {
		result[key] = value
	}
	return FormatJSON(result, a.maxChars), nil
}

func (a *forgejoAdapter) pullMerge(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	index, err := forgejoPositiveInt(valueOrNil(args, "index"), "index", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	styleArg, err := StringArg(args, "do", "merge")
	if err != nil {
		return nil, err
	}
	titleField, err := StringArg(args, "merge_title_field", "")
	if err != nil {
		return nil, err
	}
	messageField, err := StringArg(args, "merge_message_field", "")
	if err != nil {
		return nil, err
	}
	deleteBranch, err := BoolArg(args, "delete_branch_after_merge", false)
	if err != nil {
		return nil, err
	}
	forceMerge, err := BoolArg(args, "force_merge", false)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	style := strings.ToLower(strings.TrimSpace(styleArg))
	if _, ok := forgejoMergeStyles[style]; !ok {
		return nil, NewValueError("do must be one of merge, rebase, rebase-merge, squash, fast-forward-only, manually-merged")
	}
	payload := map[string]any{"Do": style}
	if strings.TrimSpace(titleField) != "" {
		cleaned, err := forgejoRequireText(titleField, "merge_title_field", 255)
		if err != nil {
			return nil, err
		}
		payload["MergeTitleField"] = cleaned
	}
	if strings.TrimSpace(messageField) != "" {
		cleaned, err := forgejoBoundedBody(messageField, "merge_message_field")
		if err != nil {
			return nil, err
		}
		payload["MergeMessageField"] = cleaned
	}
	if deleteBranch {
		payload["delete_branch_after_merge"] = true
	}
	if forceMerge {
		payload["force_merge"] = true
	}
	if _, err := a.send(ctx, token, http.MethodPost, fmt.Sprintf("%s/pulls/%d/merge", path, index), payload); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"repo": owner + "/" + repo, "number": index, "do": style, "merged": true}, a.maxChars), nil
}

func (a *forgejoAdapter) pullReviewsList(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	index, err := forgejoPositiveInt(valueOrNil(args, "index"), "index", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	rawLimit, err := IntArg(args, "limit", 20)
	if err != nil {
		return nil, err
	}
	rawPage, err := IntArg(args, "page", 1)
	if err != nil {
		return nil, err
	}
	return a.pagedArrayWithResponse(ctx, token, owner, repo, fmt.Sprintf("/pulls/%d/reviews", index), "reviews", rawPage, rawLimit, 50,
		forgejoReviewSummary, nil)
}

func (a *forgejoAdapter) pullReviewCreate(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	index, err := forgejoPositiveInt(valueOrNil(args, "index"), "index", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	rawEvent, err := StringArg(args, "event", "")
	if err != nil {
		return nil, err
	}
	rawBody, err := StringArg(args, "body", "")
	if err != nil {
		return nil, err
	}
	rawCommit, err := StringArg(args, "commit_id", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	event := strings.ToUpper(strings.TrimSpace(rawEvent))
	if _, ok := forgejoReviewEvents[event]; !ok {
		return nil, NewValueError("event must be one of APPROVED, REQUEST_CHANGES, COMMENT, PENDING")
	}
	body, err := forgejoBoundedBody(rawBody, "body")
	if err != nil {
		return nil, err
	}
	payload := map[string]any{"event": event, "body": body}
	if strings.TrimSpace(rawCommit) != "" {
		cleaned, err := forgejoRequireText(rawCommit, "commit_id", 64)
		if err != nil {
			return nil, err
		}
		payload["commit_id"] = cleaned
	}
	created, err := a.send(ctx, token, http.MethodPost, fmt.Sprintf("%s/pulls/%d/reviews", path, index), payload)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(created)
	var id, summary any = nil, created
	if ok {
		id = object["id"]
		summary = forgejoReviewSummary(object)
	}
	return FormatJSON(map[string]any{"id": id, "review": summary}, a.maxChars), nil
}

// ---------------------------------------------------------------------------
// Labels
// ---------------------------------------------------------------------------

func (a *forgejoAdapter) labelsList(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	rawLimit, err := IntArg(args, "limit", 30)
	if err != nil {
		return nil, err
	}
	rawPage, err := IntArg(args, "page", 1)
	if err != nil {
		return nil, err
	}
	return a.pagedArrayWithResponse(ctx, token, owner, repo, "/labels", "labels", rawPage, rawLimit, 50, forgejoLabelSummary, nil)
}

func forgejoCleanLabelColor(value string) (string, error) {
	cleaned, err := forgejoRequireText(value, "color", 32)
	if err != nil {
		return "", err
	}
	if !forgejoLabelColorPattern.MatchString(cleaned) {
		return "", NewValueError("color must be a six-digit hex value, e.g. #00aabb")
	}
	return cleaned, nil
}

func (a *forgejoAdapter) labelCreate(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	rawName, err := StringArg(args, "name", "")
	if err != nil {
		return nil, err
	}
	rawColor, err := StringArg(args, "color", "")
	if err != nil {
		return nil, err
	}
	rawDescription, err := StringArg(args, "description", "")
	if err != nil {
		return nil, err
	}
	exclusive, err := BoolArg(args, "exclusive", false)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	name, err := forgejoRequireText(rawName, "name", 100)
	if err != nil {
		return nil, err
	}
	color, err := forgejoCleanLabelColor(rawColor)
	if err != nil {
		return nil, err
	}
	description, err := forgejoBoundedBody(rawDescription, "description")
	if err != nil {
		return nil, err
	}
	payload := map[string]any{
		"name":        name,
		"color":       color,
		"description": description,
		"exclusive":   exclusive,
	}
	created, err := a.send(ctx, token, http.MethodPost, path+"/labels", payload)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(created)
	var id, summary any = nil, created
	if ok {
		id = object["id"]
		summary = forgejoLabelSummary(object)
	}
	return FormatJSON(map[string]any{"id": id, "label": summary}, a.maxChars), nil
}

func (a *forgejoAdapter) labelUpdate(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	labelID, err := forgejoPositiveInt(valueOrNil(args, "label_id"), "label_id", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{}
	if value, ok := ArgPresent(args, "name"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("name must be a string")
		}
		cleaned, err := forgejoRequireText(text, "name", 100)
		if err != nil {
			return nil, err
		}
		payload["name"] = cleaned
	}
	if value, ok := ArgPresent(args, "color"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("color must be a string")
		}
		cleaned, err := forgejoCleanLabelColor(text)
		if err != nil {
			return nil, err
		}
		payload["color"] = cleaned
	}
	if value, ok := ArgPresent(args, "description"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("description must be a string")
		}
		cleaned, err := forgejoBoundedBody(text, "description")
		if err != nil {
			return nil, err
		}
		payload["description"] = cleaned
	}
	if flag, present, err := BoolArgPresent(args, "exclusive"); err != nil {
		return nil, err
	} else if present {
		payload["exclusive"] = flag
	}
	if len(payload) == 0 {
		return nil, NewValueError("at least one field to update is required")
	}
	updated, err := a.send(ctx, token, http.MethodPatch, fmt.Sprintf("%s/labels/%d", path, labelID), payload)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(updated)
	id := any(labelID)
	summary := any(updated)
	if ok {
		if value, exists := object["id"]; exists {
			id = value
		}
		summary = forgejoLabelSummary(object)
	}
	return FormatJSON(map[string]any{"id": id, "label": summary}, a.maxChars), nil
}

func (a *forgejoAdapter) labelDelete(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	labelID, err := forgejoPositiveInt(valueOrNil(args, "label_id"), "label_id", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	response, err := a.do(ctx, token, http.MethodDelete, fmt.Sprintf("%s/labels/%d", path, labelID), nil, nil, true)
	if err != nil {
		return nil, err
	}
	if err := forgejoWriteError(response); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"repo": strings.TrimSpace(owner) + "/" + strings.TrimSpace(repo), "id": labelID, "deleted": true}, a.maxChars), nil
}

func (a *forgejoAdapter) issueLabelsList(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	index, err := forgejoPositiveInt(valueOrNil(args, "index"), "index", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	body, err := a.get(ctx, token, fmt.Sprintf("%s/issues/%d/labels", path, index), nil, false)
	if err != nil {
		return nil, err
	}
	rows, ok := ArrayValue(body)
	if !ok {
		return nil, NewValueError("unexpected Forgejo labels response")
	}
	labels := make([]any, 0, len(rows))
	for _, raw := range rows {
		if label, ok := ObjectValue(raw); ok {
			labels = append(labels, forgejoLabelSummary(label))
		}
	}
	return FormatJSON(map[string]any{"repo": owner + "/" + repo, "count": len(labels), "labels": labels}, a.maxChars), nil
}

func (a *forgejoAdapter) issueLabelWrite(ctx context.Context, token string, args map[string]any, method string) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	index, err := forgejoPositiveInt(valueOrNil(args, "index"), "index", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	ids, err := forgejoLabelIDs(args, "labels")
	if err != nil {
		return nil, err
	}
	body, err := a.send(ctx, token, method, fmt.Sprintf("%s/issues/%d/labels", path, index), map[string]any{"labels": ids})
	if err != nil {
		return nil, err
	}
	rows, ok := ArrayValue(body)
	if !ok {
		return nil, NewValueError("unexpected Forgejo labels response")
	}
	labels := make([]any, 0, len(rows))
	for _, raw := range rows {
		if label, ok := ObjectValue(raw); ok {
			labels = append(labels, forgejoLabelSummary(label))
		}
	}
	return FormatJSON(map[string]any{"repo": owner + "/" + repo, "count": len(labels), "labels": labels}, a.maxChars), nil
}

func (a *forgejoAdapter) issueLabelAdd(ctx context.Context, token string, args map[string]any) (any, error) {
	return a.issueLabelWrite(ctx, token, args, http.MethodPost)
}

func (a *forgejoAdapter) issueLabelsReplace(ctx context.Context, token string, args map[string]any) (any, error) {
	return a.issueLabelWrite(ctx, token, args, http.MethodPut)
}

func (a *forgejoAdapter) issueLabelRemove(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	index, err := forgejoPositiveInt(valueOrNil(args, "index"), "index", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	labelID, err := forgejoPositiveInt(valueOrNil(args, "label_id"), "label_id", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	response, err := a.do(ctx, token, http.MethodDelete, fmt.Sprintf("%s/issues/%d/labels/%d", path, index, labelID), nil, nil, true)
	if err != nil {
		return nil, err
	}
	if err := forgejoWriteError(response); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"repo": strings.TrimSpace(owner) + "/" + strings.TrimSpace(repo), "index": index, "label_id": labelID, "deleted": true}, a.maxChars), nil
}

// ---------------------------------------------------------------------------
// Milestones
// ---------------------------------------------------------------------------

func (a *forgejoAdapter) milestonesList(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	state, err := StringArg(args, "state", "open")
	if err != nil {
		return nil, err
	}
	rawLimit, err := IntArg(args, "limit", 30)
	if err != nil {
		return nil, err
	}
	rawPage, err := IntArg(args, "page", 1)
	if err != nil {
		return nil, err
	}
	return a.pagedArrayWithResponse(ctx, token, owner, repo, "/milestones", "milestones", rawPage, rawLimit, 50,
		forgejoMilestoneSummary, url.Values{"state": {state}})
}

func (a *forgejoAdapter) milestoneGet(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	milestoneID, err := forgejoPositiveInt(valueOrNil(args, "milestone_id"), "milestone_id", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	body, err := a.get(ctx, token, fmt.Sprintf("%s/milestones/%d", path, milestoneID), nil, false)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected Forgejo milestone response")
	}
	return FormatJSON(forgejoMilestoneSummary(object), a.maxChars), nil
}

func (a *forgejoAdapter) milestoneCreate(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	rawTitle, err := StringArg(args, "title", "")
	if err != nil {
		return nil, err
	}
	rawDescription, err := StringArg(args, "description", "")
	if err != nil {
		return nil, err
	}
	dueOn, err := StringArg(args, "due_on", "")
	if err != nil {
		return nil, err
	}
	state, err := StringArg(args, "state", "")
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	title, err := forgejoRequireText(rawTitle, "title", 200)
	if err != nil {
		return nil, err
	}
	description, err := forgejoBoundedBody(rawDescription, "description")
	if err != nil {
		return nil, err
	}
	payload := map[string]any{"title": title, "description": description}
	if strings.TrimSpace(dueOn) != "" {
		cleaned, err := forgejoRequireText(dueOn, "due_on", 64)
		if err != nil {
			return nil, err
		}
		payload["due_on"] = cleaned
	}
	if strings.TrimSpace(state) != "" {
		cleaned := strings.ToLower(strings.TrimSpace(state))
		if cleaned != "open" && cleaned != "closed" {
			return nil, NewValueError("state must be 'open' or 'closed'")
		}
		payload["state"] = cleaned
	}
	created, err := a.send(ctx, token, http.MethodPost, path+"/milestones", payload)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(created)
	var id, summary any = nil, created
	if ok {
		id = object["id"]
		summary = forgejoMilestoneSummary(object)
	}
	return FormatJSON(map[string]any{"id": id, "milestone": summary}, a.maxChars), nil
}

func (a *forgejoAdapter) milestoneUpdate(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	milestoneID, err := forgejoPositiveInt(valueOrNil(args, "milestone_id"), "milestone_id", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{}
	if value, ok := ArgPresent(args, "title"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("title must be a string")
		}
		cleaned, err := forgejoRequireText(text, "title", 200)
		if err != nil {
			return nil, err
		}
		payload["title"] = cleaned
	}
	if value, ok := ArgPresent(args, "description"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("description must be a string")
		}
		cleaned, err := forgejoBoundedBody(text, "description")
		if err != nil {
			return nil, err
		}
		payload["description"] = cleaned
	}
	dueOn, err := StringArg(args, "due_on", "")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(dueOn) != "" {
		cleaned, err := forgejoRequireText(dueOn, "due_on", 64)
		if err != nil {
			return nil, err
		}
		payload["due_on"] = cleaned
	}
	state, err := StringArg(args, "state", "")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(state) != "" {
		cleaned := strings.ToLower(strings.TrimSpace(state))
		if cleaned != "open" && cleaned != "closed" {
			return nil, NewValueError("state must be 'open' or 'closed'")
		}
		payload["state"] = cleaned
	}
	if len(payload) == 0 {
		return nil, NewValueError("at least one field to update is required")
	}
	updated, err := a.send(ctx, token, http.MethodPatch, fmt.Sprintf("%s/milestones/%d", path, milestoneID), payload)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(updated)
	id := any(milestoneID)
	summary := any(updated)
	if ok {
		if value, exists := object["id"]; exists {
			id = value
		}
		summary = forgejoMilestoneSummary(object)
	}
	return FormatJSON(map[string]any{"id": id, "milestone": summary}, a.maxChars), nil
}

func (a *forgejoAdapter) milestoneDelete(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	milestoneID, err := forgejoPositiveInt(valueOrNil(args, "milestone_id"), "milestone_id", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	response, err := a.do(ctx, token, http.MethodDelete, fmt.Sprintf("%s/milestones/%d", path, milestoneID), nil, nil, true)
	if err != nil {
		return nil, err
	}
	if err := forgejoWriteError(response); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"repo": strings.TrimSpace(owner) + "/" + strings.TrimSpace(repo), "id": milestoneID, "deleted": true}, a.maxChars), nil
}

// ---------------------------------------------------------------------------
// Releases
// ---------------------------------------------------------------------------

func (a *forgejoAdapter) releaseCreate(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	rawTag, err := StringArg(args, "tag_name", "")
	if err != nil {
		return nil, err
	}
	rawName, err := StringArg(args, "name", "")
	if err != nil {
		return nil, err
	}
	rawBody, err := StringArg(args, "body", "")
	if err != nil {
		return nil, err
	}
	targetCommitish, err := StringArg(args, "target_commitish", "")
	if err != nil {
		return nil, err
	}
	draft, err := BoolArg(args, "draft", false)
	if err != nil {
		return nil, err
	}
	prerelease, err := BoolArg(args, "prerelease", false)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	tagName, err := forgejoRequireText(rawTag, "tag_name", 200)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(rawTag)
	if strings.TrimSpace(rawName) != "" {
		name, err = forgejoRequireText(rawName, "name", 200)
		if err != nil {
			return nil, err
		}
	}
	body, err := forgejoBoundedBody(rawBody, "body")
	if err != nil {
		return nil, err
	}
	payload := map[string]any{
		"tag_name":   tagName,
		"name":       name,
		"body":       body,
		"draft":      draft,
		"prerelease": prerelease,
	}
	if strings.TrimSpace(targetCommitish) != "" {
		cleaned, err := forgejoRequireText(targetCommitish, "target_commitish", 200)
		if err != nil {
			return nil, err
		}
		payload["target_commitish"] = cleaned
	}
	created, err := a.send(ctx, token, http.MethodPost, path+"/releases", payload)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(created)
	var id, summary any = nil, created
	if ok {
		id = object["id"]
		summary = forgejoReleaseSummary(object)
	}
	return FormatJSON(map[string]any{"id": id, "release": summary}, a.maxChars), nil
}

func (a *forgejoAdapter) releaseUpdate(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	releaseID, err := forgejoPositiveInt(valueOrNil(args, "release_id"), "release_id", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{}
	if value, ok := ArgPresent(args, "tag_name"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("tag_name must be a string")
		}
		cleaned, err := forgejoRequireText(text, "tag_name", 200)
		if err != nil {
			return nil, err
		}
		payload["tag_name"] = cleaned
	}
	if value, ok := ArgPresent(args, "name"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("name must be a string")
		}
		cleaned, err := forgejoRequireText(text, "name", 200)
		if err != nil {
			return nil, err
		}
		payload["name"] = cleaned
	}
	if value, ok := ArgPresent(args, "body"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("body must be a string")
		}
		cleaned, err := forgejoBoundedBody(text, "body")
		if err != nil {
			return nil, err
		}
		payload["body"] = cleaned
	}
	if value, ok := ArgPresent(args, "target_commitish"); ok {
		text, ok := ValueString(value)
		if !ok {
			return nil, NewValueError("target_commitish must be a string")
		}
		cleaned, err := forgejoRequireText(text, "target_commitish", 200)
		if err != nil {
			return nil, err
		}
		payload["target_commitish"] = cleaned
	}
	if flag, present, err := BoolArgPresent(args, "draft"); err != nil {
		return nil, err
	} else if present {
		payload["draft"] = flag
	}
	if flag, present, err := BoolArgPresent(args, "prerelease"); err != nil {
		return nil, err
	} else if present {
		payload["prerelease"] = flag
	}
	if len(payload) == 0 {
		return nil, NewValueError("at least one field to update is required")
	}
	updated, err := a.send(ctx, token, http.MethodPatch, fmt.Sprintf("%s/releases/%d", path, releaseID), payload)
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(updated)
	id := any(releaseID)
	summary := any(updated)
	if ok {
		if value, exists := object["id"]; exists {
			id = value
		}
		summary = forgejoReleaseSummary(object)
	}
	return FormatJSON(map[string]any{"id": id, "release": summary}, a.maxChars), nil
}

func (a *forgejoAdapter) releaseDelete(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	releaseID, err := forgejoPositiveInt(valueOrNil(args, "release_id"), "release_id", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	response, err := a.do(ctx, token, http.MethodDelete, fmt.Sprintf("%s/releases/%d", path, releaseID), nil, nil, true)
	if err != nil {
		return nil, err
	}
	if err := forgejoWriteError(response); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"repo": strings.TrimSpace(owner) + "/" + strings.TrimSpace(repo), "id": releaseID, "deleted": true}, a.maxChars), nil
}

// ---------------------------------------------------------------------------
// Actions job log and rerun
// ---------------------------------------------------------------------------

func (a *forgejoAdapter) actionsJobLogGet(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	jobID, err := forgejoPositiveInt(valueOrNil(args, "job_id"), "job_id", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	rawOffset, err := IntArg(args, "offset", 0)
	if err != nil {
		return nil, err
	}
	offset, err := forgejoNonNegativeInt(rawOffset, "offset")
	if err != nil {
		return nil, err
	}
	chunkSize, err := IntArg(args, "chunk_size", 0)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	response, err := a.do(ctx, token, http.MethodGet, fmt.Sprintf("%s/actions/jobs/%d/logs", path, jobID), nil, nil, false)
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	runes := []rune(string(response.Body))
	truncatedFetch := false
	if len(runes) > forgejoMaxTextFetch {
		runes = runes[:forgejoMaxTextFetch]
		truncatedFetch = true
	}
	text := string(runes)
	budget := a.maxChars - 800
	if budget < 200 {
		budget = 200
	}
	size := budget
	if chunkSize > 0 {
		size = chunkSize
		if size < 200 {
			size = 200
		}
		if size > budget {
			size = budget
		}
	}
	result := map[string]any{
		"repo":            owner + "/" + repo,
		"job_id":          jobID,
		"truncated_fetch": truncatedFetch,
	}
	for key, value := range forgejoTextChunk(text, offset, size, "content") {
		result[key] = value
	}
	return FormatJSON(result, a.maxChars), nil
}

func (a *forgejoAdapter) actionsJobRerun(ctx context.Context, token string, args map[string]any) (any, error) {
	owner, err := StringArg(args, "owner", "")
	if err != nil {
		return nil, err
	}
	repo, err := StringArg(args, "repo", "")
	if err != nil {
		return nil, err
	}
	jobID, err := forgejoPositiveInt(valueOrNil(args, "job_id"), "job_id", forgejoMaxInt)
	if err != nil {
		return nil, err
	}
	path, err := forgejoRepoBase(owner, repo)
	if err != nil {
		return nil, err
	}
	response, err := a.do(ctx, token, http.MethodPost, fmt.Sprintf("%s/actions/jobs/%d/rerun", path, jobID), nil, nil, true)
	if err != nil {
		return nil, err
	}
	if err := forgejoWriteError(response); err != nil {
		return nil, err
	}
	return FormatJSON(map[string]any{"repo": strings.TrimSpace(owner) + "/" + strings.TrimSpace(repo), "job_id": jobID, "rerun_started": true}, a.maxChars), nil
}

// ---------------------------------------------------------------------------
// Registration
// ---------------------------------------------------------------------------

type forgejoToolSpec struct {
	name        string
	description string
	prefix      string
	readOnly    bool
	destructive bool
	idempotent  bool
	openWorld   bool
	required    []string
	properties  map[string]any
	handler     func(*forgejoAdapter, context.Context, string, map[string]any) (any, error)
	precheck    func(map[string]any) (any, bool, error)
	transfer    *TransferInfo
}

func forgejoIntArray(description string, nullable bool) map[string]any {
	kind := any("array")
	if nullable {
		kind = []string{"array", "null"}
	}
	return map[string]any{
		"type":        kind,
		"description": description,
		"items":       map[string]any{"type": "integer"},
	}
}

func forgejoStateCheck(args map[string]any, field, defaultState, prefix string) (any, bool, error) {
	state, err := StringArg(args, field, defaultState)
	if err != nil {
		return nil, false, nil
	}
	if state != "open" && state != "closed" && state != "all" {
		return prefix + ": state must be open, closed, or all", true, nil
	}
	return nil, false, nil
}

// RegisterForgejo ports the admin-only Forgejo adapter.
func RegisterForgejo(cat *catalog.Catalog, cfg *config.AppConfig, credStore store.CredentialStore, httpClient *http.Client) *catalog.Catalog {
	RegisterCredentialSpec("forgejo", "Forgejo", "token")
	if cfg == nil || !ForgejoEnabled(cfg, credStore) {
		return cat
	}
	adapter := &forgejoAdapter{
		cfg:      cfg,
		creds:    credStore,
		client:   httpClient,
		base:     ServiceBaseURL(cfg, "forgejo"),
		maxChars: MaxChars(cfg),
	}
	releaseAssetInfo := TransferInfo{
		Service:       "forgejo",
		Kind:          "release_asset",
		Domain:        "ops",
		Upload:        true,
		MaxUploadSize: forgejoReleaseAssetMaxBytes,
		Params: map[string]string{
			"owner":      "repository owner (required)",
			"repo":       "repository name (required)",
			"release_id": "release id the asset is attached to (required)",
			"name":       "asset display name (optional; defaults to the upload filename)",
		},
	}
	specs := forgejoToolSpecs(releaseAssetInfo)
	tools := make([]catalog.ToolDef, 0, len(specs))
	for _, spec := range specs {
		spec := spec
		tools = append(tools, Tool(spec.name, spec.description, spec.readOnly, spec.destructive, spec.idempotent, spec.openWorld,
			SchemaObject(spec.required, spec.properties), func(ctx context.Context, args map[string]any) (any, error) {
				if err := RequireAdmin(ctx); err != nil {
					return nil, err
				}
				if spec.transfer != nil {
					return BuildTransferInfoJSON(*spec.transfer), nil
				}
				if spec.precheck != nil {
					value, handled, err := spec.precheck(args)
					if err != nil {
						var uncaught *forgejoUncaughtError
						if errors.As(err, &uncaught) {
							return nil, uncaught.Err
						}
						return nil, err
					}
					if handled {
						return value, nil
					}
				}
				token, err := adapter.credentials(ctx)
				if err != nil {
					return nil, err
				}
				value, err := spec.handler(adapter, ctx, token, args)
				if err != nil {
					var uncaught *forgejoUncaughtError
					if errors.As(err, &uncaught) {
						return nil, uncaught.Err
					}
					if valueErr, ok := err.(*ValueError); ok {
						return spec.prefix + ": " + valueErr.Error(), nil
					}
					return spec.prefix + ": " + limits.SanitizeError(err, token), nil
				}
				return value, nil
			}))
	}
	return AppendTools(cat, tools...)
}

func forgejoToolSpecs(releaseAssetInfo TransferInfo) []forgejoToolSpec {
	return []forgejoToolSpec{
		{name: "forgejo_repos_list", description: "List Forgejo repositories visible to the logged-in admin user (admin-only, read-only).", prefix: "Error listing Forgejo repos", readOnly: true, idempotent: true, openWorld: true, required: []string{}, properties: map[string]any{
			"limit": PropIntDefault("Page size (1..50).", 30),
			"page":  PropIntDefault("1-based page number.", 1),
		}, handler: (*forgejoAdapter).reposList},
		{name: "forgejo_repo_get", description: "Get one Forgejo repository by owner and repo name (admin-only, read-only).", prefix: "Error reading Forgejo repo", readOnly: true, idempotent: true, required: []string{"owner", "repo"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
		}, handler: (*forgejoAdapter).repoGet},
		{name: "forgejo_repo_create", description: "Create a repository owned by the Forgejo token user (admin-only, write).", openWorld: true, prefix: "Error creating Forgejo repo", required: []string{"name"}, properties: map[string]any{
			"name":           PropString("Repository name (no path separators)."),
			"description":    PropStringDefault("Repository description.", ""),
			"private":        PropBoolDefault("Create a private repository.", true),
			"auto_init":      PropBoolDefault("Initialize with a README and first commit.", true),
			"default_branch": PropStringDefault("Optional default branch name.", ""),
		}, handler: (*forgejoAdapter).repoCreate},
		{name: "forgejo_repo_update", description: "Edit a Forgejo repository's description, visibility, archive state or default branch (write).", openWorld: true, prefix: "Error editing Forgejo repo", destructive: true, idempotent: true, required: []string{"owner", "repo"}, properties: map[string]any{
			"owner":          PropString("Repository owner."),
			"repo":           PropString("Repository name."),
			"description":    PropStringNull("Replacement description."),
			"private":        PropBoolNull("Replacement visibility."),
			"archived":       PropBoolNull("Replacement archive state."),
			"default_branch": PropStringNull("Replacement default branch."),
		}, handler: (*forgejoAdapter).repoUpdate},
		{name: "forgejo_repo_delete", description: "Delete a Forgejo repository (admin-only; requires repo ownership, write).", openWorld: true, prefix: "Error deleting Forgejo repo", destructive: true, idempotent: true, required: []string{"owner", "repo"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
		}, handler: (*forgejoAdapter).repoDelete},
		{name: "forgejo_issues_list", description: "List issues/PRs in a Forgejo repository (admin-only, read-only).", prefix: "Error listing Forgejo issues", readOnly: true, idempotent: true, openWorld: true, required: []string{"owner", "repo"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"state": PropStringDefault("open, closed, or all.", "open"),
			"limit": PropIntDefault("Page size (1..30).", 20),
			"page":  PropIntDefault("1-based page number.", 1),
		}, handler: (*forgejoAdapter).issuesList},
		{name: "forgejo_issue_get", description: "Get one Forgejo issue/PR by index (admin-only, read-only).", prefix: "Error reading Forgejo issue", readOnly: true, idempotent: true, required: []string{"owner", "repo", "index"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"index": PropInt("Issue index."),
		}, handler: (*forgejoAdapter).issueGet},
		{name: "forgejo_issue_create", description: "Create a Forgejo issue in a repository (admin-only, write).", openWorld: true, prefix: "Error creating Forgejo issue", required: []string{"owner", "repo", "title"}, properties: map[string]any{
			"owner":  PropString("Repository owner."),
			"repo":   PropString("Repository name."),
			"title":  PropString("Issue title."),
			"body":   PropStringDefault("Issue body.", ""),
			"labels": forgejoIntArray("Optional label IDs.", true),
		}, handler: (*forgejoAdapter).issueCreate},
		{name: "forgejo_issue_update", description: "Edit or open/close a Forgejo issue (admin-only, write).", openWorld: true, prefix: "Error editing Forgejo issue", destructive: true, idempotent: true, required: []string{"owner", "repo", "index"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"index": PropInt("Issue index."),
			"title": PropStringNull("Replacement title."),
			"body":  PropStringNull("Replacement body."),
			"state": PropStringDefault("open or closed; empty leaves it unchanged.", ""),
		}, handler: (*forgejoAdapter).issueUpdate},
		{name: "forgejo_issue_delete", description: "Delete a Forgejo issue (admin-only; requires repository admin, write).", openWorld: true, prefix: "Error deleting Forgejo issue", destructive: true, idempotent: true, required: []string{"owner", "repo", "index"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"index": PropInt("Issue index."),
		}, handler: (*forgejoAdapter).issueDelete},
		{name: "forgejo_issue_comment_create", description: "Create a comment on a Forgejo issue (admin-only, write).", openWorld: true, prefix: "Error creating Forgejo issue comment", required: []string{"owner", "repo", "index", "body"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"index": PropInt("Issue index."),
			"body":  PropString("Comment body."),
		}, handler: (*forgejoAdapter).issueCommentCreate},
		{name: "forgejo_issue_comment_update", description: "Edit a Forgejo issue comment by comment id (admin-only, write).", openWorld: true, prefix: "Error editing Forgejo issue comment", destructive: true, idempotent: true, required: []string{"owner", "repo", "comment_id", "body"}, properties: map[string]any{
			"owner":      PropString("Repository owner."),
			"repo":       PropString("Repository name."),
			"comment_id": PropInt("Comment ID."),
			"body":       PropString("Replacement comment body."),
		}, handler: (*forgejoAdapter).issueCommentUpdate},
		{name: "forgejo_issue_comment_delete", description: "Delete a Forgejo issue comment by comment id (admin-only, write).", openWorld: true, prefix: "Error deleting Forgejo issue comment", destructive: true, idempotent: true, required: []string{"owner", "repo", "comment_id"}, properties: map[string]any{
			"owner":      PropString("Repository owner."),
			"repo":       PropString("Repository name."),
			"comment_id": PropInt("Comment ID."),
		}, handler: (*forgejoAdapter).issueCommentDelete},
		{name: "forgejo_file_get", description: "Read a Forgejo repository file (or list a directory) by path (admin-only, read-only).", prefix: "Error reading Forgejo file", readOnly: true, idempotent: true, required: []string{"owner", "repo", "path"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"path":  PropString("File or directory path."),
			"ref":   PropStringDefault("Optional branch, tag or commit.", ""),
		}, handler: (*forgejoAdapter).fileGet},
		{name: "forgejo_file_create", description: "Create a file in a Forgejo repository with base64-encoded content (admin-only, write).", openWorld: true, prefix: "Error creating Forgejo file", required: []string{"owner", "repo", "path", "content", "message"}, properties: map[string]any{
			"owner":   PropString("Repository owner."),
			"repo":    PropString("Repository name."),
			"path":    PropString("File path."),
			"content": PropString("Plain-text file content (at most 100000 bytes)."),
			"message": PropString("Commit message."),
			"branch":  PropStringDefault("Optional target branch.", ""),
		}, handler: (*forgejoAdapter).fileCreate},
		{name: "forgejo_file_update", description: "Update a Forgejo file using the current blob SHA (admin-only, write).", openWorld: true, prefix: "Error updating Forgejo file", destructive: true, required: []string{"owner", "repo", "path", "content", "message", "sha"}, properties: map[string]any{
			"owner":   PropString("Repository owner."),
			"repo":    PropString("Repository name."),
			"path":    PropString("File path."),
			"content": PropString("Plain-text file content (at most 100000 bytes)."),
			"message": PropString("Commit message."),
			"sha":     PropString("Current blob SHA."),
			"branch":  PropStringDefault("Optional target branch.", ""),
		}, handler: (*forgejoAdapter).fileUpdate},
		{name: "forgejo_file_delete", description: "Delete a Forgejo file using the current blob SHA (admin-only, write).", openWorld: true, prefix: "Error deleting Forgejo file", destructive: true, idempotent: true, required: []string{"owner", "repo", "path", "message", "sha"}, properties: map[string]any{
			"owner":   PropString("Repository owner."),
			"repo":    PropString("Repository name."),
			"path":    PropString("File path."),
			"message": PropString("Commit message."),
			"sha":     PropString("Current blob SHA."),
			"branch":  PropStringDefault("Optional target branch.", ""),
		}, handler: (*forgejoAdapter).fileDelete},
		{name: "forgejo_commits_list", description: "List recent commits in a Forgejo repository (admin-only, read-only).", prefix: "Error listing Forgejo commits", readOnly: true, idempotent: true, openWorld: true, required: []string{"owner", "repo"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"limit": PropIntDefault("Page size (1..25).", 10),
			"page":  PropIntDefault("1-based page number.", 1),
		}, handler: (*forgejoAdapter).commitsList},
		{name: "forgejo_branches_list", description: "List repository branches and their commit metadata (admin-only).", prefix: "Error reading Forgejo", readOnly: true, idempotent: true, required: []string{"owner", "repo"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"page":  PropIntDefault("1-based page number.", 1),
			"limit": PropIntDefault("Page size (1..100).", 30),
		}, handler: (*forgejoAdapter).branchesList},
		{name: "forgejo_tags_list", description: "List repository tags with their commit targets (admin-only).", prefix: "Error reading Forgejo", readOnly: true, idempotent: true, required: []string{"owner", "repo"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"page":  PropIntDefault("1-based page number.", 1),
			"limit": PropIntDefault("Page size (1..100).", 30),
		}, handler: (*forgejoAdapter).tagsList},
		{name: "forgejo_releases_list", description: "List releases and release asset metadata; does not download assets (admin-only).", prefix: "Error reading Forgejo", readOnly: true, idempotent: true, required: []string{"owner", "repo"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"page":  PropIntDefault("1-based page number.", 1),
			"limit": PropIntDefault("Page size (1..100).", 30),
		}, handler: (*forgejoAdapter).releasesList},
		{name: "forgejo_tree_entries_list", description: "List a Git tree's file paths/types/blob SHAs, preserving tree truncation and paging metadata.", prefix: "Error reading Forgejo", readOnly: true, idempotent: true, required: []string{"owner", "repo", "sha"}, properties: map[string]any{
			"owner":     PropString("Repository owner."),
			"repo":      PropString("Repository name."),
			"sha":       PropString("Tree SHA."),
			"recursive": PropBoolDefault("Recurse into subdirectories.", false),
			"page":      PropIntDefault("1-based page number.", 1),
			"limit":     PropIntDefault("Page size (1..100).", 50),
		}, handler: (*forgejoAdapter).treeEntriesList, precheck: func(args map[string]any) (any, bool, error) {
			sha, err := StringArg(args, "sha", "")
			if err != nil {
				return nil, false, &forgejoUncaughtError{Err: err}
			}
			if _, err := forgejoRequireText(sha, "sha", 200); err != nil {
				return nil, false, &forgejoUncaughtError{Err: err}
			}
			return nil, false, nil
		}},
		{name: "forgejo_actions_runs_list", description: "List Actions workflow runs with status/conclusion (admin-only).", prefix: "Error reading Forgejo", readOnly: true, idempotent: true, required: []string{"owner", "repo"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"page":  PropIntDefault("1-based page number.", 1),
			"limit": PropIntDefault("Page size (1..100).", 30),
		}, handler: (*forgejoAdapter).actionsRunsList},
		{name: "forgejo_actions_run_get", description: "Read one Actions run's status, conclusion and metadata (admin-only).", prefix: "Error reading Forgejo", readOnly: true, idempotent: true, required: []string{"owner", "repo", "run_id"}, properties: map[string]any{
			"owner":  PropString("Repository owner."),
			"repo":   PropString("Repository name."),
			"run_id": PropInt("Workflow run ID."),
		}, handler: (*forgejoAdapter).actionsRunGet, precheck: func(args map[string]any) (any, bool, error) {
			if _, err := forgejoPositiveInt(valueOrNil(args, "run_id"), "run_id", forgejoMaxInt); err != nil {
				return nil, false, &forgejoUncaughtError{Err: err}
			}
			return nil, false, nil
		}},
		{name: "forgejo_actions_run_jobs_list", description: "List jobs and step statuses for one Actions run; does not read job logs (admin-only).", prefix: "Error reading Forgejo", readOnly: true, idempotent: true, required: []string{"owner", "repo", "run_id"}, properties: map[string]any{
			"owner":  PropString("Repository owner."),
			"repo":   PropString("Repository name."),
			"run_id": PropInt("Workflow run ID."),
			"page":   PropIntDefault("1-based page number.", 1),
			"limit":  PropIntDefault("Page size (1..100).", 30),
		}, handler: (*forgejoAdapter).actionsRunJobsList, precheck: func(args map[string]any) (any, bool, error) {
			if _, err := forgejoPositiveInt(valueOrNil(args, "run_id"), "run_id", forgejoMaxInt); err != nil {
				return nil, false, &forgejoUncaughtError{Err: err}
			}
			return nil, false, nil
		}},
		{name: "forgejo_pulls_list", description: "List pull requests in a Forgejo repository with state and paging metadata (admin-only, read-only).", prefix: "Error reading Forgejo pull requests", readOnly: true, idempotent: true, openWorld: true, required: []string{"owner", "repo"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"state": PropStringDefault("open, closed, or all.", "open"),
			"limit": PropIntDefault("Page size (1..30).", 20),
			"page":  PropIntDefault("1-based page number.", 1),
		}, handler: (*forgejoAdapter).pullsList, precheck: func(args map[string]any) (any, bool, error) {
			return forgejoStateCheck(args, "state", "open", "Error listing Forgejo pull requests")
		}},
		{name: "forgejo_pull_get", description: "Read one Forgejo pull request: branches, labels, assignees, merge state (admin-only, read-only).", prefix: "Error reading Forgejo pull request", readOnly: true, idempotent: true, openWorld: true, required: []string{"owner", "repo", "index"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"index": PropInt("Pull request index."),
		}, handler: (*forgejoAdapter).pullGet},
		{name: "forgejo_pull_create", description: "Open a Forgejo pull request from head branch into base branch (admin-only, write).", openWorld: true, prefix: "Error creating Forgejo pull request", required: []string{"owner", "repo", "title", "head", "base"}, properties: map[string]any{
			"owner":     PropString("Repository owner."),
			"repo":      PropString("Repository name."),
			"title":     PropString("Pull request title."),
			"head":      PropString("Source branch."),
			"base":      PropString("Target branch."),
			"body":      PropStringDefault("Pull request body.", ""),
			"assignees": PropStringArrayNull("Optional assignee logins."),
			"labels":    forgejoIntArray("Optional label IDs.", true),
			"milestone": PropIntNull("Optional milestone ID."),
		}, handler: (*forgejoAdapter).pullCreate},
		{name: "forgejo_pull_update", description: "Edit a Forgejo pull request or open/close it; labels and assignees replace the current ones (admin-only, write).", openWorld: true, prefix: "Error editing Forgejo pull request", destructive: true, idempotent: true, required: []string{"owner", "repo", "index"}, properties: map[string]any{
			"owner":     PropString("Repository owner."),
			"repo":      PropString("Repository name."),
			"index":     PropInt("Pull request index."),
			"title":     PropStringNull("Replacement title."),
			"body":      PropStringNull("Replacement body."),
			"state":     PropStringDefault("open or closed; empty leaves it unchanged.", ""),
			"base":      PropStringDefault("Replacement target branch; empty leaves it unchanged.", ""),
			"assignees": PropStringArrayNull("Replacement assignee logins."),
			"labels":    forgejoIntArray("Replacement label IDs.", true),
			"milestone": PropIntNull("Replacement milestone ID."),
		}, handler: (*forgejoAdapter).pullUpdate},
		{name: "forgejo_pull_files_list", description: "List the changed files of a Forgejo pull request with additions/deletions (admin-only, read-only).", prefix: "Error reading Forgejo pull request files", readOnly: true, idempotent: true, openWorld: true, required: []string{"owner", "repo", "index"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"index": PropInt("Pull request index."),
			"limit": PropIntDefault("Page size (1..50).", 20),
			"page":  PropIntDefault("1-based page number.", 1),
		}, handler: (*forgejoAdapter).pullFilesList, precheck: func(args map[string]any) (any, bool, error) {
			if _, err := forgejoPositiveInt(valueOrNil(args, "index"), "index", forgejoMaxInt); err != nil {
				return "Error listing Forgejo pull request files: " + err.Error(), true, nil
			}
			return nil, false, nil
		}},
		{name: "forgejo_pull_diff_get", description: "Read a bounded chunk of a Forgejo pull request's unified diff; continue with next_offset (admin-only, read-only).", prefix: "Error reading Forgejo pull request diff", readOnly: true, idempotent: true, openWorld: true, required: []string{"owner", "repo", "index"}, properties: map[string]any{
			"owner":      PropString("Repository owner."),
			"repo":       PropString("Repository name."),
			"index":      PropInt("Pull request index."),
			"offset":     PropIntDefault("Character offset to continue from.", 0),
			"chunk_size": PropIntDefault("Maximum characters to return (0 uses the output budget).", 0),
		}, handler: (*forgejoAdapter).pullDiffGet},
		{name: "forgejo_pull_merge", description: "Merge a Forgejo pull request (admin-only, destructive: merging is final upstream; do is merge, rebase, rebase-merge, squash, fast-forward-only or manually-merged).", openWorld: true, prefix: "Error merging Forgejo pull request", destructive: true, idempotent: true, required: []string{"owner", "repo", "index"}, properties: map[string]any{
			"owner":                     PropString("Repository owner."),
			"repo":                      PropString("Repository name."),
			"index":                     PropInt("Pull request index."),
			"do":                        PropStringDefault("Merge style.", "merge"),
			"merge_title_field":         PropStringDefault("Optional merge commit title.", ""),
			"merge_message_field":       PropStringDefault("Optional merge commit message.", ""),
			"delete_branch_after_merge": PropBoolDefault("Delete the head branch after merging.", false),
			"force_merge":               PropBoolDefault("Merge even when checks are pending.", false),
		}, handler: (*forgejoAdapter).pullMerge},
		{name: "forgejo_pull_reviews_list", description: "List the reviews of a Forgejo pull request with their approval state (admin-only, read-only).", prefix: "Error reading Forgejo pull request reviews", readOnly: true, idempotent: true, openWorld: true, required: []string{"owner", "repo", "index"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"index": PropInt("Pull request index."),
			"limit": PropIntDefault("Page size (1..50).", 20),
			"page":  PropIntDefault("1-based page number.", 1),
		}, handler: (*forgejoAdapter).pullReviewsList, precheck: func(args map[string]any) (any, bool, error) {
			if _, err := forgejoPositiveInt(valueOrNil(args, "index"), "index", forgejoMaxInt); err != nil {
				return "Error listing Forgejo pull request reviews: " + err.Error(), true, nil
			}
			return nil, false, nil
		}},
		{name: "forgejo_pull_review_create", description: "Review a Forgejo pull request: event APPROVED, REQUEST_CHANGES, COMMENT or PENDING with a body (admin-only, write).", openWorld: true, prefix: "Error reviewing Forgejo pull request", required: []string{"owner", "repo", "index", "event"}, properties: map[string]any{
			"owner":     PropString("Repository owner."),
			"repo":      PropString("Repository name."),
			"index":     PropInt("Pull request index."),
			"event":     PropString("APPROVED, REQUEST_CHANGES, COMMENT or PENDING."),
			"body":      PropStringDefault("Review body.", ""),
			"commit_id": PropStringDefault("Optional commit SHA the review applies to.", ""),
		}, handler: (*forgejoAdapter).pullReviewCreate},
		{name: "forgejo_labels_list", description: "List a Forgejo repository's labels with colors and paging metadata (admin-only, read-only).", prefix: "Error reading Forgejo labels", readOnly: true, idempotent: true, openWorld: true, required: []string{"owner", "repo"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"limit": PropIntDefault("Page size (1..50).", 30),
			"page":  PropIntDefault("1-based page number.", 1),
		}, handler: (*forgejoAdapter).labelsList},
		{name: "forgejo_label_create", description: "Create a label in a Forgejo repository; color is a six-digit hex value (admin-only, write).", openWorld: true, prefix: "Error creating Forgejo label", required: []string{"owner", "repo", "name", "color"}, properties: map[string]any{
			"owner":       PropString("Repository owner."),
			"repo":        PropString("Repository name."),
			"name":        PropString("Label name."),
			"color":       PropString("Six-digit hex color, e.g. #00aabb."),
			"description": PropStringDefault("Label description.", ""),
			"exclusive":   PropBoolDefault("Only one issue may carry the label at a time.", false),
		}, handler: (*forgejoAdapter).labelCreate},
		{name: "forgejo_label_update", description: "Update one Forgejo repository label; omitted fields are unchanged (admin-only, write).", openWorld: true, prefix: "Error editing Forgejo label", destructive: true, idempotent: true, required: []string{"owner", "repo", "label_id"}, properties: map[string]any{
			"owner":       PropString("Repository owner."),
			"repo":        PropString("Repository name."),
			"label_id":    PropInt("Label ID."),
			"name":        PropStringNull("Replacement name."),
			"color":       PropStringNull("Replacement color."),
			"description": PropStringNull("Replacement description."),
			"exclusive":   PropBoolNull("Replacement exclusivity."),
		}, handler: (*forgejoAdapter).labelUpdate},
		{name: "forgejo_label_delete", description: "Delete one Forgejo repository label and remove it from issues (admin-only, destructive).", openWorld: true, prefix: "Error deleting Forgejo label", destructive: true, idempotent: true, required: []string{"owner", "repo", "label_id"}, properties: map[string]any{
			"owner":    PropString("Repository owner."),
			"repo":     PropString("Repository name."),
			"label_id": PropInt("Label ID."),
		}, handler: (*forgejoAdapter).labelDelete},
		{name: "forgejo_issue_labels_list", description: "List the labels currently attached to one Forgejo issue or pull request (admin-only, read-only).", prefix: "Error reading Forgejo issue labels", readOnly: true, idempotent: true, openWorld: true, required: []string{"owner", "repo", "index"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"index": PropInt("Issue index."),
		}, handler: (*forgejoAdapter).issueLabelsList},
		{name: "forgejo_issue_label_add", description: "Attach existing labels to one Forgejo issue or pull request by label id (admin-only, write).", openWorld: true, prefix: "Error adding Forgejo issue labels", required: []string{"owner", "repo", "index", "labels"}, properties: map[string]any{
			"owner":  PropString("Repository owner."),
			"repo":   PropString("Repository name."),
			"index":  PropInt("Issue index."),
			"labels": forgejoIntArray("Label IDs to attach.", false),
		}, handler: (*forgejoAdapter).issueLabelAdd},
		{name: "forgejo_issue_labels_replace", description: "Replace all labels on one Forgejo issue or pull request; labels not listed are removed (admin-only, destructive).", openWorld: true, prefix: "Error replacing Forgejo issue labels", destructive: true, idempotent: true, required: []string{"owner", "repo", "index", "labels"}, properties: map[string]any{
			"owner":  PropString("Repository owner."),
			"repo":   PropString("Repository name."),
			"index":  PropInt("Issue index."),
			"labels": forgejoIntArray("Complete label ID set.", false),
		}, handler: (*forgejoAdapter).issueLabelsReplace},
		{name: "forgejo_issue_label_remove", description: "Remove one label from a Forgejo issue or pull request; the label itself is kept (admin-only, write).", openWorld: true, prefix: "Error removing Forgejo issue label", destructive: true, idempotent: true, required: []string{"owner", "repo", "index", "label_id"}, properties: map[string]any{
			"owner":    PropString("Repository owner."),
			"repo":     PropString("Repository name."),
			"index":    PropInt("Issue index."),
			"label_id": PropInt("Label ID."),
		}, handler: (*forgejoAdapter).issueLabelRemove},
		{name: "forgejo_milestones_list", description: "List a Forgejo repository's milestones with state and due dates (admin-only, read-only).", prefix: "Error reading Forgejo milestones", readOnly: true, idempotent: true, openWorld: true, required: []string{"owner", "repo"}, properties: map[string]any{
			"owner": PropString("Repository owner."),
			"repo":  PropString("Repository name."),
			"state": PropStringDefault("open, closed, or all.", "open"),
			"limit": PropIntDefault("Page size (1..50).", 30),
			"page":  PropIntDefault("1-based page number.", 1),
		}, handler: (*forgejoAdapter).milestonesList, precheck: func(args map[string]any) (any, bool, error) {
			return forgejoStateCheck(args, "state", "open", "Error listing Forgejo milestones")
		}},
		{name: "forgejo_milestone_get", description: "Read one Forgejo milestone by id (admin-only, read-only).", prefix: "Error reading Forgejo milestone", readOnly: true, idempotent: true, openWorld: true, required: []string{"owner", "repo", "milestone_id"}, properties: map[string]any{
			"owner":        PropString("Repository owner."),
			"repo":         PropString("Repository name."),
			"milestone_id": PropInt("Milestone ID."),
		}, handler: (*forgejoAdapter).milestoneGet},
		{name: "forgejo_milestone_create", description: "Create a Forgejo milestone; due_on is RFC 3339 and state open or closed (admin-only, write).", openWorld: true, prefix: "Error creating Forgejo milestone", required: []string{"owner", "repo", "title"}, properties: map[string]any{
			"owner":       PropString("Repository owner."),
			"repo":        PropString("Repository name."),
			"title":       PropString("Milestone title."),
			"description": PropStringDefault("Milestone description.", ""),
			"due_on":      PropStringDefault("Optional RFC 3339 due date.", ""),
			"state":       PropStringDefault("Optional open or closed state.", ""),
		}, handler: (*forgejoAdapter).milestoneCreate},
		{name: "forgejo_milestone_update", description: "Update one Forgejo milestone or open/close it; omitted fields are unchanged (admin-only, write).", openWorld: true, prefix: "Error editing Forgejo milestone", destructive: true, idempotent: true, required: []string{"owner", "repo", "milestone_id"}, properties: map[string]any{
			"owner":        PropString("Repository owner."),
			"repo":         PropString("Repository name."),
			"milestone_id": PropInt("Milestone ID."),
			"title":        PropStringNull("Replacement title."),
			"description":  PropStringNull("Replacement description."),
			"due_on":       PropStringDefault("Replacement RFC 3339 due date; empty leaves it unchanged.", ""),
			"state":        PropStringDefault("open or closed; empty leaves it unchanged.", ""),
		}, handler: (*forgejoAdapter).milestoneUpdate},
		{name: "forgejo_milestone_delete", description: "Delete one Forgejo milestone; issues keep their state (admin-only, destructive).", openWorld: true, prefix: "Error deleting Forgejo milestone", destructive: true, idempotent: true, required: []string{"owner", "repo", "milestone_id"}, properties: map[string]any{
			"owner":        PropString("Repository owner."),
			"repo":         PropString("Repository name."),
			"milestone_id": PropInt("Milestone ID."),
		}, handler: (*forgejoAdapter).milestoneDelete},
		{name: "forgejo_release_create", description: "Create a Forgejo release for a tag (admin-only, write).", openWorld: true, prefix: "Error creating Forgejo release", required: []string{"owner", "repo", "tag_name"}, properties: map[string]any{
			"owner":            PropString("Repository owner."),
			"repo":             PropString("Repository name."),
			"tag_name":         PropString("Release tag name."),
			"name":             PropStringDefault("Release title (defaults to the tag name).", ""),
			"body":             PropStringDefault("Release notes.", ""),
			"target_commitish": PropStringDefault("Optional target commitish.", ""),
			"draft":            PropBoolDefault("Create as a draft.", false),
			"prerelease":       PropBoolDefault("Mark as a prerelease.", false),
		}, handler: (*forgejoAdapter).releaseCreate},
		{name: "forgejo_release_update", description: "Update one Forgejo release; omitted fields are unchanged (admin-only, write).", openWorld: true, prefix: "Error editing Forgejo release", destructive: true, idempotent: true, required: []string{"owner", "repo", "release_id"}, properties: map[string]any{
			"owner":            PropString("Repository owner."),
			"repo":             PropString("Repository name."),
			"release_id":       PropInt("Release ID."),
			"tag_name":         PropStringNull("Replacement tag name."),
			"name":             PropStringNull("Replacement title."),
			"body":             PropStringNull("Replacement release notes."),
			"target_commitish": PropStringNull("Replacement target commitish."),
			"draft":            PropBoolNull("Replacement draft flag."),
			"prerelease":       PropBoolNull("Replacement prerelease flag."),
		}, handler: (*forgejoAdapter).releaseUpdate},
		{name: "forgejo_release_delete", description: "Delete one Forgejo release (the tag and its assets are not removed with it) (admin-only, destructive).", openWorld: true, prefix: "Error deleting Forgejo release", destructive: true, idempotent: true, required: []string{"owner", "repo", "release_id"}, properties: map[string]any{
			"owner":      PropString("Repository owner."),
			"repo":       PropString("Repository name."),
			"release_id": PropInt("Release ID."),
		}, handler: (*forgejoAdapter).releaseDelete},
		{name: "forgejo_release_transfer_info_get", description: "Show the raw-byte route to upload a Forgejo release asset. Never send file bytes through the model.", readOnly: true, idempotent: true, openWorld: true, required: []string{}, properties: map[string]any{}, transfer: &releaseAssetInfo},
		{name: "forgejo_actions_job_log_get", description: "Read a bounded chunk of one Forgejo Actions job's log; continue with next_offset (admin-only, read-only).", prefix: "Error reading Forgejo Actions job log", readOnly: true, idempotent: true, openWorld: true, required: []string{"owner", "repo", "job_id"}, properties: map[string]any{
			"owner":      PropString("Repository owner."),
			"repo":       PropString("Repository name."),
			"job_id":     PropInt("Actions job ID."),
			"offset":     PropIntDefault("Character offset to continue from.", 0),
			"chunk_size": PropIntDefault("Maximum characters to return (0 uses the output budget).", 0),
		}, handler: (*forgejoAdapter).actionsJobLogGet},
		{name: "forgejo_actions_job_rerun", description: "Rerun one Forgejo Actions job (admin-only, write: starts a fresh run consuming runner minutes).", openWorld: true, prefix: "Error rerunning Forgejo Actions job", required: []string{"owner", "repo", "job_id"}, properties: map[string]any{
			"owner":  PropString("Repository owner."),
			"repo":   PropString("Repository name."),
			"job_id": PropInt("Actions job ID."),
		}, handler: (*forgejoAdapter).actionsJobRerun},
	}
}

var _ ServiceRegistrar = RegisterForgejo
