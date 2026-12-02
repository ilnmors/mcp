package services

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/crypto"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
)

const (
	wave1Alice = "alice@example.test"
	wave1Bob   = "bob@example.test"
	wave1Admin = "ops@example.test"
	wave1UUID  = "11111111-2222-3333-4444-555555555555"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func wave1Config() *config.AppConfig {
	cfg := config.DefaultAppConfig()
	cfg.Server.DefaultMaxChars = 6000
	cfg.Server.HTTPTimeoutSeconds = 5
	return cfg
}

func wave1Context(email, role string) context.Context {
	return reqctx.WithUser(context.Background(), reqctx.RequestUser{Email: email, Role: role})
}

func wave1AdminCtx() context.Context { return wave1Context(wave1Admin, reqctx.RoleAdmin) }
func wave1UserCtx() context.Context  { return wave1Context(wave1Alice, reqctx.RoleUser) }

func wave1RegisterAll(cat *catalog.Catalog, cfg *config.AppConfig, credStore store.CredentialStore, client *http.Client) *catalog.Catalog {
	cat = RegisterPrometheus(cat, cfg, credStore, client)
	cat = RegisterLoki(cat, cfg, credStore, client)
	cat = RegisterLinkding(cat, cfg, credStore, client)
	cat = RegisterReadur(cat, cfg, credStore, client)
	return cat
}

func wave1Run(t *testing.T, cat *catalog.Catalog, ctx context.Context, name string, args map[string]any) (string, error) {
	t.Helper()
	tool, ok := cat.Get(name)
	if !ok {
		t.Fatalf("tool %q is not registered", name)
	}
	if tool.Handler == nil {
		t.Fatalf("tool %q has no handler", name)
	}
	raw, err := tool.Handler(ctx, args)
	if err != nil {
		return "", err
	}
	switch typed := raw.(type) {
	case string:
		return typed, nil
	case nil:
		return "", nil
	default:
		encoded, marshalErr := json.Marshal(typed)
		if marshalErr != nil {
			t.Fatalf("marshal %s result: %v", name, marshalErr)
		}
		return string(encoded), nil
	}
}

func wave1MustRun(t *testing.T, cat *catalog.Catalog, ctx context.Context, name string, args map[string]any) string {
	t.Helper()
	text, err := wave1Run(t, cat, ctx, name, args)
	if err != nil {
		t.Fatalf("%s returned error: %v", name, err)
	}
	return text
}

func wave1Object(t *testing.T, text string) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatalf("not a JSON object: %v\n%s", err, text)
	}
	return value
}

func wave1Array(t *testing.T, value any) []any {
	t.Helper()
	array, ok := value.([]any)
	if !ok {
		t.Fatalf("not an array: %#v", value)
	}
	return array
}

func wave1Number(t *testing.T, value any) float64 {
	t.Helper()
	number, ok := value.(float64)
	if !ok {
		t.Fatalf("not a number: %#v", value)
	}
	return number
}

type wave1Request struct {
	Method  string
	Path    string
	Query   url.Values
	Header  http.Header
	Body    string
	RawPath string
}

type wave1Recorder struct {
	mu       sync.Mutex
	requests []wave1Request
}

func (r *wave1Recorder) add(request *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, wave1Request{
		Method:  request.Method,
		Path:    request.URL.Path,
		Query:   cloneValues(request.URL.Query()),
		Header:  request.Header.Clone(),
		RawPath: request.URL.String(),
	})
}

func (r *wave1Recorder) addBody(request *http.Request, body []byte) {
	r.add(request)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests[len(r.requests)-1].Body = string(body)
}

func (r *wave1Recorder) all() []wave1Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]wave1Request(nil), r.requests...)
}

func (r *wave1Recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.requests)
}

func (r *wave1Recorder) last() wave1Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.requests) == 0 {
		return wave1Request{}
	}
	return r.requests[len(r.requests)-1]
}

func cloneValues(values url.Values) url.Values {
	out := make(url.Values, len(values))
	for key, items := range values {
		out[key] = append([]string(nil), items...)
	}
	return out
}

func wave1JSONResponse(t *testing.T, body any) *httptest.Server {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(encoded)
	}))
}

func wave1CredentialStore(t *testing.T) *store.MemoryCredentialStore {
	t.Helper()
	keyring, err := crypto.NewKeyRing(strings.Repeat("wave1-test-secret-", 3))
	if err != nil {
		t.Fatalf("keyring: %v", err)
	}
	memory := store.NewMemoryCredentialStore(keyring)
	if err := memory.Initialize(context.Background()); err != nil {
		t.Fatalf("initialize store: %v", err)
	}
	t.Cleanup(memory.Close)
	return memory
}

// ---------------------------------------------------------------------------
// Catalog metadata
// ---------------------------------------------------------------------------

func TestWave1CatalogContainsEveryToolWithAnnotations(t *testing.T) {
	cfg := wave1Config()
	cfg.Services = map[string]map[string]any{
		"prometheus": {"base_url": "http://prometheus.invalid"},
		"loki":       {"base_url": "http://loki.invalid", "excluded_units": []any{"vaultwarden"}},
		"linkding":   {"base_url": "http://linkding.invalid"},
		"readur":     {"base_url": "http://readur.invalid"},
	}
	cfg.Users = map[string]map[string]map[string]any{
		wave1Alice: {"linkding": {"token": "ld"}, "readur": {"api_key": "rd"}},
	}
	cat := wave1RegisterAll(catalog.NewCatalog(), cfg, nil, nil)

	expected := map[string]int{"prometheus": 10, "loki": 4, "linkding": 15, "readur": 20}
	counts := map[string]int{}
	for _, tool := range cat.List() {
		counts[tool.ServiceName()]++
		if tool.Name == "" || tool.Description == "" {
			t.Fatalf("tool metadata incomplete: %#v", tool)
		}
		var schema map[string]any
		if err := json.Unmarshal(tool.Schema(), &schema); err != nil {
			t.Fatalf("%s: invalid schema: %v", tool.Name, err)
		}
		if schema["type"] != "object" {
			t.Fatalf("%s: schema type = %v", tool.Name, schema["type"])
		}
	}
	for service, want := range expected {
		if counts[service] != want {
			t.Fatalf("%s tools = %d, want %d", service, counts[service], want)
		}
	}

	exactNames := map[string][]string{
		"prometheus": {
			"prometheus_query", "prometheus_alerts_list", "prometheus_down_targets_list",
			"prometheus_range_query", "prometheus_labels_list", "prometheus_label_values_list",
			"prometheus_series_list", "prometheus_snapshot_create", "prometheus_series_delete",
			"prometheus_tombstones_clean",
		},
		"loki": {"loki_errors_query", "loki_logs_query", "loki_logql_query", "loki_logs_write"},
		"linkding": {
			"linkding_bookmarks_search", "linkding_tags_list", "linkding_bookmark_get",
			"linkding_bookmark_create", "linkding_bookmark_update", "linkding_bookmark_delete",
			"linkding_bundles_list", "linkding_bundle_get", "linkding_bundle_create",
			"linkding_bundle_update", "linkding_bundle_delete", "linkding_bookmark_assets_list",
			"linkding_bookmark_asset_get", "linkding_bookmark_asset_delete",
			"linkding_asset_transfer_info_get",
		},
		"readur": {
			"readur_documents_list", "readur_documents_search", "readur_documents_enhanced_search",
			"readur_search_facets_get", "readur_document_get", "readur_document_delete",
			"readur_document_ocr_text_get", "readur_document_ocr_retry",
			"readur_document_retry_history_get", "readur_labels_list", "readur_label_create",
			"readur_label_update", "readur_label_delete", "readur_document_labels_list",
			"readur_document_labels_set", "readur_document_label_add",
			"readur_document_label_remove", "readur_ocr_languages_list",
			"readur_document_transfer_info_get", "readur_thumbnail_transfer_info_get",
		},
	}
	for service, names := range exactNames {
		for _, name := range names {
			tool, ok := cat.Get(name)
			if !ok {
				t.Fatalf("%s tool %q missing", service, name)
			}
			if tool.ServiceName() != service {
				t.Fatalf("%s service = %q", name, tool.ServiceName())
			}
		}
	}

	annotations := []struct {
		name                    string
		read, destructive, idem bool
		open                    bool
	}{
		{"prometheus_query", true, false, true, false},
		{"prometheus_range_query", true, false, true, false},
		{"prometheus_series_delete", false, true, true, false},
		{"prometheus_snapshot_create", false, false, false, false},
		{"loki_errors_query", true, false, true, false},
		{"loki_logql_query", true, false, true, false},
		{"loki_logs_write", false, false, false, false},
		{"linkding_bookmarks_search", true, false, true, true},
		{"linkding_bookmark_create", false, true, false, true},
		{"linkding_bookmark_update", false, true, true, true},
		{"linkding_bookmark_delete", false, true, true, true},
		{"linkding_asset_transfer_info_get", true, false, true, true},
		{"readur_documents_list", true, false, true, true},
		{"readur_label_create", false, false, false, true},
		{"readur_label_update", false, true, true, true},
		{"readur_document_delete", false, true, true, true},
		{"readur_document_label_add", false, false, true, true},
		{"readur_document_transfer_info_get", true, false, true, true},
	}
	for _, want := range annotations {
		tool, ok := cat.Get(want.name)
		if !ok {
			t.Fatalf("%s missing", want.name)
		}
		if tool.ReadOnly != want.read || tool.Destructive != want.destructive || tool.Idempotent != want.idem || tool.OpenWorld != want.open {
			t.Fatalf("%s annotations = read:%v destructive:%v idempotent:%v open:%v", want.name, tool.ReadOnly, tool.Destructive, tool.Idempotent, tool.OpenWorld)
		}
		if tool.Access() != map[bool]string{true: catalog.AccessRead, false: catalog.AccessWrite}[want.read] {
			t.Fatalf("%s access = %s", want.name, tool.Access())
		}
	}
}

func TestWave1DisabledRegistrationReturnsInputCatalog(t *testing.T) {
	cfg := wave1Config()
	cat := catalog.NewCatalog(catalog.ToolDef{Name: "seed_tool", ReadOnly: true, Handler: func(context.Context, map[string]any) (any, error) { return "", nil }})
	before := cat.Len()
	if got := RegisterPrometheus(cat, cfg, nil, nil); got.Len() != before {
		t.Fatalf("prometheus registered without base_url")
	}
	if got := RegisterLoki(cat, cfg, nil, nil); got.Len() != before {
		t.Fatalf("loki registered without base_url")
	}
	if got := RegisterLinkding(cat, cfg, nil, nil); got.Len() != before {
		t.Fatalf("linkding registered without base_url")
	}
	if got := RegisterReadur(cat, cfg, nil, nil); got.Len() != before {
		t.Fatalf("readur registered without base_url")
	}

	cfg.Services = map[string]map[string]any{
		"linkding": {"base_url": "http://linkding.invalid"},
		"readur":   {"base_url": "http://readur.invalid"},
	}
	if got := RegisterLinkding(cat, cfg, nil, nil); got.Len() != before {
		t.Fatalf("linkding registered without any user credential")
	}
	if got := RegisterReadur(cat, cfg, nil, nil); got.Len() != before {
		t.Fatalf("readur registered without any user credential")
	}
}

// ---------------------------------------------------------------------------
// Prometheus
// ---------------------------------------------------------------------------

func TestWave1PrometheusReads(t *testing.T) {
	recorder := &wave1Recorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.add(r)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/query":
			results := make([]any, 0, 45)
			for i := 0; i < 45; i++ {
				results = append(results, map[string]any{"metric": map[string]any{"i": i}, "value": []any{1, "1"}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"resultType": "vector", "result": results}})
		case "/api/v1/alerts":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"alerts": []any{
				map[string]any{"state": "pending", "labels": map[string]any{"alertname": "CPU"}},
				map[string]any{"state": "firing", "labels": map[string]any{"alertname": "CPU"}},
				map[string]any{"state": "firing", "labels": map[string]any{"alertname": "Disk"}},
			}}})
		case "/api/v1/targets":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"activeTargets": []any{
				map[string]any{"labels": map[string]any{"job": "node", "instance": "vmm"}, "health": "up"},
				map[string]any{"labels": map[string]any{"job": "blackbox", "instance": "test"}, "health": "down", "lastError": "timeout"},
			}}})
		case "/api/v1/query_range", "/api/v1/labels", "/api/v1/label/job/values", "/api/v1/series":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{
				"resultType": "matrix",
				"result":     []any{map[string]any{"metric": map[string]any{"job": "lab"}, "values": []any{[]any{0, "1"}}}},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	cfg := wave1Config()
	cfg.Services = map[string]map[string]any{"prometheus": {"base_url": upstream.URL}}
	cat := RegisterPrometheus(catalog.NewCatalog(), cfg, nil, upstream.Client())

	body := wave1Object(t, wave1MustRun(t, cat, wave1AdminCtx(), "prometheus_query", map[string]any{"promql": "up"}))
	if body["resultType"] != "vector" || wave1Number(t, body["count"]) != 40 {
		t.Fatalf("unexpected query result: %#v", body)
	}
	if got := len(wave1Array(t, body["result"])); got != 40 {
		t.Fatalf("result rows = %d, want 40", got)
	}

	body = wave1Object(t, wave1MustRun(t, cat, wave1AdminCtx(), "prometheus_alerts_list", map[string]any{"state": "firing", "alertname": "CPU"}))
	if wave1Number(t, body["count"]) != 1 {
		t.Fatalf("alert count = %v", body["count"])
	}
	alert := wave1Object(t, mustJSON(t, wave1Array(t, body["alerts"])[0]))
	if alert["state"] != "firing" {
		t.Fatalf("alert = %#v", alert)
	}

	body = wave1Object(t, wave1MustRun(t, cat, wave1AdminCtx(), "prometheus_down_targets_list", nil))
	if wave1Number(t, body["total_active"]) != 2 || wave1Number(t, body["down_count"]) != 1 {
		t.Fatalf("targets = %#v", body)
	}
	down := wave1Object(t, mustJSON(t, wave1Array(t, body["down"])[0]))
	if down["job"] != "blackbox" || down["instance"] != "test" || down["lastError"] != "timeout" {
		t.Fatalf("down target = %#v", down)
	}

	body = wave1Object(t, wave1MustRun(t, cat, wave1AdminCtx(), "prometheus_range_query", map[string]any{
		"promql": "up", "start": "0", "end": "60", "step_seconds": 60, "limit": 500,
	}))
	data := wave1Object(t, mustJSON(t, body["data"]))
	if data["resultType"] != "matrix" {
		t.Fatalf("range data = %#v", data)
	}
	last := recorder.last()
	if last.Query.Get("step") != "60" || last.Query.Get("limit") != "100" || last.Query.Get("start") != "0" || last.Query.Get("end") != "60" {
		t.Fatalf("range query params = %#v", last.Query)
	}

	for _, name := range []string{"prometheus_labels_list", "prometheus_label_values_list", "prometheus_series_list"} {
		args := map[string]any{"selectors": []string{`up{job="lab"}`}, "start": "0", "limit": 10}
		if name == "prometheus_label_values_list" {
			args["label"] = "job"
		}
		text := wave1MustRun(t, cat, wave1AdminCtx(), name, args)
		if !strings.Contains(text, `"status": "success"`) {
			t.Fatalf("%s did not return upstream body: %s", name, text)
		}
		last = recorder.last()
		if got := last.Query["match[]"]; len(got) != 1 || got[0] != `up{job="lab"}` {
			t.Fatalf("%s match[] = %#v", name, got)
		}
		if last.Query.Get("limit") != "10" || last.Query.Get("start") != "0" {
			t.Fatalf("%s params = %#v", name, last.Query)
		}
	}
	if got := recorder.last(); !strings.HasSuffix(got.Path, "/api/v1/series") {
		t.Fatalf("series path = %s", got.Path)
	}

	requestsBeforeInvalid := recorder.count()
	invalid := []struct {
		name string
		args map[string]any
		want string
	}{
		{"prometheus_range_query", map[string]any{"promql": "up", "start": "60", "end": "0"}, "end must not precede start"},
		{"prometheus_range_query", map[string]any{"promql": "up", "start": "0", "end": "60", "step_seconds": 0}, "step_seconds must be finite and positive"},
		{"prometheus_range_query", map[string]any{"promql": "up", "start": "0", "end": "100000", "step_seconds": 1}, "at most 1000 points"},
		{"prometheus_range_query", map[string]any{"promql": "up", "start": "2026-11-30", "end": "60"}, "timezone"},
		{"prometheus_range_query", map[string]any{"promql": "  ", "start": "0", "end": "60"}, "nonempty PromQL"},
		{"prometheus_labels_list", map[string]any{"selectors": make([]string, 21)}, "at most 20"},
		{"prometheus_label_values_list", map[string]any{"label": "../series"}, "invalid label name"},
		{"prometheus_series_list", map[string]any{"selectors": []string{}}, "at least one selector"},
		{"prometheus_alerts_list", map[string]any{"state": "unknown"}, "state must be firing"},
	}
	for _, item := range invalid {
		text := wave1MustRun(t, cat, wave1AdminCtx(), item.name, item.args)
		if !strings.Contains(text, item.want) {
			t.Fatalf("%s invalid args = %s, want substrings %q", item.name, text, item.want)
		}
	}
	if recorder.count() != requestsBeforeInvalid {
		t.Fatalf("invalid arguments reached upstream: %d -> %d", requestsBeforeInvalid, recorder.count())
	}

	if _, err := wave1Run(t, cat, wave1UserCtx(), "prometheus_query", map[string]any{"promql": "up"}); !errors.Is(err, reqctx.ErrPermissionDenied) {
		t.Fatalf("non-admin prometheus_query error = %v", err)
	}
}

func TestWave1PrometheusAdminWrites(t *testing.T) {
	recorder := &wave1Recorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.add(r)
		switch r.URL.Path {
		case "/api/v1/admin/tsdb/snapshot":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"name": "snapshot-1"}})
		case "/api/v1/admin/tsdb/delete_series":
			w.WriteHeader(http.StatusNoContent)
		case "/api/v1/admin/tsdb/clean_tombstones":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	cfg := wave1Config()
	cfg.Services = map[string]map[string]any{"prometheus": {"base_url": upstream.URL}}
	cat := RegisterPrometheus(catalog.NewCatalog(), cfg, nil, upstream.Client())

	snapshot := wave1MustRun(t, cat, wave1AdminCtx(), "prometheus_snapshot_create", map[string]any{"skip_head": true})
	if !strings.Contains(snapshot, "snapshot-1") {
		t.Fatalf("snapshot = %s", snapshot)
	}
	if recorder.last().Query.Get("skip_head") != "true" || recorder.last().Method != http.MethodPost {
		t.Fatalf("snapshot request = %#v", recorder.last())
	}

	deleted := wave1Object(t, wave1MustRun(t, cat, wave1AdminCtx(), "prometheus_series_delete", map[string]any{
		"selectors": []string{`up{job="test"}`, "test_metric"}, "start": "1", "end": "2",
	}))
	if deleted["success"] != true {
		t.Fatalf("delete result = %#v", deleted)
	}
	last := recorder.last()
	if got := last.Query["match[]"]; len(got) != 2 || got[0] != `up{job="test"}` || got[1] != "test_metric" {
		t.Fatalf("delete match[] = %#v", got)
	}
	if last.Query.Get("start") != "1" || last.Query.Get("end") != "2" {
		t.Fatalf("delete params = %#v", last.Query)
	}

	tombstones := wave1MustRun(t, cat, wave1AdminCtx(), "prometheus_tombstones_clean", nil)
	if !strings.Contains(tombstones, "enable --web.enable-admin-api") {
		t.Fatalf("tombstones = %s", tombstones)
	}

	before := recorder.count()
	for _, args := range []map[string]any{
		{"selectors": []string{}, "start": "1", "end": "2"},
		{"selectors": []string{"up"}, "start": " ", "end": "2"},
	} {
		text := wave1MustRun(t, cat, wave1AdminCtx(), "prometheus_series_delete", args)
		if !strings.Contains(text, "Error: provide 1..20") && !strings.Contains(text, "Error: explicit start and end") {
			t.Fatalf("series delete validation = %s", text)
		}
	}
	if recorder.count() != before {
		t.Fatalf("invalid deletes reached upstream")
	}
	if _, err := wave1Run(t, cat, wave1UserCtx(), "prometheus_snapshot_create", nil); !errors.Is(err, reqctx.ErrPermissionDenied) {
		t.Fatalf("non-admin snapshot error = %v", err)
	}
}

// ---------------------------------------------------------------------------
// Loki
// ---------------------------------------------------------------------------

func TestWave1LokiExcludedUnitsOnEverySelector(t *testing.T) {
	recorder := &wave1Recorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.add(r)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{
			"resultType": "streams",
			"result": []any{
				map[string]any{"stream": map[string]any{"host": "infra", "unit": "caddy"}, "values": []any{
					[]any{"1700000000000000000", "ERROR upstream timeout"},
					[]any{"1700000000000000001", strings.Repeat("x", 500)},
				}},
				map[string]any{"stream": map[string]any{"host": "infra", "container_name": "nginx"}, "values": []any{
					[]any{"1700000000000000002", "plain line"},
				}},
			},
		}})
	}))
	defer upstream.Close()

	cfg := wave1Config()
	cfg.Services = map[string]map[string]any{
		"loki": {"base_url": upstream.URL, "tenant": "lab", "excluded_units": []any{"vaultwarden"}},
	}
	cat := RegisterLoki(catalog.NewCatalog(), cfg, nil, upstream.Client())

	text := wave1MustRun(t, cat, wave1AdminCtx(), "loki_errors_query", map[string]any{"host": "infra", "unit": "caddy"})
	body := wave1Object(t, text)
	logql, _ := body["logql"].(string)
	for _, name := range []string{"openwebui", "quartermaster", "vaultwarden"} {
		for _, label := range []string{"unit", "container_name", "service_name"} {
			matcher := label + `!~"(?i).*` + name + `.*"`
			if strings.Count(logql, matcher) != 1 {
				t.Fatalf("missing %q in %s", matcher, logql)
			}
		}
	}
	if !strings.Contains(logql, `host="infra"`) || !strings.Contains(logql, `unit=~".*caddy.*"`) {
		t.Fatalf("host/unit selectors missing: %s", logql)
	}
	if !strings.Contains(logql, `|~ "(?i)(error|fatal|panic|crit|fail)"`) {
		t.Fatalf("errors filter missing: %s", logql)
	}
	if wave1Number(t, body["count"]) != 3 {
		t.Fatalf("entry count = %v", body["count"])
	}
	entries := wave1Array(t, body["entries"])
	first := wave1Object(t, mustJSON(t, entries[0]))
	if first["host"] != "infra" || first["unit"] != "caddy" {
		t.Fatalf("entry labels = %#v", first)
	}
	longLine := wave1Object(t, mustJSON(t, entries[1]))
	if line, _ := longLine["line"].(string); !strings.Contains(line, "truncated") {
		t.Fatalf("long line not truncated: %q", line)
	}
	second := wave1Object(t, mustJSON(t, entries[2]))
	if second["unit"] != "nginx" {
		t.Fatalf("container_name fallback = %#v", second)
	}
	if got := recorder.last().Header.Get("X-Scope-OrgID"); got != "lab" {
		t.Fatalf("tenant header = %q", got)
	}

	// Free LogQL: every selector, including metric expressions, gets guards.
	query := `sum(rate({job="a"}[5m])) + sum(rate({job="b"}[5m]))`
	raw := wave1MustRun(t, cat, wave1AdminCtx(), "loki_logql_query", map[string]any{"query": query, "minutes": 5, "limit": 7, "step_seconds": 30})
	guardedBody := wave1Object(t, raw)
	guarded, _ := guardedBody["logql"].(string)
	if strings.Count(guarded, `unit!~"(?i).*openwebui.*"`) != 2 {
		t.Fatalf("all selectors not guarded: %s", guarded)
	}
	if !strings.Contains(guarded, `{job="a",`) || !strings.Contains(guarded, `{job="b",`) {
		t.Fatalf("selectors changed unexpectedly: %s", guarded)
	}
	last := recorder.last()
	if last.Query.Get("query") != guarded || last.Query.Get("limit") != "7" || last.Query.Get("step") != "30" {
		t.Fatalf("logql params = %#v", last.Query)
	}

	// Quoted braces and escaped quotes survive untouched.
	quoted := "{job=\"a{b}c\"} |~ `literal {brace}`"
	wave1MustRun(t, cat, wave1AdminCtx(), "loki_logql_query", map[string]any{"query": quoted})
	if got := recorder.last().Query.Get("query"); !strings.Contains(got, "`literal {brace}`") || !strings.Contains(got, `{job="a{b}c",`) {
		t.Fatalf("quoted braces not preserved: %s", got)
	}

	// Literal contains filter must be JSON-encoded, not regex-escaped.
	wave1MustRun(t, cat, wave1AdminCtx(), "loki_logs_query", map[string]any{"contains": `hello" | json`})
	if got := recorder.last().Query.Get("query"); !strings.HasSuffix(got, `|= "hello\" | json"`) {
		t.Fatalf("contains filter = %s", got)
	}

	before := recorder.count()
	for _, bad := range []string{"", "1+1", `{job="a"`, `{job="a"}}`, `{job="a",}`, `{{job="a"}}`} {
		text := wave1MustRun(t, cat, wave1AdminCtx(), "loki_logql_query", map[string]any{"query": bad})
		if !strings.Contains(text, "Error querying Loki LogQL:") {
			t.Fatalf("malformed %q not refused: %s", bad, text)
		}
	}
	if recorder.count() != before {
		t.Fatalf("malformed LogQL reached upstream")
	}

	for _, unit := range []string{"quartermaster", "OpenWebUI", "vaultwarden", "quartermaster.service"} {
		text := wave1MustRun(t, cat, wave1AdminCtx(), "loki_errors_query", map[string]any{"unit": unit})
		if !strings.HasPrefix(text, "Refused:") || !strings.Contains(text, "excluded") {
			t.Fatalf("unit %q not refused: %s", unit, text)
		}
	}
	if text := wave1MustRun(t, cat, wave1AdminCtx(), "loki_errors_query", map[string]any{"unit": "bad unit"}); text != "Error: invalid unit name." {
		t.Fatalf("invalid unit = %q", text)
	}
	if text := wave1MustRun(t, cat, wave1AdminCtx(), "loki_errors_query", map[string]any{"host": "bad host"}); text != "Error: invalid host name." {
		t.Fatalf("invalid host = %q", text)
	}
	if got := recorder.count(); got != before {
		t.Fatalf("refused units reached upstream")
	}
}

func TestWave1LokiTenantHeaderIsOptional(t *testing.T) {
	recorder := &wave1Recorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.add(r)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"result": []any{}}})
	}))
	defer upstream.Close()

	cfg := wave1Config()
	cfg.Services = map[string]map[string]any{"loki": {"base_url": upstream.URL}}
	cat := RegisterLoki(catalog.NewCatalog(), cfg, nil, upstream.Client())
	wave1MustRun(t, cat, wave1AdminCtx(), "loki_errors_query", nil)
	if value := recorder.last().Header.Get("X-Scope-OrgID"); value != "" {
		t.Fatalf("unexpected tenant header %q", value)
	}
}

func TestWave1LokiLogsWriteValidationAndPayload(t *testing.T) {
	recorder := &wave1Recorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := readAllBody(r)
		recorder.addBody(r, data)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	cfg := wave1Config()
	cfg.Services = map[string]map[string]any{
		"loki": {"base_url": upstream.URL, "tenant": "lab", "excluded_units": []any{"vaultwarden"}},
	}
	cat := RegisterLoki(catalog.NewCatalog(), cfg, nil, upstream.Client())

	text := wave1MustRun(t, cat, wave1AdminCtx(), "loki_logs_write", map[string]any{
		"labels":       map[string]any{"job": "mcp"},
		"lines":        []string{"one", "two"},
		"timestamp_ns": "1000000000000000000",
	})
	body := wave1Object(t, text)
	if body["success"] != true || wave1Number(t, body["count"]) != 2 {
		t.Fatalf("write result = %#v", body)
	}
	sent := wave1Object(t, recorder.last().Body)
	streams := wave1Array(t, sent["streams"])
	stream := wave1Object(t, mustJSON(t, streams[0]))
	values := wave1Array(t, stream["values"])
	if len(values) != 2 || mustJSON(t, values[0]) != `["1000000000000000000","one"]` || mustJSON(t, values[1]) != `["1000000000000000001","two"]` {
		t.Fatalf("push values = %s", mustJSON(t, values))
	}

	before := recorder.count()
	invalid := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"labels": map[string]any{}, "lines": []string{"x"}}, "1..20 valid labels"},
		{map[string]any{"labels": map[string]any{"invalid-label": "x"}, "lines": []string{"x"}}, "1..20 valid labels"},
		{map[string]any{"labels": map[string]any{"unit": "quartermaster.service"}, "lines": []string{"x"}}, "private AI log streams"},
		{map[string]any{"labels": map[string]any{"job": "mcp"}, "lines": []string{}}, "1..100 nonempty log lines"},
		{map[string]any{"labels": map[string]any{"job": "mcp"}, "lines": []string{strings.Repeat("x", 4097)}}, "1..100 nonempty log lines"},
		{map[string]any{"labels": map[string]any{"job": "mcp"}, "lines": make([]string, 101)}, "1..100 nonempty log lines"},
		{map[string]any{"labels": map[string]any{"job": "mcp"}, "lines": repeatLines(90, 3000)}, "256 KiB"},
		{map[string]any{"labels": map[string]any{"job": "mcp"}, "lines": []string{"x"}, "timestamp_ns": "0"}, "positive nanosecond"},
		{map[string]any{"labels": map[string]any{"job": "mcp"}, "lines": []string{"x"}, "timestamp_ns": "abc"}, "positive nanosecond"},
		{map[string]any{"labels": map[string]any{"job": "mcp"}, "lines": []string{"x"}, "timestamp_ns": "123456789012345678901"}, "positive nanosecond"},
	}
	for _, item := range invalid {
		output := wave1MustRun(t, cat, wave1AdminCtx(), "loki_logs_write", item.args)
		if !strings.Contains(output, item.want) {
			t.Fatalf("write validation = %s, want %q", output, item.want)
		}
	}
	if recorder.count() != before {
		t.Fatalf("invalid writes reached upstream")
	}
	if _, err := wave1Run(t, cat, wave1UserCtx(), "loki_logs_write", map[string]any{"labels": map[string]any{"job": "mcp"}, "lines": []string{"x"}}); !errors.Is(err, reqctx.ErrPermissionDenied) {
		t.Fatalf("non-admin write error = %v", err)
	}
	if _, err := wave1Run(t, cat, wave1UserCtx(), "loki_errors_query", nil); !errors.Is(err, reqctx.ErrPermissionDenied) {
		t.Fatalf("non-admin read error = %v", err)
	}
}

// ---------------------------------------------------------------------------
// Linkding
// ---------------------------------------------------------------------------

func TestWave1LinkdingReadsAndPagination(t *testing.T) {
	recorder := &wave1Recorder{}
	bookmark := map[string]any{
		"id": 1, "url": "https://example.test/a", "title": "", "website_title": "Example",
		"description": "", "website_description": "Description", "notes": "note",
		"tag_names": []any{"mcp"}, "unread": true, "is_archived": false, "shared": false,
		"date_modified": "2026-01-01T00:00:00Z",
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.add(r)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/bookmarks/", "/api/bookmarks/archived/":
			offset := r.URL.Query().Get("offset")
			if offset == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"count": 2, "next": "http://linkding.local/api/bookmarks/?limit=15&offset=1",
					"results": []any{bookmark},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"count": 2, "next": nil, "results": []any{bookmark}})
		case "/api/tags/":
			_ = json.NewEncoder(w).Encode(map[string]any{"count": 1, "next": nil, "results": []any{
				map[string]any{"id": 3, "name": "mcp", "date_added": "2026-01-01T00:00:00Z"},
			}})
		case "/api/bookmarks/9/":
			_ = json.NewEncoder(w).Encode(bookmark)
		case "/api/bookmarks/9/assets/":
			_ = json.NewEncoder(w).Encode(map[string]any{"count": 2, "next": "http://linkding.local/api/bookmarks/9/assets/?limit=1&offset=2", "results": []any{
				map[string]any{"id": 5, "bookmark": 9, "file_size": 15, "asset_type": "snapshot", "content_type": "text/html", "display_name": "snap.html", "status": "complete"},
			}})
		case "/api/bookmarks/9/assets/5/":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 5, "bookmark": 9, "file_size": 15, "asset_type": "upload", "content_type": "text/html", "display_name": "snap.html", "status": "complete"})
		case "/api/bundles/":
			_ = json.NewEncoder(w).Encode(map[string]any{"count": 2, "next": "http://linkding.local/api/bundles/?limit=1&offset=2", "results": []any{
				map[string]any{"id": 1, "name": "News", "search": "#news", "order": 0, "filter_unread": false, "filter_shared": false},
			}})
		case "/api/bundles/1/":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "name": "News", "search": "#news", "order": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	cfg := wave1Config()
	cfg.Services = map[string]map[string]any{"linkding": {"base_url": upstream.URL}}
	cfg.Users = map[string]map[string]map[string]any{
		wave1Alice: {"linkding": {"token": "ld-token"}},
	}
	cat := RegisterLinkding(catalog.NewCatalog(), cfg, nil, upstream.Client())

	body := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "linkding_bookmarks_search", map[string]any{
		"query": "django", "tag": "#mcp", "unread_only": true, "limit": 15,
	}))
	if wave1Number(t, body["count"]) != 1 || wave1Number(t, body["total"]) != 2 || body["has_more"] != true || wave1Number(t, body["next_offset"]) != 1 {
		t.Fatalf("search pagination = %#v", body)
	}
	item := wave1Object(t, mustJSON(t, wave1Array(t, body["bookmarks"])[0]))
	if item["title"] != "Example" || item["description"] != "Description" || item["notes"] != "note" {
		t.Fatalf("bookmark summary = %#v", item)
	}
	last := recorder.last()
	if last.Query.Get("q") != "django #mcp !unread" || last.Query.Get("limit") != "15" {
		t.Fatalf("search params = %#v", last.Query)
	}
	if last.Header.Get("Authorization") != "Token ld-token" {
		t.Fatalf("auth header = %q", last.Header.Get("Authorization"))
	}

	// Second page applies offset and stops paging.
	body = wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "linkding_bookmarks_search", map[string]any{"limit": 15, "offset": 1}))
	if body["has_more"] != false || body["next_offset"] != nil {
		t.Fatalf("second page = %#v", body)
	}

	// Archived path.
	wave1MustRun(t, cat, wave1UserCtx(), "linkding_bookmarks_search", map[string]any{"archived": true})
	if recorder.last().Path != "/api/bookmarks/archived/" {
		t.Fatalf("archived path = %s", recorder.last().Path)
	}

	tags := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "linkding_tags_list", nil))
	if wave1Number(t, tags["count"]) != 1 || tags["has_more"] != false || tags["next_offset"] != nil {
		t.Fatalf("tags = %#v", tags)
	}

	bookmarkResult := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "linkding_bookmark_get", map[string]any{"bookmark_id": 9}))
	if get := wave1Object(t, mustJSON(t, bookmarkResult["bookmark"])); get["id"] != float64(1) {
		t.Fatalf("bookmark get = %#v", get)
	}

	assets := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "linkding_bookmark_assets_list", map[string]any{"bookmark_id": 9, "limit": 1}))
	if wave1Number(t, assets["count"]) != 1 || wave1Number(t, assets["total"]) != 2 || wave1Number(t, assets["next_offset"]) != 2 || wave1Number(t, assets["bookmark_id"]) != 9 {
		t.Fatalf("assets = %#v", assets)
	}
	asset := wave1Object(t, mustJSON(t, wave1Array(t, assets["assets"])[0]))
	if asset["asset_type"] != "snapshot" {
		t.Fatalf("asset summary = %#v", asset)
	}
	wave1MustRun(t, cat, wave1UserCtx(), "linkding_bookmark_asset_get", map[string]any{"bookmark_id": 9, "asset_id": 5})

	bundles := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "linkding_bundles_list", map[string]any{"limit": 1}))
	if wave1Number(t, bundles["count"]) != 1 || wave1Number(t, bundles["total"]) != 2 || wave1Number(t, bundles["next_offset"]) != 2 {
		t.Fatalf("bundles = %#v", bundles)
	}
	bundle := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "linkding_bundle_get", map[string]any{"bundle_id": 1}))
	if got := wave1Object(t, mustJSON(t, bundle["bundle"])); got["name"] != "News" || got["search"] != "#news" {
		t.Fatalf("bundle = %#v", got)
	}

	// Missing credential for another user never falls back.
	_, err := wave1Run(t, cat, wave1Context(wave1Bob, reqctx.RoleUser), "linkding_tags_list", nil)
	if err == nil || err.Error() != "Linkding is not configured for user bob@example.test." {
		t.Fatalf("missing credential error = %v", err)
	}
}

func TestWave1LinkdingWritesAndValidation(t *testing.T) {
	recorder := &wave1Recorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := readAllBody(r)
		recorder.addBody(r, data)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/bookmarks/":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 7, "url": "https://example.test", "title": "T", "tag_names": []any{"mcp"}})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/bookmarks/1/":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "url": "https://example.test", "title": ""})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/bookmarks/1/":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/api/bundles/":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 7, "name": "Tech"})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/bundles/1/":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "name": "Renamed"})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/bundles/1/":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/api/bookmarks/9/assets/5/":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/api/bundles/":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"detail":"boom ld-token"}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"detail":"boom ld-token"}`))
		}
	}))
	defer upstream.Close()

	cfg := wave1Config()
	cfg.Services = map[string]map[string]any{"linkding": {"base_url": upstream.URL, "transfer_max_bytes": 1234}}
	cfg.Users = map[string]map[string]map[string]any{
		wave1Alice: {"linkding": {"token": "ld-token"}},
	}
	cat := RegisterLinkding(catalog.NewCatalog(), cfg, nil, upstream.Client())

	created := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "linkding_bookmark_create", map[string]any{
		"url": " https://example.test ", "title": "T", "description": "D", "notes": "N",
		"tags": []string{"#mcp", "a b", "mcp"}, "unread": true, "shared": true, "is_archived": true,
	}))
	if created["saved"] != true {
		t.Fatalf("create = %#v", created)
	}
	sent := wave1Object(t, recorder.last().Body)
	if sent["url"] != "https://example.test" || sent["title"] != "T" || sent["description"] != "D" || sent["notes"] != "N" ||
		sent["unread"] != true || sent["shared"] != true || sent["is_archived"] != true {
		t.Fatalf("create payload = %#v", sent)
	}
	tags := wave1Array(t, sent["tag_names"])
	if len(tags) != 2 || tags[0] != "mcp" || tags[1] != "a-b" {
		t.Fatalf("create tags = %#v", tags)
	}

	updated := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "linkding_bookmark_update", map[string]any{
		"bookmark_id": 1, "title": "", "tags": []string{}, "unread": false,
	}))
	if updated["updated"] != true {
		t.Fatalf("update = %#v", updated)
	}
	sent = wave1Object(t, recorder.last().Body)
	if _, exists := sent["description"]; exists {
		t.Fatalf("update sent omitted field: %#v", sent)
	}
	if sent["title"] != "" || sent["unread"] != false {
		t.Fatalf("update payload = %#v", sent)
	}
	if tagList := wave1Array(t, sent["tag_names"]); len(tagList) != 0 {
		t.Fatalf("empty tags not sent: %#v", tagList)
	}

	wave1MustRun(t, cat, wave1UserCtx(), "linkding_bookmark_delete", map[string]any{"bookmark_id": 1})
	if recorder.last().Method != http.MethodDelete {
		t.Fatalf("delete method = %s", recorder.last().Method)
	}

	bundleCreated := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "linkding_bundle_create", map[string]any{
		"name": "Tech", "search": "#tech", "any_tags": "tech", "all_tags": "django",
		"excluded_tags": "noise", "filter_unread": true, "filter_shared": true, "order": 3,
	}))
	if bundleCreated["created"] != true {
		t.Fatalf("bundle create = %#v", bundleCreated)
	}
	sent = wave1Object(t, recorder.last().Body)
	for key, want := range map[string]any{"name": "Tech", "search": "#tech", "any_tags": "tech", "all_tags": "django", "excluded_tags": "noise", "filter_unread": true, "filter_shared": true, "order": float64(3)} {
		if sent[key] != want {
			t.Fatalf("bundle payload %s = %#v, want %#v", key, sent[key], want)
		}
	}

	wave1MustRun(t, cat, wave1UserCtx(), "linkding_bundle_update", map[string]any{"bundle_id": 1, "name": "Renamed", "filter_shared": true})
	wave1MustRun(t, cat, wave1UserCtx(), "linkding_bundle_delete", map[string]any{"bundle_id": 1})
	wave1MustRun(t, cat, wave1UserCtx(), "linkding_bookmark_asset_delete", map[string]any{"bookmark_id": 9, "asset_id": 5})

	before := recorder.count()
	validation := []struct {
		name string
		args map[string]any
		want string
	}{
		{"linkding_bookmark_create", map[string]any{"url": " "}, "url is required."},
		{"linkding_bookmark_create", map[string]any{"url": "ftp://example.test"}, "url must start with http:// or https://."},
		{"linkding_bookmark_create", map[string]any{"url": "https://" + strings.Repeat("a", 2050)}, "url exceeds 2048 characters."},
		{"linkding_bookmark_create", map[string]any{"url": "https://example.test", "tags": repeatStrings(33, "t")}, "At most 32 tags"},
		{"linkding_bookmark_create", map[string]any{"url": "https://example.test", "tags": []string{strings.Repeat("t", 65)}}, "Tag names must be 1-64"},
		{"linkding_bookmark_create", map[string]any{"url": "https://example.test", "notes": strings.Repeat("n", 4001)}, "notes exceeds 4000"},
		{"linkding_bookmarks_search", map[string]any{"limit": 0}, "limit must be between 1 and 100."},
		{"linkding_bookmarks_search", map[string]any{"limit": 101}, "limit must be between 1 and 100."},
		{"linkding_bookmarks_search", map[string]any{"offset": 1_000_001}, "offset must be between 0 and 1000000."},
		{"linkding_bookmark_get", map[string]any{"bookmark_id": 0}, "bookmark_id must be a positive integer."},
		{"linkding_bookmark_asset_get", map[string]any{"bookmark_id": 9, "asset_id": 0}, "asset_id must be a positive integer."},
		{"linkding_bundle_create", map[string]any{"name": "  "}, "name is required."},
		{"linkding_bundle_create", map[string]any{"name": "X", "order": -1}, "order must be between 0 and 1000000."},
		{"linkding_bundle_update", map[string]any{"bundle_id": 1}, "Provide at least one field to update."},
		{"linkding_bundle_get", map[string]any{"bundle_id": 0}, "bundle_id must be a positive integer."},
		{"linkding_bookmark_update", map[string]any{"bookmark_id": 1, "url": "ftp://x"}, "url must start with http:// or https://."},
	}
	for _, item := range validation {
		text := wave1MustRun(t, cat, wave1UserCtx(), item.name, item.args)
		if !strings.Contains(text, item.want) {
			t.Fatalf("%s = %s, want %q", item.name, text, item.want)
		}
	}
	if recorder.count() != before {
		t.Fatalf("invalid linkding args reached upstream")
	}

	// Upstream errors are sanitized and never echo the token.
	text := wave1MustRun(t, cat, wave1UserCtx(), "linkding_bundles_list", nil)
	if strings.Contains(text, "ld-token") || strings.Contains(text, "boom") {
		t.Fatalf("upstream error leaked secrets: %s", text)
	}
	if !strings.Contains(text, "HTTP 500") {
		t.Fatalf("upstream error status missing: %s", text)
	}

	info := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "linkding_asset_transfer_info_get", nil))
	if info["endpoint"] != "/mcp/knowledge/transfer/linkding/asset" {
		t.Fatalf("transfer endpoint = %#v", info["endpoint"])
	}
	required := wave1Array(t, info["required_params"])
	if len(required) != 2 || required[0] != "asset_id" || required[1] != "bookmark_id" {
		t.Fatalf("transfer params = %#v", required)
	}
	upload := wave1Object(t, mustJSON(t, info["upload"]))
	if upload["available"] != true || wave1Number(t, upload["max_upload_bytes"]) != 1234 {
		t.Fatalf("transfer upload = %#v", upload)
	}
	if download := wave1Object(t, mustJSON(t, info["download"])); download["available"] != true {
		t.Fatalf("transfer download = %#v", download)
	}
}

// ---------------------------------------------------------------------------
// Readur
// ---------------------------------------------------------------------------

func TestWave1ReadurReads(t *testing.T) {
	recorder := &wave1Recorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.add(r)
		w.Header().Set("Content-Type", "application/json")
		document := map[string]any{
			"id": wave1UUID, "filename": "doc.pdf", "original_filename": "orig.pdf", "file_size": 10,
			"mime_type": "application/pdf", "ocr_status": "completed", "ocr_confidence": 0.9,
			"has_ocr_text": true, "created_at": "2026-01-01", "updated_at": "2026-01-02",
			"labels": []any{map[string]any{"id": "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", "name": "Work", "color": "#112233"}},
			"tags":   []any{"finance"},
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/documents":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"documents":  []any{document},
				"pagination": map[string]any{"total": 3, "has_more": true},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/search":
			hit := map[string]any{}
			for key, value := range document {
				hit[key] = value
			}
			hit["search_rank"] = 0.75
			hit["snippets"] = []any{map[string]any{"text": "matched", "start_offset": 1, "end_offset": 8}}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"documents": []any{hit}, "total": 2, "query_time_ms": 12,
				"suggestions": []any{"suggestion"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/search/enhanced":
			hit := map[string]any{"id": wave1UUID, "filename": "doc.pdf", "labels": []any{map[string]any{"id": "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"}}, "snippets": []any{}}
			_ = json.NewEncoder(w).Encode(map[string]any{"documents": []any{hit}, "total": 1, "query_time_ms": 4})
		case r.Method == http.MethodGet && r.URL.Path == "/api/search/facets":
			_ = json.NewEncoder(w).Encode(map[string]any{"mime_types": []any{map[string]any{"mime_type": "application/pdf", "count": 1}}, "tags": []any{"finance"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/documents/"+wave1UUID:
			_ = json.NewEncoder(w).Encode(document)
		case r.Method == http.MethodGet && r.URL.Path == "/api/documents/"+wave1UUID+"/ocr":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": wave1UUID, "filename": "doc.pdf", "ocr_status": "completed", "ocr_confidence": 0.9,
				"has_ocr_text": true, "ocr_text": "한글abcdef",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/documents/"+wave1UUID+"/ocr/retry/history":
			_ = json.NewEncoder(w).Encode(map[string]any{"document_id": wave1UUID, "total_retries": 1, "retry_history": []any{map[string]any{"reason": "retry"}}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/labels":
			_ = json.NewEncoder(w).Encode([]any{
				map[string]any{"id": "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", "name": "Work", "color": "#112233", "document_count": 2},
				map[string]any{"id": "bbbbbbbb-cccc-dddd-eeee-ffffffffffff", "name": "Home", "color": "#445566"},
				map[string]any{"id": "cccccccc-dddd-eeee-ffff-000000000000", "name": "Other", "color": "#778899"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/labels/documents/"+wave1UUID:
			_ = json.NewEncoder(w).Encode([]any{map[string]any{"id": "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", "name": "Work"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/ocr/languages":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"available_languages": []any{
					map[string]any{"code": "eng", "name": "English", "installed": true},
					map[string]any{"code": "deu", "name": "German", "installed": false},
				},
				"current_user_language": "eng",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	cfg := wave1Config()
	cfg.Services = map[string]map[string]any{"readur": {"base_url": upstream.URL}}
	cfg.Users = map[string]map[string]map[string]any{
		wave1Alice: {"readur": {"api_key": "rd-key"}},
	}
	cat := RegisterReadur(catalog.NewCatalog(), cfg, nil, upstream.Client())

	body := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_documents_list", map[string]any{
		"ocr_status": "completed", "mime_types": "application/pdf", "label_ids": "a,b", "tags": "finance",
		"sort_by": "created_at", "sort_order": "desc", "limit": 10, "offset": 0,
	}))
	if wave1Number(t, body["returned"]) != 1 || wave1Number(t, body["total"]) != 3 || body["has_more"] != true || wave1Number(t, body["next_offset"]) != 1 {
		t.Fatalf("documents list = %#v", body)
	}
	doc := wave1Object(t, mustJSON(t, wave1Array(t, body["documents"])[0]))
	if doc["ocr_status"] != "completed" || len(wave1Array(t, doc["labels"])) != 1 || len(wave1Array(t, doc["tags"])) != 1 {
		t.Fatalf("document summary = %#v", doc)
	}
	last := recorder.last()
	for key, want := range map[string]string{"ocr_status": "completed", "mime_types": "application/pdf", "label_ids": "a,b", "tags": "finance", "sort_by": "created_at", "sort_order": "desc", "limit": "10", "offset": "0"} {
		if last.Query.Get(key) != want {
			t.Fatalf("documents param %s = %q, want %q", key, last.Query.Get(key), want)
		}
	}
	if last.Header.Get("Authorization") != "Bearer rd-key" || last.Header.Get("Accept") != "application/json" {
		t.Fatalf("readur headers = %#v", last.Header)
	}

	search := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_documents_search", map[string]any{"query": "match", "limit": 5}))
	if search["query"] != "match" || wave1Number(t, search["total"]) != 2 || wave1Number(t, search["next_offset"]) != 1 {
		t.Fatalf("search = %#v", search)
	}
	hit := wave1Object(t, mustJSON(t, wave1Array(t, search["results"])[0]))
	if _, exists := hit["labels"]; exists {
		t.Fatalf("search hit kept labels: %#v", hit)
	}
	if ids := wave1Array(t, hit["label_ids"]); len(ids) != 1 || ids[0] != "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee" {
		t.Fatalf("search label_ids = %#v", hit["label_ids"])
	}
	if wave1Number(t, hit["search_rank"]) != 0.75 || len(wave1Array(t, hit["snippets"])) != 1 {
		t.Fatalf("search hit = %#v", hit)
	}
	if suggestions := wave1Array(t, search["suggestions"]); len(suggestions) != 1 || suggestions[0] != "suggestion" {
		t.Fatalf("suggestions = %#v", suggestions)
	}

	enhanced := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_documents_enhanced_search", map[string]any{
		"query": "match", "search_mode": "Fuzzy", "include_snippets": false, "snippet_length": 50,
	}))
	if enhanced["search_mode"] != "fuzzy" {
		t.Fatalf("enhanced mode = %#v", enhanced["search_mode"])
	}
	last = recorder.last()
	if last.Query.Get("include_snippets") != "false" || last.Query.Get("search_mode") != "fuzzy" || last.Query.Get("snippet_length") != "50" {
		t.Fatalf("enhanced params = %#v", last.Query)
	}

	facets := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_search_facets_get", nil))
	if len(wave1Array(t, facets["mime_types"])) != 1 || len(wave1Array(t, facets["tags"])) != 1 {
		t.Fatalf("facets = %#v", facets)
	}

	document := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_document_get", map[string]any{"document_id": strings.ToUpper(wave1UUID)}))
	if got := wave1Object(t, mustJSON(t, document["document"])); got["filename"] != "doc.pdf" {
		t.Fatalf("document get = %#v", got)
	}

	ocr := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_document_ocr_text_get", map[string]any{
		"document_id": wave1UUID, "offset": 1, "chunk_size": 2,
	}))
	if ocr["text"] != "글a" || wave1Number(t, ocr["total_chars"]) != 8 || wave1Number(t, ocr["chunk_size"]) != 2 {
		t.Fatalf("ocr chunk = %#v", ocr)
	}
	if ocr["has_more"] != true || wave1Number(t, ocr["next_offset"]) != 3 {
		t.Fatalf("ocr paging = %#v", ocr)
	}

	history := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_document_retry_history_get", map[string]any{"document_id": wave1UUID}))
	if wave1Number(t, history["total_retries"]) != 1 || len(wave1Array(t, history["retry_history"])) != 1 {
		t.Fatalf("history = %#v", history)
	}

	labels := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_labels_list", map[string]any{"limit": 1, "offset": 1}))
	if wave1Number(t, labels["returned"]) != 1 || wave1Number(t, labels["total"]) != 3 || wave1Number(t, labels["next_offset"]) != 2 {
		t.Fatalf("labels page = %#v", labels)
	}
	if got := wave1Object(t, mustJSON(t, wave1Array(t, labels["labels"])[0])); got["name"] != "Home" {
		t.Fatalf("labels page content = %#v", got)
	}

	documentLabels := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_document_labels_list", map[string]any{"document_id": wave1UUID}))
	if wave1Number(t, documentLabels["count"]) != 1 {
		t.Fatalf("document labels = %#v", documentLabels)
	}

	languages := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_ocr_languages_list", map[string]any{"limit": 1}))
	if wave1Number(t, languages["returned"]) != 1 || wave1Number(t, languages["total"]) != 2 || languages["current_user_language"] != "eng" {
		t.Fatalf("languages = %#v", languages)
	}
	if got := wave1Object(t, mustJSON(t, wave1Array(t, languages["languages"])[0])); got["code"] != "eng" {
		t.Fatalf("language row = %#v", got)
	}

	before := recorder.count()
	validation := []struct {
		name string
		args map[string]any
		want string
	}{
		{"readur_document_get", map[string]any{"document_id": "not-a-uuid"}, "document_id must be a UUID."},
		{"readur_documents_list", map[string]any{"ocr_status": "unknown"}, "ocr_status must be one of"},
		{"readur_documents_list", map[string]any{"sort_by": "bogus"}, "sort_by must be one of"},
		{"readur_documents_list", map[string]any{"sort_order": "up"}, "sort_order must be one of"},
		{"readur_documents_list", map[string]any{"mime_types": strings.Repeat("x", 2001)}, "mime_types exceeds 2000"},
		{"readur_documents_list", map[string]any{"limit": 0}, "limit must be between 1 and 100."},
		{"readur_documents_list", map[string]any{"offset": 1_000_001}, "offset must be between 0 and 1000000."},
		{"readur_documents_enhanced_search", map[string]any{"search_mode": "regex"}, "search_mode must be one of"},
		{"readur_documents_enhanced_search", map[string]any{"snippet_length": 0}, "snippet_length must be between 1 and 2000."},
		{"readur_documents_search", map[string]any{"query": strings.Repeat("q", 1001)}, "query exceeds 1000"},
	}
	for _, item := range validation {
		text := wave1MustRun(t, cat, wave1UserCtx(), item.name, item.args)
		if !strings.Contains(text, item.want) {
			t.Fatalf("%s = %s, want %q", item.name, text, item.want)
		}
	}
	if recorder.count() != before {
		t.Fatalf("invalid readur args reached upstream")
	}

	_, err := wave1Run(t, cat, wave1Context(wave1Bob, reqctx.RoleUser), "readur_documents_list", nil)
	if err == nil || err.Error() != "Readur is not configured for user bob@example.test." {
		t.Fatalf("readur missing credential error = %v", err)
	}
}

func TestWave1ReadurWritesAndValidation(t *testing.T) {
	recorder := &wave1Recorder{}
	otherLabel := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := readAllBody(r)
		recorder.addBody(r, data)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/api/documents/"+wave1UUID:
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/api/documents/"+wave1UUID+"/ocr/retry":
			_ = json.NewEncoder(w).Encode(map[string]any{"queued": true, "success": true, "message": "queued"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/labels":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": otherLabel, "name": "Work", "color": "#aabbcc"})
		case r.Method == http.MethodPut && r.URL.Path == "/api/labels/"+otherLabel:
			_ = json.NewEncoder(w).Encode(map[string]any{"id": otherLabel, "name": "Renamed", "color": "#aabbcc"})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/labels/"+otherLabel:
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPut && r.URL.Path == "/api/labels/documents/"+wave1UUID:
			_ = json.NewEncoder(w).Encode([]any{map[string]any{"id": otherLabel, "name": "Work"}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/labels/documents/"+wave1UUID+"/labels/"+otherLabel:
			_ = json.NewEncoder(w).Encode([]any{map[string]any{"id": otherLabel, "name": "Work"}})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/labels/documents/"+wave1UUID+"/labels/"+otherLabel:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"detail":"boom rd-key"}`))
		}
	}))
	defer upstream.Close()

	cfg := wave1Config()
	cfg.Services = map[string]map[string]any{"readur": {"base_url": upstream.URL}}
	cfg.Users = map[string]map[string]map[string]any{
		wave1Alice: {"readur": {"api_key": "rd-key"}},
	}
	cat := RegisterReadur(catalog.NewCatalog(), cfg, nil, upstream.Client())

	deleted := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_document_delete", map[string]any{"document_id": wave1UUID}))
	if deleted["deleted"] != true || deleted["id"] != wave1UUID {
		t.Fatalf("document delete = %#v", deleted)
	}

	retried := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_document_ocr_retry", map[string]any{"document_id": wave1UUID, "language": "deu"}))
	if retried["queued"] != true || retried["document_id"] != wave1UUID {
		t.Fatalf("ocr retry = %#v", retried)
	}
	if sent := wave1Object(t, recorder.last().Body); sent["language"] != "deu" {
		t.Fatalf("ocr retry payload = %#v", sent)
	}
	wave1MustRun(t, cat, wave1UserCtx(), "readur_document_ocr_retry", map[string]any{"document_id": wave1UUID})
	if sent := wave1Object(t, recorder.last().Body); len(sent) != 0 {
		t.Fatalf("empty ocr retry payload = %#v", sent)
	}

	created := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_label_create", map[string]any{
		"name": "Work", "color": "#AABBCC", "description": "desc", "background_color": "#112233", "icon": "w",
	}))
	if created["created"] != true {
		t.Fatalf("label create = %#v", created)
	}
	sent := wave1Object(t, recorder.last().Body)
	if sent["color"] != "#aabbcc" || sent["background_color"] != "#112233" || sent["description"] != "desc" || sent["icon"] != "w" {
		t.Fatalf("label payload = %#v", sent)
	}

	wave1MustRun(t, cat, wave1UserCtx(), "readur_label_update", map[string]any{"label_id": otherLabel, "name": "Renamed", "description": ""})
	sent = wave1Object(t, recorder.last().Body)
	if sent["name"] != "Renamed" || sent["description"] != "" {
		t.Fatalf("label update payload = %#v", sent)
	}
	wave1MustRun(t, cat, wave1UserCtx(), "readur_label_delete", map[string]any{"label_id": otherLabel})

	set := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_document_labels_set", map[string]any{
		"document_id": wave1UUID, "label_ids": []string{otherLabel, strings.ToUpper(otherLabel), otherLabel},
	}))
	if set["set"] != true || wave1Number(t, set["count"]) != 1 {
		t.Fatalf("labels set = %#v", set)
	}
	sent = wave1Object(t, recorder.last().Body)
	if ids := wave1Array(t, sent["label_ids"]); len(ids) != 1 || ids[0] != otherLabel {
		t.Fatalf("labels set payload = %#v", sent)
	}

	added := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_document_label_add", map[string]any{"document_id": wave1UUID, "label_id": otherLabel}))
	if added["added"] != true || wave1Number(t, added["count"]) != 1 {
		t.Fatalf("label add = %#v", added)
	}
	removed := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_document_label_remove", map[string]any{"document_id": wave1UUID, "label_id": otherLabel}))
	if removed["removed"] != true || removed["label_id"] != otherLabel {
		t.Fatalf("label remove = %#v", removed)
	}

	before := recorder.count()
	validation := []struct {
		name string
		args map[string]any
		want string
	}{
		{"readur_document_delete", map[string]any{"document_id": "x"}, "document_id must be a UUID."},
		{"readur_document_ocr_retry", map[string]any{"document_id": wave1UUID, "language": "bad lang"}, "language must be a OCR language code"},
		{"readur_label_create", map[string]any{"name": "X", "color": "red"}, "color must be a #rrggbb hex value."},
		{"readur_label_create", map[string]any{"name": "  ", "color": "#112233"}, "name is required."},
		{"readur_label_create", map[string]any{"name": strings.Repeat("n", 101), "color": "#112233"}, "name exceeds 100"},
		{"readur_label_create", map[string]any{"name": "X", "color": "#112233", "description": strings.Repeat("d", 1001)}, "description exceeds 1000"},
		{"readur_label_create", map[string]any{"name": "X", "color": "#112233", "icon": strings.Repeat("i", 33)}, "icon exceeds 32"},
		{"readur_label_update", map[string]any{"label_id": otherLabel}, "Provide at least one field to update."},
		{"readur_label_update", map[string]any{"label_id": "bad"}, "label_id must be a UUID."},
		{"readur_document_labels_set", map[string]any{"document_id": wave1UUID}, "label_ids must be a list of strings."},
		{"readur_document_labels_set", map[string]any{"document_id": wave1UUID, "label_ids": []string{"bad"}}, "label_ids entry must be a UUID."},
		{"readur_document_labels_set", map[string]any{"document_id": wave1UUID, "label_ids": distinctUUIDs(51)}, "At most 50 label ids"},
		{"readur_document_label_add", map[string]any{"document_id": wave1UUID, "label_id": "bad"}, "label_id must be a UUID."},
	}
	for _, item := range validation {
		text := wave1MustRun(t, cat, wave1UserCtx(), item.name, item.args)
		if !strings.Contains(text, item.want) {
			t.Fatalf("%s = %s, want %q", item.name, text, item.want)
		}
	}
	if recorder.count() != before {
		t.Fatalf("invalid readur writes reached upstream")
	}

	// Upstream errors are sanitized and never echo the api key.
	errorText := wave1MustRun(t, cat, wave1UserCtx(), "readur_search_facets_get", nil)
	if strings.Contains(errorText, "rd-key") || strings.Contains(errorText, "boom") {
		t.Fatalf("readur upstream error leaked secrets: %s", errorText)
	}

	info := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_document_transfer_info_get", nil))
	if info["endpoint"] != "/mcp/knowledge/transfer/readur/document" {
		t.Fatalf("document transfer endpoint = %#v", info["endpoint"])
	}
	thumbnail := wave1Object(t, wave1MustRun(t, cat, wave1UserCtx(), "readur_thumbnail_transfer_info_get", nil))
	if thumbnail["endpoint"] != "/mcp/knowledge/transfer/readur/thumbnail" {
		t.Fatalf("thumbnail transfer endpoint = %#v", thumbnail["endpoint"])
	}
	thumbnailUpload := wave1Object(t, mustJSON(t, thumbnail["upload"]))
	if thumbnailUpload["available"] != false {
		t.Fatalf("thumbnail upload available = %#v", thumbnailUpload)
	}
}

// ---------------------------------------------------------------------------
// Credentials and HTTP client factory
// ---------------------------------------------------------------------------

func TestWave1ResolveUserCredsIsStrictlyPerUser(t *testing.T) {
	cfg := wave1Config()
	cfg.Services = map[string]map[string]any{
		"linkding": {"base_url": "http://linkding.invalid"},
		"readur":   {"base_url": "http://readur.invalid"},
	}
	cfg.Users = map[string]map[string]map[string]any{
		wave1Alice: {"linkding": {"token": "alice-token"}, "readur": {"api_key": "alice-key"}},
		wave1Bob:   {},
	}
	creds, err := ResolveUserCreds(wave1Context(wave1Alice, reqctx.RoleUser), cfg, nil, "linkding")
	if err != nil || CredValue(creds, "token") != "alice-token" {
		t.Fatalf("static credential = %v, %v", creds, err)
	}
	if _, err := ResolveUserCreds(wave1Context(wave1Bob, reqctx.RoleUser), cfg, nil, "linkding"); err == nil || err.Error() != "Linkding is not configured for user bob@example.test." {
		t.Fatalf("bob linkding error = %v", err)
	}
	if _, err := ResolveUserCreds(wave1Context(wave1Bob, reqctx.RoleUser), cfg, nil, "readur"); err == nil || err.Error() != "Readur is not configured for user bob@example.test." {
		t.Fatalf("bob readur error = %v", err)
	}

	// email normalizes for lookup without crossing users.
	upper, err := ResolveUserCreds(wave1Context(strings.ToUpper(wave1Alice), reqctx.RoleUser), cfg, nil, "readur")
	if err != nil || CredValue(upper, "api_key") != "alice-key" {
		t.Fatalf("normalized email credential = %v, %v", upper, err)
	}

	// Static secret files resolve too.
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("file-token\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	cfg.Users[wave1Bob] = map[string]map[string]any{"linkding": {"token_file": tokenPath}}
	creds, err = ResolveUserCreds(wave1Context(wave1Bob, reqctx.RoleUser), cfg, nil, "linkding")
	if err != nil || CredValue(creds, "token") != "file-token" {
		t.Fatalf("token_file credential = %v, %v", creds, err)
	}

	// Dynamic store wins over static and stays bound to its owner.
	memory := wave1CredentialStore(t)
	if _, err := memory.Upsert(context.Background(), wave1Bob, "linkding", map[string]string{"token": "stored-token"}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	creds, err = ResolveUserCreds(wave1Context(wave1Bob, reqctx.RoleUser), cfg, memory, "linkding")
	if err != nil || CredValue(creds, "token") != "stored-token" {
		t.Fatalf("stored credential = %v, %v", creds, err)
	}
	if _, err := ResolveUserCreds(wave1Context(wave1Alice, reqctx.RoleUser), cfg, memory, "linkding"); err != nil {
		t.Fatalf("alice should fall back to static: %v", err)
	}
	// Bob readur is absent from both store and static: no cross-service or
	// cross-user fallback.
	if _, err := ResolveUserCreds(wave1Context(wave1Bob, reqctx.RoleUser), cfg, memory, "readur"); err == nil || err.Error() != "Readur is not configured for user bob@example.test." {
		t.Fatalf("bob readur with store error = %v", err)
	}

	// Missing identity header.
	emptyCfg := wave1Config()
	emptyCfg.Server.RequireUserHeader = true
	if _, err := ResolveUserCreds(context.Background(), emptyCfg, nil, "linkding"); !errors.Is(err, reqctx.ErrPermissionDenied) {
		t.Fatalf("missing email error = %v", err)
	}
}

func TestWave1HTTPClientFactory(t *testing.T) {
	cfg := wave1Config()
	cfg.Server.HTTPTimeoutSeconds = 0
	client, err := NewHTTPClient(cfg, ClientOptions{})
	if err != nil {
		t.Fatalf("default client: %v", err)
	}
	if client.Timeout != DefaultHTTPTimeout {
		t.Fatalf("default timeout = %v", client.Timeout)
	}

	cfg.Server.HTTPTimeoutSeconds = 2.5
	client, err = NewHTTPClient(cfg, ClientOptions{})
	if err != nil {
		t.Fatalf("configured client: %v", err)
	}
	if client.Timeout != 2500*time.Millisecond {
		t.Fatalf("configured timeout = %v", client.Timeout)
	}

	// Redirect handling.
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer redirectTarget.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTarget.URL, http.StatusFound)
	}))
	defer redirector.Close()

	followCfg := wave1Config()
	followCfg.Server.HTTPTimeoutSeconds = 5
	response, err := DoRequest(context.Background(), followCfg, nil, RequestOptions{BaseURL: redirector.URL, Path: "/"})
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("follow redirects = %v, %v", response, err)
	}
	response, err = DoRequest(context.Background(), followCfg, nil, RequestOptions{BaseURL: redirector.URL, Path: "/", NoRedirect: true})
	if err != nil || response.StatusCode != http.StatusFound {
		t.Fatalf("block redirects = %v, %v", response, err)
	}

	// Custom CA bundle: only a client built with it can reach a TLS test server.
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("tls-ok"))
	}))
	defer tlsServer.Close()
	certPath := filepath.Join(t.TempDir(), "ca.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsServer.Certificate().Raw})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatalf("write ca: %v", err)
	}
	caCfg := wave1Config()
	caCfg.Server.CABundle = &certPath
	response, err = DoRequest(context.Background(), caCfg, nil, RequestOptions{BaseURL: tlsServer.URL, Path: "/"})
	if err != nil || string(response.Body) != "tls-ok" {
		t.Fatalf("ca bundle request = %v, %v", response, err)
	}
	noCACfg := wave1Config()
	noCACfg.Server.CABundle = nil
	if _, err := DoRequest(context.Background(), noCACfg, nil, RequestOptions{BaseURL: tlsServer.URL, Path: "/"}); err == nil {
		t.Fatalf("untrusted TLS server unexpectedly succeeded")
	}

	badCAPath := filepath.Join(t.TempDir(), "bad.pem")
	if err := os.WriteFile(badCAPath, []byte("not a certificate"), 0o600); err != nil {
		t.Fatalf("write bad ca: %v", err)
	}
	badCfg := wave1Config()
	badCfg.Server.CABundle = &badCAPath
	if _, err := NewHTTPClient(badCfg, ClientOptions{}); err == nil {
		t.Fatalf("invalid CA bundle accepted")
	}

	// Injected clients are cloned, so per-call redirect policy does not mutate
	// the caller's client.
	injected := &http.Client{Timeout: 3 * time.Second}
	if _, err := DoRequest(context.Background(), followCfg, injected, RequestOptions{BaseURL: redirector.URL, Path: "/", NoRedirect: true}); err != nil {
		t.Fatalf("injected request: %v", err)
	}
	if injected.CheckRedirect != nil {
		t.Fatalf("injected client mutated")
	}
}

// ---------------------------------------------------------------------------
// Small utilities
// ---------------------------------------------------------------------------

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(encoded)
}

// distinctUUIDs builds canonical UUIDs that share no deduplicated entry.
func distinctUUIDs(count int) []string {
	out := make([]string, count)
	for i := range out {
		out[i] = fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
	}
	return out
}

func repeatStrings(count int, value string) []string {
	out := make([]string, count)
	for i := range out {
		out[i] = value
	}
	return out
}

func repeatLines(count, size int) []string {
	out := make([]string, count)
	for i := range out {
		out[i] = strings.Repeat("x", size)
	}
	return out
}

func readAllBody(request *http.Request) ([]byte, error) {
	if request.Body == nil {
		return nil, nil
	}
	defer request.Body.Close()
	return io.ReadAll(request.Body)
}
