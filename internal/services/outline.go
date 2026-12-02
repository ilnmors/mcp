package services

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/limits"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
	"github.com/ilnmors/ilnmors-mcp/internal/transfers"
)

const (
	outlineMaxTitle         = 100
	outlineMaxText          = 200_000
	outlineMaxDescription   = 4000
	outlineMaxLimit         = 100
	outlineMaxOffset        = 1_000_000
	outlineMaxTextChunk     = 20_000
	outlineAttachmentMax    = int64(100 * 1024 * 1024)
	outlineImportMax        = int64(100 * 1024 * 1024)
	outlineDocxContentType  = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	outlineExportRegexpText = `[^A-Za-z0-9._-]+`
)

var (
	outlineCollectionPermissions = map[string]bool{"read": true, "read_write": true}
	outlineBlockNodes            = map[string]bool{"doc": true, "bullet_list": true, "ordered_list": true, "list_item": true, "blockquote": true}
	outlineImportContentTypes    = []string{"text/markdown", "text/x-markdown", "text/plain", "text/html", outlineDocxContentType, "application/octet-stream"}
	outlineImportExtensions      = map[string]string{
		".md": "text/markdown", ".markdown": "text/markdown", ".txt": "text/plain",
		".html": "text/html", ".htm": "text/html", ".docx": outlineDocxContentType,
	}
	outlineExportSanitizer = regexp.MustCompile(outlineExportRegexpText)
)

var _ ServiceRegistrar = RegisterOutline

type outlineAdapter struct {
	cfg    *config.AppConfig
	creds  store.CredentialStore
	client *http.Client
	base   string
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func outlineCleanID(value, label string) (string, error) {
	cleaned := strings.TrimSpace(value)
	if cleaned == "" {
		return "", NewValueError("%s is required.", label)
	}
	return cleaned, nil
}

func outlineCleanText(value, label string, limit int, required bool) (string, error) {
	if required && strings.TrimSpace(value) == "" {
		return "", NewValueError("%s is required.", label)
	}
	if RuneLen(value) > limit {
		return "", NewValueError("%s exceeds %d characters.", label, limit)
	}
	return value, nil
}

func outlineCleanInt(value int, label string, minimum, maximum int) (int, error) {
	if value < minimum || value > maximum {
		return 0, NewValueError("%s must be between %d and %d.", label, minimum, maximum)
	}
	return value, nil
}

func outlinePaginationMeta(body map[string]any, offset, returned int) (any, any, any) {
	var total any
	if pagination, ok := ObjectValue(body["pagination"]); ok {
		if number, ok := IntegralValue(pagination["total"]); ok {
			total = number
		}
	}
	var hasMore, nextOffset any
	if total != nil {
		more := offset+returned < intValueOf(total)
		hasMore = more
		if more {
			nextOffset = offset + returned
		}
	}
	return total, hasMore, nextOffset
}

func outlinePageMeta(body map[string]any, offset, returned, limit int) (any, any, any) {
	total, hasMore, nextOffset := outlinePaginationMeta(body, offset, returned)
	if total == nil {
		more := returned >= limit
		hasMore = more
		nextOffset = nil
		if more {
			nextOffset = offset + returned
		}
	}
	return total, hasMore, nextOffset
}

func outlineTextChunk(text string, start, size int) map[string]any {
	runes := []rune(text)
	piece := ""
	if start < len(runes) {
		end := start + size
		if end > len(runes) {
			end = len(runes)
		}
		piece = string(runes[start:end])
	}
	end := start + len([]rune(piece))
	more := end < len(runes)
	var nextOffset any
	if more {
		nextOffset = end
	}
	return map[string]any{
		"total_chars": len(runes), "offset": start, "chunk_size": len([]rune(piece)),
		"text": piece, "has_more": more, "next_offset": nextOffset,
	}
}

func outlineProseMirrorText(node any) string {
	object, ok := ObjectValue(node)
	if !ok {
		return ""
	}
	nodeType, _ := ValueString(object["type"])
	if nodeType == "text" {
		value, _ := ValueString(object["text"])
		return value
	}
	if nodeType == "mention" {
		attrs, _ := ObjectValue(object["attrs"])
		label, _ := ValueString(attrs["label"])
		if label != "" {
			return "@" + label
		}
		return ""
	}
	parts := []string{}
	if content, ok := ArrayValue(object["content"]); ok {
		for _, child := range content {
			if text := outlineProseMirrorText(child); text != "" {
				parts = append(parts, text)
			}
		}
	}
	joiner := ""
	if outlineBlockNodes[nodeType] {
		joiner = "\n"
	}
	return strings.Join(parts, joiner)
}

func outlineUserName(user any) any {
	if object, ok := ObjectValue(user); ok {
		return object["name"]
	}
	return nil
}

func outlineDocumentSummary(doc map[string]any) map[string]any {
	return map[string]any{
		"id": doc["id"], "title": doc["title"], "collectionId": doc["collectionId"],
		"parentDocumentId": doc["parentDocumentId"], "publishedAt": doc["publishedAt"],
		"updatedAt": doc["updatedAt"], "url": doc["url"],
	}
}

func outlineCollectionSummary(collection map[string]any) map[string]any {
	return map[string]any{
		"id": collection["id"], "name": collection["name"], "description": collection["description"],
		"permission": collection["permission"], "sharing": collection["sharing"], "url": collection["url"],
	}
}

func outlineRevisionSummary(revision map[string]any) map[string]any {
	return map[string]any{
		"id": revision["id"], "documentId": revision["documentId"], "title": revision["title"],
		"name": revision["name"], "createdAt": revision["createdAt"],
		"createdBy": outlineUserName(revision["createdBy"]), "createdById": revision["createdById"],
	}
}

func outlineCommentSummary(comment map[string]any) map[string]any {
	return map[string]any{
		"id": comment["id"], "documentId": comment["documentId"], "parentCommentId": comment["parentCommentId"],
		"text": outlineProseMirrorText(comment["data"]), "createdBy": outlineUserName(comment["createdBy"]),
		"createdById": comment["createdById"], "resolvedAt": comment["resolvedAt"],
		"createdAt": comment["createdAt"], "updatedAt": comment["updatedAt"],
	}
}

func outlineShareSummary(share map[string]any) map[string]any {
	return map[string]any{
		"id": share["id"], "documentId": share["documentId"], "collectionId": share["collectionId"],
		"sourceTitle": share["sourceTitle"], "published": share["published"],
		"includeChildDocuments": share["includeChildDocuments"], "url": share["url"], "urlId": share["urlId"],
		"expiresAt": share["expiresAt"], "updatedAt": share["updatedAt"],
	}
}

func outlineTemplateSummary(template map[string]any) map[string]any {
	return map[string]any{
		"id": template["id"], "title": template["title"], "collectionId": template["collectionId"],
		"publishedAt": template["publishedAt"], "updatedAt": template["updatedAt"], "url": template["url"],
	}
}

func outlineUploadName(filename string) (string, error) {
	if filename == "" {
		return "", NewValueError("An upload filename is required (X-File-Name header or filename query param).")
	}
	name := strings.ReplaceAll(filename, "\\", "/")
	if index := strings.LastIndex(name, "/"); index >= 0 {
		name = name[index+1:]
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", NewValueError("An upload filename with a visible stem is required.")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", NewValueError("An upload filename with a visible stem is required.")
		}
	}
	return tandoorTruncateRunes(strings.ReplaceAll(name, `"`, "'"), 255), nil
}

func outlineImportContentType(name, contentType string) (string, error) {
	if contentType != "application/octet-stream" {
		return contentType, nil
	}
	extension := ""
	if index := strings.LastIndex(name, "."); index >= 0 {
		extension = "." + strings.ToLower(name[index+1:])
	}
	mapped, ok := outlineImportExtensions[extension]
	if !ok {
		return "", NewValueError("Import supports .md, .txt, .html and .docx files.")
	}
	return mapped, nil
}

func outlineAttachmentMarkdown(name, contentType, rawURL string) string {
	label := strings.ReplaceAll(strings.ReplaceAll(name, "[", "("), "]", ")")
	prefix := ""
	if strings.HasPrefix(strings.ToLower(contentType), "image/") {
		prefix = "!"
	}
	return prefix + "[" + label + "](" + rawURL + ")"
}

func outlineSameOrigin(left, right *url.URL) bool {
	return strings.EqualFold(left.Scheme, right.Scheme) &&
		strings.EqualFold(left.Hostname(), right.Hostname()) &&
		outlinePort(left) == outlinePort(right)
}

func outlinePort(value *url.URL) string {
	if value.Port() != "" {
		return value.Port()
	}
	switch strings.ToLower(value.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}

func outlineResolve(baseURL, reference string) (*url.URL, error) {
	base, err := url.Parse(baseURL + "/")
	if err != nil {
		return nil, err
	}
	ref, err := url.Parse(reference)
	if err != nil {
		return nil, err
	}
	return base.ResolveReference(ref), nil
}

func outlineCheckStatus(response *HTTPResponse, what string) error {
	if response == nil {
		return errors.New("empty upstream response")
	}
	if response.StatusCode == 401 || response.StatusCode == 403 {
		return &reqctx.PermissionDeniedError{Detail: fmt.Sprintf("Outline denied %s (HTTP %d).", what, response.StatusCode)}
	}
	return response.EnsureSuccess()
}

// ---------------------------------------------------------------------------
// Ordered JSON members (multipart form order must survive)
// ---------------------------------------------------------------------------

type outlineMember struct {
	Key string
	Raw json.RawMessage
}

func outlineObjectMembers(raw []byte) ([]outlineMember, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return nil, errors.New("not a JSON object")
	}
	members := []outlineMember{}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, errors.New("invalid JSON object key")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		members = append(members, outlineMember{Key: key, Raw: value})
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	return members, nil
}

func outlineMemberRaw(raw json.RawMessage, name string) (json.RawMessage, bool) {
	members, err := outlineObjectMembers(raw)
	if err != nil {
		return nil, false
	}
	for _, member := range members {
		if member.Key == name {
			return member.Raw, true
		}
	}
	return nil, false
}

func outlineStringPairs(raw json.RawMessage) ([][2]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	members, err := outlineObjectMembers(raw)
	if err != nil {
		return nil, err
	}
	pairs := make([][2]string, 0, len(members))
	for _, member := range members {
		value, err := DecodeJSON(member.Raw)
		if err != nil {
			return nil, err
		}
		pairs = append(pairs, [2]string{member.Key, PyString(value)})
	}
	return pairs, nil
}

func outlineFormBody(fields [][2]string, name, contentType string, size int64, body io.Reader) (io.Reader, int64, string, error) {
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return nil, 0, "", err
	}
	boundary := hex.EncodeToString(random)
	var head bytes.Buffer
	for _, field := range fields {
		for _, r := range field[0] {
			if r < 0x20 || r == '"' || r == 0x7f {
				return nil, 0, "", NewValueError("invalid multipart form field from Outline.")
			}
		}
		for _, r := range field[1] {
			if r < 0x20 && r != '\t' {
				return nil, 0, "", NewValueError("invalid multipart form field from Outline.")
			}
		}
		fmt.Fprintf(&head, "--%s\r\nContent-Disposition: form-data; name=\"%s\"\r\n\r\n%s\r\n", boundary, field[0], field[1])
	}
	fmt.Fprintf(&head, "--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"%s\"\r\nContent-Type: %s\r\n\r\n",
		boundary, name, contentType)
	tail := []byte("\r\n--" + boundary + "--\r\n")
	length := int64(head.Len()) + size + int64(len(tail))
	combined := io.MultiReader(bytes.NewReader(head.Bytes()), body, bytes.NewReader(tail))
	return combined, length, "multipart/form-data; boundary=" + boundary, nil
}

// outlineDoBytes sends a body with an explicit Content-Length and no redirects.
func outlineDoBytes(ctx context.Context, cfg *config.AppConfig, injected *http.Client, method, target string, headers http.Header, body io.Reader, length int64) (*HTTPResponse, error) {
	request, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	for key, values := range headers {
		for _, value := range values {
			request.Header.Add(key, value)
		}
	}
	if length >= 0 {
		request.ContentLength = length
		request.Header.Set("Content-Length", strconv.FormatInt(length, 10))
	}
	client, err := clientFor(cfg, injected, ClientOptions{NoRedirect: true})
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	return &HTTPResponse{StatusCode: response.StatusCode, Header: response.Header.Clone(), Body: data, URL: target}, nil
}

// ---------------------------------------------------------------------------
// Outline API client
// ---------------------------------------------------------------------------

func (a *outlineAdapter) token(ctx context.Context) (string, error) {
	creds, err := ResolveUserCreds(ctx, a.cfg, a.creds, "outline")
	if err != nil {
		return "", err
	}
	token := CredValue(creds, "token")
	if token == "" {
		email, _ := RequireUserEmail(ctx, a.cfg)
		return "", &reqctx.PermissionDeniedError{Detail: fmt.Sprintf("Outline is not configured for user %s.", email)}
	}
	return token, nil
}

func outlineHeaders(token string) http.Header {
	return http.Header{"Authorization": {"Bearer " + token}, "Content-Type": {"application/json"}}
}

func (a *outlineAdapter) post(ctx context.Context, token, method string, payload map[string]any) (*HTTPResponse, error) {
	response, err := DoRequest(ctx, a.cfg, a.client, RequestOptions{
		Method: http.MethodPost, BaseURL: a.base, Path: "/api/" + method,
		Headers: outlineHeaders(token), JSONBody: payload, NoRedirect: true,
	})
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return response, err
	}
	return response, nil
}

func (a *outlineAdapter) call(ctx context.Context, token, method string, payload map[string]any) (map[string]any, error) {
	response, err := a.post(ctx, token, method, payload)
	if err != nil {
		return nil, err
	}
	body, err := response.JSON()
	if err != nil {
		return nil, err
	}
	object, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected Outline %s response shape", method)
	}
	return object, nil
}

func (a *outlineAdapter) rows(body map[string]any, method string) ([]map[string]any, error) {
	data, ok := ArrayValue(body["data"])
	if !ok {
		return nil, NewValueError("unexpected Outline %s response shape", method)
	}
	rows := []map[string]any{}
	for _, item := range data {
		if row, ok := ObjectValue(item); ok {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// ---------------------------------------------------------------------------
// Registration
// ---------------------------------------------------------------------------

// RegisterOutline registers the per-user Outline adapter for /mcp/knowledge.
func RegisterOutline(cat *catalog.Catalog, cfg *config.AppConfig, creds store.CredentialStore, client *http.Client) *catalog.Catalog {
	RegisterCredentialSpec("outline", "Outline", "token")
	if ServiceBaseURL(cfg, "outline") == "" || !HasAnyUserFor(cfg, creds, "outline", "token") {
		return cat
	}
	a := &outlineAdapter{cfg: cfg, creds: creds, client: client, base: ServiceBaseURL(cfg, "outline")}
	maxChars := MaxChars(cfg)
	read := func(name, prefix, description string, schema json.RawMessage, run func(ctx context.Context, token string, args map[string]any) (any, error)) catalog.ToolDef {
		return outlineTool(name, prefix, a, description, true, false, true, schema, maxChars, run)
	}
	create := func(name, prefix, description string, schema json.RawMessage, run func(ctx context.Context, token string, args map[string]any) (any, error)) catalog.ToolDef {
		return outlineTool(name, prefix, a, description, false, false, false, schema, maxChars, run)
	}
	update := func(name, prefix, description string, schema json.RawMessage, run func(ctx context.Context, token string, args map[string]any) (any, error)) catalog.ToolDef {
		return outlineTool(name, prefix, a, description, false, true, true, schema, maxChars, run)
	}
	deleteTool := func(name, prefix, description string, schema json.RawMessage, run func(ctx context.Context, token string, args map[string]any) (any, error)) catalog.ToolDef {
		return outlineTool(name, prefix, a, description, false, true, true, schema, maxChars, run)
	}
	state := func(name, prefix, description string, schema json.RawMessage, run func(ctx context.Context, token string, args map[string]any) (any, error)) catalog.ToolDef {
		return outlineTool(name, prefix, a, description, false, false, true, schema, maxChars, run)
	}

	paged := func(key string, rows []map[string]any, body map[string]any, offset, limit int) any {
		total, hasMore, nextOffset := outlinePageMeta(body, offset, len(rows), limit)
		return map[string]any{
			"returned": len(rows), "total": total, "has_more": hasMore, "next_offset": nextOffset, key: rows,
		}
	}

	tools := []catalog.ToolDef{
		read("outline_collections_list", "Error listing Outline collections", "List Outline wiki collections visible to the logged-in user (read-only).", SchemaObject(nil, map[string]any{}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				body, err := a.call(ctx, token, "collections.list", map[string]any{"limit": 50})
				if err != nil {
					return nil, err
				}
				raw, _ := ArrayValue(body["data"])
				collections := []any{}
				for _, item := range raw {
					collection, ok := ObjectValue(item)
					if !ok {
						continue
					}
					collections = append(collections, map[string]any{
						"id": collection["id"], "name": collection["name"], "description": collection["description"],
					})
				}
				return map[string]any{"count": len(collections), "collections": collections}, nil
			}),
		read("outline_collection_get", "Error reading Outline collection", "Read one Outline collection visible to the logged-in user (read-only).",
			SchemaObject([]string{"collection_id"}, map[string]any{"collection_id": PropString("Outline collection UUID.")}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				collectionID, err := StringArg(args, "collection_id", "")
				if err != nil {
					return nil, err
				}
				id, err := outlineCleanID(collectionID, "collection_id")
				if err != nil {
					return nil, err
				}
				body, err := a.call(ctx, token, "collections.info", map[string]any{"id": id})
				if err != nil {
					return nil, err
				}
				data, _ := ObjectValue(body["data"])
				return map[string]any{"collection": outlineCollectionSummary(data)}, nil
			}),
		read("outline_documents_list", "Error listing Outline documents", "List Outline documents, optionally within one collection or under a parent document (read-only).",
			SchemaObject(nil, map[string]any{
				"collection_id":      PropStringDefault("Optional collection UUID scope.", ""),
				"parent_document_id": PropStringDefault("Optional parent document UUID scope.", ""),
				"limit":              PropIntDefault("Page size (1..100).", 25),
				"offset":             PropIntDefault("Pagination offset.", 0),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				limit, err := IntArg(args, "limit", 25)
				if err != nil {
					return nil, err
				}
				offset, err := IntArg(args, "offset", 0)
				if err != nil {
					return nil, err
				}
				pageLimit, err := outlineCleanInt(limit, "limit", 1, outlineMaxLimit)
				if err != nil {
					return nil, err
				}
				pageOffset, err := outlineCleanInt(offset, "offset", 0, outlineMaxOffset)
				if err != nil {
					return nil, err
				}
				payload := map[string]any{"limit": pageLimit, "offset": pageOffset}
				if collectionID, err := StringArg(args, "collection_id", ""); err != nil {
					return nil, err
				} else if strings.TrimSpace(collectionID) != "" {
					cleaned, err := outlineCleanID(collectionID, "collection_id")
					if err != nil {
						return nil, err
					}
					payload["collectionId"] = cleaned
				}
				if parentID, err := StringArg(args, "parent_document_id", ""); err != nil {
					return nil, err
				} else if strings.TrimSpace(parentID) != "" {
					cleaned, err := outlineCleanID(parentID, "parent_document_id")
					if err != nil {
						return nil, err
					}
					payload["parentDocumentId"] = cleaned
				}
				body, err := a.call(ctx, token, "documents.list", payload)
				if err != nil {
					return nil, err
				}
				raw, ok := ArrayValue(body["data"])
				if !ok {
					return nil, NewValueError("unexpected Outline documents.list response shape")
				}
				documents := []any{}
				for _, item := range raw {
					if doc, ok := ObjectValue(item); ok {
						documents = append(documents, outlineDocumentSummary(doc))
					}
				}
				total, hasMore, nextOffset := outlinePaginationMeta(body, pageOffset, len(documents))
				return map[string]any{
					"returned": len(documents), "total": total, "has_more": hasMore,
					"next_offset": nextOffset, "documents": documents,
				}, nil
			}),
		read("outline_documents_search", "Error searching Outline", "Search Outline documents; collection_id scopes a collection, document_id scopes a document subtree (read-only).",
			SchemaObject([]string{"query"}, map[string]any{
				"query":         PropString("Search query."),
				"collection_id": PropStringDefault("Optional collection UUID scope.", ""),
				"document_id":   PropStringDefault("Optional document UUID subtree scope.", ""),
				"limit":         PropIntDefault("Page size (1..100).", 10),
				"offset":        PropIntDefault("Pagination offset.", 0),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				query, err := StringArg(args, "query", "")
				if err != nil {
					return nil, err
				}
				limit, err := IntArg(args, "limit", 10)
				if err != nil {
					return nil, err
				}
				offset, err := IntArg(args, "offset", 0)
				if err != nil {
					return nil, err
				}
				pageLimit, err := outlineCleanInt(limit, "limit", 1, outlineMaxLimit)
				if err != nil {
					return nil, err
				}
				pageOffset, err := outlineCleanInt(offset, "offset", 0, outlineMaxOffset)
				if err != nil {
					return nil, err
				}
				payload := map[string]any{"query": query, "limit": pageLimit, "offset": pageOffset}
				if collectionID, err := StringArg(args, "collection_id", ""); err != nil {
					return nil, err
				} else if strings.TrimSpace(collectionID) != "" {
					cleaned, err := outlineCleanID(collectionID, "collection_id")
					if err != nil {
						return nil, err
					}
					payload["collectionId"] = cleaned
				}
				if documentID, err := StringArg(args, "document_id", ""); err != nil {
					return nil, err
				} else if strings.TrimSpace(documentID) != "" {
					cleaned, err := outlineCleanID(documentID, "document_id")
					if err != nil {
						return nil, err
					}
					payload["documentId"] = cleaned
				}
				body, err := a.call(ctx, token, "documents.search", payload)
				if err != nil {
					return nil, err
				}
				raw, ok := ArrayValue(body["data"])
				if !ok {
					return nil, NewValueError("unexpected Outline documents.search response shape")
				}
				results := []any{}
				for _, item := range raw {
					hit, ok := ObjectValue(item)
					if !ok {
						continue
					}
					doc, _ := ObjectValue(hit["document"])
					if doc == nil {
						continue
					}
					results = append(results, map[string]any{
						"id": doc["id"], "title": doc["title"], "collectionId": doc["collectionId"],
						"updatedAt": doc["updatedAt"], "context": hit["context"],
					})
				}
				total, hasMore, nextOffset := outlinePaginationMeta(body, pageOffset, len(results))
				return map[string]any{
					"query": query, "count": len(results), "total": total, "has_more": hasMore,
					"next_offset": nextOffset, "results": results,
				}, nil
			}),
		read("outline_document_get", "Error reading Outline document", "Fetch an Outline document's Markdown content visible to the logged-in user (read-only).",
			SchemaObject([]string{"document_id"}, map[string]any{"document_id": PropString("Outline document UUID.")}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				documentID, err := StringArg(args, "document_id", "")
				if err != nil {
					return nil, err
				}
				docID := strings.TrimSpace(documentID)
				if docID == "" {
					return "Error: document_id is required.", nil
				}
				body, err := a.call(ctx, token, "documents.info", map[string]any{"id": docID})
				if err != nil {
					return nil, err
				}
				doc, _ := ObjectValue(body["data"])
				text, _ := ValueString(doc["text"])
				return map[string]any{
					"id": doc["id"], "title": doc["title"], "updatedAt": doc["updatedAt"],
					"text": limits.TruncateText(text, maxChars-500),
				}, nil
			}),
		create("outline_collection_create", "Error creating Outline collection", "Create an Outline collection owned by the logged-in user. permission: read|read_write.",
			SchemaObject([]string{"name"}, map[string]any{
				"name":        PropString("Collection name."),
				"description": PropStringDefault("Optional description.", ""),
				"permission":  PropStringDefault("read or read_write.", ""),
				"sharing":     PropBoolNull("Enable sharing."),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				name, err := StringArg(args, "name", "")
				if err != nil {
					return nil, err
				}
				cleanName, err := outlineCleanText(name, "name", outlineMaxTitle, true)
				if err != nil {
					return nil, err
				}
				payload := map[string]any{"name": cleanName}
				if description, err := StringArg(args, "description", ""); err != nil {
					return nil, err
				} else if description != "" {
					cleaned, err := outlineCleanText(description, "description", outlineMaxDescription, false)
					if err != nil {
						return nil, err
					}
					payload["description"] = cleaned
				}
				if permission, err := StringArg(args, "permission", ""); err != nil {
					return nil, err
				} else if permission != "" {
					cleaned := strings.ToLower(strings.TrimSpace(permission))
					if !outlineCollectionPermissions[cleaned] {
						return nil, NewValueError("permission must be read or read_write.")
					}
					payload["permission"] = cleaned
				}
				if sharing, ok, err := BoolArgPresent(args, "sharing"); err != nil {
					return nil, err
				} else if ok {
					payload["sharing"] = sharing
				}
				body, err := a.call(ctx, token, "collections.create", payload)
				if err != nil {
					return nil, err
				}
				collection, _ := ObjectValue(body["data"])
				return map[string]any{"created": true, "collection": outlineCollectionSummary(collection)}, nil
			}),
		update("outline_collection_update", "Error updating Outline collection", "Update an Outline collection; omitted fields are unchanged, description=\"\" clears it.",
			SchemaObject([]string{"collection_id"}, map[string]any{
				"collection_id": PropString("Outline collection UUID."),
				"name":          PropStringNull("New name."),
				"description":   PropStringNull("New description."),
				"permission":    PropStringNull("read or read_write."),
				"sharing":       PropBoolNull("Enable sharing."),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				collectionID, err := StringArg(args, "collection_id", "")
				if err != nil {
					return nil, err
				}
				id, err := outlineCleanID(collectionID, "collection_id")
				if err != nil {
					return nil, err
				}
				payload := map[string]any{"id": id}
				if name, ok, err := StringArgPresent(args, "name"); err != nil {
					return nil, err
				} else if ok {
					cleaned, err := outlineCleanText(name, "name", outlineMaxTitle, true)
					if err != nil {
						return nil, err
					}
					payload["name"] = cleaned
				}
				if description, ok, err := StringArgPresent(args, "description"); err != nil {
					return nil, err
				} else if ok {
					cleaned, err := outlineCleanText(description, "description", outlineMaxDescription, false)
					if err != nil {
						return nil, err
					}
					payload["description"] = cleaned
				}
				if permission, ok, err := StringArgPresent(args, "permission"); err != nil {
					return nil, err
				} else if ok {
					cleaned := strings.ToLower(strings.TrimSpace(permission))
					if !outlineCollectionPermissions[cleaned] {
						return nil, NewValueError("permission must be read or read_write.")
					}
					payload["permission"] = cleaned
				}
				if sharing, ok, err := BoolArgPresent(args, "sharing"); err != nil {
					return nil, err
				} else if ok {
					payload["sharing"] = sharing
				}
				if len(payload) == 1 {
					return nil, NewValueError("Provide at least one field to update.")
				}
				body, err := a.call(ctx, token, "collections.update", payload)
				if err != nil {
					return nil, err
				}
				collection, _ := ObjectValue(body["data"])
				return map[string]any{"updated": true, "collection": outlineCollectionSummary(collection)}, nil
			}),
		deleteTool("outline_collection_delete", "Error deleting Outline collection", "Delete an Outline collection owned by the logged-in user (destructive).",
			SchemaObject([]string{"collection_id"}, map[string]any{"collection_id": PropString("Outline collection UUID.")}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				collectionID, err := StringArg(args, "collection_id", "")
				if err != nil {
					return nil, err
				}
				id, err := outlineCleanID(collectionID, "collection_id")
				if err != nil {
					return nil, err
				}
				if _, err := a.call(ctx, token, "collections.delete", map[string]any{"id": id}); err != nil {
					return nil, err
				}
				return map[string]any{"deleted": true, "id": id}, nil
			}),
		create("outline_document_create", "Error creating Outline document", "Create an Outline document. publish=true requires collection_id or parent_document_id.",
			SchemaObject([]string{"title"}, map[string]any{
				"title":              PropString("Document title."),
				"text":               PropStringDefault("Markdown body.", ""),
				"collection_id":      PropStringDefault("Optional collection UUID.", ""),
				"parent_document_id": PropStringDefault("Optional parent document UUID.", ""),
				"publish":            PropBoolDefault("Publish immediately.", false),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				title, err := StringArg(args, "title", "")
				if err != nil {
					return nil, err
				}
				cleanTitle, err := outlineCleanText(title, "title", outlineMaxTitle, true)
				if err != nil {
					return nil, err
				}
				publish, err := BoolArg(args, "publish", false)
				if err != nil {
					return nil, err
				}
				payload := map[string]any{"title": cleanTitle, "publish": publish}
				if text, err := StringArg(args, "text", ""); err != nil {
					return nil, err
				} else if text != "" {
					cleaned, err := outlineCleanText(text, "text", outlineMaxText, false)
					if err != nil {
						return nil, err
					}
					payload["text"] = cleaned
				}
				collectionID, err := StringArg(args, "collection_id", "")
				if err != nil {
					return nil, err
				}
				parentID, err := StringArg(args, "parent_document_id", "")
				if err != nil {
					return nil, err
				}
				if strings.TrimSpace(collectionID) != "" {
					cleaned, err := outlineCleanID(collectionID, "collection_id")
					if err != nil {
						return nil, err
					}
					payload["collectionId"] = cleaned
				}
				if strings.TrimSpace(parentID) != "" {
					cleaned, err := outlineCleanID(parentID, "parent_document_id")
					if err != nil {
						return nil, err
					}
					payload["parentDocumentId"] = cleaned
				}
				if publish && strings.TrimSpace(collectionID) == "" && strings.TrimSpace(parentID) == "" {
					return nil, NewValueError("publish=true requires collection_id or parent_document_id.")
				}
				body, err := a.call(ctx, token, "documents.create", payload)
				if err != nil {
					return nil, err
				}
				doc, _ := ObjectValue(body["data"])
				return map[string]any{"created": true, "document": outlineDocumentSummary(doc)}, nil
			}),
		update("outline_document_update", "Error updating Outline document", "Update an Outline document's title/text/collection; text=\"\" clears the body.",
			SchemaObject([]string{"document_id"}, map[string]any{
				"document_id":   PropString("Outline document UUID."),
				"title":         PropStringNull("New title."),
				"text":          PropStringNull("New Markdown body."),
				"collection_id": PropStringNull("New collection UUID."),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				documentID, err := StringArg(args, "document_id", "")
				if err != nil {
					return nil, err
				}
				id, err := outlineCleanID(documentID, "document_id")
				if err != nil {
					return nil, err
				}
				payload := map[string]any{"id": id}
				if title, ok, err := StringArgPresent(args, "title"); err != nil {
					return nil, err
				} else if ok {
					cleaned, err := outlineCleanText(title, "title", outlineMaxTitle, true)
					if err != nil {
						return nil, err
					}
					payload["title"] = cleaned
				}
				if text, ok, err := StringArgPresent(args, "text"); err != nil {
					return nil, err
				} else if ok {
					cleaned, err := outlineCleanText(text, "text", outlineMaxText, false)
					if err != nil {
						return nil, err
					}
					payload["text"] = cleaned
				}
				if collectionID, ok, err := StringArgPresent(args, "collection_id"); err != nil {
					return nil, err
				} else if ok {
					cleaned, err := outlineCleanID(collectionID, "collection_id")
					if err != nil {
						return nil, err
					}
					payload["collectionId"] = cleaned
				}
				if len(payload) == 1 {
					return nil, NewValueError("Provide at least one field to update.")
				}
				body, err := a.call(ctx, token, "documents.update", payload)
				if err != nil {
					return nil, err
				}
				doc, _ := ObjectValue(body["data"])
				return map[string]any{"updated": true, "document": outlineDocumentSummary(doc)}, nil
			}),
		state("outline_document_archive", "Error archiving Outline document", "Archive an Outline document (reversible; it can be restored in Outline).",
			SchemaObject([]string{"document_id"}, map[string]any{"document_id": PropString("Outline document UUID.")}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				documentID, err := StringArg(args, "document_id", "")
				if err != nil {
					return nil, err
				}
				id, err := outlineCleanID(documentID, "document_id")
				if err != nil {
					return nil, err
				}
				body, err := a.call(ctx, token, "documents.archive", map[string]any{"id": id})
				if err != nil {
					return nil, err
				}
				doc, _ := ObjectValue(body["data"])
				return map[string]any{"archived": true, "document": outlineDocumentSummary(doc)}, nil
			}),
		state("outline_document_unpublish", "Error unpublishing Outline document", "Unpublish an Outline document back to a draft (optionally detach it from its collection).",
			SchemaObject([]string{"document_id"}, map[string]any{
				"document_id": PropString("Outline document UUID."),
				"detach":      PropBoolDefault("Detach from the collection.", false),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				documentID, err := StringArg(args, "document_id", "")
				if err != nil {
					return nil, err
				}
				id, err := outlineCleanID(documentID, "document_id")
				if err != nil {
					return nil, err
				}
				detach, err := BoolArg(args, "detach", false)
				if err != nil {
					return nil, err
				}
				body, err := a.call(ctx, token, "documents.unpublish", map[string]any{"id": id, "detach": detach})
				if err != nil {
					return nil, err
				}
				doc, _ := ObjectValue(body["data"])
				return map[string]any{"unpublished": true, "document": outlineDocumentSummary(doc)}, nil
			}),
		deleteTool("outline_document_delete", "Error deleting Outline document", "Move an Outline document to the trash, or permanently delete it with permanent=true.",
			SchemaObject([]string{"document_id"}, map[string]any{
				"document_id": PropString("Outline document UUID."),
				"permanent":   PropBoolDefault("Permanently delete instead of trashing.", false),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				documentID, err := StringArg(args, "document_id", "")
				if err != nil {
					return nil, err
				}
				id, err := outlineCleanID(documentID, "document_id")
				if err != nil {
					return nil, err
				}
				permanent, err := BoolArg(args, "permanent", false)
				if err != nil {
					return nil, err
				}
				if _, err := a.call(ctx, token, "documents.delete", map[string]any{"id": id, "permanent": permanent}); err != nil {
					return nil, err
				}
				return map[string]any{"deleted": true, "permanent": permanent, "id": id}, nil
			}),
		outlineTransferTool("outline_attachment_transfer_info_get", "Show the raw-byte route to upload a file as an Outline attachment (returns attachment id, url and a Markdown snippet). Never send bytes through the model.",
			"attachment", map[string]string{
				"document_id": "optional UUID of the document the attachment belongs to",
				"filename":    "attachment file name (query param or X-File-Name header, required)",
			}, true, false),
		outlineTransferTool("outline_import_transfer_info_get", "Show the raw-byte route to import a .md/.txt/.html/.docx file as a new Outline document. Never send bytes through the model.",
			"import", map[string]string{
				"collection_id":      "target collection UUID (one of collection_id or parent_document_id)",
				"parent_document_id": "target parent document UUID",
				"publish":            "true to publish the imported document (default false)",
				"filename":           "file name with .md, .txt, .html or .docx extension (required)",
			}, true, false),
		outlineTransferTool("outline_export_transfer_info_get", "Show the raw-byte route to download one Outline document as a Markdown file. Never send bytes through the model.",
			"export", map[string]string{"id": "document UUID or url id to export"}, false, true),
		update("outline_document_move", "Error moving Outline document", "Move an Outline document to another collection or under another parent document; index sets its position.",
			SchemaObject([]string{"document_id"}, map[string]any{
				"document_id":        PropString("Outline document UUID."),
				"collection_id":      PropStringDefault("Target collection UUID.", ""),
				"parent_document_id": PropStringDefault("Target parent document UUID.", ""),
				"index":              PropIntNull("Zero-based position among siblings."),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				documentID, err := StringArg(args, "document_id", "")
				if err != nil {
					return nil, err
				}
				id, err := outlineCleanID(documentID, "document_id")
				if err != nil {
					return nil, err
				}
				payload := map[string]any{"id": id}
				collectionID, err := StringArg(args, "collection_id", "")
				if err != nil {
					return nil, err
				}
				parentID, err := StringArg(args, "parent_document_id", "")
				if err != nil {
					return nil, err
				}
				if strings.TrimSpace(collectionID) != "" {
					cleaned, err := outlineCleanID(collectionID, "collection_id")
					if err != nil {
						return nil, err
					}
					payload["collectionId"] = cleaned
				}
				if strings.TrimSpace(parentID) != "" {
					cleaned, err := outlineCleanID(parentID, "parent_document_id")
					if err != nil {
						return nil, err
					}
					payload["parentDocumentId"] = cleaned
				}
				if _, ok := payload["collectionId"]; !ok {
					if _, ok := payload["parentDocumentId"]; !ok {
						return nil, NewValueError("collection_id or parent_document_id is required.")
					}
				}
				if index, ok, err := IntArgPresent(args, "index"); err != nil {
					return nil, err
				} else if ok {
					cleaned, err := outlineCleanInt(index, "index", 0, outlineMaxOffset)
					if err != nil {
						return nil, err
					}
					payload["index"] = cleaned
				}
				body, err := a.call(ctx, token, "documents.move", payload)
				if err != nil {
					return nil, err
				}
				data, _ := ObjectValue(body["data"])
				moved := []any{}
				if documents, ok := ArrayValue(data["documents"]); ok {
					for _, item := range documents {
						if doc, ok := ObjectValue(item); ok {
							moved = append(moved, outlineDocumentSummary(doc))
						}
					}
				}
				return map[string]any{"moved": true, "documents": moved}, nil
			}),
		state("outline_document_restore", "Error restoring Outline document", "Restore an archived or trashed Outline document, or with revision_id restore that earlier revision's content.",
			SchemaObject([]string{"document_id"}, map[string]any{
				"document_id":   PropString("Outline document UUID."),
				"revision_id":   PropStringDefault("Optional revision UUID to restore.", ""),
				"collection_id": PropStringDefault("Optional target collection UUID.", ""),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				documentID, err := StringArg(args, "document_id", "")
				if err != nil {
					return nil, err
				}
				id, err := outlineCleanID(documentID, "document_id")
				if err != nil {
					return nil, err
				}
				payload := map[string]any{"id": id}
				if revisionID, err := StringArg(args, "revision_id", ""); err != nil {
					return nil, err
				} else if strings.TrimSpace(revisionID) != "" {
					cleaned, err := outlineCleanID(revisionID, "revision_id")
					if err != nil {
						return nil, err
					}
					payload["revisionId"] = cleaned
				}
				if collectionID, err := StringArg(args, "collection_id", ""); err != nil {
					return nil, err
				} else if strings.TrimSpace(collectionID) != "" {
					cleaned, err := outlineCleanID(collectionID, "collection_id")
					if err != nil {
						return nil, err
					}
					payload["collectionId"] = cleaned
				}
				body, err := a.call(ctx, token, "documents.restore", payload)
				if err != nil {
					return nil, err
				}
				doc, _ := ObjectValue(body["data"])
				return map[string]any{"restored": true, "document": outlineDocumentSummary(doc)}, nil
			}),
		read("outline_document_export", "Error exporting Outline document", "Export one Outline document as Markdown text in a bounded chunk; continue with next_offset (read-only).",
			SchemaObject([]string{"document_id"}, map[string]any{
				"document_id": PropString("Outline document UUID."),
				"offset":      PropIntDefault("Chunk offset in characters.", 0),
				"chunk_size":  PropIntDefault("Chunk size (1..20000 characters).", 4000),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				documentID, err := StringArg(args, "document_id", "")
				if err != nil {
					return nil, err
				}
				id, err := outlineCleanID(documentID, "document_id")
				if err != nil {
					return nil, err
				}
				offset, err := IntArg(args, "offset", 0)
				if err != nil {
					return nil, err
				}
				chunkSize, err := IntArg(args, "chunk_size", 4000)
				if err != nil {
					return nil, err
				}
				start, err := outlineCleanInt(offset, "offset", 0, outlineMaxOffset)
				if err != nil {
					return nil, err
				}
				size, err := outlineCleanInt(chunkSize, "chunk_size", 1, outlineMaxTextChunk)
				if err != nil {
					return nil, err
				}
				body, err := a.call(ctx, token, "documents.export", map[string]any{"id": id})
				if err != nil {
					return nil, err
				}
				text, ok := ValueString(body["data"])
				if !ok {
					return nil, NewValueError("unexpected Outline documents.export response shape")
				}
				result := map[string]any{"document_id": id}
				for key, value := range outlineTextChunk(text, start, size) {
					result[key] = value
				}
				return result, nil
			}),
		read("outline_revisions_list", "Error listing Outline revisions", "List an Outline document's revisions, newest first, without their text (read-only).",
			SchemaObject([]string{"document_id"}, map[string]any{
				"document_id": PropString("Outline document UUID."),
				"limit":       PropIntDefault("Page size (1..100).", 25),
				"offset":      PropIntDefault("Pagination offset.", 0),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				documentID, err := StringArg(args, "document_id", "")
				if err != nil {
					return nil, err
				}
				id, err := outlineCleanID(documentID, "document_id")
				if err != nil {
					return nil, err
				}
				limit, err := IntArg(args, "limit", 25)
				if err != nil {
					return nil, err
				}
				offset, err := IntArg(args, "offset", 0)
				if err != nil {
					return nil, err
				}
				pageLimit, err := outlineCleanInt(limit, "limit", 1, outlineMaxLimit)
				if err != nil {
					return nil, err
				}
				pageOffset, err := outlineCleanInt(offset, "offset", 0, outlineMaxOffset)
				if err != nil {
					return nil, err
				}
				body, err := a.call(ctx, token, "revisions.list", map[string]any{"documentId": id, "limit": pageLimit, "offset": pageOffset})
				if err != nil {
					return nil, err
				}
				raw, err := a.rows(body, "revisions.list")
				if err != nil {
					return nil, err
				}
				rows := make([]map[string]any, 0, len(raw))
				for _, revision := range raw {
					rows = append(rows, outlineRevisionSummary(revision))
				}
				return paged("revisions", rows, body, pageOffset, pageLimit), nil
			}),
		read("outline_revision_get", "Error reading Outline revision", "Read one Outline revision's Markdown text in a bounded chunk; continue with next_offset (read-only).",
			SchemaObject([]string{"revision_id"}, map[string]any{
				"revision_id": PropString("Outline revision UUID."),
				"offset":      PropIntDefault("Chunk offset in characters.", 0),
				"chunk_size":  PropIntDefault("Chunk size (1..20000 characters).", 4000),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				revisionID, err := StringArg(args, "revision_id", "")
				if err != nil {
					return nil, err
				}
				revID, err := outlineCleanID(revisionID, "revision_id")
				if err != nil {
					return nil, err
				}
				offset, err := IntArg(args, "offset", 0)
				if err != nil {
					return nil, err
				}
				chunkSize, err := IntArg(args, "chunk_size", 4000)
				if err != nil {
					return nil, err
				}
				start, err := outlineCleanInt(offset, "offset", 0, outlineMaxOffset)
				if err != nil {
					return nil, err
				}
				size, err := outlineCleanInt(chunkSize, "chunk_size", 1, outlineMaxTextChunk)
				if err != nil {
					return nil, err
				}
				body, err := a.call(ctx, token, "revisions.info", map[string]any{"id": revID})
				if err != nil {
					return nil, err
				}
				revision, ok := ObjectValue(body["data"])
				if !ok {
					return nil, NewValueError("unexpected Outline revisions.info response shape")
				}
				text, _ := ValueString(revision["text"])
				result := map[string]any{"revision": outlineRevisionSummary(revision)}
				for key, value := range outlineTextChunk(text, start, size) {
					result[key] = value
				}
				return result, nil
			}),
		read("outline_comments_list", "Error listing Outline comments", "List Outline comments (as plain text), optionally for one document, collection or parent comment (read-only).",
			SchemaObject(nil, map[string]any{
				"document_id":       PropStringDefault("Optional document UUID filter.", ""),
				"collection_id":     PropStringDefault("Optional collection UUID filter.", ""),
				"parent_comment_id": PropStringDefault("Optional parent comment UUID filter.", ""),
				"limit":             PropIntDefault("Page size (1..100).", 25),
				"offset":            PropIntDefault("Pagination offset.", 0),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				limit, err := IntArg(args, "limit", 25)
				if err != nil {
					return nil, err
				}
				offset, err := IntArg(args, "offset", 0)
				if err != nil {
					return nil, err
				}
				pageLimit, err := outlineCleanInt(limit, "limit", 1, outlineMaxLimit)
				if err != nil {
					return nil, err
				}
				pageOffset, err := outlineCleanInt(offset, "offset", 0, outlineMaxOffset)
				if err != nil {
					return nil, err
				}
				payload := map[string]any{"limit": pageLimit, "offset": pageOffset}
				if documentID, err := StringArg(args, "document_id", ""); err != nil {
					return nil, err
				} else if strings.TrimSpace(documentID) != "" {
					cleaned, err := outlineCleanID(documentID, "document_id")
					if err != nil {
						return nil, err
					}
					payload["documentId"] = cleaned
				}
				if collectionID, err := StringArg(args, "collection_id", ""); err != nil {
					return nil, err
				} else if strings.TrimSpace(collectionID) != "" {
					cleaned, err := outlineCleanID(collectionID, "collection_id")
					if err != nil {
						return nil, err
					}
					payload["collectionId"] = cleaned
				}
				if parentID, err := StringArg(args, "parent_comment_id", ""); err != nil {
					return nil, err
				} else if strings.TrimSpace(parentID) != "" {
					cleaned, err := outlineCleanID(parentID, "parent_comment_id")
					if err != nil {
						return nil, err
					}
					payload["parentCommentId"] = cleaned
				}
				body, err := a.call(ctx, token, "comments.list", payload)
				if err != nil {
					return nil, err
				}
				raw, err := a.rows(body, "comments.list")
				if err != nil {
					return nil, err
				}
				rows := make([]map[string]any, 0, len(raw))
				for _, comment := range raw {
					rows = append(rows, outlineCommentSummary(comment))
				}
				return paged("comments", rows, body, pageOffset, pageLimit), nil
			}),
		create("outline_comment_create", "Error creating Outline comment", "Add a comment (Markdown text) to an Outline document, optionally as a reply to parent_comment_id.",
			SchemaObject([]string{"document_id", "text"}, map[string]any{
				"document_id":       PropString("Outline document UUID."),
				"text":              PropString("Comment Markdown text."),
				"parent_comment_id": PropStringDefault("Optional parent comment UUID.", ""),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				documentID, err := StringArg(args, "document_id", "")
				if err != nil {
					return nil, err
				}
				docID, err := outlineCleanID(documentID, "document_id")
				if err != nil {
					return nil, err
				}
				text, err := StringArg(args, "text", "")
				if err != nil {
					return nil, err
				}
				cleanText, err := outlineCleanText(text, "text", outlineMaxText, true)
				if err != nil {
					return nil, err
				}
				payload := map[string]any{"documentId": docID, "text": cleanText}
				if parentID, err := StringArg(args, "parent_comment_id", ""); err != nil {
					return nil, err
				} else if strings.TrimSpace(parentID) != "" {
					cleaned, err := outlineCleanID(parentID, "parent_comment_id")
					if err != nil {
						return nil, err
					}
					payload["parentCommentId"] = cleaned
				}
				body, err := a.call(ctx, token, "comments.create", payload)
				if err != nil {
					return nil, err
				}
				comment, _ := ObjectValue(body["data"])
				return map[string]any{"created": true, "comment": outlineCommentSummary(comment)}, nil
			}),
		update("outline_comment_update", "Error updating Outline comment", "Replace an Outline comment's content with new Markdown text.",
			SchemaObject([]string{"comment_id", "text"}, map[string]any{
				"comment_id": PropString("Outline comment UUID."),
				"text":       PropString("New comment Markdown text."),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				commentID, err := StringArg(args, "comment_id", "")
				if err != nil {
					return nil, err
				}
				id, err := outlineCleanID(commentID, "comment_id")
				if err != nil {
					return nil, err
				}
				text, err := StringArg(args, "text", "")
				if err != nil {
					return nil, err
				}
				cleanText, err := outlineCleanText(text, "text", outlineMaxText, true)
				if err != nil {
					return nil, err
				}
				body, err := a.call(ctx, token, "comments.update", map[string]any{"id": id, "text": cleanText})
				if err != nil {
					return nil, err
				}
				comment, _ := ObjectValue(body["data"])
				return map[string]any{"updated": true, "comment": outlineCommentSummary(comment)}, nil
			}),
		deleteTool("outline_comment_delete", "Error deleting Outline comment", "Delete an Outline comment (destructive).",
			SchemaObject([]string{"comment_id"}, map[string]any{"comment_id": PropString("Outline comment UUID.")}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				commentID, err := StringArg(args, "comment_id", "")
				if err != nil {
					return nil, err
				}
				id, err := outlineCleanID(commentID, "comment_id")
				if err != nil {
					return nil, err
				}
				if _, err := a.call(ctx, token, "comments.delete", map[string]any{"id": id}); err != nil {
					return nil, err
				}
				return map[string]any{"deleted": true, "id": id}, nil
			}),
		read("outline_shares_list", "Error listing Outline shares", "List Outline share links visible to the logged-in user, optionally filtered by query (read-only).",
			SchemaObject(nil, map[string]any{
				"query":  PropStringDefault("Optional title query.", ""),
				"limit":  PropIntDefault("Page size (1..100).", 25),
				"offset": PropIntDefault("Pagination offset.", 0),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				limit, err := IntArg(args, "limit", 25)
				if err != nil {
					return nil, err
				}
				offset, err := IntArg(args, "offset", 0)
				if err != nil {
					return nil, err
				}
				pageLimit, err := outlineCleanInt(limit, "limit", 1, outlineMaxLimit)
				if err != nil {
					return nil, err
				}
				pageOffset, err := outlineCleanInt(offset, "offset", 0, outlineMaxOffset)
				if err != nil {
					return nil, err
				}
				payload := map[string]any{"limit": pageLimit, "offset": pageOffset}
				if query, err := StringArg(args, "query", ""); err != nil {
					return nil, err
				} else if strings.TrimSpace(query) != "" {
					cleaned, err := outlineCleanText(query, "query", outlineMaxTitle, false)
					if err != nil {
						return nil, err
					}
					payload["query"] = cleaned
				}
				body, err := a.call(ctx, token, "shares.list", payload)
				if err != nil {
					return nil, err
				}
				raw, err := a.rows(body, "shares.list")
				if err != nil {
					return nil, err
				}
				rows := make([]map[string]any, 0, len(raw))
				for _, share := range raw {
					rows = append(rows, outlineShareSummary(share))
				}
				return paged("shares", rows, body, pageOffset, pageLimit), nil
			}),
		create("outline_share_create", "Error creating Outline share", "Create a share link for an Outline document; published=true makes the link publicly readable.",
			SchemaObject([]string{"document_id"}, map[string]any{
				"document_id":             PropString("Outline document UUID."),
				"published":               PropBoolDefault("Make the link publicly readable.", false),
				"include_child_documents": PropBoolDefault("Include child documents.", false),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				documentID, err := StringArg(args, "document_id", "")
				if err != nil {
					return nil, err
				}
				id, err := outlineCleanID(documentID, "document_id")
				if err != nil {
					return nil, err
				}
				published, err := BoolArg(args, "published", false)
				if err != nil {
					return nil, err
				}
				includeChildren, err := BoolArg(args, "include_child_documents", false)
				if err != nil {
					return nil, err
				}
				body, err := a.call(ctx, token, "shares.create", map[string]any{
					"documentId": id, "published": published, "includeChildDocuments": includeChildren,
				})
				if err != nil {
					return nil, err
				}
				share, _ := ObjectValue(body["data"])
				return map[string]any{"created": true, "share": outlineShareSummary(share)}, nil
			}),
		deleteTool("outline_share_revoke", "Error revoking Outline share", "Revoke an Outline share link so it stops working (destructive).",
			SchemaObject([]string{"share_id"}, map[string]any{"share_id": PropString("Outline share UUID.")}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				shareID, err := StringArg(args, "share_id", "")
				if err != nil {
					return nil, err
				}
				id, err := outlineCleanID(shareID, "share_id")
				if err != nil {
					return nil, err
				}
				if _, err := a.call(ctx, token, "shares.revoke", map[string]any{"id": id}); err != nil {
					return nil, err
				}
				return map[string]any{"revoked": true, "id": id}, nil
			}),
		read("outline_templates_list", "Error listing Outline templates", "List Outline templates (separate templates API in 1.13), optionally by collection or title query (read-only).",
			SchemaObject(nil, map[string]any{
				"collection_id": PropStringDefault("Optional collection UUID filter.", ""),
				"query":         PropStringDefault("Optional title query.", ""),
				"limit":         PropIntDefault("Page size (1..100).", 25),
				"offset":        PropIntDefault("Pagination offset.", 0),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				limit, err := IntArg(args, "limit", 25)
				if err != nil {
					return nil, err
				}
				offset, err := IntArg(args, "offset", 0)
				if err != nil {
					return nil, err
				}
				pageLimit, err := outlineCleanInt(limit, "limit", 1, outlineMaxLimit)
				if err != nil {
					return nil, err
				}
				pageOffset, err := outlineCleanInt(offset, "offset", 0, outlineMaxOffset)
				if err != nil {
					return nil, err
				}
				payload := map[string]any{"limit": pageLimit, "offset": pageOffset}
				if collectionID, err := StringArg(args, "collection_id", ""); err != nil {
					return nil, err
				} else if strings.TrimSpace(collectionID) != "" {
					cleaned, err := outlineCleanID(collectionID, "collection_id")
					if err != nil {
						return nil, err
					}
					payload["collectionId"] = cleaned
				}
				if query, err := StringArg(args, "query", ""); err != nil {
					return nil, err
				} else if strings.TrimSpace(query) != "" {
					cleaned, err := outlineCleanText(query, "query", outlineMaxTitle, false)
					if err != nil {
						return nil, err
					}
					payload["query"] = cleaned
				}
				body, err := a.call(ctx, token, "templates.list", payload)
				if err != nil {
					return nil, err
				}
				raw, err := a.rows(body, "templates.list")
				if err != nil {
					return nil, err
				}
				rows := make([]map[string]any, 0, len(raw))
				for _, template := range raw {
					rows = append(rows, outlineTemplateSummary(template))
				}
				return paged("templates", rows, body, pageOffset, pageLimit), nil
			}),
		create("outline_document_template_create", "Error creating Outline template", "Create an Outline template from an existing document (documents.templatize); the document is kept.",
			SchemaObject([]string{"document_id"}, map[string]any{
				"document_id":   PropString("Outline document UUID."),
				"collection_id": PropStringDefault("Optional target collection UUID.", ""),
				"publish":       PropBoolDefault("Publish the template.", false),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				documentID, err := StringArg(args, "document_id", "")
				if err != nil {
					return nil, err
				}
				id, err := outlineCleanID(documentID, "document_id")
				if err != nil {
					return nil, err
				}
				publish, err := BoolArg(args, "publish", false)
				if err != nil {
					return nil, err
				}
				payload := map[string]any{"id": id, "publish": publish}
				if collectionID, err := StringArg(args, "collection_id", ""); err != nil {
					return nil, err
				} else if strings.TrimSpace(collectionID) != "" {
					cleaned, err := outlineCleanID(collectionID, "collection_id")
					if err != nil {
						return nil, err
					}
					payload["collectionId"] = cleaned
				}
				body, err := a.call(ctx, token, "documents.templatize", payload)
				if err != nil {
					return nil, err
				}
				template, _ := ObjectValue(body["data"])
				return map[string]any{"created": true, "template": outlineTemplateSummary(template)}, nil
			}),
		create("outline_document_from_template_create", "Error creating Outline document from template", "Create an Outline document from a template. publish=true requires collection_id or parent_document_id.",
			SchemaObject([]string{"template_id"}, map[string]any{
				"template_id":        PropString("Outline template UUID."),
				"title":              PropStringDefault("Optional document title.", ""),
				"collection_id":      PropStringDefault("Optional collection UUID.", ""),
				"parent_document_id": PropStringDefault("Optional parent document UUID.", ""),
				"publish":            PropBoolDefault("Publish immediately.", false),
			}),
			func(ctx context.Context, token string, args map[string]any) (any, error) {
				templateID, err := StringArg(args, "template_id", "")
				if err != nil {
					return nil, err
				}
				id, err := outlineCleanID(templateID, "template_id")
				if err != nil {
					return nil, err
				}
				publish, err := BoolArg(args, "publish", false)
				if err != nil {
					return nil, err
				}
				payload := map[string]any{"templateId": id, "publish": publish}
				if title, err := StringArg(args, "title", ""); err != nil {
					return nil, err
				} else if strings.TrimSpace(title) != "" {
					cleaned, err := outlineCleanText(title, "title", outlineMaxTitle, false)
					if err != nil {
						return nil, err
					}
					payload["title"] = cleaned
				}
				collectionID, err := StringArg(args, "collection_id", "")
				if err != nil {
					return nil, err
				}
				parentID, err := StringArg(args, "parent_document_id", "")
				if err != nil {
					return nil, err
				}
				if strings.TrimSpace(collectionID) != "" {
					cleaned, err := outlineCleanID(collectionID, "collection_id")
					if err != nil {
						return nil, err
					}
					payload["collectionId"] = cleaned
				}
				if strings.TrimSpace(parentID) != "" {
					cleaned, err := outlineCleanID(parentID, "parent_document_id")
					if err != nil {
						return nil, err
					}
					payload["parentDocumentId"] = cleaned
				}
				if publish && strings.TrimSpace(collectionID) == "" && strings.TrimSpace(parentID) == "" {
					return nil, NewValueError("publish=true requires collection_id or parent_document_id.")
				}
				body, err := a.call(ctx, token, "documents.create", payload)
				if err != nil {
					return nil, err
				}
				doc, _ := ObjectValue(body["data"])
				return map[string]any{"created": true, "document": outlineDocumentSummary(doc)}, nil
			}),
	}
	return AppendTools(cat, tools...)
}

func outlineTool(name, prefix string, a *outlineAdapter, description string, readOnly, destructive, idempotent bool, schema json.RawMessage, maxChars int, run func(ctx context.Context, token string, args map[string]any) (any, error)) catalog.ToolDef {
	return Tool(name, description, readOnly, destructive, idempotent, true, schema, func(ctx context.Context, args map[string]any) (any, error) {
		token, err := a.token(ctx)
		if err != nil {
			return nil, err
		}
		result, err := run(ctx, token, args)
		if err != nil {
			return prefix + ": " + limits.SanitizeError(err, token), nil
		}
		if text, ok := result.(string); ok {
			return text, nil
		}
		return FormatJSON(result, maxChars), nil
	})
}

func outlineTransferTool(name, description, kind string, params map[string]string, upload, download bool) catalog.ToolDef {
	info := TransferInfo{
		Service: "outline", Kind: kind, Domain: "knowledge", Params: params,
		Upload: upload, Download: download,
	}
	if upload {
		info.MaxUploadSize = outlineAttachmentMax
		if kind == "import" {
			info.ContentTypes = outlineImportContentTypes
		}
	}
	return Tool(name, description, true, false, true, true, SchemaObject(nil, map[string]any{}),
		func(context.Context, map[string]any) (any, error) { return BuildTransferInfoJSON(info), nil })
}

// ---------------------------------------------------------------------------
// Transfers
// ---------------------------------------------------------------------------

// RegisterOutlineTransfers registers attachment/import uploads and Markdown export.
func RegisterOutlineTransfers(registry *transfers.TransferRegistry, cfg *config.AppConfig, credStore store.CredentialStore, httpClient *http.Client) error {
	RegisterCredentialSpec("outline", "Outline", "token")
	if ServiceBaseURL(cfg, "outline") == "" || !HasAnyUserFor(cfg, credStore, "outline", "token") {
		return nil
	}
	adapter := &outlineAdapter{cfg: cfg, creds: credStore, client: httpClient, base: ServiceBaseURL(cfg, "outline")}
	withUser := func(ctx context.Context, in transfers.UploadRequest) context.Context {
		return reqctx.WithUser(ctx, reqctx.RequestUser{Email: in.User.Email, Name: in.User.Name, UserID: in.User.UserID, Role: in.User.Role})
	}
	if err := registry.Register(transfers.TransferKind{
		Service: "outline", Kind: "attachment", Domain: "knowledge", MaxBytes: outlineAttachmentMax,
		Upload: func(ctx context.Context, in transfers.UploadRequest) (map[string]any, error) {
			ctx = withUser(ctx, in)
			token, err := adapter.token(ctx)
			if err != nil {
				return nil, err
			}
			name, err := outlineUploadName(in.Filename)
			if err != nil {
				return nil, err
			}
			payload := map[string]any{"name": name, "contentType": in.ContentType, "size": in.Size}
			if documentID := strings.TrimSpace(in.Params["document_id"]); documentID != "" {
				cleaned, err := outlineCleanID(documentID, "document_id")
				if err != nil {
					return nil, err
				}
				payload["documentId"] = cleaned
			}
			response, err := adapter.post(ctx, token, "attachments.create", payload)
			if err != nil {
				if response != nil && (response.StatusCode == 401 || response.StatusCode == 403) {
					return nil, &reqctx.PermissionDeniedError{Detail: fmt.Sprintf("Outline denied the attachment (HTTP %d).", response.StatusCode)}
				}
				return nil, err
			}
			body, err := response.JSON()
			if err != nil {
				return nil, err
			}
			bodyObject, _ := ObjectValue(body)
			data, _ := ObjectValue(bodyObject["data"])
			attachment, _ := ObjectValue(data["attachment"])
			if attachment == nil {
				return nil, NewValueError("unexpected Outline attachments.create response shape")
			}
			attachmentID, idOK := ValueString(attachment["id"])
			attachmentURL, urlOK := ValueString(attachment["url"])
			if !idOK || !urlOK {
				return nil, NewValueError("unexpected Outline attachments.create response shape")
			}
			baseURL := ServiceBaseURL(cfg, "outline")
			mode, _ := ValueString(data["mode"])
			var uploadResponse *HTTPResponse
			if mode == "put" {
				rawURL, _ := ValueString(data["url"])
				target, err := outlineResolve(baseURL, rawURL)
				if err != nil {
					return nil, err
				}
				dataRaw, _ := outlineMemberRaw(response.Body, "data")
				headersRaw, _ := outlineMemberRaw(dataRaw, "headers")
				pairs, err := outlineStringPairs(headersRaw)
				if err != nil {
					return nil, err
				}
				headers := http.Header{}
				for _, pair := range pairs {
					lower := strings.ToLower(pair[0])
					if lower == "content-length" || lower == "host" || lower == "authorization" {
						continue
					}
					headers.Set(pair[0], pair[1])
				}
				base, _ := url.Parse(baseURL + "/")
				if outlineSameOrigin(target, base) {
					headers.Set("Authorization", "Bearer "+token)
				}
				if headers.Get("Content-Type") == "" {
					headers.Set("Content-Type", in.ContentType)
				}
				uploadResponse, err = outlineDoBytes(ctx, cfg, httpClient, http.MethodPut, target.String(), headers, in.Body, in.Size)
				if err != nil {
					return nil, err
				}
			} else {
				uploadURL, ok := ValueString(data["uploadUrl"])
				if !ok || uploadURL == "" {
					return nil, NewValueError("unexpected Outline attachments.create response shape")
				}
				target, err := outlineResolve(baseURL, uploadURL)
				if err != nil {
					return nil, err
				}
				dataRaw, _ := outlineMemberRaw(response.Body, "data")
				formRaw, _ := outlineMemberRaw(dataRaw, "form")
				fields, err := outlineStringPairs(formRaw)
				if err != nil {
					return nil, err
				}
				uploadResponse, err = outlineUploadForm(ctx, cfg, httpClient, target, token, fields, name, in.ContentType, in.Size, in.Body)
				if err != nil {
					return nil, err
				}
			}
			if err := outlineCheckStatus(uploadResponse, "the attachment upload"); err != nil {
				return nil, err
			}
			return map[string]any{
				"attachment_id": attachmentID, "url": attachmentURL, "name": name,
				"content_type": in.ContentType, "size": in.Size,
				"markdown": outlineAttachmentMarkdown(name, in.ContentType, attachmentURL),
			}, nil
		},
	}); err != nil {
		return err
	}
	if err := registry.Register(transfers.TransferKind{
		Service: "outline", Kind: "import", Domain: "knowledge", MaxBytes: outlineImportMax,
		ContentTypes: outlineImportContentTypes,
		Upload: func(ctx context.Context, in transfers.UploadRequest) (map[string]any, error) {
			ctx = withUser(ctx, in)
			token, err := adapter.token(ctx)
			if err != nil {
				return nil, err
			}
			name, err := outlineUploadName(in.Filename)
			if err != nil {
				return nil, err
			}
			contentType, err := outlineImportContentType(name, in.ContentType)
			if err != nil {
				return nil, err
			}
			fields := [][2]string{}
			collectionID := strings.TrimSpace(in.Params["collection_id"])
			parentID := strings.TrimSpace(in.Params["parent_document_id"])
			if collectionID != "" {
				cleaned, err := outlineCleanID(collectionID, "collection_id")
				if err != nil {
					return nil, err
				}
				fields = append(fields, [2]string{"collectionId", cleaned})
			}
			if parentID != "" {
				cleaned, err := outlineCleanID(parentID, "parent_document_id")
				if err != nil {
					return nil, err
				}
				fields = append(fields, [2]string{"parentDocumentId", cleaned})
			}
			if len(fields) == 0 {
				return nil, NewValueError("collection_id or parent_document_id is required.")
			}
			publish := strings.ToLower(strings.TrimSpace(in.Params["publish"]))
			if publish == "" {
				publish = "false"
			}
			if publish != "true" && publish != "false" {
				return nil, NewValueError("publish must be true or false.")
			}
			fields = append(fields, [2]string{"publish", publish})
			target, err := url.Parse(adapter.base + "/api/documents.import")
			if err != nil {
				return nil, err
			}
			response, err := outlineUploadForm(ctx, cfg, httpClient, target, token, fields, name, contentType, in.Size, in.Body)
			if err != nil {
				return nil, err
			}
			if err := outlineCheckStatus(response, "the document import"); err != nil {
				return nil, err
			}
			body, err := response.JSON()
			if err != nil {
				return nil, err
			}
			bodyObject, _ := ObjectValue(body)
			doc, ok := ObjectValue(bodyObject["data"])
			if !ok {
				return nil, NewValueError("unexpected Outline documents.import response shape")
			}
			return map[string]any{"imported": true, "document": outlineDocumentSummary(doc)}, nil
		},
	}); err != nil {
		return err
	}
	return registry.Register(transfers.TransferKind{
		Service: "outline", Kind: "export", Domain: "knowledge",
		Download: func(ctx context.Context, in transfers.DownloadRequest) (*transfers.DownloadResponse, error) {
			ctx = reqctx.WithUser(ctx, reqctx.RequestUser{Email: in.User.Email, Name: in.User.Name, UserID: in.User.UserID, Role: in.User.Role})
			token, err := adapter.token(ctx)
			if err != nil {
				return nil, err
			}
			documentID, err := outlineCleanID(in.Params["id"], "id")
			if err != nil {
				return nil, err
			}
			response, err := adapter.post(ctx, token, "documents.export", map[string]any{"id": documentID})
			if err != nil {
				if response != nil {
					return &transfers.DownloadResponse{Body: io.NopCloser(bytes.NewReader(nil)), Status: response.StatusCode}, nil
				}
				return nil, err
			}
			body, err := response.JSON()
			if err != nil {
				return nil, err
			}
			bodyObject, _ := ObjectValue(body)
			text, ok := ValueString(bodyObject["data"])
			if !ok {
				return nil, NewValueError("unexpected Outline documents.export response shape")
			}
			title := ""
			if info, err := adapter.call(ctx, token, "documents.info", map[string]any{"id": documentID}); err == nil {
				if data, ok := ObjectValue(info["data"]); ok {
					if value, ok := ValueString(data["title"]); ok {
						title = value
					}
				}
			}
			stem := strings.Trim(outlineExportSanitizer.ReplaceAllString(title, "-"), "-.")
			stem = tandoorTruncateRunes(stem, 80)
			if stem == "" {
				stem = documentID
			}
			payload := []byte(text)
			length := int64(len(payload))
			return &transfers.DownloadResponse{
				Body: io.NopCloser(bytes.NewReader(payload)), ContentType: "text/markdown",
				ContentLength: &length, Filename: stem + ".md",
			}, nil
		},
	})
}

func outlineUploadForm(ctx context.Context, cfg *config.AppConfig, httpClient *http.Client, target *url.URL, token string, fields [][2]string, name, contentType string, size int64, body io.Reader) (*HTTPResponse, error) {
	payload, length, multipartContentType, err := outlineFormBody(fields, name, contentType, size, body)
	if err != nil {
		return nil, err
	}
	headers := http.Header{"Content-Type": {multipartContentType}}
	base, _ := url.Parse(ServiceBaseURL(cfg, "outline") + "/")
	if outlineSameOrigin(target, base) {
		headers.Set("Authorization", "Bearer "+token)
	}
	return outlineDoBytes(ctx, cfg, httpClient, http.MethodPost, target.String(), headers, payload, length)
}
