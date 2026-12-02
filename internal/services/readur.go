package services

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
)

const (
	readurMaxLimit        = 100
	readurMaxOffset       = 1_000_000
	readurMaxTextChunk    = 20_000
	readurMaxFilterChars  = 2_000
	readurMaxLabelIDs     = 50
	readurMaxLabelName    = 100
	readurMaxLabelDesc    = 1_000
	readurMaxLabelColor   = 32
	readurUploadMaxBytes  = 512 * 1024 * 1024
	readurSearchQuerySize = 1_000
)

var (
	readurLanguagePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,32}$`)
	readurLabelColorRegex = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	readurOCRStatuses     = []string{"completed", "failed", "pending", "processing"}
	readurSortFields      = []string{"created_at", "filename", "file_size", "mime_type", "ocr_confidence", "ocr_status", "updated_at"}
	readurSortOrders      = []string{"asc", "desc"}
	readurSearchModes     = []string{"boolean", "fuzzy", "phrase", "simple"}
)

// ReadurEnabled reports whether the service and at least one credential are
// configured.
func ReadurEnabled(cfg *config.AppConfig, credStore store.CredentialStore) bool {
	return ServiceBaseURL(cfg, "readur") != "" && HasAnyUserFor(cfg, credStore, "readur", "api_key")
}

// RegisterReadur ports the per-user Readur adapter.
func RegisterReadur(cat *catalog.Catalog, cfg *config.AppConfig, credStore store.CredentialStore, httpClient *http.Client) *catalog.Catalog {
	if cfg == nil || !ReadurEnabled(cfg, credStore) {
		return cat
	}
	baseURL := ServiceBaseURL(cfg, "readur")
	maxChars := MaxChars(cfg)

	tokenFor := func(ctx context.Context) (string, error) {
		creds, err := ResolveUserCreds(ctx, cfg, credStore, "readur")
		if err != nil {
			return "", err
		}
		token := CredValue(creds, "api_key")
		if token == "" {
			email, _ := RequireUserEmail(ctx, cfg)
			return "", readurNotConfigured(email)
		}
		return token, nil
	}

	headersFor := func(token string) http.Header {
		headers := http.Header{}
		headers.Set("Authorization", "Bearer "+token)
		headers.Set("Accept", "application/json")
		return headers
	}

	request := func(ctx context.Context, token, method, path string, query url.Values, body any, noRedirect bool) (*HTTPResponse, error) {
		return DoRequest(ctx, cfg, httpClient, RequestOptions{
			Method:     method,
			BaseURL:    baseURL,
			Path:       path,
			Query:      query,
			Headers:    headersFor(token),
			JSONBody:   body,
			NoRedirect: noRedirect,
		})
	}

	listParams := func(args map[string]any, defaultLimit int) (url.Values, int, error) {
		limit, err := IntArg(args, "limit", defaultLimit)
		if err != nil {
			return nil, 0, err
		}
		offset, err := IntArg(args, "offset", 0)
		if err != nil {
			return nil, 0, err
		}
		pageLimit, err := readurCleanInt(limit, "limit", 1, readurMaxLimit)
		if err != nil {
			return nil, 0, err
		}
		pageOffset, err := readurCleanInt(offset, "offset", 0, readurMaxOffset)
		if err != nil {
			return nil, 0, err
		}
		return url.Values{"limit": {strconv.Itoa(pageLimit)}, "offset": {strconv.Itoa(pageOffset)}}, pageOffset, nil
	}

	applyFilters := func(args map[string]any, params url.Values, includeQuery bool) error {
		if includeQuery {
			query, err := StringArg(args, "query", "")
			if err != nil {
				return err
			}
			if strings.TrimSpace(query) != "" {
				if RuneLen(query) > readurSearchQuerySize {
					return NewValueError("query exceeds %d characters.", readurSearchQuerySize)
				}
				params.Set("query", query)
			}
		}
		for _, field := range []string{"tags", "mime_types", "label_ids"} {
			value, err := StringArg(args, field, "")
			if err != nil {
				return err
			}
			items, err := readurCleanIDList(value, field)
			if err != nil {
				return err
			}
			if len(items) > 0 {
				params.Set(field, strings.Join(items, ","))
			}
		}
		status, err := StringArg(args, "ocr_status", "")
		if err != nil {
			return err
		}
		if clean, err := readurCleanStatus(status, "ocr_status", readurOCRStatuses); err != nil {
			return err
		} else if clean != "" {
			params.Set("ocr_status", clean)
		}
		sortBy, err := StringArg(args, "sort_by", "")
		if err != nil {
			return err
		}
		if clean, err := readurCleanStatus(sortBy, "sort_by", readurSortFields); err != nil {
			return err
		} else if clean != "" {
			params.Set("sort_by", clean)
		}
		sortOrder, err := StringArg(args, "sort_order", "")
		if err != nil {
			return err
		}
		if clean, err := readurCleanStatus(sortOrder, "sort_order", readurSortOrders); err != nil {
			return err
		} else if clean != "" {
			params.Set("sort_order", clean)
		}
		return nil
	}

	documentsList := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		params, pageOffset, err := listParams(args, 25)
		if err != nil {
			return ErrorResult("Error listing Readur documents", err), nil
		}
		if err := applyFilters(args, params, false); err != nil {
			return ErrorResult("Error listing Readur documents", err), nil
		}
		response, err := request(ctx, token, http.MethodGet, "/api/documents", params, nil, false)
		if err != nil {
			return ErrorResult("Error listing Readur documents", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error listing Readur documents", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error listing Readur documents", err), nil
		}
		object, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error listing Readur documents", NewValueError("unexpected Readur documents response shape")), nil
		}
		rawDocuments, ok := ArrayValue(object["documents"])
		if !ok {
			return ErrorResult("Error listing Readur documents", NewValueError("unexpected Readur documents response shape")), nil
		}
		documents := make([]any, 0, len(rawDocuments))
		for _, raw := range rawDocuments {
			document, ok := ObjectValue(raw)
			if !ok {
				continue
			}
			documents = append(documents, readurDocumentSummary(document))
		}
		pagination, _ := ObjectValue(object["pagination"])
		total, pageHasMore, pageNext := readurPageMeta(pagination["total"], pageOffset, len(documents))
		hasMore := any(pageHasMore)
		if total == nil {
			if value, ok := pagination["has_more"]; ok {
				hasMore = value
			}
		}
		if flag, ok := hasMore.(bool); ok {
			if flag {
				pageNext = int64(pageOffset + len(documents))
			} else {
				pageNext = nil
			}
		}
		return FormatJSON(map[string]any{
			"returned":    len(documents),
			"total":       total,
			"has_more":    hasMore,
			"next_offset": pageNext,
			"documents":   documents,
		}, maxChars), nil
	}

	documentsSearch := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		params, pageOffset, err := listParams(args, 25)
		if err != nil {
			return ErrorResult("Error searching Readur", err), nil
		}
		if err := applyFilters(args, params, true); err != nil {
			return ErrorResult("Error searching Readur", err), nil
		}
		response, err := request(ctx, token, http.MethodGet, "/api/search", params, nil, false)
		if err != nil {
			return ErrorResult("Error searching Readur", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error searching Readur", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error searching Readur", err), nil
		}
		object, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error searching Readur", NewValueError("unexpected Readur search response shape")), nil
		}
		rawResults, ok := ArrayValue(object["documents"])
		if !ok {
			return ErrorResult("Error searching Readur", NewValueError("unexpected Readur search response shape")), nil
		}
		results := make([]any, 0, len(rawResults))
		for _, raw := range rawResults {
			hit, ok := ObjectValue(raw)
			if !ok {
				continue
			}
			results = append(results, readurSearchHitSummary(hit))
		}
		total, hasMore, nextOffset := readurPageMeta(object["total"], pageOffset, len(results))
		query := ""
		if value, ok := params["query"]; ok && len(value) > 0 {
			query = value[0]
		}
		suggestions := object["suggestions"]
		if suggestions == nil {
			suggestions = []any{}
		}
		return FormatJSON(map[string]any{
			"query":         query,
			"returned":      len(results),
			"total":         total,
			"has_more":      hasMore,
			"next_offset":   nextOffset,
			"query_time_ms": object["query_time_ms"],
			"suggestions":   suggestions,
			"results":       results,
		}, maxChars), nil
	}

	enhancedSearch := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		params, pageOffset, err := listParams(args, 25)
		if err != nil {
			return ErrorResult("Error searching Readur", err), nil
		}
		includeSnippets, err := BoolArg(args, "include_snippets", true)
		if err != nil {
			return ErrorResult("Error searching Readur", err), nil
		}
		params.Set("include_snippets", strconv.FormatBool(includeSnippets))
		searchMode, err := StringArg(args, "search_mode", "simple")
		if err != nil {
			return ErrorResult("Error searching Readur", err), nil
		}
		mode, err := readurCleanStatus(searchMode, "search_mode", readurSearchModes)
		if err != nil {
			return ErrorResult("Error searching Readur", err), nil
		}
		if mode != "" {
			params.Set("search_mode", mode)
		}
		snippetLength, err := IntArg(args, "snippet_length", 200)
		if err != nil {
			return ErrorResult("Error searching Readur", err), nil
		}
		if snippetLength != 200 {
			clean, err := readurCleanInt(snippetLength, "snippet_length", 1, 2000)
			if err != nil {
				return ErrorResult("Error searching Readur", err), nil
			}
			params.Set("snippet_length", strconv.Itoa(clean))
		}
		if err := applyFilters(args, params, true); err != nil {
			return ErrorResult("Error searching Readur", err), nil
		}
		response, err := request(ctx, token, http.MethodGet, "/api/search/enhanced", params, nil, false)
		if err != nil {
			return ErrorResult("Error searching Readur", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error searching Readur", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error searching Readur", err), nil
		}
		object, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error searching Readur", NewValueError("unexpected Readur enhanced search response shape")), nil
		}
		rawResults, ok := ArrayValue(object["documents"])
		if !ok {
			return ErrorResult("Error searching Readur", NewValueError("unexpected Readur enhanced search response shape")), nil
		}
		results := make([]any, 0, len(rawResults))
		for _, raw := range rawResults {
			hit, ok := ObjectValue(raw)
			if !ok {
				continue
			}
			results = append(results, readurSearchHitSummary(hit))
		}
		total, hasMore, nextOffset := readurPageMeta(object["total"], pageOffset, len(results))
		query := ""
		if value, ok := params["query"]; ok && len(value) > 0 {
			query = value[0]
		}
		responseMode := "simple"
		if value, ok := params["search_mode"]; ok && len(value) > 0 {
			responseMode = value[0]
		}
		suggestions := object["suggestions"]
		if suggestions == nil {
			suggestions = []any{}
		}
		return FormatJSON(map[string]any{
			"query":         query,
			"search_mode":   responseMode,
			"returned":      len(results),
			"total":         total,
			"has_more":      hasMore,
			"next_offset":   nextOffset,
			"query_time_ms": object["query_time_ms"],
			"suggestions":   suggestions,
			"results":       results,
		}, maxChars), nil
	}

	searchFacets := func(ctx context.Context, _ map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		response, err := request(ctx, token, http.MethodGet, "/api/search/facets", nil, nil, false)
		if err != nil {
			return ErrorResult("Error reading Readur search facets", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error reading Readur search facets", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error reading Readur search facets", err), nil
		}
		object, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error reading Readur search facets", NewValueError("unexpected Readur search facets response shape")), nil
		}
		mimeTypes := object["mime_types"]
		if mimeTypes == nil {
			mimeTypes = []any{}
		}
		tags := object["tags"]
		if tags == nil {
			tags = []any{}
		}
		return FormatJSON(map[string]any{"mime_types": mimeTypes, "tags": tags}, maxChars), nil
	}

	documentGet := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		rawID, err := StringArg(args, "document_id", "")
		if err != nil {
			return ErrorResult("Error reading Readur document", err), nil
		}
		documentID, err := readurCleanUUID(rawID, "document_id")
		if err != nil {
			return ErrorResult("Error reading Readur document", err), nil
		}
		response, err := request(ctx, token, http.MethodGet, "/api/documents/"+url.PathEscape(documentID), nil, nil, false)
		if err != nil {
			return ErrorResult("Error reading Readur document", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error reading Readur document", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error reading Readur document", err), nil
		}
		document, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error reading Readur document", NewValueError("unexpected Readur document response shape")), nil
		}
		return FormatJSON(map[string]any{"document": readurDocumentSummary(document)}, maxChars), nil
	}

	documentDelete := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		rawID, err := StringArg(args, "document_id", "")
		if err != nil {
			return ErrorResult("Error deleting Readur document", err), nil
		}
		documentID, err := readurCleanUUID(rawID, "document_id")
		if err != nil {
			return ErrorResult("Error deleting Readur document", err), nil
		}
		response, err := request(ctx, token, http.MethodDelete, "/api/documents/"+url.PathEscape(documentID), nil, nil, true)
		if err != nil {
			return ErrorResult("Error deleting Readur document", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error deleting Readur document", err), nil
		}
		return FormatJSON(map[string]any{"deleted": true, "id": documentID}, maxChars), nil
	}

	ocrTextGet := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		rawID, err := StringArg(args, "document_id", "")
		if err != nil {
			return ErrorResult("Error reading Readur OCR text", err), nil
		}
		documentID, err := readurCleanUUID(rawID, "document_id")
		if err != nil {
			return ErrorResult("Error reading Readur OCR text", err), nil
		}
		offset, err := IntArg(args, "offset", 0)
		if err != nil {
			return ErrorResult("Error reading Readur OCR text", err), nil
		}
		start, err := readurCleanInt(offset, "offset", 0, readurMaxOffset)
		if err != nil {
			return ErrorResult("Error reading Readur OCR text", err), nil
		}
		chunkSize, err := IntArg(args, "chunk_size", 4000)
		if err != nil {
			return ErrorResult("Error reading Readur OCR text", err), nil
		}
		chunk, err := readurCleanInt(chunkSize, "chunk_size", 1, readurMaxTextChunk)
		if err != nil {
			return ErrorResult("Error reading Readur OCR text", err), nil
		}
		response, err := request(ctx, token, http.MethodGet, "/api/documents/"+url.PathEscape(documentID)+"/ocr", nil, nil, false)
		if err != nil {
			return ErrorResult("Error reading Readur OCR text", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error reading Readur OCR text", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error reading Readur OCR text", err), nil
		}
		object, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error reading Readur OCR text", NewValueError("unexpected Readur OCR response shape")), nil
		}
		text, _ := ValueString(object["ocr_text"])
		runes := []rune(text)
		begin := start
		if begin > len(runes) {
			begin = len(runes)
		}
		end := begin + chunk
		if end > len(runes) {
			end = len(runes)
		}
		piece := string(runes[begin:end])
		responseID := any(documentID)
		if value, exists := object["id"]; exists {
			responseID = value
		}
		hasMore := begin+RuneLen(piece) < len(runes)
		var nextOffset any
		if hasMore {
			nextOffset = int64(begin + RuneLen(piece))
		}
		return FormatJSON(map[string]any{
			"document_id":    responseID,
			"filename":       object["filename"],
			"ocr_status":     object["ocr_status"],
			"ocr_confidence": object["ocr_confidence"],
			"has_ocr_text":   object["has_ocr_text"],
			"total_chars":    len(runes),
			"offset":         begin,
			"chunk_size":     RuneLen(piece),
			"text":           piece,
			"has_more":       hasMore,
			"next_offset":    nextOffset,
		}, maxChars), nil
	}

	ocrRetry := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		rawID, err := StringArg(args, "document_id", "")
		if err != nil {
			return ErrorResult("Error retrying Readur OCR", err), nil
		}
		documentID, err := readurCleanUUID(rawID, "document_id")
		if err != nil {
			return ErrorResult("Error retrying Readur OCR", err), nil
		}
		language, err := StringArg(args, "language", "")
		if err != nil {
			return ErrorResult("Error retrying Readur OCR", err), nil
		}
		payload := map[string]any{}
		if trimmed := strings.TrimSpace(language); trimmed != "" {
			if !readurLanguagePattern.MatchString(trimmed) {
				return ErrorResult("Error retrying Readur OCR", NewValueError("language must be a OCR language code such as 'deu'.")), nil
			}
			payload["language"] = trimmed
		}
		response, err := request(ctx, token, http.MethodPost, "/api/documents/"+url.PathEscape(documentID)+"/ocr/retry", nil, payload, true)
		if err != nil {
			return ErrorResult("Error retrying Readur OCR", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error retrying Readur OCR", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error retrying Readur OCR", err), nil
		}
		object, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error retrying Readur OCR", NewValueError("unexpected Readur OCR retry response shape")), nil
		}
		return FormatJSON(map[string]any{
			"queued":      object["queued"],
			"success":     object["success"],
			"message":     object["message"],
			"document_id": documentID,
		}, maxChars), nil
	}

	retryHistory := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		rawID, err := StringArg(args, "document_id", "")
		if err != nil {
			return ErrorResult("Error reading Readur OCR retry history", err), nil
		}
		documentID, err := readurCleanUUID(rawID, "document_id")
		if err != nil {
			return ErrorResult("Error reading Readur OCR retry history", err), nil
		}
		response, err := request(ctx, token, http.MethodGet, "/api/documents/"+url.PathEscape(documentID)+"/ocr/retry/history", nil, nil, false)
		if err != nil {
			return ErrorResult("Error reading Readur OCR retry history", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error reading Readur OCR retry history", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error reading Readur OCR retry history", err), nil
		}
		object, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error reading Readur OCR retry history", NewValueError("unexpected Readur OCR retry history response shape")), nil
		}
		history, ok := ArrayValue(object["retry_history"])
		if !ok {
			return ErrorResult("Error reading Readur OCR retry history", NewValueError("unexpected Readur OCR retry history response shape")), nil
		}
		responseID := any(documentID)
		if value, exists := object["document_id"]; exists {
			responseID = value
		}
		return FormatJSON(map[string]any{
			"document_id":   responseID,
			"total_retries": object["total_retries"],
			"retry_history": history,
		}, maxChars), nil
	}

	labelsList := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		limit, err := IntArg(args, "limit", 100)
		if err != nil {
			return ErrorResult("Error listing Readur labels", err), nil
		}
		offset, err := IntArg(args, "offset", 0)
		if err != nil {
			return ErrorResult("Error listing Readur labels", err), nil
		}
		pageLimit, err := readurCleanInt(limit, "limit", 1, readurMaxLimit)
		if err != nil {
			return ErrorResult("Error listing Readur labels", err), nil
		}
		pageOffset, err := readurCleanInt(offset, "offset", 0, readurMaxOffset)
		if err != nil {
			return ErrorResult("Error listing Readur labels", err), nil
		}
		includeCounts, err := BoolArg(args, "include_counts", true)
		if err != nil {
			return ErrorResult("Error listing Readur labels", err), nil
		}
		params := url.Values{"include_counts": {strconv.FormatBool(includeCounts)}}
		response, err := request(ctx, token, http.MethodGet, "/api/labels", params, nil, false)
		if err != nil {
			return ErrorResult("Error listing Readur labels", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error listing Readur labels", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error listing Readur labels", err), nil
		}
		rawLabels, ok := ArrayValue(body)
		if !ok {
			return ErrorResult("Error listing Readur labels", NewValueError("unexpected Readur labels response shape")), nil
		}
		labels := make([]any, 0, len(rawLabels))
		for _, raw := range rawLabels {
			label, ok := ObjectValue(raw)
			if !ok {
				continue
			}
			labels = append(labels, readurLabelFull(label))
		}
		page, hasMore, nextOffset := readurClientPage(labels, pageOffset, pageLimit)
		return FormatJSON(map[string]any{
			"returned":    len(page),
			"total":       len(labels),
			"has_more":    hasMore,
			"next_offset": nextOffset,
			"labels":      page,
		}, maxChars), nil
	}

	labelCreate := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		name, err := StringArg(args, "name", "")
		if err != nil {
			return ErrorResult("Error creating Readur label", err), nil
		}
		cleanName, err := readurCleanText(name, "name", readurMaxLabelName, true)
		if err != nil {
			return ErrorResult("Error creating Readur label", err), nil
		}
		color, err := StringArg(args, "color", "")
		if err != nil {
			return ErrorResult("Error creating Readur label", err), nil
		}
		cleanColor, err := readurCleanLabelColor(color)
		if err != nil {
			return ErrorResult("Error creating Readur label", err), nil
		}
		payload := map[string]any{"name": cleanName, "color": cleanColor}
		description, err := StringArg(args, "description", "")
		if err != nil {
			return ErrorResult("Error creating Readur label", err), nil
		}
		if description != "" {
			clean, err := readurCleanText(description, "description", readurMaxLabelDesc, false)
			if err != nil {
				return ErrorResult("Error creating Readur label", err), nil
			}
			payload["description"] = clean
		}
		background, err := StringArg(args, "background_color", "")
		if err != nil {
			return ErrorResult("Error creating Readur label", err), nil
		}
		if background != "" {
			clean, err := readurCleanLabelColor(background)
			if err != nil {
				return ErrorResult("Error creating Readur label", err), nil
			}
			payload["background_color"] = clean
		}
		icon, err := StringArg(args, "icon", "")
		if err != nil {
			return ErrorResult("Error creating Readur label", err), nil
		}
		if icon != "" {
			clean, err := readurCleanText(icon, "icon", readurMaxLabelColor, false)
			if err != nil {
				return ErrorResult("Error creating Readur label", err), nil
			}
			payload["icon"] = clean
		}
		response, err := request(ctx, token, http.MethodPost, "/api/labels", nil, payload, true)
		if err != nil {
			return ErrorResult("Error creating Readur label", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error creating Readur label", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error creating Readur label", err), nil
		}
		label, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error creating Readur label", NewValueError("unexpected Readur label response shape")), nil
		}
		return FormatJSON(map[string]any{"created": true, "label": readurLabelFull(label)}, maxChars), nil
	}

	labelUpdate := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		rawID, err := StringArg(args, "label_id", "")
		if err != nil {
			return ErrorResult("Error updating Readur label", err), nil
		}
		labelID, err := readurCleanUUID(rawID, "label_id")
		if err != nil {
			return ErrorResult("Error updating Readur label", err), nil
		}
		payload := map[string]any{}
		if name, present, err := StringArgPresent(args, "name"); err != nil {
			return ErrorResult("Error updating Readur label", err), nil
		} else if present {
			clean, err := readurCleanText(name, "name", readurMaxLabelName, true)
			if err != nil {
				return ErrorResult("Error updating Readur label", err), nil
			}
			payload["name"] = clean
		}
		if description, present, err := StringArgPresent(args, "description"); err != nil {
			return ErrorResult("Error updating Readur label", err), nil
		} else if present {
			clean, err := readurCleanText(description, "description", readurMaxLabelDesc, false)
			if err != nil {
				return ErrorResult("Error updating Readur label", err), nil
			}
			payload["description"] = clean
		}
		for _, field := range []string{"color", "background_color"} {
			if value, present, err := StringArgPresent(args, field); err != nil {
				return ErrorResult("Error updating Readur label", err), nil
			} else if present {
				clean, err := readurCleanLabelColor(value)
				if err != nil {
					return ErrorResult("Error updating Readur label", err), nil
				}
				payload[field] = clean
			}
		}
		if icon, present, err := StringArgPresent(args, "icon"); err != nil {
			return ErrorResult("Error updating Readur label", err), nil
		} else if present {
			clean, err := readurCleanText(icon, "icon", readurMaxLabelColor, false)
			if err != nil {
				return ErrorResult("Error updating Readur label", err), nil
			}
			payload["icon"] = clean
		}
		if len(payload) == 0 {
			return ErrorResult("Error updating Readur label", NewValueError("Provide at least one field to update.")), nil
		}
		response, err := request(ctx, token, http.MethodPut, "/api/labels/"+url.PathEscape(labelID), nil, payload, true)
		if err != nil {
			return ErrorResult("Error updating Readur label", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error updating Readur label", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error updating Readur label", err), nil
		}
		label, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error updating Readur label", NewValueError("unexpected Readur label response shape")), nil
		}
		return FormatJSON(map[string]any{"updated": true, "label": readurLabelFull(label)}, maxChars), nil
	}

	labelDelete := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		rawID, err := StringArg(args, "label_id", "")
		if err != nil {
			return ErrorResult("Error deleting Readur label", err), nil
		}
		labelID, err := readurCleanUUID(rawID, "label_id")
		if err != nil {
			return ErrorResult("Error deleting Readur label", err), nil
		}
		response, err := request(ctx, token, http.MethodDelete, "/api/labels/"+url.PathEscape(labelID), nil, nil, true)
		if err != nil {
			return ErrorResult("Error deleting Readur label", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error deleting Readur label", err), nil
		}
		return FormatJSON(map[string]any{"deleted": true, "id": labelID}, maxChars), nil
	}

	documentLabelsList := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		rawID, err := StringArg(args, "document_id", "")
		if err != nil {
			return ErrorResult("Error reading Readur document labels", err), nil
		}
		documentID, err := readurCleanUUID(rawID, "document_id")
		if err != nil {
			return ErrorResult("Error reading Readur document labels", err), nil
		}
		response, err := request(ctx, token, http.MethodGet, "/api/labels/documents/"+url.PathEscape(documentID), nil, nil, false)
		if err != nil {
			return ErrorResult("Error reading Readur document labels", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error reading Readur document labels", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error reading Readur document labels", err), nil
		}
		labels, err := readurLabelList(body)
		if err != nil {
			return ErrorResult("Error reading Readur document labels", err), nil
		}
		return FormatJSON(map[string]any{"count": len(labels), "labels": labels}, maxChars), nil
	}

	documentLabelsSet := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		rawID, err := StringArg(args, "document_id", "")
		if err != nil {
			return ErrorResult("Error setting Readur document labels", err), nil
		}
		documentID, err := readurCleanUUID(rawID, "document_id")
		if err != nil {
			return ErrorResult("Error setting Readur document labels", err), nil
		}
		labelIDs, present, err := StringSliceArg(args, "label_ids")
		if err != nil {
			return ErrorResult("Error setting Readur document labels", err), nil
		}
		if !present {
			return ErrorResult("Error setting Readur document labels", NewValueError("label_ids must be a list of strings.")), nil
		}
		clean, err := readurCleanLabelIDs(labelIDs)
		if err != nil {
			return ErrorResult("Error setting Readur document labels", err), nil
		}
		response, err := request(ctx, token, http.MethodPut, "/api/labels/documents/"+url.PathEscape(documentID), nil, map[string]any{"label_ids": clean}, true)
		if err != nil {
			return ErrorResult("Error setting Readur document labels", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error setting Readur document labels", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error setting Readur document labels", err), nil
		}
		labels, err := readurLabelList(body)
		if err != nil {
			return ErrorResult("Error setting Readur document labels", err), nil
		}
		return FormatJSON(map[string]any{"set": true, "count": len(labels), "labels": labels}, maxChars), nil
	}

	documentLabelAdd := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		documentID, labelID, failure, ok := readurDocumentLabelIDs(args, "Error adding Readur document label")
		if !ok {
			return failure, nil
		}
		path := "/api/labels/documents/" + url.PathEscape(documentID) + "/labels/" + url.PathEscape(labelID)
		response, err := request(ctx, token, http.MethodPost, path, nil, nil, true)
		if err != nil {
			return ErrorResult("Error adding Readur document label", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error adding Readur document label", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error adding Readur document label", err), nil
		}
		labels := []any{}
		if _, isList := ArrayValue(body); isList {
			labels, _ = readurLabelList(body)
		}
		return FormatJSON(map[string]any{"added": true, "count": len(labels), "labels": labels}, maxChars), nil
	}

	documentLabelRemove := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		documentID, labelID, failure, ok := readurDocumentLabelIDs(args, "Error removing Readur document label")
		if !ok {
			return failure, nil
		}
		path := "/api/labels/documents/" + url.PathEscape(documentID) + "/labels/" + url.PathEscape(labelID)
		response, err := request(ctx, token, http.MethodDelete, path, nil, nil, true)
		if err != nil {
			return ErrorResult("Error removing Readur document label", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error removing Readur document label", err), nil
		}
		return FormatJSON(map[string]any{"removed": true, "document_id": documentID, "label_id": labelID}, maxChars), nil
	}

	ocrLanguagesList := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		limit, err := IntArg(args, "limit", 100)
		if err != nil {
			return ErrorResult("Error listing Readur OCR languages", err), nil
		}
		offset, err := IntArg(args, "offset", 0)
		if err != nil {
			return ErrorResult("Error listing Readur OCR languages", err), nil
		}
		pageLimit, err := readurCleanInt(limit, "limit", 1, readurMaxLimit)
		if err != nil {
			return ErrorResult("Error listing Readur OCR languages", err), nil
		}
		pageOffset, err := readurCleanInt(offset, "offset", 0, readurMaxOffset)
		if err != nil {
			return ErrorResult("Error listing Readur OCR languages", err), nil
		}
		response, err := request(ctx, token, http.MethodGet, "/api/ocr/languages", nil, nil, false)
		if err != nil {
			return ErrorResult("Error listing Readur OCR languages", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error listing Readur OCR languages", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error listing Readur OCR languages", err), nil
		}
		object, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error listing Readur OCR languages", NewValueError("unexpected Readur OCR languages response shape")), nil
		}
		rawLanguages, ok := ArrayValue(object["available_languages"])
		if !ok {
			return ErrorResult("Error listing Readur OCR languages", NewValueError("unexpected Readur OCR languages response shape")), nil
		}
		languages := make([]any, 0, len(rawLanguages))
		for _, raw := range rawLanguages {
			language, ok := ObjectValue(raw)
			if !ok {
				continue
			}
			languages = append(languages, map[string]any{
				"code":      language["code"],
				"name":      language["name"],
				"installed": language["installed"],
			})
		}
		page, hasMore, nextOffset := readurClientPage(languages, pageOffset, pageLimit)
		return FormatJSON(map[string]any{
			"returned":              len(page),
			"total":                 len(languages),
			"has_more":              hasMore,
			"next_offset":           nextOffset,
			"current_user_language": object["current_user_language"],
			"languages":             page,
		}, maxChars), nil
	}

	documentTransferInfo := func(_ context.Context, _ map[string]any) (any, error) {
		return BuildTransferInfoJSON(TransferInfo{
			Service: "readur",
			Kind:    "document",
			Domain:  "knowledge",
			Params: map[string]string{
				"id":           "document UUID for downloads",
				"ocr_language": "optional OCR language code for uploads (e.g. deu)",
				"label_ids":    "optional comma-separated label UUIDs to attach on upload",
			},
			Upload:        true,
			Download:      true,
			MaxUploadSize: readurUploadMaxBytes,
		}), nil
	}

	thumbnailTransferInfo := func(_ context.Context, _ map[string]any) (any, error) {
		return BuildTransferInfoJSON(TransferInfo{
			Service:  "readur",
			Kind:     "thumbnail",
			Domain:   "knowledge",
			Params:   map[string]string{"id": "document UUID for downloads"},
			Download: true,
		}), nil
	}

	const (
		readOnly    = true
		openWorld   = true
		destructive = true
	)
	tools := []catalog.ToolDef{
		Tool("readur_documents_list", "List the logged-in user's Readur documents with filters and paging (read-only).",
			readOnly, false, true, openWorld,
			SchemaObject(nil, map[string]any{
				"ocr_status": PropStringDefault("Optional OCR status filter.", ""),
				"mime_types": PropStringDefault("Optional comma-separated MIME types.", ""),
				"label_ids":  PropStringDefault("Optional comma-separated label UUIDs.", ""),
				"tags":       PropStringDefault("Optional comma-separated tags.", ""),
				"sort_by":    PropStringDefault("Optional sort field.", ""),
				"sort_order": PropStringDefault("Optional sort order: asc or desc.", ""),
				"limit":      PropIntDefault("Page size (1..100).", 25),
				"offset":     PropIntDefault("Pagination offset.", 0),
			}), documentsList),
		Tool("readur_documents_search", "Search the user's Readur documents in simple mode (no snippets, newest first) (read-only).",
			readOnly, false, true, openWorld,
			SchemaObject(nil, map[string]any{
				"query":      PropStringDefault("Optional search query.", ""),
				"tags":       PropStringDefault("Optional comma-separated tags.", ""),
				"mime_types": PropStringDefault("Optional comma-separated MIME types.", ""),
				"label_ids":  PropStringDefault("Optional comma-separated label UUIDs.", ""),
				"ocr_status": PropStringDefault("Optional OCR status filter.", ""),
				"sort_by":    PropStringDefault("Optional sort field.", ""),
				"sort_order": PropStringDefault("Optional sort order: asc or desc.", ""),
				"limit":      PropIntDefault("Page size (1..100).", 25),
				"offset":     PropIntDefault("Pagination offset.", 0),
			}), documentsSearch),
		Tool("readur_documents_enhanced_search", "Search Readur documents with a mode (simple|phrase|boolean|fuzzy), relevance rank and snippets (read-only).",
			readOnly, false, true, openWorld,
			SchemaObject(nil, map[string]any{
				"query":            PropStringDefault("Optional search query.", ""),
				"search_mode":      PropStringDefault("Search mode: simple, phrase, boolean or fuzzy.", "simple"),
				"include_snippets": PropBoolDefault("Include matching text snippets.", true),
				"snippet_length":   PropIntDefault("Snippet length (1..2000).", 200),
				"tags":             PropStringDefault("Optional comma-separated tags.", ""),
				"mime_types":       PropStringDefault("Optional comma-separated MIME types.", ""),
				"label_ids":        PropStringDefault("Optional comma-separated label UUIDs.", ""),
				"ocr_status":       PropStringDefault("Optional OCR status filter.", ""),
				"sort_by":          PropStringDefault("Optional sort field.", ""),
				"sort_order":       PropStringDefault("Optional sort order: asc or desc.", ""),
				"limit":            PropIntDefault("Page size (1..100).", 25),
				"offset":           PropIntDefault("Pagination offset.", 0),
			}), enhancedSearch),
		Tool("readur_search_facets_get", "List the user's Readur MIME types and label names with document counts, for building filters (read-only).",
			readOnly, false, true, openWorld,
			SchemaObject(nil, map[string]any{}), searchFacets),
		Tool("readur_document_get", "Read one Readur document's metadata (file, OCR status, labels), not its text (read-only).",
			readOnly, false, true, openWorld,
			SchemaObject([]string{"document_id"}, map[string]any{
				"document_id": PropString("Document UUID."),
			}), documentGet),
		Tool("readur_document_delete", "Delete one Readur document and its stored file (destructive).",
			false, destructive, true, openWorld,
			SchemaObject([]string{"document_id"}, map[string]any{
				"document_id": PropString("Document UUID."),
			}), documentDelete),
		Tool("readur_document_ocr_text_get", "Read one Readur document's extracted OCR text in a bounded chunk; continue with next_offset (read-only).",
			readOnly, false, true, openWorld,
			SchemaObject([]string{"document_id"}, map[string]any{
				"document_id": PropString("Document UUID."),
				"offset":      PropIntDefault("Character offset to start from.", 0),
				"chunk_size":  PropIntDefault("Maximum characters to return (1..20000).", 4000),
			}), ocrTextGet),
		Tool("readur_document_ocr_retry", "Queue a Readur OCR run again for one document, optionally with another OCR language code.",
			false, false, true, openWorld,
			SchemaObject([]string{"document_id"}, map[string]any{
				"document_id": PropString("Document UUID."),
				"language":    PropStringDefault("Optional OCR language code such as deu.", ""),
			}), ocrRetry),
		Tool("readur_document_retry_history_get", "List a Readur document's earlier OCR retries with reasons and timestamps (read-only).",
			readOnly, false, true, openWorld,
			SchemaObject([]string{"document_id"}, map[string]any{
				"document_id": PropString("Document UUID."),
			}), retryHistory),
		Tool("readur_labels_list", "List the logged-in user's Readur labels with document counts, paged client-side (read-only).",
			readOnly, false, true, openWorld,
			SchemaObject(nil, map[string]any{
				"include_counts": PropBoolDefault("Include per-label document counts.", true),
				"limit":          PropIntDefault("Page size (1..100).", 100),
				"offset":         PropIntDefault("Pagination offset.", 0),
			}), labelsList),
		Tool("readur_label_create", "Create a Readur label owned by the logged-in user; color is required as #rrggbb.",
			false, false, false, openWorld,
			SchemaObject([]string{"name", "color"}, map[string]any{
				"name":             PropString("Label name (required, at most 100 characters)."),
				"color":            PropString("Required foreground color as #rrggbb."),
				"description":      PropStringDefault("Optional description.", ""),
				"background_color": PropStringDefault("Optional background color as #rrggbb.", ""),
				"icon":             PropStringDefault("Optional icon name (at most 32 characters).", ""),
			}), labelCreate),
		Tool("readur_label_update", `Update a Readur label; omitted fields are unchanged, description="" clears it.`,
			false, destructive, true, openWorld,
			SchemaObject([]string{"label_id"}, map[string]any{
				"label_id":         PropString("Label UUID."),
				"name":             PropStringNull("Replacement name."),
				"description":      PropStringNull("Replacement description."),
				"color":            PropStringNull("Replacement foreground color."),
				"background_color": PropStringNull("Replacement background color."),
				"icon":             PropStringNull("Replacement icon name."),
			}), labelUpdate),
		Tool("readur_label_delete", "Delete a Readur label and remove it from every document (destructive).",
			false, destructive, true, openWorld,
			SchemaObject([]string{"label_id"}, map[string]any{
				"label_id": PropString("Label UUID."),
			}), labelDelete),
		Tool("readur_document_labels_list", "List the labels attached to one Readur document (read-only).",
			readOnly, false, true, openWorld,
			SchemaObject([]string{"document_id"}, map[string]any{
				"document_id": PropString("Document UUID."),
			}), documentLabelsList),
		Tool("readur_document_labels_set", `Replace a Readur document's labels; labels not listed are removed and [] clears them (destructive).`,
			false, destructive, true, openWorld,
			SchemaObject([]string{"document_id", "label_ids"}, map[string]any{
				"document_id": PropString("Document UUID."),
				"label_ids":   PropStringArray("Replacement label UUIDs (at most 50)."),
			}), documentLabelsSet),
		Tool("readur_document_label_add", "Attach one existing Readur label to a document.",
			false, false, true, openWorld,
			SchemaObject([]string{"document_id", "label_id"}, map[string]any{
				"document_id": PropString("Document UUID."),
				"label_id":    PropString("Label UUID."),
			}), documentLabelAdd),
		Tool("readur_document_label_remove", "Remove one Readur label from a document (the label itself is kept).",
			false, destructive, true, openWorld,
			SchemaObject([]string{"document_id", "label_id"}, map[string]any{
				"document_id": PropString("Document UUID."),
				"label_id":    PropString("Label UUID."),
			}), documentLabelRemove),
		Tool("readur_ocr_languages_list", "List the Readur server's available OCR languages and the user's current one, paged client-side (read-only).",
			readOnly, false, true, openWorld,
			SchemaObject(nil, map[string]any{
				"limit":  PropIntDefault("Page size (1..100).", 100),
				"offset": PropIntDefault("Pagination offset.", 0),
			}), ocrLanguagesList),
		Tool("readur_document_transfer_info_get", "Show the raw-byte route to upload a Readur document (multipart, OCR language and labels optional) and download its original file. Never send bytes through the model.",
			true, false, true, openWorld,
			SchemaObject(nil, map[string]any{}), documentTransferInfo),
		Tool("readur_thumbnail_transfer_info_get", "Show the raw-byte route to download a Readur document thumbnail image. Never send bytes through the model.",
			true, false, true, openWorld,
			SchemaObject(nil, map[string]any{}), thumbnailTransferInfo),
	}
	return AppendTools(cat, tools...)
}

var _ ServiceRegistrar = RegisterReadur

func readurNotConfigured(email string) error {
	return &reqctx.PermissionDeniedError{Detail: fmt.Sprintf("Readur is not configured for user %s.", email)}
}

func readurCleanInt(value int, label string, minimum, maximum int) (int, error) {
	if value < minimum || value > maximum {
		return 0, NewValueError("%s must be between %d and %d.", label, minimum, maximum)
	}
	return value, nil
}

func readurCleanText(value, label string, limit int, required bool) (string, error) {
	if required && strings.TrimSpace(value) == "" {
		return "", NewValueError("%s is required.", label)
	}
	if RuneLen(value) > limit {
		return "", NewValueError("%s exceeds %d characters.", label, limit)
	}
	return value, nil
}

func readurCleanStatus(value, label string, allowed []string) (string, error) {
	cleaned := strings.ToLower(strings.TrimSpace(value))
	if cleaned == "" {
		return "", nil
	}
	for _, candidate := range allowed {
		if cleaned == candidate {
			return cleaned, nil
		}
	}
	return "", NewValueError("%s must be one of: %s.", label, strings.Join(allowed, ", "))
}

func readurCleanIDList(value, label string) ([]string, error) {
	cleaned := strings.TrimSpace(value)
	if cleaned == "" {
		return nil, nil
	}
	if RuneLen(cleaned) > readurMaxFilterChars {
		return nil, NewValueError("%s exceeds %d characters.", label, readurMaxFilterChars)
	}
	items := make([]string, 0, 4)
	for _, item := range strings.Split(cleaned, ",") {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			items = append(items, trimmed)
		}
	}
	return items, nil
}

func readurCleanLabelIDs(labelIDs []string) ([]string, error) {
	cleaned := make([]string, 0, len(labelIDs))
	for _, raw := range labelIDs {
		item, err := readurCleanUUID(raw, "label_ids entry")
		if err != nil {
			return nil, err
		}
		duplicate := false
		for _, existing := range cleaned {
			if existing == item {
				duplicate = true
				break
			}
		}
		if !duplicate {
			cleaned = append(cleaned, item)
		}
	}
	if len(cleaned) > readurMaxLabelIDs {
		return nil, NewValueError("At most %d label ids are allowed.", readurMaxLabelIDs)
	}
	return cleaned, nil
}

// readurCleanUUID mirrors str(uuid.UUID(value)): accepts hyphenated, compact,
// braced and urn:uuid: forms and returns the canonical lowercase form.
func readurCleanUUID(value, label string) (string, error) {
	cleaned := strings.TrimSpace(value)
	raw := cleaned
	if strings.HasPrefix(strings.ToLower(raw), "urn:uuid:") {
		raw = raw[len("urn:uuid:"):]
	}
	if strings.HasPrefix(raw, "{") && strings.HasSuffix(raw, "}") {
		raw = raw[1 : len(raw)-1]
	}
	raw = strings.ReplaceAll(raw, "-", "")
	if len(raw) != 32 {
		return "", NewValueError("%s must be a UUID.", label)
	}
	if _, err := hex.DecodeString(raw); err != nil {
		return "", NewValueError("%s must be a UUID.", label)
	}
	raw = strings.ToLower(raw)
	return raw[0:8] + "-" + raw[8:12] + "-" + raw[12:16] + "-" + raw[16:20] + "-" + raw[20:32], nil
}

func readurCleanLabelColor(value string) (string, error) {
	cleaned := strings.TrimSpace(value)
	if !readurLabelColorRegex.MatchString(cleaned) {
		return "", NewValueError("color must be a #rrggbb hex value.")
	}
	return strings.ToLower(cleaned), nil
}

func readurPageMeta(total any, offset, returned int) (any, any, any) {
	var realTotal any
	if parsed, ok := IntegralValue(total); ok {
		realTotal = parsed
	}
	var hasMore any
	if parsed, ok := realTotal.(int64); ok {
		hasMore = int64(offset+returned) < parsed
	}
	var nextOffset any
	if flag, ok := hasMore.(bool); ok && flag {
		nextOffset = int64(offset + returned)
	}
	return realTotal, hasMore, nextOffset
}

func readurClientPage(items []any, offset, limit int) ([]any, bool, any) {
	if offset > len(items) {
		offset = len(items)
	}
	end := offset + limit
	if end > len(items) {
		end = len(items)
	}
	page := items[offset:end]
	hasMore := offset+len(page) < len(items)
	var nextOffset any
	if hasMore {
		nextOffset = int64(offset + len(page))
	}
	return page, hasMore, nextOffset
}

func readurLabelSummary(label map[string]any) map[string]any {
	if label == nil {
		return map[string]any{"id": nil, "name": nil}
	}
	return map[string]any{
		"id":    label["id"],
		"name":  label["name"],
		"color": label["color"],
	}
}

func readurLabelFull(label map[string]any) map[string]any {
	return map[string]any{
		"id":               label["id"],
		"name":             label["name"],
		"description":      label["description"],
		"color":            label["color"],
		"background_color": label["background_color"],
		"icon":             label["icon"],
		"document_count":   label["document_count"],
		"source_count":     label["source_count"],
		"created_at":       label["created_at"],
		"updated_at":       label["updated_at"],
	}
}

func readurDocumentSummary(document map[string]any) map[string]any {
	labels := make([]any, 0)
	if rawLabels, ok := ArrayValue(document["labels"]); ok {
		for _, raw := range rawLabels {
			if label, ok := ObjectValue(raw); ok {
				labels = append(labels, readurLabelSummary(label))
			}
		}
	}
	tags := document["tags"]
	if tags == nil {
		tags = []any{}
	}
	return map[string]any{
		"id":                document["id"],
		"filename":          document["filename"],
		"original_filename": document["original_filename"],
		"file_size":         document["file_size"],
		"mime_type":         document["mime_type"],
		"ocr_status":        document["ocr_status"],
		"ocr_confidence":    document["ocr_confidence"],
		"has_ocr_text":      document["has_ocr_text"],
		"created_at":        document["created_at"],
		"updated_at":        document["updated_at"],
		"labels":            labels,
		"tags":              tags,
	}
}

func readurSearchHitSummary(hit map[string]any) map[string]any {
	snippets := make([]any, 0)
	if rawSnippets, ok := ArrayValue(hit["snippets"]); ok {
		for _, raw := range rawSnippets {
			snippet, ok := ObjectValue(raw)
			if !ok {
				continue
			}
			text, ok := ValueString(snippet["text"])
			if !ok {
				continue
			}
			snippets = append(snippets, map[string]any{
				"text":         text,
				"start_offset": snippet["start_offset"],
				"end_offset":   snippet["end_offset"],
			})
		}
	}
	summary := readurDocumentSummary(hit)
	delete(summary, "labels")
	labelIDs := make([]any, 0)
	if rawLabels, ok := ArrayValue(hit["labels"]); ok {
		for _, raw := range rawLabels {
			if label, ok := ObjectValue(raw); ok {
				labelIDs = append(labelIDs, label["id"])
			}
		}
	}
	summary["label_ids"] = labelIDs
	summary["search_rank"] = hit["search_rank"]
	if len(snippets) > 0 {
		summary["snippets"] = snippets
	}
	return summary
}

func readurLabelList(body any) ([]any, error) {
	rawLabels, ok := ArrayValue(body)
	if !ok {
		return nil, NewValueError("unexpected Readur document labels response shape")
	}
	labels := make([]any, 0, len(rawLabels))
	for _, raw := range rawLabels {
		if label, ok := ObjectValue(raw); ok {
			labels = append(labels, readurLabelFull(label))
		}
	}
	return labels, nil
}

func readurDocumentLabelIDs(args map[string]any, prefix string) (string, string, string, bool) {
	rawDocument, err := StringArg(args, "document_id", "")
	if err != nil {
		return "", "", ErrorResult(prefix, err), false
	}
	documentID, err := readurCleanUUID(rawDocument, "document_id")
	if err != nil {
		return "", "", ErrorResult(prefix, err), false
	}
	rawLabel, err := StringArg(args, "label_id", "")
	if err != nil {
		return "", "", ErrorResult(prefix, err), false
	}
	labelID, err := readurCleanUUID(rawLabel, "label_id")
	if err != nil {
		return "", "", ErrorResult(prefix, err), false
	}
	return documentID, labelID, "", true
}
