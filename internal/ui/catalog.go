// Package ui implements the hardened public OIDC self-service Web UI for
// ilnmors-mcp and the service credential catalog exposed there.
//
// The package mirrors src/ilnmors_mcp/ui.py and src/ilnmors_mcp/catalog.py:
// the UI listener mounts no /mcp/* routes, credential payloads are strictly
// allowlisted, and connection tests only ever contact server-configured
// upstream base URLs.
package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ilnmors/ilnmors-mcp/internal/config"
)

// MaxFieldLength is the maximum accepted length of a single credential field,
// counted in Unicode code points like Python's len().
const MaxFieldLength = 4096

const (
	maxConnectionTestSeconds = 10.0
	maxUpstreamReadBytes     = 1 << 20 // 1 MiB
	maxUpstreamDrainBytes    = 1 << 16 // 64 KiB
)

// FieldSpec describes one credential input in the self-service UI.
type FieldSpec struct {
	Name        string `json:"name"`
	Label       string `json:"label"`
	Secret      bool   `json:"secret"`
	Required    bool   `json:"required"`
	Placeholder string `json:"placeholder"`
	Hint        string `json:"hint"`
}

// ToPublicDict returns the browser-visible representation of a field. It never
// contains a stored value.
func (f FieldSpec) ToPublicDict() map[string]any {
	return map[string]any{
		"name":        f.Name,
		"label":       f.Label,
		"secret":      f.Secret,
		"required":    f.Required,
		"placeholder": f.Placeholder,
		"hint":        f.Hint,
	}
}

// ServiceSpec describes one upstream service that can hold user credentials.
type ServiceSpec struct {
	Name        string      `json:"service"`
	Label       string      `json:"label"`
	Domain      string      `json:"domain"`
	Description string      `json:"description"`
	AdminOnly   bool        `json:"admin_only"`
	Fields      []FieldSpec `json:"fields"`
}

// ToPublicDict returns the browser-visible service card. updatedAt is empty for
// services that have never been configured.
func (s ServiceSpec) ToPublicDict(configured bool, updatedAt string) map[string]any {
	var updated any
	if updatedAt != "" {
		updated = updatedAt
	}
	fields := make([]map[string]any, 0, len(s.Fields))
	for _, field := range s.Fields {
		fields = append(fields, field.ToPublicDict())
	}
	return map[string]any{
		"service":     s.Name,
		"label":       s.Label,
		"domain":      s.Domain,
		"description": s.Description,
		"admin_only":  s.AdminOnly,
		"fields":      fields,
		"configured":  configured,
		"updated_at":  updated,
	}
}

// ServiceCatalog is the complete credential catalog. Entries are ordered by
// ServiceOrder in the UI; the map itself is read-only after package init.
var ServiceCatalog = map[string]ServiceSpec{
	"oxicloud": {
		Name:        "oxicloud",
		Label:       "OxiCloud",
		Domain:      "pim",
		Description: "Read and manage CalDAV events, CardDAV contacts, and WebDAV text files",
		Fields: []FieldSpec{
			{
				Name:        "username",
				Label:       "Username",
				Required:    true,
				Placeholder: "your-oxicloud-username",
				Hint:        "OxiCloud account username for DAV Basic auth.",
			},
			{
				Name:        "app_password",
				Label:       "DAV App Password",
				Secret:      true,
				Required:    true,
				Placeholder: "app-password",
				Hint:        "Generate a dedicated App Password in OxiCloud settings.",
			},
		},
	},
	"kaneo": {
		Name:        "kaneo",
		Label:       "Kaneo",
		Domain:      "pim",
		Description: "Read and manage workspaces, projects, and tasks",
		Fields: []FieldSpec{
			{
				Name:        "api_key",
				Label:       "API Key",
				Secret:      true,
				Required:    true,
				Placeholder: "kaneo-api-key",
			},
			{
				Name:        "workspace_id",
				Label:       "Default Workspace ID (optional)",
				Placeholder: "leave empty to auto-discover",
			},
		},
	},
	"outline": {
		Name:        "outline",
		Label:       "Outline",
		Domain:      "knowledge",
		Description: "Search, read, and manage wiki collections and Markdown documents",
		Fields: []FieldSpec{
			{
				Name:        "token",
				Label:       "API Token",
				Secret:      true,
				Required:    true,
				Placeholder: "ol_api_...",
			},
		},
	},
	"readur": {
		Name:        "readur",
		Label:       "Readur",
		Domain:      "knowledge",
		Description: "Search, read, OCR, label, upload, and download documents",
		Fields: []FieldSpec{
			{
				Name:        "api_key",
				Label:       "Personal API Key",
				Secret:      true,
				Required:    true,
				Placeholder: "readur_pat_...",
				Hint:        "Create a personal API key in Readur after signing in (Settings > API keys).",
			},
		},
	},
	"bookstack": {
		Name:        "bookstack",
		Label:       "BookStack",
		Domain:      "knowledge",
		Description: "Search, read, and manage books, chapters, and pages",
		Fields: []FieldSpec{
			{
				Name:        "token_id",
				Label:       "Token ID",
				Secret:      true,
				Required:    true,
				Placeholder: "token-id",
			},
			{
				Name:        "token_secret",
				Label:       "Token Secret",
				Secret:      true,
				Required:    true,
				Placeholder: "token-secret",
			},
		},
	},
	"linkding": {
		Name:        "linkding",
		Label:       "Linkding",
		Domain:      "knowledge",
		Description: "Search and manage personal bookmarks",
		Fields: []FieldSpec{
			{
				Name:        "token",
				Label:       "REST API Token",
				Secret:      true,
				Required:    true,
				Placeholder: "linkding-token",
			},
		},
	},
	"immich": {
		Name:        "immich",
		Label:       "Immich",
		Domain:      "knowledge",
		Description: "Search photos, manage albums and asset metadata, and view library statistics",
		Fields: []FieldSpec{
			{
				Name:        "api_key",
				Label:       "API Key",
				Secret:      true,
				Required:    true,
				Placeholder: "immich-api-key",
			},
		},
	},
	"sure": {
		Name:        "sure",
		Label:       "Sure Finance",
		Domain:      "home",
		Description: "Read and manage financial accounts, transactions, and categories",
		Fields: []FieldSpec{
			{
				Name:        "token",
				Label:       "API / MCP Token",
				Secret:      true,
				Required:    true,
				Placeholder: "sure-token",
			},
		},
	},
	"tandoor": {
		Name:        "tandoor",
		Label:       "Tandoor Recipes",
		Domain:      "home",
		Description: "Read and manage recipes, meal plans, and shopping entries",
		Fields: []FieldSpec{
			{
				Name:        "token",
				Label:       "API Token",
				Secret:      true,
				Required:    true,
				Placeholder: "tda_...",
			},
		},
	},
	"mastodon": {
		Name:        "mastodon",
		Label:       "Mastodon",
		Domain:      "home",
		Description: "Search, publish and manage statuses, favourites, and bookmarks",
		Fields: []FieldSpec{
			{
				Name:        "token",
				Label:       "Access Token (read and write scopes)",
				Secret:      true,
				Required:    true,
				Placeholder: "mastodon-access-token",
			},
		},
	},
	"forgejo": {
		Name:        "forgejo",
		Label:       "Forgejo",
		Domain:      "ops",
		Description: "Read and manage repositories, issues, comments, and files (admin-only)",
		AdminOnly:   true,
		Fields: []FieldSpec{
			{
				Name:        "token",
				Label:       "Access Token (required repository read/write scopes)",
				Secret:      true,
				Required:    true,
				Placeholder: "forgejo-token",
			},
		},
	},
}

// ServiceOrder is the catalog presentation order.
var ServiceOrder = []string{
	"oxicloud",
	"kaneo",
	"outline",
	"readur",
	"bookstack",
	"linkding",
	"immich",
	"sure",
	"tandoor",
	"mastodon",
	"forgejo",
}

// LookupService returns the catalog entry for name.
func LookupService(name string) (ServiceSpec, bool) {
	spec, ok := ServiceCatalog[name]
	return spec, ok
}

// ConfiguredUserServices returns the services that have a server-configured
// base_url and are visible to this role, in catalog order.
func ConfiguredUserServices(cfg *config.AppConfig, isAdmin bool) []ServiceSpec {
	out := make([]ServiceSpec, 0, len(ServiceOrder))
	if cfg == nil {
		return out
	}
	for _, name := range ServiceOrder {
		spec, ok := ServiceCatalog[name]
		if !ok {
			continue
		}
		if spec.AdminOnly && !isAdmin {
			continue
		}
		if serviceBaseURL(cfg, name) != "" {
			out = append(out, spec)
		}
	}
	return out
}

// serviceBaseURL returns the trimmed server-configured base URL of a service.
func serviceBaseURL(cfg *config.AppConfig, name string) string {
	if cfg == nil {
		return ""
	}
	return strings.TrimSpace(configString(cfg.ServiceCfg(name), "base_url", ""))
}

// configString reads a string-ish value from a decoded YAML/JSON section.
func configString(section map[string]any, key, fallback string) string {
	if section == nil {
		return fallback
	}
	raw, ok := section[key]
	if !ok || raw == nil {
		return fallback
	}
	switch value := raw.(type) {
	case string:
		return value
	case fmt.Stringer:
		return value.String()
	default:
		return fmt.Sprint(value)
	}
}

// hasControlChars reports whether value contains C0 controls or DEL. CR/LF are
// included, preventing header injection when a credential is sent upstream.
func hasControlChars(value string) bool {
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// ValidateCredentialPayload validates and normalizes a credential payload.
//
// Only allowlisted fields are accepted, values must be strings, are trimmed,
// limited to MaxFieldLength code points, and may not contain control characters.
// Only non-empty optional fields are returned.
func ValidateCredentialPayload(service string, payload map[string]any) (map[string]string, error) {
	spec, ok := ServiceCatalog[service]
	if !ok {
		return nil, fmt.Errorf("Unknown service: %q", service)
	}

	allowed := make(map[string]struct{}, len(spec.Fields))
	for _, field := range spec.Fields {
		allowed[field.Name] = struct{}{}
	}
	unknown := make([]string, 0)
	for key := range payload {
		if _, ok := allowed[key]; !ok {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, fmt.Errorf("Unsupported field(s): %s", strings.Join(unknown, ", "))
	}

	cleaned := make(map[string]string, len(spec.Fields))
	for _, field := range spec.Fields {
		value := ""
		if raw, present := payload[field.Name]; present && raw != nil {
			text, ok := raw.(string)
			if !ok {
				return nil, fmt.Errorf("Field '%s' must be a string.", field.Name)
			}
			value = strings.TrimSpace(text)
		}
		if utf8.RuneCountInString(value) > MaxFieldLength {
			return nil, fmt.Errorf("Field '%s' exceeds maximum length (%d).", field.Name, MaxFieldLength)
		}
		if hasControlChars(value) {
			return nil, fmt.Errorf("Field '%s' contains forbidden control characters.", field.Name)
		}
		if field.Required && value == "" {
			return nil, fmt.Errorf("Field '%s' is required.", field.Name)
		}
		if value != "" {
			cleaned[field.Name] = value
		}
	}
	return cleaned, nil
}

// ConnectionResult is the sanitized outcome of a connection test. It never
// contains upstream response bodies, internal URLs, or credential values.
type ConnectionResult struct {
	OK         bool   `json:"ok"`
	Status     string `json:"status"`
	HTTPStatus *int   `json:"http_status"`
}

func connectionResult(ok bool, status string, httpStatus int) ConnectionResult {
	var code *int
	if httpStatus > 0 {
		value := httpStatus
		code = &value
	}
	return ConnectionResult{OK: ok, Status: status, HTTPStatus: code}
}

// TestServiceConnection performs a safe, read-only connection check using ONLY
// the server-configured base_url of service. Redirects are never followed and
// upstream bodies are never returned. A nil client uses a default HTTP client.
func TestServiceConnection(ctx context.Context, cfg *config.AppConfig, service string, creds map[string]string, client *http.Client) ConnectionResult {
	if cfg == nil {
		return connectionResult(false, "not_configured", 0)
	}
	if _, ok := ServiceCatalog[service]; !ok {
		return connectionResult(false, "unknown_service", 0)
	}

	section := cfg.ServiceCfg(service)
	baseURL := strings.TrimRight(serviceBaseURL(cfg, service), "/")
	if baseURL == "" {
		return connectionResult(false, "not_configured", 0)
	}
	parsedBase, err := url.Parse(baseURL)
	if err != nil || parsedBase.Host == "" || (parsedBase.Scheme != "http" && parsedBase.Scheme != "https") {
		// Never attempt requests to non-HTTP(S) or malformed configured URLs.
		return connectionResult(false, "not_configured", 0)
	}

	timeout := cfg.Server.HTTPTimeoutSeconds
	if !(timeout > 0) || timeout > maxConnectionTestSeconds {
		timeout = maxConnectionTestSeconds
	}
	requestCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout*float64(time.Second)))
	defer cancel()

	method := http.MethodGet
	path := "/"
	var body []byte
	headers := http.Header{}
	var basicUser, basicPassword string
	verifyJSON := false

	switch service {
	case "oxicloud":
		username := creds["username"]
		password := creds["app_password"]
		if !presentCredential(username, password) {
			return connectionResult(false, "invalid_credentials", 0)
		}
		method = "PROPFIND"
		path = strings.TrimRight(configString(section, "webdav_path", "/webdav"), "/") + "/"
		basicUser, basicPassword = username, password
		headers.Set("Depth", "0")
	case "kaneo":
		apiKey := creds["api_key"]
		if !presentCredential(apiKey) {
			return connectionResult(false, "invalid_credentials", 0)
		}
		path = "/api/workspace"
		headers.Set("Authorization", "Bearer "+apiKey)
		headers.Set("x-api-key", apiKey)
	case "outline":
		token := creds["token"]
		if !presentCredential(token) {
			return connectionResult(false, "invalid_credentials", 0)
		}
		method = http.MethodPost
		path = "/api/auth.info"
		body = []byte("{}")
		headers.Set("Authorization", "Bearer "+token)
		headers.Set("Content-Type", "application/json")
	case "readur":
		apiKey := creds["api_key"]
		if !presentCredential(apiKey) {
			return connectionResult(false, "invalid_credentials", 0)
		}
		path = "/api/auth/me"
		headers.Set("Authorization", "Bearer "+apiKey)
	case "bookstack":
		tokenID := creds["token_id"]
		tokenSecret := creds["token_secret"]
		if !presentCredential(tokenID, tokenSecret) {
			return connectionResult(false, "invalid_credentials", 0)
		}
		path = "/api/books?count=1"
		headers.Set("Authorization", "Token "+tokenID+":"+tokenSecret)
	case "linkding":
		token := creds["token"]
		if !presentCredential(token) {
			return connectionResult(false, "invalid_credentials", 0)
		}
		path = "/api/bookmarks/?limit=1"
		headers.Set("Authorization", "Token "+token)
	case "immich":
		apiKey := creds["api_key"]
		if !presentCredential(apiKey) {
			return connectionResult(false, "invalid_credentials", 0)
		}
		path = "/api/users/me"
		headers.Set("x-api-key", apiKey)
		headers.Set("Accept", "application/json")
	case "sure":
		token := creds["token"]
		if !presentCredential(token) {
			return connectionResult(false, "invalid_credentials", 0)
		}
		mode := strings.ToLower(strings.TrimSpace(configString(section, "mode", "mcp")))
		if mode == "rest" {
			path = "/api/v1/accounts?page=1&per_page=1"
			headers.Set("X-Api-Key", token)
			headers.Set("Accept", "application/json")
		} else {
			method = http.MethodPost
			path = "/mcp"
			payload := map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"method":  "tools/call",
				"params": map[string]any{
					"name":      "get_accounts",
					"arguments": map[string]any{"page": 1, "page_size": 1},
				},
			}
			body, err = json.Marshal(payload)
			if err != nil {
				return connectionResult(false, "error", 0)
			}
			headers.Set("Authorization", "Bearer "+token)
			headers.Set("Content-Type", "application/json")
			headers.Set("Accept", "application/json, text/event-stream")
			verifyJSON = true
		}
	case "tandoor":
		token := creds["token"]
		if !presentCredential(token) {
			return connectionResult(false, "invalid_credentials", 0)
		}
		path = "/api/recipe/?page_size=1"
		headers.Set("Authorization", "Bearer "+token)
		headers.Set("Accept", "application/json")
	case "mastodon":
		token := creds["token"]
		if !presentCredential(token) {
			return connectionResult(false, "invalid_credentials", 0)
		}
		path = "/api/v1/accounts/verify_credentials"
		headers.Set("Authorization", "Bearer "+token)
	case "forgejo":
		token := creds["token"]
		if !presentCredential(token) {
			return connectionResult(false, "invalid_credentials", 0)
		}
		path = "/api/v1/user"
		headers.Set("Authorization", "token "+token)
		headers.Set("Accept", "application/json")
	default:
		return connectionResult(false, "unknown_service", 0)
	}

	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(requestCtx, method, baseURL+path, reader)
	if err != nil {
		return connectionResult(false, "unreachable", 0)
	}
	for key, values := range headers {
		for _, value := range values {
			request.Header.Add(key, value)
		}
	}
	if basicUser != "" {
		request.SetBasicAuth(basicUser, basicPassword)
	}

	client = noRedirectClient(client)
	response, err := client.Do(request)
	if err != nil {
		if isTimeoutError(err) {
			return connectionResult(false, "timeout", 0)
		}
		return connectionResult(false, "unreachable", 0)
	}
	defer response.Body.Close()

	code := response.StatusCode
	if verifyJSON && code >= 200 && code < 300 {
		raw, readErr := io.ReadAll(io.LimitReader(response.Body, maxUpstreamReadBytes))
		if readErr != nil {
			return connectionResult(false, "error", code)
		}
		if !json.Valid(raw) {
			// Sanitized: the upstream body is never echoed.
			return connectionResult(false, "error", code)
		}
	} else {
		// Drain a small bounded amount so the connection can be reused, but
		// never expose or retain the body.
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxUpstreamDrainBytes))
	}

	switch {
	case code >= 200 && code < 300:
		return connectionResult(true, "ok", code)
	case code == http.StatusUnauthorized:
		return connectionResult(false, "unauthorized", code)
	case code == http.StatusForbidden:
		return connectionResult(false, "forbidden", code)
	default:
		return connectionResult(false, "error", code)
	}
}

func presentCredential(values ...string) bool {
	for _, value := range values {
		if value == "" {
			return false
		}
	}
	return true
}

// noRedirectClient returns a client copy that never follows redirects. Refusing
// redirects keeps a configured upstream from forwarding credentials elsewhere.
func noRedirectClient(client *http.Client) *http.Client {
	clone := &http.Client{}
	if client != nil {
		*clone = *client
	}
	clone.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return clone
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
