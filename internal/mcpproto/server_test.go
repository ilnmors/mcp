package mcpproto

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ilnmors/ilnmors-mcp/internal/accesskeys"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
)

func request(s http.Handler, path, body string, headers ...map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	for _, h := range headers {
		for k, v := range h {
			r.Header.Set(k, v)
		}
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}
func decode(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var result map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("invalid JSON %q: %v", w.Body.String(), err)
	}
	return result
}
func newTestServer() *Server { return NewServer(Options{Config: config.DefaultAppConfig()}) }
func register(t *testing.T, s *Server, name string, read bool, h ToolHandler) {
	t.Helper()
	if err := s.RegisterTool("pim", Tool{Name: name, Annotations: &ToolAnnotations{ReadOnlyHint: read}, Handler: h}); err != nil {
		t.Fatal(err)
	}
}
func initialize(version string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":%q,"capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`, version)
}

const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"}`

func TestInitializeAndStatelessLifecycle(t *testing.T) {
	s := newTestServer()
	for _, path := range []string{"/mcp/pim", "/mcp/pim/"} {
		for _, version := range []string{ProtocolVersion, "2025-06-18", "2025-03-26", "2099-01-01"} {
			w := request(s, path, initialize(version))
			if w.Code != 200 || w.Header().Get("Location") != "" {
				t.Fatalf("%s: %d", path, w.Code)
			}
			root := decode(t, w)
			result := root["result"].(map[string]any)
			want := version
			if !supportedVersion(want) {
				want = ProtocolVersion
			}
			if result["protocolVersion"] != want || result["instructions"] == "" {
				t.Fatal(result)
			}
			if result["serverInfo"].(map[string]any)["name"] != "ilnmors-pim" {
				t.Fatal(result)
			}
			if result["capabilities"].(map[string]any)["tools"] == nil {
				t.Fatal(result)
			}
			if w.Header().Get("MCP-Session-Id") != "" {
				t.Fatal("stateless server issued session")
			}
		}
	}
	for _, body := range []string{`{"jsonrpc":"2.0","method":"notifications/initialized"}`, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1,"reason":"done"}}`, `{"jsonrpc":"2.0","id":"reply","result":{}}`, `{"jsonrpc":"2.0","id":4,"error":{"code":-1,"message":"failed"}}`} {
		w := request(s, "/mcp/pim", body)
		if w.Code != 202 || w.Body.Len() != 0 {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body.String())
		}
	}
	w := request(s, "/mcp/pim", ping)
	result := decode(t, w)
	if w.Code != 200 || len(result["result"].(map[string]any)) != 0 {
		t.Fatal(result)
	}
}

func TestJSONRPCValidation(t *testing.T) {
	tests := []struct {
		body   string
		code   int
		status int
	}{
		{`{`, -32700, 400}, {`[]`, -32600, 400}, {`null`, -32600, 400}, {`true`, -32600, 400},
		{`{"jsonrpc":"1.0","id":1,"method":"ping"}`, -32600, 400},
		{`{"jsonrpc":"2.0","id":null,"method":"ping"}`, -32600, 400},
		{`{"jsonrpc":"2.0","id":true,"method":"ping"}`, -32600, 400},
		{`{"jsonrpc":"2.0","id":1.2,"method":"ping"}`, -32600, 400},
		{`{"jsonrpc":"2.0","id":{},"method":"ping"}`, -32600, 400},
		{`{"jsonrpc":"2.0","id":1,"method":2}`, -32600, 400},
		{`{"jsonrpc":"2.0","id":1}`, -32600, 400},
		{`{"jsonrpc":"2.0","id":1,"result":{},"error":{}}`, -32600, 400},
		{`{"jsonrpc":"2.0","id":1,"error":{"message":"no code"}}`, -32600, 400},
		{`{"jsonrpc":"2.0","id":1,"method":"ping","result":{}}`, -32600, 400},
		{`{"jsonrpc":"2.0","id":1,"method":"ping","params":null}`, -32602, 200},
		{`{"jsonrpc":"2.0","id":1,"method":"ping","params":[]}`, -32602, 200},
		{`{"jsonrpc":"2.0","id":1,"method":"unknown"}`, -32601, 200},
		{`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`, -32602, 200},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"x","arguments":[]}}`, -32602, 200},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`, -32602, 200},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"cursor":"unknown"}}`, -32602, 200},
	}
	s := newTestServer()
	for _, test := range tests {
		t.Run(test.body, func(t *testing.T) {
			w := request(s, "/mcp/pim", test.body)
			root := decode(t, w)
			if w.Code != test.status || root["error"].(map[string]any)["code"] != float64(test.code) {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
		})
	}
	for _, id := range []string{`"abc"`, `0`, `-7`, `9007199254740993`} {
		body := `{"jsonrpc":"2.0","id":` + id + `,"method":"ping"}`
		w := request(s, "/mcp/pim", body)
		var root map[string]json.RawMessage
		_ = json.Unmarshal(w.Body.Bytes(), &root)
		if string(root["id"]) != id {
			t.Fatalf("ID changed: %s", w.Body.String())
		}
	}
	invalidUTF8 := strings.Replace(ping, "ping", string([]byte{0xff}), 1)
	if w := request(s, "/mcp/pim", invalidUTF8); w.Code != 400 {
		t.Fatal(w.Code)
	}
}

func TestHTTPContract(t *testing.T) {
	s := newTestServer()
	for _, test := range []struct {
		header map[string]string
		status int
	}{
		{map[string]string{"Content-Type": "text/plain"}, 415},
		{map[string]string{"Accept": "application/json"}, 406},
		{map[string]string{"Accept": "text/event-stream"}, 406},
		{map[string]string{"Accept": "application/json;q=0, text/event-stream"}, 406},
		{map[string]string{"Accept": "application/json;q=0.0000, text/event-stream"}, 406},
		{map[string]string{"Accept": "application/json; q=1, text/event-stream; q=0.8"}, 200},
		{map[string]string{"MCP-Protocol-Version": "bogus"}, 400},
		{map[string]string{"MCP-Protocol-Version": "2025-03-26"}, 200},
		{map[string]string{"Origin": "https://evil.invalid"}, 403},
		{map[string]string{"Origin": "null"}, 403},
		{map[string]string{"Origin": "http://example.com/path"}, 403},
		{map[string]string{"Origin": "http://user:pass@example.com"}, 403},
		{map[string]string{"Origin": "http://example.com"}, 403},
	} {
		w := request(s, "/mcp/pim", ping, test.header)
		if w.Code != test.status {
			t.Fatalf("%v: %d %s", test.header, w.Code, w.Body.String())
		}
	}
	for _, method := range []string{"GET", "DELETE", "PATCH"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "/mcp/pim", nil)
		s.ServeHTTP(w, r)
		if w.Code != 405 || w.Header().Get("Allow") == "" {
			t.Fatal(w.Code)
		}
	}
	for _, path := range []string{"/mcp/bad", "/mcp/pim//", "/mcp/pim/extra", "/random"} {
		if w := request(s, path, ping); w.Code != 404 {
			t.Fatalf("%s %d", path, w.Code)
		}
	}
	s = NewServer(Options{MaxRequestBytes: 10, AllowedOrigins: []string{"https://client.example"}})
	if w := request(s, "/mcp/pim", ping); w.Code != 413 {
		t.Fatal(w.Code)
	}
	s.opts.MaxRequestBytes = 1024
	if w := request(s, "/mcp/pim", ping, map[string]string{"Origin": "https://client.example"}); w.Code != 200 {
		t.Fatal(w.Code)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/mcp/pim", strings.NewReader(ping))
	r.Header.Add("Origin", "http://example.com")
	r.Header.Add("Origin", "http://example.com")
	s.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("multiple origins accepted")
	}
}

func issue(t *testing.T, ks *accesskeys.MemoryAccessKeyStore, kind string, scopes, domains []string, role string) string {
	t.Helper()
	presented, id, prefix, digest, err := accesskeys.GenerateAccessKey()
	if err != nil {
		t.Fatal(err)
	}
	rec := accesskeys.AccessKeyRecord{KeyID: id, Prefix: prefix, KeyDigest: digest, Owner: "owner@example.com", Kind: kind, Role: role, Scopes: scopes, Domains: domains}
	if err := ks.Create(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	return presented
}

// issueFor records an active personal key for owner with the role its OIDC session had.
func issueFor(t *testing.T, ks *accesskeys.MemoryAccessKeyStore, owner, role string) {
	t.Helper()
	_, id, prefix, digest, err := accesskeys.GenerateAccessKey()
	if err != nil {
		t.Fatal(err)
	}
	rec := accesskeys.AccessKeyRecord{KeyID: id, Prefix: prefix, KeyDigest: digest, Owner: owner, Kind: "personal", Role: role, Scopes: []string{"read"}, Domains: []string{"pim"}, CreatedAt: time.Now()}
	if err := ks.Create(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
}

func TestAuthenticationAndIdentity(t *testing.T) {
	cfg := config.DefaultAppConfig()
	token := "shared-secret"
	cfg.Server.AuthToken = &token
	s := NewServer(Options{Config: cfg})
	if w := request(s, "/mcp/pim", ping); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := request(s, "/mcp/pim", ping, map[string]string{"Authorization": "bEaReR " + token}); w.Code != 200 {
		t.Fatal(w.Code)
	}
	ks := accesskeys.NewMemoryAccessKeyStore()
	s = NewServer(Options{Config: cfg, AccessKeyStore: ks})
	// Configured shared tokens never bypass the issued-key store.
	if w := request(s, "/mcp/pim", ping, map[string]string{"Authorization": "Bearer " + token}); w.Code != 401 {
		t.Fatal(w.Code)
	}
	personal := issue(t, ks, "personal", []string{"read"}, []string{"pim", "ops"}, "user")
	register(t, s, "who", true, func(ctx context.Context, _ map[string]any) (any, error) {
		u := FromContext(ctx)
		return map[string]any{"email": u.Email, "role": u.Role, "via": u.AuthVia}, nil
	})
	headers := map[string]string{"Authorization": "Bearer " + personal, "X-Client-User-Email": "attacker@example.com", "X-Client-User-Role": "admin"}
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"who"}}`
	w := request(s, "/mcp/pim", call, headers)
	root := decode(t, w)
	who := root["result"].(map[string]any)["structuredContent"].(map[string]any)
	if who["email"] != "owner@example.com" || who["role"] != "user" || who["via"] != "api-key-personal" {
		t.Fatal(who)
	}
	for _, path := range []string{"/mcp/ops", "/mcp/home"} {
		if w := request(s, path, ping, headers); w.Code != 403 {
			t.Fatal(path, w.Code)
		}
	}
	bridge := issue(t, ks, "bridge", []string{"write"}, []string{"pim", "ops"}, "user")
	if w := request(s, "/mcp/pim", ping, map[string]string{"Authorization": "Bearer " + bridge}); w.Code != 401 {
		t.Fatal(w.Code)
	}
	// A bridge client forwards the signed-in user; the gateway accepts only an account with an active access key,
	// and only with the role recorded on that key at issuance.
	headers["Authorization"] = "Bearer " + bridge
	if w := request(s, "/mcp/pim", ping, headers); w.Code != 403 {
		t.Fatal("unknown account", w.Code)
	}
	issueFor(t, ks, "attacker@example.com", "user")
	issueFor(t, ks, "admin@example.com", "admins")
	for _, path := range []string{"/mcp/ops", "/mcp/pim"} {
		if w := request(s, path, ping, headers); w.Code != 403 {
			t.Fatal("raised role", path, w.Code)
		}
	}
	headers["X-Client-User-Role"] = "user"
	w = request(s, "/mcp/pim", call, headers)
	who = decode(t, w)["result"].(map[string]any)["structuredContent"].(map[string]any)
	if who["email"] != "attacker@example.com" || who["role"] != "user" || who["via"] != "api-key-bridge" {
		t.Fatal(who)
	}
	if w := request(s, "/mcp/ops", ping, headers); w.Code != 403 {
		t.Fatal("user on ops", w.Code)
	}
	admin := map[string]string{"Authorization": "Bearer " + bridge, "X-Client-User-Email": "admin@example.com", "X-Client-User-Role": "admin"}
	if w := request(s, "/mcp/ops", ping, admin); w.Code != 200 {
		t.Fatal("admin", w.Code)
	}
	// An admin account may call as a user: it passes with user rights, so /mcp/ops stays closed.
	admin["X-Client-User-Role"] = "user"
	if w := request(s, "/mcp/pim", ping, admin); w.Code != 200 {
		t.Fatal("admin forwarded as user on pim", w.Code)
	}
	if w := request(s, "/mcp/ops", ping, admin); w.Code != 403 {
		t.Fatal("admin forwarded as user on ops", w.Code)
	}
	delete(admin, "X-Client-User-Role")
	if w := request(s, "/mcp/ops", ping, admin); w.Code != 200 {
		t.Fatal("stored role without a header", w.Code)
	}
	id, _, _ := accesskeys.SplitPresentedKey(personal)
	_, _ = ks.Revoke(context.Background(), id)
	if w := request(s, "/mcp/pim", ping, map[string]string{"Authorization": "Bearer " + personal}); w.Code != 401 {
		t.Fatal(w.Code)
	}
	imported, err := accesskeys.ImportExistingKey("imported-value-123456", accesskeys.ImportOptions{Owner: "owner@example.com", Kind: "personal"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ks.Create(context.Background(), imported); err != nil {
		t.Fatal(err)
	}
	// Imported keys follow their stored domains, not the configured token.
	if w := request(s, "/mcp/pim", ping, map[string]string{"Authorization": "Bearer imported-value-123456"}); w.Code != 200 {
		t.Fatalf("imported key: %d %s", w.Code, w.Body.String())
	}
	expired := imported
	expired.KeyID = "expired"
	past := time.Now().Add(-time.Minute)
	expired.ExpiresAt = &past
	// Reuse its bearer lookup ID in a separate store to check expiration.
	ks2 := accesskeys.NewMemoryAccessKeyStore()
	expired.KeyID = imported.KeyID
	_ = ks2.Create(context.Background(), expired)
	if w := request(NewServer(Options{AccessKeyStore: ks2}), "/mcp/pim", ping, map[string]string{"Authorization": "Bearer imported-value-123456"}); w.Code != 401 {
		t.Fatal(w.Code)
	}
}

func TestCatalogAndScopeEnforcement(t *testing.T) {
	ks := accesskeys.NewMemoryAccessKeyStore()
	s := NewServer(Options{AccessKeyStore: ks})
	var calls atomic.Int32
	handler := func(context.Context, map[string]any) (any, error) { calls.Add(1); return "ok", nil }
	register(t, s, "native_read", true, handler)
	register(t, s, "native_write", false, handler)
	register(t, s, "mcp_health_check", true, handler)
	register(t, s, "tools_search", true, handler)
	register(t, s, "service_read", true, handler)
	register(t, s, "service_write", false, handler)
	if err := s.RegisterTool("pim", Tool{Name: "unclassified", Handler: handler}); err != nil {
		t.Fatal(err)
	}
	read := issue(t, ks, "personal", []string{"read"}, []string{"pim"}, "user")
	write := issue(t, ks, "personal", []string{"write"}, []string{"pim"}, "user")
	empty := issue(t, ks, "personal", []string{}, []string{"pim"}, "user")
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	for _, test := range []struct {
		key     string
		compact bool
		count   int
	}{{read, false, 4}, {write, false, 7}, {empty, false, 0}, {read, true, 3}, {write, true, 4}} {
		s.opts.CompactCatalog = test.compact
		w := request(s, "/mcp/pim", list, map[string]string{"Authorization": "Bearer " + test.key})
		tools := decode(t, w)["result"].(map[string]any)["tools"].([]any)
		if len(tools) != test.count {
			t.Fatalf("compact=%v: %d want %d", test.compact, len(tools), test.count)
		}
		for _, tool := range tools {
			schema := tool.(map[string]any)["inputSchema"].(map[string]any)
			if schema["type"] != "object" {
				t.Fatal(schema)
			}
		}
	}
	s.opts.CompactCatalog = false
	for _, name := range []string{"native_write", "unclassified", "unknown"} {
		w := request(s, "/mcp/pim", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`"}}`, map[string]string{"Authorization": "Bearer " + read})
		if decode(t, w)["result"].(map[string]any)["isError"] != true {
			t.Fatal(w.Body.String())
		}
	}
	if calls.Load() != 0 {
		t.Fatal("forbidden handler ran")
	}
	s.opts.CompactCatalog = true
	w := request(s, "/mcp/pim", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"native_read"}}`, map[string]string{"Authorization": "Bearer " + write})
	result := decode(t, w)["result"].(map[string]any)
	var routing map[string]any
	_ = json.Unmarshal([]byte(result["content"].([]any)[0].(map[string]any)["text"].(string)), &routing)
	if result["isError"] != true || routing["error"] != "compact_routing" || routing["repeat_unchanged"] != false || routing["next_action"] == "" || calls.Load() != 0 {
		t.Fatal(result, routing)
	}
}

func TestToolResultConversion(t *testing.T) {
	s := newTestServer()
	tests := []struct {
		name       string
		value      any
		err        error
		failed     bool
		structured bool
	}{
		{name: "text", value: "hello"},
		{name: "failure", value: `{"ok":false,"error":"missing_credentials"}`, failed: true},
		{name: "legacy_error", value: "Error: no credentials", failed: true},
		{name: "empty_structured", value: map[string]any{}, structured: true},
		{name: "structured", value: map[string]any{"count": 1, "items": []string{"a"}}, structured: true},
		{name: "image", value: CallToolResult{Content: []ContentBlock{{Type: "image", Data: "aGVsbG8=", MIMEType: "image/png"}, {Type: "text", Text: "caption"}}, StructuredContent: map[string]any{"image": true}}, structured: true},
		{name: "pointer", value: &CallToolResult{Content: []ContentBlock{{Type: "text", Text: "original"}}, IsError: true}, failed: true},
		{name: "blocks", value: []ContentBlock{{Type: "image", Data: "AA==", MIMEType: "image/png"}}},
		{name: "error", err: errors.New("Authorization: Bearer secret-secret"), failed: true},
		{name: "routing", err: fmt.Errorf("wrapped: %w", NewRoutingErrorCode("wrong route", "Use service_read once.", "wrong_router")), failed: true},
		{name: "invalid_result", value: make(chan int), failed: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			register(t, s, test.name, true, func(context.Context, map[string]any) (any, error) { return test.value, test.err })
			w := request(s, "/mcp/pim", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+test.name+`"}}`)
			result := decode(t, w)["result"].(map[string]any)
			if result["isError"] != test.failed {
				t.Fatal(result)
			}
			if _, ok := result["structuredContent"]; ok != test.structured {
				t.Fatal(result)
			}
			if strings.Contains(w.Body.String(), "secret-secret") {
				t.Fatal("credential leaked")
			}
			if test.name == "image" {
				blocks := result["content"].([]any)
				if blocks[0].(map[string]any)["mimeType"] != "image/png" {
					t.Fatal(blocks)
				}
			}
			if test.name == "text" || test.name == "failure" || test.name == "legacy_error" || test.name == "routing" {
				var payload map[string]any
				text := result["content"].([]any)[0].(map[string]any)["text"].(string)
				if err := json.Unmarshal([]byte(text), &payload); err != nil {
					t.Fatal(text)
				}
				if test.name == "routing" && (payload["error"] != "wrong_router" || payload["next_action"] != "Use service_read once.") {
					t.Fatal(payload)
				}
			}
		})
	}
}

func TestLegacyDefaultsHealthAndTransferContext(t *testing.T) {
	cfg := config.DefaultAppConfig()
	cfg.Server.RequireUserHeader = false
	email := "local@example.com"
	cfg.Server.DefaultUser = &email
	cfg.Server.DefaultRole = "admin"
	var got RequestUser
	s := NewServer(Options{Config: cfg, Transfers: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = FromContext(r.Context())
		w.WriteHeader(204)
	})})
	w := request(s, "/mcp/pim/transfer/service/kind", "")
	if w.Code != 204 || got.Email != email || !got.IsAdmin() {
		t.Fatal(w.Code, got)
	}
	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))
	if w.Code != 200 || decode(t, w)["status"] != "ok" {
		t.Fatal(w.Code)
	}
	if w := request(s, "/healthz", ""); w.Code != 405 {
		t.Fatal(w.Code)
	}
}

func TestConcurrentRegistrationAndCallerIsolation(t *testing.T) {
	s := newTestServer()
	register(t, s, "who", true, func(ctx context.Context, args map[string]any) (any, error) {
		if FromContext(ctx).Email != args["email"] {
			return nil, errors.New("identity crossed requests")
		}
		return map[string]any{"email": args["email"]}, nil
	})
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			email := fmt.Sprintf("user%d@example.com", i)
			_ = s.RegisterTool("home", Tool{Name: fmt.Sprintf("tool%d", i), Handler: func(context.Context, map[string]any) (any, error) { return "ok", nil }})
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"who","arguments":{"email":%q}}}`, i, email)
			w := request(s, "/mcp/pim", body, map[string]string{"X-Client-User-Email": email})
			var root struct {
				Result CallToolResult `json:"result"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &root); err != nil || root.Result.IsError {
				t.Errorf("%s", w.Body.String())
			}
		}(i)
	}
	wg.Wait()
}

func TestMetadataSnapshotAndRegistrationValidation(t *testing.T) {
	s := newTestServer()
	h := func(context.Context, map[string]any) (any, error) { return nil, nil }
	for _, tool := range []Tool{{Name: "x"}, {Handler: h}, {Name: "x", Handler: h, InputSchema: map[string]any{"type": "string"}}} {
		if s.RegisterTool("pim", tool) == nil {
			t.Fatal("invalid registration accepted")
		}
	}
	if s.RegisterTool("wrong", Tool{Name: "x", Handler: h}) == nil {
		t.Fatal("invalid domain")
	}
	annotations := &ToolAnnotations{ReadOnlyHint: true}
	schema := map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}}
	if err := s.RegisterTool("pim", Tool{Name: "x", Handler: h, Annotations: annotations, InputSchema: schema}); err != nil {
		t.Fatal(err)
	}
	annotations.ReadOnlyHint = false
	schema["type"] = "invalid"
	w := request(s, "/mcp/pim", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	tool := decode(t, w)["result"].(map[string]any)["tools"].([]any)[0].(map[string]any)
	if tool["annotations"].(map[string]any)["readOnlyHint"] != true || tool["inputSchema"].(map[string]any)["type"] != "object" {
		t.Fatal(tool)
	}
}

func TestNormalizedOutputBudgetAndEmptyContent(t *testing.T) {
	cfg := config.DefaultAppConfig()
	cfg.Server.DefaultMaxChars = 1000
	s := NewServer(Options{Config: cfg})
	register(t, s, "large", true, func(context.Context, map[string]any) (any, error) { return strings.Repeat("a", 20000), nil })
	w := request(s, "/mcp/pim", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"large"}}`)
	result := decode(t, w)["result"].(map[string]any)
	text := result["content"].([]any)[0].(map[string]any)["text"].(string)
	if !json.Valid([]byte(text)) || len([]rune(text)) > 1000 {
		t.Fatalf("output budget not enforced: %d", len([]rune(text)))
	}
	register(t, s, "empty", true, func(context.Context, map[string]any) (any, error) {
		return CallToolResult{Content: []ContentBlock{{Type: "text", Text: ""}}}, nil
	})
	w = request(s, "/mcp/pim", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"empty"}}`)
	block := decode(t, w)["result"].(map[string]any)["content"].([]any)[0].(map[string]any)
	if value, ok := block["text"]; !ok || value != "" {
		t.Fatal(block)
	}
}

func TestPublicOriginAndRealHTTPClient(t *testing.T) {
	cfg := config.DefaultAppConfig()
	public := "https://public.example/prefix"
	cfg.Server.PublicURL = &public
	s := NewServer(Options{Config: cfg})
	if w := request(s, "/mcp/pim", ping, map[string]string{"Origin": "https://public.example"}); w.Code != 200 {
		t.Fatal(w.Code)
	}
	ts := httptest.NewServer(s)
	defer ts.Close()
	client := ts.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		t.Error("unexpected redirect")
		return http.ErrUseLastResponse
	}
	for _, path := range []string{"/mcp/pim", "/mcp/pim/"} {
		req, err := http.NewRequest("POST", ts.URL+path, strings.NewReader(initialize(ProtocolVersion)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var root map[string]any
		err = json.NewDecoder(res.Body).Decode(&root)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 || root["result"] == nil {
			t.Fatalf("%d %v %v", res.StatusCode, root, err)
		}
	}
}

func TestCallerContextDefaultsAndSnapshots(t *testing.T) {
	original := RequestUser{Email: " OWNER@Example.com ", Scopes: NewStringSet("read"), Domains: NewStringSet("knowledge")}
	ctx := WithUser(context.Background(), original)
	delete(original.Scopes, "read")
	delete(original.Domains, "knowledge")
	caller := FromContext(ctx)
	if !caller.HasScope("read") || caller.HasScope("write") || !caller.HasDomain("knowledge") || caller.HasDomain("ops") || caller.NormalizedEmail() != "owner@example.com" {
		t.Fatal(caller)
	}
	if email, err := RequireUserEmail(ctx, true); err != nil || email != "owner@example.com" {
		t.Fatal(email, err)
	}
	if _, err := RequireUserEmail(context.Background(), true); !errors.Is(err, ErrPermissionDenied) {
		t.Fatal(err)
	}
	if _, err := RequireUserEmail(context.Background(), false); !errors.Is(err, ErrPermissionDenied) {
		t.Fatal(err)
	}
	if !FromContext(nil).HasScope("write") || !FromContext(nil).HasDomain("pim") {
		t.Fatal("legacy defaults lost")
	}
	empty := FromContext(WithUser(context.Background(), RequestUser{Scopes: NewStringSet(), Domains: NewStringSet()}))
	if empty.HasScope("read") || empty.HasDomain("pim") {
		t.Fatal("empty set must grant nothing")
	}
}
