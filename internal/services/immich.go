package services

import (
	"bytes"
	"context"
	"encoding/base64"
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
	"github.com/ilnmors/ilnmors-mcp/internal/mcpproto"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
	"github.com/ilnmors/ilnmors-mcp/internal/transfers"
)

const (
	immichMaxName         = 500
	immichMaxDescription  = 4000
	immichMaxIDs          = 100
	immichMaxDate         = 64
	immichMaxLimit        = 100
	immichMaxOffset       = 1_000_000
	immichMaxTimeline     = 500
	immichMaxBucketLimit  = 500
	immichMaxPassword     = 256
	immichMaxPreviewBytes = 300_000
)

var (
	immichVisibilities = map[string]bool{"archive": true, "timeline": true, "hidden": true, "locked": true}
	immichOrders       = map[string]bool{"asc": true, "desc": true}
	immichOrderBy      = map[string]bool{"takenAt": true, "createdAt": true}
	immichTimeBucketRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(?:T\d{2}:\d{2}:\d{2}(?:\.\d{1,3})?Z?)?$`)
	immichDateTimeRE   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(?::\d{2}(?:\.\d{1,3})?)?(?:Z|[+-]\d{2}:\d{2})?$`)
	immichDateRE       = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	immichPreviewSizes = map[string]bool{"thumbnail": true, "preview": true}
	immichThumbSizes   = map[string]bool{"thumbnail": true, "preview": true, "fullsize": true}
	immichDisposition  = regexp.MustCompile(`(?i)filename\*=(?:utf-8|UTF-8)''([^;]+)|filename="([^";]+)"`)
)

var _ ServiceRegistrar = RegisterImmich

type immichAdapter struct {
	cfg    *config.AppConfig
	creds  store.CredentialStore
	client *http.Client
	base   string
}

// ---------------------------------------------------------------------------
// Shared raw HTTP helpers (also used by the Tandoor adapter)
// ---------------------------------------------------------------------------

// wave3Stream opens a streaming upstream request; the caller owns the body.
func wave3Stream(ctx context.Context, cfg *config.AppConfig, injected *http.Client, method, target string, headers http.Header, body io.Reader, opts ClientOptions) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	for key, values := range headers {
		for _, value := range values {
			request.Header.Add(key, value)
		}
	}
	client, err := clientFor(cfg, injected, opts)
	if err != nil {
		return nil, err
	}
	return client.Do(request)
}

func wave3StreamGet(ctx context.Context, cfg *config.AppConfig, injected *http.Client, target string, headers http.Header) (*http.Response, error) {
	return wave3Stream(ctx, cfg, injected, http.MethodGet, target, headers, nil, ClientOptions{})
}

// wave3DoBytes performs one no-redirect request with an in-memory body.
func wave3DoBytes(ctx context.Context, cfg *config.AppConfig, injected *http.Client, method, target string, headers http.Header, body io.Reader) (*HTTPResponse, error) {
	response, err := wave3Stream(ctx, cfg, injected, method, target, headers, body, ClientOptions{NoRedirect: true})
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
// Immich helpers
// ---------------------------------------------------------------------------

func immichCleanID(value, label string) (string, error) {
	cleaned := strings.TrimSpace(value)
	if cleaned == "" {
		return "", NewValueError("%s is required.", label)
	}
	if RuneLen(cleaned) > 128 {
		return "", NewValueError("%s is too long.", label)
	}
	return cleaned, nil
}

func immichCleanIDs(ids []string, label string) ([]string, error) {
	if len(ids) == 0 {
		return nil, NewValueError("%s must contain at least one ID.", label)
	}
	if len(ids) > immichMaxIDs {
		return nil, NewValueError("%s may contain at most %d IDs.", label, immichMaxIDs)
	}
	cleaned := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, raw := range ids {
		item, err := immichCleanID(raw, label)
		if err != nil {
			return nil, err
		}
		if !seen[item] {
			seen[item] = true
			cleaned = append(cleaned, item)
		}
	}
	return cleaned, nil
}

func immichCleanName(value string) (string, error) {
	cleaned := strings.TrimSpace(value)
	if cleaned == "" {
		return "", NewValueError("album_name is required.")
	}
	if RuneLen(cleaned) > immichMaxName {
		return "", NewValueError("album_name exceeds %d characters.", immichMaxName)
	}
	return cleaned, nil
}

func immichCleanInt(value int, label string, minimum, maximum int) (int, error) {
	if value < minimum || value > maximum {
		return 0, NewValueError("%s must be between %d and %d.", label, minimum, maximum)
	}
	return value, nil
}

func immichBoolParam(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

func immichIntOrNone(value any) any {
	if number, ok := IntegralValue(value); ok {
		return number
	}
	return nil
}

func immichAt(values any, index int) any {
	array, ok := ArrayValue(values)
	if !ok || index >= len(array) {
		return nil
	}
	return array[index]
}

func immichAssetSummary(asset map[string]any) map[string]any {
	var city, country any
	if exif, ok := ObjectValue(asset["exifInfo"]); ok {
		city = FirstTruthy(exif["city"], asset["city"])
		country = FirstTruthy(exif["country"], asset["country"])
	} else {
		city = asset["city"]
		country = asset["country"]
	}
	return map[string]any{
		"id": asset["id"], "file": asset["originalFileName"], "type": asset["type"],
		"taken_at": FirstTruthy(asset["localDateTime"], asset["fileCreatedAt"]),
		"city":     city, "country": country, "is_favorite": asset["isFavorite"],
		"visibility": asset["visibility"], "is_trashed": asset["isTrashed"],
	}
}

func immichPersonSummary(person map[string]any) map[string]any {
	return map[string]any{
		"id": person["id"], "name": person["name"], "is_favorite": person["isFavorite"],
		"is_hidden": person["isHidden"], "birth_date": person["birthDate"], "updated_at": person["updatedAt"],
	}
}

func immichTagSummary(tag map[string]any) map[string]any {
	return map[string]any{
		"id": tag["id"], "name": tag["name"], "value": tag["value"], "color": tag["color"], "parent_id": tag["parentId"],
	}
}

func immichAlbumSummary(album map[string]any) map[string]any {
	return map[string]any{
		"id": album["id"], "albumName": album["albumName"], "description": album["description"],
		"assetCount": album["assetCount"], "startDate": album["startDate"], "endDate": album["endDate"],
		"updatedAt": album["updatedAt"], "shared": album["shared"],
	}
}

func immichSharedLinkSummary(link map[string]any) map[string]any {
	album, _ := ObjectValue(link["album"])
	var assetCount any
	if assets, ok := ArrayValue(link["assets"]); ok {
		assetCount = len(assets)
	}
	return map[string]any{
		"id": link["id"], "type": link["type"], "description": link["description"],
		"expires_at": link["expiresAt"], "created_at": link["createdAt"],
		"allow_download": link["allowDownload"], "allow_upload": link["allowUpload"],
		"album_id": album["id"], "asset_count": assetCount, "key": link["key"],
	}
}

func immichSearchResult(body any, page *int, size int) ([]map[string]any, map[string]any, error) {
	object, ok := ObjectValue(body)
	if !ok {
		return nil, nil, NewValueError("unexpected Immich search response shape")
	}
	assets, ok := ObjectValue(object["assets"])
	if !ok {
		return nil, nil, NewValueError("unexpected Immich search response shape")
	}
	rawItems, ok := ArrayValue(assets["items"])
	if !ok {
		return nil, nil, NewValueError("unexpected Immich search response shape")
	}
	items := []map[string]any{}
	for _, item := range rawItems {
		if row, ok := ObjectValue(item); ok {
			items = append(items, row)
		}
	}
	total := immichIntOrNone(assets["total"])
	nextCursor := assets["nextCursor"]
	nextPage := assets["nextPage"]
	var hasMore any
	if _, ok := assets["nextCursor"]; ok {
		hasMore = Truthy(nextCursor) || Truthy(nextPage)
	} else if _, ok := assets["nextPage"]; ok {
		hasMore = Truthy(nextCursor) || Truthy(nextPage)
	} else if total != nil && page != nil {
		hasMore = (*page-1)*size+len(items) < intValueOf(total)
	}
	var pageValue any
	if page != nil {
		pageValue = *page
	}
	meta := map[string]any{
		"page": pageValue, "size": size, "returned": len(items), "total": total,
		"has_more": hasMore, "next_page": nextPage, "next_cursor": nextCursor,
	}
	return items, meta, nil
}

func intValueOf(value any) int {
	number, _ := IntValue(value)
	return number
}

func immichBucketAssets(body any) ([]map[string]any, error) {
	if array, ok := ArrayValue(body); ok {
		assets := []map[string]any{}
		for _, item := range array {
			if row, ok := ObjectValue(item); ok {
				assets = append(assets, row)
			}
		}
		return assets, nil
	}
	object, ok := ObjectValue(body)
	if !ok {
		return nil, NewValueError("unexpected Immich timeline bucket response shape")
	}
	ids, ok := ArrayValue(object["id"])
	if !ok {
		return nil, NewValueError("unexpected Immich timeline bucket response shape")
	}
	type fieldMap struct{ target, source string }
	fields := []fieldMap{
		{"originalFileName", "originalFileName"}, {"type", "isImage"}, {"localDateTime", "fileCreatedAt"},
		{"fileCreatedAt", "fileCreatedAt"}, {"createdAt", "createdAt"}, {"city", "city"},
		{"country", "country"}, {"isFavorite", "isFavorite"}, {"visibility", "visibility"},
		{"isTrashed", "isTrashed"}, {"ownerId", "ownerId"}, {"duration", "duration"},
		{"latitude", "latitude"}, {"longitude", "longitude"}, {"ratio", "ratio"}, {"thumbhash", "thumbhash"},
	}
	assets := make([]map[string]any, 0, len(ids))
	for index, assetID := range ids {
		asset := map[string]any{"id": assetID}
		for _, field := range fields {
			value := immichAt(object[field.source], index)
			if value == nil {
				continue
			}
			if field.source == "isImage" {
				if Truthy(value) {
					asset[field.target] = "IMAGE"
				} else {
					asset[field.target] = "VIDEO"
				}
				continue
			}
			asset[field.target] = value
		}
		assets = append(assets, asset)
	}
	return assets, nil
}

func immichValidateVisibility(value string) (string, error) {
	cleaned := strings.ToLower(strings.TrimSpace(value))
	if !immichVisibilities[cleaned] {
		return "", NewValueError("visibility must be archive, timeline, hidden, or locked.")
	}
	return cleaned, nil
}

func immichValidateOrder(value string) (string, error) {
	cleaned := strings.ToLower(strings.TrimSpace(value))
	if !immichOrders[cleaned] {
		return "", NewValueError("order must be asc or desc.")
	}
	return cleaned, nil
}

func immichValidateOrderBy(value string) (string, error) {
	cleaned := strings.TrimSpace(value)
	if !immichOrderBy[cleaned] {
		return "", NewValueError("order_by must be takenAt or createdAt.")
	}
	return cleaned, nil
}

func immichCleanTimeBucket(value string) (string, error) {
	cleaned := strings.TrimSpace(value)
	if cleaned == "" || RuneLen(cleaned) > immichMaxDate || !immichTimeBucketRE.MatchString(cleaned) {
		return "", NewValueError("time_bucket must be YYYY-MM-DD or YYYY-MM-DDT00:00:00.000Z.")
	}
	return cleaned, nil
}

func immichCleanDatetime(value, label string) (string, error) {
	cleaned := strings.TrimSpace(value)
	if cleaned == "" || RuneLen(cleaned) > immichMaxDate || !immichDateTimeRE.MatchString(cleaned) {
		return "", NewValueError("%s must be an ISO date-time like 2024-01-01T00:00:00.000Z.", label)
	}
	return cleaned, nil
}

func immichCleanDate(value, label string) (string, error) {
	cleaned := strings.TrimSpace(value)
	if cleaned == "" || RuneLen(cleaned) > immichMaxDate || !immichDateRE.MatchString(cleaned) {
		return "", NewValueError("%s must be a date like 1990-01-31.", label)
	}
	return cleaned, nil
}

func immichCleanFilename(value string) string {
	if value == "" {
		return ""
	}
	cleaned := strings.ReplaceAll(value, "\\", "/")
	if index := strings.LastIndex(cleaned, "/"); index >= 0 {
		cleaned = cleaned[index+1:]
	}
	cleaned = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, cleaned)
	cleaned = strings.TrimSpace(cleaned)
	return tandoorTruncateRunes(cleaned, 255)
}

func immichFlagParam(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true", "1", "yes":
		return true
	}
	return false
}

func immichParseDispositionFilename(value string) string {
	if value == "" {
		return ""
	}
	match := immichDisposition.FindStringSubmatch(value)
	if match == nil {
		return ""
	}
	if match[1] != "" {
		decoded, err := url.PathUnescape(match[1])
		if err != nil {
			decoded = match[1]
		}
		return tandoorTruncateRunes(strings.TrimSpace(decoded), 255)
	}
	return tandoorTruncateRunes(strings.TrimSpace(match[2]), 255)
}

func immichTimelineParams(albumID, personID, tagID string, isFavorite *bool, visibility, order, orderBy string, withPartners bool) (url.Values, error) {
	params := url.Values{}
	if strings.TrimSpace(albumID) != "" {
		cleaned, err := immichCleanID(albumID, "album_id")
		if err != nil {
			return nil, err
		}
		params.Set("albumId", cleaned)
	}
	if strings.TrimSpace(personID) != "" {
		cleaned, err := immichCleanID(personID, "person_id")
		if err != nil {
			return nil, err
		}
		params.Set("personId", cleaned)
	}
	if strings.TrimSpace(tagID) != "" {
		cleaned, err := immichCleanID(tagID, "tag_id")
		if err != nil {
			return nil, err
		}
		params.Set("tagId", cleaned)
	}
	if isFavorite != nil {
		params.Set("isFavorite", immichBoolParam(*isFavorite))
	}
	if strings.TrimSpace(visibility) != "" {
		cleaned, err := immichValidateVisibility(visibility)
		if err != nil {
			return nil, err
		}
		params.Set("visibility", cleaned)
	}
	if strings.TrimSpace(order) != "" {
		cleaned, err := immichValidateOrder(order)
		if err != nil {
			return nil, err
		}
		params.Set("order", cleaned)
	}
	if strings.TrimSpace(orderBy) != "" {
		cleaned, err := immichValidateOrderBy(orderBy)
		if err != nil {
			return nil, err
		}
		params.Set("orderBy", cleaned)
	}
	if withPartners {
		params.Set("withPartners", "true")
	}
	return params, nil
}

func immichBulkResults(idLabel, identifier string, requested []string, data any) map[string]any {
	results := []any{}
	if array, ok := ArrayValue(data); ok {
		limit := len(requested)
		if len(array) < limit {
			limit = len(array)
		}
		for _, item := range array[:limit] {
			if object, ok := ObjectValue(item); ok {
				results = append(results, map[string]any{"id": object["id"], "success": object["success"], "error": object["error"]})
			}
		}
	}
	succeeded := 0
	for _, item := range results {
		if object, ok := ObjectValue(item); ok && Truthy(object["success"]) {
			succeeded++
		}
	}
	return map[string]any{idLabel: identifier, "requested": len(requested), "succeeded": succeeded, "results": results}
}

func immichMembershipResults(albumID string, requested []string, data any) map[string]any {
	return immichBulkResults("album_id", albumID, requested, data)
}

func (a *immichAdapter) key(ctx context.Context) (string, error) {
	creds, err := ResolveUserCreds(ctx, a.cfg, a.creds, "immich")
	if err != nil {
		return "", err
	}
	key := CredValue(creds, "api_key")
	if key == "" {
		email, _ := RequireUserEmail(ctx, a.cfg)
		return "", &reqctx.PermissionDeniedError{Detail: fmt.Sprintf("Immich is not configured for user %s.", email)}
	}
	return key, nil
}

func immichHeaders(key string) http.Header {
	return http.Header{"X-Api-Key": {key}, "Accept": {"application/json"}}
}

func (a *immichAdapter) request(ctx context.Context, key, method, target string, query url.Values, body any, write bool) (any, error) {
	response, err := DoRequest(ctx, a.cfg, a.client, RequestOptions{
		Method: method, BaseURL: a.base, Path: target, Query: query, Headers: immichHeaders(key), JSONBody: body, NoRedirect: write,
	})
	if err != nil {
		return nil, err
	}
	if err := response.EnsureSuccess(); err != nil {
		return nil, err
	}
	if len(response.Body) == 0 || response.StatusCode == 204 {
		return map[string]any{}, nil
	}
	return response.JSON()
}

func immichMetadataAssets(ctx context.Context, a *immichAdapter, key, kind, value string, size int, cursor string) (any, error) {
	identifier, err := immichCleanID(value, kind+"_id")
	if err != nil {
		return nil, err
	}
	pageSize, err := immichCleanInt(size, "size", 1, 1000)
	if err != nil {
		return nil, err
	}
	field := map[string]string{"album": "albumIds", "tag": "tagIds"}[kind]
	payload := map[string]any{"size": pageSize, "filter": map[string]any{field: map[string]any{"any": []any{identifier}}}}
	if trimmed := strings.TrimSpace(cursor); trimmed != "" {
		payload["cursor"] = trimmed
	}
	response, err := a.request(ctx, key, http.MethodPost, "/api/search/metadata", nil, payload, false)
	if err != nil {
		return nil, err
	}
	assets, meta, err := immichSearchResult(response, nil, pageSize)
	if err != nil {
		return nil, err
	}
	summaries := make([]any, 0, len(assets))
	for _, asset := range assets {
		summaries = append(summaries, immichAssetSummary(asset))
	}
	result := map[string]any{"filter": map[string]any{kind + "_id": identifier}, "assets": summaries}
	for name, value := range meta {
		result[name] = value
	}
	return result, nil
}

// ---------------------------------------------------------------------------
// Registration
// ---------------------------------------------------------------------------

// RegisterImmich registers the per-user Immich adapter for /mcp/knowledge.
func RegisterImmich(cat *catalog.Catalog, cfg *config.AppConfig, creds store.CredentialStore, client *http.Client) *catalog.Catalog {
	RegisterCredentialSpec("immich", "Immich", "api_key")
	if ServiceBaseURL(cfg, "immich") == "" || !HasAnyUserFor(cfg, creds, "immich", "api_key") {
		return cat
	}
	a := &immichAdapter{cfg: cfg, creds: creds, client: client, base: ServiceBaseURL(cfg, "immich")}
	maxChars := MaxChars(cfg)

	wrap := func(prefix string, run func(ctx context.Context, key string, args map[string]any) (any, error)) catalog.HandlerFunc {
		return func(ctx context.Context, args map[string]any) (any, error) {
			key, err := a.key(ctx)
			if err != nil {
				return nil, err
			}
			result, err := run(ctx, key, args)
			if err != nil {
				return prefix + ": " + limits.SanitizeError(err, key), nil
			}
			switch value := result.(type) {
			case string:
				return value, nil
			case *mcpproto.CallToolResult:
				return value, nil
			}
			return FormatJSON(result, maxChars), nil
		}
	}

	tools := []catalog.ToolDef{
		Tool("immich_assets_search", "Semantic CLIP search across the logged-in user's Immich photos/videos (read-only).",
			true, false, true, true,
			SchemaObject([]string{"query"}, map[string]any{
				"query": PropString("Natural-language search text."),
				"page":  PropIntDefault("One-based page number.", 1),
				"size":  PropIntDefault("Page size (1..1000).", 12),
			}),
			wrap("Error searching Immich", func(ctx context.Context, key string, args map[string]any) (any, error) {
				query, err := StringArg(args, "query", "")
				if err != nil {
					return nil, err
				}
				page, err := IntArg(args, "page", 1)
				if err != nil {
					return nil, err
				}
				size, err := IntArg(args, "size", 12)
				if err != nil {
					return nil, err
				}
				pageNo, err := immichCleanInt(page, "page", 1, immichMaxOffset)
				if err != nil {
					return nil, err
				}
				pageSize, err := immichCleanInt(size, "size", 1, 1000)
				if err != nil {
					return nil, err
				}
				response, err := a.request(ctx, key, http.MethodPost, "/api/search/smart", nil,
					map[string]any{"query": query, "page": pageNo, "size": pageSize}, false)
				if err != nil {
					return nil, err
				}
				assets, meta, err := immichSearchResult(response, &pageNo, pageSize)
				if err != nil {
					return nil, err
				}
				summaries := make([]any, 0, len(assets))
				for _, asset := range assets {
					summaries = append(summaries, immichAssetSummary(asset))
				}
				result := map[string]any{"query": query, "assets": summaries}
				for name, value := range meta {
					result[name] = value
				}
				return result, nil
			})),
		Tool("immich_albums_list", "List the logged-in user's Immich albums (read-only).",
			true, false, true, true,
			SchemaObject(nil, map[string]any{
				"page":   PropIntDefault("One-based page number.", 1),
				"size":   PropIntDefault("Page size (1..100).", 50),
				"search": PropStringDefault("Case-insensitive album name filter.", ""),
			}),
			wrap("Error listing Immich albums", func(ctx context.Context, key string, args map[string]any) (any, error) {
				page, err := IntArg(args, "page", 1)
				if err != nil {
					return nil, err
				}
				size, err := IntArg(args, "size", 50)
				if err != nil {
					return nil, err
				}
				search, err := StringArg(args, "search", "")
				if err != nil {
					return nil, err
				}
				pageNo, err := immichCleanInt(page, "page", 1, immichMaxOffset)
				if err != nil {
					return nil, err
				}
				pageSize, err := immichCleanInt(size, "size", 1, immichMaxLimit)
				if err != nil {
					return nil, err
				}
				payload, err := a.request(ctx, key, http.MethodGet, "/api/albums", nil, nil, false)
				if err != nil {
					return nil, err
				}
				raw, ok := ArrayValue(payload)
				if !ok {
					return nil, NewValueError("unexpected Immich albums response shape")
				}
				filtered := []map[string]any{}
				needle := strings.ToLower(search)
				for _, item := range raw {
					album, ok := ObjectValue(item)
					if !ok {
						continue
					}
					if strings.Contains(strings.ToLower(PyString(album["albumName"])), needle) {
						filtered = append(filtered, album)
					}
				}
				start := (pageNo - 1) * pageSize
				if start > len(filtered) {
					start = len(filtered)
				}
				end := start + pageSize
				if end > len(filtered) {
					end = len(filtered)
				}
				albums := []any{}
				for _, album := range filtered[start:end] {
					albums = append(albums, immichAlbumSummary(album))
				}
				total := len(filtered)
				hasMore := start+len(albums) < total
				var nextPage any
				if hasMore {
					nextPage = pageNo + 1
				}
				return map[string]any{
					"page": pageNo, "size": pageSize, "returned": len(albums), "total": total,
					"has_more": hasMore, "next_page": nextPage, "albums": albums,
				}, nil
			})),
		Tool("immich_album_assets_list", "List assets in one album using Immich metadata search (read-only).",
			true, false, true, true,
			SchemaObject([]string{"album_id"}, map[string]any{
				"album_id": PropString("Immich album UUID."),
				"size":     PropIntDefault("Page size (1..1000).", 50),
				"cursor":   PropStringDefault("Cursor from the previous page's next_cursor.", ""),
			}),
			wrap("Error listing Immich album assets", func(ctx context.Context, key string, args map[string]any) (any, error) {
				albumID, err := StringArg(args, "album_id", "")
				if err != nil {
					return nil, err
				}
				size, err := IntArg(args, "size", 50)
				if err != nil {
					return nil, err
				}
				cursor, err := StringArg(args, "cursor", "")
				if err != nil {
					return nil, err
				}
				return immichMetadataAssets(ctx, a, key, "album", albumID, size, cursor)
			})),
		Tool("immich_timeline_buckets_list", "List timeline buckets with optional album, person, tag, and visibility filters (read-only).",
			true, false, true, true,
			SchemaObject(nil, map[string]any{
				"album_id":      PropStringDefault("Optional album UUID filter.", ""),
				"person_id":     PropStringDefault("Optional person UUID filter.", ""),
				"tag_id":        PropStringDefault("Optional tag UUID filter.", ""),
				"is_favorite":   PropBoolNull("Filter favorites."),
				"visibility":    PropStringDefault("archive, timeline, hidden, or locked.", ""),
				"order":         PropStringDefault("asc or desc.", ""),
				"order_by":      PropStringDefault("takenAt or createdAt.", ""),
				"with_partners": PropBoolDefault("Include partner libraries.", false),
				"limit":         PropIntDefault("Page size (1..500).", 100),
				"offset":        PropIntDefault("Local offset.", 0),
			}),
			wrap("Error listing Immich timeline buckets", func(ctx context.Context, key string, args map[string]any) (any, error) {
				albumID, err := StringArg(args, "album_id", "")
				if err != nil {
					return nil, err
				}
				personID, err := StringArg(args, "person_id", "")
				if err != nil {
					return nil, err
				}
				tagID, err := StringArg(args, "tag_id", "")
				if err != nil {
					return nil, err
				}
				isFavorite, favoritePresent, err := BoolArgPresent(args, "is_favorite")
				if err != nil {
					return nil, err
				}
				visibility, err := StringArg(args, "visibility", "")
				if err != nil {
					return nil, err
				}
				order, err := StringArg(args, "order", "")
				if err != nil {
					return nil, err
				}
				orderBy, err := StringArg(args, "order_by", "")
				if err != nil {
					return nil, err
				}
				withPartners, err := BoolArg(args, "with_partners", false)
				if err != nil {
					return nil, err
				}
				limit, err := IntArg(args, "limit", 100)
				if err != nil {
					return nil, err
				}
				offset, err := IntArg(args, "offset", 0)
				if err != nil {
					return nil, err
				}
				var favorite *bool
				if favoritePresent {
					favorite = &isFavorite
				}
				params, err := immichTimelineParams(albumID, personID, tagID, favorite, visibility, order, orderBy, withPartners)
				if err != nil {
					return nil, err
				}
				pageLimit, err := immichCleanInt(limit, "limit", 1, immichMaxBucketLimit)
				if err != nil {
					return nil, err
				}
				pageOffset, err := immichCleanInt(offset, "offset", 0, immichMaxOffset)
				if err != nil {
					return nil, err
				}
				payload, err := a.request(ctx, key, http.MethodGet, "/api/timeline/buckets", params, nil, false)
				if err != nil {
					return nil, err
				}
				if _, ok := ArrayValue(payload); !ok {
					return nil, NewValueError("unexpected Immich timeline buckets response shape")
				}
				all, _ := ArrayValue(payload)
				total := len(all)
				start := pageOffset
				if start > total {
					start = total
				}
				end := start + pageLimit
				if end > total {
					end = total
				}
				buckets := all[start:end]
				hasMore := start+len(buckets) < total
				var nextOffset any
				if hasMore {
					nextOffset = start + len(buckets)
				}
				return map[string]any{
					"count": len(buckets), "total": total, "has_more": hasMore, "next_offset": nextOffset,
					"pagination_mode": "local", "buckets": buckets,
				}, nil
			})),
		Tool("immich_timeline_bucket_get", "List assets for a timeline bucket (read-only).",
			true, false, true, true,
			SchemaObject([]string{"time_bucket"}, map[string]any{
				"time_bucket":   PropString("Timeline bucket such as 2024-01-01 or 2024-01-01T00:00:00.000Z."),
				"album_id":      PropStringDefault("Optional album UUID filter.", ""),
				"person_id":     PropStringDefault("Optional person UUID filter.", ""),
				"tag_id":        PropStringDefault("Optional tag UUID filter.", ""),
				"is_favorite":   PropBoolNull("Filter favorites."),
				"visibility":    PropStringDefault("archive, timeline, hidden, or locked.", ""),
				"order":         PropStringDefault("asc or desc.", ""),
				"order_by":      PropStringDefault("takenAt or createdAt.", ""),
				"with_partners": PropBoolDefault("Include partner libraries.", false),
				"limit":         PropIntDefault("Page size (1..500).", 100),
				"offset":        PropIntDefault("Local offset.", 0),
			}),
			wrap("Error reading Immich timeline bucket", func(ctx context.Context, key string, args map[string]any) (any, error) {
				timeBucket, err := StringArg(args, "time_bucket", "")
				if err != nil {
					return nil, err
				}
				albumID, err := StringArg(args, "album_id", "")
				if err != nil {
					return nil, err
				}
				personID, err := StringArg(args, "person_id", "")
				if err != nil {
					return nil, err
				}
				tagID, err := StringArg(args, "tag_id", "")
				if err != nil {
					return nil, err
				}
				isFavorite, favoritePresent, err := BoolArgPresent(args, "is_favorite")
				if err != nil {
					return nil, err
				}
				visibility, err := StringArg(args, "visibility", "")
				if err != nil {
					return nil, err
				}
				order, err := StringArg(args, "order", "")
				if err != nil {
					return nil, err
				}
				orderBy, err := StringArg(args, "order_by", "")
				if err != nil {
					return nil, err
				}
				withPartners, err := BoolArg(args, "with_partners", false)
				if err != nil {
					return nil, err
				}
				limit, err := IntArg(args, "limit", 100)
				if err != nil {
					return nil, err
				}
				offset, err := IntArg(args, "offset", 0)
				if err != nil {
					return nil, err
				}
				var favorite *bool
				if favoritePresent {
					favorite = &isFavorite
				}
				params, err := immichTimelineParams(albumID, personID, tagID, favorite, visibility, order, orderBy, withPartners)
				if err != nil {
					return nil, err
				}
				cleanBucket, err := immichCleanTimeBucket(timeBucket)
				if err != nil {
					return nil, err
				}
				params.Set("timeBucket", cleanBucket)
				pageLimit, err := immichCleanInt(limit, "limit", 1, immichMaxBucketLimit)
				if err != nil {
					return nil, err
				}
				pageOffset, err := immichCleanInt(offset, "offset", 0, immichMaxOffset)
				if err != nil {
					return nil, err
				}
				payload, err := a.request(ctx, key, http.MethodGet, "/api/timeline/bucket", params, nil, false)
				if err != nil {
					return nil, err
				}
				assets, err := immichBucketAssets(payload)
				if err != nil {
					return nil, err
				}
				total := len(assets)
				start := pageOffset
				if start > total {
					start = total
				}
				end := start + pageLimit
				if end > total {
					end = total
				}
				page := assets[start:end]
				summaries := make([]any, 0, len(page))
				for _, asset := range page {
					summaries = append(summaries, immichAssetSummary(asset))
				}
				hasMore := start+len(page) < total
				var nextOffset any
				if hasMore {
					nextOffset = start + len(page)
				}
				return map[string]any{
					"time_bucket": cleanBucket, "count": len(page), "total": total, "has_more": hasMore,
					"next_offset": nextOffset, "pagination_mode": "local", "assets": summaries,
				}, nil
			})),
		Tool("immich_people_list", "List recognized people in the logged-in user's library (read-only).",
			true, false, true, true,
			SchemaObject(nil, map[string]any{
				"page":        PropIntDefault("One-based page number.", 1),
				"size":        PropIntDefault("Page size (1..100).", 50),
				"name":        PropStringDefault("Case-insensitive name filter.", ""),
				"is_favorite": PropBoolNull("Filter favorites."),
				"is_hidden":   PropBoolNull("Filter hidden people."),
				"with_hidden": PropBoolDefault("Include hidden people.", false),
			}),
			wrap("Error listing Immich people", func(ctx context.Context, key string, args map[string]any) (any, error) {
				page, err := IntArg(args, "page", 1)
				if err != nil {
					return nil, err
				}
				size, err := IntArg(args, "size", 50)
				if err != nil {
					return nil, err
				}
				name, err := StringArg(args, "name", "")
				if err != nil {
					return nil, err
				}
				isFavorite, favoritePresent, err := BoolArgPresent(args, "is_favorite")
				if err != nil {
					return nil, err
				}
				isHidden, hiddenPresent, err := BoolArgPresent(args, "is_hidden")
				if err != nil {
					return nil, err
				}
				withHidden, err := BoolArg(args, "with_hidden", false)
				if err != nil {
					return nil, err
				}
				p, err := immichCleanInt(page, "page", 1, immichMaxOffset)
				if err != nil {
					return nil, err
				}
				s, err := immichCleanInt(size, "size", 1, immichMaxLimit)
				if err != nil {
					return nil, err
				}
				params := url.Values{}
				params.Set("page", strconv.Itoa(p))
				params.Set("size", strconv.Itoa(s))
				params.Set("withHidden", immichBoolParam(withHidden))
				if strings.TrimSpace(name) != "" {
					params.Set("name", strings.TrimSpace(name))
				}
				if favoritePresent {
					params.Set("isFavorite", immichBoolParam(isFavorite))
				}
				if hiddenPresent {
					params.Set("isHidden", immichBoolParam(isHidden))
				}
				payload, err := a.request(ctx, key, http.MethodGet, "/api/people", params, nil, false)
				if err != nil {
					return nil, err
				}
				body, ok := ObjectValue(payload)
				if !ok {
					return nil, NewValueError("unexpected Immich people response shape")
				}
				rawPeople, ok := ArrayValue(body["people"])
				if !ok {
					return nil, NewValueError("unexpected Immich people response shape")
				}
				people := []any{}
				for _, item := range rawPeople {
					if person, ok := ObjectValue(item); ok {
						people = append(people, immichPersonSummary(person))
					}
				}
				total := immichIntOrNone(body["total"])
				var hasMore any
				if more, ok := BoolValue(body["hasNextPage"]); ok {
					hasMore = more
				} else if total != nil {
					hasMore = (p-1)*s+len(people) < intValueOf(total)
				}
				var nextPage any
				if Truthy(hasMore) {
					nextPage = p + 1
				}
				return map[string]any{
					"page": p, "size": s, "returned": len(people), "total": total, "has_more": hasMore,
					"next_page": nextPage, "hidden": immichIntOrNone(body["hidden"]), "people": people,
				}, nil
			})),
		Tool("immich_person_get", "Read one recognized person (read-only).",
			true, false, true, true,
			SchemaObject([]string{"person_id"}, map[string]any{"person_id": PropString("Immich person UUID.")}),
			wrap("Error reading Immich person", func(ctx context.Context, key string, args map[string]any) (any, error) {
				personID, err := StringArg(args, "person_id", "")
				if err != nil {
					return nil, err
				}
				pid, err := immichCleanID(personID, "person_id")
				if err != nil {
					return nil, err
				}
				payload, err := a.request(ctx, key, http.MethodGet, "/api/people/"+url.PathEscape(pid), nil, nil, false)
				if err != nil {
					return nil, err
				}
				person, ok := ObjectValue(payload)
				if !ok {
					return nil, NewValueError("unexpected Immich person response shape")
				}
				return map[string]any{"person": immichPersonSummary(person)}, nil
			})),
		Tool("immich_tags_list", "List tags in the logged-in user's library (read-only).",
			true, false, true, true,
			SchemaObject(nil, map[string]any{
				"limit":  PropIntDefault("Page size (1..100).", 100),
				"offset": PropIntDefault("Local offset.", 0),
			}),
			wrap("Error listing Immich tags", func(ctx context.Context, key string, args map[string]any) (any, error) {
				limit, err := IntArg(args, "limit", 100)
				if err != nil {
					return nil, err
				}
				offset, err := IntArg(args, "offset", 0)
				if err != nil {
					return nil, err
				}
				pageLimit, err := immichCleanInt(limit, "limit", 1, immichMaxLimit)
				if err != nil {
					return nil, err
				}
				pageOffset, err := immichCleanInt(offset, "offset", 0, immichMaxOffset)
				if err != nil {
					return nil, err
				}
				payload, err := a.request(ctx, key, http.MethodGet, "/api/tags", nil, nil, false)
				if err != nil {
					return nil, err
				}
				raw, ok := ArrayValue(payload)
				if !ok {
					return nil, NewValueError("unexpected Immich tags response shape")
				}
				all := []map[string]any{}
				for _, item := range raw {
					if tag, ok := ObjectValue(item); ok {
						all = append(all, tag)
					}
				}
				total := len(all)
				start := pageOffset
				if start > total {
					start = total
				}
				end := start + pageLimit
				if end > total {
					end = total
				}
				tags := []any{}
				for _, tag := range all[start:end] {
					tags = append(tags, immichTagSummary(tag))
				}
				hasMore := start+len(tags) < total
				var nextOffset any
				if hasMore {
					nextOffset = start + len(tags)
				}
				return map[string]any{
					"count": len(tags), "total": total, "has_more": hasMore, "next_offset": nextOffset,
					"pagination_mode": "local", "tags": tags,
				}, nil
			})),
		Tool("immich_tag_assets_list", "List assets assigned to a tag (read-only).",
			true, false, true, true,
			SchemaObject([]string{"tag_id"}, map[string]any{
				"tag_id": PropString("Immich tag UUID."),
				"size":   PropIntDefault("Page size (1..1000).", 50),
				"cursor": PropStringDefault("Cursor from the previous page's next_cursor.", ""),
			}),
			wrap("Error listing Immich tag assets", func(ctx context.Context, key string, args map[string]any) (any, error) {
				tagID, err := StringArg(args, "tag_id", "")
				if err != nil {
					return nil, err
				}
				size, err := IntArg(args, "size", 50)
				if err != nil {
					return nil, err
				}
				cursor, err := StringArg(args, "cursor", "")
				if err != nil {
					return nil, err
				}
				return immichMetadataAssets(ctx, a, key, "tag", tagID, size, cursor)
			})),
		Tool("immich_album_get", "Read one of the logged-in user's Immich albums (read-only).",
			true, false, true, true,
			SchemaObject([]string{"album_id"}, map[string]any{"album_id": PropString("Immich album UUID.")}),
			wrap("Error reading Immich album", func(ctx context.Context, key string, args map[string]any) (any, error) {
				albumID, err := StringArg(args, "album_id", "")
				if err != nil {
					return nil, err
				}
				aid, err := immichCleanID(albumID, "album_id")
				if err != nil {
					return nil, err
				}
				payload, err := a.request(ctx, key, http.MethodGet, "/api/albums/"+url.PathEscape(aid), nil, nil, false)
				if err != nil {
					return nil, err
				}
				album, _ := ObjectValue(payload)
				return map[string]any{"album": immichAlbumSummary(album)}, nil
			})),
		Tool("immich_statistics_get", "Return photo/video counts and storage summary for the logged-in user's Immich library (read-only).",
			true, false, true, true,
			SchemaObject(nil, map[string]any{}),
			wrap("Error reading Immich statistics", func(ctx context.Context, key string, args map[string]any) (any, error) {
				return a.request(ctx, key, http.MethodGet, "/api/assets/statistics", nil, nil, false)
			})),
		Tool("immich_album_create", "Create an Immich album, optionally with up to 100 initial asset IDs.",
			false, false, false, true,
			SchemaObject([]string{"album_name"}, map[string]any{
				"album_name":  PropString("Album name."),
				"description": PropStringDefault("Optional album description.", ""),
				"asset_ids":   immichStringArrayNull("Optional initial asset UUIDs (at most 100)."),
			}),
			wrap("Error creating Immich album", func(ctx context.Context, key string, args map[string]any) (any, error) {
				albumName, err := StringArg(args, "album_name", "")
				if err != nil {
					return nil, err
				}
				cleanedName, err := immichCleanName(albumName)
				if err != nil {
					return nil, err
				}
				payload := map[string]any{"albumName": cleanedName}
				description, err := StringArg(args, "description", "")
				if err != nil {
					return nil, err
				}
				if description != "" {
					if RuneLen(description) > immichMaxDescription {
						return nil, NewValueError("description exceeds %d characters.", immichMaxDescription)
					}
					payload["description"] = description
				}
				assetIDs, present, err := StringSliceArg(args, "asset_ids")
				if err != nil {
					return nil, err
				}
				if present && len(assetIDs) > 0 {
					ids, err := immichCleanIDs(assetIDs, "asset_ids")
					if err != nil {
						return nil, err
					}
					payload["assetIds"] = ids
				}
				created, err := a.request(ctx, key, http.MethodPost, "/api/albums", nil, payload, true)
				if err != nil {
					return nil, err
				}
				album, _ := ObjectValue(created)
				return map[string]any{"created": true, "album": immichAlbumSummary(album)}, nil
			})),
		Tool("immich_album_update", "Update an Immich album; clear_description=true sends null, order: asc|desc.",
			false, true, true, true,
			SchemaObject([]string{"album_id"}, map[string]any{
				"album_id":            PropString("Immich album UUID."),
				"album_name":          PropStringNull("New album name."),
				"description":         PropStringNull("New description."),
				"clear_description":   PropBoolDefault("Send null to clear the description.", false),
				"is_activity_enabled": PropBoolNull("Enable or disable album activity."),
				"order":               PropStringNull("Asset order: asc or desc."),
			}),
			wrap("Error updating Immich album", func(ctx context.Context, key string, args map[string]any) (any, error) {
				albumID, err := StringArg(args, "album_id", "")
				if err != nil {
					return nil, err
				}
				aid, err := immichCleanID(albumID, "album_id")
				if err != nil {
					return nil, err
				}
				clearDescription, err := BoolArg(args, "clear_description", false)
				if err != nil {
					return nil, err
				}
				description, descriptionPresent, err := StringArgPresent(args, "description")
				if err != nil {
					return nil, err
				}
				if clearDescription && descriptionPresent {
					return nil, NewValueError("Provide description or clear_description, not both.")
				}
				payload := map[string]any{}
				if albumName, ok, err := StringArgPresent(args, "album_name"); err != nil {
					return nil, err
				} else if ok {
					cleaned, err := immichCleanName(albumName)
					if err != nil {
						return nil, err
					}
					payload["albumName"] = cleaned
				}
				if descriptionPresent {
					if RuneLen(description) > immichMaxDescription {
						return nil, NewValueError("description exceeds %d characters.", immichMaxDescription)
					}
					payload["description"] = description
				}
				if clearDescription {
					payload["description"] = nil
				}
				if enabled, ok, err := BoolArgPresent(args, "is_activity_enabled"); err != nil {
					return nil, err
				} else if ok {
					payload["isActivityEnabled"] = enabled
				}
				if order, ok, err := StringArgPresent(args, "order"); err != nil {
					return nil, err
				} else if ok {
					cleaned := strings.ToLower(strings.TrimSpace(order))
					if !immichOrders[cleaned] {
						return nil, NewValueError("order must be asc or desc.")
					}
					payload["order"] = cleaned
				}
				if len(payload) == 0 {
					return nil, NewValueError("Provide at least one field to update.")
				}
				updated, err := a.request(ctx, key, http.MethodPatch, "/api/albums/"+url.PathEscape(aid), nil, payload, true)
				if err != nil {
					return nil, err
				}
				album, _ := ObjectValue(updated)
				return map[string]any{"updated": true, "album": immichAlbumSummary(album)}, nil
			})),
		Tool("immich_album_delete", "Delete an Immich album (the assets themselves are kept).",
			false, true, true, true,
			SchemaObject([]string{"album_id"}, map[string]any{"album_id": PropString("Immich album UUID.")}),
			wrap("Error deleting Immich album", func(ctx context.Context, key string, args map[string]any) (any, error) {
				albumID, err := StringArg(args, "album_id", "")
				if err != nil {
					return nil, err
				}
				aid, err := immichCleanID(albumID, "album_id")
				if err != nil {
					return nil, err
				}
				if _, err := a.request(ctx, key, http.MethodDelete, "/api/albums/"+url.PathEscape(aid), nil, nil, true); err != nil {
					return nil, err
				}
				return map[string]any{"deleted": true, "id": aid}, nil
			})),
		Tool("immich_album_assets_add", "Add up to 100 assets to an Immich album.",
			false, false, true, true,
			SchemaObject([]string{"album_id", "asset_ids"}, map[string]any{
				"album_id":  PropString("Immich album UUID."),
				"asset_ids": PropStringArray("Asset UUIDs to add (at most 100)."),
			}),
			wrap("Error adding Immich album assets", func(ctx context.Context, key string, args map[string]any) (any, error) {
				albumID, err := StringArg(args, "album_id", "")
				if err != nil {
					return nil, err
				}
				aid, err := immichCleanID(albumID, "album_id")
				if err != nil {
					return nil, err
				}
				assetIDs, _, err := StringSliceArg(args, "asset_ids")
				if err != nil {
					return nil, err
				}
				ids, err := immichCleanIDs(assetIDs, "asset_ids")
				if err != nil {
					return nil, err
				}
				result, err := a.request(ctx, key, http.MethodPut, "/api/albums/"+url.PathEscape(aid)+"/assets", nil, map[string]any{"ids": ids}, true)
				if err != nil {
					return nil, err
				}
				return immichMembershipResults(aid, ids, result), nil
			})),
		Tool("immich_album_assets_remove", "Remove up to 100 assets from an Immich album (assets stay in the library).",
			false, false, true, true,
			SchemaObject([]string{"album_id", "asset_ids"}, map[string]any{
				"album_id":  PropString("Immich album UUID."),
				"asset_ids": PropStringArray("Asset UUIDs to remove (at most 100)."),
			}),
			wrap("Error removing Immich album assets", func(ctx context.Context, key string, args map[string]any) (any, error) {
				albumID, err := StringArg(args, "album_id", "")
				if err != nil {
					return nil, err
				}
				aid, err := immichCleanID(albumID, "album_id")
				if err != nil {
					return nil, err
				}
				assetIDs, _, err := StringSliceArg(args, "asset_ids")
				if err != nil {
					return nil, err
				}
				ids, err := immichCleanIDs(assetIDs, "asset_ids")
				if err != nil {
					return nil, err
				}
				result, err := a.request(ctx, key, http.MethodDelete, "/api/albums/"+url.PathEscape(aid)+"/assets", nil, map[string]any{"ids": ids}, true)
				if err != nil {
					return nil, err
				}
				return immichMembershipResults(aid, ids, result), nil
			})),
		Tool("immich_asset_update", "Update Immich asset metadata (description/favorite/rating/location/visibility/date).",
			false, true, true, true,
			SchemaObject([]string{"asset_id"}, map[string]any{
				"asset_id":           PropString("Immich asset UUID."),
				"description":        PropStringNull("New description."),
				"clear_description":  PropBoolDefault("Send null to clear the description.", false),
				"is_favorite":        PropBoolNull("New favorite state."),
				"rating":             PropIntNull("Rating from -1 to 5."),
				"latitude":           map[string]any{"type": []string{"number", "null"}, "description": "Latitude from -90 to 90."},
				"longitude":          map[string]any{"type": []string{"number", "null"}, "description": "Longitude from -180 to 180."},
				"visibility":         PropStringNull("archive, timeline, hidden, or locked."),
				"date_time_original": PropStringNull("New capture date-time (ISO 8601)."),
			}),
			wrap("Error updating Immich asset", func(ctx context.Context, key string, args map[string]any) (any, error) {
				assetID, err := StringArg(args, "asset_id", "")
				if err != nil {
					return nil, err
				}
				aid, err := immichCleanID(assetID, "asset_id")
				if err != nil {
					return nil, err
				}
				clearDescription, err := BoolArg(args, "clear_description", false)
				if err != nil {
					return nil, err
				}
				description, descriptionPresent, err := StringArgPresent(args, "description")
				if err != nil {
					return nil, err
				}
				if clearDescription && descriptionPresent {
					return nil, NewValueError("Provide description or clear_description, not both.")
				}
				payload := map[string]any{}
				if descriptionPresent {
					if RuneLen(description) > immichMaxDescription {
						return nil, NewValueError("description exceeds %d characters.", immichMaxDescription)
					}
					payload["description"] = description
				}
				if clearDescription {
					payload["description"] = nil
				}
				if favorite, ok, err := BoolArgPresent(args, "is_favorite"); err != nil {
					return nil, err
				} else if ok {
					payload["isFavorite"] = favorite
				}
				if rating, ok, err := IntArgPresent(args, "rating"); err != nil {
					return nil, err
				} else if ok {
					if rating < -1 || rating > 5 {
						return nil, NewValueError("rating must be between -1 and 5.")
					}
					payload["rating"] = rating
				}
				if latitude, ok, err := optFloatArg(args, "latitude"); err != nil {
					return nil, err
				} else if ok {
					if latitude < -90 || latitude > 90 {
						return nil, NewValueError("latitude must be between -90 and 90.")
					}
					payload["latitude"] = latitude
				}
				if longitude, ok, err := optFloatArg(args, "longitude"); err != nil {
					return nil, err
				} else if ok {
					if longitude < -180 || longitude > 180 {
						return nil, NewValueError("longitude must be between -180 and 180.")
					}
					payload["longitude"] = longitude
				}
				if visibility, ok, err := StringArgPresent(args, "visibility"); err != nil {
					return nil, err
				} else if ok {
					cleaned, err := immichValidateVisibility(visibility)
					if err != nil {
						return nil, err
					}
					payload["visibility"] = cleaned
				}
				if dateTime, ok, err := StringArgPresent(args, "date_time_original"); err != nil {
					return nil, err
				} else if ok {
					cleaned := strings.TrimSpace(dateTime)
					if cleaned == "" {
						return nil, NewValueError("date_time_original must not be empty.")
					}
					if RuneLen(cleaned) > immichMaxDate {
						return nil, NewValueError("date_time_original exceeds %d characters.", immichMaxDate)
					}
					payload["dateTimeOriginal"] = cleaned
				}
				if len(payload) == 0 {
					return nil, NewValueError("Provide at least one field to update.")
				}
				payload["ids"] = []string{aid}
				if _, err := a.request(ctx, key, http.MethodPut, "/api/assets", nil, payload, true); err != nil {
					return nil, err
				}
				return map[string]any{"updated": true, "id": aid}, nil
			})),
		Tool("immich_asset_trash", "Move up to 100 Immich assets to the trash (recoverable, no permanent purge).",
			false, true, true, true,
			SchemaObject([]string{"asset_ids"}, map[string]any{
				"asset_ids": PropStringArray("Asset UUIDs to trash (at most 100)."),
			}),
			wrap("Error trashing Immich assets", func(ctx context.Context, key string, args map[string]any) (any, error) {
				assetIDs, _, err := StringSliceArg(args, "asset_ids")
				if err != nil {
					return nil, err
				}
				ids, err := immichCleanIDs(assetIDs, "asset_ids")
				if err != nil {
					return nil, err
				}
				if _, err := a.request(ctx, key, http.MethodDelete, "/api/assets", nil, map[string]any{"ids": ids}, true); err != nil {
					return nil, err
				}
				return map[string]any{"trashed": true, "count": len(ids), "asset_ids": ids}, nil
			})),
		Tool("immich_person_update", "Update an Immich person (name, birth date, hidden); clear_birth_date=true sends null.",
			false, true, true, true,
			SchemaObject([]string{"person_id"}, map[string]any{
				"person_id":        PropString("Immich person UUID."),
				"name":             PropStringNull("New display name."),
				"birth_date":       PropStringNull("Birth date (YYYY-MM-DD)."),
				"clear_birth_date": PropBoolDefault("Send null to clear the birth date.", false),
				"is_hidden":        PropBoolNull("Hide or unhide the person."),
			}),
			wrap("Error updating Immich person", func(ctx context.Context, key string, args map[string]any) (any, error) {
				personID, err := StringArg(args, "person_id", "")
				if err != nil {
					return nil, err
				}
				pid, err := immichCleanID(personID, "person_id")
				if err != nil {
					return nil, err
				}
				clearBirth, err := BoolArg(args, "clear_birth_date", false)
				if err != nil {
					return nil, err
				}
				birthDate, birthPresent, err := StringArgPresent(args, "birth_date")
				if err != nil {
					return nil, err
				}
				if clearBirth && birthPresent {
					return nil, NewValueError("Provide birth_date or clear_birth_date, not both.")
				}
				payload := map[string]any{}
				if name, ok, err := StringArgPresent(args, "name"); err != nil {
					return nil, err
				} else if ok {
					cleaned := strings.TrimSpace(name)
					if cleaned == "" {
						return nil, NewValueError("name must not be empty.")
					}
					if RuneLen(cleaned) > immichMaxName {
						return nil, NewValueError("name exceeds %d characters.", immichMaxName)
					}
					payload["name"] = cleaned
				}
				if birthPresent {
					cleaned, err := immichCleanDate(birthDate, "birth_date")
					if err != nil {
						return nil, err
					}
					payload["birthDate"] = cleaned
				}
				if clearBirth {
					payload["birthDate"] = nil
				}
				if hidden, ok, err := BoolArgPresent(args, "is_hidden"); err != nil {
					return nil, err
				} else if ok {
					payload["isHidden"] = hidden
				}
				if len(payload) == 0 {
					return nil, NewValueError("Provide at least one field to update.")
				}
				updated, err := a.request(ctx, key, http.MethodPut, "/api/people/"+url.PathEscape(pid), nil, payload, true)
				if err != nil {
					return nil, err
				}
				person, ok := ObjectValue(updated)
				if !ok {
					return nil, NewValueError("unexpected Immich person response shape")
				}
				return map[string]any{"updated": true, "person": immichPersonSummary(person)}, nil
			})),
		Tool("immich_person_merge", "Merge up to 100 other Immich people into person_id (their faces move there; sources are removed).",
			false, true, true, true,
			SchemaObject([]string{"person_id", "merge_ids"}, map[string]any{
				"person_id": PropString("Target Immich person UUID."),
				"merge_ids": PropStringArray("Source person UUIDs to merge (at most 100)."),
			}),
			wrap("Error merging Immich people", func(ctx context.Context, key string, args map[string]any) (any, error) {
				personID, err := StringArg(args, "person_id", "")
				if err != nil {
					return nil, err
				}
				pid, err := immichCleanID(personID, "person_id")
				if err != nil {
					return nil, err
				}
				mergeIDs, _, err := StringSliceArg(args, "merge_ids")
				if err != nil {
					return nil, err
				}
				ids, err := immichCleanIDs(mergeIDs, "merge_ids")
				if err != nil {
					return nil, err
				}
				result, err := a.request(ctx, key, http.MethodPost, "/api/people/"+url.PathEscape(pid)+"/merge", nil, map[string]any{"ids": ids}, true)
				if err != nil {
					return nil, err
				}
				return immichBulkResults("person_id", pid, ids, result), nil
			})),
		Tool("immich_shared_links_list", "List the logged-in user's Immich shared links (read-only).",
			true, false, true, true,
			SchemaObject(nil, map[string]any{
				"limit":    PropIntDefault("Page size (1..100).", 100),
				"offset":   PropIntDefault("Local offset.", 0),
				"album_id": PropStringDefault("Optional album UUID filter.", ""),
			}),
			wrap("Error listing Immich shared links", func(ctx context.Context, key string, args map[string]any) (any, error) {
				limit, err := IntArg(args, "limit", 100)
				if err != nil {
					return nil, err
				}
				offset, err := IntArg(args, "offset", 0)
				if err != nil {
					return nil, err
				}
				albumID, err := StringArg(args, "album_id", "")
				if err != nil {
					return nil, err
				}
				pageLimit, err := immichCleanInt(limit, "limit", 1, immichMaxLimit)
				if err != nil {
					return nil, err
				}
				pageOffset, err := immichCleanInt(offset, "offset", 0, immichMaxOffset)
				if err != nil {
					return nil, err
				}
				params := url.Values{}
				if strings.TrimSpace(albumID) != "" {
					cleaned, err := immichCleanID(albumID, "album_id")
					if err != nil {
						return nil, err
					}
					params.Set("albumId", cleaned)
				}
				payload, err := a.request(ctx, key, http.MethodGet, "/api/shared-links", params, nil, false)
				if err != nil {
					return nil, err
				}
				raw, ok := ArrayValue(payload)
				if !ok {
					return nil, NewValueError("unexpected Immich shared links response shape")
				}
				all := []map[string]any{}
				for _, item := range raw {
					if link, ok := ObjectValue(item); ok {
						all = append(all, link)
					}
				}
				total := len(all)
				start := pageOffset
				if start > total {
					start = total
				}
				end := start + pageLimit
				if end > total {
					end = total
				}
				links := []any{}
				for _, link := range all[start:end] {
					links = append(links, immichSharedLinkSummary(link))
				}
				hasMore := start+len(links) < total
				var nextOffset any
				if hasMore {
					nextOffset = start + len(links)
				}
				return map[string]any{
					"count": len(links), "total": total, "has_more": hasMore, "next_offset": nextOffset,
					"pagination_mode": "local", "links": links,
				}, nil
			})),
		Tool("immich_shared_link_create", "Create an Immich shared link: link_type=album needs album_id; link_type=individual needs asset_ids.",
			false, false, false, true,
			SchemaObject([]string{"link_type"}, map[string]any{
				"link_type":      PropString("album or individual."),
				"album_id":       PropStringDefault("Album UUID (link_type=album).", ""),
				"asset_ids":      immichStringArrayNull("Asset UUIDs (link_type=individual)."),
				"description":    PropStringDefault("Optional link description.", ""),
				"expires_at":     PropStringDefault("Optional ISO 8601 expiry date-time.", ""),
				"password":       PropStringDefault("Optional link password.", ""),
				"allow_download": PropBoolDefault("Allow downloads.", true),
				"allow_upload":   PropBoolNull("Allow uploads."),
			}),
			wrap("Error creating Immich shared link", func(ctx context.Context, key string, args map[string]any) (any, error) {
				linkType, err := StringArg(args, "link_type", "")
				if err != nil {
					return nil, err
				}
				kind := strings.ToLower(strings.TrimSpace(linkType))
				if kind != "album" && kind != "individual" {
					return nil, NewValueError("link_type must be album or individual.")
				}
				albumID, err := StringArg(args, "album_id", "")
				if err != nil {
					return nil, err
				}
				assetIDs, assetPresent, err := StringSliceArg(args, "asset_ids")
				if err != nil {
					return nil, err
				}
				payload := map[string]any{}
				if kind == "album" {
					payload["type"] = "ALBUM"
					if strings.TrimSpace(albumID) == "" {
						return nil, NewValueError("album_id is required for link_type=album.")
					}
					if assetPresent && len(assetIDs) > 0 {
						return nil, NewValueError("asset_ids is only used with link_type=individual.")
					}
					cleaned, err := immichCleanID(albumID, "album_id")
					if err != nil {
						return nil, err
					}
					payload["albumId"] = cleaned
				} else {
					payload["type"] = "INDIVIDUAL"
					if strings.TrimSpace(albumID) != "" {
						return nil, NewValueError("album_id is only used with link_type=album.")
					}
					ids, err := immichCleanIDs(assetIDs, "asset_ids")
					if err != nil {
						return nil, err
					}
					payload["assetIds"] = ids
				}
				description, err := StringArg(args, "description", "")
				if err != nil {
					return nil, err
				}
				if strings.TrimSpace(description) != "" {
					if RuneLen(description) > immichMaxDescription {
						return nil, NewValueError("description exceeds %d characters.", immichMaxDescription)
					}
					payload["description"] = strings.TrimSpace(description)
				}
				expiresAt, err := StringArg(args, "expires_at", "")
				if err != nil {
					return nil, err
				}
				if strings.TrimSpace(expiresAt) != "" {
					cleaned, err := immichCleanDatetime(expiresAt, "expires_at")
					if err != nil {
						return nil, err
					}
					payload["expiresAt"] = cleaned
				}
				password, err := StringArg(args, "password", "")
				if err != nil {
					return nil, err
				}
				if strings.TrimSpace(password) != "" {
					if RuneLen(password) > immichMaxPassword {
						return nil, NewValueError("password exceeds %d characters.", immichMaxPassword)
					}
					payload["password"] = password
				}
				allowDownload, err := BoolArg(args, "allow_download", true)
				if err != nil {
					return nil, err
				}
				payload["allowDownload"] = allowDownload
				if allowUpload, ok, err := BoolArgPresent(args, "allow_upload"); err != nil {
					return nil, err
				} else if ok {
					payload["allowUpload"] = allowUpload
				}
				created, err := a.request(ctx, key, http.MethodPost, "/api/shared-links", nil, payload, true)
				if err != nil {
					return nil, err
				}
				link, ok := ObjectValue(created)
				if !ok {
					return nil, NewValueError("unexpected Immich shared link response shape")
				}
				return map[string]any{"created": true, "link": immichSharedLinkSummary(link)}, nil
			})),
		Tool("immich_shared_link_delete", "Delete an Immich shared link (the album and assets stay).",
			false, true, true, true,
			SchemaObject([]string{"link_id"}, map[string]any{"link_id": PropString("Immich shared link UUID.")}),
			wrap("Error deleting Immich shared link", func(ctx context.Context, key string, args map[string]any) (any, error) {
				linkID, err := StringArg(args, "link_id", "")
				if err != nil {
					return nil, err
				}
				lid, err := immichCleanID(linkID, "link_id")
				if err != nil {
					return nil, err
				}
				if _, err := a.request(ctx, key, http.MethodDelete, "/api/shared-links/"+url.PathEscape(lid), nil, nil, true); err != nil {
					return nil, err
				}
				return map[string]any{"deleted": true, "id": lid}, nil
			})),
		Tool("immich_asset_preview_get", "Return ONE small Immich thumbnail as image content so a model can look at the photo; size-capped at 300 KB (larger sizes use the immich/thumbnail transfer download).",
			true, false, true, true,
			SchemaObject([]string{"asset_id"}, map[string]any{
				"asset_id": PropString("Immich asset UUID."),
				"size":     PropStringDefault("thumbnail or preview.", "thumbnail"),
			}),
			wrap("Error previewing Immich asset", func(ctx context.Context, key string, args map[string]any) (any, error) {
				assetID, err := StringArg(args, "asset_id", "")
				if err != nil {
					return nil, err
				}
				aid, err := immichCleanID(assetID, "asset_id")
				if err != nil {
					return nil, err
				}
				size, err := StringArg(args, "size", "thumbnail")
				if err != nil {
					return nil, err
				}
				thumbSize := strings.ToLower(strings.TrimSpace(size))
				if !immichPreviewSizes[thumbSize] {
					return nil, NewValueError("size must be thumbnail or preview.")
				}
				params := url.Values{}
				params.Set("size", thumbSize)
				response, err := wave3StreamGet(ctx, a.cfg, a.client,
					a.base+"/api/assets/"+url.PathEscape(aid)+"/thumbnail?"+params.Encode(),
					http.Header{"X-Api-Key": {key}, "Accept": {"image/*"}})
				if err != nil {
					return nil, err
				}
				defer response.Body.Close()
				if response.StatusCode != 200 {
					return fmt.Sprintf("Error previewing Immich asset: upstream returned HTTP %d.", response.StatusCode), nil
				}
				tooLarge := fmt.Sprintf("Error previewing Immich asset: thumbnail exceeds %d bytes; download it through the immich/thumbnail transfer route instead.", immichMaxPreviewBytes)
				if raw := response.Header.Get("Content-Length"); raw != "" && strings.Trim(raw, "0123456789") == "" {
					if length, err := strconv.Atoi(raw); err == nil && length > immichMaxPreviewBytes {
						return tooLarge, nil
					}
				}
				data, err := io.ReadAll(io.LimitReader(response.Body, int64(immichMaxPreviewBytes)+1))
				if err != nil {
					return nil, err
				}
				if len(data) > immichMaxPreviewBytes {
					return tooLarge, nil
				}
				if len(data) == 0 {
					return "Error previewing Immich asset: upstream returned an empty thumbnail.", nil
				}
				media := strings.TrimSpace(strings.SplitN(response.Header.Get("Content-Type"), ";", 2)[0])
				if media == "" {
					media = "image/jpeg"
				}
				return &mcpproto.CallToolResult{Content: []mcpproto.ContentBlock{{
					Type: "image", Data: base64.StdEncoding.EncodeToString(data), MIMEType: media,
				}}}, nil
			})),
		Tool("immich_asset_transfer_info_get", "Get the authenticated raw upload endpoint and required params for Immich assets; file bytes never pass through model messages (read-only).",
			true, false, true, true,
			SchemaObject(nil, map[string]any{}), func(context.Context, map[string]any) (any, error) {
				return BuildTransferInfoJSON(TransferInfo{
					Service: "immich", Kind: "asset", Domain: "knowledge",
					Params: map[string]string{
						"fileCreatedAt":  "required ISO date-time of the file, e.g. 2024-01-01T00:00:00.000Z",
						"fileModifiedAt": "required ISO date-time of the file",
					},
					Upload: true, MaxUploadSize: TransferMaxBytes(cfg, "immich", transfers.DefaultMaxBytes),
				}), nil
			}),
		Tool("immich_original_transfer_info_get", "Get the authenticated raw download endpoint for an Immich asset's original file; bytes stream outside model messages (read-only).",
			true, false, true, true,
			SchemaObject(nil, map[string]any{}), func(context.Context, map[string]any) (any, error) {
				return BuildTransferInfoJSON(TransferInfo{
					Service: "immich", Kind: "original", Domain: "knowledge",
					Params: map[string]string{"asset_id": "required Immich asset ID"}, Download: true,
				}), nil
			}),
		Tool("immich_thumbnail_transfer_info_get", "Get the authenticated raw download endpoint for an Immich asset thumbnail; bytes stream outside model messages (read-only).",
			true, false, true, true,
			SchemaObject(nil, map[string]any{}), func(context.Context, map[string]any) (any, error) {
				return BuildTransferInfoJSON(TransferInfo{
					Service: "immich", Kind: "thumbnail", Domain: "knowledge",
					Params: map[string]string{"asset_id": "required Immich asset ID"}, Download: true,
				}), nil
			}),
	}
	return AppendTools(cat, tools...)
}

func immichStringArrayNull(description string) map[string]any {
	return map[string]any{
		"type": []string{"array", "null"}, "description": description, "default": nil,
		"items": map[string]any{"type": "string"},
	}
}

func optFloatArg(args map[string]any, name string) (float64, bool, error) {
	value, ok := ArgPresent(args, name)
	if !ok {
		return 0, false, nil
	}
	number, ok := FloatValue(value)
	if !ok {
		return 0, true, NewValueError("%s must be a number.", name)
	}
	return number, true, nil
}

// ---------------------------------------------------------------------------
// Transfers
// ---------------------------------------------------------------------------

// RegisterImmichTransfers registers the asset upload and the media downloads.
func RegisterImmichTransfers(registry *transfers.TransferRegistry, cfg *config.AppConfig, credStore store.CredentialStore, httpClient *http.Client) error {
	RegisterCredentialSpec("immich", "Immich", "api_key")
	if ServiceBaseURL(cfg, "immich") == "" || !HasAnyUserFor(cfg, credStore, "immich", "api_key") {
		return nil
	}
	adapter := &immichAdapter{cfg: cfg, creds: credStore, client: httpClient, base: ServiceBaseURL(cfg, "immich")}
	maxUpload := TransferMaxBytes(cfg, "immich", transfers.DefaultMaxBytes)
	if err := registry.Register(transfers.TransferKind{
		Service: "immich", Kind: "asset", Domain: "knowledge", MaxBytes: maxUpload,
		Upload: func(ctx context.Context, in transfers.UploadRequest) (map[string]any, error) {
			ctx = reqctx.WithUser(ctx, reqctx.RequestUser{Email: in.User.Email, Name: in.User.Name, UserID: in.User.UserID, Role: in.User.Role})
			key, err := adapter.key(ctx)
			if err != nil {
				return nil, err
			}
			created, err := immichCleanDatetime(in.Params["fileCreatedAt"], "fileCreatedAt")
			if err != nil {
				return nil, err
			}
			modified, err := immichCleanDatetime(in.Params["fileModifiedAt"], "fileModifiedAt")
			if err != nil {
				return nil, err
			}
			uploadName := immichCleanFilename(in.Filename)
			if uploadName == "" {
				uploadName = immichCleanFilename(in.Params["filename"])
			}
			var albumID string
			if strings.TrimSpace(in.Params["album_id"]) != "" {
				albumID, err = immichCleanID(in.Params["album_id"], "album_id")
				if err != nil {
					return nil, err
				}
			}
			boundary := strings.TrimRight(base64.StdEncoding.EncodeToString([]byte("ilnmors-immich")), "=")
			var prefix bytes.Buffer
			writeField := func(name, value string) {
				fmt.Fprintf(&prefix, "--%s\r\nContent-Disposition: form-data; name=\"%s\"\r\n\r\n%s\r\n", boundary, name, value)
			}
			writeField("fileCreatedAt", created)
			writeField("fileModifiedAt", modified)
			if uploadName != "" {
				writeField("filename", uploadName)
			}
			safeName := strings.NewReplacer(`"`, "", "\r", "", "\n", "").Replace(uploadName)
			if safeName == "" {
				safeName = "upload"
			}
			fmt.Fprintf(&prefix, "--%s\r\nContent-Disposition: form-data; name=\"assetData\"; filename=\"%s\"\r\nContent-Type: %s\r\n\r\n",
				boundary, safeName, in.ContentType)
			body := io.MultiReader(&prefix, in.Body, strings.NewReader("\r\n--"+boundary+"--\r\n"))
			response, err := wave3Stream(ctx, cfg, httpClient, http.MethodPost, ServiceBaseURL(cfg, "immich")+"/api/assets",
				http.Header{"X-Api-Key": {key}, "Accept": {"application/json"}, "Content-Type": {"multipart/form-data; boundary=" + boundary}},
				body, ClientOptions{NoRedirect: true})
			if err != nil {
				return nil, err
			}
			defer response.Body.Close()
			if response.StatusCode != 200 && response.StatusCode != 201 {
				if response.StatusCode == 401 || response.StatusCode == 403 {
					return nil, &reqctx.PermissionDeniedError{Detail: fmt.Sprintf("Immich rejected the asset upload (HTTP %d).", response.StatusCode)}
				}
				if response.StatusCode >= 400 && response.StatusCode < 500 {
					return nil, NewValueError("Immich rejected the asset upload (HTTP %d).", response.StatusCode)
				}
				return nil, fmt.Errorf("HTTP %d for %s/api/assets", response.StatusCode, ServiceBaseURL(cfg, "immich"))
			}
			raw, err := io.ReadAll(response.Body)
			if err != nil {
				return nil, err
			}
			payload, err := DecodeJSON(raw)
			if err != nil {
				return nil, err
			}
			object, ok := ObjectValue(payload)
			if !ok || !Truthy(object["id"]) {
				return nil, NewValueError("unexpected Immich asset upload response shape")
			}
			status, _ := ValueString(object["status"])
			displayName := uploadName
			if displayName == "" {
				displayName = in.Filename
			}
			result := map[string]any{
				"id": object["id"], "status": object["status"], "duplicate": status == "duplicate",
				"bytes": in.Size, "filename": displayName,
			}
			if albumID != "" {
				added, err := DoRequest(ctx, cfg, httpClient, RequestOptions{
					Method: http.MethodPut, BaseURL: ServiceBaseURL(cfg, "immich"),
					Path:    "/api/albums/" + url.PathEscape(albumID) + "/assets",
					Headers: immichHeaders(key), JSONBody: map[string]any{"ids": []any{object["id"]}}, NoRedirect: true,
				})
				if err != nil {
					return nil, err
				}
				if added.StatusCode == 200 || added.StatusCode == 201 {
					body, err := added.JSON()
					if err != nil {
						return nil, err
					}
					result["album"] = immichBulkResults("album_id", albumID, []string{PyString(object["id"])}, body)
				} else {
					result["album"] = map[string]any{
						"album_id": albumID, "requested": 1, "succeeded": 0, "status": added.StatusCode,
					}
				}
			}
			return result, nil
		},
	}); err != nil {
		return err
	}
	streamMedia := func(ctx context.Context, in transfers.DownloadRequest, target string) (*transfers.DownloadResponse, error) {
		ctx = reqctx.WithUser(ctx, reqctx.RequestUser{Email: in.User.Email, Name: in.User.Name, UserID: in.User.UserID, Role: in.User.Role})
		key, err := adapter.key(ctx)
		if err != nil {
			return nil, err
		}
		response, err := wave3StreamGet(ctx, cfg, httpClient, ServiceBaseURL(cfg, "immich")+target,
			http.Header{"X-Api-Key": {key}, "Accept": {"*/*"}})
		if err != nil {
			return nil, err
		}
		if response.StatusCode != 200 {
			status := response.StatusCode
			_ = response.Body.Close()
			return &transfers.DownloadResponse{Body: io.NopCloser(bytes.NewReader(nil)), Status: status}, nil
		}
		headers := http.Header{}
		for _, name := range []string{"Etag", "Last-Modified", "Content-Range", "Accept-Ranges"} {
			if value := response.Header.Get(name); value != "" {
				headers.Set(name, value)
			}
		}
		var contentLength *int64
		if raw := response.Header.Get("Content-Length"); raw != "" && strings.Trim(raw, "0123456789") == "" {
			if number, err := strconv.ParseInt(raw, 10, 64); err == nil {
				contentLength = &number
			}
		}
		mediaType := strings.TrimSpace(strings.SplitN(response.Header.Get("Content-Type"), ";", 2)[0])
		if mediaType == "" {
			mediaType = "application/octet-stream"
		}
		return &transfers.DownloadResponse{
			Body: response.Body, ContentType: mediaType, ContentLength: contentLength,
			Filename: immichParseDispositionFilename(response.Header.Get("Content-Disposition")),
			Headers:  headers,
		}, nil
	}
	if err := registry.Register(transfers.TransferKind{
		Service: "immich", Kind: "original", Domain: "knowledge",
		Download: func(ctx context.Context, in transfers.DownloadRequest) (*transfers.DownloadResponse, error) {
			assetID, err := immichCleanID(in.Params["asset_id"], "asset_id")
			if err != nil {
				return nil, err
			}
			target := "/api/assets/" + url.PathEscape(assetID) + "/original"
			if immichFlagParam(in.Params["edited"]) {
				target += "?edited=true"
			}
			return streamMedia(ctx, in, target)
		},
	}); err != nil {
		return err
	}
	if err := registry.Register(transfers.TransferKind{
		Service: "immich", Kind: "thumbnail", Domain: "knowledge",
		Download: func(ctx context.Context, in transfers.DownloadRequest) (*transfers.DownloadResponse, error) {
			assetID, err := immichCleanID(in.Params["asset_id"], "asset_id")
			if err != nil {
				return nil, err
			}
			size := strings.ToLower(strings.TrimSpace(in.Params["size"]))
			if size == "" {
				size = "thumbnail"
			}
			if !immichThumbSizes[size] {
				return nil, NewValueError("size must be thumbnail, preview, or fullsize.")
			}
			target := "/api/assets/" + url.PathEscape(assetID) + "/thumbnail?size=" + size
			if immichFlagParam(in.Params["edited"]) {
				target += "&edited=true"
			}
			return streamMedia(ctx, in, target)
		},
	}); err != nil {
		return err
	}
	return registry.Register(transfers.TransferKind{
		Service: "immich", Kind: "person_thumbnail", Domain: "knowledge",
		Download: func(ctx context.Context, in transfers.DownloadRequest) (*transfers.DownloadResponse, error) {
			personID, err := immichCleanID(in.Params["person_id"], "person_id")
			if err != nil {
				return nil, err
			}
			return streamMedia(ctx, in, "/api/people/"+url.PathEscape(personID)+"/thumbnail")
		},
	})
}
