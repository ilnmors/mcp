package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/searchindex"
	"github.com/ilnmors/ilnmors-mcp/internal/usage"
)

// schema builds a minimal JSON Schema object for the named string properties.
func schema(properties ...string) json.RawMessage {
	props := make(map[string]any, len(properties))
	for _, name := range properties {
		props[name] = map[string]any{"type": "string"}
	}
	data, err := json.Marshal(map[string]any{"type": "object", "properties": props})
	if err != nil {
		panic(err)
	}
	return data
}

func testCatalog() *catalog.Catalog {
	return catalog.NewCatalog(
		catalog.ToolDef{
			Name:        catalog.HealthToolName,
			Description: "Report overall service health",
			ReadOnly:    true,
			Idempotent:  true,
			InputSchema: schema("service"),
		},
		catalog.ToolDef{
			Name:        "kaneo_workspace_list",
			Description: "List workspaces",
			ReadOnly:    true,
			Idempotent:  true,
			InputSchema: schema("limit"),
		},
		catalog.ToolDef{
			Name:        "kaneo_project_list",
			Description: "List projects",
			ReadOnly:    true,
			Idempotent:  true,
			InputSchema: schema("workspace_id"),
		},
		catalog.ToolDef{
			Name:        "kaneo_task_list",
			Description: "List tasks in a Kanban project",
			ReadOnly:    true,
			Idempotent:  true,
			InputSchema: schema("project_id"),
		},
		catalog.ToolDef{
			Name:        "kaneo_task_create",
			Title:       "Create task",
			Description: "Create a task",
			InputSchema: schema("project_id", "title"),
		},
		catalog.ToolDef{
			Name:        "oxicloud_calendar_list",
			Description: "List calendars",
			ReadOnly:    true,
			Idempotent:  true,
		},
		catalog.ToolDef{
			Name:        "oxicloud_file_text_read",
			Description: "Read a text file from WebDAV",
			ReadOnly:    true,
			Idempotent:  true,
		},
		catalog.ToolDef{
			Name:        "oxicloud_file_text_create",
			Description: "Create a text file",
		},
		catalog.ToolDef{
			Name:        "forgejo_issue_create",
			Description: "Create an issue",
		},
	)
}

func testUser(scopes ...string) reqctx.RequestUser {
	return reqctx.RequestUser{
		Email:   "User@Example.com",
		Role:    reqctx.RoleUser,
		Scopes:  reqctx.NewStringSet(scopes...),
		Domains: reqctx.FullDomains(),
	}
}

func fullUser() reqctx.RequestUser     { return testUser(reqctx.ScopeRead, reqctx.ScopeWrite) }
func readOnlyUser() reqctx.RequestUser { return testUser(reqctx.ScopeRead) }

func TestSearchMatchesEnglishAndKoreanAliases(t *testing.T) {
	cat := testCatalog()
	user := fullUser()
	want := []string{"kaneo_task_create", "kaneo_task_list"}

	for _, query := range []string{"kanban tasks", "카네오 작업", "칸반 할일", "todo task"} {
		t.Run(query, func(t *testing.T) {
			result, err := Search(cat, user, SearchRequest{Query: query, Limit: 10}, 0)
			if err != nil {
				t.Fatalf("Search(%q): %v", query, err)
			}
			if result.Matched != len(want) {
				t.Fatalf("Search(%q) matched %d tools (%v), want %d", query, result.Matched, rowNames(result.Tools), len(want))
			}
			if got := rowNames(result.Tools); !slices.Equal(got, want) {
				t.Fatalf("Search(%q) = %v, want %v", query, got, want)
			}
		})
	}

	t.Run("Korean service and object words", func(t *testing.T) {
		result, err := Search(cat, user, SearchRequest{Query: "옥시클라우드 파일", Limit: 10}, 0)
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		wantFiles := []string{"oxicloud_file_text_create", "oxicloud_file_text_read"}
		if got := rowNames(result.Tools); !slices.Equal(got, wantFiles) {
			t.Fatalf("Korean file search = %v, want %v", got, wantFiles)
		}
	})

	t.Run("exact name beats alias expansion", func(t *testing.T) {
		result, err := Search(cat, user, SearchRequest{Query: "KANEO_TASK_LIST", Limit: 10}, 0)
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if result.Matched != 1 || result.Tools[0].Name != "kaneo_task_list" {
			t.Fatalf("exact resolve = %v, want [kaneo_task_list]", rowNames(result.Tools))
		}
	})
}

func TestSearchIndexVocabulary(t *testing.T) {
	cases := map[string][]string{
		"tasks":  {"task"},
		"프로젝트":   {"project"},
		"카네오 작업": {"kaneo", "task"},
		"할일 목록":  {"list", "task"},
		"tools":  nil, // stop word
		"파일 업로드": {"file", "upload"},
		"kanban": {"kaneo"},
	}
	for query, want := range cases {
		got := searchindex.Words(query).Sorted()
		if !slices.Equal(got, want) {
			t.Errorf("Words(%q) = %v, want %v", query, got, want)
		}
	}

	if services := searchindex.QueryServices("카네오 파일"); !slices.Equal(services, []string{"kaneo"}) {
		t.Errorf("QueryServices = %v, want [kaneo]", services)
	}
	if services := searchindex.QueryServices("oxicloud 아웃라인"); !slices.Equal(services, []string{"outline", "oxicloud"}) {
		t.Errorf("QueryServices = %v, want [outline oxicloud]", services)
	}

	describe := searchindex.Describe(catalog.ToolDef{Name: "kaneo_task_create"})
	if describe.Access != catalog.AccessWrite || describe.CallVia != catalog.WriteToolName || describe.DisplayName != "kaneo task create [write]" {
		t.Errorf("Describe = %+v", describe)
	}
	if got := searchindex.Describe(catalog.ToolDef{Name: catalog.HealthToolName, ReadOnly: true}).CallVia; got != catalog.HealthToolName {
		t.Errorf("health CallVia = %q", got)
	}
}

func TestReadOnlyScopeHidesWriteTools(t *testing.T) {
	cat := testCatalog()
	user := readOnlyUser()

	result, err := Search(cat, user, SearchRequest{Query: "kaneo", Limit: 10}, 0)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	want := []string{"kaneo_project_list", "kaneo_task_list", "kaneo_workspace_list"}
	if got := rowNames(result.Tools); !slices.Equal(got, want) {
		t.Fatalf("read-only kaneo tools = %v, want %v", got, want)
	}
	for _, row := range result.Tools {
		if row.Annotations.ReadOnlyHint != true {
			t.Errorf("%s exposed to a read-only key", row.Name)
		}
	}
	if counts := result.ServiceCounts["kaneo"]; counts.Read != 3 || counts.Write != 0 {
		t.Errorf("kaneo counts = %+v, want read 3 write 0", counts)
	}

	writeResult, err := Search(cat, user, SearchRequest{Query: "kaneo 작업", Limit: 10, Access: AccessWrite}, 0)
	if err != nil {
		t.Fatalf("Search(write): %v", err)
	}
	if writeResult.Matched != 0 || len(writeResult.Tools) != 0 {
		t.Fatalf("read-only user saw write tools: %v", rowNames(writeResult.Tools))
	}

	guard := catalog.NewCatalog(catalog.ToolDef{
		Name:    "kaneo_task_create",
		Handler: func(context.Context, map[string]any) (any, error) { return "created", nil },
	})
	_, err = ServiceWrite(context.Background(), guard, user, "kaneo_task_create", nil)
	var denied *reqctx.PermissionDeniedError
	if !errors.As(err, &denied) {
		t.Fatalf("ServiceWrite error = %v, want PermissionDeniedError", err)
	}
	if !errors.Is(err, reqctx.ErrPermissionDenied) {
		t.Errorf("errors.Is(err, ErrPermissionDenied) = false")
	}
}

func TestSearchPagination(t *testing.T) {
	cat := testCatalog()
	user := fullUser()

	first, err := Search(cat, user, SearchRequest{Query: "kaneo", Limit: 2, Offset: 0}, 0)
	if err != nil {
		t.Fatalf("Search page 1: %v", err)
	}
	if first.Matched != 4 || first.Count != 2 || !first.HasMore {
		t.Fatalf("page 1 = matched %d count %d has_more %v", first.Matched, first.Count, first.HasMore)
	}
	if first.NextOffset == nil || *first.NextOffset != 2 {
		t.Fatalf("page 1 next_offset = %v, want 2", first.NextOffset)
	}
	if got, want := rowNames(first.Tools), []string{"kaneo_project_list", "kaneo_task_create"}; !slices.Equal(got, want) {
		t.Fatalf("page 1 tools = %v, want %v", got, want)
	}

	second, err := Search(cat, user, SearchRequest{Query: "kaneo", Limit: 2, Offset: *first.NextOffset}, 0)
	if err != nil {
		t.Fatalf("Search page 2: %v", err)
	}
	if second.Count != 2 || second.HasMore || second.NextOffset != nil {
		t.Fatalf("page 2 = count %d has_more %v next_offset %v", second.Count, second.HasMore, second.NextOffset)
	}
	if got, want := rowNames(second.Tools), []string{"kaneo_task_list", "kaneo_workspace_list"}; !slices.Equal(got, want) {
		t.Fatalf("page 2 tools = %v, want %v", got, want)
	}

	past, err := Search(cat, user, SearchRequest{Query: "kaneo", Limit: 2, Offset: 10}, 0)
	if err != nil {
		t.Fatalf("Search past end: %v", err)
	}
	if past.Matched != 4 || past.Count != 0 || past.HasMore || past.NextOffset != nil {
		t.Fatalf("past-end page = matched %d count %d has_more %v next_offset %v", past.Matched, past.Count, past.HasMore, past.NextOffset)
	}
}

func TestSingleMatchIncludesSchema(t *testing.T) {
	cat := testCatalog()
	user := fullUser()

	single, err := Search(cat, user, SearchRequest{Query: "kaneo_task_create", Limit: 10}, 0)
	if err != nil {
		t.Fatalf("Search single: %v", err)
	}
	if single.Matched != 1 {
		t.Fatalf("matched = %d, want 1", single.Matched)
	}
	if !strings.Contains(string(single.Tools[0].InputSchema), `"title"`) {
		t.Fatalf("single match schema = %s, want title property", single.Tools[0].InputSchema)
	}

	multi, err := Search(cat, user, SearchRequest{Query: "kaneo", Limit: 10}, 0)
	if err != nil {
		t.Fatalf("Search multi: %v", err)
	}
	for _, row := range multi.Tools {
		if len(row.InputSchema) != 0 {
			t.Errorf("%s included a schema without include_schema", row.Name)
		}
	}

	include := true
	withSchema, err := Search(cat, user, SearchRequest{Query: "kaneo", Limit: 10, IncludeSchema: &include}, 0)
	if err != nil {
		t.Fatalf("Search include_schema=true: %v", err)
	}
	if len(withSchema.Tools[0].InputSchema) == 0 {
		t.Errorf("include_schema=true returned no schema")
	}

	exclude := false
	withoutSchema, err := Search(cat, user, SearchRequest{Query: "kaneo_task_create", Limit: 10, IncludeSchema: &exclude}, 0)
	if err != nil {
		t.Fatalf("Search include_schema=false: %v", err)
	}
	if len(withoutSchema.Tools[0].InputSchema) != 0 {
		t.Errorf("include_schema=false returned a schema: %s", withoutSchema.Tools[0].InputSchema)
	}
}

func TestServiceCounts(t *testing.T) {
	cat := testCatalog()

	result, err := Search(cat, fullUser(), SearchRequest{Query: "", Limit: 10}, 0)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if result.Matched != 9 {
		t.Fatalf("matched = %d, want 9", result.Matched)
	}
	want := map[string]ServiceCount{
		"kaneo":    {Read: 3, Write: 1},
		"oxicloud": {Read: 2, Write: 1},
		"forgejo":  {Read: 0, Write: 1},
	}
	if len(result.ServiceCounts) != len(want) {
		t.Fatalf("service_counts = %v, want %v", result.ServiceCounts, want)
	}
	for service, counts := range want {
		if result.ServiceCounts[service] != counts {
			t.Errorf("%s counts = %+v, want %+v", service, result.ServiceCounts[service], counts)
		}
	}
	if _, ok := result.ServiceCounts["mcp"]; ok {
		t.Errorf("health tool counted as a service")
	}
	if !slices.Equal(result.CallerScopes, []string{"read", "write"}) {
		t.Errorf("caller_scopes = %v", result.CallerScopes)
	}

	readOnly, err := Search(cat, readOnlyUser(), SearchRequest{Query: "", Limit: 10}, 0)
	if err != nil {
		t.Fatalf("Search read-only: %v", err)
	}
	if counts := readOnly.ServiceCounts["forgejo"]; counts != (ServiceCount{}) {
		t.Errorf("read-only forgejo counts = %+v, want zero", counts)
	}
	if counts := readOnly.ServiceCounts["kaneo"]; counts.Read != 3 || counts.Write != 0 {
		t.Errorf("read-only kaneo counts = %+v", counts)
	}
}

func TestAccessFilter(t *testing.T) {
	cat := testCatalog()

	reads, err := Search(cat, fullUser(), SearchRequest{Query: "kaneo", Limit: 10, Access: AccessRead}, 0)
	if err != nil {
		t.Fatalf("Search read: %v", err)
	}
	if reads.Matched != 3 {
		t.Fatalf("access=read matched %d, want 3 (%v)", reads.Matched, rowNames(reads.Tools))
	}
	for _, row := range reads.Tools {
		if row.Meta.Access != catalog.AccessRead {
			t.Errorf("%s access = %q", row.Name, row.Meta.Access)
		}
	}

	writes, err := Search(cat, fullUser(), SearchRequest{Query: "kaneo", Limit: 10, Access: AccessWrite}, 0)
	if err != nil {
		t.Fatalf("Search write: %v", err)
	}
	if got := rowNames(writes.Tools); !slices.Equal(got, []string{"kaneo_task_create"}) {
		t.Fatalf("access=write tools = %v", got)
	}
	if counts := writes.ServiceCounts["kaneo"]; counts.Read != 3 || counts.Write != 1 {
		t.Errorf("filtered counts = %+v, want the full visible inventory", counts)
	}
}

func TestSearchValidation(t *testing.T) {
	cat := testCatalog()
	user := fullUser()

	cases := []struct {
		name string
		req  SearchRequest
	}{
		{"limit too large", SearchRequest{Query: "kaneo", Limit: 11}},
		{"negative limit", SearchRequest{Query: "kaneo", Limit: -1}},
		{"negative offset", SearchRequest{Query: "kaneo", Limit: 10, Offset: -1}},
		{"long query", SearchRequest{Query: strings.Repeat("가", 257), Limit: 10}},
		{"unknown access", SearchRequest{Query: "kaneo", Limit: 10, Access: Access("bogus")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Search(cat, user, tc.req, 0); !errors.Is(err, ErrBadRequest) {
				t.Fatalf("Search error = %v, want ErrBadRequest", err)
			}
		})
	}

	if _, err := Search(cat, user, SearchRequest{Query: "kaneo"}, 0); err != nil {
		t.Fatalf("default limit should be accepted: %v", err)
	}
}

func TestSearchOutputBudget(t *testing.T) {
	big := catalog.NewCatalog(catalog.ToolDef{
		Name:        "kaneo_task_create",
		Description: "Create a task",
		InputSchema: schema(strings.Repeat("field", 200)),
	})
	if _, err := Search(big, fullUser(), SearchRequest{Query: "kaneo_task_create", Limit: 10}, 600); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("Search error = %v, want oversized-schema ErrBadRequest", err)
	}
}

func TestSearchJSON(t *testing.T) {
	cat := testCatalog()
	rendered, err := SearchJSON(cat, fullUser(), SearchRequest{Query: "kaneo_task_create", Limit: 10}, 0)
	if err != nil {
		t.Fatalf("SearchJSON: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(rendered), &payload); err != nil {
		t.Fatalf("SearchJSON output is not JSON: %v\n%s", err, rendered)
	}
	if payload["matched"].(float64) != 1 {
		t.Errorf("matched = %v, want 1", payload["matched"])
	}
	for _, key := range []string{"count", "offset", "has_more", "next_offset", "tools", "service_counts", "caller_scopes", "filter", "next_action"} {
		if _, ok := payload[key]; !ok {
			t.Errorf("payload missing %q", key)
		}
	}
	if strings.Contains(rendered, `\u`) {
		t.Errorf("SearchJSON escaped non-ASCII output: %s", rendered)
	}
}

func TestDispatchRoutesAndErrors(t *testing.T) {
	ctx := context.Background()
	var calls int
	cat := catalog.NewCatalog(
		catalog.ToolDef{
			Name:        "kaneo_task_list",
			Description: "List tasks",
			ReadOnly:    true,
			Handler: func(_ context.Context, args map[string]any) (any, error) {
				calls++
				return map[string]any{"arguments": args}, nil
			},
		},
		catalog.ToolDef{
			Name:        "kaneo_task_create",
			Description: "Create a task",
			Handler: func(_ context.Context, args map[string]any) (any, error) {
				return map[string]any{"created": args["title"]}, nil
			},
		},
		catalog.ToolDef{Name: "kaneo_task_delete", Description: "Delete a task"},
		catalog.ToolDef{Name: catalog.HealthToolName, ReadOnly: true},
	)
	user := fullUser()

	got, err := ServiceRead(ctx, cat, user, "kaneo_task_list", map[string]any{"limit": 5})
	if err != nil {
		t.Fatalf("ServiceRead: %v", err)
	}
	if calls != 1 {
		t.Fatalf("handler calls = %d, want 1", calls)
	}
	if payload := got.(map[string]any); payload["arguments"].(map[string]any)["limit"] != 5 {
		t.Errorf("handler arguments = %v", payload)
	}

	// Exact-name resolution is case-insensitive.
	if _, err := ServiceWrite(ctx, cat, user, "KANEO_TASK_CREATE", map[string]any{"title": "x"}); err != nil {
		t.Fatalf("ServiceWrite resolved name: %v", err)
	}

	_, err = ServiceRead(ctx, cat, user, "kaneo_task_create", nil)
	var routing *usage.RoutingError
	if !errors.As(err, &routing) || routing.Code != usage.CodeWrongRouter {
		t.Fatalf("wrong router error = %v, want RoutingError %q", err, usage.CodeWrongRouter)
	}
	if !strings.Contains(routing.NextAction, catalog.WriteToolName) {
		t.Errorf("wrong router next_action = %q, want service_write", routing.NextAction)
	}
	if !errors.Is(err, usage.ErrRouting) {
		t.Errorf("errors.Is(err, usage.ErrRouting) = false")
	}

	_, err = ServiceWrite(ctx, cat, user, "kaneo_task_list", nil)
	if !errors.As(err, &routing) || routing.Code != usage.CodeWrongRouter || !strings.Contains(routing.NextAction, catalog.ReadToolName) {
		t.Fatalf("wrong router (write for read) = %v", err)
	}

	_, err = ServiceRead(ctx, cat, user, catalog.HealthToolName, nil)
	if !errors.As(err, &routing) || routing.Code != usage.CodeInvalidTool {
		t.Fatalf("health routing error = %v, want invalid_tool", err)
	}

	_, err = ServiceRead(ctx, cat, user, "forgejo_issue_list", nil)
	if !errors.As(err, &routing) || !strings.Contains(routing.NextAction, "/mcp/ops") {
		t.Fatalf("cross-domain hint = %v, want /mcp/ops hint", err)
	}

	_, err = ServiceWrite(ctx, cat, user, "kaneo_task_delete", nil)
	if !errors.As(err, &routing) || !strings.Contains(routing.Detail, "Unclassified or unavailable target") {
		t.Fatalf("handlerless tool error = %v", err)
	}

	sentinel := errors.New("upstream failed")
	cat = catalog.NewCatalog(catalog.ToolDef{
		Name:     "kaneo_task_list",
		ReadOnly: true,
		Handler: func(context.Context, map[string]any) (any, error) {
			return nil, sentinel
		},
	})
	if _, err := ServiceRead(ctx, cat, user, "kaneo_task_list", nil); !errors.Is(err, sentinel) {
		t.Fatalf("native error = %v, want the handler error unchanged", err)
	}
}

func TestCompactCatalogFiltering(t *testing.T) {
	cat := catalog.NewCatalog(
		catalog.ToolDef{Name: catalog.HealthToolName, ReadOnly: true},
		catalog.ToolDef{Name: "kaneo_task_list", ReadOnly: true},
		catalog.ToolDef{Name: catalog.SearchToolName, ReadOnly: true},
	)
	compact := cat.Compact()
	if got, want := compact.Names(), []string{catalog.HealthToolName, catalog.SearchToolName}; !slices.Equal(got, want) {
		t.Fatalf("compact names = %v, want %v", got, want)
	}
	if !slices.Equal(catalog.CompactNames(), []string{catalog.HealthToolName, catalog.ReadToolName, catalog.WriteToolName, catalog.SearchToolName}) {
		t.Errorf("CompactNames = %v", catalog.CompactNames())
	}

	if err := CheckDirectCall("kaneo_task_list"); err == nil {
		t.Fatalf("compact CheckDirectCall accepted a native name")
	} else {
		var routing *usage.RoutingError
		if !errors.As(err, &routing) || routing.Code != usage.CodeCompactRouting {
			t.Fatalf("compact error = %v", err)
		}
	}
	if err := CheckDirectCall(catalog.SearchToolName); err != nil {
		t.Fatalf("compact CheckDirectCall rejected a router tool: %v", err)
	}

	results, err := Search(cat, fullUser(), SearchRequest{Query: "", Limit: 10}, 0)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if got, want := rowNames(results.Tools), []string{"kaneo_task_list", catalog.HealthToolName}; !slices.Equal(got, want) {
		t.Fatalf("router tools leaked into search results: %v", got)
	}

	if got := ServiceGuide(cat); got != "kaneo=TODO/Kanban workspaces, projects, columns and tasks" {
		t.Errorf("ServiceGuide = %q", got)
	}
	if got := ReadDescription(cat); !strings.Contains(got, "Run a read-only kaneo tool") {
		t.Errorf("ReadDescription = %q", got)
	}
	if got := SearchDescription(cat); !strings.Contains(got, "kaneo=") || !strings.Contains(got, catalog.HealthToolName) {
		t.Errorf("SearchDescription = %q", got)
	}
}

func TestRequestContextHelpers(t *testing.T) {
	ctx := context.Background()

	anonymous := reqctx.FromContext(ctx)
	if !anonymous.HasScope(reqctx.ScopeWrite) || !anonymous.HasDomain(reqctx.DomainOps) || anonymous.IsAdmin() {
		t.Fatalf("default user = %+v, want full non-admin access", anonymous)
	}

	user := reqctx.WithUser(ctx, reqctx.RequestUser{Email: " User@Example.COM ", Role: " Admins ", Scopes: reqctx.NewStringSet(reqctx.ScopeRead)})
	stored := reqctx.FromContext(user)
	if stored.HasScope(reqctx.ScopeWrite) || !stored.HasScope(reqctx.ScopeRead) {
		t.Fatalf("stored scopes = %v", stored.EffectiveScopes())
	}
	if !stored.IsAdmin() || stored.EffectiveDomains().Len() != 4 {
		t.Fatalf("stored user = %+v", stored)
	}
	if email, err := reqctx.RequireUserEmail(user, true); err != nil || email != "user@example.com" {
		t.Fatalf("RequireUserEmail = %q, %v", email, err)
	}
	if admin, err := reqctx.RequireAdmin(user); err != nil || admin.Email != " User@Example.COM " {
		t.Fatalf("RequireAdmin = %+v, %v", admin, err)
	}

	plain := reqctx.WithUser(ctx, reqctx.RequestUser{Role: reqctx.RoleUser})
	if _, err := reqctx.RequireAdmin(plain); !errors.Is(err, reqctx.ErrPermissionDenied) {
		t.Fatalf("RequireAdmin error = %v, want permission denied", err)
	}
	if _, err := reqctx.RequireUserEmail(plain, true); !errors.Is(err, reqctx.ErrPermissionDenied) {
		t.Fatalf("RequireUserEmail error = %v, want permission denied", err)
	}
	if _, err := reqctx.RequireUserEmail(plain, false); err == nil || !strings.Contains(err.Error(), "No user email configured") {
		t.Fatalf("RequireUserEmail(no header) = %v", err)
	}
}

func TestUsageInstructions(t *testing.T) {
	compact := usage.Instructions("pim", true)
	for _, want := range []string{
		"Homelab PIM usage",
		"Call tools_search(query=service)",
		"Native names are router targets",
		"Kaneo=TODO/Kanban workspaces/projects/columns/tasks",
		"Search accepts singular/plural and Korean action words",
		"Never paste file base64 into chat",
	} {
		if !strings.Contains(compact, want) {
			t.Errorf("compact instructions missing %q", want)
		}
	}
	verbose := usage.Instructions("unknown-domain", false)
	if !strings.Contains(verbose, "Use only the tools exposed by this server") {
		t.Errorf("verbose instructions missing the schema rule")
	}
	if strings.Contains(verbose, "Call tools_search(query=service)") {
		t.Errorf("verbose instructions used the router wording")
	}
	if !strings.Contains(verbose, "Domain map: unknown-domain.") {
		t.Errorf("unknown domain map = %q", verbose)
	}

	err := usage.NewRoutingError("detail", "next")
	if err.Code != usage.CodeInvalidTool || err.Error() != "detail" || !errors.Is(err, usage.ErrRouting) {
		t.Errorf("NewRoutingError = %+v", err)
	}
	if codes := []string{usage.CodeWrongRouter, usage.CodeCompactRouting}; codes[0] == codes[1] {
		t.Errorf("routing codes collide")
	}
}

func rowNames(rows []ToolRow) []string {
	names := make([]string, len(rows))
	for i, row := range rows {
		names[i] = row.Name
	}
	return names
}
