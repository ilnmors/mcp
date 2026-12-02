package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ilnmors/ilnmors-mcp/internal/accesskeys"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/crypto"
	"github.com/ilnmors/ilnmors-mcp/internal/oidc"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
)

const (
	testJTI        = "test-session-jti"
	testPublicURL  = "https://keys.example.test"
	testAdminEmail = "admin@example.com"
	testUserEmail  = "user@example.com"
)

// --- fakes and helpers ---

type fakeOIDC struct {
	mu sync.Mutex

	authURL     string
	stateValue  string
	startErr    error
	callbackErr error
	user        *oidc.AuthenticatedUser

	lastCode        string
	lastState       string
	lastStateCookie string
}

func (f *fakeOIDC) StartLogin(context.Context) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startErr != nil {
		return "", "", f.startErr
	}
	return f.authURL, f.stateValue, nil
}

func (f *fakeOIDC) HandleCallback(_ context.Context, code, state, stateCookie string) (*oidc.AuthenticatedUser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastCode, f.lastState, f.lastStateCookie = code, state, stateCookie
	if f.callbackErr != nil {
		return nil, f.callbackErr
	}
	if f.user == nil {
		return nil, errors.New("no user")
	}
	copyUser := *f.user
	copyUser.Groups = append([]string(nil), f.user.Groups...)
	return &copyUser, nil
}

type envOptions struct {
	adjustConfig      func(*config.AppConfig)
	withoutAccessKeys bool
	httpClient        *http.Client
}

type testEnv struct {
	t           *testing.T
	cfg         *config.AppConfig
	keyring     *crypto.KeyRing
	credStore   *store.MemoryCredentialStore
	accessStore *accesskeys.MemoryAccessKeyStore
	oidc        *fakeOIDC
	handler     http.Handler

	secure            bool
	sessionCookieName string
	stateCookieName   string
	origin            string
}

func newTestEnv(t *testing.T, options *envOptions) *testEnv {
	t.Helper()
	if options == nil {
		options = &envOptions{}
	}
	keyring, err := crypto.NewKeyRing(strings.Repeat("k", 32))
	if err != nil {
		t.Fatalf("NewKeyRing: %v", err)
	}

	cfg := config.DefaultAppConfig()
	publicURL := testPublicURL
	cfg.Server.PublicURL = &publicURL
	cfg.Server.HTTPTimeoutSeconds = 2
	cfg.Oidc.SessionTTLSeconds = 3600
	cfg.Services = map[string]map[string]any{
		"oxicloud":  {"base_url": "http://oxicloud.internal", "webdav_path": "/webdav"},
		"kaneo":     {"base_url": "http://kaneo.internal"},
		"bookstack": {"base_url": "http://bookstack.internal"},
		"forgejo":   {"base_url": "http://forgejo.internal"},
	}
	if options.adjustConfig != nil {
		options.adjustConfig(cfg)
	}

	credStore := store.NewMemoryCredentialStore(keyring)
	if err := credStore.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize store: %v", err)
	}

	var accessStore accesskeys.AccessKeyStore
	memoryAccessStore := accesskeys.NewMemoryAccessKeyStore()
	if !options.withoutAccessKeys {
		accessStore = memoryAccessStore
	}

	oidcClient := &fakeOIDC{
		authURL:    "https://auth.example.test/authorize?client_id=mcp&state=abc",
		stateValue: "signed-state-cookie",
		user: &oidc.AuthenticatedUser{
			Email:   testUserEmail,
			Name:    "Test User",
			Groups:  []string{"users"},
			IsAdmin: false,
		},
	}

	handler, err := BuildUIHandler(cfg, Dependencies{
		Store:          credStore,
		Keyring:        keyring,
		OIDC:           oidcClient,
		AccessKeyStore: accessStore,
		HTTPClient:     options.httpClient,
	})
	if err != nil {
		t.Fatalf("BuildUIHandler: %v", err)
	}

	env := &testEnv{
		t:           t,
		cfg:         cfg,
		keyring:     keyring,
		credStore:   credStore,
		accessStore: memoryAccessStore,
		oidc:        oidcClient,
		handler:     handler,
		secure:      isHTTPSPublic(cfg),
	}
	env.sessionCookieName = unprefixedOrHost(env.secure, "mcp_session")
	env.stateCookieName = unprefixedOrHost(env.secure, "mcp_oidc")
	effectivePublicURL := testPublicURL
	if cfg.Server.PublicURL != nil {
		effectivePublicURL = strings.TrimSpace(*cfg.Server.PublicURL)
	}
	env.origin = strings.ToLower(effectivePublicURL)
	return env
}

func (e *testEnv) sessionToken(t *testing.T, email string, isAdmin bool) string {
	t.Helper()
	token, err := e.keyring.SignToken(crypto.PurposeSession, map[string]any{
		"email":    email,
		"name":     "Test User",
		"groups":   []string{"users"},
		"is_admin": isAdmin,
		"jti":      testJTI,
	}, 3600)
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}
	return token
}

func (e *testEnv) csrfToken(t *testing.T) string {
	t.Helper()
	token, err := e.keyring.CSRFTokenFor(testJTI)
	if err != nil {
		t.Fatalf("CSRFTokenFor: %v", err)
	}
	return token
}

func (e *testEnv) newRequest(method, target string, body any) *http.Request {
	e.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal request body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	request := httptest.NewRequest(method, target, reader)
	request.Host = "keys.example.test"
	return request
}

func (e *testEnv) withSession(request *http.Request, email string, isAdmin bool) *http.Request {
	e.t.Helper()
	request.AddCookie(&http.Cookie{Name: e.sessionCookieName, Value: e.sessionToken(e.t, email, isAdmin)})
	return request
}

func (e *testEnv) withMutationHeaders(request *http.Request) *http.Request {
	e.t.Helper()
	request.Header.Set("Origin", e.origin)
	request.Header.Set("X-CSRF-Token", e.csrfToken(e.t))
	return request
}

func (e *testEnv) serve(request *http.Request) *httptest.ResponseRecorder {
	e.t.Helper()
	recorder := httptest.NewRecorder()
	e.handler.ServeHTTP(recorder, request)
	return recorder
}

func decodeBody(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode response %q: %v", recorder.Body.String(), err)
	}
	return decoded
}

func cookieNamed(t *testing.T, response *http.Response, name string) *http.Cookie {
	t.Helper()
	for _, cookie := range response.Cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	t.Fatalf("cookie %q not found in %v", name, response.Cookies())
	return nil
}

func errorString(t *testing.T, body map[string]any) string {
	t.Helper()
	value, _ := body["error"].(string)
	return value
}

func serviceMap(t *testing.T, recorder *httptest.ResponseRecorder) map[string]map[string]any {
	t.Helper()
	body := decodeBody(t, recorder)
	raw, ok := body["services"].([]any)
	if !ok {
		t.Fatalf("services is not a list: %#v", body["services"])
	}
	out := make(map[string]map[string]any, len(raw))
	for _, item := range raw {
		entry, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("service entry is not an object: %#v", item)
		}
		name, _ := entry["service"].(string)
		out[name] = entry
	}
	return out
}

// --- catalog tests ---

func TestCatalogShape(t *testing.T) {
	if len(ServiceCatalog) != 11 {
		t.Fatalf("catalog has %d services, want 11", len(ServiceCatalog))
	}
	if len(ServiceOrder) != len(ServiceCatalog) {
		t.Fatalf("ServiceOrder has %d entries for %d services", len(ServiceOrder), len(ServiceCatalog))
	}
	seen := map[string]bool{}
	for index, name := range ServiceOrder {
		if seen[name] {
			t.Fatalf("duplicate service %q in order", name)
		}
		seen[name] = true
		spec, ok := ServiceCatalog[name]
		if !ok {
			t.Fatalf("order entry %q missing from catalog", name)
		}
		if spec.Name != name {
			t.Fatalf("spec %q has name %q", name, spec.Name)
		}
		if len(spec.Fields) == 0 {
			t.Fatalf("service %q has no fields", name)
		}
		if index == len(ServiceOrder)-1 && name != "forgejo" {
			t.Fatalf("forgejo should be last, got %q", name)
		}
	}
	for name, spec := range ServiceCatalog {
		if spec.AdminOnly && name != "forgejo" {
			t.Fatalf("unexpected admin-only service %q", name)
		}
		if name == "forgejo" && !spec.AdminOnly {
			t.Fatal("forgejo must be admin-only")
		}
	}
	if spec, _ := LookupService("bookstack"); len(spec.Fields) != 2 || !spec.Fields[0].Secret || !spec.Fields[1].Secret {
		t.Fatalf("unexpected bookstack fields: %#v", spec.Fields)
	}
	if spec, _ := LookupService("kaneo"); spec.Fields[1].Required || spec.Fields[1].Secret {
		t.Fatalf("workspace_id must be optional and non-secret: %#v", spec.Fields[1])
	}
	if _, ok := LookupService("nope"); ok {
		t.Fatal("unknown service resolved")
	}

	field := ServiceCatalog["oxicloud"].Fields[0]
	public := field.ToPublicDict()
	for _, key := range []string{"name", "label", "secret", "required", "placeholder", "hint"} {
		if _, ok := public[key]; !ok {
			t.Fatalf("field public dict missing %q: %#v", key, public)
		}
	}
	if public["secret"] != false || public["name"] != "username" {
		t.Fatalf("unexpected field dict: %#v", public)
	}
}

func TestValidateCredentialPayload(t *testing.T) {
	got, err := ValidateCredentialPayload("bookstack", map[string]any{
		"token_id":     "  abc  ",
		"token_secret": "\tsecret\n",
	})
	if err != nil {
		t.Fatalf("valid payload: %v", err)
	}
	if got["token_id"] != "abc" || got["token_secret"] != "secret" {
		t.Fatalf("values not trimmed: %#v", got)
	}

	got, err = ValidateCredentialPayload("kaneo", map[string]any{"api_key": "key"})
	if err != nil || got["api_key"] != "key" || len(got) != 1 {
		t.Fatalf("optional field: %#v, %v", got, err)
	}

	cases := []struct {
		name    string
		service string
		payload map[string]any
		want    string
	}{
		{"unknown service", "unknown", map[string]any{}, "Unknown service"},
		{"unknown fields sorted", "bookstack", map[string]any{"z": "1", "a": "2", "token_id": "x", "token_secret": "y"}, "Unsupported field(s): a, z"},
		{"non-string", "bookstack", map[string]any{"token_id": 42, "token_secret": "y"}, "must be a string"},
		{"missing required", "bookstack", map[string]any{"token_id": "x"}, "token_secret' is required"},
		{"null required", "bookstack", map[string]any{"token_id": nil, "token_secret": "y"}, "token_id' is required"},
		{"crlf", "bookstack", map[string]any{"token_id": "abc\r\nX-Injected: yes", "token_secret": "y"}, "control characters"},
		{"nul", "bookstack", map[string]any{"token_id": "abc\x00def", "token_secret": "y"}, "control characters"},
		{"del", "bookstack", map[string]any{"token_id": "abc\x7fdef", "token_secret": "y"}, "control characters"},
		{"too long", "bookstack", map[string]any{"token_id": strings.Repeat("a", MaxFieldLength+1), "token_secret": "y"}, "maximum length"},
		{"too long unicode", "bookstack", map[string]any{"token_id": strings.Repeat("가", MaxFieldLength+1), "token_secret": "y"}, "maximum length"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateCredentialPayload(tc.service, tc.payload)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}

	if got, err := ValidateCredentialPayload("bookstack", map[string]any{
		"token_id":     strings.Repeat("a", MaxFieldLength),
		"token_secret": strings.Repeat("가", MaxFieldLength),
	}); err != nil || len(got) != 2 {
		t.Fatalf("boundary length rejected: %v", err)
	}

	if _, err := ValidateCredentialPayload("bookstack", nil); err == nil {
		t.Fatal("nil payload should fail on required fields")
	}
}

func TestConfiguredUserServices(t *testing.T) {
	cfg := config.DefaultAppConfig()
	cfg.Services = map[string]map[string]any{
		"oxicloud":  {"base_url": "http://dav"},
		"kaneo":     {"base_url": "http://kaneo"},
		"bookstack": {"base_url": "http://wiki"},
		"forgejo":   {"base_url": "http://git"},
		"outline":   {},
		"immich":    {"base_url": "   "},
	}
	user := ConfiguredUserServices(cfg, false)
	names := make([]string, 0, len(user))
	for _, spec := range user {
		names = append(names, spec.Name)
	}
	if strings.Join(names, ",") != "oxicloud,kaneo,bookstack" {
		t.Fatalf("user services = %v", names)
	}
	admin := ConfiguredUserServices(cfg, true)
	if len(admin) != 4 || admin[len(admin)-1].Name != "forgejo" {
		t.Fatalf("admin services = %#v", admin)
	}
	if got := ConfiguredUserServices(nil, true); len(got) != 0 {
		t.Fatalf("nil config returned %#v", got)
	}
}

// --- headers, routing, static files ---

func TestSecurityHeadersAndHealth(t *testing.T) {
	env := newTestEnv(t, nil)
	recorder := env.serve(env.newRequest(http.MethodGet, "/healthz", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("healthz status = %d", recorder.Code)
	}
	if body := decodeBody(t, recorder); body["status"] != "ok" {
		t.Fatalf("healthz body = %#v", body)
	}
	if recorder.Body.String() != "{\"status\":\"ok\"}\n" {
		t.Fatalf("healthz must be minimal, got %q", recorder.Body.String())
	}

	headers := recorder.Header()
	checks := map[string]string{
		"Content-Security-Policy": cspHeader,
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Referrer-Policy":         "no-referrer",
		"Permissions-Policy":      "camera=(), microphone=(), geolocation=(), payment=()",
		"Cache-Control":           "no-store",
		"Pragma":                  "no-cache",
	}
	for key, want := range checks {
		if got := headers.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if strings.Contains(headers.Get("Content-Security-Policy"), "unsafe-inline") {
		t.Fatal("CSP contains unsafe-inline")
	}
	for _, directive := range []string{"default-src 'none'", "script-src 'self'", "style-src 'self'", "frame-ancestors 'none'", "base-uri 'none'"} {
		if !strings.Contains(headers.Get("Content-Security-Policy"), directive) {
			t.Fatalf("CSP missing %q", directive)
		}
	}

	// Static assets are cacheable and still carry the strict headers.
	css := env.serve(env.newRequest(http.MethodGet, "/static/app.css", nil))
	if css.Code != http.StatusOK || !strings.Contains(css.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("app.css: %d %q", css.Code, css.Header().Get("Content-Type"))
	}
	if css.Header().Get("Cache-Control") != "public, max-age=300" {
		t.Fatalf("static cache control = %q", css.Header().Get("Cache-Control"))
	}
	if css.Header().Get("Content-Security-Policy") != cspHeader {
		t.Fatal("static response missing CSP")
	}
	if !strings.Contains(css.Body.String(), ":root") {
		t.Fatal("app.css body not served")
	}

	js := env.serve(env.newRequest(http.MethodGet, "/static/app.js", nil))
	if js.Code != http.StatusOK || !strings.Contains(js.Header().Get("Content-Type"), "javascript") || !strings.Contains(js.Body.String(), "use strict") {
		t.Fatalf("app.js: %d %q", js.Code, js.Header().Get("Content-Type"))
	}

	icon := env.serve(env.newRequest(http.MethodGet, "/favicon.ico", nil))
	if icon.Code != http.StatusOK || icon.Header().Get("Content-Type") != "image/svg+xml" || !strings.Contains(icon.Body.String(), "<svg") {
		t.Fatalf("favicon: %d %q", icon.Code, icon.Header().Get("Content-Type"))
	}
	if icon.Header().Get("Cache-Control") != "public, max-age=300" {
		t.Fatalf("favicon cache control = %q", icon.Header().Get("Cache-Control"))
	}

	// Unknown static files and arbitrary 404s still receive security headers.
	missingStatic := env.serve(env.newRequest(http.MethodGet, "/static/nope.css", nil))
	if missingStatic.Code != http.StatusNotFound || missingStatic.Header().Get("Content-Security-Policy") != cspHeader {
		t.Fatalf("unknown static: %d %q", missingStatic.Code, missingStatic.Header().Get("Content-Security-Policy"))
	}
	// Static-prefixed paths keep the public cache policy even when missing, as
	// in the Python middleware; non-static 404s must never be cached.
	if missingStatic.Header().Get("Cache-Control") != "public, max-age=300" {
		t.Fatalf("static 404 cache control = %q", missingStatic.Header().Get("Cache-Control"))
	}
	missing := env.serve(env.newRequest(http.MethodGet, "/does-not-exist", nil))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("unknown path status = %d", missing.Code)
	}
	if missing.Header().Get("Content-Security-Policy") != cspHeader || missing.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("unknown path missing headers")
	}
}

func TestRootAndNoMCPRoutes(t *testing.T) {
	env := newTestEnv(t, nil)

	root := env.serve(env.newRequest(http.MethodGet, "/", nil))
	if root.Code != http.StatusOK || !strings.Contains(root.Body.String(), "ilnmors-mcp") || !strings.Contains(root.Body.String(), "/static/app.js") {
		t.Fatalf("root: %d %q", root.Code, root.Body.String())
	}
	if !strings.Contains(root.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("root content type = %q", root.Header().Get("Content-Type"))
	}

	postRoot := env.serve(env.newRequest(http.MethodPost, "/", nil))
	if postRoot.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST / status = %d", postRoot.Code)
	}

	paths := []string{"/mcp", "/mcp/", "/mcp/pim", "/mcp/knowledge", "/mcp/home", "/mcp/ops", "/mcp/pim/tools"}
	methods := []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions}
	for _, path := range paths {
		for _, method := range methods {
			request := env.withSession(env.newRequest(method, path, nil), testAdminEmail, true)
			request.Header.Set("Authorization", "Bearer should-not-work")
			request.Header.Set("Accept", "application/json, text/event-stream")
			recorder := env.serve(request)
			if recorder.Code != http.StatusNotFound {
				t.Errorf("%s %s status = %d, want 404", method, path, recorder.Code)
			}
			if strings.Contains(recorder.Body.String(), "jsonrpc") || strings.Contains(recorder.Body.String(), "tools/call") {
				t.Errorf("%s %s leaked MCP payload", method, path)
			}
		}
	}
}

// --- sessions, CSRF, auth flow ---

func TestAPIMeAndRejectedSessions(t *testing.T) {
	env := newTestEnv(t, nil)

	anonymous := env.serve(env.newRequest(http.MethodGet, "/api/me", nil))
	if anonymous.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous /api/me status = %d", anonymous.Code)
	}
	if body := decodeBody(t, anonymous); body["authenticated"] != false {
		t.Fatalf("anonymous body = %#v", body)
	}

	tampered := env.newRequest(http.MethodGet, "/api/me", nil)
	tampered.AddCookie(&http.Cookie{Name: env.sessionCookieName, Value: "not-a-token"})
	if status := env.serve(tampered).Code; status != http.StatusUnauthorized {
		t.Fatalf("tampered session status = %d", status)
	}

	wrongPurpose, err := env.keyring.SignToken(crypto.PurposeOIDCState, map[string]any{"email": testUserEmail, "jti": testJTI}, 3600)
	if err != nil {
		t.Fatal(err)
	}
	wrong := env.newRequest(http.MethodGet, "/api/me", nil)
	wrong.AddCookie(&http.Cookie{Name: env.sessionCookieName, Value: wrongPurpose})
	if status := env.serve(wrong).Code; status != http.StatusUnauthorized {
		t.Fatalf("wrong-purpose token status = %d", status)
	}

	recorder := env.serve(env.withSession(env.newRequest(http.MethodGet, "/api/me", nil), testUserEmail, false))
	if recorder.Code != http.StatusOK {
		t.Fatalf("/api/me status = %d", recorder.Code)
	}
	body := decodeBody(t, recorder)
	if body["authenticated"] != true || body["email"] != testUserEmail || body["name"] != "Test User" {
		t.Fatalf("/api/me body = %#v", body)
	}
	if body["is_admin"] != false || body["access_keys_enabled"] != true {
		t.Fatalf("/api/me flags = %#v", body)
	}
	if body["csrf_token"] != env.csrfToken(t) {
		t.Fatalf("csrf token = %v", body["csrf_token"])
	}
}

func TestCSRFAndOriginEnforcement(t *testing.T) {
	env := newTestEnv(t, nil)
	validBody := map[string]any{"token_id": "id", "token_secret": "secret"}

	base := func() *http.Request {
		return env.withSession(env.newRequest(http.MethodPut, "/api/keys/bookstack", validBody), testUserEmail, false)
	}
	send := func(mutate func(*http.Request)) (int, map[string]any) {
		request := base()
		mutate(request)
		recorder := env.serve(request)
		return recorder.Code, decodeBody(t, recorder)
	}

	status, body := send(func(*http.Request) {})
	if status != http.StatusForbidden || errorString(t, body) != "invalid csrf token" {
		t.Fatalf("missing csrf: %d %#v", status, body)
	}

	status, body = send(func(r *http.Request) {
		r.Header.Set("Origin", env.origin)
		r.Header.Set("X-CSRF-Token", "wrong")
	})
	if status != http.StatusForbidden || errorString(t, body) != "invalid csrf token" {
		t.Fatalf("wrong csrf: %d %#v", status, body)
	}

	status, body = send(func(r *http.Request) {
		r.Header.Set("Origin", "https://evil.example.test")
		r.Header.Set("X-CSRF-Token", env.csrfToken(t))
	})
	if status != http.StatusForbidden || errorString(t, body) != "invalid origin" {
		t.Fatalf("wrong origin: %d %#v", status, body)
	}

	status, body = send(func(r *http.Request) {
		r.Header.Set("Sec-Fetch-Site", "cross-site")
		r.Header.Set("X-CSRF-Token", env.csrfToken(t))
	})
	if status != http.StatusForbidden || errorString(t, body) != "cross-site request blocked" {
		t.Fatalf("cross-site: %d %#v", status, body)
	}

	// Browser-style same-origin requests may omit Origin; the CSRF token is
	// still required.
	status, _ = send(func(r *http.Request) {
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set("X-CSRF-Token", env.csrfToken(t))
	})
	if status != http.StatusOK {
		t.Fatalf("same-origin without Origin status = %d", status)
	}

	// Origin comparison is case-insensitive and ignores surrounding spaces.
	status, _ = send(func(r *http.Request) {
		r.Header.Set("Origin", "  HTTPS://KEYS.EXAMPLE.TEST  ")
		r.Header.Set("X-CSRF-Token", env.csrfToken(t))
	})
	if status != http.StatusOK {
		t.Fatalf("case-insensitive origin status = %d", status)
	}

	// Authentication is checked before CSRF on mutations.
	unauthenticated := env.serve(env.newRequest(http.MethodPut, "/api/keys/bookstack", validBody))
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated mutation status = %d", unauthenticated.Code)
	}

	// Logout without a session is harmless; with a session it is protected.
	if status := env.serve(env.newRequest(http.MethodPost, "/auth/logout", nil)).Code; status != http.StatusOK {
		t.Fatalf("anonymous logout status = %d", status)
	}
	logoutNoCSRF := env.serve(env.withSession(env.newRequest(http.MethodPost, "/auth/logout", nil), testUserEmail, false))
	if logoutNoCSRF.Code != http.StatusForbidden {
		t.Fatalf("logout without csrf status = %d", logoutNoCSRF.Code)
	}
	logout := env.serve(env.withMutationHeaders(env.withSession(env.newRequest(http.MethodPost, "/auth/logout", nil), testUserEmail, false)))
	if logout.Code != http.StatusOK {
		t.Fatalf("logout status = %d", logout.Code)
	}
	cleared := cookieNamed(t, logout.Result(), env.sessionCookieName)
	if cleared.Value != "" || cleared.MaxAge >= 0 {
		t.Fatalf("logout did not clear cookie: %#v", cleared)
	}

	// Access-key mutations enforce the same layers.
	create := env.withSession(env.newRequest(http.MethodPost, "/api/access-keys", map[string]any{"name": "x"}), testUserEmail, false)
	if status := env.serve(create).Code; status != http.StatusForbidden {
		t.Fatalf("access-key create without csrf status = %d", status)
	}
	revoke := env.withSession(env.newRequest(http.MethodDelete, "/api/access-keys/whatever", nil), testUserEmail, false)
	if status := env.serve(revoke).Code; status != http.StatusForbidden {
		t.Fatalf("access-key revoke without csrf status = %d", status)
	}
}

func TestAuthLoginAndCallbackCookies(t *testing.T) {
	for _, tc := range []struct {
		name       string
		publicURL  string
		secure     bool
		sessionKey string
		stateKey   string
	}{
		{"https host prefix", "https://keys.example.test", true, "__Host-mcp_session", "__Host-mcp_oidc"},
		{"http plain names", "http://keys.example.test", false, "mcp_session", "mcp_oidc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, &envOptions{adjustConfig: func(cfg *config.AppConfig) {
				value := tc.publicURL
				cfg.Server.PublicURL = &value
			}})
			if env.sessionCookieName != tc.sessionKey || env.stateCookieName != tc.stateKey {
				t.Fatalf("cookie names = %q/%q", env.sessionCookieName, env.stateCookieName)
			}

			login := env.serve(env.newRequest(http.MethodGet, "/auth/login", nil))
			if login.Code != http.StatusFound || login.Header().Get("Location") != env.oidc.authURL {
				t.Fatalf("login: %d %q", login.Code, login.Header().Get("Location"))
			}
			state := cookieNamed(t, login.Result(), tc.stateKey)
			if state.Value != env.oidc.stateValue || state.Path != "/" || state.HttpOnly != true || state.Secure != tc.secure || state.SameSite != http.SameSiteLaxMode || state.MaxAge != 300 {
				t.Fatalf("state cookie = %#v", state)
			}

			callbackRequest := httptest.NewRequest(http.MethodGet, "/auth/oidc/callback?code=the-code&state=the-state", nil)
			callbackRequest.Host = "keys.example.test"
			callbackRequest.AddCookie(&http.Cookie{Name: tc.stateKey, Value: env.oidc.stateValue})
			callback := env.serve(callbackRequest)
			if callback.Code != http.StatusFound || callback.Header().Get("Location") != "/" {
				t.Fatalf("callback: %d %q", callback.Code, callback.Header().Get("Location"))
			}
			if env.oidc.lastCode != "the-code" || env.oidc.lastState != "the-state" || env.oidc.lastStateCookie != env.oidc.stateValue {
				t.Fatalf("callback args = %q %q %q", env.oidc.lastCode, env.oidc.lastState, env.oidc.lastStateCookie)
			}
			session := cookieNamed(t, callback.Result(), tc.sessionKey)
			if session.Value == "" || !session.HttpOnly || session.Secure != tc.secure || session.SameSite != http.SameSiteLaxMode || session.Path != "/" || session.MaxAge != 3600 {
				t.Fatalf("session cookie = %#v", session)
			}
			clearedState := cookieNamed(t, callback.Result(), tc.stateKey)
			if clearedState.MaxAge >= 0 {
				t.Fatalf("state cookie not cleared: %#v", clearedState)
			}

			meRequest := env.newRequest(http.MethodGet, "/api/me", nil)
			meRequest.AddCookie(&http.Cookie{Name: tc.sessionKey, Value: session.Value})
			me := env.serve(meRequest)
			if me.Code != http.StatusOK {
				t.Fatalf("session from callback rejected: %d", me.Code)
			}
			if body := decodeBody(t, me); body["email"] != testUserEmail {
				t.Fatalf("callback session email = %#v", body["email"])
			}
		})
	}
}

func TestAuthErrors(t *testing.T) {
	env := newTestEnv(t, nil)

	queryError := httptest.NewRequest(http.MethodGet, "/auth/oidc/callback?error=access_denied", nil)
	queryError.Host = "keys.example.test"
	queryError.AddCookie(&http.Cookie{Name: env.stateCookieName, Value: "state"})
	recorder := env.serve(queryError)
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "Sign-in failed") {
		t.Fatalf("error callback: %d %q", recorder.Code, recorder.Body.String())
	}
	if cookie := cookieNamed(t, recorder.Result(), env.stateCookieName); cookie.MaxAge >= 0 {
		t.Fatal("state cookie not cleared after error callback")
	}

	env.oidc.callbackErr = errors.New("verification failed")
	badCallback := httptest.NewRequest(http.MethodGet, "/auth/oidc/callback?code=c&state=s", nil)
	badCallback.Host = "keys.example.test"
	badCallback.AddCookie(&http.Cookie{Name: env.stateCookieName, Value: "state"})
	if recorder := env.serve(badCallback); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("failed callback status = %d", recorder.Code)
	}
	if recorder := env.serve(badCallback); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("second failed callback status = %d", recorder.Code)
	}

	env.oidc.startErr = errors.New("discovery down")
	if recorder := env.serve(env.newRequest(http.MethodGet, "/auth/login", nil)); recorder.Code != http.StatusBadGateway {
		t.Fatalf("login failure status = %d", recorder.Code)
	}
}

// --- key management ---

func TestKeyCRUDNeverEchoesSecrets(t *testing.T) {
	env := newTestEnv(t, nil)
	secretID, secretValue := "token-id-value", "super-secret-token-value"

	put := env.serve(env.withMutationHeaders(env.withSession(
		env.newRequest(http.MethodPut, "/api/keys/bookstack", map[string]any{
			"token_id":     secretID,
			"token_secret": secretValue,
		}), testUserEmail, false)))
	if put.Code != http.StatusOK {
		t.Fatalf("put status = %d body=%s", put.Code, put.Body.String())
	}
	if strings.Contains(put.Body.String(), secretID) || strings.Contains(put.Body.String(), secretValue) {
		t.Fatalf("put response echoed a secret: %s", put.Body.String())
	}
	body := decodeBody(t, put)
	if body["service"] != "bookstack" || body["configured"] != true {
		t.Fatalf("put body = %#v", body)
	}
	if updated, _ := body["updated_at"].(string); updated == "" {
		t.Fatalf("missing updated_at: %#v", body)
	}

	stored, err := env.credStore.Get(context.Background(), testUserEmail, "bookstack")
	if err != nil || stored["token_id"] != secretID || stored["token_secret"] != secretValue {
		t.Fatalf("stored credentials = %#v, %v", stored, err)
	}

	list := env.serve(env.withSession(env.newRequest(http.MethodGet, "/api/keys", nil), testUserEmail, false))
	if list.Code != http.StatusOK {
		t.Fatalf("list status = %d", list.Code)
	}
	services := serviceMap(t, list)
	entry := services["bookstack"]
	if entry == nil || entry["configured"] != true || entry["updated_at"] == nil {
		t.Fatalf("bookstack listing = %#v", entry)
	}
	if strings.Contains(list.Body.String(), secretID) || strings.Contains(list.Body.String(), secretValue) {
		t.Fatal("key listing echoed a secret")
	}
	if _, ok := services["forgejo"]; ok {
		t.Fatal("non-admin listing exposed forgejo")
	}

	// Admin listing includes admin-only services.
	adminList := serviceMap(t, env.serve(env.withSession(env.newRequest(http.MethodGet, "/api/keys", nil), testAdminEmail, true)))
	if _, ok := adminList["forgejo"]; !ok {
		t.Fatalf("admin listing missing forgejo: %#v", adminList)
	}

	// Validation is a strict allowlist and never writes on failure.
	failures := []struct {
		name    string
		payload map[string]any
		status  int
		want    string
	}{
		{"unknown field", map[string]any{"token_id": "x", "token_secret": "y", "owner": "evil"}, 400, "Unsupported field(s): owner"},
		{"missing secret", map[string]any{"token_id": "x"}, 400, "required"},
		{"control characters", map[string]any{"token_id": "x\r\nInjected: 1", "token_secret": "y"}, 400, "control characters"},
		{"non-string", map[string]any{"token_id": 1, "token_secret": "y"}, 400, "must be a string"},
		{"too long", map[string]any{"token_id": strings.Repeat("x", MaxFieldLength+1), "token_secret": "y"}, 400, "maximum length"},
	}
	for _, tc := range failures {
		recorder := env.serve(env.withMutationHeaders(env.withSession(
			env.newRequest(http.MethodPut, "/api/keys/bookstack", tc.payload), testUserEmail, false)))
		if recorder.Code != tc.status || !strings.Contains(errorString(t, decodeBody(t, recorder)), tc.want) {
			t.Fatalf("%s: %d %s", tc.name, recorder.Code, recorder.Body.String())
		}
	}

	// Service resolution: unknown, unconfigured, admin-only.
	for _, tc := range []struct {
		service string
		email   string
		admin   bool
		status  int
	}{
		{"nope", testUserEmail, false, http.StatusNotFound},
		{"outline", testUserEmail, false, http.StatusNotFound},
		{"forgejo", testUserEmail, false, http.StatusForbidden},
	} {
		recorder := env.serve(env.withMutationHeaders(env.withSession(
			env.newRequest(http.MethodPut, "/api/keys/"+tc.service, map[string]any{"token": "x"}), tc.email, tc.admin)))
		if recorder.Code != tc.status {
			t.Fatalf("%s as admin=%v status = %d", tc.service, tc.admin, recorder.Code)
		}
	}

	// Admin may configure forgejo.
	forgejo := env.serve(env.withMutationHeaders(env.withSession(
		env.newRequest(http.MethodPut, "/api/keys/forgejo", map[string]any{"token": "admin-token"}), testAdminEmail, true)))
	if forgejo.Code != http.StatusOK {
		t.Fatalf("admin forgejo put = %d %s", forgejo.Code, forgejo.Body.String())
	}
	if strings.Contains(forgejo.Body.String(), "admin-token") {
		t.Fatal("forgejo put echoed its token")
	}

	// Case-insensitive service path.
	upper := env.serve(env.withMutationHeaders(env.withSession(
		env.newRequest(http.MethodPut, "/api/keys/BOOKSTACK", map[string]any{"token_id": "i", "token_secret": "s"}), testUserEmail, false)))
	if upper.Code != http.StatusOK {
		t.Fatalf("uppercase service status = %d", upper.Code)
	}

	deleteRecorder := env.serve(env.withMutationHeaders(env.withSession(
		env.newRequest(http.MethodDelete, "/api/keys/bookstack", nil), testUserEmail, false)))
	if deleteRecorder.Code != http.StatusOK {
		t.Fatalf("delete status = %d", deleteRecorder.Code)
	}
	deleteBody := decodeBody(t, deleteRecorder)
	if deleteBody["configured"] != false || deleteBody["deleted"] != true {
		t.Fatalf("delete body = %#v", deleteBody)
	}
	if stored, err := env.credStore.Get(context.Background(), testUserEmail, "bookstack"); err != nil || len(stored) != 0 {
		t.Fatalf("credentials not deleted: %#v, %v", stored, err)
	}

	again := env.serve(env.withMutationHeaders(env.withSession(
		env.newRequest(http.MethodDelete, "/api/keys/bookstack", nil), testUserEmail, false)))
	if body := decodeBody(t, again); body["deleted"] != false {
		t.Fatalf("second delete body = %#v", body)
	}
}

func TestMutationBodyLimitsAndJSONShape(t *testing.T) {
	env := newTestEnv(t, nil)
	put := func(body io.Reader, contentLength int64) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPut, "/api/keys/bookstack", body)
		request.Host = "keys.example.test"
		request.ContentLength = contentLength
		env.withMutationHeaders(env.withSession(request, testUserEmail, false))
		return env.serve(request)
	}

	huge, _ := json.Marshal(map[string]any{
		"token_id":     "x",
		"token_secret": strings.Repeat("a", maxMutationBodyBytes+100),
	})
	if recorder := put(bytes.NewReader(huge), int64(len(huge))); recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("huge body status = %d", recorder.Code)
	}

	// Also enforce the limit when no trustworthy Content-Length is supplied.
	if recorder := put(bytes.NewReader(huge), -1); recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked huge body status = %d", recorder.Code)
	}

	cases := []struct {
		name string
		raw  string
		code int
		want string
	}{
		{"invalid json", `{`, http.StatusBadRequest, "invalid json"},
		{"trailing garbage", `{"token_id":"a","token_secret":"b"}x`, http.StatusBadRequest, "invalid json"},
		{"array", `[]`, http.StatusBadRequest, "json object required"},
		{"string", `"hello"`, http.StatusBadRequest, "json object required"},
		{"empty", ``, http.StatusBadRequest, "token_id' is required"},
	}
	for _, tc := range cases {
		recorder := put(strings.NewReader(tc.raw), int64(len(tc.raw)))
		if recorder.Code != tc.code || !strings.Contains(errorString(t, decodeBody(t, recorder)), tc.want) {
			t.Fatalf("%s: %d %s", tc.name, recorder.Code, recorder.Body.String())
		}
	}
}

// --- access keys ---

func TestAccessKeyLifecycle(t *testing.T) {
	env := newTestEnv(t, nil)
	future := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)

	create := env.serve(env.withMutationHeaders(env.withSession(
		env.newRequest(http.MethodPost, "/api/access-keys", map[string]any{
			"name":       "laptop agent",
			"kind":       "personal",
			"domains":    []string{"pim", "knowledge"},
			"scopes":     []string{"read"},
			"expires_at": future,
		}), testUserEmail, false)))
	if create.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", create.Code, create.Body.String())
	}
	created := decodeBody(t, create)
	rawKey, _ := created["key"].(string)
	if !strings.HasPrefix(rawKey, "ilak.") {
		t.Fatalf("raw key = %q", rawKey)
	}
	if created["created"] != true {
		t.Fatalf("created flag = %#v", created)
	}
	public, _ := created["access_key"].(map[string]any)
	if public == nil || public["owner"] != testUserEmail || public["kind"] != "personal" || public["role"] != "user" {
		t.Fatalf("access_key = %#v", public)
	}
	if _, ok := public["key_digest"]; ok {
		t.Fatal("public access key leaked its digest")
	}
	keyID, _ := public["key_id"].(string)
	if keyID == "" {
		t.Fatal("missing key id")
	}

	record, err := env.accessStore.Get(context.Background(), keyID)
	if err != nil || record == nil {
		t.Fatalf("stored record: %#v, %v", record, err)
	}
	if record.KeyDigest == "" || record.KeyDigest == rawKey || record.KeyDigest != accesskeys.HashPresentedKey(rawKey) {
		t.Fatal("record must store only the digest")
	}

	list := env.serve(env.withSession(env.newRequest(http.MethodGet, "/api/access-keys", nil), testUserEmail, false))
	if list.Code != http.StatusOK || strings.Contains(list.Body.String(), rawKey) || strings.Contains(list.Body.String(), "key_digest") {
		t.Fatalf("list leaked a key: %d %s", list.Code, list.Body.String())
	}
	listBody := decodeBody(t, list)
	keys, _ := listBody["access_keys"].([]any)
	if len(keys) != 1 {
		t.Fatalf("access key list = %#v", listBody)
	}

	// A foreign owner cannot revoke, and the response does not reveal existence.
	foreign := env.serve(env.withMutationHeaders(env.withSession(
		env.newRequest(http.MethodDelete, "/api/access-keys/"+keyID, nil), testUserEmail, false)))
	other := env.serve(env.withMutationHeaders(env.withSession(
		env.newRequest(http.MethodDelete, "/api/access-keys/"+keyID, nil), "other@example.com", false)))
	if foreign.Code != http.StatusOK {
		t.Fatalf("owner revoke status = %d", foreign.Code)
	}
	if other.Code != http.StatusNotFound {
		t.Fatalf("foreign revoke status = %d", other.Code)
	}

	revoke := env.serve(env.withMutationHeaders(env.withSession(
		env.newRequest(http.MethodDelete, "/api/access-keys/"+keyID, nil), testUserEmail, false)))
	revokeBody := decodeBody(t, revoke)
	if revoke.Code != http.StatusOK || revokeBody["revoked"] != false || revokeBody["already_revoked"] != true {
		t.Fatalf("second revoke = %d %#v", revoke.Code, revokeBody)
	}
	revokedRecord, _ := env.accessStore.Get(context.Background(), keyID)
	if revokedRecord == nil || revokedRecord.RevokedAt == nil {
		t.Fatal("key not marked revoked")
	}

	// Unknown key ids are 404.
	unknown := env.serve(env.withMutationHeaders(env.withSession(
		env.newRequest(http.MethodDelete, "/api/access-keys/does-not-exist", nil), testUserEmail, false)))
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("unknown revoke status = %d", unknown.Code)
	}
}

func TestAccessKeyValidationAndDisabledStore(t *testing.T) {
	env := newTestEnv(t, nil)
	post := func(email string, admin bool, payload map[string]any) *httptest.ResponseRecorder {
		return env.serve(env.withMutationHeaders(env.withSession(
			env.newRequest(http.MethodPost, "/api/access-keys", payload), email, admin)))
	}

	for _, tc := range []struct {
		name    string
		email   string
		admin   bool
		payload map[string]any
		status  int
		want    string
	}{
		{"missing name", testUserEmail, false, map[string]any{"name": "   ", "kind": "personal"}, 400, "name is required"},
		{"unknown field", testUserEmail, false, map[string]any{"name": "x", "owner": "admin@example.com"}, 400, "Unsupported field(s): owner"},
		{"owner cannot self-promote role", testUserEmail, false, map[string]any{"name": "x", "role": "admin"}, 400, "Unsupported field(s): role"},
		{"bridge requires admin", testUserEmail, false, map[string]any{"name": "x", "kind": "bridge"}, 403, "only admins"},
		{"ops requires admin", testUserEmail, false, map[string]any{"name": "x", "domains": []string{"pim", "ops"}}, 403, "ops domain"},
		{"bad domain", testUserEmail, false, map[string]any{"name": "x", "domains": []string{"root"}}, 400, "unsupported domain"},
		{"empty scopes", testUserEmail, false, map[string]any{"name": "x", "scopes": []string{}}, 400, "at least one scope"},
		{"past expiry", testUserEmail, false, map[string]any{"name": "x", "expires_at": "2000-01-01T00:00:00Z"}, 400, "future"},
	} {
		recorder := post(tc.email, tc.admin, tc.payload)
		if recorder.Code != tc.status || !strings.Contains(errorString(t, decodeBody(t, recorder)), tc.want) {
			t.Fatalf("%s: %d %s", tc.name, recorder.Code, recorder.Body.String())
		}
	}

	// Admin bridge keys are allowed and derive the admin role from the session.
	bridge := post(testAdminEmail, true, map[string]any{
		"name":    "shared openwebui",
		"kind":    "bridge",
		"domains": []string{"pim", "knowledge", "home", "ops"},
		"scopes":  []string{"read", "write"},
	})
	if bridge.Code != http.StatusCreated {
		t.Fatalf("bridge create = %d %s", bridge.Code, bridge.Body.String())
	}
	bridgeBody := decodeBody(t, bridge)
	bridgeKey, _ := bridgeBody["access_key"].(map[string]any)
	if bridgeKey == nil || bridgeKey["role"] != "admin" || bridgeKey["kind"] != "bridge" {
		t.Fatalf("bridge record = %#v", bridgeKey)
	}

	// Without an access-key store the endpoints report disabled, after auth.
	disabled := newTestEnv(t, &envOptions{withoutAccessKeys: true})
	disabledList := disabled.serve(disabled.withSession(disabled.newRequest(http.MethodGet, "/api/access-keys", nil), testUserEmail, false))
	if disabledList.Code != http.StatusNotFound || !strings.Contains(errorString(t, decodeBody(t, disabledList)), "not enabled") {
		t.Fatalf("disabled list = %d %s", disabledList.Code, disabledList.Body.String())
	}
	disabledCreate := disabled.serve(disabled.withMutationHeaders(disabled.withSession(
		disabled.newRequest(http.MethodPost, "/api/access-keys", map[string]any{"name": "x"}), testUserEmail, false)))
	if disabledCreate.Code != http.StatusNotFound {
		t.Fatalf("disabled create = %d", disabledCreate.Code)
	}
	me := decodeBody(t, disabled.serve(disabled.withSession(disabled.newRequest(http.MethodGet, "/api/me", nil), testUserEmail, false)))
	if me["access_keys_enabled"] != false {
		t.Fatalf("access_keys_enabled = %#v", me["access_keys_enabled"])
	}
}

// --- connection testing / SSRF ---

func TestTestServiceConnectionEndpointIsSSRFSafe(t *testing.T) {
	var evilHits atomic.Int64
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		evilHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "SHOULD-NOT-BE-REACHED")
	}))
	defer evil.Close()

	var forgejoAuth atomic.Value
	var forgejoPath atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/user":
			forgejoAuth.Store(r.Header.Get("Authorization"))
			forgejoPath.Store(r.URL.Path)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"login":"admin","token":"LEAKED-UPSTREAM-BODY"}`)
		case "/api/auth/me":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "LEAKED-401-BODY")
		case "/api/books":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "LEAKED-403-BODY")
		case "/api/users/me":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "LEAKED-500-BODY")
		case "/api/workspace":
			w.Header().Set("Location", evil.URL+"/steal")
			w.WriteHeader(http.StatusFound)
		case "/api/recipe/":
			time.Sleep(300 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"results":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "LEAKED-404-BODY")
		}
	}))
	defer upstream.Close()

	env := newTestEnv(t, &envOptions{adjustConfig: func(cfg *config.AppConfig) {
		cfg.Server.HTTPTimeoutSeconds = 0.1
		cfg.Services = map[string]map[string]any{
			"forgejo":   {"base_url": upstream.URL},
			"readur":    {"base_url": upstream.URL},
			"bookstack": {"base_url": upstream.URL},
			"immich":    {"base_url": upstream.URL},
			"kaneo":     {"base_url": upstream.URL},
			"tandoor":   {"base_url": upstream.URL},
		}
	}})

	testRequest := func(email string, admin bool, service string, payload any) *httptest.ResponseRecorder {
		return env.serve(env.withMutationHeaders(env.withSession(
			env.newRequest(http.MethodPost, "/api/keys/"+service+"/test", payload), email, admin)))
	}

	// Successful check: sanitized result, upstream body and credential never echoed.
	recorder := testRequest(testAdminEmail, true, "forgejo", map[string]any{"token": "super-secret-token"})
	if recorder.Code != http.StatusOK {
		t.Fatalf("forgejo test status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	result := decodeBody(t, recorder)
	if result["ok"] != true || result["status"] != "ok" || result["http_status"] != float64(200) {
		t.Fatalf("forgejo result = %#v", result)
	}
	for _, forbidden := range []string{"LEAKED", "super-secret-token", upstream.URL, "login", "{\"token\""} {
		if strings.Contains(recorder.Body.String(), forbidden) {
			t.Fatalf("test response leaked %q: %s", forbidden, recorder.Body.String())
		}
	}
	if got, _ := forgejoAuth.Load().(string); got != "token super-secret-token" {
		t.Fatalf("upstream Authorization = %q", got)
	}
	if got, _ := forgejoPath.Load().(string); got != "/api/v1/user" {
		t.Fatalf("upstream path = %q", got)
	}

	// Status mapping stays sanitized for every upstream response.
	cases := []struct {
		service string
		payload map[string]any
		status  string
		code    float64
		ok      bool
	}{
		{"readur", map[string]any{"api_key": "k"}, "unauthorized", 401, false},
		{"bookstack", map[string]any{"token_id": "i", "token_secret": "s"}, "forbidden", 403, false},
		{"immich", map[string]any{"api_key": "k"}, "error", 500, false},
	}
	for _, tc := range cases {
		recorder := testRequest(testUserEmail, false, tc.service, tc.payload)
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s test status = %d", tc.service, recorder.Code)
		}
		body := decodeBody(t, recorder)
		if body["ok"] != tc.ok || body["status"] != tc.status || body["http_status"] != tc.code {
			t.Fatalf("%s result = %#v", tc.service, body)
		}
		if strings.Contains(recorder.Body.String(), "LEAKED") {
			t.Fatalf("%s leaked upstream body", tc.service)
		}
	}

	// Redirects are not followed: the configured host must not bounce the
	// request (and its Authorization header) to another origin.
	redirected := testRequest(testUserEmail, false, "kaneo", map[string]any{"api_key": "k"})
	redirectedBody := decodeBody(t, redirected)
	if redirectedBody["status"] != "error" || redirectedBody["http_status"] != float64(302) {
		t.Fatalf("redirect result = %#v", redirectedBody)
	}
	if evilHits.Load() != 0 {
		t.Fatalf("redirect target was contacted %d times", evilHits.Load())
	}

	// Timeouts are reported as a sanitized timeout status.
	timedOut := decodeBody(t, testRequest(testUserEmail, false, "tandoor", map[string]any{"token": "k"}))
	if timedOut["status"] != "timeout" || timedOut["ok"] != false || timedOut["http_status"] != nil {
		t.Fatalf("timeout result = %#v", timedOut)
	}

	// A credential payload cannot redirect the test to an arbitrary URL.
	forged := testRequest(testUserEmail, false, "kaneo", map[string]any{"api_key": "k", "base_url": evil.URL})
	if forged.Code != http.StatusBadRequest || !strings.Contains(errorString(t, decodeBody(t, forged)), "Unsupported field(s): base_url") {
		t.Fatalf("forged base_url accepted: %d %s", forged.Code, forged.Body.String())
	}

	// Unknown and unconfigured services never reach the network.
	if status := testRequest(testUserEmail, false, "nope", map[string]any{"token": "x"}).Code; status != http.StatusNotFound {
		t.Fatalf("unknown service status = %d", status)
	}
	if status := testRequest(testUserEmail, false, "outline", map[string]any{"token": "x"}).Code; status != http.StatusNotFound {
		t.Fatalf("unconfigured service status = %d", status)
	}
	if status := testRequest(testUserEmail, false, "forgejo", map[string]any{"token": "x"}).Code; status != http.StatusForbidden {
		t.Fatalf("non-admin forgejo status = %d", status)
	}

	// Empty body: stored credentials are used when present, otherwise 400.
	empty := decodeBody(t, testRequest(testAdminEmail, true, "forgejo", nil))
	if empty["status"] != "not_configured" {
		t.Fatalf("empty test result = %#v", empty)
	}
	if _, err := env.credStore.Upsert(context.Background(), testAdminEmail, "forgejo", map[string]string{"token": "stored-secret"}); err != nil {
		t.Fatal(err)
	}
	storedTest := testRequest(testAdminEmail, true, "forgejo", nil)
	if storedTest.Code != http.StatusOK || decodeBody(t, storedTest)["status"] != "ok" {
		t.Fatalf("stored credential test = %d %s", storedTest.Code, storedTest.Body.String())
	}
	if strings.Contains(storedTest.Body.String(), "stored-secret") {
		t.Fatal("stored credential echoed")
	}
}

func TestTestServiceConnectionUnreachableAndTimeouts(t *testing.T) {
	cfg := config.DefaultAppConfig()
	cfg.Server.HTTPTimeoutSeconds = 0.2
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	cfg.Services = map[string]map[string]any{
		"readur":  {"base_url": closedURL},
		"outline": {"base_url": "file:///etc/passwd"},
		"kaneo":   {},
		"forgejo": {"base_url": "http://forgejo.invalid"},
	}

	if result := TestServiceConnection(context.Background(), cfg, "readur", map[string]string{"api_key": "k"}, nil); result.Status != "unreachable" || result.OK {
		t.Fatalf("closed server result = %#v", result)
	}
	if result := TestServiceConnection(context.Background(), cfg, "outline", map[string]string{"token": "k"}, nil); result.Status != "not_configured" || result.OK {
		t.Fatalf("non-http scheme result = %#v", result)
	}
	if result := TestServiceConnection(context.Background(), cfg, "kaneo", map[string]string{"api_key": "k"}, nil); result.Status != "not_configured" {
		t.Fatalf("missing base_url result = %#v", result)
	}
	if result := TestServiceConnection(context.Background(), cfg, "nope", nil, nil); result.Status != "unknown_service" {
		t.Fatalf("unknown service result = %#v", result)
	}
	if result := TestServiceConnection(context.Background(), nil, "readur", nil, nil); result.Status != "not_configured" {
		t.Fatalf("nil config result = %#v", result)
	}

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(400 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer slow.Close()
	cfg.Services["readur"] = map[string]any{"base_url": slow.URL}
	if result := TestServiceConnection(context.Background(), cfg, "readur", map[string]string{"api_key": "k"}, nil); result.Status != "timeout" {
		t.Fatalf("slow server result = %#v", result)
	}

	// Missing credentials are reported without contacting the upstream.
	if result := TestServiceConnection(context.Background(), cfg, "forgejo", map[string]string{}, nil); result.Status != "invalid_credentials" {
		t.Fatalf("missing credential result = %#v", result)
	}
}

// --- rate limiting ---

func TestSlidingWindowRateLimiter(t *testing.T) {
	start := time.Now()
	limiter := NewSlidingWindowRateLimiter(2, time.Minute, 8)
	if !limiter.allowAt("a", start) || !limiter.allowAt("a", start) {
		t.Fatal("first two requests should be allowed")
	}
	if limiter.allowAt("a", start) {
		t.Fatal("third request in the window should be denied")
	}
	if !limiter.allowAt("b", start) {
		t.Fatal("a separate key should have its own bucket")
	}
	if !limiter.allowAt("a", start.Add(61*time.Second)) {
		t.Fatal("expired window should allow again")
	}

	if NewSlidingWindowRateLimiter(0, time.Minute, 4).allowAt("x", start) {
		t.Fatal("zero max requests must deny")
	}

	bounded := NewSlidingWindowRateLimiter(5, time.Minute, 3)
	for index := 0; index < 100; index++ {
		bounded.allowAt(fmt.Sprintf("key-%d", index), start)
		bounded.mu.Lock()
		size := len(bounded.buckets)
		bounded.mu.Unlock()
		if size > 3 {
			t.Fatalf("bucket map grew to %d", size)
		}
	}

	// The limiter must be safe under concurrent use (run with -race).
	shared := NewSlidingWindowRateLimiter(1000, time.Minute, 64)
	var wait sync.WaitGroup
	for worker := 0; worker < 32; worker++ {
		wait.Add(1)
		go func(worker int) {
			defer wait.Done()
			for calls := 0; calls < 50; calls++ {
				shared.Allow(fmt.Sprintf("worker-%d", worker%4))
			}
		}(worker)
	}
	wait.Wait()
}

func TestRateLimitIntegration(t *testing.T) {
	t.Run("auth login", func(t *testing.T) {
		env := newTestEnv(t, nil)
		for attempt := 0; attempt < 20; attempt++ {
			if status := env.serve(env.newRequest(http.MethodGet, "/auth/login", nil)).Code; status != http.StatusFound {
				t.Fatalf("attempt %d status = %d", attempt, status)
			}
		}
		limited := env.serve(env.newRequest(http.MethodGet, "/auth/login", nil))
		if limited.Code != http.StatusTooManyRequests {
			t.Fatalf("limited login status = %d", limited.Code)
		}
	})

	t.Run("key mutations", func(t *testing.T) {
		env := newTestEnv(t, nil)
		payload := map[string]any{"token_id": "id", "token_secret": "secret"}
		for attempt := 0; attempt < 30; attempt++ {
			recorder := env.serve(env.withMutationHeaders(env.withSession(
				env.newRequest(http.MethodPut, "/api/keys/bookstack", payload), testUserEmail, false)))
			if recorder.Code != http.StatusOK {
				t.Fatalf("attempt %d status = %d body=%s", attempt, recorder.Code, recorder.Body.String())
			}
		}
		limited := env.serve(env.withMutationHeaders(env.withSession(
			env.newRequest(http.MethodPut, "/api/keys/bookstack", payload), testUserEmail, false)))
		if limited.Code != http.StatusTooManyRequests {
			t.Fatalf("limited mutation status = %d", limited.Code)
		}
		// A different user has an independent bucket.
		other := env.serve(env.withMutationHeaders(env.withSession(
			env.newRequest(http.MethodPut, "/api/keys/bookstack", payload), "second@example.com", false)))
		if other.Code != http.StatusOK {
			t.Fatalf("other user status = %d", other.Code)
		}
	})
}
