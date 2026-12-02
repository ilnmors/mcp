// Package services ports the Python ilnmors-mcp service adapters.
//
// Every adapter exposes a Register<Name> function with the ServiceRegistrar
// shape: it appends the service's catalog.ToolDef records to the catalog and
// returns the extended catalog (catalog.Catalog is immutable). The httpClient
// argument lets tests inject an httptest.Server client; nil builds the shared
// production client from config.AppConfig.
package services

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/limits"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
)

// DefaultHTTPTimeout matches the Python ServerConfig.http_timeout_seconds
// default. It applies when neither the caller nor the configuration sets one.
const DefaultHTTPTimeout = 15 * time.Second

// ServiceRegistrar is the common registration signature of every adapter.
// Register<Name> returns the catalog extended with the service's tools, or the
// input catalog unchanged when the service is not configured.
type ServiceRegistrar func(cat *catalog.Catalog, cfg *config.AppConfig, credStore store.CredentialStore, httpClient *http.Client) *catalog.Catalog

// ---------------------------------------------------------------------------
// HTTP client factory
// ---------------------------------------------------------------------------

// ClientOptions controls the shared HTTP client factory. The zero value keeps
// the configured (default 15s) timeout and follows redirects.
type ClientOptions struct {
	// Timeout overrides Server.HTTPTimeoutSeconds when positive.
	Timeout time.Duration
	// NoRedirect stops at the first 3xx response instead of following it.
	NoRedirect bool
}

// NewHTTPClient builds the shared client: custom ca_bundle roots added to the
// system pool, the configured timeout (default 15s), and optional redirect
// blocking.
func NewHTTPClient(cfg *config.AppConfig, opts ClientOptions) (*http.Client, error) {
	timeout := effectiveTimeout(cfg, opts.Timeout)
	var roots *x509.CertPool
	if cfg != nil && cfg.Server.CABundle != nil && strings.TrimSpace(*cfg.Server.CABundle) != "" {
		pool, err := loadCABundle(strings.TrimSpace(*cfg.Server.CABundle))
		if err != nil {
			return nil, err
		}
		roots = pool
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	var transport *http.Transport
	if ok {
		transport = base.Clone()
	} else {
		transport = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	if roots != nil {
		tlsConfig := transport.TLSClientConfig
		if tlsConfig == nil {
			tlsConfig = &tls.Config{}
		} else {
			tlsConfig = tlsConfig.Clone()
		}
		tlsConfig.RootCAs = roots
		if tlsConfig.MinVersion == 0 {
			tlsConfig.MinVersion = tls.VersionTLS12
		}
		transport.TLSClientConfig = tlsConfig
	}
	client := &http.Client{Transport: transport, Timeout: timeout}
	if opts.NoRedirect {
		client.CheckRedirect = noRedirect
	}
	return client, nil
}

// loadCABundle mirrors build_ssl_context: a missing or non-regular path keeps
// the system roots, while an unreadable or certificate-free bundle is an error.
func loadCABundle(path string) (*x509.CertPool, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, nil
	}
	pemData, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read ca_bundle: %w", err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemData) {
		return nil, fmt.Errorf("ca_bundle: no certificates found in %s", path)
	}
	return pool, nil
}

func effectiveTimeout(cfg *config.AppConfig, override time.Duration) time.Duration {
	if override > 0 {
		return override
	}
	if cfg != nil && cfg.Server.HTTPTimeoutSeconds > 0 {
		return time.Duration(cfg.Server.HTTPTimeoutSeconds * float64(time.Second))
	}
	return DefaultHTTPTimeout
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func clientFor(cfg *config.AppConfig, injected *http.Client, opts ClientOptions) (*http.Client, error) {
	if injected != nil {
		clone := *injected
		if clone.Timeout == 0 {
			clone.Timeout = effectiveTimeout(cfg, opts.Timeout)
		}
		if opts.NoRedirect {
			clone.CheckRedirect = noRedirect
		}
		return &clone, nil
	}
	return NewHTTPClient(cfg, opts)
}

// ---------------------------------------------------------------------------
// HTTP request/response helpers
// ---------------------------------------------------------------------------

// RequestOptions describes one upstream request. Path may be absolute or
// relative to BaseURL. Query values repeat keys as needed (Prometheus match[]).
type RequestOptions struct {
	Method     string
	BaseURL    string
	Path       string
	Query      url.Values
	Headers    http.Header
	JSONBody   any
	NoRedirect bool
	Timeout    time.Duration
}

// HTTPResponse holds a fully read upstream response.
type HTTPResponse struct {
	StatusCode int
	Header     http.Header
	Body       []byte
	URL        string
}

// DoRequest performs one upstream HTTP request with the shared client policy.
func DoRequest(ctx context.Context, cfg *config.AppConfig, injected *http.Client, opts RequestOptions) (*HTTPResponse, error) {
	method := opts.Method
	if method == "" {
		method = http.MethodGet
	}
	target := opts.Path
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		target = strings.TrimRight(opts.BaseURL, "/") + target
	}
	if len(opts.Query) > 0 {
		parsed, err := url.Parse(target)
		if err != nil {
			return nil, err
		}
		query := parsed.Query()
		for key, values := range opts.Query {
			for _, value := range values {
				query.Add(key, value)
			}
		}
		parsed.RawQuery = query.Encode()
		target = parsed.String()
	}
	var body io.Reader
	if opts.JSONBody != nil {
		encoded, err := json.Marshal(opts.JSONBody)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	for key, values := range opts.Headers {
		for _, value := range values {
			request.Header.Add(key, value)
		}
	}
	if opts.JSONBody != nil && request.Header.Get("Content-Type") == "" {
		request.Header.Set("Content-Type", "application/json")
	}
	client, err := clientFor(cfg, injected, ClientOptions{Timeout: opts.Timeout, NoRedirect: opts.NoRedirect})
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		var netErr net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			return nil, &TimeoutError{Err: err}
		}
		return nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	return &HTTPResponse{
		StatusCode: response.StatusCode,
		Header:     response.Header.Clone(),
		Body:       data,
		URL:        target,
	}, nil
}

// EnsureSuccess returns an HTTPStatusError for 4xx/5xx responses, mirroring
// httpx.Response.raise_for_status. 3xx responses are not errors.
func (r *HTTPResponse) EnsureSuccess() error {
	if r == nil {
		return errors.New("empty upstream response")
	}
	if r.StatusCode >= 400 {
		return &HTTPStatusError{StatusCode: r.StatusCode, URL: r.URL}
	}
	return nil
}

// JSON decodes the response body preserving numeric literals as json.Number.
func (r *HTTPResponse) JSON() (any, error) {
	if r == nil {
		return nil, errors.New("empty upstream response")
	}
	return DecodeJSON(r.Body)
}

// DecodeJSON mirrors json.loads closely enough for upstream payloads: numbers
// stay json.Number so large integers and float literals round-trip unchanged.
func DecodeJSON(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

// ---------------------------------------------------------------------------
// Error types (names feed limits.SanitizeError classification)
// ---------------------------------------------------------------------------

// ValueError mirrors the Python ValueError rendered by sanitize_error.
type ValueError struct{ Message string }

// Error implements error.
func (e *ValueError) Error() string { return e.Message }

// NewValueError builds a ValueError with fmt.Sprintf formatting.
func NewValueError(format string, args ...any) *ValueError {
	return &ValueError{Message: fmt.Sprintf(format, args...)}
}

// HTTPStatusError mirrors httpx.HTTPStatusError so limits maps the status to a
// machine-readable error code.
type HTTPStatusError struct {
	StatusCode int
	URL        string
}

// Error implements error.
func (e *HTTPStatusError) Error() string {
	status := http.StatusText(e.StatusCode)
	if status == "" {
		return fmt.Sprintf("HTTP %d for %s", e.StatusCode, e.URL)
	}
	return fmt.Sprintf("HTTP %d %s for %s", e.StatusCode, status, e.URL)
}

// TimeoutError mirrors httpx.TimeoutException; the message contains "timed
// out" so limits classifies it as upstream_timeout.
type TimeoutError struct{ Err error }

// Error implements error.
func (e *TimeoutError) Error() string {
	if e.Err != nil {
		return "timed out: " + e.Err.Error()
	}
	return "timed out"
}

// Unwrap exposes the transport error.
func (e *TimeoutError) Unwrap() error { return e.Err }

// ErrorResult renders "<prefix>: <sanitized error>" exactly like the Python
// adapters' except blocks.
func ErrorResult(prefix string, err error) string {
	return prefix + ": " + limits.SanitizeError(err)
}

// ---------------------------------------------------------------------------
// JSON value helpers
// ---------------------------------------------------------------------------

// ObjectValue returns value as a JSON object.
func ObjectValue(value any) (map[string]any, bool) {
	object, ok := value.(map[string]any)
	return object, ok
}

// ArrayValue returns value as a JSON array.
func ArrayValue(value any) ([]any, bool) {
	array, ok := value.([]any)
	return array, ok
}

// ValueString returns a string only when value really is one.
func ValueString(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok
}

// IntegralValue reports an integer literal or integer Go value. Floats (even
// integral ones) report false, matching Python's isinstance(x, int) checks.
func IntegralValue(value any) (int64, bool) {
	switch typed := value.(type) {
	case json.Number:
		raw := typed.String()
		if strings.ContainsAny(raw, ".eE") {
			return 0, false
		}
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return 0, false
		}
		return parsed, true
	case int:
		return int64(typed), true
	case int8:
		return int64(typed), true
	case int16:
		return int64(typed), true
	case int32:
		return int64(typed), true
	case int64:
		return typed, true
	case uint:
		return int64(typed), true
	case uint8:
		return int64(typed), true
	case uint16:
		return int64(typed), true
	case uint32:
		return int64(typed), true
	case uint64:
		if typed > uint64(^uint64(0)>>1) {
			return 0, false
		}
		return int64(typed), true
	}
	return 0, false
}

// IntValue converts a JSON number or numeric string to int, truncating floats
// like Python int().
func IntValue(value any) (int, bool) {
	switch typed := value.(type) {
	case json.Number:
		if parsed, err := strconv.ParseInt(typed.String(), 10, 64); err == nil {
			return int(parsed), true
		}
		if parsed, err := strconv.ParseFloat(typed.String(), 64); err == nil {
			return int(parsed), true
		}
		return 0, false
	case float64:
		return int(typed), true
	case float32:
		return int(typed), true
	case int:
		return typed, true
	case int8:
		return int(typed), true
	case int16:
		return int(typed), true
	case int32:
		return int(typed), true
	case int64:
		return int(typed), true
	case uint:
		return int(typed), true
	case uint8:
		return int(typed), true
	case uint16:
		return int(typed), true
	case uint32:
		return int(typed), true
	case uint64:
		return int(typed), true
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(typed))
		if err != nil {
			return 0, false
		}
		return parsed, true
	}
	return 0, false
}

// FloatValue converts a JSON number or numeric string to float64.
func FloatValue(value any) (float64, bool) {
	switch typed := value.(type) {
	case json.Number:
		parsed, err := typed.Float64()
		return parsed, err == nil
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case int:
		return float64(typed), true
	case int8:
		return float64(typed), true
	case int16:
		return float64(typed), true
	case int32:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case uint:
		return float64(typed), true
	case uint8:
		return float64(typed), true
	case uint16:
		return float64(typed), true
	case uint32:
		return float64(typed), true
	case uint64:
		return float64(typed), true
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		return parsed, err == nil
	}
	return 0, false
}

// BoolValue returns a bool only when value really is one.
func BoolValue(value any) (bool, bool) {
	flag, ok := value.(bool)
	return flag, ok
}

// Truthy mirrors Python bool() for JSON values.
func Truthy(value any) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return typed
	case string:
		return typed != ""
	case int:
		return typed != 0
	case int64:
		return typed != 0
	case float64:
		return typed != 0
	case json.Number:
		parsed, err := typed.Float64()
		if err != nil {
			return false
		}
		return parsed != 0
	case []any:
		return len(typed) > 0
	case map[string]any:
		return len(typed) > 0
	}
	return true
}

// FirstTruthy mirrors "a or b": the first truthy value, otherwise the last one.
func FirstTruthy(values ...any) any {
	if len(values) == 0 {
		return nil
	}
	for _, value := range values[:len(values)-1] {
		if Truthy(value) {
			return value
		}
	}
	return values[len(values)-1]
}

// PyString approximates Python str() for JSON values used in log lines.
func PyString(value any) string {
	switch typed := value.(type) {
	case nil:
		return "None"
	case string:
		return typed
	case bool:
		if typed {
			return "True"
		}
		return "False"
	case json.Number:
		return typed.String()
	case float64:
		return strconv.FormatFloat(typed, 'g', -1, 64)
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	default:
		return fmt.Sprint(value)
	}
}

// PyRepr renders a simple Python repr for quoted refusal messages.
func PyRepr(value string) string {
	escaped := strings.ReplaceAll(value, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `'`, `\'`)
	return "'" + escaped + "'"
}

// JSONString renders value as a JSON string literal without HTML escaping,
// matching json.dumps(ensure_ascii=False) for the characters we pass.
func JSONString(value string) string {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return strings.TrimSuffix(buffer.String(), "\n")
}

// ---------------------------------------------------------------------------
// Argument helpers
// ---------------------------------------------------------------------------

// ArgPresent reports a non-null argument.
func ArgPresent(args map[string]any, name string) (any, bool) {
	value, ok := args[name]
	if !ok || value == nil {
		return nil, false
	}
	return value, true
}

// StringArg returns a string argument or def when absent.
func StringArg(args map[string]any, name, def string) (string, error) {
	value, ok := ArgPresent(args, name)
	if !ok {
		return def, nil
	}
	text, ok := ValueString(value)
	if !ok {
		return "", NewValueError("%s must be a string.", name)
	}
	return text, nil
}

// StringArgPresent distinguishes an absent argument from an empty string.
func StringArgPresent(args map[string]any, name string) (string, bool, error) {
	value, ok := ArgPresent(args, name)
	if !ok {
		return "", false, nil
	}
	text, ok := ValueString(value)
	if !ok {
		return "", false, NewValueError("%s must be a string.", name)
	}
	return text, true, nil
}

// BoolArg returns a bool argument or def when absent.
func BoolArg(args map[string]any, name string, def bool) (bool, error) {
	value, ok := ArgPresent(args, name)
	if !ok {
		return def, nil
	}
	flag, ok := BoolValue(value)
	if !ok {
		return false, NewValueError("%s must be a boolean.", name)
	}
	return flag, nil
}

// BoolArgPresent distinguishes an absent argument from false.
func BoolArgPresent(args map[string]any, name string) (bool, bool, error) {
	value, ok := ArgPresent(args, name)
	if !ok {
		return false, false, nil
	}
	flag, ok := BoolValue(value)
	if !ok {
		return false, false, NewValueError("%s must be a boolean.", name)
	}
	return flag, true, nil
}

// IntArg returns an integer argument or def when absent.
func IntArg(args map[string]any, name string, def int) (int, error) {
	value, ok := ArgPresent(args, name)
	if !ok {
		return def, nil
	}
	if _, isBool := value.(bool); isBool {
		return 0, NewValueError("%s must be an integer.", name)
	}
	number, ok := IntValue(value)
	if !ok {
		return 0, NewValueError("%s must be an integer.", name)
	}
	return number, nil
}

// IntArgPresent distinguishes an absent argument from zero.
func IntArgPresent(args map[string]any, name string) (int, bool, error) {
	value, ok := ArgPresent(args, name)
	if !ok {
		return 0, false, nil
	}
	if _, isBool := value.(bool); isBool {
		return 0, false, NewValueError("%s must be an integer.", name)
	}
	number, ok := IntValue(value)
	if !ok {
		return 0, false, NewValueError("%s must be an integer.", name)
	}
	return number, true, nil
}

// FloatArg returns a float argument or def when absent.
func FloatArg(args map[string]any, name string, def float64) (float64, error) {
	value, ok := ArgPresent(args, name)
	if !ok {
		return def, nil
	}
	number, ok := FloatValue(value)
	if !ok {
		return 0, NewValueError("%s must be a number.", name)
	}
	return number, nil
}

// StringSliceArg returns a []string argument; ok is false only when absent.
func StringSliceArg(args map[string]any, name string) ([]string, bool, error) {
	value, ok := ArgPresent(args, name)
	if !ok {
		return nil, false, nil
	}
	array, ok := ArrayValue(value)
	if !ok {
		// Accept a Go []string for direct handler calls in tests.
		if values, direct := value.([]string); direct {
			return append([]string(nil), values...), true, nil
		}
		return nil, true, NewValueError("%s must be a list of strings.", name)
	}
	values := make([]string, 0, len(array))
	for _, item := range array {
		text, itemOK := ValueString(item)
		if !itemOK {
			return nil, true, NewValueError("%s must be a list of strings.", name)
		}
		values = append(values, text)
	}
	return values, true, nil
}

// StringMapArg returns a map[string]string argument; ok is false only when
// absent.
func StringMapArg(args map[string]any, name string) (map[string]string, bool, error) {
	value, ok := ArgPresent(args, name)
	if !ok {
		return nil, false, nil
	}
	object, ok := ObjectValue(value)
	if !ok {
		if direct, directOK := value.(map[string]string); directOK {
			values := make(map[string]string, len(direct))
			for key, item := range direct {
				values[key] = item
			}
			return values, true, nil
		}
		return nil, true, NewValueError("%s must be an object of strings.", name)
	}
	values := make(map[string]string, len(object))
	for key, item := range object {
		text, itemOK := ValueString(item)
		if !itemOK {
			return nil, true, NewValueError("%s must be an object of strings.", name)
		}
		values[key] = text
	}
	return values, true, nil
}

// ---------------------------------------------------------------------------
// Credential resolution (strictly per-user)
// ---------------------------------------------------------------------------

type credentialSpec struct {
	DisplayName string
	Required    []string
}

var (
	credentialMu    sync.RWMutex
	credentialSpecs = map[string]credentialSpec{
		"linkding": {DisplayName: "Linkding", Required: []string{"token"}},
		"readur":   {DisplayName: "Readur", Required: []string{"api_key"}},
	}
)

// RegisterCredentialSpec declares the display name and required secret keys of
// a per-user service. Adapters added later can extend the table; the built-in
// linkding/readur entries already cover Wave 1.
func RegisterCredentialSpec(service, displayName string, required ...string) {
	service = strings.ToLower(strings.TrimSpace(service))
	if service == "" {
		return
	}
	if displayName == "" {
		displayName = displayNameFor(service)
	}
	credentialMu.Lock()
	defer credentialMu.Unlock()
	credentialSpecs[service] = credentialSpec{DisplayName: displayName, Required: append([]string(nil), required...)}
}

func credentialSpecFor(service string) credentialSpec {
	service = strings.ToLower(strings.TrimSpace(service))
	credentialMu.RLock()
	spec, ok := credentialSpecs[service]
	credentialMu.RUnlock()
	if ok {
		return spec
	}
	return credentialSpec{DisplayName: displayNameFor(service)}
}

func displayNameFor(service string) string {
	if service == "" {
		return "Service"
	}
	runes := []rune(service)
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

// ResolveUserCreds returns the credentials of the request user for service.
//
// It reads the dynamic store first (when supplied and holding a row), then the
// static Users map for the same normalized email only. There is no fallback to
// another user or to a service-wide credential. A missing required secret
// yields exactly "<DisplayName> is not configured for user <email>."
func ResolveUserCreds(ctx context.Context, cfg *config.AppConfig, credStore store.CredentialStore, service string) (map[string]string, error) {
	if cfg == nil {
		return nil, errors.New("services: nil configuration")
	}
	email, err := reqctx.RequireUserEmail(ctx, cfg.Server.RequireUserHeader)
	if err != nil {
		return nil, err
	}
	spec := credentialSpecFor(service)
	values := map[string]string{}
	if credStore != nil {
		stored, err := credStore.Get(ctx, email, service)
		if err != nil {
			return nil, err
		}
		if stored != nil {
			for key, value := range stored {
				values[key] = value
			}
			return requireCredentialSpec(values, spec, email)
		}
	}
	if static := cfg.UserServiceCfg(email, service); static != nil {
		for _, key := range secretCandidateKeys(static) {
			if value := config.ResolveSecret(static, key); value != nil {
				values[key] = *value
			}
		}
	}
	return requireCredentialSpec(values, spec, email)
}

func secretCandidateKeys(mapping map[string]any) []string {
	seen := make(map[string]struct{}, len(mapping))
	keys := make([]string, 0, len(mapping))
	for key := range mapping {
		base := strings.TrimSuffix(key, "_file")
		if base == "" {
			continue
		}
		if _, ok := seen[base]; ok {
			continue
		}
		seen[base] = struct{}{}
		keys = append(keys, base)
	}
	sort.Strings(keys)
	return keys
}

func requireCredentialSpec(values map[string]string, spec credentialSpec, email string) (map[string]string, error) {
	if len(spec.Required) > 0 {
		for _, key := range spec.Required {
			if strings.TrimSpace(values[key]) == "" {
				return nil, &reqctx.PermissionDeniedError{Detail: fmt.Sprintf("%s is not configured for user %s.", spec.DisplayName, email)}
			}
		}
		return values, nil
	}
	if len(values) == 0 {
		return nil, &reqctx.PermissionDeniedError{Detail: fmt.Sprintf("%s is not configured for user %s.", spec.DisplayName, email)}
	}
	return values, nil
}

// CredValue returns a trimmed credential value.
func CredValue(creds map[string]string, key string) string {
	return strings.TrimSpace(creds[key])
}

// HasAnyUserFor reports whether a service can be registered: a dynamic store,
// or at least one static user carrying every required secret.
func HasAnyUserFor(cfg *config.AppConfig, credStore store.CredentialStore, service string, required ...string) bool {
	if cfg == nil {
		return false
	}
	if credStore != nil && credStore.IsDynamic() {
		return true
	}
	if cfg.HasDynamicStore() {
		return true
	}
	return cfg.HasAnyUserFor(service, required...)
}

// RequireUserEmail returns the caller's normalized email using the server's
// require_user_header setting.
func RequireUserEmail(ctx context.Context, cfg *config.AppConfig) (string, error) {
	requireHeader := true
	if cfg != nil {
		requireHeader = cfg.Server.RequireUserHeader
	}
	return reqctx.RequireUserEmail(ctx, requireHeader)
}

// ---------------------------------------------------------------------------
// Configuration, output and catalog helpers
// ---------------------------------------------------------------------------

// ServiceBaseURL returns the service base_url without a trailing slash.
func ServiceBaseURL(cfg *config.AppConfig, service string) string {
	if cfg == nil {
		return ""
	}
	cfgMap := cfg.ServiceCfg(service)
	if cfgMap == nil {
		return ""
	}
	value, ok := cfgMap["base_url"]
	if !ok || value == nil {
		return ""
	}
	text, ok := ValueString(value)
	if !ok {
		text = fmt.Sprint(value)
	}
	return strings.TrimRight(strings.TrimSpace(text), "/")
}

// ServiceSetting returns a raw service configuration value.
func ServiceSetting(cfg *config.AppConfig, service, key string) any {
	if cfg == nil {
		return nil
	}
	cfgMap := cfg.ServiceCfg(service)
	if cfgMap == nil {
		return nil
	}
	return cfgMap[key]
}

// ServiceStringList normalizes a config list ([]any, []string or string) of
// non-empty trimmed values.
func ServiceStringList(cfg *config.AppConfig, service, key string) []string {
	value := ServiceSetting(cfg, service, key)
	var items []any
	switch typed := value.(type) {
	case nil:
		return nil
	case []any:
		items = typed
	case []string:
		items = make([]any, 0, len(typed))
		for _, item := range typed {
			items = append(items, item)
		}
	case string:
		if strings.TrimSpace(typed) == "" {
			return nil
		}
		items = []any{typed}
	default:
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		text, ok := ValueString(item)
		if !ok {
			text = fmt.Sprint(item)
		}
		if trimmed := strings.TrimSpace(text); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// MaxChars returns the configured model-facing output budget.
func MaxChars(cfg *config.AppConfig) int {
	if cfg != nil && cfg.Server.DefaultMaxChars > 0 {
		return cfg.Server.DefaultMaxChars
	}
	return limits.DefaultMaxChars
}

// FormatJSON renders a tool result with the shared output budget.
func FormatJSON(value any, maxChars int) string {
	return limits.FormatJSON(value, maxChars)
}

// AppendTools returns a new catalog with tools appended in order. Existing
// names win, matching catalog.NewCatalog's duplicate policy.
func AppendTools(cat *catalog.Catalog, tools ...catalog.ToolDef) *catalog.Catalog {
	existing := cat.List()
	merged := make([]catalog.ToolDef, 0, len(existing)+len(tools))
	merged = append(merged, existing...)
	merged = append(merged, tools...)
	return catalog.NewCatalog(merged...)
}

// RequireAdmin enforces the /mcp/ops admin rule.
func RequireAdmin(ctx context.Context) error {
	_, err := reqctx.RequireAdmin(ctx)
	return err
}

// Tool builds one catalog entry.
func Tool(name, description string, readOnly, destructive, idempotent, openWorld bool, schema json.RawMessage, handler catalog.HandlerFunc) catalog.ToolDef {
	return catalog.ToolDef{
		Name:        name,
		Description: description,
		InputSchema: schema,
		ReadOnly:    readOnly,
		Destructive: destructive,
		Idempotent:  idempotent,
		OpenWorld:   openWorld,
		Handler:     handler,
	}
}

// ---------------------------------------------------------------------------
// JSON Schema builders
// ---------------------------------------------------------------------------

// SchemaObject builds an object input schema.
func SchemaObject(required []string, properties map[string]any) json.RawMessage {
	body := map[string]any{
		"type":       "object",
		"properties": properties,
	}
	if len(required) > 0 {
		body["required"] = required
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return encoded
}

// PropString declares a string property.
func PropString(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

// PropStringDefault declares an optional string property with a default.
func PropStringDefault(description, def string) map[string]any {
	return map[string]any{"type": "string", "description": description, "default": def}
}

// PropStringNull declares a nullable string property.
func PropStringNull(description string) map[string]any {
	return map[string]any{"type": []string{"string", "null"}, "description": description}
}

// PropBoolDefault declares a boolean property with a default.
func PropBoolDefault(description string, def bool) map[string]any {
	return map[string]any{"type": "boolean", "description": description, "default": def}
}

// PropBoolNull declares a nullable boolean property.
func PropBoolNull(description string) map[string]any {
	return map[string]any{"type": []string{"boolean", "null"}, "description": description}
}

// PropInt declares an integer property.
func PropInt(description string) map[string]any {
	return map[string]any{"type": "integer", "description": description}
}

// PropIntDefault declares an integer property with a default.
func PropIntDefault(description string, def int) map[string]any {
	return map[string]any{"type": "integer", "description": description, "default": def}
}

// PropIntNull declares a nullable integer property.
func PropIntNull(description string) map[string]any {
	return map[string]any{"type": []string{"integer", "null"}, "description": description}
}

// PropStringArray declares an array-of-strings property.
func PropStringArray(description string) map[string]any {
	return map[string]any{
		"type":        "array",
		"description": description,
		"items":       map[string]any{"type": "string"},
	}
}

// PropStringArrayNull declares a nullable array-of-strings property.
func PropStringArrayNull(description string) map[string]any {
	return map[string]any{
		"type":        []string{"array", "null"},
		"description": description,
		"items":       map[string]any{"type": "string"},
	}
}

// PropStringMap declares an object-of-strings property.
func PropStringMap(description string) map[string]any {
	return map[string]any{
		"type":                 "object",
		"description":          description,
		"additionalProperties": map[string]any{"type": "string"},
	}
}

// ---------------------------------------------------------------------------
// Transfer info helper
// ---------------------------------------------------------------------------

// TransferInfo describes a raw-byte transfer kind without depending on the
// server's transfer registry. The shape matches internal/transfers.TransferInfo.
type TransferInfo struct {
	Service       string
	Kind          string
	Domain        string
	Params        map[string]string
	Upload        bool
	Download      bool
	MaxUploadSize int64
	ContentTypes  []string
}

// BuildTransferInfoJSON renders the discoverable *_transfer_info_get payload.
func BuildTransferInfoJSON(info TransferInfo) string {
	names := make([]string, 0, len(info.Params))
	docs := make(map[string]string, len(info.Params))
	for name, value := range info.Params {
		names = append(names, name)
		docs[name] = value
	}
	sort.Strings(names)
	contentTypes := info.ContentTypes
	if contentTypes == nil {
		contentTypes = []string{"any well-formed media type"}
	}
	upload := map[string]any{
		"method":               "PUT",
		"available":            info.Upload,
		"body":                 "raw bytes",
		"filename":             "filename query param or X-File-Name header (optional)",
		"require_precondition": false,
	}
	if info.Upload {
		upload["max_upload_bytes"] = info.MaxUploadSize
		upload["content_types"] = contentTypes
	}
	return FormatJSON(map[string]any{
		"endpoint":        "/mcp/" + info.Domain + "/transfer/" + info.Service + "/" + info.Kind,
		"authentication":  "same Bearer key and identity as this MCP connection",
		"required_params": names,
		"params":          docs,
		"download": map[string]any{
			"method":           "GET",
			"available":        info.Download,
			"optional_headers": []string{"Range", "If-Match"},
		},
		"upload":       upload,
		"agent_client": fmt.Sprintf("ilnmors-mcp-file --url <MCP-origin> upload --service %s --kind %s --domain %s [--param name=value] <local-file>, or download --service %s --kind %s --domain %s [--param name=value] <local-file>", info.Service, info.Kind, info.Domain, info.Service, info.Kind, info.Domain),
	}, MaxChars(nil))
}

// TransferMaxBytes returns a service's transfer_max_bytes setting or def.
func TransferMaxBytes(cfg *config.AppConfig, service string, def int64) int64 {
	value := ServiceSetting(cfg, service, "transfer_max_bytes")
	if value == nil {
		return def
	}
	number, ok := IntValue(value)
	if !ok || number <= 0 {
		return def
	}
	return int64(number)
}

// RuneLen returns the number of Unicode code points, matching Python len(str).
func RuneLen(value string) int { return utf8.RuneCountInString(value) }
