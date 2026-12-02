package services

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/ilnmors/ilnmors-mcp/internal/mcpproto"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/transfers"
)

// Frozen Python adapter contracts: required arguments, defaults and annotations.
const wave2Contracts = `[{"name":"sure_accounts_summary_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"page":{"type":"integer","default":1},"limit":{"type":"integer","default":25}}},{"name":"sure_account_balances_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"account_id":{"type":"string","default":""},"start_date":{"type":"string","default":""},"end_date":{"type":"string","default":""},"currency":{"type":"string","default":""},"page":{"type":"integer","default":1},"limit":{"type":"integer","default":25}}},{"name":"sure_balance_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["balance_id"],"args":{"balance_id":{"type":"string"}}},{"name":"sure_budgets_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"start_date":{"type":"string","default":""},"end_date":{"type":"string","default":""},"page":{"type":"integer","default":1},"limit":{"type":"integer","default":25}}},{"name":"sure_budget_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["budget_id"],"args":{"budget_id":{"type":"string"}}},{"name":"sure_transactions_query","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"start_date":{"type":"string","default":""},"end_date":{"type":"string","default":""},"category":{"type":"string","default":""},"search":{"type":"string","default":""},"limit":{"type":"integer","default":30},"page":{"type":"integer","default":1},"account_id":{"type":"string","default":""},"nature":{"type":"string","default":""}}},{"name":"sure_account_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["account_id"],"args":{"account_id":{"type":"string"}}},{"name":"sure_categories_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"limit":{"type":"integer","default":50},"page":{"type":"integer","default":1}}},{"name":"sure_category_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["category_id"],"args":{"category_id":{"type":"string"}}},{"name":"sure_category_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["name"],"args":{"name":{"type":"string"},"color":{"type":"string","default":""},"icon":{"type":"string","default":""},"parent_id":{"type":"string","default":""}}},{"name":"sure_transaction_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["transaction_id"],"args":{"transaction_id":{"type":"string"}}},{"name":"sure_transaction_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["account_id","date","amount","name"],"args":{"account_id":{"type":"string"},"date":{"type":"string"},"amount":{"type":"number"},"name":{"type":"string"},"nature":{"type":"string","default":"expense"},"category_id":{"type":"string","default":""},"merchant_id":{"type":"string","default":""},"notes":{"type":"string","default":""},"currency":{"type":"string","default":""}}},{"name":"sure_transaction_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["transaction_id"],"args":{"transaction_id":{"type":"string"},"name":{"type":"string","default":null},"date":{"type":"string","default":null},"amount":{"type":"number","default":null},"nature":{"type":"string","default":""},"category_id":{"type":"string","default":null},"merchant_id":{"type":"string","default":null},"notes":{"type":"string","default":null}}},{"name":"sure_transaction_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["transaction_id"],"args":{"transaction_id":{"type":"string"}}},{"name":"sure_transfers_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"status":{"type":"string","default":""},"account_id":{"type":"string","default":""},"start_date":{"type":"string","default":""},"end_date":{"type":"string","default":""},"page":{"type":"integer","default":1},"limit":{"type":"integer","default":25}}},{"name":"sure_imports_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"status":{"type":"string","default":""},"type":{"type":"string","default":""},"page":{"type":"integer","default":1},"limit":{"type":"integer","default":25}}},{"name":"sure_import_transfer_info_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{}},{"name":"kaneo_workspaces_list","read":true,"destructive":false,"idempotent":false,"open_world":true,"required":[],"args":{"offset":{"type":"integer","default":0},"limit":{"type":"integer","default":50}}},{"name":"kaneo_projects_list","read":true,"destructive":false,"idempotent":false,"open_world":true,"required":[],"args":{"workspace_id":{"type":"string","default":""},"offset":{"type":"integer","default":0},"limit":{"type":"integer","default":50}}},{"name":"kaneo_board_columns_list","read":true,"destructive":false,"idempotent":false,"open_world":true,"required":["project_id"],"args":{"project_id":{"type":"string"}}},{"name":"kaneo_tasks_list","read":true,"destructive":false,"idempotent":false,"open_world":true,"required":["project_id"],"args":{"project_id":{"type":"string"},"status":{"type":"string","default":""},"limit":{"type":"integer","default":50},"offset":{"type":"integer","default":0},"cursor":{"type":"string","default":""}}},{"name":"kaneo_task_get","read":true,"destructive":false,"idempotent":false,"open_world":true,"required":["task_id"],"args":{"task_id":{"type":"string"}}},{"name":"kaneo_project_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["name"],"args":{"name":{"type":"string"},"slug":{"type":"string","default":""},"workspace_id":{"type":"string","default":""},"icon":{"type":"string","default":""}}},{"name":"kaneo_project_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["project_id"],"args":{"project_id":{"type":"string"},"name":{"type":"string","default":null},"slug":{"type":"string","default":null},"icon":{"type":"string","default":null},"description":{"type":"string","default":null},"is_public":{"type":"boolean","default":null}}},{"name":"kaneo_project_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["project_id"],"args":{"project_id":{"type":"string"}}},{"name":"kaneo_task_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["project_id","title"],"args":{"project_id":{"type":"string"},"title":{"type":"string"},"description":{"type":"string","default":""},"status":{"type":"string","default":""},"priority":{"type":"string","default":""},"due_date":{"type":"string","default":""},"assignee_id":{"type":"string","default":""}}},{"name":"kaneo_task_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["task_id"],"args":{"task_id":{"type":"string"},"title":{"type":"string","default":null},"description":{"type":"string","default":null},"priority":{"type":"string","default":null}}},{"name":"kaneo_task_move","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["task_id"],"args":{"task_id":{"type":"string"},"status":{"type":"string","default":""},"project_id":{"type":"string","default":""}}},{"name":"kaneo_task_assign","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["task_id"],"args":{"task_id":{"type":"string"},"assignee_id":{"type":"string","default":""}}},{"name":"kaneo_task_due_date_set","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["task_id"],"args":{"task_id":{"type":"string"},"due_date":{"type":"string","default":""}}},{"name":"kaneo_task_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["task_id"],"args":{"task_id":{"type":"string"}}},{"name":"kaneo_comments_list","read":true,"destructive":false,"idempotent":false,"open_world":true,"required":["task_id"],"args":{"task_id":{"type":"string"},"offset":{"type":"integer","default":0},"limit":{"type":"integer","default":50}}},{"name":"kaneo_comment_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["task_id","content"],"args":{"task_id":{"type":"string"},"content":{"type":"string"}}},{"name":"kaneo_comment_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["comment_id","content"],"args":{"comment_id":{"type":"string"},"content":{"type":"string"}}},{"name":"kaneo_comment_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["comment_id"],"args":{"comment_id":{"type":"string"}}},{"name":"kaneo_labels_list","read":true,"destructive":false,"idempotent":false,"open_world":true,"required":[],"args":{"workspace_id":{"type":"string","default":""},"offset":{"type":"integer","default":0},"limit":{"type":"integer","default":50}}},{"name":"kaneo_label_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["name","color"],"args":{"name":{"type":"string"},"color":{"type":"string"},"workspace_id":{"type":"string","default":""},"task_id":{"type":"string","default":""}}},{"name":"kaneo_label_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["label_id"],"args":{"label_id":{"type":"string"},"name":{"type":"string","default":null},"color":{"type":"string","default":null}}},{"name":"kaneo_label_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["label_id"],"args":{"label_id":{"type":"string"}}},{"name":"kaneo_task_label_assign","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["label_id","task_id"],"args":{"label_id":{"type":"string"},"task_id":{"type":"string"}}},{"name":"kaneo_task_label_remove","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["label_id"],"args":{"label_id":{"type":"string"}}},{"name":"mastodon_search","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["query"],"args":{"query":{"type":"string"},"limit":{"type":"integer","default":10}}},{"name":"mastodon_bookmarks_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"limit":{"type":"integer","default":15},"max_id":{"type":"string","default":""},"since_id":{"type":"string","default":""},"min_id":{"type":"string","default":""}}},{"name":"mastodon_home_statuses_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"limit":{"type":"integer","default":20},"max_id":{"type":"string","default":""},"since_id":{"type":"string","default":""},"min_id":{"type":"string","default":""}}},{"name":"mastodon_local_statuses_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"limit":{"type":"integer","default":20},"max_id":{"type":"string","default":""},"since_id":{"type":"string","default":""},"min_id":{"type":"string","default":""}}},{"name":"mastodon_public_statuses_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"limit":{"type":"integer","default":20},"max_id":{"type":"string","default":""},"since_id":{"type":"string","default":""},"min_id":{"type":"string","default":""}}},{"name":"mastodon_status_get","read":true,"destructive":false,"idempotent":true,"open_world":false,"required":["status_id"],"args":{"status_id":{"type":"string"}}},{"name":"mastodon_status_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":[],"args":{"status":{"type":"string","default":""},"visibility":{"type":"string","default":""},"spoiler_text":{"type":"string","default":""},"sensitive":{"type":"boolean","default":false},"idempotency_key":{"type":"string","default":""},"in_reply_to_id":{"type":"string","default":""},"language":{"type":"string","default":""},"media_ids":{"type":"string","default":""},"poll_options":{"type":"string","default":""},"poll_expires_in":{"type":"integer","default":86400},"poll_multiple":{"type":"boolean","default":false},"poll_hide_totals":{"type":"boolean","default":false}}},{"name":"mastodon_status_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["status_id"],"args":{"status_id":{"type":"string"},"status":{"type":"string","default":""},"spoiler_text":{"type":"string","default":null},"sensitive":{"type":"boolean","default":null},"language":{"type":"string","default":null},"media_ids":{"type":"string","default":""},"poll_options":{"type":"string","default":""},"poll_expires_in":{"type":"integer","default":86400},"poll_multiple":{"type":"boolean","default":false},"poll_hide_totals":{"type":"boolean","default":false}}},{"name":"mastodon_status_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["status_id"],"args":{"status_id":{"type":"string"}}},{"name":"mastodon_status_bookmark","read":false,"destructive":false,"idempotent":true,"open_world":true,"required":["status_id"],"args":{"status_id":{"type":"string"},"bookmarked":{"type":"boolean","default":true}}},{"name":"mastodon_status_favourite","read":false,"destructive":false,"idempotent":true,"open_world":true,"required":["status_id"],"args":{"status_id":{"type":"string"},"favourited":{"type":"boolean","default":true}}},{"name":"mastodon_notifications_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"limit":{"type":"integer","default":40},"max_id":{"type":"string","default":""},"since_id":{"type":"string","default":""},"min_id":{"type":"string","default":""},"types":{"type":"string","default":""},"exclude_types":{"type":"string","default":""},"account_id":{"type":"string","default":""}}},{"name":"mastodon_notification_dismiss","read":false,"destructive":false,"idempotent":true,"open_world":true,"required":["notification_id"],"args":{"notification_id":{"type":"string"}}},{"name":"mastodon_status_context_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["status_id"],"args":{"status_id":{"type":"string"},"limit":{"type":"integer","default":20}}},{"name":"mastodon_account_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["acct"],"args":{"acct":{"type":"string"}}},{"name":"mastodon_accounts_search","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["query"],"args":{"query":{"type":"string"},"limit":{"type":"integer","default":20},"offset":{"type":"integer","default":0},"resolve":{"type":"boolean","default":false},"following":{"type":"boolean","default":false}}},{"name":"mastodon_account_statuses_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["account_id"],"args":{"account_id":{"type":"string"},"limit":{"type":"integer","default":20},"max_id":{"type":"string","default":""},"since_id":{"type":"string","default":""},"min_id":{"type":"string","default":""},"only_media":{"type":"boolean","default":false},"exclude_replies":{"type":"boolean","default":false},"exclude_reblogs":{"type":"boolean","default":false},"pinned":{"type":"boolean","default":false},"tagged":{"type":"string","default":""}}},{"name":"mastodon_account_follow","read":false,"destructive":false,"idempotent":true,"open_world":true,"required":["account_id"],"args":{"account_id":{"type":"string"}}},{"name":"mastodon_account_unfollow","read":false,"destructive":false,"idempotent":true,"open_world":true,"required":["account_id"],"args":{"account_id":{"type":"string"}}},{"name":"mastodon_relationships_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["account_ids"],"args":{"account_ids":{"type":"string"}}},{"name":"mastodon_media_transfer_info_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{}}]`

func wave2Config(base string) *config.AppConfig {
	cfg := &config.AppConfig{Server: config.DefaultServerConfig(), Services: map[string]map[string]any{}, Users: map[string]map[string]map[string]any{}}
	cfg.Server.DefaultMaxChars = 100000
	for _, s := range []string{"sure", "kaneo", "mastodon"} {
		cfg.Services[s] = map[string]any{"base_url": base}
	}
	cfg.Services["sure"]["mode"] = "rest"
	cfg.Users["alice@example.com"] = map[string]map[string]any{
		"sure": {"token": "alice-sure"}, "kaneo": {"api_key": "alice-kaneo", "workspace_id": "alice-workspace"}, "mastodon": {"token": "alice-mastodon"},
	}
	return cfg
}
func wave2Context(email string) context.Context {
	return reqctx.WithUser(context.Background(), reqctx.RequestUser{Email: email})
}
func wave2Catalog(cfg *config.AppConfig, client *http.Client) *catalog.Catalog {
	cat := catalog.NewCatalog()
	cat = RegisterSure(cat, cfg, nil, client)
	cat = RegisterKaneo(cat, cfg, nil, client)
	return RegisterMastodon(cat, cfg, nil, client)
}
func wave2Call(t *testing.T, cat *catalog.Catalog, name string, args map[string]any) string {
	t.Helper()
	tool, ok := cat.Get(name)
	if !ok {
		t.Fatalf("missing tool %s", name)
	}
	value, err := tool.Handler(wave2Context("alice@example.com"), args)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	result, ok := value.(string)
	if !ok {
		t.Fatalf("%s result %T", name, value)
	}
	return result
}
func wave2JSON(t *testing.T, s string) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(s), &obj); err != nil {
		t.Fatalf("expected JSON, got %q: %v", s, err)
	}
	return obj
}
func wave2Body(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.NewDecoder(r.Body).Decode(&obj); err != nil {
		t.Errorf("request JSON: %v", err)
	}
	return obj
}
func wave2Reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func TestWave2CatalogContracts(t *testing.T) {
	var specs []struct {
		Name                          string
		Read, Destructive, Idempotent bool
		OpenWorld                     bool `json:"open_world"`
		Required                      []string
		Args                          map[string]map[string]any
	}
	if err := json.Unmarshal([]byte(wave2Contracts), &specs); err != nil {
		t.Fatal(err)
	}
	cfg := wave2Config("http://example.invalid")
	cat := wave2Catalog(cfg, nil)
	if cat.Len() != len(specs) {
		t.Fatalf("got %d tools, want %d", cat.Len(), len(specs))
	}
	for _, s := range specs {
		t.Run(s.Name, func(t *testing.T) {
			tool, ok := cat.Get(s.Name)
			if !ok {
				t.Fatal("tool missing")
			}
			if tool.ReadOnly != s.Read || tool.Destructive != s.Destructive || tool.Idempotent != s.Idempotent || tool.OpenWorld != s.OpenWorld {
				t.Errorf("annotations=%+v expected %+v", tool.Annotations(), s)
			}
			var schema struct {
				Properties map[string]map[string]any
				Required   []string
			}
			if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(schema.Required, s.Required) && !(len(schema.Required) == 0 && len(s.Required) == 0) {
				t.Errorf("required=%v want %v", schema.Required, s.Required)
			}
			for arg, p := range s.Args {
				got, ok := schema.Properties[arg]
				if !ok {
					t.Errorf("missing argument %s", arg)
					continue
				}
				ty := got["type"]
				valid := ty == p["type"]
				if a, ok := ty.([]any); ok {
					for _, v := range a {
						if v == p["type"] {
							valid = true
						}
					}
				}
				if !valid {
					t.Errorf("%s type=%v want %v", arg, ty, p["type"])
				}
				if def, exists := p["default"]; exists && def != nil && !reflect.DeepEqual(got["default"], def) {
					t.Errorf("%s default=%v want %v", arg, got["default"], def)
				}
			}
		})
	}
	for _, reg := range []ServiceRegistrar{RegisterSure, RegisterKaneo, RegisterMastodon} {
		if reg(catalog.NewCatalog(), &config.AppConfig{}, nil, nil).Len() != 0 {
			t.Error("unconfigured adapter registered")
		}
	}
}

func TestWave2PerUserIsolation(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); wave2Reply(w, map[string]any{}) }))
	defer srv.Close()
	cfg := wave2Config(srv.URL)
	cat := wave2Catalog(cfg, srv.Client())
	for _, name := range []string{"sure_accounts_summary_get", "kaneo_workspaces_list", "mastodon_search"} {
		tool, _ := cat.Get(name)
		_, err := tool.Handler(wave2Context("bob@example.com"), map[string]any{"query": "x"})
		if err == nil || !strings.Contains(err.Error(), "not configured for user bob@example.com.") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("missing credentials reached upstream")
	}
}

func TestSureRESTPaginationAndFilters(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "alice-sure" || r.Header.Get("Authorization") != "" {
			t.Error("REST authentication")
		}
		q := r.URL.Query()
		if q.Get("page") != "2" || q.Get("per_page") != "2" {
			t.Errorf("paging=%v", q)
		}
		switch r.URL.Path {
		case "/api/v1/transactions":
			if q.Get("category_id") != "c" || q.Get("type") != "income" || q.Get("account_id") != "a" || q.Get("search") != "coffee" {
				t.Errorf("filters=%v", q)
			}
			wave2Reply(w, map[string]any{"transactions": []any{map[string]any{"id": "tx"}}, "pagination": map[string]any{"page": 2, "total_count": 9, "total_pages": 5}, "extra": "keep"})
		case "/api/v1/balances":
			if q.Get("currency") != "USD" {
				t.Errorf("currency=%v", q)
			}
			wave2Reply(w, map[string]any{"balances": []any{}, "pagination": map[string]any{"page": 2, "total_count": 0, "total_pages": 0}})
		case "/api/v1/imports":
			wave2Reply(w, map[string]any{"data": []any{map[string]any{"id": "im"}}, "meta": map[string]any{"total_count": 4, "total_pages": 2, "next_page": 1}})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cat := wave2Catalog(wave2Config(srv.URL), srv.Client())
	obj := wave2JSON(t, wave2Call(t, cat, "sure_transactions_query", map[string]any{"page": 2, "limit": 2, "category": " c ", "nature": "INCOME", "account_id": " a ", "search": " coffee "}))
	if obj["next_page"] != float64(3) || obj["extra"] != "keep" {
		t.Errorf("response=%v", obj)
	}
	obj = wave2JSON(t, wave2Call(t, cat, "sure_account_balances_list", map[string]any{"page": 2, "limit": 2, "currency": " usd "}))
	if obj["count"] != float64(0) || obj["next_page"] != nil {
		t.Errorf("empty balances=%v", obj)
	}
	obj = wave2JSON(t, wave2Call(t, cat, "sure_imports_list", map[string]any{"page": 2, "limit": 2}))
	if obj["count"] != float64(1) || obj["next_page"] != nil {
		t.Errorf("imports=%v", obj)
	}
}

func TestSureMCPMode(t *testing.T) {
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/mcp" || r.Header.Get("Authorization") != "Bearer alice-sure" {
			t.Errorf("MCP request %s %s %v", r.Method, r.URL.Path, r.Header)
		}
		body := wave2Body(t, r)
		params, _ := body["params"].(map[string]any)
		args, _ := params["arguments"].(map[string]any)
		if body["method"] != "tools/call" || params["name"] != "get_transactions" || args["page"] != float64(3) || args["page_size"] != float64(7) || args["category"] != "cat" {
			t.Errorf("MCP body=%v", body)
		}
		if fail.Load() {
			wave2Reply(w, map[string]any{"result": map[string]any{"isError": true}})
		} else {
			wave2Reply(w, map[string]any{"result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}}})
		}
	}))
	defer srv.Close()
	cfg := wave2Config(srv.URL)
	delete(cfg.Services["sure"], "mode")
	cat := wave2Catalog(cfg, srv.Client())
	args := map[string]any{"page": 3, "limit": 7, "category": "cat"}
	obj := wave2JSON(t, wave2Call(t, cat, "sure_transactions_query", args))
	if _, ok := obj["content"]; !ok {
		t.Error(obj)
	}
	fail.Store(true)
	if got := wave2Call(t, cat, "sure_transactions_query", args); !strings.HasPrefix(got, "Error querying Sure transactions:") {
		t.Error(got)
	}
}

func TestSureWritesAndValidation(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method == "POST" {
			body := wave2Body(t, r)
			tx, _ := body["transaction"].(map[string]any)
			if tx["amount"] != float64(12) || tx["name"] != "Lunch" || tx["nature"] != "expense" {
				t.Errorf("transaction=%v", body)
			}
			wave2Reply(w, map[string]any{"id": "tx"})
			return
		}
		if r.Method == "PATCH" {
			body := wave2Body(t, r)
			tx, _ := body["transaction"].(map[string]any)
			if len(tx) != 1 || tx["notes"] != "" {
				t.Errorf("clear notes=%v", body)
			}
			wave2Reply(w, map[string]any{"id": "tx"})
			return
		}
		if r.Method == "DELETE" {
			w.WriteHeader(204)
			return
		}
		t.Error("unexpected method")
	}))
	defer srv.Close()
	cat := wave2Catalog(wave2Config(srv.URL), srv.Client())
	for _, tc := range []struct {
		name    string
		args    map[string]any
		message string
	}{
		{"sure_transaction_create", map[string]any{"account_id": "a", "date": "2026-12-02", "amount": -1, "name": "x"}, "amount must be a positive number"},
		{"sure_transactions_query", map[string]any{"nature": "inflow"}, "nature must be 'income' or 'expense'"},
		{"sure_categories_list", map[string]any{"limit": 101}, "limit must be between 1 and 100"},
		{"sure_budgets_list", map[string]any{"page": 0}, "page must be a positive integer"},
		{"sure_transaction_update", map[string]any{"transaction_id": "tx"}, "at least one"},
	} {
		if got := wave2Call(t, cat, tc.name, tc.args); !strings.Contains(got, tc.message) {
			t.Errorf("%s: %s", tc.name, got)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("invalid write reached upstream")
	}
	wave2JSON(t, wave2Call(t, cat, "sure_transaction_create", map[string]any{"account_id": "a", "date": "2026-12-02", "amount": 12, "name": " Lunch "}))
	wave2JSON(t, wave2Call(t, cat, "sure_transaction_update", map[string]any{"transaction_id": "tx", "notes": ""}))
	obj := wave2JSON(t, wave2Call(t, cat, "sure_transaction_delete", map[string]any{"transaction_id": "tx"}))
	if obj["deleted"] != true {
		t.Error(obj)
	}
}

func TestKaneoBoundedLocalPaging(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer alice-kaneo" || r.Header.Get("X-Api-Key") != "alice-kaneo" {
			t.Error("Kaneo auth")
		}
		if len(r.URL.Query()) != 0 {
			t.Errorf("local paging sent backend params %v", r.URL.Query())
		}
		rows := make([]any, 510)
		for i := range rows {
			rows[i] = map[string]any{"id": fmt.Sprint(i), "name": "row"}
		}
		wave2Reply(w, rows)
	}))
	defer srv.Close()
	cat := wave2Catalog(wave2Config(srv.URL), srv.Client())
	for _, name := range []string{"kaneo_workspaces_list", "kaneo_labels_list"} {
		obj := wave2JSON(t, wave2Call(t, cat, name, map[string]any{"offset": 499, "limit": 1000}))
		if obj["total"] != float64(500) || obj["count"] != float64(1) || obj["has_more"] != false || obj["next_offset"] != nil {
			t.Errorf("%s: %v", name, obj)
		}
	}
}

func TestKaneoBoardDiscoveryAndCursor(t *testing.T) {
	var pages atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/column/p" {
			w.WriteHeader(404)
			return
		}
		if r.URL.Path != "/api/task/tasks/p" {
			t.Errorf("path=%s", r.URL.Path)
		}
		q := r.URL.Query()
		rows := []any{}
		if q.Get("status") == "doing" {
			pages.Add(1)
			switch q.Get("page") {
			case "1":
				rows = []any{map[string]any{"id": "1"}, map[string]any{"id": "2"}}
			case "2":
				rows = []any{map[string]any{"id": "3"}, map[string]any{"id": "4"}}
			default:
				t.Errorf("page %v", q)
			}
		}
		wave2Reply(w, map[string]any{"data": map[string]any{"columns": []any{map[string]any{"id": "col", "slug": "doing", "name": "In Progress", "tasks": rows, "isFinal": false}}}, "pagination": map[string]any{"total": 4}})
	}))
	defer srv.Close()
	cat := wave2Catalog(wave2Config(srv.URL), srv.Client())
	obj := wave2JSON(t, wave2Call(t, cat, "kaneo_board_columns_list", map[string]any{"project_id": "p"}))
	if obj["count"] != float64(1) || len(obj["virtual_statuses"].([]any)) != 2 {
		t.Error(obj)
	}
	cursor := base64.RawURLEncoding.EncodeToString([]byte("o:1"))
	obj = wave2JSON(t, wave2Call(t, cat, "kaneo_tasks_list", map[string]any{"project_id": "p", "status": "IN PROGRESS", "limit": 2, "cursor": cursor}))
	if obj["offset"] != float64(1) || obj["next_offset"] != float64(3) || obj["next_cursor"] != base64.RawURLEncoding.EncodeToString([]byte("o:3")) || obj["status"] != "doing" {
		t.Error(obj)
	}
	tasks := obj["tasks"].([]any)
	if len(tasks) != 2 || tasks[0].(map[string]any)["id"] != "2" || tasks[1].(map[string]any)["id"] != "3" {
		t.Error(tasks)
	}
	if pages.Load() != 2 {
		t.Errorf("page calls=%d", pages.Load())
	}
	got := wave2Call(t, cat, "kaneo_tasks_list", map[string]any{"project_id": "p", "status": "missing"})
	if !strings.Contains(got, "valid statuses: doing (In Progress), planned (Planned), archived (Archived)") {
		t.Error(got)
	}
	for _, cursor := range []string{"!", base64.RawURLEncoding.EncodeToString([]byte("o:1000001")), strings.Repeat("a", 65)} {
		got := wave2Call(t, cat, "kaneo_tasks_list", map[string]any{"project_id": "p", "cursor": cursor})
		if !strings.Contains(got, "cursor") || !strings.HasPrefix(got, "Error") {
			t.Error(got)
		}
	}
}

func TestKaneoMergedUpdatesAndPendingDelete(t *testing.T) {
	var deletes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/project/p":
			wave2Reply(w, map[string]any{"name": "old", "slug": "old-slug", "icon": "icon", "description": "keep", "isPublic": true})
		case "PUT /api/project/p":
			body := wave2Body(t, r)
			want := map[string]any{"name": "new", "slug": "old-slug", "icon": "icon", "description": "keep", "isPublic": true}
			if !reflect.DeepEqual(body, want) {
				t.Errorf("merged=%v", body)
			}
			wave2Reply(w, body)
		case "GET /api/label/l":
			wave2Reply(w, map[string]any{"name": "keep", "color": "red", "taskId": "t"})
		case "PUT /api/label/l":
			body := wave2Body(t, r)
			if !reflect.DeepEqual(body, map[string]any{"name": "keep", "color": "blue"}) {
				t.Errorf("label=%v", body)
			}
			wave2Reply(w, body)
		case "DELETE /api/label/l":
			if deletes.Add(1) == 1 {
				w.WriteHeader(202)
				wave2Reply(w, map[string]any{"id": "l", "pendingDeletion": true})
			} else {
				w.WriteHeader(204)
			}
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cat := wave2Catalog(wave2Config(srv.URL), srv.Client())
	wave2JSON(t, wave2Call(t, cat, "kaneo_project_update", map[string]any{"project_id": "p", "name": "new"}))
	wave2JSON(t, wave2Call(t, cat, "kaneo_label_update", map[string]any{"label_id": "l", "color": "blue"}))
	obj := wave2JSON(t, wave2Call(t, cat, "kaneo_label_delete", map[string]any{"label_id": "l"}))
	if obj["deleted"] != false || obj["pending_deletion"] != true {
		t.Error(obj)
	}
	obj = wave2JSON(t, wave2Call(t, cat, "kaneo_label_delete", map[string]any{"label_id": "l"}))
	if obj["deleted"] != true || obj["pending_deletion"] != false {
		t.Error(obj)
	}
}

func TestKaneoTaskOperations(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			wave2Reply(w, map[string]any{"data": map[string]any{"columns": []any{map[string]any{"slug": "inbox"}}}})
			return
		}
		body := wave2Body(t, r)
		switch r.URL.Path {
		case "/api/task/p":
			if r.Method != "POST" || body["status"] != "inbox" || body["priority"] != "no-priority" || body["description"] != "a\nb" {
				t.Errorf("create=%v", body)
			}
		case "/api/task/t":
			if r.Method != "PATCH" || len(body) != 1 || body["description"] != "" {
				t.Errorf("patch=%v", body)
			}
		case "/api/task/move/t":
			if body["destinationProjectId"] != "p2" || body["destinationStatus"] != "planned" {
				t.Errorf("move=%v", body)
			}
		case "/api/task/assignee/t":
			if value, ok := body["userId"]; !ok || value != nil {
				t.Errorf("unassign=%v", body)
			}
		case "/api/task/due-date/t":
			if value, ok := body["dueDate"]; !ok || value != nil {
				t.Errorf("clear due date=%v", body)
			}
		default:
			t.Errorf("path=%s", r.URL.Path)
		}
		wave2Reply(w, map[string]any{"id": "t"})
	}))
	defer srv.Close()
	cat := wave2Catalog(wave2Config(srv.URL), srv.Client())
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"kaneo_task_create", map[string]any{"project_id": "p", "title": "task", "description": "a\r\nb"}},
		{"kaneo_task_update", map[string]any{"task_id": "t", "description": ""}},
		{"kaneo_task_move", map[string]any{"task_id": "t", "project_id": "p2", "status": "planned"}},
		{"kaneo_task_assign", map[string]any{"task_id": "t"}}, {"kaneo_task_due_date_set", map[string]any{"task_id": "t"}},
	} {
		wave2JSON(t, wave2Call(t, cat, tc.name, tc.args))
	}
	for _, tc := range []struct {
		name    string
		args    map[string]any
		message string
	}{
		{"kaneo_task_create", map[string]any{"project_id": "p", "title": "bad\x00"}, "forbidden control characters"},
		{"kaneo_task_update", map[string]any{"task_id": "t"}, "Provide at least one field to update."},
		{"kaneo_task_update", map[string]any{"task_id": "t", "priority": "wrong"}, "priority must be one of"},
		{"kaneo_task_due_date_set", map[string]any{"task_id": "t", "due_date": "2026-02-30"}, "ISO-8601"},
		{"kaneo_comment_create", map[string]any{"task_id": "t", "content": " \n "}, "content is required."},
	} {
		if got := wave2Call(t, cat, tc.name, tc.args); !strings.Contains(got, tc.message) {
			t.Errorf("%s: %s", tc.name, got)
		}
	}
}

func TestMastodonHTMLAndLinkPaging(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer alice-mastodon" {
			t.Error("auth")
		}
		switch r.URL.Path {
		case "/api/v1/timelines/public":
			if r.URL.Query().Get("limit") != "40" || r.URL.Query().Get("local") != "true" {
				t.Errorf("query=%v", r.URL.Query())
			}
			w.Header().Set("Link", `<https://untrusted.invalid/api?max_id=99>; rel="next", <https://untrusted.invalid/api?min_id=101>; rel="prev"`)
			wave2Reply(w, []any{map[string]any{"id": "100", "account": map[string]any{"acct": "alice"}, "content": "<p>Hello&nbsp;&amp; <em>world</em></p>", "media_attachments": []any{map[string]any{"id": "m"}}}})
		case "/api/v1/accounts/lookup":
			if r.URL.Query().Get("acct") != "alice@example.com" {
				t.Error(r.URL.Query())
			}
			wave2Reply(w, map[string]any{"id": "a", "note": "<p>A &#x26; B</p>"})
		case "/api/v1/notifications":
			q := r.URL.Query()
			if !reflect.DeepEqual(q["types[]"], []string{"mention", "follow"}) || !reflect.DeepEqual(q["exclude_types[]"], []string{"favourite"}) {
				t.Error(q)
			}
			wave2Reply(w, []any{map[string]any{"id": "n", "status": map[string]any{"id": "s", "content": "<p>A &lt; B</p>"}}})
		default:
			t.Errorf("path=%s", r.URL.Path)
		}
	}))
	defer srv.Close()
	cat := wave2Catalog(wave2Config(srv.URL), srv.Client())
	obj := wave2JSON(t, wave2Call(t, cat, "mastodon_local_statuses_list", map[string]any{"limit": 100}))
	if obj["next_max_id"] != "99" || obj["prev_min_id"] != "101" {
		t.Error(obj)
	}
	status := obj["statuses"].([]any)[0].(map[string]any)
	if status["content"] != "Hello & world" || status["media_count"] != float64(1) {
		t.Error(status)
	}
	obj = wave2JSON(t, wave2Call(t, cat, "mastodon_account_get", map[string]any{"acct": "@alice@example.com"}))
	if obj["note"] != "A & B" {
		t.Error(obj)
	}
	obj = wave2JSON(t, wave2Call(t, cat, "mastodon_notifications_list", map[string]any{"types": "mention, follow", "exclude_types": "favourite"}))
	if obj["notifications"].([]any)[0].(map[string]any)["status_content"] != "A < B" {
		t.Error(obj)
	}
}

func TestMastodonPollMediaAndStatusWrites(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		f := r.PostForm
		switch r.Method {
		case "POST":
			if f.Get("poll[expires_in]") == "600" {
				if !reflect.DeepEqual(f["poll[options][]"], []string{"one", "two"}) || f.Get("poll[multiple]") != "true" || f.Get("poll[hide_totals]") != "true" || f.Get("visibility") != "private" || r.Header.Get("Idempotency-Key") != "idem" {
					t.Errorf("poll form=%v headers=%v", f, r.Header)
				}
			} else {
				if !reflect.DeepEqual(f["media_ids[]"], []string{"m1", "m2"}) || f.Get("media_attributes[0][id]") != "m1" || f.Get("media_attributes[0][description]") != "alt" || f.Get("media_attributes[0][focus]") != "0.5,-0.3" {
					t.Errorf("media=%v", f)
				}
			}
		case "PUT":
			if f.Get("spoiler_text") != "" || f.Get("sensitive") != "false" || f.Get("status") != "edit" {
				t.Error(f)
			}
		case "DELETE":
			w.WriteHeader(204)
			return
		}
		wave2Reply(w, map[string]any{"id": "s", "content": "<p>ok</p>"})
	}))
	defer srv.Close()
	cat := wave2Catalog(wave2Config(srv.URL), srv.Client())
	for _, tc := range []struct {
		args    map[string]any
		message string
	}{
		{map[string]any{}, "status is required unless media_ids are attached"},
		{map[string]any{"status": "x", "media_ids": "m", "poll_options": "a,b"}, "media_ids and poll_options cannot be combined"},
		{map[string]any{"status": "x", "poll_options": "a,a"}, "poll_options must be distinct"},
		{map[string]any{"status": "x", "poll_options": "a"}, "poll_options needs at least 2 options"},
		{map[string]any{"status": "x", "poll_options": "a,b", "poll_expires_in": 1}, "poll_expires_in must be between"},
		{map[string]any{"status": "x", "visibility": "wrong"}, "visibility must be one of"},
	} {
		got := wave2Call(t, cat, "mastodon_status_create", tc.args)
		if !strings.Contains(got, tc.message) {
			t.Error(got)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("invalid status reached upstream")
	}
	wave2JSON(t, wave2Call(t, cat, "mastodon_status_create", map[string]any{"status": " poll ", "visibility": "PRIVATE", "idempotency_key": " idem ", "poll_options": "one\ntwo", "poll_expires_in": 600, "poll_multiple": true, "poll_hide_totals": true}))
	wave2JSON(t, wave2Call(t, cat, "mastodon_status_create", map[string]any{"media_ids": "m1,m2", "media_attributes": []any{map[string]any{"id": "m1", "description": "alt", "focus": "0.5,-0.3"}}}))
	wave2JSON(t, wave2Call(t, cat, "mastodon_status_update", map[string]any{"status_id": "s", "status": "edit", "sensitive": false, "spoiler_text": ""}))
	obj := wave2JSON(t, wave2Call(t, cat, "mastodon_status_delete", map[string]any{"status_id": "s"}))
	if obj["deleted"] != true {
		t.Error(obj)
	}
}

func TestMastodonAccountPagingRelationshipsAndThread(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/accounts/search":
			q := r.URL.Query()
			if q.Get("limit") != "3" || q.Get("offset") != "960" || q.Get("resolve") != "true" {
				t.Error(q)
			}
			wave2Reply(w, []any{map[string]any{"id": "1"}, map[string]any{"id": "2"}, map[string]any{"id": "3"}})
		case "/api/v1/accounts/relationships":
			if !reflect.DeepEqual(r.URL.Query()["id[]"], []string{"1", "2"}) {
				t.Error(r.URL.Query())
			}
			wave2Reply(w, []any{map[string]any{"id": "1", "following": true}})
		case "/api/v1/statuses/s/context":
			wave2Reply(w, map[string]any{"ancestors": []any{map[string]any{"id": "1"}, map[string]any{"id": "2"}}, "descendants": []any{}})
		case "/api/v1/accounts/a/unfollow":
			if r.Method != "POST" {
				t.Error(r.Method)
			}
			wave2Reply(w, map[string]any{"id": "a", "following": false})
		default:
			t.Errorf("path=%s", r.URL.Path)
		}
	}))
	defer srv.Close()
	cat := wave2Catalog(wave2Config(srv.URL), srv.Client())
	obj := wave2JSON(t, wave2Call(t, cat, "mastodon_accounts_search", map[string]any{"query": "alice", "limit": 2, "offset": 10000, "resolve": true}))
	if obj["count"] != float64(2) || obj["next_offset"] != float64(962) {
		t.Error(obj)
	}
	wave2JSON(t, wave2Call(t, cat, "mastodon_relationships_list", map[string]any{"account_ids": "1\n2"}))
	obj = wave2JSON(t, wave2Call(t, cat, "mastodon_status_context_get", map[string]any{"status_id": "s", "limit": 1}))
	if obj["ancestors_total"] != float64(2) || obj["truncated"] != true || len(obj["ancestors"].([]any)) != 1 {
		t.Error(obj)
	}
	obj = wave2JSON(t, wave2Call(t, cat, "mastodon_account_unfollow", map[string]any{"account_id": "a"}))
	if obj["relationship"].(map[string]any)["following"] != false {
		t.Error(obj)
	}
}

func TestWave2WritesRefuseRedirectsAndConflicts(t *testing.T) {
	for _, status := range []int{302, 409, 412, 422} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var followed atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/target" {
					followed.Add(1)
				}
				w.Header().Set("Location", "/target")
				w.WriteHeader(status)
				wave2Reply(w, map[string]any{"error": "rejected"})
			}))
			defer srv.Close()
			cat := wave2Catalog(wave2Config(srv.URL), srv.Client())
			for _, tc := range []struct {
				name string
				args map[string]any
			}{
				{"sure_transaction_delete", map[string]any{"transaction_id": "tx"}}, {"kaneo_task_delete", map[string]any{"task_id": "t"}}, {"mastodon_status_delete", map[string]any{"status_id": "s"}},
			} {
				got := wave2Call(t, cat, tc.name, tc.args)
				if !strings.HasPrefix(got, "Error") || !strings.Contains(got, fmt.Sprint(status)) {
					t.Errorf("%s: %s", tc.name, got)
				}
			}
			if followed.Load() != 0 {
				t.Error("write followed redirect")
			}
		})
	}
}

func TestSureImportTransfer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/imports" || r.Method != "POST" || r.Header.Get("X-Api-Key") != "alice-sure" {
			t.Errorf("upload request=%s %s", r.Method, r.URL.Path)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			return
		}
		if r.FormValue("date_col_label") != "date" || r.FormValue("publish") != "true" || r.FormValue("account_id") != "a" || r.FormValue("evil") != "" || len(r.FormValue("notes_col_label")) != 128 {
			t.Errorf("form=%v", r.MultipartForm.Value)
		}
		file, h, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		defer file.Close()
		data, _ := io.ReadAll(file)
		if string(data) != "date,amount\n2026-12-02,12\n" || h.Filename != "import.csv" || h.Header.Get("Content-Type") != "text/csv" {
			t.Errorf("file=%q header=%v", data, h)
		}
		wave2Reply(w, map[string]any{"data": map[string]any{"id": "im", "status": "pending", "stats": map[string]any{"rows_count": 1}}})
	}))
	defer srv.Close()
	cfg := wave2Config(srv.URL)
	registry := transfers.NewRegistry(cfg)
	if err := RegisterSureTransfers(registry, cfg, nil, srv.Client()); err != nil {
		t.Fatal(err)
	}
	kind, ok := registry.Get("sure", "import")
	if !ok || kind.Domain != "home" || kind.MaxBytes != 10*1024*1024 {
		t.Fatal(kind)
	}
	body := "date,amount\n2026-12-02,12\n"
	result, err := kind.Upload(context.Background(), transfers.UploadRequest{Config: cfg, User: mcpproto.RequestUser{Email: "alice@example.com"}, Params: map[string]string{"date_col_label": "date", "notes_col_label": strings.Repeat("x", 140), "evil": "ignored", "publish": "TRUE", "account_id": "a"}, Filename: "../../import.csv", ContentType: "text/csv", Size: int64(len(body)), Body: strings.NewReader(body)})
	if err != nil {
		t.Fatal(err)
	}
	if result["id"] != "im" {
		t.Error(result)
	}
	cat := wave2Catalog(cfg, srv.Client())
	obj := wave2JSON(t, wave2Call(t, cat, "sure_import_transfer_info_get", nil))
	if obj["endpoint"] != "/mcp/home/transfer/sure/import" || obj["upload"].(map[string]any)["available"] != true {
		t.Error(obj)
	}
}

func TestMastodonMediaTransferAndPolling(t *testing.T) {
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer alice-mastodon" {
			t.Error("media auth")
		}
		if r.Method == "POST" {
			if r.URL.Path != "/api/v2/media" {
				t.Error(r.URL.Path)
			}
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
				return
			}
			if r.FormValue("description") != "alt" || r.FormValue("focus") != "0.5,-0.3" {
				t.Error(r.MultipartForm.Value)
			}
			file, h, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				return
			}
			defer file.Close()
			data, _ := io.ReadAll(file)
			if string(data) != "image-bytes" || h.Filename != "photo.png" || h.Header.Get("Content-Type") != "image/png" {
				t.Errorf("multipart data=%s header=%v", data, h)
			}
			w.WriteHeader(202)
			wave2Reply(w, map[string]any{"id": "m", "type": "image", "url": nil})
			return
		}
		if r.URL.Path != "/api/v1/media/m" {
			t.Error(r.URL.Path)
		}
		if polls.Add(1) == 1 {
			w.WriteHeader(206)
			return
		}
		wave2Reply(w, map[string]any{"id": "m", "type": "image", "url": "https://media.invalid/m", "preview_url": "preview"})
	}))
	defer srv.Close()
	cfg := wave2Config(srv.URL)
	registry := transfers.NewRegistry(cfg)
	if err := RegisterMastodonTransfers(registry, cfg, nil, srv.Client()); err != nil {
		t.Fatal(err)
	}
	kind, ok := registry.Get("mastodon", "media")
	if !ok || kind.Domain != "home" || kind.MaxBytes != 100*1024*1024 {
		t.Fatal(kind)
	}
	upload := transfers.UploadRequest{Config: cfg, User: mcpproto.RequestUser{Email: "alice@example.com"}, Params: map[string]string{"description": " alt ", "focus": "0.5,-0.3"}, Filename: "photo.png", ContentType: "image/png", Size: 11, Body: strings.NewReader("image-bytes")}
	result, err := kind.Upload(context.Background(), upload)
	if err != nil {
		t.Fatal(err)
	}
	if result["processed"] != true || result["id"] != "m" || polls.Load() != 2 {
		t.Error(result, polls.Load())
	}
	for _, focus := range []string{"2,0", "a,b", "0,0,0", "NaN,0"} {
		upload.Params = map[string]string{"focus": focus}
		_, err := kind.Upload(context.Background(), upload)
		if err == nil || !strings.Contains(err.Error(), "focus must be") {
			t.Errorf("focus %s: %v", focus, err)
		}
	}
	cat := wave2Catalog(cfg, srv.Client())
	obj := wave2JSON(t, wave2Call(t, cat, "mastodon_media_transfer_info_get", nil))
	if obj["endpoint"] != "/mcp/home/transfer/mastodon/media" {
		t.Error(obj)
	}
}

func TestSureMCPAllowlistAndFailures(t *testing.T) {
	var calls atomic.Int32
	var response any = map[string]any{"result": map[string]any{"content": []any{}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); wave2Reply(w, response) }))
	defer srv.Close()
	cfg := wave2Config(srv.URL)
	adapter := sureAdapter{cfg: cfg, base: srv.URL, client: srv.Client()}
	for _, name := range []string{"get_accounts", "get_transactions", "get_categories", "get_budgets"} {
		if _, err := adapter.callMCP(context.Background(), "key", name, nil); err != nil {
			t.Error(name, err)
		}
	}
	for _, name := range []string{"create_goal", "delete_transaction", "GET_ACCOUNTS", ""} {
		if _, err := adapter.callMCP(context.Background(), "key", name, nil); err == nil || !strings.Contains(err.Error(), "not in read-only allowlist") {
			t.Error(name, err)
		}
	}
	if calls.Load() != 4 {
		t.Errorf("requests=%d", calls.Load())
	}
	for _, body := range []any{[]any{}, map[string]any{"error": map[string]any{"code": -1}}, map[string]any{}, map[string]any{"result": map[string]any{"isError": true}}} {
		response = body
		if _, err := adapter.callMCP(context.Background(), "key", "get_accounts", nil); err == nil {
			t.Error("accepted malformed RPC", body)
		}
	}
}

func TestWave2ErrorMessagesAndCredentialRedaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(422)
		wave2Reply(w, map[string]any{"error": "rejected alice-sure alice-mastodon"})
	}))
	defer srv.Close()
	cat := wave2Catalog(wave2Config(srv.URL), srv.Client())
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"sure_budget_get", map[string]any{"budget_id": " "}, "Error reading Sure budget: budget_id is required"},
		{"sure_accounts_summary_get", map[string]any{"page": 0}, "Error querying Sure accounts: ValueError: page must be a positive integer"},
		{"kaneo_task_get", map[string]any{"task_id": " "}, "Error: task_id is required."},
		{"kaneo_task_move", map[string]any{"task_id": "t"}, "Error moving Kaneo task: ValueError: Provide status, project_id, or both."},
		{"mastodon_status_get", map[string]any{"status_id": " "}, "Error reading Mastodon status: status_id is required"},
		{"mastodon_status_create", nil, "Error publishing Mastodon status: status is required unless media_ids are attached"},
	}
	for _, tc := range cases {
		if got := wave2Call(t, cat, tc.name, tc.args); got != tc.want {
			t.Errorf("%s got %q want %q", tc.name, got, tc.want)
		}
	}
	for _, tc := range []struct {
		name, secret string
		args         map[string]any
	}{
		{"sure_transaction_delete", "alice-sure", map[string]any{"transaction_id": "tx"}},
		{"mastodon_status_delete", "alice-mastodon", map[string]any{"status_id": "s"}},
	} {
		got := wave2Call(t, cat, tc.name, tc.args)
		if !strings.Contains(got, "RuntimeError: HTTP 422:") || strings.Contains(got, tc.secret) {
			t.Error(got)
		}
	}
}

func TestKaneoReservedStatusPaging(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/column/") {
			wave2Reply(w, []any{map[string]any{"slug": "todo", "name": "To Do"}})
			return
		}
		if r.URL.Query().Get("status") != "planned" {
			t.Error(r.URL.Query())
		}
		wave2Reply(w, map[string]any{"data": map[string]any{"columns": []any{}, "plannedTasks": []any{map[string]any{"id": "t", "userId": "u"}}}, "pagination": map[string]any{"total": 1}})
	}))
	defer srv.Close()
	cat := wave2Catalog(wave2Config(srv.URL), srv.Client())
	obj := wave2JSON(t, wave2Call(t, cat, "kaneo_tasks_list", map[string]any{"project_id": "p", "status": "Planned"}))
	if obj["status"] != "planned" || obj["status_valid"] != true || obj["has_more"] != false || obj["next_cursor"] != nil {
		t.Error(obj)
	}
	task := obj["tasks"].([]any)[0].(map[string]any)
	if task["status"] != "planned" || task["assigneeId"] != "u" {
		t.Error(task)
	}
}

func TestWave2TransferFailures(t *testing.T) {
	for _, status := range []int{401, 403, 422} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(status)
				wave2Reply(w, map[string]any{"error": "bad media"})
			}))
			defer srv.Close()
			cfg := wave2Config(srv.URL)
			registry := transfers.NewRegistry(cfg)
			if err := RegisterSureTransfers(registry, cfg, nil, srv.Client()); err != nil {
				t.Fatal(err)
			}
			if err := RegisterMastodonTransfers(registry, cfg, nil, srv.Client()); err != nil {
				t.Fatal(err)
			}
			for _, service := range []string{"sure", "mastodon"} {
				kindName := "import"
				if service == "mastodon" {
					kindName = "media"
				}
				kind, _ := registry.Get(service, kindName)
				_, err := kind.Upload(context.Background(), transfers.UploadRequest{Config: cfg, User: mcpproto.RequestUser{Email: "alice@example.com"}, Filename: "upload", ContentType: "text/plain", Size: 1, Body: strings.NewReader("x")})
				if err == nil || !strings.Contains(err.Error(), fmt.Sprint(status)) {
					t.Errorf("%s: %v", service, err)
				}
			}
		})
	}
}

func TestWave2RemainingToolRoutes(t *testing.T) {
	cases := []struct {
		name, method, path string
		args               map[string]any
		response           any
	}{
		{"sure_accounts_summary_get", "GET", "/api/v1/accounts", nil, map[string]any{"accounts": []any{}}},
		{"sure_balance_get", "GET", "/api/v1/balances/b", map[string]any{"balance_id": "b"}, map[string]any{"id": "b"}},
		{"sure_budget_get", "GET", "/api/v1/budgets/b", map[string]any{"budget_id": "b"}, map[string]any{"id": "b"}},
		{"sure_budgets_list", "GET", "/api/v1/budgets", nil, map[string]any{"budgets": []any{}}},
		{"sure_account_get", "GET", "/api/v1/accounts/a", map[string]any{"account_id": "a"}, map[string]any{"id": "a"}},
		{"sure_categories_list", "GET", "/api/v1/categories", nil, map[string]any{"categories": []any{}}},
		{"sure_category_get", "GET", "/api/v1/categories/c", map[string]any{"category_id": "c"}, map[string]any{"id": "c"}},
		{"sure_category_create", "POST", "/api/v1/categories", map[string]any{"name": "c", "color": "#ff0000", "icon": "tag", "parent_id": "p"}, map[string]any{"id": "c"}},
		{"sure_transaction_get", "GET", "/api/v1/transactions/t", map[string]any{"transaction_id": "t"}, map[string]any{"id": "t"}},
		{"sure_transfers_list", "GET", "/api/v1/transfers", map[string]any{"status": "pending"}, map[string]any{"transfers": []any{}}},
		{"kaneo_projects_list", "GET", "/api/project", nil, []any{map[string]any{"id": "p", "name": "Project"}}},
		{"kaneo_task_get", "GET", "/api/task/t", map[string]any{"task_id": "t"}, map[string]any{"id": "t"}},
		{"kaneo_project_create", "POST", "/api/project/", map[string]any{"name": "New Project"}, map[string]any{"id": "p", "slug": "new-project"}},
		{"kaneo_project_delete", "DELETE", "/api/project/p", map[string]any{"project_id": "p"}, map[string]any{"id": "p"}},
		{"kaneo_comments_list", "GET", "/api/comment/t", map[string]any{"task_id": "t"}, []any{map[string]any{"id": "c", "content": "hello", "user": map[string]any{"name": "Alice"}}}},
		{"kaneo_comment_create", "POST", "/api/comment/t", map[string]any{"task_id": "t", "content": "hello"}, map[string]any{"id": "c", "content": "hello"}},
		{"kaneo_comment_update", "PUT", "/api/comment/c", map[string]any{"comment_id": "c", "content": "edited"}, map[string]any{"id": "c", "content": "edited"}},
		{"kaneo_comment_delete", "DELETE", "/api/comment/c", map[string]any{"comment_id": "c"}, map[string]any{"id": "c"}},
		{"kaneo_label_create", "POST", "/api/label/", map[string]any{"name": "label", "color": "red", "task_id": "t"}, map[string]any{"id": "l"}},
		{"kaneo_task_label_assign", "PUT", "/api/label/l/task", map[string]any{"label_id": "l", "task_id": "t"}, map[string]any{"id": "l", "taskId": "t"}},
		{"kaneo_task_label_remove", "DELETE", "/api/label/l/task", map[string]any{"label_id": "l"}, map[string]any{"id": "l", "taskId": nil}},
		{"mastodon_search", "GET", "/api/v2/search", map[string]any{"query": "hello"}, map[string]any{"statuses": []any{}}},
		{"mastodon_bookmarks_list", "GET", "/api/v1/bookmarks", nil, []any{}},
		{"mastodon_home_statuses_list", "GET", "/api/v1/timelines/home", nil, []any{}},
		{"mastodon_public_statuses_list", "GET", "/api/v1/timelines/public", nil, []any{}},
		{"mastodon_status_get", "GET", "/api/v1/statuses/s", map[string]any{"status_id": "s"}, map[string]any{"id": "s"}},
		{"mastodon_status_bookmark", "POST", "/api/v1/statuses/s/unbookmark", map[string]any{"status_id": "s", "bookmarked": false}, map[string]any{"id": "s", "bookmarked": false}},
		{"mastodon_status_favourite", "POST", "/api/v1/statuses/s/favourite", map[string]any{"status_id": "s"}, map[string]any{"id": "s", "favourited": true}},
		{"mastodon_notification_dismiss", "POST", "/api/v1/notifications/n/dismiss", map[string]any{"notification_id": "n"}, map[string]any{}},
		{"mastodon_account_statuses_list", "GET", "/api/v1/accounts/a/statuses", map[string]any{"account_id": "a", "only_media": true, "exclude_replies": true, "tagged": "#hello"}, []any{}},
		{"mastodon_account_follow", "POST", "/api/v1/accounts/a/follow", map[string]any{"account_id": "a"}, map[string]any{"id": "a", "following": true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != tc.method || r.URL.Path != tc.path {
					t.Errorf("got %s %s want %s %s", r.Method, r.URL.Path, tc.method, tc.path)
				}
				switch tc.name {
				case "sure_category_create":
					body := wave2Body(t, r)
					if !reflect.DeepEqual(body["category"], map[string]any{"name": "c", "color": "#ff0000", "icon": "tag", "parent_id": "p"}) {
						t.Error(body)
					}
				case "kaneo_projects_list":
					if r.URL.Query().Get("workspaceId") != "alice-workspace" {
						t.Error(r.URL.Query())
					}
				case "kaneo_project_create":
					body := wave2Body(t, r)
					if body["workspaceId"] != "alice-workspace" || body["slug"] != "new-project" {
						t.Error(body)
					}
				case "kaneo_label_create":
					body := wave2Body(t, r)
					if body["workspaceId"] != "alice-workspace" || body["taskId"] != "t" {
						t.Error(body)
					}
				case "mastodon_account_statuses_list":
					q := r.URL.Query()
					if q.Get("only_media") != "true" || q.Get("exclude_replies") != "true" || q.Get("tagged") != "hello" {
						t.Error(q)
					}
				}
				wave2Reply(w, tc.response)
			}))
			defer srv.Close()
			cat := wave2Catalog(wave2Config(srv.URL), srv.Client())
			wave2JSON(t, wave2Call(t, cat, tc.name, tc.args))
			if calls.Load() != 1 {
				t.Errorf("calls=%d", calls.Load())
			}
		})
	}
}
