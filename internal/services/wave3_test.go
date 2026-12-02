package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/mcpproto"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/transfers"
)

// ---------------------------------------------------------------------------
// Shared fixtures
// ---------------------------------------------------------------------------

func wave3Config(base string) *config.AppConfig {
	cfg := &config.AppConfig{
		Server:   config.DefaultServerConfig(),
		Services: map[string]map[string]any{},
		Users:    map[string]map[string]map[string]any{},
	}
	cfg.Server.DefaultMaxChars = 200000
	cfg.Services["tandoor"] = map[string]any{"base_url": base}
	cfg.Services["immich"] = map[string]any{"base_url": base}
	cfg.Services["outline"] = map[string]any{"base_url": base}
	cfg.Users["alice@example.com"] = map[string]map[string]any{
		"tandoor": {"token": "alice-tandoor"},
		"immich":  {"api_key": "alice-immich"},
		"outline": {"token": "alice-outline"},
	}
	cfg.Users["bob@example.com"] = map[string]map[string]any{}
	return cfg
}

func wave3Context(email string) context.Context {
	return reqctx.WithUser(context.Background(), reqctx.RequestUser{Email: email})
}

func wave3Alice() context.Context { return wave3Context("alice@example.com") }

func wave3Catalog(cfg *config.AppConfig, client *http.Client) *catalog.Catalog {
	cat := catalog.NewCatalog()
	cat = RegisterTandoor(cat, cfg, nil, client)
	cat = RegisterImmich(cat, cfg, nil, client)
	return RegisterOutline(cat, cfg, nil, client)
}

func wave3Call(t *testing.T, cat *catalog.Catalog, ctx context.Context, name string, args map[string]any) (string, error) {
	t.Helper()
	tool, ok := cat.Get(name)
	if !ok {
		t.Fatalf("missing tool %s", name)
	}
	value, err := tool.Handler(ctx, args)
	if err != nil {
		return "", err
	}
	text, ok := value.(string)
	if !ok {
		t.Fatalf("%s returned %T, want text", name, value)
	}
	return text, nil
}

func wave3Must(t *testing.T, cat *catalog.Catalog, name string, args map[string]any) string {
	t.Helper()
	text, err := wave3Call(t, cat, wave3Alice(), name, args)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return text
}

func wave3Object(t *testing.T, text string) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal([]byte(text), &object); err != nil {
		t.Fatalf("expected JSON object, got %q: %v", text, err)
	}
	return object
}

func wave3Array(t *testing.T, value any) []any {
	t.Helper()
	array, ok := value.([]any)
	if !ok {
		t.Fatalf("expected array, got %T", value)
	}
	return array
}

func wave3Reply(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func wave3Body(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.NewDecoder(r.Body).Decode(&object); err != nil {
		t.Errorf("request JSON: %v", err)
	}
	return object
}

func wave3Multipart(t *testing.T, r *http.Request) (map[string]string, map[string][]byte, [][2]string) {
	t.Helper()
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.HasPrefix(mediaType, "multipart/form-data") {
		t.Fatalf("content type %q: %v", r.Header.Get("Content-Type"), err)
	}
	reader := multipart.NewReader(r.Body, params["boundary"])
	fields := map[string]string{}
	files := map[string][]byte{}
	order := [][2]string{}
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("multipart: %v", err)
		}
		data, _ := io.ReadAll(part)
		if part.FileName() != "" {
			files[part.FormName()] = data
		} else {
			fields[part.FormName()] = string(data)
		}
		order = append(order, [2]string{part.FormName(), string(data)})
	}
	return fields, files, order
}

func wave3Registry(t *testing.T, cfg *config.AppConfig, client *http.Client) *transfers.TransferRegistry {
	t.Helper()
	registry := transfers.NewRegistry(cfg)
	if err := RegisterTandoorTransfers(registry, cfg, nil, client); err != nil {
		t.Fatal(err)
	}
	if err := RegisterImmichTransfers(registry, cfg, nil, client); err != nil {
		t.Fatal(err)
	}
	if err := RegisterOutlineTransfers(registry, cfg, nil, client); err != nil {
		t.Fatal(err)
	}
	return registry
}

func wave3User() mcpproto.RequestUser {
	return mcpproto.RequestUser{Email: "alice@example.com", Name: "Alice", Role: reqctx.RoleUser}
}

func wave3Upload(t *testing.T, registry *transfers.TransferRegistry, service, kind string, params map[string]string, filename, contentType string, data []byte) (map[string]any, error) {
	t.Helper()
	transferKind, ok := registry.Get(service, kind)
	if !ok || transferKind.Upload == nil {
		t.Fatalf("missing upload %s/%s", service, kind)
	}
	return transferKind.Upload(context.Background(), transfers.UploadRequest{
		Config: wave3Config(""), User: wave3User(), Params: params, Filename: filename,
		ContentType: contentType, Size: int64(len(data)), Body: bytes.NewReader(data),
	})
}

func wave3Download(t *testing.T, registry *transfers.TransferRegistry, service, kind string, params map[string]string) (*transfers.DownloadResponse, error) {
	t.Helper()
	transferKind, ok := registry.Get(service, kind)
	if !ok || transferKind.Download == nil {
		t.Fatalf("missing download %s/%s", service, kind)
	}
	return transferKind.Download(context.Background(), transfers.DownloadRequest{
		Config: wave3Config(""), User: wave3User(), Params: params,
	})
}

// ---------------------------------------------------------------------------
// Catalog contracts
// ---------------------------------------------------------------------------

var wave3TandoorTools = []string{
	"tandoor_recipes_search", "tandoor_recipe_get", "tandoor_foods_search", "tandoor_units_search",
	"tandoor_mealplans_list", "tandoor_shopping_entries_list", "tandoor_mealplan_shopping_entries_list",
	"tandoor_mealplan_get", "tandoor_shopping_entry_get", "tandoor_recipe_create", "tandoor_recipe_update",
	"tandoor_recipe_delete", "tandoor_recipe_import", "tandoor_mealplan_create", "tandoor_mealplan_update",
	"tandoor_mealplan_delete", "tandoor_shopping_entry_create", "tandoor_shopping_entry_update",
	"tandoor_shopping_entry_delete", "tandoor_recipe_image_transfer_info_get",
}

var wave3ImmichTools = []string{
	"immich_assets_search", "immich_albums_list", "immich_album_assets_list", "immich_timeline_buckets_list",
	"immich_timeline_bucket_get", "immich_people_list", "immich_person_get", "immich_tags_list",
	"immich_tag_assets_list", "immich_album_get", "immich_statistics_get", "immich_album_create",
	"immich_album_update", "immich_album_delete", "immich_album_assets_add", "immich_album_assets_remove",
	"immich_asset_update", "immich_asset_trash", "immich_person_update", "immich_person_merge",
	"immich_shared_links_list", "immich_shared_link_create", "immich_shared_link_delete",
	"immich_asset_preview_get", "immich_asset_transfer_info_get", "immich_original_transfer_info_get",
	"immich_thumbnail_transfer_info_get",
}

var wave3OutlineTools = []string{
	"outline_collections_list", "outline_collection_get", "outline_documents_list", "outline_documents_search",
	"outline_document_get", "outline_collection_create", "outline_collection_update", "outline_collection_delete",
	"outline_document_create", "outline_document_update", "outline_document_archive", "outline_document_unpublish",
	"outline_document_delete", "outline_attachment_transfer_info_get", "outline_import_transfer_info_get",
	"outline_export_transfer_info_get", "outline_document_move", "outline_document_restore",
	"outline_document_export", "outline_revisions_list", "outline_revision_get", "outline_comments_list",
	"outline_comment_create", "outline_comment_update", "outline_comment_delete", "outline_shares_list",
	"outline_share_create", "outline_share_revoke", "outline_templates_list", "outline_document_template_create",
	"outline_document_from_template_create",
}

func TestWave3CatalogContracts(t *testing.T) {
	cfg := wave3Config("http://example.invalid")
	cat := wave3Catalog(cfg, nil)
	if cat.Len() != len(wave3TandoorTools)+len(wave3ImmichTools)+len(wave3OutlineTools) {
		t.Fatalf("tool count %d", cat.Len())
	}
	for _, names := range [][]string{wave3TandoorTools, wave3ImmichTools, wave3OutlineTools} {
		for _, name := range names {
			if _, ok := cat.Get(name); !ok {
				t.Errorf("missing %s", name)
			}
		}
	}
	for _, name := range []string{"tandoor_recipes_search", "immich_assets_search", "outline_documents_list"} {
		tool, _ := cat.Get(name)
		if !tool.ReadOnly || tool.Destructive || !tool.Idempotent || !tool.OpenWorld {
			t.Errorf("%s annotations %+v", name, tool.Annotations())
		}
	}
	for _, name := range []string{"tandoor_recipe_update", "immich_album_delete", "outline_collection_delete"} {
		tool, _ := cat.Get(name)
		if tool.ReadOnly || !tool.Destructive || !tool.Idempotent || !tool.OpenWorld {
			t.Errorf("%s annotations %+v", name, tool.Annotations())
		}
	}
	for _, name := range []string{"tandoor_recipe_create", "immich_album_create", "outline_document_create"} {
		tool, _ := cat.Get(name)
		if tool.ReadOnly || tool.Destructive || tool.Idempotent || !tool.OpenWorld {
			t.Errorf("%s annotations %+v", name, tool.Annotations())
		}
	}
	if tool, _ := cat.Get("outline_document_archive"); tool.ReadOnly || tool.Destructive || !tool.Idempotent {
		t.Errorf("archive annotations %+v", tool.Annotations())
	}
	if tool, _ := cat.Get("immich_album_assets_add"); tool.ReadOnly || tool.Destructive || !tool.Idempotent {
		t.Errorf("membership annotations %+v", tool.Annotations())
	}

	var schema map[string]any
	tool, _ := cat.Get("tandoor_recipe_create")
	if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	if defs, ok := schema["$defs"].(map[string]any); !ok || defs["TandoorStepInput"] == nil || defs["TandoorIngredientInput"] == nil {
		t.Errorf("structured schema defs: %v", schema["$defs"])
	}
	if required := schema["required"].([]any); len(required) != 1 || required[0] != "name" {
		t.Errorf("required=%v", required)
	}
	properties := schema["properties"].(map[string]any)
	if properties["structured_steps"] == nil || properties["steps"] == nil {
		t.Errorf("create properties=%v", properties)
	}
	tool, _ = cat.Get("outline_document_from_template_create")
	if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	if required := schema["required"].([]any); len(required) != 1 || required[0] != "template_id" {
		t.Errorf("template required=%v", required)
	}

	for _, registrar := range []ServiceRegistrar{RegisterTandoor, RegisterImmich, RegisterOutline} {
		if registrar(catalog.NewCatalog(), &config.AppConfig{}, nil, nil).Len() != 0 {
			t.Error("unconfigured adapter registered")
		}
	}
}

func TestWave3PerUserIsolation(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		wave3Reply(w, map[string]any{})
	}))
	defer server.Close()
	cat := wave3Catalog(wave3Config(server.URL), server.Client())
	for _, name := range []string{"tandoor_recipes_search", "immich_albums_list", "outline_collections_list"} {
		_, err := wave3Call(t, cat, wave3Context("bob@example.com"), name, map[string]any{})
		if err == nil || !strings.Contains(err.Error(), "not configured for user bob@example.com.") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("missing credentials reached upstream")
	}
}

// ---------------------------------------------------------------------------
// Tandoor
// ---------------------------------------------------------------------------

func TestTandoorReadsAndPaging(t *testing.T) {
	var recipeQuery url.Values
	var foodQuery url.Values
	var unitQuery url.Values
	var mealQuery url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer alice-tandoor" {
			t.Errorf("authorization %q", r.Header.Get("Authorization"))
		}
		switch r.URL.Path {
		case "/api/recipe/":
			recipeQuery = r.URL.Query()
			wave3Reply(w, map[string]any{"count": 2, "next": "http://tandoor.local/api/recipe/?page=3", "results": []any{
				map[string]any{"id": 1, "name": "Soup", "description": "warm", "rating": 4, "working_time": 5, "waiting_time": 6,
					"keywords": []any{map[string]any{"name": "comfort"}}},
			}})
		case "/api/recipe/7/":
			wave3Reply(w, map[string]any{"id": 7, "name": "Bread", "servings": 4, "steps": []any{
				map[string]any{"id": 501, "name": "Dough", "instruction": "Mix", "time": 5, "show_as_header": false,
					"ingredients": []any{map[string]any{"id": 601, "food": map[string]any{"name": "Flour"}, "amount": "250.00",
						"unit": map[string]any{"name": "gram"}, "note": "sifted", "no_amount": false, "is_header": false}}},
			}})
		case "/api/food/":
			foodQuery = r.URL.Query()
			wave3Reply(w, map[string]any{"count": 1, "results": []any{map[string]any{"id": 9, "name": "Flour", "plural_name": nil}}})
		case "/api/unit/":
			unitQuery = r.URL.Query()
			wave3Reply(w, map[string]any{"count": 1, "results": []any{map[string]any{"id": 3, "name": "gram", "plural_name": "grams"}}})
		case "/api/meal-plan/":
			mealQuery = r.URL.Query()
			wave3Reply(w, map[string]any{"count": 1, "results": []any{map[string]any{"id": 2, "from_date": "2026-12-02",
				"to_date": "2026-12-03", "meal_type": map[string]any{"name": "Dinner"},
				"recipe": map[string]any{"name": "Soup"}, "title": "t", "note": "n"}}})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cat := wave3Catalog(wave3Config(server.URL), server.Client())

	recipes := wave3Object(t, wave3Must(t, cat, "tandoor_recipes_search", map[string]any{"query": " soup ", "limit": 200, "page": 2}))
	if recipes["count"] != float64(1) || recipes["page"] != float64(2) || recipes["page_size"] != float64(100) ||
		recipes["total"] != float64(2) || recipes["next_page"] != float64(3) {
		t.Errorf("recipes=%v", recipes)
	}
	recipe := wave3Array(t, recipes["recipes"])[0].(map[string]any)
	keywords := wave3Array(t, recipe["keywords"])
	if recipe["name"] != "Soup" || keywords[0] != "comfort" {
		t.Errorf("recipe=%v", recipe)
	}
	if recipeQuery.Get("query") != "soup" || recipeQuery.Get("page") != "2" || recipeQuery.Get("page_size") != "100" {
		t.Errorf("query=%v", recipeQuery)
	}

	detail := wave3Object(t, wave3Must(t, cat, "tandoor_recipe_get", map[string]any{"recipe_id": 7}))
	ingredient := wave3Array(t, wave3Array(t, detail["steps"])[0].(map[string]any)["ingredients"])[0].(map[string]any)
	if ingredient["amount"] != "250.00" || ingredient["food"] != "Flour" || ingredient["unit"] != "gram" {
		t.Errorf("ingredient=%v", ingredient)
	}

	foods := wave3Object(t, wave3Must(t, cat, "tandoor_foods_search", map[string]any{"query": "flour", "limit": 5}))
	if foods["count"] != float64(1) || foodQuery.Get("simple") != "true" || foodQuery.Get("query") != "flour" {
		t.Errorf("foods=%v query=%v", foods, foodQuery)
	}
	units := wave3Object(t, wave3Must(t, cat, "tandoor_units_search", map[string]any{"limit": 5}))
	if units["count"] != float64(1) || unitQuery.Get("page_size") != "5" {
		t.Errorf("units=%v query=%v", units, unitQuery)
	}

	plans := wave3Object(t, wave3Must(t, cat, "tandoor_mealplans_list", map[string]any{}))
	if plans["count"] != float64(1) || mealQuery.Get("from_date") == "" || mealQuery.Get("to_date") == "" {
		t.Errorf("plans=%v query=%v", plans, mealQuery)
	}
	plan := wave3Array(t, plans["meal_plan"])[0].(map[string]any)
	if plan["meal_type"] != "Dinner" || plan["recipe"] != "Soup" {
		t.Errorf("plan=%v", plan)
	}

	if text, err := wave3Call(t, cat, wave3Alice(), "tandoor_recipe_get", map[string]any{"recipe_id": 0}); err != nil || !strings.Contains(text, "must be a positive integer") {
		t.Errorf("invalid id: text=%q err=%v", text, err)
	}
}

func TestTandoorShoppingPageFilters(t *testing.T) {
	var query url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		wave3Reply(w, map[string]any{"count": 2, "results": []any{
			map[string]any{"id": 1, "food": map[string]any{"name": "Milk"}, "amount": 2, "unit": map[string]any{"name": "l"}, "checked": false},
			map[string]any{"id": 2, "food": map[string]any{"name": "Egg"}, "amount": 6, "unit": nil, "checked": true},
		}})
	}))
	defer server.Close()
	cat := wave3Catalog(wave3Config(server.URL), server.Client())

	page := wave3Object(t, wave3Must(t, cat, "tandoor_shopping_entries_list", map[string]any{"limit": 50}))
	if page["count"] != float64(1) || page["unfiltered_page_count"] != float64(2) ||
		page["checked"] != false || page["checked_filter_scope"] != "page" ||
		page["total_scope"] != "before_checked_filter" {
		t.Errorf("page=%v", page)
	}
	all := wave3Object(t, wave3Must(t, cat, "tandoor_shopping_entries_list", map[string]any{"checked": nil}))
	if all["count"] != float64(2) || all["checked"] != nil || all["checked_filter_scope"] != nil {
		t.Errorf("all=%v", all)
	}
	linked := wave3Object(t, wave3Must(t, cat, "tandoor_mealplan_shopping_entries_list", map[string]any{"mealplan_id": 9}))
	if linked["mealplan_id"] != float64(9) || query.Get("mealplan") != "9" {
		t.Errorf("linked=%v query=%v", linked, query)
	}
}

func TestTandoorRecipeWritesAndValidation(t *testing.T) {
	var calls atomic.Int32
	var created map[string]any
	var patched map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.Method + " " + r.URL.Path {
		case "POST /api/recipe/":
			created = wave3Body(t, r)
			wave3Reply(w, map[string]any{"id": 101, "name": "Bread", "servings": 4})
		case "GET /api/recipe/55/":
			wave3Reply(w, map[string]any{"id": 55, "name": "Bread", "steps": []any{
				map[string]any{"id": 501, "ingredients": []any{map[string]any{"id": 601}, map[string]any{"id": 602}}},
				map[string]any{"id": 502, "ingredients": []any{map[string]any{"id": 603}}},
			}})
		case "PATCH /api/recipe/55/":
			patched = wave3Body(t, r)
			wave3Reply(w, map[string]any{"id": 55, "name": "Bread"})
		case "DELETE /api/recipe/55/":
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cat := wave3Catalog(wave3Config(server.URL), server.Client())

	result := wave3Object(t, wave3Must(t, cat, "tandoor_recipe_create", map[string]any{
		"name": " Bread ", "description": "", "servings": 4,
		"structured_steps": []any{map[string]any{
			"instruction": "Mix", "time": 5, "show_as_header": false,
			"ingredients": []any{
				map[string]any{"food": "Flour", "unit": "gram", "amount": 250, "note": "sifted"},
				map[string]any{"food": "Salt", "unit": nil, "amount": 0, "no_amount": true, "note": ""},
			},
		}, map[string]any{"instruction": "Bake", "ingredients": []any{}}},
	}))
	if result["id"] != float64(101) {
		t.Errorf("create result=%v", result)
	}
	if created["name"] != "Bread" || created["description"] != "" || created["servings"] != float64(4) {
		t.Errorf("created=%v", created)
	}
	steps := wave3Array(t, created["steps"])
	if len(steps) != 2 {
		t.Fatalf("steps=%v", steps)
	}
	first := steps[0].(map[string]any)
	ingredients := wave3Array(t, first["ingredients"])
	if first["order"] != float64(0) || ingredients[0].(map[string]any)["food"].(map[string]any)["name"] != "Flour" {
		t.Errorf("first=%v", first)
	}
	if ingredients[1].(map[string]any)["unit"] != nil || ingredients[1].(map[string]any)["no_amount"] != true {
		t.Errorf("ingredients=%v", ingredients)
	}
	if _, ok := first["show_as_header"]; !ok || first["show_as_header"] != false {
		t.Errorf("show_as_header=%v", first["show_as_header"])
	}

	wave3Must(t, cat, "tandoor_recipe_update", map[string]any{"recipe_id": 55, "structured_steps": []any{
		map[string]any{"id": 501, "instruction": "Mix well", "time": 0, "show_as_header": false,
			"ingredients": []any{
				map[string]any{"id": 601, "unit": nil, "is_header": false, "amount": 0, "note": "", "no_amount": false},
				map[string]any{"food": "Yeast", "unit": "sachet", "amount": 1},
			}},
		map[string]any{"id": 502, "name": "Rest", "ingredients": []any{}},
	}})
	if patched == nil {
		t.Fatal("no PATCH captured")
	}
	steps = wave3Array(t, patched["steps"])
	first = steps[0].(map[string]any)
	if first["id"] != float64(501) || first["instruction"] != "Mix well" {
		t.Errorf("patched step=%v", first)
	}
	ingredients = wave3Array(t, first["ingredients"])
	if ingredients[0].(map[string]any)["id"] != float64(601) || ingredients[1].(map[string]any)["food"].(map[string]any)["name"] != "Yeast" {
		t.Errorf("patched ingredients=%v", ingredients)
	}

	wave3Must(t, cat, "tandoor_recipe_update", map[string]any{"recipe_id": 55, "steps": []any{"Boil", "Serve"}})
	if step := wave3Array(t, patched["steps"])[0].(map[string]any); step["instruction"] != "Boil" || step["ingredients"] == nil {
		t.Errorf("plain step=%v", step)
	}
	deleted := wave3Object(t, wave3Must(t, cat, "tandoor_recipe_delete", map[string]any{"recipe_id": 55}))
	if deleted["deleted"] != true {
		t.Errorf("deleted=%v", deleted)
	}

	before := calls.Load()
	for _, tc := range []struct {
		name    string
		args    map[string]any
		message string
	}{
		{"tandoor_recipe_create", map[string]any{"name": "x", "steps": []any{"a"}, "structured_steps": []any{map[string]any{"instruction": "b"}}}, "either steps or structured_steps"},
		{"tandoor_recipe_create", map[string]any{"name": "x", "structured_steps": []any{map[string]any{"id": 5, "instruction": "b"}}}, "step id is not allowed when creating"},
		{"tandoor_recipe_create", map[string]any{"name": "x", "structured_steps": []any{map[string]any{"instruction": "b", "ingredients": []any{map[string]any{"unit": "g", "amount": 1}}}}}, "food is required"},
		{"tandoor_recipe_create", map[string]any{"name": "x", "structured_steps": []any{map[string]any{"instruction": "b", "ingredients": []any{map[string]any{"food": "Flour"}}}}}, "amount is required"},
		{"tandoor_recipe_create", map[string]any{"name": "x", "structured_steps": []any{map[string]any{"instruction": "b", "ingredients": []any{map[string]any{"is_header": true, "food": "Flour", "amount": 0}}}}}, "header ingredient cannot have food"},
		{"tandoor_recipe_create", map[string]any{"name": "x", "structured_steps": []any{map[string]any{"instruction": "b", "bogus": 1}}}, "Extra inputs are not permitted"},
		{"tandoor_recipe_update", map[string]any{"recipe_id": 55}, "at least one field to update"},
	} {
		text, err := wave3Call(t, cat, wave3Alice(), tc.name, tc.args)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !strings.Contains(text, tc.message) {
			t.Errorf("%s: %s", tc.name, text)
		}
	}
	if calls.Load() != before {
		t.Errorf("invalid calls reached upstream (%d -> %d)", before, calls.Load())
	}
}

func TestTandoorRecipeImport(t *testing.T) {
	var scraped map[string]any
	var created map[string]any
	var imagePut bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer alice-tandoor" {
			t.Errorf("authorization %q", r.Header.Get("Authorization"))
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /api/recipe-from-source/":
			scraped = wave3Body(t, r)
			wave3Reply(w, map[string]any{
				"recipe": map[string]any{
					"name": "Pane", "description": "Traditional", "servings": 2, "working_time": 60, "waiting_time": 300,
					"servings_text": "2 loaves", "internal": true, "source_url": "",
					"image_url": "https://recipes.example/img/pane.png",
					"steps": []any{
						map[string]any{"instruction": "Preheat", "ingredients": []any{
							map[string]any{"food": map[string]any{"name": "Flour"}, "amount": 250},
							map[string]any{"food": nil, "amount": 1},
						}},
						map[string]any{"instruction": "Bake", "ingredients": []any{}},
						"junk",
					},
					"keywords":   []any{map[string]any{"name": "bread"}, "junk"},
					"properties": []any{map[string]any{"property_amount": 250}},
				},
				"duplicates": []any{map[string]any{"id": 9, "name": "old"}, "junk"},
				"error":      false,
			})
		case "POST /api/recipe/":
			created = wave3Body(t, r)
			wave3Reply(w, map[string]any{"id": 55, "name": "Pane", "servings": 2})
		case "PUT /api/recipe/55/image/":
			imagePut = true
			fields, _, _ := wave3Multipart(t, r)
			if fields["image_url"] != "https://recipes.example/img/pane.png" {
				t.Errorf("image_url=%q", fields["image_url"])
			}
			wave3Reply(w, map[string]any{"image": "/media/pane.png", "image_url": nil})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cat := wave3Catalog(wave3Config(server.URL), server.Client())

	result := wave3Object(t, wave3Must(t, cat, "tandoor_recipe_import", map[string]any{"url": "https://recipes.example/pane"}))
	if result["id"] != float64(55) || result["image_imported"] != true || result["source_url"] != "https://recipes.example/pane" {
		t.Errorf("result=%v", result)
	}
	if !imagePut || scraped["url"] != "https://recipes.example/pane" {
		t.Errorf("scrape=%v imagePut=%v", scraped, imagePut)
	}
	if created["source_url"] != "https://recipes.example/pane" || created["internal"] != true {
		t.Errorf("created=%v", created)
	}
	steps := wave3Array(t, created["steps"])
	if len(steps) != 2 || len(wave3Array(t, steps[0].(map[string]any)["ingredients"])) != 1 {
		t.Errorf("steps=%v", steps)
	}
	duplicates := wave3Array(t, result["duplicates"])
	if len(duplicates) != 1 {
		t.Errorf("duplicates=%v", duplicates)
	}
	if !strings.Contains(wave3Must(t, cat, "tandoor_recipe_import", map[string]any{"url": "not a url"}), "url must be an absolute http(s) URL") {
		t.Error("invalid URL accepted")
	}
}

func TestTandoorRecipeImportBranchesAndMealplanWrites(t *testing.T) {
	var mealPayload map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/recipe-from-source/":
			body := wave3Body(t, r)
			if body["url"] == "https://x.example/share" {
				wave3Reply(w, map[string]any{"recipe_id": 71, "images": []any{}, "duplicates": []any{}, "error": false, "msg": ""})
				return
			}
			w.WriteHeader(400)
			wave3Reply(w, map[string]any{"error": true, "msg": "Bad URL Schema."})
		case "GET /api/meal-type/3/":
			wave3Reply(w, map[string]any{"name": "Dinner"})
		case "GET /api/meal-type/4/":
			wave3Reply(w, map[string]any{"name": "Lunch"})
		case "GET /api/recipe/5/":
			wave3Reply(w, map[string]any{"name": "Soup"})
		case "POST /api/meal-plan/":
			mealPayload = wave3Body(t, r)
			wave3Reply(w, map[string]any{"id": 10, "from_date": "2026-12-02", "meal_type": map[string]any{"name": "Dinner"},
				"recipe": map[string]any{"name": "Soup"}, "servings": 2})
		case "PATCH /api/meal-plan/10/":
			mealPayload = wave3Body(t, r)
			wave3Reply(w, map[string]any{"id": 10, "meal_type": map[string]any{"name": "Lunch"}})
		case "DELETE /api/meal-plan/10/":
			w.WriteHeader(204)
		case "POST /api/shopping-list-entry/":
			mealPayload = wave3Body(t, r)
			wave3Reply(w, map[string]any{"id": 20, "food": map[string]any{"name": "Milk"}, "amount": 2, "checked": false})
		case "PATCH /api/shopping-list-entry/20/":
			mealPayload = wave3Body(t, r)
			wave3Reply(w, map[string]any{"id": 20, "checked": true})
		case "DELETE /api/shopping-list-entry/20/":
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cat := wave3Catalog(wave3Config(server.URL), server.Client())

	shared := wave3Object(t, wave3Must(t, cat, "tandoor_recipe_import", map[string]any{"url": "https://x.example/share"}))
	if shared["id"] != float64(71) || shared["imported_by_upstream"] != true {
		t.Errorf("shared=%v", shared)
	}
	failed, err := wave3Call(t, cat, wave3Alice(), "tandoor_recipe_import", map[string]any{"url": "https://x.example/recipe"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(failed, "could not import from that URL") || !strings.Contains(failed, "Bad URL Schema.") {
		t.Errorf("failed=%s", failed)
	}

	plan := wave3Object(t, wave3Must(t, cat, "tandoor_mealplan_create", map[string]any{
		"from_date": "2026-12-02", "meal_type_id": 3, "recipe_id": 5, "to_date": "2026-12-03",
		"title": "Dinner", "note": "nice", "servings": 2, "add_to_shopping": true,
	}))
	if plan["id"] != float64(10) {
		t.Errorf("plan=%v", plan)
	}
	mealType := mealPayload["meal_type"].(map[string]any)
	recipe := mealPayload["recipe"].(map[string]any)
	if mealType["name"] != "Dinner" || recipe["name"] != "Soup" || mealPayload["addshopping"] != true {
		t.Errorf("meal payload=%v", mealPayload)
	}

	wave3Must(t, cat, "tandoor_mealplan_update", map[string]any{"mealplan_id": 10, "meal_type_id": 4, "title": ""})
	if mealPayload["title"] != "" {
		t.Errorf("meal update=%v", mealPayload)
	}
	wave3Must(t, cat, "tandoor_mealplan_delete", map[string]any{"mealplan_id": 10})

	entry := wave3Object(t, wave3Must(t, cat, "tandoor_shopping_entry_create", map[string]any{"food_name": "Milk", "amount": 2, "unit_name": "l"}))
	if entry["id"] != float64(20) || mealPayload["food"].(map[string]any)["name"] != "Milk" {
		t.Errorf("entry=%v payload=%v", entry, mealPayload)
	}
	wave3Must(t, cat, "tandoor_shopping_entry_update", map[string]any{"entry_id": 20, "checked": true})
	if mealPayload["checked"] != true {
		t.Errorf("shopping update=%v", mealPayload)
	}
	wave3Must(t, cat, "tandoor_shopping_entry_delete", map[string]any{"entry_id": 20})

	if text := wave3Must(t, cat, "tandoor_shopping_entry_update", map[string]any{"entry_id": 20}); !strings.Contains(text, "checked or amount is required") {
		t.Errorf("update validation=%s", text)
	}
	if text := wave3Must(t, cat, "tandoor_shopping_entry_create", map[string]any{"food_name": "Milk", "amount": 0}); !strings.Contains(text, "amount must be a positive number") {
		t.Errorf("amount validation=%s", text)
	}
}

func TestTandoorRecipeImageTransfers(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "PUT /api/recipe/77/image/":
			if r.Header.Get("Authorization") != "Bearer alice-tandoor" {
				t.Errorf("authorization %q", r.Header.Get("Authorization"))
			}
			fields, files, _ := wave3Multipart(t, r)
			if fields["image"] != "" || string(files["image"]) != "jpeg-bytes" {
				t.Errorf("upload fields=%v files=%v", fields, files)
			}
			wave3Reply(w, map[string]any{"image": "/media/pasta.jpg", "image_url": nil})
		case "GET /api/recipe/77/":
			wave3Reply(w, map[string]any{"id": 77, "name": "Pasta", "image": "/media/recipes/full/pasta.png"})
		case "GET /media/recipes/full/pasta.png":
			if r.Header.Get("Authorization") != "Bearer alice-tandoor" {
				t.Errorf("media authorization %q", r.Header.Get("Authorization"))
			}
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("ETag", `"e1"`)
			_, _ = w.Write([]byte("png-bytes"))
		case "GET /api/recipe/88/":
			wave3Reply(w, map[string]any{"id": 88, "name": "No image", "image": nil})
		case "GET /api/recipe/99/":
			wave3Reply(w, map[string]any{"id": 99, "name": "Foreign", "image": "https://evil.example/x.png"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg := wave3Config(server.URL)
	registry := wave3Registry(t, cfg, server.Client())

	result, err := wave3Upload(t, registry, "tandoor", "recipe_image", map[string]string{"recipe_id": "77"}, "pasta.jpg", "image/jpeg", []byte("jpeg-bytes"))
	if err != nil {
		t.Fatal(err)
	}
	if result["id"] != 77 || result["image"] != "/media/pasta.jpg" || result["bytes"] != int64(10) {
		t.Errorf("upload=%v", result)
	}
	if _, err := wave3Upload(t, registry, "tandoor", "recipe_image", map[string]string{}, "", "image/jpeg", []byte("x")); err == nil || !strings.Contains(err.Error(), "recipe_id is required") {
		t.Errorf("missing param: %v", err)
	}

	download, err := wave3Download(t, registry, "tandoor", "recipe_image", map[string]string{"recipe_id": "77"})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(download.Body)
	_ = download.Body.Close()
	if string(data) != "png-bytes" || download.ContentType != "image/png" || download.Headers.Get("ETag") != `"e1"` {
		t.Errorf("download=%v body=%q", download, data)
	}
	if download.Filename != "pasta.png" {
		t.Errorf("filename=%q", download.Filename)
	}
	for _, id := range []string{"88", "99"} {
		if _, err := wave3Download(t, registry, "tandoor", "recipe_image", map[string]string{"recipe_id": id}); err == nil {
			t.Errorf("recipe %s download should fail", id)
		}
	}
	if _, err := wave3Download(t, registry, "tandoor", "recipe_image", map[string]string{}); err == nil || !strings.Contains(err.Error(), "recipe_id is required") {
		t.Errorf("download missing param: %v", err)
	}
}

func TestTandoorTransferInfo(t *testing.T) {
	info := wave3Object(t, wave3Must(t, wave3Catalog(wave3Config("http://tandoor.local"), nil), "tandoor_recipe_image_transfer_info_get", nil))
	if info["endpoint"] != "/mcp/home/transfer/tandoor/recipe_image" {
		t.Errorf("endpoint=%v", info["endpoint"])
	}
	if params := wave3Array(t, info["required_params"]); len(params) != 1 || params[0] != "recipe_id" {
		t.Errorf("params=%v", params)
	}
	upload := info["upload"].(map[string]any)
	if upload["available"] != true || upload["max_upload_bytes"] != float64(32*1024*1024) {
		t.Errorf("upload=%v", upload)
	}
	if info["download"].(map[string]any)["available"] != true {
		t.Errorf("download=%v", info["download"])
	}
}

// ---------------------------------------------------------------------------
// Immich
// ---------------------------------------------------------------------------

func TestImmichReadsAndLocalPaging(t *testing.T) {
	var smart map[string]any
	var metadata map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "alice-immich" {
			t.Errorf("api key %q", r.Header.Get("X-Api-Key"))
		}
		switch r.URL.Path {
		case "/api/search/smart":
			smart = wave3Body(t, r)
			wave3Reply(w, map[string]any{"assets": map[string]any{
				"items": []any{map[string]any{"id": "a1", "originalFileName": "1.jpg",
					"localDateTime": "2026-01-01T00:00:00.000Z", "exifInfo": map[string]any{"city": "Seoul"},
					"isFavorite": true, "visibility": "timeline", "isTrashed": false}},
				"total": 2, "nextPage": 2,
			}})
		case "/api/search/metadata":
			metadata = wave3Body(t, r)
			wave3Reply(w, map[string]any{"assets": map[string]any{
				"items": []any{map[string]any{"id": "m1"}}, "total": 1, "nextCursor": nil,
			}})
		case "/api/albums":
			if r.Method == "GET" {
				wave3Reply(w, []any{
					map[string]any{"id": "alb1", "albumName": "Trip", "assetCount": 2, "shared": false},
					map[string]any{"id": "alb2", "albumName": "Work", "assetCount": 1},
				})
				return
			}
			http.NotFound(w, r)
		case "/api/people":
			wave3Reply(w, map[string]any{"people": []any{map[string]any{"id": "p1", "name": "Ada"}},
				"total": 2, "hidden": 0, "hasNextPage": true})
		case "/api/people/p1":
			wave3Reply(w, map[string]any{"id": "p1", "name": "Ada"})
		case "/api/tags":
			wave3Reply(w, []any{map[string]any{"id": "t1", "name": "trip", "value": "trip"}})
		case "/api/timeline/buckets":
			wave3Reply(w, []any{map[string]any{"timeBucket": "2024-01-01", "count": 1},
				map[string]any{"timeBucket": "2024-01-02", "count": 1}})
		case "/api/timeline/bucket":
			wave3Reply(w, map[string]any{
				"id": []any{"a1", "a2"}, "isImage": []any{true, false},
				"fileCreatedAt": []any{"2024-01-01T00:00:00.000Z", "2024-01-02T00:00:00.000Z"},
				"city":          []any{"Seoul", nil},
			})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cat := wave3Catalog(wave3Config(server.URL), server.Client())

	search := wave3Object(t, wave3Must(t, cat, "immich_assets_search", map[string]any{"query": "mountain", "page": 1, "size": 1}))
	asset := wave3Array(t, search["assets"])[0].(map[string]any)
	if search["has_more"] != true || search["next_page"] != float64(2) || asset["city"] != "Seoul" || asset["taken_at"] != "2026-01-01T00:00:00.000Z" {
		t.Errorf("search=%v", search)
	}
	if smart["query"] != "mountain" || smart["page"] != float64(1) || smart["size"] != float64(1) {
		t.Errorf("smart=%v", smart)
	}

	albums := wave3Object(t, wave3Must(t, cat, "immich_albums_list", map[string]any{"search": "tri", "size": 1}))
	if albums["total"] != float64(1) || albums["has_more"] != false {
		t.Errorf("albums=%v", albums)
	}

	albumAssets := wave3Object(t, wave3Must(t, cat, "immich_album_assets_list", map[string]any{"album_id": "alb", "size": 7}))
	filter := metadata["filter"].(map[string]any)
	if albumAssets["returned"] != float64(1) || filter["albumIds"].(map[string]any)["any"].([]any)[0] != "alb" {
		t.Errorf("albumAssets=%v metadata=%v", albumAssets, metadata)
	}
	wave3Must(t, cat, "immich_tag_assets_list", map[string]any{"tag_id": "tag"})
	if metadata["filter"].(map[string]any)["tagIds"] == nil {
		t.Errorf("tag filter=%v", metadata)
	}

	people := wave3Object(t, wave3Must(t, cat, "immich_people_list", map[string]any{"name": "Ada", "page": 1}))
	if people["has_more"] != true || people["next_page"] != float64(2) {
		t.Errorf("people=%v", people)
	}
	if person := wave3Object(t, wave3Must(t, cat, "immich_person_get", map[string]any{"person_id": "p1"})); person["person"].(map[string]any)["name"] != "Ada" {
		t.Errorf("person=%v", person)
	}

	tags := wave3Object(t, wave3Must(t, cat, "immich_tags_list", map[string]any{"limit": 1, "offset": 1}))
	if tags["count"] != float64(0) || tags["has_more"] != false {
		t.Errorf("tags=%v", tags)
	}
	buckets := wave3Object(t, wave3Must(t, cat, "immich_timeline_buckets_list", map[string]any{"limit": 1}))
	if buckets["count"] != float64(1) || buckets["has_more"] != true || buckets["pagination_mode"] != "local" {
		t.Errorf("buckets=%v", buckets)
	}
	bucket := wave3Object(t, wave3Must(t, cat, "immich_timeline_bucket_get", map[string]any{"time_bucket": "2024-01-01", "limit": 1}))
	assets := wave3Array(t, bucket["assets"])
	if len(assets) != 1 || assets[0].(map[string]any)["type"] != "IMAGE" || bucket["next_offset"] != float64(1) {
		t.Errorf("bucket=%v", bucket)
	}
}

func TestImmichWritesAndValidation(t *testing.T) {
	var calls atomic.Int32
	var albumBody, assetBody, personBody, mergeBody, linkBody, albumAssetsBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.Method + " " + r.URL.Path {
		case "POST /api/albums":
			albumBody = wave3Body(t, r)
			wave3Reply(w, map[string]any{"id": "alb1", "albumName": albumBody["albumName"], "description": albumBody["description"]})
		case "PATCH /api/albums/alb1":
			albumBody = wave3Body(t, r)
			wave3Reply(w, map[string]any{"id": "alb1", "albumName": "New", "description": nil})
		case "DELETE /api/albums/alb1":
			wave3Reply(w, map[string]any{"success": true})
		case "PUT /api/albums/alb1/assets":
			albumAssetsBody = wave3Body(t, r)
			if albumAssetsBody["ids"].([]any)[0] == "bad" {
				w.WriteHeader(400)
				wave3Reply(w, map[string]any{"message": "bad id"})
				return
			}
			wave3Reply(w, []any{map[string]any{"id": "a1", "success": true}})
		case "DELETE /api/albums/alb1/assets":
			albumAssetsBody = wave3Body(t, r)
			wave3Reply(w, []any{map[string]any{"id": "a1", "success": false, "error": "not_member"}})
		case "PUT /api/assets":
			assetBody = wave3Body(t, r)
			wave3Reply(w, map[string]any{"success": true})
		case "DELETE /api/assets":
			assetBody = wave3Body(t, r)
			wave3Reply(w, map[string]any{"success": true})
		case "PUT /api/people/p1":
			personBody = wave3Body(t, r)
			wave3Reply(w, map[string]any{"id": "p1", "name": "Ada", "birthDate": personBody["birthDate"], "isHidden": personBody["isHidden"]})
		case "POST /api/people/p1/merge":
			mergeBody = wave3Body(t, r)
			wave3Reply(w, []any{map[string]any{"id": "p2", "success": true}, map[string]any{"id": "p3", "success": false, "error": "no_faces"}})
		case "POST /api/shared-links":
			linkBody = wave3Body(t, r)
			wave3Reply(w, map[string]any{"id": "l9", "type": linkBody["type"], "album": map[string]any{"id": "alb1"}, "assets": []any{}, "key": "k"})
		case "DELETE /api/shared-links/l9":
			wave3Reply(w, map[string]any{"success": true})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cat := wave3Catalog(wave3Config(server.URL), server.Client())

	created := wave3Object(t, wave3Must(t, cat, "immich_album_create", map[string]any{"album_name": " Trip ", "asset_ids": []any{"a1", "a1"}}))
	ids := albumBody["assetIds"].([]any)
	if created["created"] != true || len(ids) != 1 || ids[0] != "a1" {
		t.Errorf("created=%v body=%v", created, albumBody)
	}
	wave3Must(t, cat, "immich_album_update", map[string]any{"album_id": "alb1", "album_name": "New", "clear_description": true})
	if _, ok := albumBody["description"]; !ok || albumBody["description"] != nil {
		t.Errorf("album update=%v", albumBody)
	}
	membership := wave3Object(t, wave3Must(t, cat, "immich_album_assets_add", map[string]any{"album_id": "alb1", "asset_ids": []any{"a1"}}))
	if membership["succeeded"] != float64(1) || membership["requested"] != float64(1) {
		t.Errorf("membership=%v", membership)
	}
	removed := wave3Object(t, wave3Must(t, cat, "immich_album_assets_remove", map[string]any{"album_id": "alb1", "asset_ids": []any{"a1"}}))
	if removed["succeeded"] != float64(0) {
		t.Errorf("removed=%v", removed)
	}

	wave3Must(t, cat, "immich_asset_update", map[string]any{"asset_id": "a1", "is_favorite": true, "rating": 5,
		"latitude": 37.5, "longitude": -122.1, "visibility": "ARCHIVE"})
	if assetBody["rating"] != float64(5) || assetBody["visibility"] != "archive" || assetBody["ids"].([]any)[0] != "a1" {
		t.Errorf("asset update=%v", assetBody)
	}
	trashed := wave3Object(t, wave3Must(t, cat, "immich_asset_trash", map[string]any{"asset_ids": []any{"a1"}}))
	if trashed["trashed"] != true || trashed["count"] != float64(1) {
		t.Errorf("trash=%v", trashed)
	}
	wave3Must(t, cat, "immich_person_update", map[string]any{"person_id": "p1", "name": "Ada", "birth_date": "1990-01-31", "is_hidden": true})
	if personBody["birthDate"] != "1990-01-31" || personBody["isHidden"] != true {
		t.Errorf("person=%v", personBody)
	}
	merged := wave3Object(t, wave3Must(t, cat, "immich_person_merge", map[string]any{"person_id": "p1", "merge_ids": []any{"p2", "p3"}}))
	if merged["succeeded"] != float64(1) || len(mergeBody["ids"].([]any)) != 2 {
		t.Errorf("merge=%v body=%v", merged, mergeBody)
	}
	link := wave3Object(t, wave3Must(t, cat, "immich_shared_link_create", map[string]any{
		"link_type": "album", "album_id": "alb1", "description": "Trip", "expires_at": "2026-12-31T00:00:00Z", "password": "pw",
	}))
	if link["created"] != true || linkBody["type"] != "ALBUM" || linkBody["allowDownload"] != true {
		t.Errorf("link=%v body=%v", link, linkBody)
	}
	wave3Must(t, cat, "immich_shared_link_delete", map[string]any{"link_id": "l9"})
	wave3Must(t, cat, "immich_album_delete", map[string]any{"album_id": "alb1"})

	before := calls.Load()
	for _, tc := range []struct {
		name    string
		args    map[string]any
		message string
	}{
		{"immich_album_create", map[string]any{"album_name": ""}, "album_name is required."},
		{"immich_album_update", map[string]any{"album_id": "alb1"}, "Provide at least one field to update."},
		{"immich_album_update", map[string]any{"album_id": "alb1", "description": "x", "clear_description": true}, "not both"},
		{"immich_asset_update", map[string]any{"asset_id": "a1", "rating": 6}, "rating must be between -1 and 5."},
		{"immich_asset_update", map[string]any{"asset_id": "a1", "latitude": 91}, "latitude must be between -90 and 90."},
		{"immich_asset_update", map[string]any{"asset_id": "a1", "visibility": "public"}, "visibility must be archive"},
		{"immich_album_assets_add", map[string]any{"album_id": "alb1", "asset_ids": []any{}}, "must contain at least one ID."},
		{"immich_person_update", map[string]any{"person_id": "p1", "birth_date": "31/01/1990"}, "must be a date like 1990-01-31."},
		{"immich_shared_link_create", map[string]any{"link_type": "assets"}, "link_type must be album or individual."},
		{"immich_shared_link_create", map[string]any{"link_type": "album"}, "album_id is required for link_type=album."},
		{"immich_shared_link_create", map[string]any{"link_type": "individual"}, "asset_ids must contain at least one ID."},
		{"immich_shared_link_create", map[string]any{"link_type": "album", "album_id": "alb1", "asset_ids": []any{"a1"}}, "only used with link_type=individual."},
	} {
		text, err := wave3Call(t, cat, wave3Alice(), tc.name, tc.args)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !strings.Contains(text, tc.message) {
			t.Errorf("%s: %s", tc.name, text)
		}
	}
	if calls.Load() != before {
		t.Errorf("invalid calls reached upstream")
	}
}

func TestImmichPreviewImage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "image/*" {
			t.Errorf("accept=%q", r.Header.Get("Accept"))
		}
		switch r.URL.Path {
		case "/api/assets/small/thumbnail":
			if r.URL.Query().Get("size") != "thumbnail" && r.URL.Query().Get("size") != "preview" {
				t.Errorf("size=%q", r.URL.Query().Get("size"))
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("small-jpeg"))
		case "/api/assets/big/thumbnail":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(bytes.Repeat([]byte("j"), immichMaxPreviewBytes+1))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cat := wave3Catalog(wave3Config(server.URL), server.Client())
	tool, _ := cat.Get("immich_asset_preview_get")
	value, err := tool.Handler(wave3Alice(), map[string]any{"asset_id": "small"})
	if err != nil {
		t.Fatal(err)
	}
	result, ok := value.(*mcpproto.CallToolResult)
	if !ok || len(result.Content) != 1 || result.Content[0].Type != "image" || result.Content[0].MIMEType != "image/jpeg" {
		t.Fatalf("preview=%#v", value)
	}

	tooLarge := wave3Must(t, cat, "immich_asset_preview_get", map[string]any{"asset_id": "big"})
	if !strings.Contains(tooLarge, "exceeds 300000 bytes") || !strings.Contains(tooLarge, "immich/thumbnail") {
		t.Errorf("too large=%s", tooLarge)
	}
	missing := wave3Must(t, cat, "immich_asset_preview_get", map[string]any{"asset_id": "gone"})
	if !strings.Contains(missing, "upstream returned HTTP 404.") {
		t.Errorf("missing=%s", missing)
	}
	badSize := wave3Must(t, cat, "immich_asset_preview_get", map[string]any{"asset_id": "small", "size": "fullsize"})
	if !strings.Contains(badSize, "size must be thumbnail or preview.") {
		t.Errorf("bad size=%s", badSize)
	}
}

func TestImmichTransfers(t *testing.T) {
	var uploaded map[string]string
	var albumIDs map[string]any
	albumFailure := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/assets":
			if r.Header.Get("X-Api-Key") != "alice-immich" {
				t.Errorf("api key %q", r.Header.Get("X-Api-Key"))
			}
			fields, files, _ := wave3Multipart(t, r)
			uploaded = fields
			if string(files["assetData"]) != "jpeg-bytes" {
				t.Errorf("asset bytes %q", files["assetData"])
			}
			wave3Reply(w, map[string]any{"id": "a1", "status": "created"})
		case "PUT /api/albums/alb/assets":
			albumIDs = wave3Body(t, r)
			if albumFailure {
				w.WriteHeader(500)
				wave3Reply(w, map[string]any{"message": "album down"})
				return
			}
			wave3Reply(w, []any{map[string]any{"id": "a1", "success": true}})
		case "GET /api/assets/a1/original":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Disposition", `attachment; filename="IMG_1.jpg"`)
			w.Header().Set("ETag", `"e1"`)
			_, _ = w.Write([]byte("original-bytes"))
		case "GET /api/assets/a1/thumbnail":
			if r.URL.Query().Get("size") != "preview" {
				t.Errorf("thumbnail size=%q", r.URL.Query().Get("size"))
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("thumb-bytes"))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg := wave3Config(server.URL)
	registry := wave3Registry(t, cfg, server.Client())

	result, err := wave3Upload(t, registry, "immich", "asset",
		map[string]string{"fileCreatedAt": "2024-01-01T00:00:00.000Z", "fileModifiedAt": "2024-01-02T00:00:00.000Z", "album_id": "alb"},
		"beach 데이터.jpg", "image/jpeg", []byte("jpeg-bytes"))
	if err != nil {
		t.Fatal(err)
	}
	if result["id"] != "a1" || result["duplicate"] != false || result["filename"] != "beach 데이터.jpg" {
		t.Errorf("upload=%v", result)
	}
	if uploaded["fileCreatedAt"] != "2024-01-01T00:00:00.000Z" || uploaded["filename"] != "beach 데이터.jpg" {
		t.Errorf("fields=%v", uploaded)
	}
	album := result["album"].(map[string]any)
	if album["succeeded"] != 1 || albumIDs["ids"].([]any)[0] != "a1" {
		t.Errorf("album=%v ids=%v", album, albumIDs)
	}

	albumFailure = true
	failed, err := wave3Upload(t, registry, "immich", "asset",
		map[string]string{"fileCreatedAt": "2024-01-01T00:00:00.000Z", "fileModifiedAt": "2024-01-01T00:00:00.000Z", "album_id": "alb"},
		"x.jpg", "image/jpeg", []byte("jpeg-bytes"))
	if err != nil {
		t.Fatal(err)
	}
	if partial := failed["album"].(map[string]any); partial["succeeded"] != 0 || partial["status"] != 500 {
		t.Errorf("partial=%v", partial)
	}

	if _, err := wave3Upload(t, registry, "immich", "asset",
		map[string]string{"fileCreatedAt": "2024-01-01T00:00:00.000Z"}, "x", "image/jpeg", []byte("x")); err == nil || !strings.Contains(err.Error(), "fileModifiedAt") {
		t.Errorf("missing date: %v", err)
	}

	original, err := wave3Download(t, registry, "immich", "original", map[string]string{"asset_id": "a1"})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(original.Body)
	_ = original.Body.Close()
	if string(data) != "original-bytes" || original.Filename != "IMG_1.jpg" || original.Headers.Get("ETag") != `"e1"` {
		t.Errorf("original=%v body=%q", original, data)
	}
	thumbnail, err := wave3Download(t, registry, "immich", "thumbnail", map[string]string{"asset_id": "a1", "size": "preview"})
	if err != nil {
		t.Fatal(err)
	}
	data, _ = io.ReadAll(thumbnail.Body)
	_ = thumbnail.Body.Close()
	if string(data) != "thumb-bytes" || thumbnail.ContentType != "image/jpeg" {
		t.Errorf("thumbnail=%v body=%q", thumbnail, data)
	}
	if _, err := wave3Download(t, registry, "immich", "thumbnail", map[string]string{"asset_id": "a1", "size": "original"}); err == nil {
		t.Error("bad thumbnail size accepted")
	}
}

func TestImmichTransferInfo(t *testing.T) {
	cat := wave3Catalog(wave3Config("http://immich.local"), nil)
	asset := wave3Object(t, wave3Must(t, cat, "immich_asset_transfer_info_get", nil))
	if asset["endpoint"] != "/mcp/knowledge/transfer/immich/asset" ||
		asset["upload"].(map[string]any)["available"] != true || asset["download"].(map[string]any)["available"] != false {
		t.Errorf("asset=%v", asset)
	}
	params := wave3Array(t, asset["required_params"])
	if len(params) != 2 || params[0] != "fileCreatedAt" || params[1] != "fileModifiedAt" {
		t.Errorf("params=%v", params)
	}
	original := wave3Object(t, wave3Must(t, cat, "immich_original_transfer_info_get", nil))
	if original["endpoint"] != "/mcp/knowledge/transfer/immich/original" || original["download"].(map[string]any)["available"] != true {
		t.Errorf("original=%v", original)
	}
	thumbnail := wave3Object(t, wave3Must(t, cat, "immich_thumbnail_transfer_info_get", nil))
	if thumbnail["endpoint"] != "/mcp/knowledge/transfer/immich/thumbnail" {
		t.Errorf("thumbnail=%v", thumbnail)
	}
}

// ---------------------------------------------------------------------------
// Outline
// ---------------------------------------------------------------------------

func outlineServer(t *testing.T, handler func(method string, body map[string]any, r *http.Request) (int, any)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer alice-outline" {
			t.Errorf("authorization %q", r.Header.Get("Authorization"))
		}
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		body := map[string]any{}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			body = wave3Body(t, r)
		}
		status, payload := handler(strings.TrimPrefix(r.URL.Path, "/api/"), body, r)
		if status != 0 {
			w.WriteHeader(status)
		}
		wave3Reply(w, payload)
	}))
}

func TestOutlineReads(t *testing.T) {
	server := outlineServer(t, func(method string, body map[string]any, r *http.Request) (int, any) {
		switch method {
		case "collections.list":
			if body["limit"] != float64(50) {
				t.Errorf("collections list=%v", body)
			}
			return 0, map[string]any{"data": []any{map[string]any{"id": "col", "name": "Wiki", "description": "d"}}}
		case "collections.info":
			return 0, map[string]any{"data": map[string]any{"id": "col", "name": "Wiki", "permission": "read"}}
		case "documents.list":
			if body["collectionId"] != "col" || body["limit"] != float64(2) || body["offset"] != float64(1) {
				t.Errorf("documents list=%v", body)
			}
			return 0, map[string]any{"pagination": map[string]any{"total": 3}, "data": []any{
				map[string]any{"id": "doc", "title": "Doc", "collectionId": "col"},
			}}
		case "documents.search":
			if body["query"] != "wiki" || body["documentId"] != "doc" {
				t.Errorf("search=%v", body)
			}
			return 0, map[string]any{"pagination": map[string]any{"total": 1}, "data": []any{
				map[string]any{"document": map[string]any{"id": "doc", "title": "Doc"}, "context": "snippet"},
			}}
		case "documents.info":
			return 0, map[string]any{"data": map[string]any{"id": "doc", "title": "Doc", "text": "hello"}}
		default:
			t.Errorf("unexpected method %s", method)
			return 404, map[string]any{}
		}
	})
	defer server.Close()
	cat := wave3Catalog(wave3Config(server.URL), server.Client())

	collections := wave3Object(t, wave3Must(t, cat, "outline_collections_list", nil))
	if collections["count"] != float64(1) {
		t.Errorf("collections=%v", collections)
	}
	collection := wave3Object(t, wave3Must(t, cat, "outline_collection_get", map[string]any{"collection_id": "col"}))
	if collection["collection"].(map[string]any)["name"] != "Wiki" {
		t.Errorf("collection=%v", collection)
	}
	documents := wave3Object(t, wave3Must(t, cat, "outline_documents_list", map[string]any{"collection_id": "col", "limit": 2, "offset": 1}))
	if documents["returned"] != float64(1) || documents["total"] != float64(3) || documents["next_offset"] != float64(2) {
		t.Errorf("documents=%v", documents)
	}
	search := wave3Object(t, wave3Must(t, cat, "outline_documents_search", map[string]any{"query": "wiki", "document_id": "doc"}))
	hit := wave3Array(t, search["results"])[0].(map[string]any)
	if search["count"] != float64(1) || hit["context"] != "snippet" {
		t.Errorf("search=%v", search)
	}
	document := wave3Object(t, wave3Must(t, cat, "outline_document_get", map[string]any{"document_id": "doc"}))
	if document["text"] != "hello" {
		t.Errorf("document=%v", document)
	}
	if text := wave3Must(t, cat, "outline_document_get", map[string]any{"document_id": " "}); text != "Error: document_id is required." {
		t.Errorf("empty id=%q", text)
	}
}

func TestOutlineWrites(t *testing.T) {
	var calls atomic.Int32
	var last map[string]any
	server := outlineServer(t, func(method string, body map[string]any, r *http.Request) (int, any) {
		calls.Add(1)
		last = body
		switch method {
		case "collections.create", "collections.update":
			return 0, map[string]any{"data": map[string]any{"id": "col", "name": body["name"]}}
		case "collections.delete", "documents.delete", "comments.delete", "shares.revoke":
			return 0, map[string]any{"success": true}
		case "documents.create":
			return 0, map[string]any{"data": map[string]any{"id": "doc", "title": body["title"]}}
		case "documents.update", "documents.archive", "documents.unpublish", "documents.restore":
			return 0, map[string]any{"data": map[string]any{"id": "doc", "title": "Doc"}}
		case "documents.move":
			return 0, map[string]any{"data": map[string]any{"documents": []any{map[string]any{"id": "doc", "title": "Doc"}}}}
		case "comments.create", "comments.update":
			return 0, map[string]any{"data": map[string]any{"id": "com", "documentId": "doc",
				"data": map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph",
					"content": []any{map[string]any{"type": "text", "text": body["text"]}}}}}}}
		case "shares.create":
			return 0, map[string]any{"data": map[string]any{"id": "share", "documentId": "doc", "published": body["published"]}}
		case "documents.templatize":
			return 0, map[string]any{"data": map[string]any{"id": "tpl", "title": "T", "collectionId": body["collectionId"]}}
		default:
			t.Errorf("unexpected method %s", method)
			return 404, map[string]any{}
		}
	})
	defer server.Close()
	cat := wave3Catalog(wave3Config(server.URL), server.Client())

	if out := wave3Object(t, wave3Must(t, cat, "outline_collection_create", map[string]any{"name": "Wiki", "permission": "READ_WRITE"})); out["created"] != true {
		t.Errorf("collection create=%v", out)
	}
	if last["permission"] != "read_write" {
		t.Errorf("permission=%v", last)
	}
	wave3Must(t, cat, "outline_collection_update", map[string]any{"collection_id": "col", "description": ""})
	if description, ok := last["description"]; !ok || description != "" {
		t.Errorf("clear description=%v", last)
	}
	wave3Must(t, cat, "outline_collection_delete", map[string]any{"collection_id": "col"})

	doc := wave3Object(t, wave3Must(t, cat, "outline_document_create", map[string]any{"title": "Doc", "text": "body", "collection_id": "col", "publish": true}))
	if doc["created"] != true || last["publish"] != true {
		t.Errorf("document create=%v last=%v", doc, last)
	}
	if text := wave3Must(t, cat, "outline_document_create", map[string]any{"title": "Doc", "publish": true}); !strings.Contains(text, "requires collection_id or parent_document_id") {
		t.Errorf("publish validation=%s", text)
	}
	wave3Must(t, cat, "outline_document_update", map[string]any{"document_id": "doc", "text": ""})
	if text, ok := last["text"]; !ok || text != "" {
		t.Errorf("clear text=%v", last)
	}
	wave3Must(t, cat, "outline_document_archive", map[string]any{"document_id": "doc"})
	wave3Must(t, cat, "outline_document_unpublish", map[string]any{"document_id": "doc", "detach": true})
	if last["detach"] != true {
		t.Errorf("detach=%v", last)
	}
	wave3Must(t, cat, "outline_document_delete", map[string]any{"document_id": "doc", "permanent": true})
	if last["permanent"] != true {
		t.Errorf("permanent=%v", last)
	}

	moved := wave3Object(t, wave3Must(t, cat, "outline_document_move", map[string]any{"document_id": "doc", "parent_document_id": "parent", "index": 2}))
	if moved["moved"] != true || len(wave3Array(t, moved["documents"])) != 1 || last["index"] != float64(2) {
		t.Errorf("move=%v last=%v", moved, last)
	}
	if text := wave3Must(t, cat, "outline_document_move", map[string]any{"document_id": "doc"}); !strings.Contains(text, "collection_id or parent_document_id is required.") {
		t.Errorf("move validation=%s", text)
	}
	restored := wave3Object(t, wave3Must(t, cat, "outline_document_restore", map[string]any{"document_id": "doc", "revision_id": "rev"}))
	if restored["restored"] != true || last["revisionId"] != "rev" {
		t.Errorf("restore=%v last=%v", restored, last)
	}

	comment := wave3Object(t, wave3Must(t, cat, "outline_comment_create", map[string]any{"document_id": "doc", "text": "**hi**"}))
	if comment["created"] != true || comment["comment"].(map[string]any)["text"] != "**hi**" {
		t.Errorf("comment=%v", comment)
	}
	wave3Must(t, cat, "outline_comment_update", map[string]any{"comment_id": "com", "text": "new"})
	wave3Must(t, cat, "outline_comment_delete", map[string]any{"comment_id": "com"})

	share := wave3Object(t, wave3Must(t, cat, "outline_share_create", map[string]any{"document_id": "doc", "published": true, "include_child_documents": true}))
	if share["share"].(map[string]any)["published"] != true || last["includeChildDocuments"] != true {
		t.Errorf("share=%v last=%v", share, last)
	}
	wave3Must(t, cat, "outline_share_revoke", map[string]any{"share_id": "share"})

	template := wave3Object(t, wave3Must(t, cat, "outline_document_template_create", map[string]any{"document_id": "doc", "collection_id": "col"}))
	if template["template"].(map[string]any)["id"] != "tpl" {
		t.Errorf("template=%v", template)
	}
	fromTemplate := wave3Object(t, wave3Must(t, cat, "outline_document_from_template_create", map[string]any{"template_id": "tpl", "title": "New", "collection_id": "col"}))
	if fromTemplate["created"] != true || last["templateId"] != "tpl" || last["title"] != "New" {
		t.Errorf("from template=%v last=%v", fromTemplate, last)
	}

	before := calls.Load()
	for _, tc := range []struct {
		name    string
		args    map[string]any
		message string
	}{
		{"outline_collection_create", map[string]any{"name": " "}, "name is required."},
		{"outline_collection_create", map[string]any{"name": "x", "permission": "write"}, "permission must be read or read_write."},
		{"outline_collection_update", map[string]any{"collection_id": "col"}, "Provide at least one field to update."},
		{"outline_document_update", map[string]any{"document_id": "doc"}, "Provide at least one field to update."},
		{"outline_document_export", map[string]any{"document_id": "doc", "chunk_size": 0}, "chunk_size must be between"},
		{"outline_revisions_list", map[string]any{"document_id": "doc", "limit": 0}, "limit must be between"},
		{"outline_comment_create", map[string]any{"document_id": "doc", "text": "  "}, "text is required."},
		{"outline_document_from_template_create", map[string]any{"template_id": "tpl", "publish": true}, "requires collection_id or parent_document_id"},
	} {
		text, err := wave3Call(t, cat, wave3Alice(), tc.name, tc.args)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !strings.Contains(text, tc.message) {
			t.Errorf("%s: %s", tc.name, text)
		}
	}
	if calls.Load() != before {
		t.Errorf("invalid calls reached upstream")
	}
}

func TestOutlineChunkingRevisionsCommentsAndShares(t *testing.T) {
	markdown := "# Title\n" + strings.Repeat("0123456789", 40)
	server := outlineServer(t, func(method string, body map[string]any, r *http.Request) (int, any) {
		switch method {
		case "documents.export":
			return 0, map[string]any{"data": markdown}
		case "documents.info":
			return 0, map[string]any{"data": map[string]any{"id": "doc", "title": "Doc"}}
		case "revisions.list":
			if body["limit"] != float64(2) || body["offset"] != float64(4) {
				t.Errorf("revisions list=%v", body)
			}
			return 0, map[string]any{"pagination": map[string]any{"total": 10}, "data": []any{
				map[string]any{"id": "rev", "documentId": "doc", "text": markdown, "createdBy": map[string]any{"name": "Il"}},
				map[string]any{"id": "rev2", "documentId": "doc", "text": markdown},
			}}
		case "revisions.info":
			return 0, map[string]any{"data": map[string]any{"id": "rev", "documentId": "doc", "text": markdown}}
		case "comments.list":
			return 0, map[string]any{"pagination": map[string]any{"total": 3}, "data": []any{
				map[string]any{"id": "com", "documentId": "doc", "createdBy": map[string]any{"name": "Il"},
					"data": map[string]any{"type": "doc", "content": []any{
						map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "hi"}}},
						map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "two"}}},
					}}},
			}}
		case "shares.list":
			return 0, map[string]any{"pagination": map[string]any{"total": 2}, "data": []any{
				map[string]any{"id": "share", "documentId": "doc", "published": true},
			}}
		case "templates.list":
			return 0, map[string]any{"pagination": map[string]any{"total": 1}, "data": []any{
				map[string]any{"id": "tpl", "title": "T", "collectionId": "col", "data": map[string]any{"big": "x"}},
			}}
		default:
			t.Errorf("unexpected method %s", method)
			return 404, map[string]any{}
		}
	})
	defer server.Close()
	cat := wave3Catalog(wave3Config(server.URL), server.Client())

	var text string
	offset := 0
	for {
		chunk := wave3Object(t, wave3Must(t, cat, "outline_document_export", map[string]any{"document_id": "doc", "offset": offset, "chunk_size": 100}))
		text += chunk["text"].(string)
		if chunk["has_more"] != true {
			if chunk["next_offset"] != nil {
				t.Errorf("final chunk=%v", chunk)
			}
			break
		}
		offset = int(chunk["next_offset"].(float64))
		if offset > len(markdown)+100 {
			t.Fatal("chunk loop did not terminate")
		}
	}
	if text != markdown {
		t.Errorf("export text mismatch: %d vs %d", len(text), len(markdown))
	}

	revision := wave3Object(t, wave3Must(t, cat, "outline_revision_get", map[string]any{"revision_id": "rev", "offset": 5, "chunk_size": 100}))
	if revision["text"] != markdown[5:105] || revision["next_offset"] != float64(105) {
		t.Errorf("revision chunk=%v", revision)
	}
	if _, ok := revision["revision"].(map[string]any)["text"]; ok {
		t.Error("revision summary leaked text")
	}
	revisions := wave3Object(t, wave3Must(t, cat, "outline_revisions_list", map[string]any{"document_id": "doc", "limit": 2, "offset": 4}))
	if revisions["returned"] != float64(2) || revisions["has_more"] != true || revisions["next_offset"] != float64(6) {
		t.Errorf("revisions=%v", revisions)
	}

	comments := wave3Object(t, wave3Must(t, cat, "outline_comments_list", map[string]any{"document_id": "doc", "limit": 1}))
	comment := wave3Array(t, comments["comments"])[0].(map[string]any)
	if comment["text"] != "hi\ntwo" || comments["next_offset"] != float64(1) {
		t.Errorf("comments=%v", comments)
	}
	shares := wave3Object(t, wave3Must(t, cat, "outline_shares_list", map[string]any{"limit": 1, "query": "x"}))
	if shares["total"] != float64(2) || shares["next_offset"] != float64(1) {
		t.Errorf("shares=%v", shares)
	}
	templates := wave3Object(t, wave3Must(t, cat, "outline_templates_list", map[string]any{"collection_id": "col", "query": "t"}))
	template := wave3Array(t, templates["templates"])[0].(map[string]any)
	if template["id"] != "tpl" || template["title"] != "T" {
		t.Errorf("templates=%v", templates)
	}
}

func TestOutlineTransfers(t *testing.T) {
	var attachmentFields map[string]string
	var attachmentOrder [][2]string
	var importBody []byte
	var importLength int64
	var importAuthorization string
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("storage leaked authorization: %q", r.Header.Get("Authorization"))
		}
		body, _ := io.ReadAll(r.Body)
		switch r.Method + " " + r.URL.Path {
		case "POST /bucket":
			_, _, order := wave3Multipart(t, &http.Request{Header: r.Header, Body: io.NopCloser(bytes.NewReader(body))})
			attachmentOrder = order
			w.WriteHeader(204)
		case "PUT /bucket/key":
			if string(body) != "hello" || r.ContentLength != 5 || r.Header.Get("X-Amz-Acl") != "private" {
				t.Errorf("put body=%q len=%d headers=%v", body, r.ContentLength, r.Header)
			}
			w.WriteHeader(200)
		default:
			http.NotFound(w, r)
		}
	}))
	defer storage.Close()

	mode := "post"
	failAttachment := false
	server := outlineServer(t, func(method string, body map[string]any, r *http.Request) (int, any) {
		switch method {
		case "attachments.create":
			attachmentFields = map[string]string{"name": body["name"].(string), "contentType": body["contentType"].(string)}
			if failAttachment {
				return 403, map[string]any{"ok": false}
			}
			attachment := map[string]any{"id": "att", "url": "/api/attachments.redirect?id=att"}
			switch mode {
			case "s3":
				return 0, json.RawMessage(fmt.Sprintf(`{"data":{"mode":"post","uploadUrl":%q,"form":{"key":"uploads/k","Content-Type":%q},"attachment":{"id":"att","url":"/api/attachments.redirect?id=att"}}}`,
					storage.URL+"/bucket", body["contentType"]))
			case "put":
				return 0, map[string]any{"data": map[string]any{"mode": "put", "url": storage.URL + "/bucket/key",
					"headers":    map[string]any{"Content-Type": body["contentType"], "x-amz-acl": "private", "Content-Length": "1"},
					"attachment": attachment}}
			default:
				return 0, map[string]any{"data": map[string]any{"mode": "post", "uploadUrl": "/api/files.create",
					"form": map[string]any{"key": "uploads/k", "signature": "sig"}, "attachment": attachment}}
			}
		case "documents.import":
			raw, _ := io.ReadAll(r.Body)
			importBody = raw
			importLength = r.ContentLength
			importAuthorization = r.Header.Get("Authorization")
			fields, files, order := wave3Multipart(t, &http.Request{Header: r.Header, Body: io.NopCloser(bytes.NewReader(raw))})
			if fields["collectionId"] != "col" || fields["publish"] != "true" {
				t.Errorf("import fields=%v", fields)
			}
			if string(files["file"]) != "# Hello" || len(order) == 0 || order[len(order)-1][0] != "file" {
				t.Errorf("import files=%v order=%v", files, order)
			}
			return 0, map[string]any{"data": map[string]any{"id": "doc", "title": "Imported"}}
		case "documents.export":
			return 0, map[string]any{"data": "# Title\n\nbody"}
		case "documents.info":
			return 0, map[string]any{"data": map[string]any{"id": "doc", "title": "My Doc / 1"}}
		default:
			t.Errorf("unexpected method %s", method)
			return 404, map[string]any{}
		}
	})
	defer server.Close()

	// The local files.create target is handled by the Outline server.
	localHandler := server.Config.Handler
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/files.create" {
			body, _ := io.ReadAll(r.Body)
			if r.Header.Get("Authorization") != "Bearer alice-outline" {
				t.Errorf("local upload authorization %q", r.Header.Get("Authorization"))
			}
			if r.ContentLength != int64(len(body)) {
				t.Errorf("content-length=%d body=%d", r.ContentLength, len(body))
			}
			fields, _, order := wave3Multipart(t, &http.Request{Header: r.Header, Body: io.NopCloser(bytes.NewReader(body))})
			attachmentOrder = order
			if fields["key"] != "uploads/k" || fields["signature"] != "sig" {
				t.Errorf("local form=%v", fields)
			}
			w.WriteHeader(204)
			return
		}
		localHandler.ServeHTTP(w, r)
	})

	cfg := wave3Config(server.URL)
	registry := wave3Registry(t, cfg, server.Client())

	data := []byte("\x89PNG fake image bytes")
	result, err := wave3Upload(t, registry, "outline", "attachment", map[string]string{"document_id": "doc"}, "pic.png", "image/png", data)
	if err != nil {
		t.Fatal(err)
	}
	if result["attachment_id"] != "att" || result["markdown"] != "![pic.png](/api/attachments.redirect?id=att)" {
		t.Errorf("attachment=%v", result)
	}
	if attachmentFields["name"] != "pic.png" || attachmentFields["contentType"] != "image/png" {
		t.Errorf("fields=%v", attachmentFields)
	}
	if len(attachmentOrder) != 3 || attachmentOrder[2][0] != "file" || attachmentOrder[2][1] != string(data) {
		t.Errorf("order=%v", attachmentOrder)
	}

	mode = "s3"
	s3Result, err := wave3Upload(t, registry, "outline", "attachment", nil, "a [b].pdf", "application/pdf", []byte("%PDF"))
	if err != nil {
		t.Fatal(err)
	}
	if s3Result["markdown"] != "[a (b).pdf](/api/attachments.redirect?id=att)" {
		t.Errorf("s3 markdown=%v", s3Result)
	}
	if len(attachmentOrder) != 3 || attachmentOrder[0][0] != "key" || attachmentOrder[2][0] != "file" {
		t.Errorf("s3 order=%v", attachmentOrder)
	}

	mode = "put"
	if _, err := wave3Upload(t, registry, "outline", "attachment", nil, "n.txt", "text/plain", []byte("hello")); err != nil {
		t.Fatal(err)
	}

	if _, err := wave3Upload(t, registry, "outline", "attachment", nil, "", "text/plain", []byte("x")); err == nil || !strings.Contains(err.Error(), "filename is required") {
		t.Errorf("missing filename: %v", err)
	}
	failAttachment = true
	if _, err := wave3Upload(t, registry, "outline", "attachment", nil, "a.txt", "text/plain", []byte("x")); err == nil || !strings.Contains(err.Error(), "Outline denied the attachment (HTTP 403)") {
		t.Errorf("denied attachment: %v", err)
	}
	failAttachment = false

	importedResult, err := wave3Upload(t, registry, "outline", "import", map[string]string{"collection_id": "col", "publish": "true"}, "note.md", "text/markdown", []byte("# Hello"))
	if err != nil {
		t.Fatal(err)
	}
	if importedResult["document"].(map[string]any)["id"] != "doc" {
		t.Errorf("import=%v", importedResult)
	}
	if importLength != int64(len(importBody)) || importAuthorization != "Bearer alice-outline" {
		t.Errorf("import length=%d body=%d auth=%q", importLength, len(importBody), importAuthorization)
	}
	if !bytes.Contains(importBody, []byte("filename=\"note.md\"")) || !bytes.Contains(importBody, []byte("Content-Type: text/markdown")) {
		t.Errorf("import body=%q", importBody)
	}

	if _, err := wave3Upload(t, registry, "outline", "import", nil, "a.txt", "text/plain", []byte("x")); err == nil || !strings.Contains(err.Error(), "collection_id or parent_document_id") {
		t.Errorf("import target: %v", err)
	}
	if _, err := wave3Upload(t, registry, "outline", "import", map[string]string{"collection_id": "col"}, "a.bin", "application/octet-stream", []byte("x")); err == nil || !strings.Contains(err.Error(), "Import supports") {
		t.Errorf("import extension: %v", err)
	}
	if _, err := wave3Upload(t, registry, "outline", "import", map[string]string{"collection_id": "col", "publish": "maybe"}, "a.txt", "text/plain", []byte("x")); err == nil || !strings.Contains(err.Error(), "publish must be true or false") {
		t.Errorf("import publish: %v", err)
	}

	download, err := wave3Download(t, registry, "outline", "export", map[string]string{"id": "doc"})
	if err != nil {
		t.Fatal(err)
	}
	exported, _ := io.ReadAll(download.Body)
	_ = download.Body.Close()
	if string(exported) != "# Title\n\nbody" || download.Filename != "My-Doc-1.md" || download.ContentType != "text/markdown" {
		t.Errorf("export=%v body=%q", download, exported)
	}
	if download.ContentLength == nil || *download.ContentLength != int64(len(exported)) {
		t.Errorf("export length=%v", download.ContentLength)
	}
	if _, err := wave3Download(t, registry, "outline", "export", nil); err == nil {
		t.Error("missing export id accepted")
	}
}

func TestOutlineTransferInfo(t *testing.T) {
	cat := wave3Catalog(wave3Config("http://outline.local"), nil)
	attachment := wave3Object(t, wave3Must(t, cat, "outline_attachment_transfer_info_get", nil))
	if attachment["endpoint"] != "/mcp/knowledge/transfer/outline/attachment" ||
		attachment["upload"].(map[string]any)["available"] != true || attachment["download"].(map[string]any)["available"] != false {
		t.Errorf("attachment=%v", attachment)
	}
	importInfo := wave3Object(t, wave3Must(t, cat, "outline_import_transfer_info_get", nil))
	if importInfo["endpoint"] != "/mcp/knowledge/transfer/outline/import" {
		t.Errorf("import=%v", importInfo)
	}
	if importInfo["params"].(map[string]any)["collection_id"] == nil || importInfo["params"].(map[string]any)["parent_document_id"] == nil || importInfo["params"].(map[string]any)["publish"] == nil {
		t.Errorf("import params=%v", importInfo["params"])
	}
	exportInfo := wave3Object(t, wave3Must(t, cat, "outline_export_transfer_info_get", nil))
	if exportInfo["endpoint"] != "/mcp/knowledge/transfer/outline/export" || exportInfo["download"].(map[string]any)["available"] != true {
		t.Errorf("export=%v", exportInfo)
	}
	// Transfer info must not require credentials: a user without Outline returns static data.
	if _, err := wave3Call(t, cat, wave3Context("bob@example.com"), "outline_attachment_transfer_info_get", nil); err != nil {
		t.Errorf("transfer info needs credentials: %v", err)
	}
}

func TestWave3TransferRegistrationDisabled(t *testing.T) {
	registry := transfers.NewRegistry(&config.AppConfig{})
	if err := RegisterTandoorTransfers(registry, &config.AppConfig{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := RegisterImmichTransfers(registry, &config.AppConfig{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := RegisterOutlineTransfers(registry, &config.AppConfig{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{"tandoor", "recipe_image"}, {"immich", "asset"}, {"outline", "attachment"}} {
		if _, ok := registry.Get(pair[0], pair[1]); ok {
			t.Errorf("unconfigured transfer %v registered", pair)
		}
	}
}

func TestTandoorImportTrimsAndOwnershipValidation(t *testing.T) {
	var created map[string]any
	patches := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/recipe-from-source/":
			steps := make([]any, 60)
			for index := range steps {
				steps[index] = map[string]any{"instruction": fmt.Sprintf("step %d", index), "ingredients": []any{}}
			}
			keywords := make([]any, 60)
			for index := range keywords {
				keywords[index] = map[string]any{"name": fmt.Sprintf("k%d", index)}
			}
			wave3Reply(w, map[string]any{"recipe": map[string]any{
				"name": strings.Repeat("N", 200), "description": strings.Repeat("D", 600),
				"servings": 100000, "servings_text": strings.Repeat("S", 60),
				"source_url": "", "working_time": 500000, "image_url": nil,
				"steps": steps, "keywords": keywords,
			}})
		case "POST /api/recipe/":
			created = wave3Body(t, r)
			wave3Reply(w, map[string]any{"id": 56})
		case "GET /api/recipe/55/":
			wave3Reply(w, map[string]any{"id": 55, "steps": []any{
				map[string]any{"id": 501, "ingredients": []any{map[string]any{"id": 601}}},
			}})
		case "PATCH /api/recipe/55/":
			patches++
			wave3Reply(w, map[string]any{"id": 55})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cat := wave3Catalog(wave3Config(server.URL), server.Client())

	wave3Must(t, cat, "tandoor_recipe_import", map[string]any{"url": "https://recipes.example/pane"})
	if created["name"] != strings.Repeat("N", 128) || created["description"] != strings.Repeat("D", 512) {
		t.Errorf("trimmed name/description: %d/%d", len(created["name"].(string)), len(created["description"].(string)))
	}
	if created["servings"] != float64(1000) || created["servings_text"] != strings.Repeat("S", 32) {
		t.Errorf("servings=%v text=%v", created["servings"], created["servings_text"])
	}
	if created["source_url"] != "https://recipes.example/pane" || created["working_time"] != float64(100000) {
		t.Errorf("source/time=%v/%v", created["source_url"], created["working_time"])
	}
	steps := wave3Array(t, created["steps"])
	if len(steps) != 50 || steps[0].(map[string]any)["order"] != float64(0) || len(wave3Array(t, created["keywords"])) != 50 {
		t.Errorf("steps=%d keywords=%v", len(steps), created["keywords"])
	}

	for _, tc := range []struct {
		args    map[string]any
		message string
	}{
		{map[string]any{"recipe_id": 55, "structured_steps": []any{map[string]any{"id": 999, "instruction": "x"}}}, "does not belong to this recipe"},
		{map[string]any{"recipe_id": 55, "structured_steps": []any{map[string]any{"id": 501, "ingredients": []any{map[string]any{"id": 777, "note": "x"}}}}}, "ingredient id 777 does not belong to step id 501"},
		{map[string]any{"recipe_id": 55, "structured_steps": []any{map[string]any{"id": 501, "instruction": "a"}, map[string]any{"id": 501, "instruction": "b"}}}, "duplicate step id 501"},
	} {
		text := wave3Must(t, cat, "tandoor_recipe_update", tc.args)
		if !strings.Contains(text, tc.message) {
			t.Errorf("ownership: %s", text)
		}
	}
	if patches != 0 {
		t.Errorf("invalid update reached upstream: %d", patches)
	}
}

func TestOutlineExportMissingDocument(t *testing.T) {
	server := outlineServer(t, func(method string, body map[string]any, r *http.Request) (int, any) {
		return 404, map[string]any{"ok": false}
	})
	defer server.Close()
	registry := wave3Registry(t, wave3Config(server.URL), server.Client())
	response, err := wave3Download(t, registry, "outline", "export", map[string]string{"id": "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if response.Status != 404 || response.Body == nil {
		t.Errorf("status=%d body=%v", response.Status, response.Body)
	}
}

func TestWave3UpstreamErrorsRedactCredentials(t *testing.T) {
	tandoor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		wave3Reply(w, map[string]any{"detail": "rejected alice-tandoor token"})
	}))
	defer tandoor.Close()
	cfg := wave3Config(tandoor.URL)
	cat := wave3Catalog(cfg, tandoor.Client())
	text := wave3Must(t, cat, "tandoor_recipe_create", map[string]any{"name": "x", "steps": []any{"a"}})
	if !strings.Contains(text, "HTTP 400") || strings.Contains(text, "alice-tandoor") || !strings.Contains(text, "[REDACTED]") {
		t.Errorf("tandoor error=%s", text)
	}

	immich := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		wave3Reply(w, map[string]any{"message": "bad key alice-immich"})
	}))
	defer immich.Close()
	cat = wave3Catalog(wave3Config(immich.URL), immich.Client())
	text = wave3Must(t, cat, "immich_shared_link_create", map[string]any{"link_type": "album", "album_id": "alb"})
	if !strings.Contains(text, "401") || strings.Contains(text, "alice-immich") {
		t.Errorf("immich error=%s", text)
	}

	outline := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		wave3Reply(w, map[string]any{"error": "boom alice-outline"})
	}))
	defer outline.Close()
	cat = wave3Catalog(wave3Config(outline.URL), outline.Client())
	text = wave3Must(t, cat, "outline_collections_list", nil)
	if !strings.Contains(text, "500") || strings.Contains(text, "alice-outline") {
		t.Errorf("outline error=%s", text)
	}
}
