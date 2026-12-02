package health

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ilnmors/ilnmors-mcp/internal/accesskeys"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/mcpproto"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func caller() context.Context {
	return mcpproto.WithUser(context.Background(), mcpproto.RequestUser{Email: " Owner@Example.COM ", Role: "admin"})
}
func configured(base string) *config.AppConfig {
	cfg := config.DefaultAppConfig()
	cfg.Users["owner@example.com"] = map[string]map[string]any{}
	for _, spec := range services {
		cfg.Services[spec.name] = map[string]any{"base_url": base}
		creds := map[string]any{}
		for _, field := range spec.required {
			creds[field] = "secret-" + field
		}
		cfg.Users["owner@example.com"][spec.name] = creds
	}
	return cfg
}

func TestServiceRequests(t *testing.T) {
	cases := []struct{ name, method, path, header, value string }{
		{"oxicloud", "PROPFIND", "/prefix/webdav/", "Depth", "0"},
		{"kaneo", "GET", "/prefix/api/workspace", "x-api-key", "secret-api_key"},
		{"outline", "POST", "/prefix/api/auth.info", "Authorization", "Bearer secret-token"},
		{"readur", "GET", "/prefix/api/auth/me", "Authorization", "Bearer secret-api_key"},
		{"bookstack", "GET", "/prefix/api/books?count=1", "Authorization", "Token secret-token_id:secret-token_secret"},
		{"linkding", "GET", "/prefix/api/bookmarks/?limit=1", "Authorization", "Token secret-token"},
		{"immich", "GET", "/prefix/api/users/me", "x-api-key", "secret-api_key"},
		{"sure", "POST", "/prefix/mcp", "Authorization", "Bearer secret-token"},
		{"tandoor", "GET", "/prefix/api/recipe/?page_size=1", "Authorization", "Bearer secret-token"},
		{"mastodon", "GET", "/prefix/api/v1/accounts/verify_credentials", "Authorization", "Bearer secret-token"},
		{"forgejo", "GET", "/prefix/api/v1/user", "Authorization", "token secret-token"},
		{"prometheus", "GET", "/prefix/-/ready", "Authorization", ""},
		{"loki", "GET", "/prefix/ready", "X-Scope-OrgID", "tenant-a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != tc.method || r.URL.RequestURI() != tc.path {
					t.Errorf("request %s %s", r.Method, r.URL.RequestURI())
				}
				if got := r.Header.Get(tc.header); got != tc.value {
					t.Errorf("header %q", got)
				}
				if tc.name == "oxicloud" {
					user, pass, ok := r.BasicAuth()
					if !ok || user != "secret-username" || pass != "secret-app_password" {
						t.Error("wrong DAV credentials")
					}
				}
				if tc.name == "sure" {
					var payload map[string]any
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload["method"] != "tools/call" {
						t.Error("bad Sure request")
					}
					io.WriteString(w, `{"result":{"content":[],"isError":false}}`)
				} else {
					io.WriteString(w, "private response body")
				}
			}))
			defer srv.Close()
			cfg := configured(srv.URL + "/prefix")
			cfg.Services["loki"]["tenant"] = "tenant-a"
			result := CheckService(caller(), cfg, tc.name)
			if !result.OK || result.Status != "ok" || result.HTTPStatus == nil || *result.HTTPStatus != 200 || result.LatencyMS < 0 {
				t.Fatalf("%+v", result)
			}
			encoded, _ := json.Marshal(result)
			for _, secret := range []string{"private response", "secret-", srv.URL} {
				if strings.Contains(string(encoded), secret) {
					t.Fatal("leaked private material")
				}
			}
		})
	}
}

func TestServiceStatusAndRedirect(t *testing.T) {
	var redirected atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected.Add(1) }))
	defer target.Close()
	for _, code := range []int{204, 302, 401, 403, 429, 500} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", target.URL)
				w.WriteHeader(code)
				io.WriteString(w, "password=private")
			}))
			defer srv.Close()
			cfg := configured(srv.URL)
			got := CheckService(caller(), cfg, "outline")
			want := "error"
			if code == 204 {
				want = "ok"
			}
			if code == 401 {
				want = "unauthorized"
			}
			if code == 403 {
				want = "forbidden"
			}
			if got.Status != want || got.HTTPStatus == nil || *got.HTTPStatus != code {
				t.Fatalf("%+v", got)
			}
		})
	}
	if redirected.Load() != 0 {
		t.Fatal("followed redirect with credentials")
	}
}

func TestAuthorizationAndMissingCredentials(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) { calls.Add(1); return nil, errors.New("must not run") })}
	cfg := configured("https://internal.example")
	cases := []struct {
		user          mcpproto.RequestUser
		service, want string
	}{
		{mcpproto.RequestUser{Email: "owner@example.com", Domains: mcpproto.NewStringSet("home")}, "outline", "forbidden"},
		{mcpproto.RequestUser{Email: "owner@example.com", Scopes: mcpproto.NewStringSet()}, "outline", "forbidden"},
		{mcpproto.RequestUser{Email: "owner@example.com", Role: "user"}, "forgejo", "forbidden"},
		{mcpproto.RequestUser{Email: "someone@example.com"}, "outline", "missing_credentials"},
		{mcpproto.RequestUser{}, "outline", "missing_credentials"},
		{mcpproto.RequestUser{Email: "owner@example.com"}, "unknown", "unknown_service"},
	}
	for _, tc := range cases {
		got := CheckService(mcpproto.WithUser(context.Background(), tc.user), cfg, tc.service, client)
		if got.Status != tc.want {
			t.Errorf("%s: %+v", tc.service, got)
		}
	}
	delete(cfg.Services, "outline")
	if got := CheckService(caller(), cfg, "outline", client); got.Status != "not_configured" {
		t.Fatal(got)
	}
	if calls.Load() != 0 {
		t.Fatal("unauthorized/missing configuration made a request")
	}
}

func TestTimeoutErrorRedactionAndCancellation(t *testing.T) {
	cfg := configured("https://internal.example")
	cfg.Server.HTTPTimeoutSeconds = .005
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, fmt.Errorf("private credential secret-token: %w", r.Context().Err())
	})}
	got := CheckService(caller(), cfg, "outline", client)
	if got.Status != "timeout" || got.HTTPStatus != nil {
		t.Fatal(got)
	}
	client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("https://user:password@internal.example?token=private")
	})
	got = CheckService(caller(), cfg, "outline", client)
	b, _ := json.Marshal(got)
	if got.Status != "unreachable" || strings.Contains(string(b), "private") || strings.Contains(string(b), "internal.example") {
		t.Fatal(string(b))
	}
	ctx, cancel := context.WithCancel(caller())
	cancel()
	got = CheckService(ctx, cfg, "outline", client)
	if got.Status != "unreachable" {
		t.Fatal(got)
	}
}

type unreadBody struct{ read, closed bool }

func (b *unreadBody) Read([]byte) (int, error) {
	b.read = true
	return 0, errors.New("body must not be read")
}
func (b *unreadBody) Close() error { b.closed = true; return nil }

func TestBodyNotReadAndClosed(t *testing.T) {
	body := &unreadBody{}
	client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: body}, nil
	})}
	got := CheckService(caller(), configured("https://internal.example"), "outline", client)
	if !got.OK || body.read || !body.closed {
		t.Fatalf("result=%+v body=%+v", got, body)
	}
}

func TestDomainFilteringConcurrencyAndOrder(t *testing.T) {
	var active, peak atomic.Int32
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		n := active.Add(1)
		defer active.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"result":{"content":[]}}`))}, nil
	})}
	cfg := configured("https://internal.example")
	report, err := CheckDomain(caller(), cfg, "", client)
	if err != nil || report.Count != len(services) || report.Healthy != len(services) {
		t.Fatalf("%+v %v", report, err)
	}
	if peak.Load() > 4 || peak.Load() < 2 {
		t.Fatalf("peak concurrency %d", peak.Load())
	}
	for i, spec := range services {
		if report.Services[i].Service != spec.name {
			t.Fatal("unstable catalog order")
		}
	}
	ctx := mcpproto.WithUser(context.Background(), mcpproto.RequestUser{Email: "owner@example.com", Domains: mcpproto.NewStringSet("knowledge"), Scopes: mcpproto.NewStringSet("read")})
	report, err = CheckDomain(ctx, cfg, "", client)
	if err != nil || report.Count != 5 {
		t.Fatalf("%+v %v", report, err)
	}
	for _, domain := range []string{"ops", "home", "invalid"} {
		if _, err = CheckDomain(ctx, cfg, domain, client); err == nil {
			t.Errorf("allowed domain %s", domain)
		}
	}
	ctx = mcpproto.WithUser(context.Background(), mcpproto.RequestUser{Email: "owner@example.com", Scopes: mcpproto.NewStringSet()})
	if _, err = CheckDomain(ctx, cfg, "", client); !errors.Is(err, mcpproto.ErrPermissionDenied) {
		t.Fatal(err)
	}
	if _, err = CheckDomain(context.Background(), cfg, "", client); !errors.Is(err, mcpproto.ErrPermissionDenied) {
		t.Fatal(err)
	}
}

type credentialStore struct {
	email, service string
	values         map[string]string
	err            error
}

func (*credentialStore) IsDynamic() bool { return true }
func (s *credentialStore) Get(ctx context.Context, email, service string) (map[string]string, error) {
	s.email = email
	s.service = service
	return s.values, s.err
}

func TestDynamicCredentialsIsolationAndFallback(t *testing.T) {
	cfg := configured("https://internal.example")
	store := &credentialStore{values: map[string]string{"token": "dynamic-owner-token"}}
	cfg.CredentialStore = store
	var auth string
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		auth = r.Header.Get("Authorization")
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	got := CheckService(caller(), cfg, "outline", client)
	if !got.OK || auth != "Bearer dynamic-owner-token" || store.email != "owner@example.com" || store.service != "outline" {
		t.Fatalf("%+v %+v %s", got, store, auth)
	}
	store.values = nil
	got = CheckService(caller(), cfg, "outline", client)
	if !got.OK || auth != "Bearer secret-token" {
		t.Fatalf("%+v %s", got, auth)
	}
	store.values = map[string]string{}
	got = CheckService(caller(), cfg, "outline", client)
	if got.Status != "missing_credentials" {
		t.Fatal(got)
	}
	store.err = errors.New("password=private")
	got = CheckService(caller(), cfg, "outline", client)
	if got.Status != "unreachable" {
		t.Fatal(got)
	}
}

func TestSureToolFailureAndREST(t *testing.T) {
	for _, body := range []string{`{"error":{"message":"private"}}`, `{"result":{"isError":true}}`, `not json`, `{}`} {
		client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		if got := CheckService(caller(), configured("https://internal.example"), "sure", client); got.OK || got.Status != "error" {
			t.Fatal(got)
		}
	}
	cfg := configured("https://internal.example")
	cfg.Services["sure"]["mode"] = " REST "
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.RequestURI() != "/api/v1/accounts?page=1&per_page=1" || r.Header.Get("X-Api-Key") != "secret-token" {
			t.Error(r)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("private"))}, nil
	})}
	if got := CheckService(caller(), cfg, "sure", client); !got.OK {
		t.Fatal(got)
	}
}

type deadlineBody struct {
	ctx    context.Context
	closed bool
}

func (b *deadlineBody) Read([]byte) (int, error) { <-b.ctx.Done(); return 0, b.ctx.Err() }
func (b *deadlineBody) Close() error             { b.closed = true; return nil }
func TestSureBodyReadTimeout(t *testing.T) {
	cfg := configured("https://internal.example")
	cfg.Server.HTTPTimeoutSeconds = .005
	var body *deadlineBody
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		body = &deadlineBody{ctx: r.Context()}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: body}, nil
	})}
	got := CheckService(caller(), cfg, "sure", client)
	if got.OK || got.Status != "timeout" || got.HTTPStatus != nil || !body.closed {
		t.Fatal(got)
	}
}

func TestHealthToolUsesTransportCaller(t *testing.T) {
	cfg := configured("https://internal.example")
	checker := NewChecker(cfg, &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") == "" && r.Header.Get("x-api-key") == "" {
			t.Error("expected caller credentials")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("private"))}, nil
	})})
	keys := accesskeys.NewMemoryAccessKeyStore()
	key, err := accesskeys.ImportExistingKey("health-personal-key", accesskeys.ImportOptions{Kind: "personal", Owner: "owner@example.com", Role: "user", Domains: []string{"knowledge"}, Scopes: []string{"read"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := keys.Create(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	server := mcpproto.NewServer(mcpproto.Options{Config: cfg, AccessKeyStore: keys})
	err = server.RegisterTool("knowledge", mcpproto.Tool{Name: "mcp_health_check", Annotations: &mcpproto.ToolAnnotations{ReadOnlyHint: true}, Handler: func(ctx context.Context, _ map[string]any) (any, error) { return checker.CheckDomain(ctx, "") }})
	if err != nil {
		t.Fatal(err)
	}
	q := httptest.NewRequest("POST", "/mcp/knowledge/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"mcp_health_check"}}`))
	q.Header.Set("Content-Type", "application/json")
	q.Header.Set("Accept", "application/json, text/event-stream")
	q.Header.Set("Authorization", "Bearer health-personal-key")
	w := httptest.NewRecorder()
	server.ServeHTTP(w, q)
	var root struct {
		Result mcpproto.CallToolResult `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &root); err != nil {
		t.Fatal(err)
	}
	var report Report
	if len(root.Result.Content) != 1 {
		t.Fatal(w.Body.String())
	}
	if err := json.Unmarshal([]byte(root.Result.Content[0].Text), &report); err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || root.Result.IsError || report.Count != 5 || report.Healthy != 5 || strings.Contains(w.Body.String(), "private") {
		t.Fatal(w.Code, w.Body.String())
	}
}
