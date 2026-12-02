package services

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/limits"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
	"github.com/ilnmors/ilnmors-mcp/internal/transfers"
)

var _ ServiceRegistrar = RegisterMastodon
var mastodonTags = regexp.MustCompile(`<[^>]+>`)

func mastodonStripHTML(s any) string {
	v, _ := s.(string)
	return strings.Join(strings.Fields(html.UnescapeString(mastodonTags.ReplaceAllString(v, " "))), " ")
}
func mastodonObject(v any) map[string]any {
	m, _ := ObjectValue(v)
	if m == nil {
		return map[string]any{}
	}
	return m
}
func mastodonArray(v any) []any { a, _ := ArrayValue(v); return a }
func mastodonSummary(v any) map[string]any {
	m := mastodonObject(v)
	out := map[string]any{}
	for _, k := range []string{"id", "created_at", "edited_at", "visibility", "spoiler_text", "url", "favourited", "bookmarked"} {
		out[k] = m[k]
	}
	out["account"] = mastodonObject(m["account"])["acct"]
	out["content"] = mastodonStripHTML(m["content"])
	out["media_count"] = len(mastodonArray(m["media_attachments"]))
	return out
}
func mastodonAccount(v any) map[string]any {
	m := mastodonObject(v)
	out := map[string]any{}
	for _, k := range []string{"id", "acct", "display_name", "url", "locked", "bot", "created_at", "followers_count", "following_count", "statuses_count"} {
		out[k] = m[k]
	}
	out["note"] = mastodonStripHTML(m["note"])
	return out
}
func mastodonNotification(v any) map[string]any {
	m := mastodonObject(v)
	out := map[string]any{"id": m["id"], "type": m["type"], "created_at": m["created_at"], "account": mastodonObject(m["account"])["acct"]}
	if s, ok := ObjectValue(m["status"]); ok {
		out["status_id"] = s["id"]
		out["status_content"] = mastodonStripHTML(s["content"])
	}
	return out
}
func mastodonID(s, field string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", NewValueError("%s is required", field)
	}
	if RuneLen(s) > 128 {
		return "", NewValueError("%s is too long", field)
	}
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20"), nil
}
func mastodonIDs(s, field string) ([]string, error) {
	out := []string{}
	for _, v := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' }) {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil, NewValueError("%s is required", field)
	}
	if len(out) > 30 {
		return nil, NewValueError("%s accepts at most 30 items", field)
	}
	for _, v := range out {
		if RuneLen(v) > 128 {
			return nil, NewValueError("each %s entry is too long", field)
		}
	}
	return out, nil
}
func mastodonPrefix(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}
func mastodonBodyMessage(r *HTTPResponse) string {
	v, e := r.JSON()
	if e != nil {
		return mastodonPrefix(strings.TrimSpace(string(r.Body)), 300)
	}
	m := mastodonObject(v)
	d := FirstTruthy(m["error"], m["message"])
	if Truthy(d) {
		return mastodonPrefix(PyString(d), 300)
	}
	return ""
}
func mastodonWriteError(r *HTTPResponse) error {
	n := r.StatusCode
	if n >= 300 && n < 400 {
		return &RuntimeError{Message: fmt.Sprintf("HTTP %d redirect refused", n)}
	}
	d := mastodonBodyMessage(r)
	if n == 409 || n == 412 {
		if d == "" {
			d = "conflict"
		}
		return &RuntimeError{Message: fmt.Sprintf("HTTP %d conflict: %s", n, d)}
	}
	if n >= 400 {
		if d != "" {
			return &RuntimeError{Message: fmt.Sprintf("HTTP %d: %s", n, d)}
		}
		return &RuntimeError{Message: fmt.Sprintf("HTTP %d", n)}
	}
	return nil
}
func mastodonCursors(h http.Header) map[string]any {
	out := map[string]any{"next_max_id": nil, "prev_min_id": nil}
	for _, part := range strings.Split(h.Get("Link"), ",") {
		a := strings.Index(part, "<")
		b := strings.Index(part, ">")
		if a < 0 || b < a {
			continue
		}
		u, e := url.Parse(part[a+1 : b])
		if e != nil {
			continue
		}
		for _, x := range []struct{ rel, param, key string }{{"next", "max_id", "next_max_id"}, {"prev", "min_id", "prev_min_id"}} {
			if strings.Contains(part[b+1:], `rel="`+x.rel+`"`) || strings.Contains(part[b+1:], "rel="+x.rel) {
				if v := u.Query().Get(x.param); v != "" {
					out[x.key] = v
				}
			}
		}
	}
	return out
}

type mastodonAdapter struct {
	cfg    *config.AppConfig
	store  store.CredentialStore
	client *http.Client
	base   string
}

func (m mastodonAdapter) request(ctx context.Context, token, method, path string, q url.Values, form url.Values, headers http.Header, noRedirect bool) (*HTTPResponse, error) {
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Authorization", "Bearer "+token)
	headers.Set("Accept", "application/json")
	if form == nil {
		return DoRequest(ctx, m.cfg, m.client, RequestOptions{Method: method, BaseURL: m.base, Path: path, Query: q, Headers: headers, NoRedirect: noRedirect})
	}
	headers.Set("Content-Type", "application/x-www-form-urlencoded")
	return m.raw(ctx, method, path, strings.NewReader(form.Encode()), headers, noRedirect)
}
func (m mastodonAdapter) raw(ctx context.Context, method, path string, body io.Reader, headers http.Header, noRedirect bool) (*HTTPResponse, error) {
	req, e := http.NewRequestWithContext(ctx, method, m.base+path, body)
	if e != nil {
		return nil, e
	}
	req.Header = headers
	cl, e := clientFor(m.cfg, m.client, ClientOptions{NoRedirect: noRedirect})
	if e != nil {
		return nil, e
	}
	r, e := cl.Do(req)
	if e != nil {
		var netErr net.Error
		if errors.Is(e, context.DeadlineExceeded) || (errors.As(e, &netErr) && netErr.Timeout()) {
			return nil, &TimeoutError{Err: e}
		}
		return nil, e
	}
	defer r.Body.Close()
	b, e := io.ReadAll(r.Body)
	if e != nil {
		return nil, e
	}
	return &HTTPResponse{StatusCode: r.StatusCode, Header: r.Header.Clone(), Body: b, URL: req.URL.String()}, nil
}

// RegisterMastodon appends the per-user home-domain Mastodon tools.
func RegisterMastodon(cat *catalog.Catalog, cfg *config.AppConfig, credStore store.CredentialStore, httpClient *http.Client) *catalog.Catalog {
	RegisterCredentialSpec("mastodon", "Mastodon", "token")
	if ServiceBaseURL(cfg, "mastodon") == "" || !HasAnyUserFor(cfg, credStore, "mastodon", "token") {
		return cat
	}
	adapter := mastodonAdapter{cfg, credStore, httpClient, ServiceBaseURL(cfg, "mastodon")}
	tools := []catalog.ToolDef{}
	tools = append(tools, Tool("mastodon_search", "Search Mastodon statuses visible to the logged-in user (read-only).", true, false, true, true, json.RawMessage(`{"type": "object", "properties": {"query": {"type": "string"}, "limit": {"type": "integer", "default": 10}}, "required": ["query"]}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_search", args)
	}))
	tools = append(tools, Tool("mastodon_bookmarks_list", "Read bookmarks with opaque Link-header cursors; IDs may differ from status IDs.", true, false, true, true, json.RawMessage(`{"type": "object", "properties": {"limit": {"type": "integer", "default": 15}, "max_id": {"type": "string", "default": ""}, "since_id": {"type": "string", "default": ""}, "min_id": {"type": "string", "default": ""}}}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_bookmarks_list", args)
	}))
	tools = append(tools, Tool("mastodon_home_statuses_list", "Read the logged-in user's home timeline with older/newer pagination cursors.", true, false, true, true, json.RawMessage(`{"type": "object", "properties": {"limit": {"type": "integer", "default": 20}, "max_id": {"type": "string", "default": ""}, "since_id": {"type": "string", "default": ""}, "min_id": {"type": "string", "default": ""}}}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_home_statuses_list", args)
	}))
	tools = append(tools, Tool("mastodon_local_statuses_list", "Read public statuses from this instance only, using pagination cursors.", true, false, true, true, json.RawMessage(`{"type": "object", "properties": {"limit": {"type": "integer", "default": 20}, "max_id": {"type": "string", "default": ""}, "since_id": {"type": "string", "default": ""}, "min_id": {"type": "string", "default": ""}}}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_local_statuses_list", args)
	}))
	tools = append(tools, Tool("mastodon_public_statuses_list", "Read the public timeline visible to the user with pagination cursors.", true, false, true, true, json.RawMessage(`{"type": "object", "properties": {"limit": {"type": "integer", "default": 20}, "max_id": {"type": "string", "default": ""}, "since_id": {"type": "string", "default": ""}, "min_id": {"type": "string", "default": ""}}}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_public_statuses_list", args)
	}))
	tools = append(tools, Tool("mastodon_status_get", "Get one Mastodon status visible to the logged-in user (read-only).", true, false, true, false, json.RawMessage(`{"type": "object", "properties": {"status_id": {"type": "string"}}, "required": ["status_id"]}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_status_get", args)
	}))
	tools = append(tools, Tool("mastodon_status_create", "Publish a Mastodon status as the logged-in user, optionally with media IDs (from the media upload) or a poll (write).", false, false, false, true, json.RawMessage(`{"type": "object", "properties": {"status": {"type": "string", "default": ""}, "visibility": {"type": "string", "default": ""}, "spoiler_text": {"type": "string", "default": ""}, "sensitive": {"type": "boolean", "default": false}, "idempotency_key": {"type": "string", "default": ""}, "in_reply_to_id": {"type": "string", "default": ""}, "language": {"type": "string", "default": ""}, "media_ids": {"type": "string", "default": ""}, "poll_options": {"type": "string", "default": ""}, "poll_expires_in": {"type": "integer", "default": 86400}, "poll_multiple": {"type": "boolean", "default": false}, "poll_hide_totals": {"type": "boolean", "default": false}, "media_attributes": {"type": "array", "items": {"type": "object", "properties": {"id": {"type": "string"}, "description": {"type": "string"}, "focus": {"type": "string"}}, "required": ["id"]}}}}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_status_create", args)
	}))
	tools = append(tools, Tool("mastodon_status_update", "Edit a Mastodon status owned by the logged-in user, optionally replacing its media or poll (write).", false, true, true, true, json.RawMessage(`{"type": "object", "properties": {"status_id": {"type": "string"}, "status": {"type": "string", "default": ""}, "spoiler_text": {"type": ["string", "null"], "default": null}, "sensitive": {"type": ["boolean", "null"], "default": null}, "language": {"type": ["string", "null"], "default": null}, "media_ids": {"type": "string", "default": ""}, "poll_options": {"type": "string", "default": ""}, "poll_expires_in": {"type": "integer", "default": 86400}, "poll_multiple": {"type": "boolean", "default": false}, "poll_hide_totals": {"type": "boolean", "default": false}}, "required": ["status_id"]}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_status_update", args)
	}))
	tools = append(tools, Tool("mastodon_status_delete", "Delete a Mastodon status owned by the logged-in user (write).", false, true, true, true, json.RawMessage(`{"type": "object", "properties": {"status_id": {"type": "string"}}, "required": ["status_id"]}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_status_delete", args)
	}))
	tools = append(tools, Tool("mastodon_status_bookmark", "Bookmark or unbookmark a Mastodon status for the logged-in user (write).", false, false, true, true, json.RawMessage(`{"type": "object", "properties": {"status_id": {"type": "string"}, "bookmarked": {"type": "boolean", "default": true}}, "required": ["status_id"]}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_status_bookmark", args)
	}))
	tools = append(tools, Tool("mastodon_status_favourite", "Favourite or unfavourite a Mastodon status for the logged-in user (write).", false, false, true, true, json.RawMessage(`{"type": "object", "properties": {"status_id": {"type": "string"}, "favourited": {"type": "boolean", "default": true}}, "required": ["status_id"]}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_status_favourite", args)
	}))
	tools = append(tools, Tool("mastodon_notifications_list", "Read the logged-in user's Mastodon notifications with Link-header cursors and type filters (read-only).", true, false, true, true, json.RawMessage(`{"type": "object", "properties": {"limit": {"type": "integer", "default": 40}, "max_id": {"type": "string", "default": ""}, "since_id": {"type": "string", "default": ""}, "min_id": {"type": "string", "default": ""}, "types": {"type": "string", "default": ""}, "exclude_types": {"type": "string", "default": ""}, "account_id": {"type": "string", "default": ""}}}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_notifications_list", args)
	}))
	tools = append(tools, Tool("mastodon_notification_dismiss", "Dismiss (remove) a single Mastodon notification for the logged-in user (write).", false, false, true, true, json.RawMessage(`{"type": "object", "properties": {"notification_id": {"type": "string"}}, "required": ["notification_id"]}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_notification_dismiss", args)
	}))
	tools = append(tools, Tool("mastodon_status_context_get", "Read a Mastodon status's thread ancestors and descendants, bounded per side (read-only).", true, false, true, true, json.RawMessage(`{"type": "object", "properties": {"status_id": {"type": "string"}, "limit": {"type": "integer", "default": 20}}, "required": ["status_id"]}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_status_context_get", args)
	}))
	tools = append(tools, Tool("mastodon_account_get", "Look up one Mastodon account by username or user@domain address (read-only).", true, false, true, true, json.RawMessage(`{"type": "object", "properties": {"acct": {"type": "string"}}, "required": ["acct"]}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_account_get", args)
	}))
	tools = append(tools, Tool("mastodon_accounts_search", "Search Mastodon accounts by username or display name, with offset paging (read-only).", true, false, true, true, json.RawMessage(`{"type": "object", "properties": {"query": {"type": "string"}, "limit": {"type": "integer", "default": 20}, "offset": {"type": "integer", "default": 0}, "resolve": {"type": "boolean", "default": false}, "following": {"type": "boolean", "default": false}}, "required": ["query"]}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_accounts_search", args)
	}))
	tools = append(tools, Tool("mastodon_account_statuses_list", "Read one Mastodon account's statuses with cursor paging and filters (read-only).", true, false, true, true, json.RawMessage(`{"type": "object", "properties": {"account_id": {"type": "string"}, "limit": {"type": "integer", "default": 20}, "max_id": {"type": "string", "default": ""}, "since_id": {"type": "string", "default": ""}, "min_id": {"type": "string", "default": ""}, "only_media": {"type": "boolean", "default": false}, "exclude_replies": {"type": "boolean", "default": false}, "exclude_reblogs": {"type": "boolean", "default": false}, "pinned": {"type": "boolean", "default": false}, "tagged": {"type": "string", "default": ""}}, "required": ["account_id"]}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_account_statuses_list", args)
	}))
	tools = append(tools, Tool("mastodon_account_follow", "Follow a Mastodon account as the logged-in user (write).", false, false, true, true, json.RawMessage(`{"type": "object", "properties": {"account_id": {"type": "string"}}, "required": ["account_id"]}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_account_follow", args)
	}))
	tools = append(tools, Tool("mastodon_account_unfollow", "Unfollow a Mastodon account as the logged-in user (write).", false, false, true, true, json.RawMessage(`{"type": "object", "properties": {"account_id": {"type": "string"}}, "required": ["account_id"]}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_account_unfollow", args)
	}))
	tools = append(tools, Tool("mastodon_relationships_list", "Check the logged-in user's relationships with the given Mastodon account IDs, comma-separated (read-only).", true, false, true, true, json.RawMessage(`{"type": "object", "properties": {"account_ids": {"type": "string"}}, "required": ["account_ids"]}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_relationships_list", args)
	}))
	tools = append(tools, Tool("mastodon_media_transfer_info_get", "Get the authenticated raw upload endpoint and params for Mastodon media attachments; file bytes never pass through model messages.", true, false, true, true, json.RawMessage(`{"type": "object", "properties": {}}`), func(ctx context.Context, args map[string]any) (any, error) {
		return adapter.call(ctx, "mastodon_media_transfer_info_get", args)
	}))
	return AppendTools(cat, tools...)
}

func (m mastodonAdapter) call(ctx context.Context, name string, a map[string]any) (any, error) {
	if name == "mastodon_media_transfer_info_get" {
		return BuildTransferInfoJSON(TransferInfo{Service: "mastodon", Kind: "media", Domain: "home", Upload: true, MaxUploadSize: TransferMaxBytes(m.cfg, "mastodon", 100*1024*1024), Params: map[string]string{"description": "optional plain-text accessibility description of the media", "focus": "optional focal point, two comma-separated numbers in -1.0..1.0, e.g. 0.5,-0.3"}}), nil
	}
	creds, err := ResolveUserCreds(ctx, m.cfg, m.store, "mastodon")
	if err != nil {
		return nil, err
	}
	token := creds["token"]
	var argErr error
	s := func(k string) string {
		v, e := StringArg(a, k, "")
		if e != nil {
			argErr = e
		}
		return v
	}
	i := func(k string, d int) int {
		v, e := IntArg(a, k, d)
		if e != nil {
			argErr = e
		}
		return v
	}
	b := func(k string, d bool) bool {
		v, e := BoolArg(a, k, d)
		if e != nil {
			argErr = e
		}
		return v
	}
	fail := func(prefix string, e error) (any, error) { return prefix + ": " + e.Error(), nil }
	upstream := func(prefix string, e error) (any, error) { return prefix + ": " + limits.SanitizeError(e, token), nil }
	finish := func(v any) (any, error) { return FormatJSON(v, MaxChars(m.cfg)), nil }
	get := func(prefix, path string, q url.Values, noRedirect bool) (*HTTPResponse, any, error) {
		r, e := m.request(ctx, token, "GET", path, q, nil, nil, noRedirect)
		if e != nil {
			return nil, nil, e
		}
		if e = r.EnsureSuccess(); e != nil {
			return nil, nil, e
		}
		v, e := r.JSON()
		return r, v, e
	}
	prefix := ""
	path := ""
	key := "statuses"
	q := url.Values{}
	switch name {
	case "mastodon_search":
		prefix = "Error searching Mastodon"
		query := s("query")
		q.Set("q", query)
		q.Set("type", "statuses")
		q.Set("limit", strconv.Itoa(max(1, min(i("limit", 10), 20))))
		if argErr != nil {
			return fail(prefix, argErr)
		}
		_, v, e := get(prefix, "/api/v2/search", q, false)
		if e != nil {
			return upstream(prefix, e)
		}
		out := []any{}
		for _, item := range mastodonArray(mastodonObject(v)["statuses"]) {
			sm := mastodonSummary(item)
			for _, k := range []string{"edited_at", "visibility", "spoiler_text", "favourited", "bookmarked", "media_count"} {
				delete(sm, k)
			}
			out = append(out, sm)
		}
		return finish(map[string]any{"query": query, "count": len(out), "statuses": out})
	case "mastodon_bookmarks_list", "mastodon_home_statuses_list", "mastodon_local_statuses_list", "mastodon_public_statuses_list", "mastodon_account_statuses_list", "mastodon_notifications_list":
		def := 20
		cap := 40
		switch name {
		case "mastodon_bookmarks_list":
			path = "/api/v1/bookmarks"
			key = "bookmarks"
			def = 15
		case "mastodon_home_statuses_list":
			path = "/api/v1/timelines/home"
		case "mastodon_local_statuses_list":
			path = "/api/v1/timelines/public"
			q.Set("local", "true")
		case "mastodon_public_statuses_list":
			path = "/api/v1/timelines/public"
		case "mastodon_notifications_list":
			path = "/api/v1/notifications"
			key = "notifications"
			def = 40
			cap = 80
		case "mastodon_account_statuses_list":
			aid, e := mastodonID(s("account_id"), "account_id")
			if e != nil {
				return fail("Error listing Mastodon account statuses", e)
			}
			path = "/api/v1/accounts/" + aid + "/statuses"
			for _, k := range []string{"only_media", "exclude_replies", "exclude_reblogs", "pinned"} {
				if b(k, false) {
					q.Set(k, "true")
				}
			}
			tag := strings.TrimLeft(strings.TrimSpace(s("tagged")), "#")
			if RuneLen(tag) > 128 {
				return "Error listing Mastodon account statuses: tagged must be at most 128 characters", nil
			}
			if tag != "" {
				q.Set("tagged", tag)
			}
		}
		prefix = "Error listing Mastodon " + key
		q.Set("limit", strconv.Itoa(max(1, min(i("limit", def), cap))))
		fields := []string{"max_id", "since_id", "min_id"}
		if key == "notifications" {
			fields = append(fields, "account_id")
		}
		for _, k := range fields {
			v := strings.TrimSpace(s(k))
			if RuneLen(v) > 128 {
				return upstream(prefix, NewValueError("%s must be at most 128 characters", k))
			}
			if v != "" {
				q.Set(k, v)
			}
		}
		if key == "notifications" {
			for _, k := range []string{"types", "exclude_types"} {
				for _, v := range strings.Split(s(k), ",") {
					v = strings.TrimSpace(v)
					if RuneLen(v) > 64 {
						return upstream(prefix, NewValueError("%s entries are too long", k))
					}
					if v != "" {
						q.Add(k+"[]", v)
					}
				}
			}
		}
		if argErr != nil {
			return fail(prefix, argErr)
		}
		r, v, e := get(prefix, path, q, true)
		if e != nil {
			return upstream(prefix, e)
		}
		out := []any{}
		for _, item := range mastodonArray(v) {
			if key == "notifications" {
				out = append(out, mastodonNotification(item))
			} else {
				out = append(out, mastodonSummary(item))
			}
		}
		result := mastodonCursors(r.Header)
		result["count"] = len(out)
		result[key] = out
		return finish(result)
	case "mastodon_status_get", "mastodon_status_context_get":
		prefix = "Error reading Mastodon status"
		if name == "mastodon_status_context_get" {
			prefix = "Error reading Mastodon thread"
		}
		sid, e := mastodonID(s("status_id"), "status_id")
		if e != nil {
			return fail(prefix, e)
		}
		path = "/api/v1/statuses/" + sid
		if name == "mastodon_status_context_get" {
			path += "/context"
		}
		n := max(1, min(i("limit", 20), 60))
		if argErr != nil {
			return fail(prefix, argErr)
		}
		_, v, e := get(prefix, path, nil, false)
		if e != nil {
			return upstream(prefix, e)
		}
		if name == "mastodon_status_get" {
			return finish(mastodonSummary(v))
		}
		out := map[string]any{}
		truncated := false
		for _, k := range []string{"ancestors", "descendants"} {
			items := mastodonArray(mastodonObject(v)[k])
			page := []any{}
			for _, item := range items[:min(n, len(items))] {
				page = append(page, mastodonSummary(item))
			}
			out[k] = page
			out[k+"_total"] = len(items)
			truncated = truncated || len(items) > n
		}
		out["truncated"] = truncated
		return finish(out)
	case "mastodon_account_get", "mastodon_accounts_search":
		prefix = "Error looking up Mastodon account"
		field := "acct"
		if name == "mastodon_accounts_search" {
			prefix = "Error searching Mastodon accounts"
			field = "query"
		}
		text := strings.TrimSpace(s(field))
		if field == "acct" {
			text = strings.TrimLeft(text, "@")
		}
		if text == "" {
			return fail(prefix, NewValueError("%s is required", field))
		}
		if RuneLen(text) > 512 {
			return fail(prefix, NewValueError("%s is too long", field))
		}
		if field == "acct" {
			q.Set("acct", text)
			_, v, e := get(prefix, "/api/v1/accounts/lookup", q, false)
			if e != nil {
				return upstream(prefix, e)
			}
			return finish(mastodonAccount(v))
		}
		size := max(1, min(i("limit", 20), 80))
		offset := max(0, min(i("offset", 0), 960))
		q.Set("q", text)
		q.Set("limit", strconv.Itoa(size+1))
		q.Set("offset", strconv.Itoa(offset))
		q.Set("resolve", strconv.FormatBool(b("resolve", false)))
		q.Set("following", strconv.FormatBool(b("following", false)))
		if argErr != nil {
			return fail(prefix, argErr)
		}
		_, v, e := get(prefix, "/api/v1/accounts/search", q, false)
		if e != nil {
			return upstream(prefix, e)
		}
		items := mastodonArray(v)
		page := []any{}
		for _, item := range items[:min(size, len(items))] {
			page = append(page, mastodonAccount(item))
		}
		more := len(items) > len(page)
		var next any
		if more {
			next = offset + len(page)
		}
		return finish(map[string]any{"query": text, "offset": offset, "count": len(page), "accounts": page, "has_more": more, "next_offset": next})
	case "mastodon_relationships_list":
		prefix = "Error reading Mastodon relationships"
		ids, e := mastodonIDs(s("account_ids"), "account_ids")
		if e != nil {
			return fail(prefix, e)
		}
		for _, id := range ids {
			q.Add("id[]", id)
		}
		_, v, e := get(prefix, "/api/v1/accounts/relationships", q, false)
		if e != nil {
			return upstream(prefix, e)
		}
		return finish(map[string]any{"count": len(mastodonArray(v)), "relationships": v})
	case "mastodon_status_create", "mastodon_status_update":
		return m.statusWrite(ctx, token, name, a)
	}
	method := "POST"
	result := map[string]any{}
	reaction := ""
	switch name {
	case "mastodon_status_delete":
		prefix = "Error deleting Mastodon status"
		sid, e := mastodonID(s("status_id"), "status_id")
		if e != nil {
			return fail(prefix, e)
		}
		path = "/api/v1/statuses/" + sid
		method = "DELETE"
		result = map[string]any{"id": strings.TrimSpace(s("status_id")), "deleted": true}
	case "mastodon_notification_dismiss":
		prefix = "Error dismissing Mastodon notification"
		id, e := mastodonID(s("notification_id"), "notification_id")
		if e != nil {
			return fail(prefix, e)
		}
		path = "/api/v1/notifications/" + id + "/dismiss"
		result = map[string]any{"id": strings.TrimSpace(s("notification_id")), "dismissed": true}
	case "mastodon_status_bookmark", "mastodon_status_favourite":
		reaction = "bookmark"
		flag := "bookmarked"
		if name == "mastodon_status_favourite" {
			reaction = "favourite"
			flag = "favourited"
		}
		prefix = "Error updating Mastodon " + reaction
		id, e := mastodonID(s("status_id"), "status_id")
		if e != nil {
			return fail(prefix, e)
		}
		action := reaction
		if !b(flag, true) {
			action = "un" + action
		}
		path = "/api/v1/statuses/" + id + "/" + action
		result["id"] = id
	case "mastodon_account_follow", "mastodon_account_unfollow":
		action := "follow"
		prefix = "Error following Mastodon account"
		if name == "mastodon_account_unfollow" {
			action = "unfollow"
			prefix = "Error unfollowing Mastodon account"
		}
		id, e := mastodonID(s("account_id"), "account_id")
		if e != nil {
			return fail(prefix, e)
		}
		path = "/api/v1/accounts/" + id + "/" + action
		prefix = "Error updating Mastodon follow"
		result["account_id"] = id
	default:
		return nil, NewValueError("unknown Mastodon tool")
	}
	if argErr != nil {
		return fail(prefix, argErr)
	}
	r, e := m.request(ctx, token, method, path, nil, nil, nil, true)
	if e == nil {
		e = mastodonWriteError(r)
	}
	if e != nil {
		return upstream(prefix, e)
	}
	if reaction != "" || strings.HasPrefix(name, "mastodon_account_") {
		v := any(map[string]any{})
		if len(r.Body) > 0 && r.StatusCode != 204 {
			v, e = r.JSON()
			if e != nil {
				return upstream(prefix, e)
			}
		}
		if reaction != "" {
			if obj, ok := ObjectValue(v); ok {
				if id, exists := obj["id"]; exists {
					result["id"] = id
				}
				result[reaction] = mastodonSummary(v)
			} else {
				result[reaction] = v
			}
		} else {
			result["relationship"] = v
		}
	}
	return finish(result)
}

func (m mastodonAdapter) statusWrite(ctx context.Context, token, name string, a map[string]any) (any, error) {
	update := name == "mastodon_status_update"
	prefix := "Error publishing Mastodon status"
	if update {
		prefix = "Error editing Mastodon status"
	}
	fail := func(e error) (any, error) { return prefix + ": " + e.Error(), nil }
	upstream := func(e error) (any, error) { return prefix + ": " + limits.SanitizeError(e, token), nil }
	var argErr error
	s := func(k string) string {
		v, e := StringArg(a, k, "")
		if e != nil {
			argErr = e
		}
		return v
	}
	b := func(k string, d bool) bool {
		v, e := BoolArg(a, k, d)
		if e != nil {
			argErr = e
		}
		return v
	}
	path := "/api/v1/statuses"
	rawID := ""
	if update {
		rawID = strings.TrimSpace(s("status_id"))
		id, e := mastodonID(rawID, "status_id")
		if e != nil {
			return fail(e)
		}
		path += "/" + id
	}
	text := strings.TrimSpace(s("status"))
	if RuneLen(text) > 10000 {
		return fail(NewValueError("status must be at most 10000 characters"))
	}
	visibility := strings.ToLower(strings.TrimSpace(s("visibility")))
	if !update && visibility != "" && visibility != "public" && visibility != "unlisted" && visibility != "private" && visibility != "direct" {
		return fail(NewValueError("visibility must be one of: public, unlisted, private, direct"))
	}
	spoiler := s("spoiler_text")
	if RuneLen(spoiler) > 1000 {
		return fail(NewValueError("spoiler_text must be at most 1000 characters"))
	}
	idem := s("idempotency_key")
	if !update && RuneLen(idem) > 255 {
		return fail(NewValueError("idempotency_key must be at most 255 characters"))
	}
	media := []string{}
	if raw := s("media_ids"); strings.TrimSpace(raw) != "" {
		var e error
		media, e = mastodonIDs(raw, "media_ids")
		if e != nil {
			return fail(e)
		}
	}
	poll := []string{}
	for _, v := range strings.FieldsFunc(s("poll_options"), func(r rune) bool { return r == ',' || r == '\n' }) {
		v = strings.TrimSpace(v)
		if v != "" {
			poll = append(poll, v)
		}
	}
	expires, e := IntArg(a, "poll_expires_in", 86400)
	if e != nil {
		return fail(e)
	}
	if len(media) > 0 && len(poll) > 0 {
		return fail(NewValueError("media_ids and poll_options cannot be combined (Mastodon allows only one)"))
	}
	if text == "" && len(media) == 0 {
		return fail(NewValueError("status is required unless media_ids are attached"))
	}
	if len(poll) > 0 {
		if len(poll) < 2 {
			return fail(NewValueError("poll_options needs at least 2 options"))
		}
		if len(poll) > 4 {
			return fail(NewValueError("poll_options accepts at most 4 options"))
		}
		seen := map[string]bool{}
		for _, v := range poll {
			if seen[v] {
				return fail(NewValueError("poll_options must be distinct"))
			}
			seen[v] = true
		}
		if expires < 300 || expires > 2592000 {
			return fail(NewValueError("poll_expires_in must be between 300 and 2592000 seconds"))
		}
	}
	form := url.Values{}
	if text != "" {
		form.Set("status", text)
	}
	if !update && visibility != "" {
		form.Set("visibility", visibility)
	}
	for _, v := range media {
		form.Add("media_ids[]", v)
	}
	for _, v := range poll {
		form.Add("poll[options][]", v)
	}
	if len(poll) > 0 {
		form.Set("poll[expires_in]", strconv.Itoa(expires))
		if b("poll_multiple", false) {
			form.Set("poll[multiple]", "true")
		}
		if b("poll_hide_totals", false) {
			form.Set("poll[hide_totals]", "true")
		}
	}
	if _, present := ArgPresent(a, "spoiler_text"); update && present || !update && spoiler != "" {
		form.Set("spoiler_text", spoiler)
	}
	sensitive, present, e := BoolArgPresent(a, "sensitive")
	if e != nil {
		return fail(e)
	}
	if update && present || !update && sensitive {
		form.Set("sensitive", strconv.FormatBool(sensitive))
	}
	language := strings.TrimSpace(s("language"))
	if language != "" {
		form.Set("language", mastodonPrefix(language, 16))
	}
	if !update {
		reply := strings.TrimSpace(s("in_reply_to_id"))
		if reply != "" {
			form.Set("in_reply_to_id", mastodonPrefix(reply, 128))
		}
	}
	// The Go interface additionally exposes Mastodon's media_attributes form.
	if value, present := ArgPresent(a, "media_attributes"); present {
		attrs, ok := ArrayValue(value)
		if !ok {
			return fail(NewValueError("media_attributes must be a list of objects"))
		}
		if len(attrs) > 30 {
			return fail(NewValueError("media_attributes accepts at most 30 items"))
		}
		for index, item := range attrs {
			attr, ok := ObjectValue(item)
			if !ok {
				return fail(NewValueError("media_attributes must be a list of objects"))
			}
			id, e := StringArg(attr, "id", "")
			if e != nil {
				return fail(e)
			}
			if strings.TrimSpace(id) == "" {
				return fail(NewValueError("media_attributes id is required"))
			}
			if RuneLen(id) > 128 {
				return fail(NewValueError("media_attributes id is too long"))
			}
			form.Set(fmt.Sprintf("media_attributes[%d][id]", index), id)
			for _, field := range []string{"description", "focus"} {
				v, p, e := StringArgPresent(attr, field)
				if e != nil {
					return fail(e)
				}
				if p {
					if field == "focus" {
						if _, e = mastodonFocus(v); e != nil {
							return fail(e)
						}
					}
					form.Set(fmt.Sprintf("media_attributes[%d][%s]", index, field), v)
				}
			}
		}
	}
	if argErr != nil {
		return fail(argErr)
	}
	headers := http.Header{}
	if !update && strings.TrimSpace(idem) != "" {
		headers.Set("Idempotency-Key", strings.TrimSpace(idem))
	}
	method := "POST"
	if update {
		method = "PUT"
	}
	r, e := m.request(ctx, token, method, path, nil, form, headers, true)
	if e == nil {
		e = mastodonWriteError(r)
	}
	if e != nil {
		return upstream(e)
	}
	var v any = map[string]any{}
	if r.StatusCode != 204 && len(r.Body) > 0 {
		v, e = r.JSON()
		if e != nil {
			return upstream(e)
		}
	}
	var id any
	if update {
		id = rawID
	}
	if obj, ok := ObjectValue(v); ok {
		if x, exists := obj["id"]; exists {
			id = x
		}
		v = mastodonSummary(v)
	}
	return FormatJSON(map[string]any{"id": id, "status": v}, MaxChars(m.cfg)), nil
}

func mastodonFocus(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	parts := strings.Split(raw, ",")
	if len(parts) != 2 {
		return "", NewValueError("focus must be two comma-separated numbers, e.g. 0.5,-0.3")
	}
	x, e1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	y, e2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if e1 != nil || e2 != nil {
		return "", NewValueError("focus must be two comma-separated numbers, e.g. 0.5,-0.3")
	}
	if math.IsNaN(x) || math.IsNaN(y) || x < -1 || x > 1 || y < -1 || y > 1 {
		return "", NewValueError("focus must be two comma-separated numbers between -1.0 and 1.0")
	}
	number := func(f float64) string {
		v := strconv.FormatFloat(f, 'f', -1, 64)
		if !strings.Contains(v, ".") {
			v += ".0"
		}
		return v
	}
	return number(x) + "," + number(y), nil
}

// RegisterMastodonTransfers registers the authenticated streaming media upload.
func RegisterMastodonTransfers(registry *transfers.TransferRegistry, cfg *config.AppConfig, credStore store.CredentialStore, httpClient *http.Client) error {
	RegisterCredentialSpec("mastodon", "Mastodon", "token")
	if ServiceBaseURL(cfg, "mastodon") == "" || !HasAnyUserFor(cfg, credStore, "mastodon", "token") {
		return nil
	}
	return registry.Register(transfers.TransferKind{Service: "mastodon", Kind: "media", Domain: "home", MaxBytes: TransferMaxBytes(cfg, "mastodon", 100*1024*1024), Upload: func(ctx context.Context, request transfers.UploadRequest) (map[string]any, error) {
		return MastodonMediaUpload(ctx, cfg, credStore, httpClient, request)
	}})
}

// MastodonMediaUpload streams raw transfer bytes in a custom multipart envelope.
func MastodonMediaUpload(ctx context.Context, cfg *config.AppConfig, credStore store.CredentialStore, httpClient *http.Client, upload transfers.UploadRequest) (map[string]any, error) {
	// Transfers carry the authenticated identity explicitly, independently of the
	// native-tool request context. Never resolve credentials for another caller.
	if upload.Config != nil {
		cfg = upload.Config
	}
	ctx = reqctx.WithUser(ctx, reqctx.RequestUser{Email: upload.User.Email, Name: upload.User.Name, UserID: upload.User.UserID, Role: upload.User.Role})
	RegisterCredentialSpec("mastodon", "Mastodon", "token")
	creds, e := ResolveUserCreds(ctx, cfg, credStore, "mastodon")
	if e != nil {
		return nil, e
	}
	token := creds["token"]
	description := strings.TrimSpace(upload.Params["description"])
	focus, e := mastodonFocus(upload.Params["focus"])
	if e != nil {
		return nil, e
	}
	filename := strings.TrimSpace(upload.Filename)
	if filename == "" {
		filename = strings.TrimSpace(upload.Params["filename"])
	}
	safe := filename
	if safe == "" {
		safe = "upload"
	}
	safe = strings.NewReplacer("\"", "", "\r", "", "\n", "").Replace(safe)
	boundary := base64.RawStdEncoding.EncodeToString([]byte("ilnmors-mastodon"))
	var prefix bytes.Buffer
	for _, field := range []struct{ name, value string }{{"description", description}, {"focus", focus}} {
		if field.value != "" {
			fmt.Fprintf(&prefix, "--%s\r\nContent-Disposition: form-data; name=\"%s\"\r\n\r\n%s\r\n", boundary, field.name, field.value)
		}
	}
	fmt.Fprintf(&prefix, "--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"%s\"\r\nContent-Type: %s\r\n\r\n", boundary, safe, upload.ContentType)
	body := io.MultiReader(&prefix, upload.Body, strings.NewReader("\r\n--"+boundary+"--\r\n"))
	adapter := mastodonAdapter{cfg, credStore, httpClient, ServiceBaseURL(cfg, "mastodon")}
	headers := http.Header{"Authorization": []string{"Bearer " + token}, "Accept": []string{"application/json"}, "Content-Type": []string{"multipart/form-data; boundary=" + boundary}}
	r, e := adapter.raw(ctx, "POST", "/api/v2/media", body, headers, true)
	if e != nil {
		return nil, e
	}
	if r.StatusCode == 401 || r.StatusCode == 403 {
		return nil, &reqctx.PermissionDeniedError{Detail: fmt.Sprintf("Mastodon rejected the media upload (HTTP %d).", r.StatusCode)}
	}
	if r.StatusCode >= 400 && r.StatusCode < 500 {
		detail := mastodonBodyMessage(r)
		if detail != "" {
			detail = ": " + detail
		}
		return nil, NewValueError("Mastodon rejected the media upload (HTTP %d%s).", r.StatusCode, detail)
	}
	if e = r.EnsureSuccess(); e != nil {
		return nil, e
	}
	v, e := r.JSON()
	if e != nil {
		return nil, e
	}
	attachment, ok := ObjectValue(v)
	if !ok || !Truthy(attachment["id"]) {
		return nil, NewValueError("unexpected Mastodon media upload response shape")
	}
	if r.StatusCode == 202 && !Truthy(attachment["url"]) {
		attachment, e = adapter.pollMedia(ctx, token, PyString(attachment["id"]), attachment)
		if e != nil {
			return nil, e
		}
	}
	return map[string]any{"id": attachment["id"], "type": attachment["type"], "url": attachment["url"], "preview_url": attachment["preview_url"], "processed": Truthy(attachment["url"]), "bytes": upload.Size, "filename": filename}, nil
}
func (m mastodonAdapter) pollMedia(ctx context.Context, token, id string, attachment map[string]any) (map[string]any, error) {
	for attempt := 0; attempt < 10; attempt++ {
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		r, e := m.request(ctx, token, "GET", "/api/v1/media/"+strings.ReplaceAll(url.QueryEscape(id), "+", "%20"), nil, nil, nil, true)
		if e != nil {
			return nil, e
		}
		if r.StatusCode == 206 {
			continue
		}
		if r.StatusCode == 401 || r.StatusCode == 403 {
			return nil, &reqctx.PermissionDeniedError{Detail: fmt.Sprintf("Mastodon rejected the media poll (HTTP %d).", r.StatusCode)}
		}
		if r.StatusCode == 422 {
			d := mastodonBodyMessage(r)
			if d == "" {
				d = "processing failed"
			}
			return nil, NewValueError("Mastodon failed to process the media: %s", d)
		}
		if e = r.EnsureSuccess(); e != nil {
			return nil, e
		}
		v, e := r.JSON()
		if e != nil {
			continue
		}
		if obj, ok := ObjectValue(v); ok {
			if Truthy(obj["url"]) {
				return obj, nil
			}
			if Truthy(obj["id"]) {
				attachment = obj
			}
		}
	}
	return attachment, nil
}
