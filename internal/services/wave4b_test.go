package services

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
)

func wave4bConfig(base string) *config.AppConfig {
	cfg := &config.AppConfig{
		Server:   config.DefaultServerConfig(),
		Services: map[string]map[string]any{},
		Users:    map[string]map[string]map[string]any{},
	}
	cfg.Server.DefaultMaxChars = 100000
	cfg.Services["oxicloud"] = map[string]any{
		"base_url":         base,
		"webdav_path":      "/webdav",
		"caldav_path":      "/caldav",
		"carddav_path":     "/carddav",
		"webdav_max_bytes": 524288,
	}
	cfg.Users["alice@example.com"] = map[string]map[string]any{
		"oxicloud": {"username": "alice", "app_password": "alice-app-password"},
	}
	return cfg
}

func wave4bContext(email string) context.Context {
	return reqctx.WithUser(context.Background(), reqctx.RequestUser{Email: email})
}

func wave4bCatalog(cfg *config.AppConfig, client *http.Client) *catalog.Catalog {
	cat := catalog.NewCatalog()
	return RegisterOxiCloud(cat, cfg, nil, client)
}

func wave4bCall(t *testing.T, cat *catalog.Catalog, name string, args map[string]any) string {
	t.Helper()
	tool, ok := cat.Get(name)
	if !ok {
		t.Fatalf("missing tool %s", name)
	}
	value, err := tool.Handler(wave4bContext("alice@example.com"), args)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	result, ok := value.(string)
	if !ok {
		t.Fatalf("%s result %T", name, value)
	}
	return result
}

func wave4bJSON(t *testing.T, text string) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal([]byte(text), &object); err != nil {
		t.Fatalf("expected JSON object, got %q: %v", text, err)
	}
	return object
}

func wave4bArray(t *testing.T, object map[string]any, key string) []any {
	t.Helper()
	array, ok := object[key].([]any)
	if !ok {
		t.Fatalf("%s is %T, want array (payload %v)", key, object[key], object)
	}
	return array
}

func wave4bObject(t *testing.T, value any) map[string]any {
	t.Helper()
	object, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("%T is not an object", value)
	}
	return object
}

func wave4bBasicAuth(t *testing.T, r *http.Request) {
	t.Helper()
	username, password, ok := r.BasicAuth()
	if !ok || username != "alice" || password != "alice-app-password" {
		t.Errorf("basic auth = %q/%q ok=%v", username, password, ok)
	}
}

const wave4bMultistatusHeader = `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:card="urn:ietf:params:xml:ns:carddav">`

func TestWave4BCatalogContracts(t *testing.T) {
	type contract struct {
		name                          string
		read, destructive, idempotent bool
	}
	contracts := []contract{
		{"oxicloud_events_list", true, false, true},
		{"oxicloud_contacts_search", true, false, true},
		{"oxicloud_files_list", true, false, true},
		{"oxicloud_file_text_read", true, false, true},
		{"oxicloud_file_bytes_read", true, false, true},
		{"oxicloud_files_search", true, false, true},
		{"oxicloud_calendars_list", true, false, true},
		{"oxicloud_events_find", true, false, true},
		{"oxicloud_event_get", true, false, true},
		{"oxicloud_addressbooks_list", true, false, true},
		{"oxicloud_contacts_find", true, false, true},
		{"oxicloud_contact_get", true, false, true},
		{"oxicloud_contacts_list", true, false, true},
		{"oxicloud_contact_groups_list", true, false, true},
		{"oxicloud_file_stat_get", true, false, true},
		{"oxicloud_event_create", false, false, false},
		{"oxicloud_event_update", false, true, true},
		{"oxicloud_event_delete", false, true, true},
		{"oxicloud_contact_create", false, false, false},
		{"oxicloud_contact_update", false, true, true},
		{"oxicloud_contact_delete", false, true, true},
		{"oxicloud_file_bytes_create", false, false, false},
		{"oxicloud_file_bytes_update", false, true, true},
		{"oxicloud_file_text_create", false, false, false},
		{"oxicloud_file_text_update", false, true, true},
		{"oxicloud_file_delete", false, true, true},
		{"oxicloud_calendar_create", false, false, false},
		{"oxicloud_calendar_rename", false, true, true},
		{"oxicloud_calendar_delete", false, true, true},
		{"oxicloud_addressbook_create", false, false, false},
		{"oxicloud_addressbook_rename", false, true, true},
		{"oxicloud_addressbook_delete", false, true, true},
		{"oxicloud_folder_create", false, false, false},
		{"oxicloud_folder_delete", false, true, true},
		{"oxicloud_move", false, true, true},
		{"oxicloud_copy", false, false, true},
		{"oxicloud_shares_list", true, false, true},
		{"oxicloud_share_create", false, false, false},
		{"oxicloud_share_delete", false, true, true},
		{"oxicloud_trash_items_list", true, false, true},
		{"oxicloud_trash_item_restore", false, false, false},
		{"oxicloud_trash_empty", false, true, true},
		{"oxicloud_file_transfer_info_get", true, false, true},
	}
	cfg := wave4bConfig("http://example.invalid")
	cat := wave4bCatalog(cfg, nil)
	if cat.Len() != len(contracts) {
		t.Fatalf("got %d tools, want %d", cat.Len(), len(contracts))
	}
	for _, expected := range contracts {
		tool, ok := cat.Get(expected.name)
		if !ok {
			t.Errorf("missing tool %s", expected.name)
			continue
		}
		if tool.ReadOnly != expected.read || tool.Destructive != expected.destructive ||
			tool.Idempotent != expected.idempotent || !tool.OpenWorld {
			t.Errorf("%s annotations=%+v want read=%v destructive=%v idempotent=%v openWorld=true",
				expected.name, tool.Annotations(), expected.read, expected.destructive, expected.idempotent)
		}
	}
	if RegisterOxiCloud(catalog.NewCatalog(), &config.AppConfig{}, nil, nil).Len() != 0 {
		t.Error("unconfigured adapter registered tools")
	}
}

func TestWave4BSchemas(t *testing.T) {
	cat := wave4bCatalog(wave4bConfig("http://example.invalid"), nil)
	cases := []struct {
		name     string
		required []string
		checks   map[string]any // property -> default
		types    map[string]string
	}{
		{
			name:     "oxicloud_file_text_read",
			required: []string{"path"},
			checks:   map[string]any{"limit_chars": float64(6000), "offset": float64(0)},
			types:    map[string]string{"path": "string", "limit_chars": "integer", "offset": "integer"},
		},
		{
			name:     "oxicloud_files_search",
			required: []string{"query"},
			checks:   map[string]any{"max_depth": float64(3), "max_directories": float64(50), "limit": float64(25), "offset": float64(0)},
			types:    map[string]string{"query": "string", "max_depth": "integer"},
		},
		{
			name:     "oxicloud_file_bytes_update",
			required: []string{"path", "content_base64", "etag"},
			checks:   map[string]any{"mime_type": "application/octet-stream"},
			types:    map[string]string{"path": "string", "etag": "string", "mime_type": "string"},
		},
		{
			name:     "oxicloud_move",
			required: []string{"source_path", "destination_path"},
			checks:   map[string]any{"overwrite": false},
			types:    map[string]string{"overwrite": "boolean"},
		},
		{
			name:     "oxicloud_trash_items_list",
			required: []string{},
			checks:   map[string]any{"limit": float64(50), "reverse": false},
			types:    map[string]string{"cursor": "string", "reverse": "boolean"},
		},
	}
	for _, tc := range cases {
		tool, ok := cat.Get(tc.name)
		if !ok {
			t.Fatalf("missing %s", tc.name)
		}
		var schema struct {
			Properties map[string]map[string]any
			Required   []string
		}
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
			t.Fatalf("%s schema: %v", tc.name, err)
		}
		if fmt.Sprint(schema.Required) != fmt.Sprint(tc.required) && !(len(schema.Required) == 0 && len(tc.required) == 0) {
			t.Errorf("%s required=%v want %v", tc.name, schema.Required, tc.required)
		}
		for property, def := range tc.checks {
			got, ok := schema.Properties[property]
			if !ok {
				t.Errorf("%s missing property %s", tc.name, property)
				continue
			}
			if fmt.Sprint(got["default"]) != fmt.Sprint(def) {
				t.Errorf("%s %s default=%v want %v", tc.name, property, got["default"], def)
			}
		}
		for property, typ := range tc.types {
			got, ok := schema.Properties[property]
			if !ok {
				t.Errorf("%s missing property %s", tc.name, property)
				continue
			}
			if got["type"] != typ {
				t.Errorf("%s %s type=%v want %v", tc.name, property, got["type"], typ)
			}
		}
	}
	// Nullable update fields advertise both types.
	tool, _ := cat.Get("oxicloud_event_update")
	var schema struct {
		Properties map[string]map[string]any
	}
	if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	nullable, ok := schema.Properties["summary"]["type"].([]any)
	if !ok || len(nullable) != 2 {
		t.Errorf("summary type=%v want [string,null]", schema.Properties["summary"]["type"])
	}
	// The transfer info schema requires the path.
	tool, _ = cat.Get("oxicloud_file_transfer_info_get")
	if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(tool.InputSchema) == "{}" || !strings.Contains(string(tool.InputSchema), `"path"`) {
		t.Errorf("transfer schema=%s", tool.InputSchema)
	}
}

func TestOxiCloudMissingCredentials(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	cfg := wave4bConfig(srv.URL)
	cfg.Users["carol@example.com"] = map[string]map[string]any{"oxicloud": {"app_password": "only-password"}}
	cfg.Users["dave@example.com"] = map[string]map[string]any{"oxicloud": {"username": "dave"}}
	cat := wave4bCatalog(cfg, srv.Client())
	tool, _ := cat.Get("oxicloud_files_list")

	if _, err := tool.Handler(wave4bContext("bob@example.com"), map[string]any{}); err == nil ||
		!strings.Contains(err.Error(), "OxiCloud is not configured for user bob@example.com.") {
		t.Errorf("missing user: %v", err)
	}
	if _, err := tool.Handler(wave4bContext("carol@example.com"), map[string]any{}); err == nil ||
		!strings.Contains(err.Error(), "OxiCloud credentials incomplete for user carol@example.com.") {
		t.Errorf("missing username: %v", err)
	}
	if _, err := tool.Handler(wave4bContext("dave@example.com"), map[string]any{}); err == nil ||
		!strings.Contains(err.Error(), "OxiCloud is not configured for user dave@example.com.") {
		t.Errorf("missing app_password: %v", err)
	}
	if requests.Load() != 0 {
		t.Fatal("missing credentials reached upstream")
	}
}

func TestOxiCloudWebDAVListAndStat(t *testing.T) {
	propfindDepth := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wave4bBasicAuth(t, r)
		if r.Method != "PROPFIND" {
			t.Errorf("method=%s", r.Method)
		}
		propfindDepth = r.Header.Get("Depth")
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(207)
		switch r.URL.Path {
		case "/webdav/docs":
			_, _ = io.WriteString(w, wave4bMultistatusHeader+`
  <d:response><d:href>/webdav/docs</d:href><d:propstat><d:prop><d:displayname>docs</d:displayname>
    <d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
  <d:response><d:href>/webdav/docs/report.txt</d:href><d:propstat><d:prop><d:displayname></d:displayname>
    <d:resourcetype/><d:getcontentlength>12</d:getcontentlength>
    <d:getlastmodified>Mon, 01 Dec 2026 10:00:00 GMT</d:getlastmodified>
    <d:getcontenttype>text/plain</d:getcontenttype><d:getetag>"etag-1"</d:getetag></d:prop>
    <d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`)
		case "/webdav/docs/report.txt":
			if propfindDepth != "0" {
				t.Errorf("stat depth=%q", propfindDepth)
			}
			_, _ = io.WriteString(w, wave4bMultistatusHeader+`
  <d:response><d:href>/webdav/docs/report.txt</d:href><d:propstat><d:prop><d:displayname>report.txt</d:displayname>
    <d:resourcetype/><d:getcontentlength>12</d:getcontentlength>
    <d:getlastmodified>Mon, 01 Dec 2026 10:00:00 GMT</d:getlastmodified>
    <d:getcontenttype>text/plain</d:getcontenttype><d:getetag>"etag-1"</d:getetag></d:prop>
    <d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	cat := wave4bCatalog(wave4bConfig(srv.URL), srv.Client())

	list := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_files_list", map[string]any{"path": "docs"}))
	if list["path"] != "/docs" || list["count"].(float64) != 1 {
		t.Errorf("list=%v", list)
	}
	entries := wave4bArray(t, list, "entries")
	entry := wave4bObject(t, entries[0])
	if entry["name"] != "report.txt" || entry["size"].(float64) != 12 || entry["content_type"] != "text/plain" || entry["is_dir"] != false {
		t.Errorf("entry=%v", entry)
	}

	stat := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_file_stat_get", map[string]any{"path": "docs/report.txt"}))
	if stat["path"] != "/docs/report.txt" || stat["etag"] != `"etag-1"` || stat["size"].(float64) != 12 || stat["is_dir"] != false {
		t.Errorf("stat=%v", stat)
	}

}

func TestOxiCloudFileTextReadRangeAndRefusals(t *testing.T) {
	textBody := "line one\nline two\nline three\n"
	var sawRange atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wave4bBasicAuth(t, r)
		if r.Method != http.MethodGet {
			t.Errorf("method=%s", r.Method)
		}
		switch r.URL.Path {
		case "/webdav/notes.txt":
			if r.Header.Get("Accept-Encoding") != "identity" {
				t.Errorf("accept-encoding=%q", r.Header.Get("Accept-Encoding"))
			}
			rangeHeader := r.Header.Get("Range")
			if rangeHeader == "" {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.Header().Set("ETag", `"abc"`)
				_, _ = io.WriteString(w, textBody)
				return
			}
			sawRange.Add(1)
			var start, end int
			if _, err := fmt.Sscanf(rangeHeader, "bytes=%d-%d", &start, &end); err != nil {
				t.Errorf("range=%q", rangeHeader)
			}
			if start >= len(textBody) {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(textBody)))
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			if end >= len(textBody) {
				end = len(textBody) - 1
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("ETag", `"abc"`)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(textBody)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, textBody[start:end+1])
		case "/webdav/local.txt":
			// Ignore Range entirely; the caller must slice locally.
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Length", fmt.Sprint(len(textBody)))
			_, _ = io.WriteString(w, textBody)
		case "/webdav/data.txt":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = io.WriteString(w, "%PDF-1.4")
		case "/webdav/data.bin":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte{0x00, 0x01, 0xfe, 0xff})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	cat := wave4bCatalog(wave4bConfig(srv.URL), srv.Client())

	first := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_file_text_read", map[string]any{
		"path": "notes.txt", "limit_chars": 256, "offset": 0,
	}))
	if first["content"] != textBody || first["has_more"] != false || first["eof"] != true ||
		first["pagination_mode"] != "range" || first["range_supported"] != true ||
		first["etag"] != `"abc"` || first["total_bytes"].(float64) != float64(len(textBody)) {
		t.Errorf("first page=%v", first)
	}

	second := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_file_text_read", map[string]any{
		"path": "notes.txt", "limit_chars": 256, "offset": 9,
	}))
	if second["content"] != "line two\nline three\n" || second["offset"].(float64) != 9 {
		t.Errorf("offset page=%v", second)
	}

	fallback := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_file_text_read", map[string]any{
		"path": "local.txt", "limit_chars": 256, "offset": 0,
	}))
	if fallback["content"] != textBody || fallback["range_supported"] != false || fallback["pagination_mode"] != "local-slice" {
		t.Errorf("fallback page=%v", fallback)
	}

	atEOF := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_file_text_read", map[string]any{
		"path": "notes.txt", "offset": len(textBody),
	}))
	if atEOF["content"] != "" || atEOF["eof"] != true || atEOF["next_offset"] != nil {
		t.Errorf("eof page=%v", atEOF)
	}

	refusedExt := wave4bCall(t, cat, "oxicloud_file_text_read", map[string]any{"path": "photo.png"})
	if refusedExt != "Refused: 'photo.png' is not an allowed text file extension (read-only text guard)." {
		t.Errorf("extension refusal=%q", refusedExt)
	}
	refusedType := wave4bCall(t, cat, "oxicloud_file_text_read", map[string]any{"path": "data.txt"})
	if refusedType != "Refused: content-type 'application/pdf' is not text." {
		t.Errorf("content-type refusal=%q", refusedType)
	}
	emptyPath := wave4bCall(t, cat, "oxicloud_file_text_read", map[string]any{"path": ""})
	if emptyPath != "Error: file path is required." {
		t.Errorf("empty path=%q", emptyPath)
	}
	badOffset := wave4bCall(t, cat, "oxicloud_file_text_read", map[string]any{"path": "notes.txt", "offset": -1})
	if badOffset != "Error: offset must be between 0 and 2000000000." {
		t.Errorf("bad offset=%q", badOffset)
	}
	if sawRange.Load() == 0 {
		t.Error("ranged reads were not exercised")
	}

	binary := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_file_bytes_read", map[string]any{
		"path": "data.bin", "offset": 0, "length": 4096,
	}))
	if binary["content_base64"] != base64.StdEncoding.EncodeToString([]byte{0x00, 0x01, 0xfe, 0xff}) ||
		binary["length"].(float64) != 4 || binary["mime_type"] != "application/octet-stream" ||
		binary["eof"] != true {
		t.Errorf("binary chunk=%v", binary)
	}
}

func TestOxiCloudFileWritesAndETag(t *testing.T) {
	var decoded []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wave4bBasicAuth(t, r)
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/webdav/new.txt" && r.Header.Get("If-None-Match") == "*":
			if r.Header.Get("If-None-Match") != "*" {
				t.Errorf("create If-None-Match=%q", r.Header.Get("If-None-Match"))
			}
			if r.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
				t.Errorf("content-type=%q", r.Header.Get("Content-Type"))
			}
			body, _ := io.ReadAll(r.Body)
			if string(body) != "hello\n" {
				t.Errorf("body=%q", body)
			}
			w.Header().Set("ETag", `"v1"`)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && r.URL.Path == "/webdav/new.txt":
			if r.Header.Get("If-Match") != `"v1"` {
				t.Errorf("update If-Match=%q", r.Header.Get("If-Match"))
			}
			w.Header().Set("ETag", `"v2"`)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/webdav/stale.txt":
			w.WriteHeader(http.StatusPreconditionFailed)
		case r.Method == http.MethodPut && r.URL.Path == "/webdav/photo.png":
			if r.Header.Get("If-None-Match") != "*" {
				t.Errorf("binary create If-None-Match=%q", r.Header.Get("If-None-Match"))
			}
			if r.Header.Get("Content-Type") != "image/png" {
				t.Errorf("binary content-type=%q", r.Header.Get("Content-Type"))
			}
			decoded, _ = io.ReadAll(r.Body)
			w.Header().Set("ETag", "abc")
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && r.URL.Path == "/webdav/photo2.png":
			if r.Header.Get("If-Match") != `"abc"` {
				t.Errorf("binary update If-Match=%q", r.Header.Get("If-Match"))
			}
			w.Header().Set("ETag", `"def"`)
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && r.URL.Path == "/webdav/new.txt":
			if r.Header.Get("If-Match") != `"v2"` {
				t.Errorf("delete If-Match=%q", r.Header.Get("If-Match"))
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	cat := wave4bCatalog(wave4bConfig(srv.URL), srv.Client())

	created := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_file_text_create", map[string]any{
		"path": "new.txt", "content": "hello\n",
	}))
	if created["created"] != true || created["path"] != "/new.txt" || created["etag"] != `"v1"` {
		t.Errorf("create=%v", created)
	}

	updated := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_file_text_update", map[string]any{
		"path": "new.txt", "content": "hello again\n", "etag": `"v1"`,
	}))
	if updated["updated"] != true || updated["etag"] != `"v2"` {
		t.Errorf("update=%v", updated)
	}

	stale := wave4bCall(t, cat, "oxicloud_file_text_update", map[string]any{
		"path": "stale.txt", "content": "x\n", "etag": `"v0"`,
	})
	if stale != "Error updating OxiCloud text file: ValueError: Refused: update text file precondition failed (HTTP 412); the resource changed or already exists." {
		t.Errorf("stale=%q", stale)
	}

	binaryCreated := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_file_bytes_create", map[string]any{
		"path": "photo.png", "content_base64": base64.StdEncoding.EncodeToString([]byte("hello")), "mime_type": "image/png",
	}))
	if string(decoded) != "hello" || binaryCreated["bytes"].(float64) != 5 ||
		binaryCreated["sha256"] != "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" ||
		binaryCreated["etag"] != "abc" {
		t.Errorf("binary create=%v body=%q", binaryCreated, decoded)
	}

	binaryUpdated := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_file_bytes_update", map[string]any{
		"path": "photo2.png", "content_base64": base64.StdEncoding.EncodeToString([]byte("hello")),
		"etag": `"abc"`, "mime_type": "image/png",
	}))
	if binaryUpdated["etag"] != `"def"` {
		t.Errorf("binary update=%v", binaryUpdated)
	}

	weak := wave4bCall(t, cat, "oxicloud_file_bytes_update", map[string]any{
		"path": "photo2.png", "content_base64": "aGVsbG8=", "etag": "abc",
	})
	if weak != "Error writing OxiCloud binary file: ValueError: etag must be a specific strong quoted ETag from a previous read." {
		t.Errorf("weak etag=%q", weak)
	}
	badBase64 := wave4bCall(t, cat, "oxicloud_file_bytes_create", map[string]any{
		"path": "photo3.png", "content_base64": "aGVsbG8",
	})
	if badBase64 != "Error writing OxiCloud binary file: ValueError: content_base64 must be strict standard base64 without whitespace." {
		t.Errorf("bad base64=%q", badBase64)
	}
	badMime := wave4bCall(t, cat, "oxicloud_file_bytes_create", map[string]any{
		"path": "photo3.png", "content_base64": "aGVsbG8=", "mime_type": "text/plain; charset=utf-8",
	})
	if badMime != "Error writing OxiCloud binary file: ValueError: mime_type must be a plain ASCII type/subtype without parameters or control characters." {
		t.Errorf("bad mime=%q", badMime)
	}

	deleted := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_file_delete", map[string]any{
		"path": "new.txt", "etag": `"v2"`,
	}))
	if deleted["deleted"] != true || deleted["path"] != "/new.txt" {
		t.Errorf("delete=%v", deleted)
	}
}

func TestOxiCloudMoveDestinationPinning(t *testing.T) {
	var destination, overwrite, depth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wave4bBasicAuth(t, r)
		if r.Method != "MOVE" && r.Method != "COPY" {
			t.Errorf("method=%s", r.Method)
		}
		destination = r.Header.Get("Destination")
		overwrite = r.Header.Get("Overwrite")
		depth = r.Header.Get("Depth")
		if r.Method == "COPY" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("ETag", `"m1"`)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	base := srv.URL
	cat := wave4bCatalog(wave4bConfig(base), srv.Client())

	moved := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_move", map[string]any{
		"source_path": "a.txt", "destination_path": "docs/b.txt",
	}))
	wantDestination := base + "/webdav/docs/b.txt"
	if destination != wantDestination || overwrite != "F" {
		t.Errorf("destination=%q overwrite=%q want %q/F", destination, overwrite, wantDestination)
	}
	if moved["moved"] != true || moved["source_path"] != "/a.txt" ||
		moved["destination_path"] != "/docs/b.txt" || moved["overwritten"] != false || moved["etag"] != `"m1"` {
		t.Errorf("move=%v", moved)
	}

	copied := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_copy", map[string]any{
		"source_path": "a.txt", "destination_path": "docs/b.txt", "overwrite": true,
	}))
	if overwrite != "T" || depth != "infinity" || copied["overwritten"] != true || copied["copied"] != true {
		t.Errorf("copy overwrite=%q depth=%q payload=%v", overwrite, depth, copied)
	}

	// Origin and root pinning guards.
	if err := oxiCloudCheckDestination("https://evil.example.com/webdav/x", base, "/webdav"); err == nil ||
		!strings.Contains(err.Error(), "Destination must use the same origin") {
		t.Errorf("origin guard: %v", err)
	}
	if err := oxiCloudCheckDestination(base+"/other/x", base, "/webdav"); err == nil ||
		!strings.Contains(err.Error(), "outside the configured DAV root /webdav/") {
		t.Errorf("root guard: %v", err)
	}
	if err := oxiCloudCheckDestination(base+"/webdav/x?query=1", base, "/webdav"); err == nil ||
		!strings.Contains(err.Error(), "query string or fragment") {
		t.Errorf("query guard: %v", err)
	}

	overlap := wave4bCall(t, cat, "oxicloud_move", map[string]any{
		"source_path": "docs", "destination_path": "docs/sub",
	})
	if !strings.Contains(overlap, "overlap; a folder cannot be moved or copied into itself") {
		t.Errorf("overlap=%q", overlap)
	}
	same := wave4bCall(t, cat, "oxicloud_move", map[string]any{
		"source_path": "docs/a.txt", "destination_path": "docs/a.txt",
	})
	if !strings.Contains(same, "same resource") {
		t.Errorf("same=%q", same)
	}
	traversal := wave4bCall(t, cat, "oxicloud_copy", map[string]any{
		"source_path": "a.txt", "destination_path": "../../etc/passwd",
	})
	if !strings.Contains(traversal, "ValueError: path contains path traversal segments.") {
		t.Errorf("traversal=%q", traversal)
	}
}

func TestOxiCloudFileSearch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wave4bBasicAuth(t, r)
		if r.Header.Get("Depth") != "1" || r.Method != "PROPFIND" {
			t.Errorf("%s depth=%q on %s", r.Method, r.Header.Get("Depth"), r.URL.Path)
		}
		switch r.URL.Path {
		case "/webdav/":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(207)
			_, _ = io.WriteString(w, wave4bMultistatusHeader+`
  <d:response><d:href>/webdav/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>/webdav/docs/</d:href><d:propstat><d:prop><d:displayname>docs</d:displayname><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>/webdav/photos/</d:href><d:propstat><d:prop><d:displayname>photos</d:displayname><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>/webdav/notes.txt</d:href><d:propstat><d:prop><d:resourcetype/><d:getcontentlength>5</d:getcontentlength><d:getcontenttype>text/plain</d:getcontenttype><d:getetag>"n1"</d:getetag></d:prop></d:propstat></d:response>
</d:multistatus>`)
		case "/webdav/docs/":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(207)
			_, _ = io.WriteString(w, wave4bMultistatusHeader+`
  <d:response><d:href>/webdav/docs/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>/webdav/docs/report.txt</d:href><d:propstat><d:prop><d:resourcetype/><d:getcontentlength>42</d:getcontentlength><d:getcontenttype>text/plain</d:getcontenttype><d:getetag>"r1"</d:getetag></d:prop></d:propstat></d:response>
</d:multistatus>`)
		case "/webdav/photos/":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(207)
			_, _ = io.WriteString(w, wave4bMultistatusHeader+`
  <d:response><d:href>/webdav/photos/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>/webdav/photos/sunset.jpg</d:href><d:propstat><d:prop><d:resourcetype/><d:getcontentlength>7</d:getcontentlength><d:getcontenttype>image/jpeg</d:getcontenttype></d:prop></d:propstat></d:response>
</d:multistatus>`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	cat := wave4bCatalog(wave4bConfig(srv.URL), srv.Client())

	result := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_files_search", map[string]any{
		"query": "REPORT", "max_depth": 3, "limit": 10,
	}))
	if result["scope"] != "/" || result["count"].(float64) != 1 || result["matches_found"].(float64) != 1 {
		t.Errorf("search=%v", result)
	}
	results := wave4bArray(t, result, "results")
	match := wave4bObject(t, results[0])
	if match["path"] != "/docs/report.txt" || match["name"] != "report.txt" || match["size"].(float64) != 42 || match["etag"] != `"r1"` {
		t.Errorf("match=%v", match)
	}
	if result["scope_complete"] != true || result["stopped_reason"] != "complete" {
		t.Errorf("completion=%v", result)
	}

	if out := wave4bCall(t, cat, "oxicloud_files_search", map[string]any{"query": "report", "path": "missing"}); !strings.Contains(out, "was not found") {
		t.Errorf("missing scope=%q", out)
	}
}

func TestOxiCloudCalDAV(t *testing.T) {
	ics := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:ev-1\r\nDTSTART:20261205T090000Z\r\nDTEND:20261205T100000Z\r\nSUMMARY:Team sync\r\nLOCATION:Room 1\r\nX-CUSTOM:keep\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	var lastReportBody string
	var putBody, putIfMatch, putIfNoneMatch string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wave4bBasicAuth(t, r)
		switch {
		case r.Method == "PROPFIND" && r.URL.Path == "/caldav/alice/":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(207)
			_, _ = io.WriteString(w, wave4bMultistatusHeader+`
  <d:response><d:href>/caldav/alice/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>/caldav/alice/cal1/</d:href><d:propstat><d:prop><d:displayname>Work</d:displayname>
    <d:resourcetype><d:collection/><c:calendar/></d:resourcetype></d:prop></d:propstat></d:response>
</d:multistatus>`)
		case r.Method == "REPORT" && r.URL.Path == "/caldav/alice/cal1/":
			body, _ := io.ReadAll(r.Body)
			lastReportBody = string(body)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(207)
			_, _ = io.WriteString(w, wave4bMultistatusHeader+`
  <d:response><d:href>/caldav/alice/cal1/ev1.ics</d:href><d:propstat><d:prop>
    <d:getetag>"e1"</d:getetag><c:calendar-data>`+ics+`</c:calendar-data>
  </d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`)
		case r.Method == http.MethodGet && r.URL.Path == "/caldav/alice/cal1/ev1.ics":
			w.Header().Set("Content-Type", "text/calendar")
			w.Header().Set("ETag", `"e1"`)
			_, _ = io.WriteString(w, ics)
		case r.Method == http.MethodPut && r.URL.Path == "/caldav/alice/cal1/new.ics":
			body, _ := io.ReadAll(r.Body)
			putBody = string(body)
			putIfNoneMatch = r.Header.Get("If-None-Match")
			w.Header().Set("ETag", `"new"`)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && r.URL.Path == "/caldav/alice/cal1/ev1.ics":
			body, _ := io.ReadAll(r.Body)
			putBody = string(body)
			putIfMatch = r.Header.Get("If-Match")
			w.Header().Set("ETag", `"e2"`)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/caldav/alice/cal1/ev1.ics":
			if r.Header.Get("If-Match") != `"e2"` {
				t.Errorf("event delete If-Match=%q", r.Header.Get("If-Match"))
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == "MKCALENDAR" && r.URL.Path == "/caldav/alice/newcal/":
			body, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(body), "<d:displayname>New cal</d:displayname>") || r.Header.Get("Content-Type") == "" {
				t.Errorf("MKCALENDAR body=%q", body)
			}
			w.WriteHeader(http.StatusCreated)
		case r.Method == "PROPPATCH" && r.URL.Path == "/caldav/alice/fail/":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(207)
			_, _ = io.WriteString(w, wave4bMultistatusHeader+`
  <d:response><d:href>/caldav/alice/fail/</d:href><d:propstat><d:prop><d:displayname/></d:prop>
    <d:status>HTTP/1.1 403 Forbidden</d:status></d:propstat></d:response></d:multistatus>`)
		case r.Method == "PROPPATCH" && r.URL.Path == "/caldav/alice/cal1/":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(207)
			_, _ = io.WriteString(w, wave4bMultistatusHeader+`
  <d:response><d:href>/caldav/alice/cal1/</d:href><d:propstat><d:prop><d:displayname/></d:prop>
    <d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
		case r.Method == http.MethodDelete && r.URL.Path == "/caldav/alice/cal1/":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	cat := wave4bCatalog(wave4bConfig(srv.URL), srv.Client())

	calendars := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_calendars_list", map[string]any{}))
	if calendars["count"].(float64) != 1 {
		t.Fatalf("calendars=%v", calendars)
	}
	calendar := wave4bObject(t, wave4bArray(t, calendars, "calendars")[0])
	if calendar["path"] != "/caldav/alice/cal1/" || calendar["name"] != "Work" {
		t.Errorf("calendar=%v", calendar)
	}

	events := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_events_list", map[string]any{
		"start_date": "2026-12-01", "end_date": "2026-12-31",
	}))
	if events["count"].(float64) != 1 || events["calendars_queried"].(float64) != 1 {
		t.Fatalf("events=%v", events)
	}
	event := wave4bObject(t, wave4bArray(t, events, "events")[0])
	if event["summary"] != "Team sync" || event["dtstart"] != "20261205T090000Z" || event["uid"] != "ev-1" {
		t.Errorf("event=%v", event)
	}
	if !strings.Contains(lastReportBody, `name="VEVENT"`) || !strings.Contains(lastReportBody, `start="20261201T000000Z"`) {
		t.Errorf("calendar-query body=%q", lastReportBody)
	}

	found := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_events_find", map[string]any{
		"calendar_path": "/caldav/alice/cal1", "uid": "ev-1",
	}))
	if found["count"].(float64) != 1 {
		t.Fatalf("found=%v", found)
	}
	foundEvent := wave4bObject(t, wave4bArray(t, found, "events")[0])
	if foundEvent["resource_path"] != "/caldav/alice/cal1/ev1.ics" || foundEvent["etag"] != `"e1"` || foundEvent["calendar_path"] != "/caldav/alice/cal1/" {
		t.Errorf("found event=%v", foundEvent)
	}

	read := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_event_get", map[string]any{
		"resource_path": "/caldav/alice/cal1/ev1.ics",
	}))
	if read["etag"] != `"e1"` || !strings.Contains(read["content"].(string), "BEGIN:VCALENDAR") {
		t.Errorf("event get=%v", read)
	}

	created := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_event_create", map[string]any{
		"calendar_path": "/caldav/alice/cal1/", "summary": "New event", "start": "2026-12-06T10:00:00Z",
		"end": "2026-12-06T11:00:00Z", "description": "Line one, line two", "location": "Room 2",
		"uid": "ev-new", "resource_name": "new.ics",
	}))
	if created["created"] != true || created["resource_path"] != "/caldav/alice/cal1/ev-new.ics" || created["etag"] != `"new"` {
		t.Errorf("created=%v", created)
	}
	if putIfNoneMatch != "*" || !strings.Contains(putBody, "UID:ev-new") ||
		!strings.Contains(putBody, "SUMMARY:New event") || !strings.Contains(putBody, `DESCRIPTION:Line one\, line two`) {
		t.Errorf("event create PUT if-none-match=%q body=%q", putIfNoneMatch, putBody)
	}

	updated := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_event_update", map[string]any{
		"resource_path": "/caldav/alice/cal1/ev1.ics", "summary": "Updated sync", "etag": `"e1"`,
	}))
	if updated["updated"] != true || updated["etag"] != `"e2"` || putIfMatch != `"e1"` {
		t.Errorf("updated=%v if-match=%q", updated, putIfMatch)
	}
	if !strings.Contains(putBody, "SUMMARY:Updated sync") || !strings.Contains(putBody, "X-CUSTOM:keep") ||
		!strings.Contains(putBody, "UID:ev-1") {
		t.Errorf("event update body=%q", putBody)
	}

	deleted := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_event_delete", map[string]any{
		"resource_path": "/caldav/alice/cal1/ev1.ics", "etag": `"e2"`,
	}))
	if deleted["deleted"] != true {
		t.Errorf("deleted=%v", deleted)
	}

	createdCalendar := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_calendar_create", map[string]any{
		"collection_path": "/caldav/alice/newcal/", "display_name": "New cal",
	}))
	if createdCalendar["created"] != true || createdCalendar["requested_path"] != "/caldav/alice/newcal/" {
		t.Errorf("calendar create=%v", createdCalendar)
	}

	renamed := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_calendar_rename", map[string]any{
		"collection_path": "/caldav/alice/cal1/", "display_name": "Renamed",
	}))
	if renamed["updated"] != true {
		t.Errorf("renamed=%v", renamed)
	}
	failedRename := wave4bCall(t, cat, "oxicloud_calendar_rename", map[string]any{
		"collection_path": "/caldav/alice/fail/", "display_name": "Renamed",
	})
	if failedRename != "Error renaming OxiCloud calendar: ValueError: Refused: rename calendar was not applied; the server reported HTTP 403." {
		t.Errorf("failed rename=%q", failedRename)
	}

	deletedCalendar := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_calendar_delete", map[string]any{
		"collection_path": "/caldav/alice/cal1/",
	}))
	if deletedCalendar["deleted"] != true {
		t.Errorf("calendar delete=%v", deletedCalendar)
	}
	protected := wave4bCall(t, cat, "oxicloud_calendar_delete", map[string]any{
		"collection_path": "/caldav/alice",
	})
	if !strings.Contains(protected, "is the protected DAV root /caldav/alice/ and cannot be created, renamed or deleted.") {
		t.Errorf("protected=%q", protected)
	}
}

func TestOxiCloudCardDAV(t *testing.T) {
	vcf := "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:card-1\r\nFN:Alice Doe\r\nORG:Acme;Inc\r\nEMAIL:alice@example.com\r\nTEL:+1234\r\nNOTE:hello\\nworld\r\nEND:VCARD\r\n"
	var putBody, putIfMatch string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wave4bBasicAuth(t, r)
		switch {
		case r.Method == "PROPFIND" && r.URL.Path == "/carddav/alice/":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(207)
			_, _ = io.WriteString(w, wave4bMultistatusHeader+`
  <d:response><d:href>/carddav/alice/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>/carddav/alice/ab1/</d:href><d:propstat><d:prop><d:displayname>Personal</d:displayname>
    <d:resourcetype><d:collection/><card:addressbook/></d:resourcetype></d:prop></d:propstat></d:response>
</d:multistatus>`)
		case r.Method == "REPORT" && r.URL.Path == "/carddav/alice/ab1/":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(207)
			_, _ = io.WriteString(w, wave4bMultistatusHeader+`
  <d:response><d:href>/carddav/alice/ab1/card-1.vcf</d:href><d:propstat><d:prop>
    <d:getetag>"c1"</d:getetag><card:address-data>`+vcf+`</card:address-data>
  </d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>
</d:multistatus>`)
		case r.Method == http.MethodGet && r.URL.Path == "/carddav/alice/ab1/card-1.vcf":
			w.Header().Set("Content-Type", "text/vcard")
			w.Header().Set("ETag", `"c1"`)
			_, _ = io.WriteString(w, vcf)
		case r.Method == http.MethodPut && r.URL.Path == "/carddav/alice/ab1/new.vcf":
			body, _ := io.ReadAll(r.Body)
			putBody = string(body)
			if r.Header.Get("If-None-Match") != "*" {
				t.Errorf("contact create If-None-Match=%q", r.Header.Get("If-None-Match"))
			}
			w.Header().Set("ETag", `"new"`)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && r.URL.Path == "/carddav/alice/ab1/card-1.vcf":
			body, _ := io.ReadAll(r.Body)
			putBody = string(body)
			putIfMatch = r.Header.Get("If-Match")
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/api/address-books/ab1/contacts":
			if r.URL.Query().Get("limit") != "26" || r.URL.Query().Get("offset") != "0" {
				t.Errorf("contacts params=%v", r.URL.Query())
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{"id":"c1","uid":"card-1","full_name":"Alice Doe","organization":"Acme Inc","email":[{"email":"alice@example.com"}],"phone":[{"number":"+1234"}],"etag":"c1"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/address-books/ab1/groups":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{"id":"g1","name":"Friends","address_book_id":"ab1","members_count":2}]`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	cat := wave4bCatalog(wave4bConfig(srv.URL), srv.Client())

	books := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_addressbooks_list", map[string]any{}))
	book := wave4bObject(t, wave4bArray(t, books, "addressbooks")[0])
	if book["path"] != "/carddav/alice/ab1/" || book["id"] != "ab1" || book["name"] != "Personal" {
		t.Errorf("book=%v", book)
	}

	found := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_contacts_find", map[string]any{
		"addressbook_path": "/carddav/alice/ab1/", "query": "acme",
	}))
	if found["count"].(float64) != 1 {
		t.Fatalf("contacts=%v", found)
	}
	contact := wave4bObject(t, wave4bArray(t, found, "contacts")[0])
	if contact["resource_path"] != "/carddav/alice/ab1/card-1.vcf" || contact["etag"] != `"c1"` ||
		contact["name"] != "Alice Doe" || contact["org"] != "Acme Inc" {
		t.Errorf("contact=%v", contact)
	}
	if emails := contact["emails"].([]any); emails[0] != "alice@example.com" {
		t.Errorf("emails=%v", emails)
	}

	read := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_contact_get", map[string]any{
		"resource_path": "/carddav/alice/ab1/card-1.vcf",
	}))
	if read["etag"] != `"c1"` || !strings.Contains(read["content"].(string), "BEGIN:VCARD") {
		t.Errorf("contact get=%v", read)
	}

	created := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_contact_create", map[string]any{
		"addressbook_path": "/carddav/alice/ab1/", "name": "Bob, Smith", "email": "bob@example.com",
		"uid": "card-new", "resource_name": "new.vcf",
	}))
	if created["created"] != true || created["resource_path"] != "/carddav/alice/ab1/card-new.vcf" || created["etag"] != `"new"` {
		t.Errorf("contact created=%v", created)
	}
	if !strings.Contains(putBody, "FN:Bob\\, Smith") || !strings.Contains(putBody, "UID:card-new") {
		t.Errorf("contact create body=%q", putBody)
	}

	updated := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_contact_update", map[string]any{
		"resource_path": "/carddav/alice/ab1/card-1.vcf", "phone": "+9999", "etag": `"c1"`,
	}))
	if updated["updated"] != true || putIfMatch != `"c1"` {
		t.Errorf("contact update=%v if-match=%q", updated, putIfMatch)
	}
	if !strings.Contains(putBody, "FN:Alice Doe") || !strings.Contains(putBody, "TEL:+9999") || !strings.Contains(putBody, "ORG:Acme;Inc") ||
		strings.Index(putBody, "TEL:+9999") > strings.Index(putBody, "FN:Alice Doe") {
		t.Errorf("contact update body=%q", putBody)
	}

	listed := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_contacts_list", map[string]any{
		"addressbook_path": "/carddav/alice/ab1/", "limit": 25,
	}))
	if listed["count"].(float64) != 1 || listed["books_queried"].(float64) != 1 || listed["total"] != nil {
		t.Errorf("contacts list=%v", listed)
	}
	listedContact := wave4bObject(t, wave4bArray(t, listed, "contacts")[0])
	if listedContact["resource_path"] != "/carddav/ab1/card-1.vcf" || listedContact["etag"] != `"c1"` ||
		listedContact["addressbook_path"] != "/carddav/alice/ab1/" {
		t.Errorf("listed contact=%v", listedContact)
	}

	groups := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_contact_groups_list", map[string]any{
		"addressbook_path": "/carddav/alice/ab1/",
	}))
	if groups["count"].(float64) != 1 || groups["total"].(float64) != 1 {
		t.Fatalf("groups=%v", groups)
	}
	group := wave4bObject(t, wave4bArray(t, groups, "groups")[0])
	if group["id"] != "g1" || group["name"] != "Friends" || group["addressbook_path"] != "/carddav/alice/ab1/" {
		t.Errorf("group=%v", group)
	}

	missingGroup := wave4bCall(t, cat, "oxicloud_contacts_list", map[string]any{
		"addressbook_path": "/carddav/alice/ab1/", "group": "Nope",
	})
	if !strings.Contains(missingGroup, "contact group 'Nope' was not found; available groups: Friends") {
		t.Errorf("missing group=%q", missingGroup)
	}
}

func TestOxiCloudRESTSharesAndTrash(t *testing.T) {
	var createBody map[string]any
	var trashQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wave4bBasicAuth(t, r)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/shares":
			query := r.URL.Query()
			w.Header().Set("Content-Type", "application/json")
			if query.Get("item_id") != "" {
				if query.Get("item_id") != "11111111-1111-1111-1111-111111111111" || query.Get("item_type") != "file" || query.Get("page") != "" {
					t.Errorf("item share query=%v", query)
				}
				_, _ = io.WriteString(w, `[{"id":"s1","item_id":"11111111-1111-1111-1111-111111111111","item_type":"file","url":"https://share/1"}]`)
				return
			}
			if query.Get("page") != "1" || query.Get("per_page") != "3" {
				t.Errorf("shares query=%v", query)
			}
			_, _ = io.WriteString(w, `[{"id":"s1","item_id":"i1","item_name":"one.txt","item_type":"file","token":"t1","url":"https://share/1","has_password":false,"access_count":2},{"id":"s2","item_id":"i2","item_name":"two.txt","item_type":"file","token":"t2","url":"https://share/2"},{"id":"s3","item_id":"i3","item_name":"three.txt","item_type":"file","token":"t3","url":"https://share/3"}]`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/shares":
			if err := json.NewDecoder(r.Body).Decode(&createBody); err != nil {
				t.Errorf("share body: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":"s9","url":"https://share/9"}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/shares/22222222-2222-2222-2222-222222222222":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/api/trash/resources":
			trashQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"items":[{"id":"t1","name":"old.txt","resource_type":"file"}],"next_cursor":"cursor-2"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/trash/33333333-3333-3333-3333-333333333333/restore":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"33333333-3333-3333-3333-333333333333","restored":true}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/trash/empty":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	cat := wave4bCatalog(wave4bConfig(srv.URL), srv.Client())

	shares := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_shares_list", map[string]any{"limit": 2}))
	if shares["count"].(float64) != 2 || shares["has_more"] != true || shares["next_page"].(float64) != 2 {
		t.Errorf("shares=%v", shares)
	}
	firstShare := wave4bObject(t, wave4bArray(t, shares, "shares")[0])
	if firstShare["id"] != "s1" || firstShare["url"] != "https://share/1" || firstShare["access_count"].(float64) != 2 {
		t.Errorf("share=%v", firstShare)
	}

	itemShares := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_shares_list", map[string]any{
		"item_id": "11111111-1111-1111-1111-111111111111", "item_type": "file",
	}))
	if itemShares["has_more"] != false || itemShares["count"].(float64) != 1 {
		t.Errorf("item shares=%v", itemShares)
	}
	badItemType := wave4bCall(t, cat, "oxicloud_shares_list", map[string]any{
		"item_id": "11111111-1111-1111-1111-111111111111", "item_type": "folderish",
	})
	if badItemType != "Error listing OxiCloud shares: ValueError: item_type must be 'file' or 'folder' when item_id is given." {
		t.Errorf("bad item type=%q", badItemType)
	}

	created := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_share_create", map[string]any{
		"item_id": "i1", "item_type": "FILE", "item_name": "one.txt", "password": "pw",
		"expires_at": "1893456000", "max_downloads": 3,
	}))
	if created["created"] != true || created["id"] != "s9" || created["url"] != "https://share/9" {
		t.Errorf("created share=%v", created)
	}
	if createBody["item_type"] != "file" || createBody["password"] != "pw" ||
		createBody["expires_at"].(float64) != 1893456000 || createBody["max_downloads"].(float64) != 3 {
		t.Errorf("create body=%v", createBody)
	}
	rawValidation := wave4bCall(t, cat, "oxicloud_share_create", map[string]any{"item_id": "i1", "item_type": "nope"})
	if rawValidation != "Error creating OxiCloud share: item_type must be 'file' or 'folder'." {
		t.Errorf("raw validation=%q", rawValidation)
	}
	negative := wave4bCall(t, cat, "oxicloud_share_create", map[string]any{
		"item_id": "i1", "item_type": "file", "max_downloads": -1,
	})
	if negative != "Error creating OxiCloud share: max_downloads must be a non-negative integer (0 = unlimited)." {
		t.Errorf("negative downloads=%q", negative)
	}

	badShareID := wave4bCall(t, cat, "oxicloud_share_delete", map[string]any{"share_id": "not-a-uuid"})
	if badShareID != "Error deleting OxiCloud share: share_id must be a share UUID." {
		t.Errorf("bad share id=%q", badShareID)
	}
	deletedShare := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_share_delete", map[string]any{
		"share_id": "22222222-2222-2222-2222-222222222222",
	}))
	if deletedShare["deleted"] != true || deletedShare["id"] != "22222222-2222-2222-2222-222222222222" {
		t.Errorf("deleted share=%v", deletedShare)
	}

	trash := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_trash_items_list", map[string]any{
		"limit": 10, "cursor": "cur-1", "order_by": "name", "resource_types": "FILE,folder", "reverse": true,
	}))
	if trash["count"].(float64) != 1 || trash["has_more"] != true || trash["next_cursor"] != "cursor-2" || trash["cursor"] != "cur-1" {
		t.Errorf("trash=%v", trash)
	}
	for _, fragment := range []string{"limit=10", "cursor=cur-1", "order_by=name", "resource_types=file%2Cfolder", "reverse=true"} {
		if !strings.Contains(trashQuery, fragment) {
			t.Errorf("trash query %q missing %q", trashQuery, fragment)
		}
	}
	badOrder := wave4bCall(t, cat, "oxicloud_trash_items_list", map[string]any{"order_by": "created_at"})
	if badOrder != "Error listing OxiCloud trash: ValueError: order_by must be one of: expires_at, trashed_at, name, type, size." {
		t.Errorf("bad order=%q", badOrder)
	}
	badTypes := wave4bCall(t, cat, "oxicloud_trash_items_list", map[string]any{"resource_types": "file,image"})
	if badTypes != "Error listing OxiCloud trash: ValueError: resource_types must be 'file', 'folder' or 'file,folder'." {
		t.Errorf("bad types=%q", badTypes)
	}

	badTrashID := wave4bCall(t, cat, "oxicloud_trash_item_restore", map[string]any{"trash_id": "x"})
	if badTrashID != "Error restoring OxiCloud trash item: trash_id must be a trashed item UUID." {
		t.Errorf("bad trash id=%q", badTrashID)
	}
	restored := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_trash_item_restore", map[string]any{
		"trash_id": "33333333-3333-3333-3333-333333333333",
	}))
	if restored["restored"] != true || restored["id"] != "33333333-3333-3333-3333-333333333333" {
		t.Errorf("restored=%v", restored)
	}
	emptied := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_trash_empty", map[string]any{}))
	if emptied["emptied"] != true {
		t.Errorf("emptied=%v", emptied)
	}
}

func TestOxiCloudTransferInfo(t *testing.T) {
	cat := wave4bCatalog(wave4bConfig("http://example.invalid"), nil)
	info := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_file_transfer_info_get", map[string]any{
		"path": "docs/report.txt",
	}))
	if info["path"] != "/docs/report.txt" || info["endpoint"] != "/mcp/pim/files/docs/report.txt" {
		t.Errorf("transfer info=%v", info)
	}
	if info["max_upload_bytes"].(float64) != float64(512*1024*1024) {
		t.Errorf("max upload=%v", info["max_upload_bytes"])
	}
	if _, ok := info["openwebui_companion"].(map[string]any); !ok {
		t.Errorf("companion=%v", info["openwebui_companion"])
	}

	tool, _ := cat.Get("oxicloud_file_transfer_info_get")
	if _, err := tool.Handler(wave4bContext("alice@example.com"), map[string]any{"path": "../../etc/passwd"}); err == nil ||
		!strings.Contains(err.Error(), "path contains path traversal segments.") {
		t.Errorf("transfer traversal: %v", err)
	}
}

func TestOxiCloudPerUserRootsAndUnsafeInputs(t *testing.T) {
	var propfinds atomic.Int32
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PROPFIND" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		propfinds.Add(1)
		username, _, _ := r.BasicAuth()
		seen = append(seen, username+" "+r.URL.Path)
		leaf := ""
		switch r.URL.Path {
		case "/caldav/alice/":
			leaf = "alice"
		case "/caldav/bob/":
			leaf = "bob"
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(207)
		_, _ = io.WriteString(w, wave4bMultistatusHeader+`
  <d:response><d:href>/caldav/`+leaf+`/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop></d:propstat></d:response>
  <d:response><d:href>/caldav/`+leaf+`/personal/</d:href><d:propstat><d:prop><d:displayname>Personal</d:displayname>
    <d:resourcetype><d:collection/><c:calendar/></d:resourcetype></d:prop></d:propstat></d:response>
</d:multistatus>`)
	}))
	defer srv.Close()
	cfg := wave4bConfig(srv.URL)
	cfg.Services["oxicloud"]["webdav_max_bytes"] = 4096
	cfg.Users["bob@example.com"] = map[string]map[string]any{
		"oxicloud": {"username": "bob", "app_password": "bob-app-password"},
	}
	cat := wave4bCatalog(cfg, srv.Client())

	alice := wave4bJSON(t, wave4bCall(t, cat, "oxicloud_calendars_list", map[string]any{}))
	if alice["calendars"].([]any)[0].(map[string]any)["path"] != "/caldav/alice/personal/" {
		t.Errorf("alice calendars=%v", alice)
	}
	bobTool, _ := cat.Get("oxicloud_calendars_list")
	bobValue, err := bobTool.Handler(wave4bContext("bob@example.com"), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	bob := wave4bJSON(t, bobValue.(string))
	if bob["calendars"].([]any)[0].(map[string]any)["path"] != "/caldav/bob/personal/" {
		t.Errorf("bob calendars=%v", bob)
	}
	if fmt.Sprint(seen) != "[alice /caldav/alice/ bob /caldav/bob/]" {
		t.Errorf("discovery roots=%v", seen)
	}

	writesBefore := propfinds.Load()
	cases := []struct {
		tool      string
		args      map[string]any
		fragments []string
	}{
		{
			tool:      "oxicloud_event_create",
			args:      map[string]any{"calendar_path": "https://evil.example.com/caldav/x/", "summary": "x", "start": "2026-12-01"},
			fragments: []string{"must be a DAV path, not an absolute URL"},
		},
		{
			tool:      "oxicloud_event_create",
			args:      map[string]any{"calendar_path": "/caldav/alice/personal/%2e%2e/other/", "summary": "x", "start": "2026-12-01"},
			fragments: []string{"path traversal segments"},
		},
		{
			tool:      "oxicloud_event_delete",
			args:      map[string]any{"resource_path": "/caldav/alice/personal/%2e%2e/e1.ics"},
			fragments: []string{"path traversal segments"},
		},
		{
			tool:      "oxicloud_event_delete",
			args:      map[string]any{"resource_path": "/caldav/alice/personal/e1.ics?x=1"},
			fragments: []string{"must not contain a query string or fragment"},
		},
		{
			tool:      "oxicloud_file_text_create",
			args:      map[string]any{"path": "notes/bad\r\nX-Injected: yes.md", "content": "x"},
			fragments: []string{"forbidden control characters"},
		},
		{
			tool:      "oxicloud_file_text_create",
			args:      map[string]any{"path": "notes/%0d%0aX.md", "content": "x"},
			fragments: []string{"contains forbidden characters"},
		},
		{
			tool:      "oxicloud_file_text_create",
			args:      map[string]any{"path": "notes/%2e%2e/secret.md", "content": "x"},
			fragments: []string{"path traversal segments"},
		},
		{
			tool:      "oxicloud_file_text_create",
			args:      map[string]any{"path": "notes/data.md", "content": "ok\x00bad"},
			fragments: []string{"binary control characters"},
		},
		{
			tool:      "oxicloud_file_text_create",
			args:      map[string]any{"path": "notes/big.md", "content": strings.Repeat("X", 5000)},
			fragments: []string{"exceeds"},
		},
		{
			tool:      "oxicloud_file_text_create",
			args:      map[string]any{"path": "photos/cat.png", "content": "not an image"},
			fragments: []string{"not an allowed text file extension"},
		},
		{
			tool:      "oxicloud_file_text_update",
			args:      map[string]any{"path": "notes/todo.md", "content": ""},
			fragments: []string{"must not be empty"},
		},
	}
	for _, tc := range cases {
		output := wave4bCall(t, cat, tc.tool, tc.args)
		for _, fragment := range tc.fragments {
			if !strings.Contains(output, fragment) {
				t.Errorf("%s %v: output %q missing %q", tc.tool, tc.args, output, fragment)
			}
		}
	}
	if propfinds.Load() != writesBefore {
		t.Fatalf("unsafe input reached upstream: %d extra requests", propfinds.Load()-writesBefore)
	}
}
