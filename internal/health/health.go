// Package health performs bounded, credential-isolated service connectivity checks.
package health

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/mcpproto"
)

// Result deliberately contains neither URLs, exception text nor response bodies.
type Result struct {
	Service    string  `json:"service"`
	OK         bool    `json:"ok"`
	Status     string  `json:"status"`
	HTTPStatus *int    `json:"http_status"`
	LatencyMS  float64 `json:"latency_ms"`
}

type Report struct {
	Count    int      `json:"count"`
	Healthy  int      `json:"healthy"`
	Services []Result `json:"services"`
}

type serviceSpec struct {
	name, domain string
	required     []string
}

var services = []serviceSpec{
	{"oxicloud", "pim", []string{"username", "app_password"}},
	{"kaneo", "pim", []string{"api_key"}},
	{"outline", "knowledge", []string{"token"}},
	{"readur", "knowledge", []string{"api_key"}},
	{"bookstack", "knowledge", []string{"token_id", "token_secret"}},
	{"linkding", "knowledge", []string{"token"}},
	{"immich", "knowledge", []string{"api_key"}},
	{"sure", "home", []string{"token"}},
	{"tandoor", "home", []string{"token"}},
	{"mastodon", "home", []string{"token"}},
	{"forgejo", "ops", []string{"token"}},
	{"prometheus", "ops", nil},
	{"loki", "ops", nil},
}

// Checker is immutable after construction and safe for concurrent calls.
type Checker struct {
	cfg      *config.AppConfig
	client   *http.Client
	timeout  time.Duration
	setupErr error
}

// NewChecker preserves the supplied transport but always disables redirects.
// Credentials therefore never follow an upstream Location header.
func NewChecker(cfg *config.AppConfig, client *http.Client) *Checker {
	if cfg == nil {
		cfg = config.DefaultAppConfig()
	}
	timeout := time.Duration(cfg.Server.HTTPTimeoutSeconds * float64(time.Second))
	if timeout <= 0 || timeout > 10*time.Second {
		timeout = 10 * time.Second
	}
	c := &Checker{cfg: cfg, timeout: timeout}
	if client != nil {
		clone := *client
		c.client = &clone
	} else {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		if cfg.Server.CABundle != nil && *cfg.Server.CABundle != "" {
			pem, err := os.ReadFile(*cfg.Server.CABundle)
			if err == nil {
				pool, poolErr := x509.SystemCertPool()
				if poolErr != nil {
					pool = x509.NewCertPool()
				}
				if !pool.AppendCertsFromPEM(pem) {
					c.setupErr = errors.New("invalid CA bundle")
				}
				transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
			} else if !os.IsNotExist(err) {
				c.setupErr = err
			}
		}
		c.client = &http.Client{Transport: transport}
	}
	c.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

func CheckService(ctx context.Context, cfg *config.AppConfig, service string, client ...*http.Client) Result {
	var cl *http.Client
	if len(client) > 0 {
		cl = client[0]
	}
	return NewChecker(cfg, cl).CheckService(ctx, service)
}

func CheckDomain(ctx context.Context, cfg *config.AppConfig, domain string, client ...*http.Client) (Report, error) {
	var cl *http.Client
	if len(client) > 0 {
		cl = client[0]
	}
	return NewChecker(cfg, cl).CheckDomain(ctx, domain)
}

func allowed(user mcpproto.RequestUser, domain string) bool {
	return user.HasDomain(domain) && (user.HasScope("read") || user.HasScope("write")) && (domain != "ops" || user.IsAdmin())
}

func specFor(name string) (serviceSpec, bool) {
	for _, spec := range services {
		if spec.name == name {
			return spec, true
		}
	}
	return serviceSpec{}, false
}

// CheckService checks only the current caller's credentials. Authorization is
// checked before configuration or credential lookup and before any network I/O.
func (c *Checker) CheckService(ctx context.Context, name string) (result Result) {
	start := time.Now()
	result = Result{Service: name, Status: "unknown_service"}
	defer func() { result.LatencyMS = math.Round(float64(time.Since(start))/float64(time.Millisecond)*10) / 10 }()
	spec, ok := specFor(name)
	if !ok {
		return
	}
	user := mcpproto.FromContext(ctx)
	if !allowed(user, spec.domain) {
		result.Status = "forbidden"
		return
	}
	if user.NormalizedEmail() == "" {
		result.Status = "missing_credentials"
		return
	}
	scfg := c.cfg.ServiceCfg(name)
	base, _ := scfg["base_url"].(string)
	if base == "" {
		result.Status = "not_configured"
		return
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	creds := map[string]string{}
	if len(spec.required) > 0 {
		stored := c.cfg.UserServiceCfg(user.NormalizedEmail(), name)
		if dynamic, ok := c.cfg.CredentialStore.(interface {
			Get(context.Context, string, string) (map[string]string, error)
		}); ok {
			values, err := dynamic.Get(ctx, user.NormalizedEmail(), name)
			if err != nil {
				result.Status = statusForError(ctx, err)
				return
			}
			if values != nil {
				stored = map[string]any{}
				for k, v := range values {
					stored[k] = v
				}
			}
		}
		for _, key := range spec.required {
			value := config.ResolveSecret(stored, key)
			if value == nil {
				result.Status = "missing_credentials"
				return
			}
			creds[key] = *value
		}
	}
	if c.setupErr != nil {
		result.Status = "unreachable"
		return
	}
	req, err := requestFor(ctx, base, name, scfg, creds)
	if err != nil {
		result.Status = "unreachable"
		return
	}
	resp, err := c.client.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		result.Status = statusForError(ctx, err)
		return
	}
	defer resp.Body.Close()
	code := resp.StatusCode
	result.HTTPStatus = &code
	result.Status = "error"
	if code >= 200 && code < 300 {
		result.OK = true
		result.Status = "ok"
		// Sure's MCP endpoint can return a tool-level failure with HTTP 200.
		// Decode a bounded envelope internally; never include its contents.
		if name == "sure" && !strings.EqualFold(strings.TrimSpace(stringSetting(scfg, "mode", "mcp")), "rest") {
			var envelope struct {
				Error  json.RawMessage `json:"error"`
				Result *struct {
					IsError bool              `json:"isError"`
					Content []json.RawMessage `json:"content"`
				} `json:"result"`
			}
			err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&envelope)
			if err != nil || (len(envelope.Error) > 0 && string(envelope.Error) != "null") || envelope.Result == nil || envelope.Result.IsError {
				result.OK = false
				result.Status = "error"
				if err != nil && statusForError(ctx, err) == "timeout" {
					result.Status = "timeout"
					result.HTTPStatus = nil
				}
			}
		}
	} else if code == 401 {
		result.Status = "unauthorized"
	} else if code == 403 {
		result.Status = "forbidden"
	}
	return
}

func statusForError(ctx context.Context, err error) string {
	var timeout interface{ Timeout() bool }
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		return "timeout"
	}
	return "unreachable"
}

// CheckDomain checks a domain, or all caller-visible domains when domain is
// empty. At most four requests run at once, and results retain catalog order.
func (c *Checker) CheckDomain(ctx context.Context, domain string) (Report, error) {
	user := mcpproto.FromContext(ctx)
	report := Report{Services: []Result{}}
	if !user.HasScope("read") && !user.HasScope("write") {
		return report, &mcpproto.PermissionDeniedError{Detail: "Read scope required."}
	}
	if domain != "" {
		if !mcpproto.FullDomains().Has(domain) {
			return report, fmt.Errorf("unknown domain")
		}
		if !allowed(user, domain) {
			return report, &mcpproto.PermissionDeniedError{Detail: "Domain access denied."}
		}
	}
	if _, err := mcpproto.RequireUserEmail(ctx, c.cfg.Server.RequireUserHeader); err != nil {
		return report, err
	}
	var names []string
	for _, spec := range services {
		if (domain == "" || domain == spec.domain) && allowed(user, spec.domain) {
			if base, _ := c.cfg.ServiceCfg(spec.name)["base_url"].(string); base != "" {
				names = append(names, spec.name)
			}
		}
	}
	report.Services = make([]Result, len(names))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				report.Services[i] = Result{Service: name, Status: statusForError(ctx, ctx.Err())}
				return
			}
			report.Services[i] = c.CheckService(ctx, name)
		}(i, name)
	}
	wg.Wait()
	report.Count = len(report.Services)
	for _, r := range report.Services {
		if r.OK {
			report.Healthy++
		}
	}
	return report, nil
}

func stringSetting(m map[string]any, key, fallback string) string {
	if value, ok := m[key].(string); ok {
		return value
	}
	return fallback
}

func requestFor(ctx context.Context, base, name string, scfg map[string]any, creds map[string]string) (*http.Request, error) {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, errors.New("invalid configured URL")
	}
	method, path := http.MethodGet, ""
	headers := http.Header{}
	var body io.Reader
	bearer := func(key string) { headers.Set("Authorization", "Bearer "+creds[key]) }
	switch name {
	case "oxicloud":
		method = "PROPFIND"
		path = strings.TrimRight(stringSetting(scfg, "webdav_path", "/webdav"), "/") + "/"
		headers.Set("Depth", "0")
	case "kaneo":
		path = "/api/workspace"
		bearer("api_key")
		headers.Set("x-api-key", creds["api_key"])
	case "outline":
		method = http.MethodPost
		path = "/api/auth.info"
		bearer("token")
		headers.Set("Content-Type", "application/json")
		body = strings.NewReader("{}")
	case "readur":
		path = "/api/auth/me"
		bearer("api_key")
	case "bookstack":
		path = "/api/books?count=1"
		headers.Set("Authorization", "Token "+creds["token_id"]+":"+creds["token_secret"])
	case "linkding":
		path = "/api/bookmarks/?limit=1"
		headers.Set("Authorization", "Token "+creds["token"])
	case "immich":
		path = "/api/users/me"
		headers.Set("x-api-key", creds["api_key"])
		headers.Set("Accept", "application/json")
	case "sure":
		if strings.EqualFold(strings.TrimSpace(stringSetting(scfg, "mode", "mcp")), "rest") {
			path = "/api/v1/accounts?page=1&per_page=1"
			headers.Set("X-Api-Key", creds["token"])
			headers.Set("Accept", "application/json")
		} else {
			method = http.MethodPost
			path = "/mcp"
			bearer("token")
			headers.Set("Content-Type", "application/json")
			headers.Set("Accept", "application/json, text/event-stream")
			body = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_accounts","arguments":{"page":1,"page_size":1}}}`)
		}
	case "tandoor":
		path = "/api/recipe/?page_size=1"
		bearer("token")
		headers.Set("Accept", "application/json")
	case "mastodon":
		path = "/api/v1/accounts/verify_credentials"
		bearer("token")
	case "forgejo":
		path = "/api/v1/user"
		headers.Set("Authorization", "token "+creds["token"])
		headers.Set("Accept", "application/json")
	case "prometheus":
		path = "/-/ready"
	case "loki":
		path = "/ready"
		if tenant := scfg["tenant"]; tenant != nil && fmt.Sprint(tenant) != "" {
			headers.Set("X-Scope-OrgID", fmt.Sprint(tenant))
		}
	}
	// Append beneath a configured base path, matching httpx base_url handling.
	endpoint := strings.TrimRight(base, "/") + "/" + strings.TrimLeft(path, "/")
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header = headers
	if name == "oxicloud" {
		req.SetBasicAuth(creds["username"], creds["app_password"])
	}
	return req, nil
}
