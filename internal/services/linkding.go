package services

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
)

const (
	linkdingMaxURL    = 2048
	linkdingMaxText   = 4000
	linkdingMaxTitle  = 512
	linkdingMaxTags   = 32
	linkdingMaxTagLen = 64
	linkdingMaxLimit  = 100
	linkdingMaxOffset = 1_000_000
)

// LinkdingEnabled reports whether the service and at least one credential are
// configured.
func LinkdingEnabled(cfg *config.AppConfig, credStore store.CredentialStore) bool {
	return ServiceBaseURL(cfg, "linkding") != "" && HasAnyUserFor(cfg, credStore, "linkding", "token")
}

// RegisterLinkding ports the per-user Linkding adapter.
func RegisterLinkding(cat *catalog.Catalog, cfg *config.AppConfig, credStore store.CredentialStore, httpClient *http.Client) *catalog.Catalog {
	if cfg == nil || !LinkdingEnabled(cfg, credStore) {
		return cat
	}
	baseURL := ServiceBaseURL(cfg, "linkding")
	maxChars := MaxChars(cfg)

	tokenFor := func(ctx context.Context) (string, error) {
		creds, err := ResolveUserCreds(ctx, cfg, credStore, "linkding")
		if err != nil {
			return "", err
		}
		token := CredValue(creds, "token")
		if token == "" {
			email, _ := RequireUserEmail(ctx, cfg)
			return "", linkdingNotConfigured(email)
		}
		return token, nil
	}

	request := func(ctx context.Context, token, method, path string, query url.Values, body any, noRedirect bool) (*HTTPResponse, error) {
		headers := http.Header{}
		headers.Set("Authorization", "Token "+token)
		return DoRequest(ctx, cfg, httpClient, RequestOptions{
			Method:     method,
			BaseURL:    baseURL,
			Path:       path,
			Query:      query,
			Headers:    headers,
			JSONBody:   body,
			NoRedirect: noRedirect,
		})
	}

	bookmarksSearch := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		query, err := StringArg(args, "query", "")
		if err != nil {
			return ErrorResult("Error searching Linkding", err), nil
		}
		tag, err := StringArg(args, "tag", "")
		if err != nil {
			return ErrorResult("Error searching Linkding", err), nil
		}
		unreadOnly, err := BoolArg(args, "unread_only", false)
		if err != nil {
			return ErrorResult("Error searching Linkding", err), nil
		}
		limit, err := IntArg(args, "limit", 15)
		if err != nil {
			return ErrorResult("Error searching Linkding", err), nil
		}
		offset, err := IntArg(args, "offset", 0)
		if err != nil {
			return ErrorResult("Error searching Linkding", err), nil
		}
		archived, err := BoolArg(args, "archived", false)
		if err != nil {
			return ErrorResult("Error searching Linkding", err), nil
		}
		pageLimit, err := linkdingCleanInt(limit, "limit", 1, linkdingMaxLimit)
		if err != nil {
			return ErrorResult("Error searching Linkding", err), nil
		}
		pageOffset, err := linkdingCleanInt(offset, "offset", 0, linkdingMaxOffset)
		if err != nil {
			return ErrorResult("Error searching Linkding", err), nil
		}
		parts := make([]string, 0, 3)
		if trimmed := strings.TrimSpace(query); trimmed != "" {
			parts = append(parts, trimmed)
		}
		if trimmed := strings.TrimSpace(tag); trimmed != "" {
			parts = append(parts, "#"+strings.TrimLeft(trimmed, "#"))
		}
		if unreadOnly {
			parts = append(parts, "!unread")
		}
		params := url.Values{"limit": {strconv.Itoa(pageLimit)}}
		if pageOffset != 0 {
			params.Set("offset", strconv.Itoa(pageOffset))
		}
		if len(parts) > 0 {
			params.Set("q", strings.Join(parts, " "))
		}
		path := "/api/bookmarks/"
		if archived {
			path = "/api/bookmarks/archived/"
		}
		response, err := request(ctx, token, http.MethodGet, path, params, nil, false)
		if err != nil {
			return ErrorResult("Error searching Linkding", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error searching Linkding", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error searching Linkding", err), nil
		}
		object, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error searching Linkding", NewValueError("unexpected Linkding bookmarks response shape")), nil
		}
		results, ok := ArrayValue(object["results"])
		if !ok {
			return ErrorResult("Error searching Linkding", NewValueError("unexpected Linkding bookmarks response shape")), nil
		}
		items := make([]any, 0, len(results))
		for _, raw := range results {
			bookmark, ok := ObjectValue(raw)
			if !ok {
				continue
			}
			items = append(items, linkdingBookmarkSummary(bookmark))
		}
		total, hasMore, nextOffset := linkdingPagination(object, pageOffset, len(items))
		return FormatJSON(map[string]any{
			"count":       len(items),
			"total":       total,
			"has_more":    hasMore,
			"next_offset": nextOffset,
			"bookmarks":   items,
		}, maxChars), nil
	}

	tagsList := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		limit, err := IntArg(args, "limit", 100)
		if err != nil {
			return ErrorResult("Error listing Linkding tags", err), nil
		}
		offset, err := IntArg(args, "offset", 0)
		if err != nil {
			return ErrorResult("Error listing Linkding tags", err), nil
		}
		pageLimit, err := linkdingCleanInt(limit, "limit", 1, linkdingMaxLimit)
		if err != nil {
			return ErrorResult("Error listing Linkding tags", err), nil
		}
		pageOffset, err := linkdingCleanInt(offset, "offset", 0, linkdingMaxOffset)
		if err != nil {
			return ErrorResult("Error listing Linkding tags", err), nil
		}
		params := url.Values{"limit": {strconv.Itoa(pageLimit)}}
		if pageOffset != 0 {
			params.Set("offset", strconv.Itoa(pageOffset))
		}
		response, err := request(ctx, token, http.MethodGet, "/api/tags/", params, nil, false)
		if err != nil {
			return ErrorResult("Error listing Linkding tags", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error listing Linkding tags", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error listing Linkding tags", err), nil
		}
		object, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error listing Linkding tags", NewValueError("unexpected Linkding tags response shape")), nil
		}
		results, ok := ArrayValue(object["results"])
		if !ok {
			return ErrorResult("Error listing Linkding tags", NewValueError("unexpected Linkding tags response shape")), nil
		}
		tags := make([]any, 0, len(results))
		for _, raw := range results {
			tag, ok := ObjectValue(raw)
			if !ok {
				continue
			}
			tags = append(tags, map[string]any{
				"id":         tag["id"],
				"name":       tag["name"],
				"date_added": tag["date_added"],
			})
		}
		total, hasMore, nextOffset := linkdingPagination(object, pageOffset, len(tags))
		return FormatJSON(map[string]any{
			"count":       len(tags),
			"total":       total,
			"has_more":    hasMore,
			"next_offset": nextOffset,
			"tags":        tags,
		}, maxChars), nil
	}

	bookmarkGet := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		rawID, err := IntArg(args, "bookmark_id", 0)
		if err != nil {
			return ErrorResult("Error reading Linkding bookmark", err), nil
		}
		bookmarkID, err := linkdingCleanID(rawID, "bookmark_id")
		if err != nil {
			return ErrorResult("Error reading Linkding bookmark", err), nil
		}
		response, err := request(ctx, token, http.MethodGet, "/api/bookmarks/"+url.PathEscape(strconv.Itoa(bookmarkID))+"/", nil, nil, false)
		if err != nil {
			return ErrorResult("Error reading Linkding bookmark", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error reading Linkding bookmark", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error reading Linkding bookmark", err), nil
		}
		bookmark, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error reading Linkding bookmark", NewValueError("unexpected Linkding bookmark response shape")), nil
		}
		return FormatJSON(map[string]any{"bookmark": linkdingBookmarkSummary(bookmark)}, maxChars), nil
	}

	bookmarkCreate := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		rawURL, err := StringArg(args, "url", "")
		if err != nil {
			return ErrorResult("Error creating Linkding bookmark", err), nil
		}
		title, err := StringArg(args, "title", "")
		if err != nil {
			return ErrorResult("Error creating Linkding bookmark", err), nil
		}
		description, err := StringArg(args, "description", "")
		if err != nil {
			return ErrorResult("Error creating Linkding bookmark", err), nil
		}
		notes, err := StringArg(args, "notes", "")
		if err != nil {
			return ErrorResult("Error creating Linkding bookmark", err), nil
		}
		unread, err := BoolArg(args, "unread", false)
		if err != nil {
			return ErrorResult("Error creating Linkding bookmark", err), nil
		}
		shared, err := BoolArg(args, "shared", false)
		if err != nil {
			return ErrorResult("Error creating Linkding bookmark", err), nil
		}
		archived, err := BoolArg(args, "is_archived", false)
		if err != nil {
			return ErrorResult("Error creating Linkding bookmark", err), nil
		}
		cleanURL, err := linkdingCleanURL(rawURL)
		if err != nil {
			return ErrorResult("Error creating Linkding bookmark", err), nil
		}
		payload := map[string]any{
			"url":         cleanURL,
			"unread":      unread,
			"shared":      shared,
			"is_archived": archived,
		}
		if title != "" {
			clean, err := linkdingCleanText(title, "title")
			if err != nil {
				return ErrorResult("Error creating Linkding bookmark", err), nil
			}
			payload["title"] = clean
		}
		if description != "" {
			clean, err := linkdingCleanText(description, "description")
			if err != nil {
				return ErrorResult("Error creating Linkding bookmark", err), nil
			}
			payload["description"] = clean
		}
		if notes != "" {
			clean, err := linkdingCleanText(notes, "notes")
			if err != nil {
				return ErrorResult("Error creating Linkding bookmark", err), nil
			}
			payload["notes"] = clean
		}
		tags, tagsPresent, err := StringSliceArg(args, "tags")
		if err != nil {
			return ErrorResult("Error creating Linkding bookmark", err), nil
		}
		if tagsPresent {
			clean, err := linkdingCleanTags(tags)
			if err != nil {
				return ErrorResult("Error creating Linkding bookmark", err), nil
			}
			payload["tag_names"] = clean
		}
		response, err := request(ctx, token, http.MethodPost, "/api/bookmarks/", nil, payload, true)
		if err != nil {
			return ErrorResult("Error creating Linkding bookmark", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error creating Linkding bookmark", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error creating Linkding bookmark", err), nil
		}
		bookmark, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error creating Linkding bookmark", NewValueError("unexpected Linkding bookmark response shape")), nil
		}
		return FormatJSON(map[string]any{"saved": true, "bookmark": linkdingBookmarkSummary(bookmark)}, maxChars), nil
	}

	bookmarkUpdate := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		rawID, err := IntArg(args, "bookmark_id", 0)
		if err != nil {
			return ErrorResult("Error updating Linkding bookmark", err), nil
		}
		bookmarkID, err := linkdingCleanID(rawID, "bookmark_id")
		if err != nil {
			return ErrorResult("Error updating Linkding bookmark", err), nil
		}
		payload := map[string]any{}
		if rawURL, present, err := StringArgPresent(args, "url"); err != nil {
			return ErrorResult("Error updating Linkding bookmark", err), nil
		} else if present {
			clean, err := linkdingCleanURL(rawURL)
			if err != nil {
				return ErrorResult("Error updating Linkding bookmark", err), nil
			}
			payload["url"] = clean
		}
		for _, field := range []string{"title", "description", "notes"} {
			value, present, err := StringArgPresent(args, field)
			if err != nil {
				return ErrorResult("Error updating Linkding bookmark", err), nil
			}
			if !present {
				continue
			}
			clean, err := linkdingCleanText(value, field)
			if err != nil {
				return ErrorResult("Error updating Linkding bookmark", err), nil
			}
			payload[field] = clean
		}
		if tags, present, err := StringSliceArg(args, "tags"); err != nil {
			return ErrorResult("Error updating Linkding bookmark", err), nil
		} else if present {
			clean, err := linkdingCleanTags(tags)
			if err != nil {
				return ErrorResult("Error updating Linkding bookmark", err), nil
			}
			payload["tag_names"] = clean
		}
		for _, field := range []string{"unread", "shared", "is_archived"} {
			value, present, err := BoolArgPresent(args, field)
			if err != nil {
				return ErrorResult("Error updating Linkding bookmark", err), nil
			}
			if present {
				payload[field] = value
			}
		}
		if len(payload) == 0 {
			return ErrorResult("Error updating Linkding bookmark", NewValueError("Provide at least one field to update.")), nil
		}
		response, err := request(ctx, token, http.MethodPatch, "/api/bookmarks/"+url.PathEscape(strconv.Itoa(bookmarkID))+"/", nil, payload, true)
		if err != nil {
			return ErrorResult("Error updating Linkding bookmark", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error updating Linkding bookmark", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error updating Linkding bookmark", err), nil
		}
		bookmark, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error updating Linkding bookmark", NewValueError("unexpected Linkding bookmark response shape")), nil
		}
		return FormatJSON(map[string]any{"updated": true, "bookmark": linkdingBookmarkSummary(bookmark)}, maxChars), nil
	}

	bookmarkDelete := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		rawID, err := IntArg(args, "bookmark_id", 0)
		if err != nil {
			return ErrorResult("Error deleting Linkding bookmark", err), nil
		}
		bookmarkID, err := linkdingCleanID(rawID, "bookmark_id")
		if err != nil {
			return ErrorResult("Error deleting Linkding bookmark", err), nil
		}
		response, err := request(ctx, token, http.MethodDelete, "/api/bookmarks/"+url.PathEscape(strconv.Itoa(bookmarkID))+"/", nil, nil, true)
		if err != nil {
			return ErrorResult("Error deleting Linkding bookmark", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error deleting Linkding bookmark", err), nil
		}
		return FormatJSON(map[string]any{"deleted": true, "id": bookmarkID}, maxChars), nil
	}

	bundlesList := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		limit, err := IntArg(args, "limit", 100)
		if err != nil {
			return ErrorResult("Error listing Linkding bundles", err), nil
		}
		offset, err := IntArg(args, "offset", 0)
		if err != nil {
			return ErrorResult("Error listing Linkding bundles", err), nil
		}
		pageLimit, err := linkdingCleanInt(limit, "limit", 1, linkdingMaxLimit)
		if err != nil {
			return ErrorResult("Error listing Linkding bundles", err), nil
		}
		pageOffset, err := linkdingCleanInt(offset, "offset", 0, linkdingMaxOffset)
		if err != nil {
			return ErrorResult("Error listing Linkding bundles", err), nil
		}
		params := url.Values{"limit": {strconv.Itoa(pageLimit)}}
		if pageOffset != 0 {
			params.Set("offset", strconv.Itoa(pageOffset))
		}
		response, err := request(ctx, token, http.MethodGet, "/api/bundles/", params, nil, false)
		if err != nil {
			return ErrorResult("Error listing Linkding bundles", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error listing Linkding bundles", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error listing Linkding bundles", err), nil
		}
		object, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error listing Linkding bundles", NewValueError("unexpected Linkding bundles response shape")), nil
		}
		results, ok := ArrayValue(object["results"])
		if !ok {
			return ErrorResult("Error listing Linkding bundles", NewValueError("unexpected Linkding bundles response shape")), nil
		}
		bundles := make([]any, 0, len(results))
		for _, raw := range results {
			bundle, ok := ObjectValue(raw)
			if !ok {
				continue
			}
			bundles = append(bundles, linkdingBundleSummary(bundle))
		}
		total, hasMore, nextOffset := linkdingPagination(object, pageOffset, len(bundles))
		return FormatJSON(map[string]any{
			"count":       len(bundles),
			"total":       total,
			"has_more":    hasMore,
			"next_offset": nextOffset,
			"bundles":     bundles,
		}, maxChars), nil
	}

	bundleGet := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		rawID, err := IntArg(args, "bundle_id", 0)
		if err != nil {
			return ErrorResult("Error reading Linkding bundle", err), nil
		}
		bundleID, err := linkdingCleanID(rawID, "bundle_id")
		if err != nil {
			return ErrorResult("Error reading Linkding bundle", err), nil
		}
		response, err := request(ctx, token, http.MethodGet, "/api/bundles/"+url.PathEscape(strconv.Itoa(bundleID))+"/", nil, nil, false)
		if err != nil {
			return ErrorResult("Error reading Linkding bundle", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error reading Linkding bundle", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error reading Linkding bundle", err), nil
		}
		bundle, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error reading Linkding bundle", NewValueError("unexpected Linkding bundle response shape")), nil
		}
		return FormatJSON(map[string]any{"bundle": linkdingBundleSummary(bundle)}, maxChars), nil
	}

	bundleCreate := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		name, err := StringArg(args, "name", "")
		if err != nil {
			return ErrorResult("Error creating Linkding bundle", err), nil
		}
		cleanName, err := linkdingCleanRequired(name, "name")
		if err != nil {
			return ErrorResult("Error creating Linkding bundle", err), nil
		}
		payload := map[string]any{}
		if cleanName, err = linkdingCleanText(cleanName, "title"); err != nil {
			return ErrorResult("Error creating Linkding bundle", err), nil
		}
		payload["name"] = cleanName
		for _, field := range []string{"search", "any_tags", "all_tags", "excluded_tags"} {
			value, err := StringArg(args, field, "")
			if err != nil {
				return ErrorResult("Error creating Linkding bundle", err), nil
			}
			if value == "" {
				continue
			}
			clean, err := linkdingCleanText(value, field)
			if err != nil {
				return ErrorResult("Error creating Linkding bundle", err), nil
			}
			payload[field] = clean
		}
		for _, field := range []string{"filter_unread", "filter_shared"} {
			value, err := BoolArg(args, field, false)
			if err != nil {
				return ErrorResult("Error creating Linkding bundle", err), nil
			}
			if value {
				payload[field] = true
			}
		}
		if order, present, err := IntArgPresent(args, "order"); err != nil {
			return ErrorResult("Error creating Linkding bundle", err), nil
		} else if present {
			clean, err := linkdingCleanInt(order, "order", 0, linkdingMaxOffset)
			if err != nil {
				return ErrorResult("Error creating Linkding bundle", err), nil
			}
			payload["order"] = clean
		}
		response, err := request(ctx, token, http.MethodPost, "/api/bundles/", nil, payload, true)
		if err != nil {
			return ErrorResult("Error creating Linkding bundle", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error creating Linkding bundle", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error creating Linkding bundle", err), nil
		}
		bundle, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error creating Linkding bundle", NewValueError("unexpected Linkding bundle response shape")), nil
		}
		return FormatJSON(map[string]any{"created": true, "bundle": linkdingBundleSummary(bundle)}, maxChars), nil
	}

	bundleUpdate := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		rawID, err := IntArg(args, "bundle_id", 0)
		if err != nil {
			return ErrorResult("Error updating Linkding bundle", err), nil
		}
		bundleID, err := linkdingCleanID(rawID, "bundle_id")
		if err != nil {
			return ErrorResult("Error updating Linkding bundle", err), nil
		}
		payload := map[string]any{}
		if name, present, err := StringArgPresent(args, "name"); err != nil {
			return ErrorResult("Error updating Linkding bundle", err), nil
		} else if present {
			clean, err := linkdingCleanRequired(name, "name")
			if err != nil {
				return ErrorResult("Error updating Linkding bundle", err), nil
			}
			if clean, err = linkdingCleanText(clean, "title"); err != nil {
				return ErrorResult("Error updating Linkding bundle", err), nil
			}
			payload["name"] = clean
		}
		for _, field := range []string{"search", "any_tags", "all_tags", "excluded_tags"} {
			value, present, err := StringArgPresent(args, field)
			if err != nil {
				return ErrorResult("Error updating Linkding bundle", err), nil
			}
			if !present {
				continue
			}
			clean, err := linkdingCleanText(value, field)
			if err != nil {
				return ErrorResult("Error updating Linkding bundle", err), nil
			}
			payload[field] = clean
		}
		for _, field := range []string{"filter_unread", "filter_shared"} {
			value, present, err := BoolArgPresent(args, field)
			if err != nil {
				return ErrorResult("Error updating Linkding bundle", err), nil
			}
			if present {
				payload[field] = value
			}
		}
		if order, present, err := IntArgPresent(args, "order"); err != nil {
			return ErrorResult("Error updating Linkding bundle", err), nil
		} else if present {
			clean, err := linkdingCleanInt(order, "order", 0, linkdingMaxOffset)
			if err != nil {
				return ErrorResult("Error updating Linkding bundle", err), nil
			}
			payload["order"] = clean
		}
		if len(payload) == 0 {
			return ErrorResult("Error updating Linkding bundle", NewValueError("Provide at least one field to update.")), nil
		}
		response, err := request(ctx, token, http.MethodPatch, "/api/bundles/"+url.PathEscape(strconv.Itoa(bundleID))+"/", nil, payload, true)
		if err != nil {
			return ErrorResult("Error updating Linkding bundle", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error updating Linkding bundle", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error updating Linkding bundle", err), nil
		}
		bundle, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error updating Linkding bundle", NewValueError("unexpected Linkding bundle response shape")), nil
		}
		return FormatJSON(map[string]any{"updated": true, "bundle": linkdingBundleSummary(bundle)}, maxChars), nil
	}

	bundleDelete := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		rawID, err := IntArg(args, "bundle_id", 0)
		if err != nil {
			return ErrorResult("Error deleting Linkding bundle", err), nil
		}
		bundleID, err := linkdingCleanID(rawID, "bundle_id")
		if err != nil {
			return ErrorResult("Error deleting Linkding bundle", err), nil
		}
		response, err := request(ctx, token, http.MethodDelete, "/api/bundles/"+url.PathEscape(strconv.Itoa(bundleID))+"/", nil, nil, true)
		if err != nil {
			return ErrorResult("Error deleting Linkding bundle", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error deleting Linkding bundle", err), nil
		}
		return FormatJSON(map[string]any{"deleted": true, "id": bundleID}, maxChars), nil
	}

	assetsList := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		rawID, err := IntArg(args, "bookmark_id", 0)
		if err != nil {
			return ErrorResult("Error listing Linkding bookmark assets", err), nil
		}
		bookmarkID, err := linkdingCleanID(rawID, "bookmark_id")
		if err != nil {
			return ErrorResult("Error listing Linkding bookmark assets", err), nil
		}
		limit, err := IntArg(args, "limit", 100)
		if err != nil {
			return ErrorResult("Error listing Linkding bookmark assets", err), nil
		}
		offset, err := IntArg(args, "offset", 0)
		if err != nil {
			return ErrorResult("Error listing Linkding bookmark assets", err), nil
		}
		pageLimit, err := linkdingCleanInt(limit, "limit", 1, linkdingMaxLimit)
		if err != nil {
			return ErrorResult("Error listing Linkding bookmark assets", err), nil
		}
		pageOffset, err := linkdingCleanInt(offset, "offset", 0, linkdingMaxOffset)
		if err != nil {
			return ErrorResult("Error listing Linkding bookmark assets", err), nil
		}
		params := url.Values{"limit": {strconv.Itoa(pageLimit)}}
		if pageOffset != 0 {
			params.Set("offset", strconv.Itoa(pageOffset))
		}
		path := "/api/bookmarks/" + url.PathEscape(strconv.Itoa(bookmarkID)) + "/assets/"
		response, err := request(ctx, token, http.MethodGet, path, params, nil, false)
		if err != nil {
			return ErrorResult("Error listing Linkding bookmark assets", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error listing Linkding bookmark assets", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error listing Linkding bookmark assets", err), nil
		}
		object, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error listing Linkding bookmark assets", NewValueError("unexpected Linkding assets response shape")), nil
		}
		results, ok := ArrayValue(object["results"])
		if !ok {
			return ErrorResult("Error listing Linkding bookmark assets", NewValueError("unexpected Linkding assets response shape")), nil
		}
		assets := make([]any, 0, len(results))
		for _, raw := range results {
			asset, ok := ObjectValue(raw)
			if !ok {
				continue
			}
			assets = append(assets, linkdingAssetSummary(asset))
		}
		total, hasMore, nextOffset := linkdingPagination(object, pageOffset, len(assets))
		return FormatJSON(map[string]any{
			"count":       len(assets),
			"total":       total,
			"has_more":    hasMore,
			"next_offset": nextOffset,
			"bookmark_id": bookmarkID,
			"assets":      assets,
		}, maxChars), nil
	}

	assetGet := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		bookmarkID, assetID, failure, ok := linkdingAssetIDs(args, "Error reading Linkding bookmark asset")
		if !ok {
			return failure, nil
		}
		path := "/api/bookmarks/" + url.PathEscape(strconv.Itoa(bookmarkID)) +
			"/assets/" + url.PathEscape(strconv.Itoa(assetID)) + "/"
		response, err := request(ctx, token, http.MethodGet, path, nil, nil, false)
		if err != nil {
			return ErrorResult("Error reading Linkding bookmark asset", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error reading Linkding bookmark asset", err), nil
		}
		body, err := response.JSON()
		if err != nil {
			return ErrorResult("Error reading Linkding bookmark asset", err), nil
		}
		asset, ok := ObjectValue(body)
		if !ok {
			return ErrorResult("Error reading Linkding bookmark asset", NewValueError("unexpected Linkding asset response shape")), nil
		}
		return FormatJSON(map[string]any{"asset": linkdingAssetSummary(asset)}, maxChars), nil
	}

	assetDelete := func(ctx context.Context, args map[string]any) (any, error) {
		token, err := tokenFor(ctx)
		if err != nil {
			return nil, err
		}
		bookmarkID, assetID, failure, ok := linkdingAssetIDs(args, "Error deleting Linkding bookmark asset")
		if !ok {
			return failure, nil
		}
		path := "/api/bookmarks/" + url.PathEscape(strconv.Itoa(bookmarkID)) +
			"/assets/" + url.PathEscape(strconv.Itoa(assetID)) + "/"
		response, err := request(ctx, token, http.MethodDelete, path, nil, nil, true)
		if err != nil {
			return ErrorResult("Error deleting Linkding bookmark asset", err), nil
		}
		if err := response.EnsureSuccess(); err != nil {
			return ErrorResult("Error deleting Linkding bookmark asset", err), nil
		}
		return FormatJSON(map[string]any{"deleted": true, "id": assetID, "bookmark_id": bookmarkID}, maxChars), nil
	}

	transferInfo := func(_ context.Context, _ map[string]any) (any, error) {
		return BuildTransferInfoJSON(TransferInfo{
			Service:       "linkding",
			Kind:          "asset",
			Domain:        "knowledge",
			Params:        map[string]string{"bookmark_id": "required ID of the bookmark the asset belongs to", "asset_id": "required asset ID for downloads (see linkding_bookmark_assets_list)"},
			Upload:        true,
			Download:      true,
			MaxUploadSize: TransferMaxBytes(cfg, "linkding", 512*1024*1024),
		}), nil
	}

	const (
		readAnnotation   = true
		openWorld        = true
		destructiveWrite = true
	)
	tools := []catalog.ToolDef{
		Tool("linkding_bookmarks_search", "Search the logged-in user's bookmarks; an empty query lists bookmarks, archived=true lists the archive (read-only).",
			readAnnotation, false, true, openWorld,
			SchemaObject(nil, map[string]any{
				"query":       PropStringDefault("Search text.", ""),
				"tag":         PropStringDefault("Tag filter without the leading #.", ""),
				"unread_only": PropBoolDefault("Only unread bookmarks.", false),
				"limit":       PropIntDefault("Page size (1..100).", 15),
				"offset":      PropIntDefault("Pagination offset.", 0),
				"archived":    PropBoolDefault("List the archive instead of active bookmarks.", false),
			}), bookmarksSearch),
		Tool("linkding_tags_list", "List the logged-in user's Linkding tags with offset/limit paging (read-only).",
			readAnnotation, false, true, openWorld,
			SchemaObject(nil, map[string]any{
				"limit":  PropIntDefault("Page size (1..100).", 100),
				"offset": PropIntDefault("Pagination offset.", 0),
			}), tagsList),
		Tool("linkding_bookmark_get", "Read one of the logged-in user's Linkding bookmarks (read-only).",
			readAnnotation, false, true, openWorld,
			SchemaObject([]string{"bookmark_id"}, map[string]any{
				"bookmark_id": PropInt("Positive bookmark ID."),
			}), bookmarkGet),
		Tool("linkding_bookmark_create", "Save a bookmark; an existing URL is updated by Linkding. Empty title/description may be scraped.",
			false, true, false, openWorld,
			SchemaObject([]string{"url"}, map[string]any{
				"url":         PropString("http:// or https:// URL to save."),
				"title":       PropStringDefault("Optional title.", ""),
				"description": PropStringDefault("Optional description.", ""),
				"notes":       PropStringDefault("Optional private notes.", ""),
				"tags":        PropStringArrayNull("Optional tag names."),
				"unread":      PropBoolDefault("Mark unread.", false),
				"shared":      PropBoolDefault("Share the bookmark.", false),
				"is_archived": PropBoolDefault("Store in the archive.", false),
			}), bookmarkCreate),
		Tool("linkding_bookmark_update", `Patch a Linkding bookmark; omitted fields are unchanged, "" and [] clear fields/tags.`,
			false, destructiveWrite, true, openWorld,
			SchemaObject([]string{"bookmark_id"}, map[string]any{
				"bookmark_id": PropInt("Positive bookmark ID."),
				"url":         PropStringNull("Replacement URL."),
				"title":       PropStringNull("Replacement title."),
				"description": PropStringNull("Replacement description."),
				"notes":       PropStringNull("Replacement notes."),
				"tags":        PropStringArrayNull("Replacement tag names; [] clears tags."),
				"unread":      PropBoolNull("Replacement unread flag."),
				"shared":      PropBoolNull("Replacement shared flag."),
				"is_archived": PropBoolNull("Replacement archived flag."),
			}), bookmarkUpdate),
		Tool("linkding_bookmark_delete", "Delete one of the logged-in user's Linkding bookmarks (destructive).",
			false, destructiveWrite, true, openWorld,
			SchemaObject([]string{"bookmark_id"}, map[string]any{
				"bookmark_id": PropInt("Positive bookmark ID."),
			}), bookmarkDelete),
		Tool("linkding_bundles_list", "List the logged-in user's Linkding bundles (saved searches) with offset/limit paging (read-only).",
			readAnnotation, false, true, openWorld,
			SchemaObject(nil, map[string]any{
				"limit":  PropIntDefault("Page size (1..100).", 100),
				"offset": PropIntDefault("Pagination offset.", 0),
			}), bundlesList),
		Tool("linkding_bundle_get", "Read one of the logged-in user's Linkding bundles (saved searches) (read-only).",
			readAnnotation, false, true, openWorld,
			SchemaObject([]string{"bundle_id"}, map[string]any{
				"bundle_id": PropInt("Positive bundle ID."),
			}), bundleGet),
		Tool("linkding_bundle_create", "Create a Linkding bundle: a named saved search over tags and filters.",
			false, true, false, openWorld,
			SchemaObject([]string{"name"}, map[string]any{
				"name":          PropString("Bundle name (required, at most 512 characters)."),
				"search":        PropStringDefault("Optional search text.", ""),
				"any_tags":      PropStringDefault("Optional any-of tags filter.", ""),
				"all_tags":      PropStringDefault("Optional all-of tags filter.", ""),
				"excluded_tags": PropStringDefault("Optional excluded tags filter.", ""),
				"filter_unread": PropBoolDefault("Only unread bookmarks.", false),
				"filter_shared": PropBoolDefault("Only shared bookmarks.", false),
				"order":         PropIntNull("Optional sort order."),
			}), bundleCreate),
		Tool("linkding_bundle_update", `Patch a Linkding bundle; omitted fields are unchanged, "" clears a filter field.`,
			false, destructiveWrite, true, openWorld,
			SchemaObject([]string{"bundle_id"}, map[string]any{
				"bundle_id":     PropInt("Positive bundle ID."),
				"name":          PropStringNull("Replacement name."),
				"search":        PropStringNull("Replacement search text."),
				"any_tags":      PropStringNull("Replacement any-of tags filter."),
				"all_tags":      PropStringNull("Replacement all-of tags filter."),
				"excluded_tags": PropStringNull("Replacement excluded tags filter."),
				"filter_unread": PropBoolNull("Replacement unread filter."),
				"filter_shared": PropBoolNull("Replacement shared filter."),
				"order":         PropIntNull("Replacement sort order."),
			}), bundleUpdate),
		Tool("linkding_bundle_delete", "Delete one of the logged-in user's Linkding bundles; bookmarks are unaffected (destructive).",
			false, destructiveWrite, true, openWorld,
			SchemaObject([]string{"bundle_id"}, map[string]any{
				"bundle_id": PropInt("Positive bundle ID."),
			}), bundleDelete),
		Tool("linkding_bookmark_assets_list", "List a Linkding bookmark's assets (HTML snapshots, uploads) with offset/limit paging (read-only).",
			readAnnotation, false, true, openWorld,
			SchemaObject([]string{"bookmark_id"}, map[string]any{
				"bookmark_id": PropInt("Positive bookmark ID."),
				"limit":       PropIntDefault("Page size (1..100).", 100),
				"offset":      PropIntDefault("Pagination offset.", 0),
			}), assetsList),
		Tool("linkding_bookmark_asset_get", "Read one Linkding bookmark asset's metadata; download the file via linkding_asset_transfer_info_get (read-only).",
			readAnnotation, false, true, openWorld,
			SchemaObject([]string{"bookmark_id", "asset_id"}, map[string]any{
				"bookmark_id": PropInt("Positive bookmark ID."),
				"asset_id":    PropInt("Positive asset ID."),
			}), assetGet),
		Tool("linkding_bookmark_asset_delete", "Delete one Linkding bookmark asset file (destructive); the bookmark itself is kept.",
			false, destructiveWrite, true, openWorld,
			SchemaObject([]string{"bookmark_id", "asset_id"}, map[string]any{
				"bookmark_id": PropInt("Positive bookmark ID."),
				"asset_id":    PropInt("Positive asset ID."),
			}), assetDelete),
		Tool("linkding_asset_transfer_info_get", "Get the authenticated raw upload and download endpoints for Linkding bookmark assets; bytes never pass through model messages.",
			true, false, true, openWorld,
			SchemaObject(nil, map[string]any{}), transferInfo),
	}
	return AppendTools(cat, tools...)
}

var _ ServiceRegistrar = RegisterLinkding

func linkdingNotConfigured(email string) error {
	return &reqctx.PermissionDeniedError{Detail: fmt.Sprintf("Linkding is not configured for user %s.", email)}
}

func linkdingCleanID(value int, label string) (int, error) {
	if value <= 0 {
		return 0, NewValueError("%s must be a positive integer.", label)
	}
	return value, nil
}

func linkdingCleanURL(value string) (string, error) {
	cleaned := strings.TrimSpace(value)
	if cleaned == "" {
		return "", NewValueError("url is required.")
	}
	if RuneLen(cleaned) > linkdingMaxURL {
		return "", NewValueError("url exceeds %d characters.", linkdingMaxURL)
	}
	lower := strings.ToLower(cleaned)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return "", NewValueError("url must start with http:// or https://.")
	}
	return cleaned, nil
}

func linkdingCleanText(value, label string) (string, error) {
	limit := linkdingMaxText
	if label == "title" {
		limit = linkdingMaxTitle
	}
	if RuneLen(value) > limit {
		return "", NewValueError("%s exceeds %d characters.", label, limit)
	}
	return value, nil
}

func linkdingCleanRequired(value, label string) (string, error) {
	cleaned := strings.TrimSpace(value)
	if cleaned == "" {
		return "", NewValueError("%s is required.", label)
	}
	return cleaned, nil
}

func linkdingCleanTags(tags []string) ([]string, error) {
	if len(tags) > linkdingMaxTags {
		return nil, NewValueError("At most %d tags are allowed.", linkdingMaxTags)
	}
	cleaned := make([]string, 0, len(tags))
	for _, raw := range tags {
		name := strings.ReplaceAll(strings.TrimLeft(strings.TrimSpace(raw), "#"), " ", "-")
		if name == "" {
			continue
		}
		if RuneLen(name) > linkdingMaxTagLen {
			return nil, NewValueError("Tag names must be 1-%d characters.", linkdingMaxTagLen)
		}
		duplicate := false
		for _, existing := range cleaned {
			if existing == name {
				duplicate = true
				break
			}
		}
		if !duplicate {
			cleaned = append(cleaned, name)
		}
	}
	return cleaned, nil
}

func linkdingCleanInt(value int, label string, minimum, maximum int) (int, error) {
	if value < minimum || value > maximum {
		return 0, NewValueError("%s must be between %d and %d.", label, minimum, maximum)
	}
	return value, nil
}

func linkdingPagination(body map[string]any, offset, returned int) (any, any, any) {
	var total any
	var totalValue int64
	if parsed, ok := IntegralValue(body["count"]); ok {
		total = parsed
		totalValue = parsed
	}
	var hasMore any
	if next, exists := body["next"]; exists {
		hasMore = Truthy(next)
	} else if total != nil {
		hasMore = int64(offset+returned) < totalValue
	}
	var nextOffset any
	if more, ok := hasMore.(bool); ok && more {
		next := int64(offset + returned)
		if nextURL, ok := ValueString(body["next"]); ok && nextURL != "" {
			if parsed, err := url.Parse(nextURL); err == nil {
				if values := parsed.Query()["offset"]; len(values) > 0 {
					if parsedOffset, err := strconv.Atoi(values[0]); err == nil {
						next = int64(parsedOffset)
					}
				}
			}
		}
		nextOffset = next
	}
	return total, hasMore, nextOffset
}

func linkdingBookmarkSummary(bookmark map[string]any) map[string]any {
	tags, exists := bookmark["tag_names"]
	if !exists {
		tags = []any{}
	}
	return map[string]any{
		"id":            bookmark["id"],
		"url":           bookmark["url"],
		"title":         FirstTruthy(bookmark["title"], bookmark["website_title"]),
		"description":   FirstTruthy(bookmark["description"], bookmark["website_description"]),
		"notes":         bookmark["notes"],
		"tags":          tags,
		"unread":        bookmark["unread"],
		"is_archived":   bookmark["is_archived"],
		"shared":        bookmark["shared"],
		"date_modified": bookmark["date_modified"],
	}
}

func linkdingBundleSummary(bundle map[string]any) map[string]any {
	return map[string]any{
		"id":            bundle["id"],
		"name":          bundle["name"],
		"search":        bundle["search"],
		"any_tags":      bundle["any_tags"],
		"all_tags":      bundle["all_tags"],
		"excluded_tags": bundle["excluded_tags"],
		"filter_unread": bundle["filter_unread"],
		"filter_shared": bundle["filter_shared"],
		"order":         bundle["order"],
		"date_created":  bundle["date_created"],
		"date_modified": bundle["date_modified"],
	}
}

func linkdingAssetSummary(asset map[string]any) map[string]any {
	return map[string]any{
		"id":           asset["id"],
		"bookmark":     asset["bookmark"],
		"date_created": asset["date_created"],
		"file_size":    asset["file_size"],
		"asset_type":   asset["asset_type"],
		"content_type": asset["content_type"],
		"display_name": asset["display_name"],
		"status":       asset["status"],
	}
}

func linkdingAssetIDs(args map[string]any, prefix string) (int, int, string, bool) {
	rawBookmark, err := IntArg(args, "bookmark_id", 0)
	if err != nil {
		return 0, 0, ErrorResult(prefix, err), false
	}
	bookmarkID, err := linkdingCleanID(rawBookmark, "bookmark_id")
	if err != nil {
		return 0, 0, ErrorResult(prefix, err), false
	}
	rawAsset, err := IntArg(args, "asset_id", 0)
	if err != nil {
		return 0, 0, ErrorResult(prefix, err), false
	}
	assetID, err := linkdingCleanID(rawAsset, "asset_id")
	if err != nil {
		return 0, 0, ErrorResult(prefix, err), false
	}
	return bookmarkID, assetID, "", true
}
