package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ilnmors/ilnmors-mcp/internal/accesskeys"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/crypto"
	"github.com/ilnmors/ilnmors-mcp/internal/mcpproto"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
	"github.com/ilnmors/ilnmors-mcp/internal/usage"
)

const testMasterSecret = "test-only-master-secret-at-least-32-bytes"

func stringPointer(s string) *string { return &s }

func TestCheckConfigExample(t *testing.T) {
	t.Setenv("ILNMORS_MCP_SECRET_KEY", testMasterSecret)
	t.Setenv("ILNMORS_MCP_OIDC_CLIENT_SECRET", "test-only-oidc-secret")
	t.Setenv("ILNMORS_MCP_AUTH_TOKEN", "test-only-shared-token")
	var out, errs bytes.Buffer
	if code := run(context.Background(), []string{"--config", "../../config.example.yaml", "--check-config"}, &out, &errs); code != 0 {
		t.Fatalf("exit %d: %s\n%s", code, errs.String(), out.String())
	}
	var summary map[string]any
	if err := json.Unmarshal(out.Bytes(), &summary); err != nil {
		t.Fatalf("summary must be JSON: %v: %s", err, &out)
	}
	for key, want := range map[string]any{"bind": "127.0.0.1:8090", "ui_bind": "127.0.0.1:8091", "storage_mode": "postgresql", "secret_key_valid": true} {
		if summary[key] != want {
			t.Errorf("summary[%q] = %v; want %v", key, summary[key], want)
		}
	}
	endpoints, ok := summary["endpoints"].(map[string]any)
	if !ok || len(endpoints) != 4 {
		t.Fatalf("missing domain inventory: %s", &out)
	}
	for _, secret := range []string{testMasterSecret, "test-only-oidc-secret", "test-only-shared-token"} {
		if strings.Contains(out.String()+errs.String(), secret) {
			t.Errorf("check-config disclosed a secret")
		}
	}
}

func TestCheckConfigFailures(t *testing.T) {
	for _, env := range []string{"ILNMORS_MCP_SECRET_KEY", "ILNMORS_MCP_UI_PORT", "ILNMORS_MCP_AUTH_TOKEN", "ILNMORS_MCP_DB_DSN", "ILNMORS_MCP_OIDC_CLIENT_SECRET"} {
		t.Setenv(env, "")
	}
	for _, tc := range []struct{ name, content string }{
		{"malformed", "server: ["},
		{"short-secret", "server:\n  secret_key: short\n"},
		{"database-needs-secret", "database:\n  dsn: postgres://test:test@127.0.0.1/test\n"},
		{"ui-needs-database", "server:\n  ui_port: 8091\n  secret_key: " + testMasterSecret + "\n"},
		{"ui-needs-oidc", "server:\n  ui_port: 8091\n  secret_key: " + testMasterSecret + "\ndatabase:\n  dsn: postgres://test:test@127.0.0.1/test\n"},
		{"same-port", "server:\n  port: 8090\n  ui_port: 8090\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.content), 0600); err != nil {
				t.Fatal(err)
			}
			var out, errs bytes.Buffer
			if code := run(context.Background(), []string{"--config", path, "--check-config"}, &out, &errs); code != 1 {
				t.Fatalf("exit %d, want 1: %s %s", code, &out, &errs)
			}
		})
	}
	for _, args := range [][]string{{"--config", filepath.Join(t.TempDir(), "missing.yaml"), "--check-config"}, {"--unknown"}, {"unexpected"}} {
		var out, errs bytes.Buffer
		if code := run(context.Background(), args, &out, &errs); code == 0 {
			t.Fatalf("accepted invalid arguments %v", args)
		}
	}
}

type stackFixture struct {
	cfg      *config.AppConfig
	creds    *store.MemoryCredentialStore
	keys     *accesskeys.MemoryAccessKeyStore
	upstream *httptest.Server
}

func newStackFixture(t *testing.T) *stackFixture {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/workspace":
			key := r.Header.Get("X-Api-Key")
			if key == "" || r.Header.Get("Authorization") != "Bearer "+key {
				http.Error(w, "missing service credentials", 401)
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "workspace-1", "name": "workspace-for-" + key}})
		case r.URL.Path == "/webdav/roundtrip.txt":
			user, password, ok := r.BasicAuth()
			if !ok || user != "alice" || password != "test-app-password" {
				http.Error(w, "missing WebDAV credentials", 401)
				return
			}
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("ETag", `"test-etag"`)
			if r.Method == http.MethodPut {
				data, _ := io.ReadAll(r.Body)
				if string(data) != "raw upload bytes" {
					http.Error(w, "wrong upload bytes", 400)
					return
				}
				w.WriteHeader(http.StatusCreated)
			} else {
				_, _ = io.WriteString(w, "raw download bytes")
			}
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	}))
	t.Cleanup(upstream.Close)
	cfg := config.DefaultAppConfig()
	cfg.Server.SecretKey = stringPointer(testMasterSecret)
	cfg.Server.PublicURL = stringPointer("https://mcp.example.test")
	uiPort := 8091
	cfg.Server.UIPort = &uiPort
	cfg.Oidc.Issuer = stringPointer("https://auth.example.test")
	cfg.Oidc.ClientID = stringPointer("mcp-test")
	cfg.Oidc.ClientSecret = stringPointer("test-only-oidc-secret")
	for service := range usage.ServiceDomains {
		cfg.Services[service] = map[string]any{"base_url": upstream.URL}
	}
	cfg.Users["alice@example.test"] = map[string]map[string]any{}
	cfg.Users["bob@example.test"] = map[string]map[string]any{}
	for service := range usage.ServiceDomains {
		cfg.Users["alice@example.test"][service] = map[string]any{"api_key": "alice-api-key", "token": "test-token", "token_id": "test-id", "token_secret": "test-secret", "username": "alice", "app_password": "test-app-password"}
		cfg.Users["bob@example.test"][service] = map[string]any{"api_key": "bob-api-key", "token": "bob-token", "username": "bob", "app_password": "bob-password"}
	}
	ring, err := crypto.NewKeyRing(testMasterSecret)
	if err != nil {
		t.Fatal(err)
	}
	return &stackFixture{cfg: cfg, creds: store.NewMemoryCredentialStore(ring), keys: accesskeys.NewMemoryAccessKeyStore(), upstream: upstream}
}

func (f *stackFixture) handlers(t *testing.T, compact bool, keys accesskeys.AccessKeyStore) (http.Handler, http.Handler) {
	t.Helper()
	internal, public, err := buildHandlers(f.cfg, f.creds, keys, f.upstream.Client(), compact)
	if err != nil {
		t.Fatal(err)
	}
	if internal == nil || public == nil {
		t.Fatal("both physically separate handlers are required")
	}
	return internal, public
}

func issueTestKey(t *testing.T, keys *accesskeys.MemoryAccessKeyStore, owner, kind, role string, domains, scopes []string) string {
	t.Helper()
	presented, id, prefix, digest, err := accesskeys.GenerateAccessKey()
	if err != nil {
		t.Fatal(err)
	}
	rec := accesskeys.AccessKeyRecord{KeyID: id, Prefix: prefix, KeyDigest: digest, Name: "test key", Owner: owner, Kind: kind, Role: role, Domains: domains, Scopes: scopes, CreatedAt: time.Now().UTC()}
	if err = keys.Create(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	return presented
}

func rpc(t *testing.T, client *http.Client, base, path, method string, params any, headers map[string]string, wantStatus int) map[string]any {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, base+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s returned %d, want %d: %s", path, method, resp.StatusCode, wantStatus, data)
	}
	var result map[string]any
	if err = json.Unmarshal(data, &result); err != nil {
		t.Fatalf("invalid JSON: %v: %s", err, data)
	}
	if wantStatus == 200 && result["error"] != nil {
		t.Fatalf("unexpected RPC error: %s", data)
	}
	return result
}

func rpcResult(t *testing.T, response map[string]any) map[string]any {
	t.Helper()
	result, ok := response["result"].(map[string]any)
	if !ok {
		t.Fatalf("missing RPC result: %v", response)
	}
	return result
}

func toolResult(t *testing.T, response map[string]any, wantError bool) string {
	t.Helper()
	result := rpcResult(t, response)
	if result["isError"] != wantError {
		t.Fatalf("isError=%v, want %v: %v", result["isError"], wantError, result)
	}
	blocks, ok := result["content"].([]any)
	if !ok || len(blocks) == 0 {
		t.Fatalf("missing tool content: %v", result)
	}
	block, ok := blocks[0].(map[string]any)
	if !ok {
		t.Fatalf("invalid content: %v", blocks)
	}
	text, ok := block["text"].(string)
	if !ok {
		t.Fatalf("missing text: %v", block)
	}
	return text
}

func callTool(t *testing.T, server *httptest.Server, path, name string, args map[string]any, headers map[string]string, wantError bool) string {
	t.Helper()
	return toolResult(t, rpc(t, server.Client(), server.URL, path, "tools/call", map[string]any{"name": name, "arguments": args}, headers, 200), wantError)
}

func listedTools(t *testing.T, response map[string]any) map[string]bool {
	t.Helper()
	result := rpcResult(t, response)
	rows, ok := result["tools"].([]any)
	if !ok {
		t.Fatalf("missing tools: %v", result)
	}
	names := map[string]bool{}
	for _, row := range rows {
		tool, ok := row.(map[string]any)
		if !ok {
			t.Fatal(row)
		}
		name, ok := tool["name"].(string)
		if !ok || name == "" {
			t.Fatal(tool)
		}
		if names[name] {
			t.Fatalf("duplicate tool %q", name)
		}
		names[name] = true
	}
	return names
}

func TestDualPortHTTPStack(t *testing.T) {
	for _, compact := range []bool{false, true} {
		t.Run(fmt.Sprintf("compact=%t", compact), func(t *testing.T) {
			f := newStackFixture(t)
			internal, public := f.handlers(t, compact, nil)
			mcpServer := httptest.NewServer(internal)
			defer mcpServer.Close()
			uiServer := httptest.NewServer(public)
			defer uiServer.Close()
			if mcpServer.Listener.Addr().String() == uiServer.Listener.Addr().String() {
				t.Fatal("listeners must be physically separate")
			}
			user := map[string]string{"X-Client-User-Email": "alice@example.test", "X-Client-User-Role": "user"}
			admin := map[string]string{"X-Client-User-Email": "alice@example.test", "X-Client-User-Role": "admin"}
			for _, domain := range []string{"pim", "knowledge", "home", "ops"} {
				headers := user
				if domain == "ops" {
					headers = admin
				}
				path := "/mcp/" + domain
				init := rpcResult(t, rpc(t, mcpServer.Client(), mcpServer.URL, path, "initialize", map[string]any{"protocolVersion": mcpproto.ProtocolVersion, "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "e2e", "version": "1"}}, headers, 200))
				if init["protocolVersion"] != mcpproto.ProtocolVersion || init["instructions"] != usage.Instructions(domain, compact) {
					t.Fatalf("incorrect domain initialization: %v", init)
				}
				names := listedTools(t, rpc(t, mcpServer.Client(), mcpServer.URL, path+"/", "tools/list", map[string]any{}, headers, 200))
				for _, name := range []string{"mcp_health_check", "tools_search", "service_read", "service_write"} {
					if !names[name] {
						t.Errorf("%s missing %s", domain, name)
					}
				}
				if compact && len(names) != 4 {
					t.Fatalf("compact catalog exposes %d tools: %v", len(names), names)
				}
				inventory := map[string]bool{}
				if !compact {
					for name := range names {
						if i := strings.IndexByte(name, '_'); i > 0 {
							inventory[name[:i]] = true
						}
					}
				}
				for service, wantDomain := range usage.ServiceDomains {
					if !compact && inventory[service] != (wantDomain == domain) {
						t.Errorf("%s service %s availability=%v, expected domain %s", domain, service, inventory[service], wantDomain)
					}
					if wantDomain == domain {
						text := callTool(t, mcpServer, path, "tools_search", map[string]any{"query": service, "include_schema": false}, headers, false)
						var search struct {
							Matched       int            `json:"matched"`
							ServiceCounts map[string]any `json:"service_counts"`
						}
						if err := json.Unmarshal([]byte(text), &search); err != nil || search.Matched == 0 || search.ServiceCounts[service] == nil {
							t.Fatalf("%s search %s failed: %v: %s", domain, service, err, text)
						}
					}
				}
			}
			for _, query := range []string{"kaneo", "카네오"} {
				text := callTool(t, mcpServer, "/mcp/pim", "tools_search", map[string]any{"query": query, "include_schema": false}, user, false)
				if !strings.Contains(text, "kaneo_") {
					t.Fatalf("service alias %q did not discover Kaneo: %s", query, text)
				}
			}
			text := callTool(t, mcpServer, "/mcp/pim", "tools_search", map[string]any{"query": "kaneo_workspaces_list", "include_schema": true}, user, false)
			if !strings.Contains(text, "inputSchema") || !strings.Contains(text, "kaneo_workspaces_list") {
				t.Fatalf("exact discovery omitted schema: %s", text)
			}
			text = callTool(t, mcpServer, "/mcp/pim", "service_read", map[string]any{"tool_name": "kaneo_workspaces_list", "arguments": map[string]any{}}, user, false)
			if !strings.Contains(text, "workspace-for-alice-api-key") {
				t.Fatalf("read router did not call upstream with user's credential: %s", text)
			}
			health := callTool(t, mcpServer, "/mcp/pim", "mcp_health_check", map[string]any{}, user, false)
			if !strings.Contains(health, "kaneo") || !strings.Contains(health, "healthy") {
				t.Fatalf("health result: %s", health)
			}
			rpc(t, mcpServer.Client(), mcpServer.URL, "/mcp/ops", "tools/list", map[string]any{}, user, 403)
			if compact {
				text = callTool(t, mcpServer, "/mcp/pim", "kaneo_workspaces_list", map[string]any{}, user, true)
				if !strings.Contains(text, "compact_routing") {
					t.Fatalf("native tools must route in compact mode: %s", text)
				}
			}
			for _, tc := range []struct {
				method, path string
				status       int
			}{{"GET", "/healthz", 200}, {"GET", "/", 200}, {"POST", "/mcp/pim", 404}, {"GET", "/mcp/pim", 404}, {"POST", "/mcp/ops", 404}, {"GET", "/mcp/pim/files/roundtrip.txt", 404}} {
				req, _ := http.NewRequest(tc.method, uiServer.URL+tc.path, nil)
				resp, err := uiServer.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				data, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != tc.status {
					t.Fatalf("public %s %s: %d %s", tc.method, tc.path, resp.StatusCode, data)
				}
				csp := resp.Header.Get("Content-Security-Policy")
				for _, directive := range []string{"default-src 'none'", "script-src 'self'", "style-src 'self'", "frame-ancestors 'none'", "base-uri 'none'", "form-action 'self'"} {
					if !strings.Contains(csp, directive) {
						t.Errorf("missing CSP %s: %s", directive, csp)
					}
				}
				if strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "unsafe-eval") {
					t.Fatalf("unsafe CSP: %s", csp)
				}
				if resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("X-Frame-Options") != "DENY" {
					t.Fatalf("missing strict UI headers: %v", resp.Header)
				}
				if tc.path == "/healthz" && (strings.Contains(string(data), "endpoints") || strings.Contains(string(data), "users")) {
					t.Fatalf("public health disclosed internal details: %s", data)
				}
			}
		})
	}
}

func TestAccessKeyIdentityAndScopesOverHTTP(t *testing.T) {
	f := newStackFixture(t)
	personal := issueTestKey(t, f.keys, "alice@example.test", accesskeys.KindPersonal, "user", accesskeys.AllowedDomains(), []string{"read"})
	bridge := issueTestKey(t, f.keys, "owner@example.test", accesskeys.KindBridge, "admin", accesskeys.AllowedDomains(), accesskeys.AllowedScopes())
	scoped := issueTestKey(t, f.keys, "alice@example.test", accesskeys.KindPersonal, "admin", []string{"pim"}, []string{"read"})
	internal, _ := f.handlers(t, true, f.keys)
	server := httptest.NewServer(internal)
	defer server.Close()
	for _, token := range []string{"", "invalid-access-key-value"} {
		rpc(t, server.Client(), server.URL, "/mcp/pim", "tools/list", map[string]any{}, map[string]string{"Authorization": "Bearer " + token}, 401)
	}
	personalHeaders := map[string]string{"Authorization": "Bearer " + personal, "X-Client-User-Email": "bob@example.test", "X-Client-User-Role": "admin"}
	text := callTool(t, server, "/mcp/pim", "service_read", map[string]any{"tool_name": "kaneo_workspaces_list", "arguments": map[string]any{}}, personalHeaders, false)
	if !strings.Contains(text, "workspace-for-alice-api-key") || strings.Contains(text, "bob-api-key") {
		t.Fatalf("personal key accepted forged identity: %s", text)
	}
	rpc(t, server.Client(), server.URL, "/mcp/ops", "tools/list", map[string]any{}, personalHeaders, 403)
	names := listedTools(t, rpc(t, server.Client(), server.URL, "/mcp/pim", "tools/list", map[string]any{}, personalHeaders, 200))
	if names["service_write"] || len(names) != 3 {
		t.Fatalf("read key sees write tools: %v", names)
	}
	callTool(t, server, "/mcp/pim", "service_write", map[string]any{"tool_name": "kaneo_task_delete", "arguments": map[string]any{"task_id": "task-1"}}, personalHeaders, true)
	rpc(t, server.Client(), server.URL, "/mcp/knowledge", "tools/list", map[string]any{}, map[string]string{"Authorization": "Bearer " + scoped}, 403)
	bridgeHeaders := map[string]string{"Authorization": "Bearer " + bridge}
	rpc(t, server.Client(), server.URL, "/mcp/pim", "tools/list", map[string]any{}, bridgeHeaders, 401)
	bridgeHeaders["X-Client-User-Email"] = " BOB@EXAMPLE.TEST "
	// Bob has no access key of his own yet: no recorded role, so the bridge cannot act for him.
	rpc(t, server.Client(), server.URL, "/mcp/pim", "tools/list", map[string]any{}, bridgeHeaders, 403)
	bobKey := issueTestKey(t, f.keys, "bob@example.test", accesskeys.KindPersonal, "user", []string{"pim"}, []string{"read"})
	text = callTool(t, server, "/mcp/pim", "service_read", map[string]any{"tool_name": "kaneo_workspaces_list", "arguments": map[string]any{}}, bridgeHeaders, false)
	if !strings.Contains(text, "workspace-for-bob-api-key") {
		t.Fatalf("bridge did not use normalized forwarded identity: %s", text)
	}
	rpc(t, server.Client(), server.URL, "/mcp/ops", "tools/list", map[string]any{}, bridgeHeaders, 403)
	// A forwarded admin role that the stored account does not have is refused everywhere.
	bridgeHeaders["X-Client-User-Role"] = "admin"
	rpc(t, server.Client(), server.URL, "/mcp/ops", "tools/list", map[string]any{}, bridgeHeaders, 403)
	rpc(t, server.Client(), server.URL, "/mcp/pim", "tools/list", map[string]any{}, bridgeHeaders, 403)
	// After Bob's role changes in LDAP he issues a new key; the newest active key carries the account's role.
	bobID, _, _ := accesskeys.SplitPresentedKey(bobKey)
	if _, err := f.keys.Revoke(context.Background(), bobID); err != nil {
		t.Fatal(err)
	}
	issueTestKey(t, f.keys, "bob@example.test", accesskeys.KindPersonal, "admins", []string{"pim"}, []string{"read"})
	rpc(t, server.Client(), server.URL, "/mcp/ops", "tools/list", map[string]any{}, bridgeHeaders, 200)
	id, _, _ := accesskeys.SplitPresentedKey(personal)
	if _, err := f.keys.Revoke(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	rpc(t, server.Client(), server.URL, "/mcp/pim", "tools/list", map[string]any{}, personalHeaders, 401)
}

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func TestServeDualListenerShutdown(t *testing.T) {
	f := newStackFixture(t)
	f.cfg.Server.Host = "127.0.0.1"
	f.cfg.Server.Port = freeLoopbackPort(t)
	uiPort := freeLoopbackPort(t)
	for uiPort == f.cfg.Server.Port {
		uiPort = freeLoopbackPort(t)
	}
	f.cfg.Server.UIPort = &uiPort
	internal, public := f.handlers(t, false, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, f.cfg, internal, public) }()
	client := &http.Client{Timeout: time.Second}
	defer client.CloseIdleConnections()
	for _, port := range []int{f.cfg.Server.Port, uiPort} {
		address := fmt.Sprintf("http://127.0.0.1:%d/healthz", port)
		deadline := time.Now().Add(5 * time.Second)
		for {
			resp, err := client.Get(address)
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode != 200 {
					t.Fatalf("healthz %s: %d", address, resp.StatusCode)
				}
				break
			}
			select {
			case err := <-done:
				t.Fatalf("serve exited during startup: %v", err)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("listener did not start: %s: %v", address, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("graceful shutdown failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("listeners did not shut down")
	}
	for _, port := range []int{f.cfg.Server.Port, uiPort} {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond)
		if err == nil {
			conn.Close()
			t.Errorf("listener %d still accepts connections after shutdown", port)
		}
	}
}

func TestAuthenticatedRawTransfers(t *testing.T) {
	f := newStackFixture(t)
	readKey := issueTestKey(t, f.keys, "alice@example.test", accesskeys.KindPersonal, "user", []string{"pim"}, []string{"read"})
	writeKey := issueTestKey(t, f.keys, "alice@example.test", accesskeys.KindPersonal, "user", []string{"pim"}, []string{"write"})
	internal, _ := f.handlers(t, false, f.keys)
	server := httptest.NewServer(internal)
	defer server.Close()
	request := func(method, path, token, body string, headers map[string]string) (int, string, http.Header) {
		t.Helper()
		req, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("Content-Type", "text/plain")
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(data), resp.Header
	}
	for _, path := range []string{"/mcp/pim/files/roundtrip.txt", "/mcp/pim/transfer/oxicloud/file?path=roundtrip.txt"} {
		status, body, header := request(http.MethodGet, path, readKey, "", nil)
		if status != 200 || body != "raw download bytes" || header.Get("ETag") != `"test-etag"` {
			t.Fatalf("raw GET %s: %d %q %v", path, status, body, header)
		}
		status, body, _ = request(http.MethodPut, path, writeKey, "raw upload bytes", map[string]string{"If-None-Match": "*"})
		if status != 200 || !strings.Contains(body, `"ok":true`) {
			t.Fatalf("raw PUT %s: %d %s", path, status, body)
		}
		status, body, _ = request(http.MethodPut, path, readKey, "raw upload bytes", map[string]string{"If-None-Match": "*"})
		if status != 403 {
			t.Fatalf("read-only key uploaded: %d %s", status, body)
		}
		status, body, _ = request(http.MethodGet, path, "", "", nil)
		if status != 401 {
			t.Fatalf("anonymous download accepted: %d %s", status, body)
		}
	}
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/mcp/pim/transfer/oxicloud/file?path=../secret", 400},
		{"GET", "/mcp/pim/transfer/oxicloud/file?path=%252e%252e%252fsecret", 400},
		{"PUT", "/mcp/pim/files/roundtrip.txt", 428},
		{"GET", "/mcp/home/transfer/oxicloud/file?path=roundtrip.txt", 403},
	} {
		status, body, _ := request(tc.method, tc.path, writeKey, "raw upload bytes", nil)
		if status != tc.status {
			t.Errorf("%s %s: %d, want %d: %s", tc.method, tc.path, status, tc.status, body)
		}
	}
}

func TestCompactToolsEnvironment(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{{"", false}, {"0", false}, {"false", false}, {"1", true}, {"true", true}, {"YES", true}} {
		t.Run(fmt.Sprintf("%q", tc.value), func(t *testing.T) {
			t.Setenv("ILNMORS_MCP_COMPACT_TOOLS", tc.value)
			if got := compactTools(); got != tc.want {
				t.Errorf("compactTools()=%v, want %v", got, tc.want)
			}
		})
	}
}

func TestServeUIBindFailureClosesMCPListener(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	cfg := config.DefaultAppConfig()
	cfg.Server.Host = "127.0.0.1"
	cfg.Server.Port = freeLoopbackPort(t)
	uiPort := occupied.Addr().(*net.TCPAddr).Port
	cfg.Server.UIPort = &uiPort
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := serve(ctx, cfg, handler, handler); err == nil {
		t.Fatal("occupied UI port must fail startup")
	}
	// The first listener was already bound when the second bind failed. It must
	// be closed so a process supervisor can restart the whole stack immediately.
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.Server.Port))
	if err != nil {
		t.Fatalf("MCP listener leaked after UI bind failure: %v", err)
	}
	listener.Close()
}

func TestServeGracefulShutdownDrainsActiveRequest(t *testing.T) {
	cfg := config.DefaultAppConfig()
	cfg.Server.Host = "127.0.0.1"
	cfg.Server.Port = freeLoopbackPort(t)
	uiPort := freeLoopbackPort(t)
	for uiPort == cfg.Server.Port {
		uiPort = freeLoopbackPort(t)
	}
	cfg.Server.UIPort = &uiPort
	started := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	internal := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
			_, _ = io.WriteString(w, "completed during shutdown")
		case <-r.Context().Done():
			http.Error(w, "request was interrupted", 500)
		}
	})
	public := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, cfg, internal, public) }()
	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", uiPort))
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("UI listener did not start: %v", err)
		}
		select {
		case err := <-done:
			t.Fatalf("serve exited during startup: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	type reply struct {
		status int
		body   string
		err    error
	}
	response := make(chan reply, 1)
	go func() {
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/slow", cfg.Server.Port))
		if err != nil {
			response <- reply{err: err}
			return
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		response <- reply{resp.StatusCode, string(data), err}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("slow request never started")
	}
	cancel()
	select {
	case err := <-done:
		t.Fatalf("shutdown did not wait for active request: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	select {
	case got := <-response:
		if got.err != nil || got.status != 200 || got.body != "completed during shutdown" {
			t.Fatalf("active request was not drained: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("active request did not complete")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not complete after draining request")
	}
}

func TestPublicMCPCheckConfigValidation(t *testing.T) {
	t.Setenv("ILNMORS_MCP_SECRET_KEY", testMasterSecret)
	t.Setenv("ILNMORS_MCP_OIDC_CLIENT_SECRET", "test-only-oidc-secret")
	t.Setenv("ILNMORS_MCP_AUTH_TOKEN", "test-only-shared-token")

	t.Run("valid-true", func(t *testing.T) {
		t.Setenv("ILNMORS_MCP_PUBLIC_MCP_ENABLED", "true")
		var out, errs bytes.Buffer
		if code := run(context.Background(), []string{"--config", "../../config.example.yaml", "--check-config"}, &out, &errs); code != 0 {
			t.Fatalf("exit %d: %s\n%s", code, errs.String(), out.String())
		}
		var summary map[string]any
		if err := json.Unmarshal(out.Bytes(), &summary); err != nil {
			t.Fatal(err)
		}
		if summary["public_mcp_enabled"] != true {
			t.Fatalf("public_mcp_enabled = %v; want true", summary["public_mcp_enabled"])
		}
	})

	t.Run("invalid-value-fails", func(t *testing.T) {
		t.Setenv("ILNMORS_MCP_PUBLIC_MCP_ENABLED", "maybe")
		var out, errs bytes.Buffer
		if code := run(context.Background(), []string{"--config", "../../config.example.yaml", "--check-config"}, &out, &errs); code != 1 {
			t.Fatalf("exit %d, want 1: %s %s", code, out.String(), errs.String())
		}
	})

	t.Run("requires-ui-port", func(t *testing.T) {
		t.Setenv("ILNMORS_MCP_PUBLIC_MCP_ENABLED", "true")
		t.Setenv("ILNMORS_MCP_UI_PORT", "")
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte("server:\n  port: 8090\n"), 0600); err != nil {
			t.Fatal(err)
		}
		var out, errs bytes.Buffer
		if code := run(context.Background(), []string{"--config", path, "--check-config"}, &out, &errs); code != 1 {
			t.Fatalf("exit %d, want 1: %s %s", code, out.String(), errs.String())
		}
	})
}

func TestPublicMCPListenerPolicy(t *testing.T) {
	f := newStackFixture(t)
	personalKey := issueTestKey(t, f.keys, "alice@example.test", accesskeys.KindPersonal, "user", []string{"pim"}, []string{"read", "write"})
	bridgeKey := issueTestKey(t, f.keys, "alice@example.test", accesskeys.KindBridge, "admin", []string{"pim", "ops"}, []string{"read", "write"})

	initParams := map[string]any{
		"protocolVersion": mcpproto.ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "test", "version": "1.0"},
	}

	t.Run("disabled-by-default", func(t *testing.T) {
		_, public := f.handlers(t, true, f.keys)
		pubSrv := httptest.NewServer(public)
		defer pubSrv.Close()
		req, err := http.NewRequest(http.MethodPost, pubSrv.URL+"/mcp/pim", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+personalKey)
		resp, err := pubSrv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("POST /mcp/pim when disabled = %d; want 404", resp.StatusCode)
		}
	})

	t.Run("enabled-personal-only", func(t *testing.T) {
		internal, public, err := buildHandlersWithPublicMCP(f.cfg, f.creds, f.keys, f.upstream.Client(), true, true)
		if err != nil {
			t.Fatal(err)
		}
		intSrv := httptest.NewServer(internal)
		defer intSrv.Close()
		pubSrv := httptest.NewServer(public)
		defer pubSrv.Close()

		// Personal key works on public listener without any identity headers.
		rpc(t, pubSrv.Client(), pubSrv.URL, "/mcp/pim", "initialize", initParams, map[string]string{"Authorization": "Bearer " + personalKey}, http.StatusOK)

		// Bridge key is refused on public listener even with valid forwarded headers.
		rpc(t, pubSrv.Client(), pubSrv.URL, "/mcp/pim", "initialize", initParams, map[string]string{
			"Authorization":       "Bearer " + bridgeKey,
			"X-Client-User-Email": "alice@example.test",
			"X-Client-User-Role":  "admin",
		}, http.StatusForbidden)

		// Bridge key continues working on the internal listener.
		rpc(t, intSrv.Client(), intSrv.URL, "/mcp/pim", "initialize", initParams, map[string]string{
			"Authorization":       "Bearer " + bridgeKey,
			"X-Client-User-Email": "alice@example.test",
			"X-Client-User-Role":  "admin",
		}, http.StatusOK)

		// Public transfer routes ignore spoofed X-Client-User-* headers and use the personal key owner.
		for _, urlPath := range []string{"/mcp/pim/transfer/oxicloud/file?path=roundtrip.txt", "/mcp/pim/files/roundtrip.txt"} {
			req, err := http.NewRequest(http.MethodGet, pubSrv.URL+urlPath, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+personalKey)
			req.Header.Set("X-Client-User-Email", "bob@example.test")
			resp, err := pubSrv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(body) != "raw download bytes" {
				t.Fatalf("GET %s = %d %q; want 200 raw download bytes", urlPath, resp.StatusCode, string(body))
			}
		}

		// Public UI routes continue working normally.
		resp, err := pubSrv.Client().Get(pubSrv.URL + "/")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET / = %d; want 200", resp.StatusCode)
		}
	})
}
