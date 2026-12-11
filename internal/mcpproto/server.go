// Package mcpproto serves stateless MCP Streamable HTTP with JSON responses.
// A Server may be shared by concurrent clients; it never stores caller identity
// or initialization state globally. GET streams and session IDs are optional
// in MCP and are deliberately not offered, matching the Python server.
package mcpproto

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ilnmors/ilnmors-mcp/internal/accesskeys"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/limits"
)

const ProtocolVersion = "2025-11-25"
const DefaultMaxRequestBytes int64 = 8 << 20

type ToolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

type ToolHandler func(context.Context, map[string]any) (any, error)

// Tool binds an advertised schema to its handler. Nil annotations are treated
// as unclassified and require write scope, as in ScopedFastMCP.
type Tool struct {
	Name         string           `json:"name"`
	Title        string           `json:"title,omitempty"`
	Description  string           `json:"description,omitempty"`
	InputSchema  map[string]any   `json:"inputSchema"`
	OutputSchema map[string]any   `json:"outputSchema,omitempty"`
	Annotations  *ToolAnnotations `json:"annotations,omitempty"`
	Handler      ToolHandler      `json:"-"`
}

type ContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
}

// MarshalJSON keeps required fields even for valid empty text/image values.
func (b ContentBlock) MarshalJSON() ([]byte, error) {
	switch b.Type {
	case "text":
		return json.Marshal(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{b.Type, b.Text})
	case "image":
		return json.Marshal(struct {
			Type     string `json:"type"`
			Data     string `json:"data"`
			MIMEType string `json:"mimeType"`
		}{b.Type, b.Data, b.MIMEType})
	default:
		return nil, errors.New("unsupported content block type")
	}
}

type CallToolResult struct {
	Content           []ContentBlock `json:"content"`
	StructuredContent map[string]any `json:"structuredContent,omitempty"`
	IsError           bool           `json:"isError"`
}

// MarshalJSON distinguishes an absent structured result from an empty object.
func (r CallToolResult) MarshalJSON() ([]byte, error) {
	content := r.Content
	if content == nil {
		content = []ContentBlock{}
	}
	payload := map[string]any{"content": content, "isError": r.IsError}
	if r.StructuredContent != nil {
		payload["structuredContent"] = r.StructuredContent
	}
	return json.Marshal(payload)
}

// Options are copied by NewServer. Configure the supplied config and handlers
// before serving; subsequent tool registrations are synchronized.
type Options struct {
	Config          *config.AppConfig
	AccessKeyStore  accesskeys.AccessKeyStore
	CompactCatalog  bool
	Version         string
	Instructions    map[string]string
	AllowedOrigins  []string
	MaxRequestBytes int64
	Transfers       http.Handler
}

type Server struct {
	opts  Options
	mu    sync.RWMutex
	tools map[string]map[string]Tool
}

func NewServer(opts Options) *Server {
	if opts.Config == nil {
		opts.Config = config.DefaultAppConfig()
	}
	if opts.Version == "" {
		opts.Version = "0.5.2"
	}
	if opts.MaxRequestBytes <= 0 {
		opts.MaxRequestBytes = DefaultMaxRequestBytes
	}
	opts.AllowedOrigins = append([]string(nil), opts.AllowedOrigins...)
	instructions := make(map[string]string, len(opts.Instructions))
	for k, v := range opts.Instructions {
		instructions[k] = v
	}
	opts.Instructions = instructions
	return &Server{opts: opts, tools: make(map[string]map[string]Tool)}
}

func validDomain(domain string) bool {
	switch domain {
	case "pim", "knowledge", "home", "ops":
		return true
	}
	return false
}
func compactName(name string) bool {
	switch name {
	case "mcp_health_check", "tools_search", "service_read", "service_write":
		return true
	}
	return false
}
func supportedVersion(version string) bool {
	switch version {
	case ProtocolVersion, "2025-06-18", "2025-03-26":
		return true
	}
	return false
}

// RegisterTool validates and snapshots metadata so callers cannot mutate it
// while requests are reading the catalog. Replacing a tool is explicit.
func (s *Server) RegisterTool(domain string, tool Tool) error {
	if !validDomain(domain) || tool.Name == "" || tool.Handler == nil {
		return errors.New("invalid tool registration")
	}
	if tool.InputSchema == nil {
		tool.InputSchema = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	if tool.InputSchema["type"] != "object" {
		return errors.New("tool input schema must have type object")
	}
	data, err := json.Marshal(tool)
	if err != nil {
		return errors.New("invalid tool metadata")
	}
	handler := tool.Handler
	tool = Tool{}
	if err = json.Unmarshal(data, &tool); err != nil {
		return err
	}
	tool.Handler = handler
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tools[domain] == nil {
		s.tools[domain] = make(map[string]Tool)
	}
	s.tools[domain][tool.Name] = tool
	return nil
}

func (s *Server) authenticate(r *http.Request, domain string, personalOnly bool) (RequestUser, int) {
	cfg := s.opts.Config
	bearer := ""
	auth := r.Header.Get("Authorization")
	if len(auth) >= 7 && strings.EqualFold(auth[:7], "Bearer ") {
		bearer = strings.TrimSpace(auth[7:])
	}
	u := DefaultUser()
	if personalOnly && s.opts.AccessKeyStore == nil {
		return u, 401
	}
	if s.opts.AccessKeyStore != nil {
		if bearer == "" {
			return u, 401
		}
		id, presented, ok := accesskeys.SplitPresentedKey(bearer)
		if !ok {
			id, presented = accesskeys.ImportedKeyID(bearer), bearer
		}
		rec, err := s.opts.AccessKeyStore.Get(r.Context(), id)
		if err != nil || rec == nil || !rec.IsActive() || !accesskeys.DigestMatches(*rec, presented) {
			return u, 401
		}
		u.Scopes = NewStringSet(rec.Scopes...)
		u.Domains = NewStringSet(rec.Domains...)
		u.KeyID = rec.KeyID
		u.KeyKind = rec.Kind
		if rec.Kind == accesskeys.KindBridge {
			if personalOnly {
				return u, 403
			}
			u.Email = strings.ToLower(strings.TrimSpace(r.Header.Get("X-Client-User-Email")))
			if u.Email == "" {
				return u, 401
			}
			forwardedIdentity(&u, r)
			// The forwarded role may not exceed the account's own: the role recorded on the account's access keys when it
			// issued them through the UI (OIDC/LDAP session). An account without a key, or a raised role, is refused.
			stored, known, err := s.accountRole(r.Context(), u.Email)
			if err != nil {
				return u, 503
			}
			if !known {
				return u, 403
			}
			// A client may call with less than the account holds (an admin acting as user), never with more.
			forwarded := strings.TrimSpace(r.Header.Get("X-Client-User-Role")) != ""
			if forwarded && roleName(u.Role) == "admin" && stored != "admin" {
				return u, 403
			}
			if !forwarded || roleName(u.Role) == "admin" {
				u.Role = stored
			} else {
				u.Role = "user"
			}
			u.AuthVia = AuthViaAPIKeyBridge
		} else if rec.Kind == accesskeys.KindPersonal {
			u.Email = rec.Owner
			u.Role = rec.Role
			u.AuthVia = AuthViaAPIKeyPersonal
		} else {
			return u, 401
		}
		if rec.LastUsedAt == nil || time.Since(*rec.LastUsedAt) >= time.Minute {
			_ = s.opts.AccessKeyStore.TouchLastUsed(r.Context(), rec.KeyID)
		}
	} else {
		if cfg.Server.AuthToken != nil && *cfg.Server.AuthToken != "" && subtle.ConstantTimeCompare([]byte(bearer), []byte(*cfg.Server.AuthToken)) != 1 {
			return u, 401
		}
		forwardedIdentity(&u, r)
		if u.Email == "" && !cfg.Server.RequireUserHeader && cfg.Server.DefaultUser != nil {
			u.Email = *cfg.Server.DefaultUser
			if strings.TrimSpace(r.Header.Get("X-Client-User-Role")) == "" {
				u.Role = cfg.Server.DefaultRole
			}
		}
	}
	if !u.HasDomain(domain) || (domain == "ops" && !u.IsAdmin()) {
		return u, 403
	}
	return u, 0
}

// accountRole is the role an account holds in the gateway: the role recorded on its newest active access key,
// captured from its OIDC/LDAP session at issuance. ok is false when the account has no active key.
func (s *Server) accountRole(ctx context.Context, email string) (role string, ok bool, err error) {
	keys, err := s.opts.AccessKeyStore.ListForOwner(ctx, email)
	if err != nil {
		return "", false, err
	}
	var newest *accesskeys.AccessKeyRecord
	for i := range keys {
		if keys[i].IsActive() && (newest == nil || keys[i].CreatedAt.After(newest.CreatedAt)) {
			newest = &keys[i]
		}
	}
	if newest == nil {
		return "", false, nil
	}
	return roleName(newest.Role), true, nil
}

// roleName folds role spellings to what they grant: "admin" for admin and admins, else "user".
func roleName(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "admin", "admins":
		return "admin"
	default:
		return "user"
	}
}

func forwardedIdentity(u *RequestUser, r *http.Request) {
	u.Email = strings.ToLower(strings.TrimSpace(r.Header.Get("X-Client-User-Email")))
	u.Name = strings.TrimSpace(r.Header.Get("X-Client-User-Name"))
	u.UserID = strings.TrimSpace(r.Header.Get("X-Client-User-ID"))
	u.Role = strings.ToLower(strings.TrimSpace(r.Header.Get("X-Client-User-Role")))
	if u.Role == "" {
		u.Role = "user"
	}
}

// Origin-bearing requests require an explicit allowlist (or PublicURL). The
// untrusted Host header must never authorize its own Origin: that would allow
// DNS rebinding to a private listener. Non-browser clients omit Origin.
func (s *Server) validOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	origin := origins[0]
	parsed, err := url.Parse(origin)
	if err != nil || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path != "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return false
	}
	for _, allowed := range s.opts.AllowedOrigins {
		if origin == allowed {
			return true
		}
	}
	if public := s.opts.Config.Server.PublicURL; public != nil {
		u, err := url.Parse(*public)
		if err == nil && u.User == nil && origin == u.Scheme+"://"+u.Host {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	// Marshal first: an invalid handler result must not produce partial JSON.
	body, err := json.Marshal(v)
	if err != nil {
		status = 500
		body = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"Internal error"}}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
func rpcError(w http.ResponseWriter, status int, id json.RawMessage, code int, message string) {
	if id == nil {
		id = json.RawMessage("null")
	}
	writeJSON(w, status, map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
}
func accepted(header, media string) bool {
	for _, part := range strings.Split(header, ",") {
		m, p, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil || m != media {
			continue
		}
		if q, ok := p["q"]; ok {
			quality, err := strconv.ParseFloat(q, 64)
			if err != nil || !(quality > 0 && quality <= 1) {
				continue
			}
		}
		return true
	}
	return false
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.serveHTTP(w, r, false)
}

// PublicHandler returns an HTTP handler bound to the same tool catalog and
// transfer registry, but enforcing personal access keys only (bridge keys and
// legacy static-token fallback are always refused).
func (s *Server) PublicHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serveHTTP(w, r, true)
	})
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request, personalOnly bool) {
	if !s.validOrigin(r) {
		writeJSON(w, 403, map[string]string{"error": "forbidden origin"})
		return
	}
	if r.URL.Path == "/healthz" {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			w.WriteHeader(405)
			return
		}
		mode := "full"
		if s.opts.CompactCatalog {
			mode = "compact"
		}
		authMode := "local-single-user"
		if s.opts.Config.Server.RequireUserHeader {
			authMode = "openwebui-headers"
		}
		storageMode := "static"
		if s.opts.Config.HasDynamicStore() {
			storageMode = "postgresql"
		}
		writeJSON(w, 200, map[string]any{"status": "ok", "version": s.opts.Version, "tool_catalog_mode": mode, "auth_mode": authMode, "storage_mode": storageMode, "endpoints": s.endpoints()})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if len(parts) < 2 || parts[0] != "mcp" || !validDomain(parts[1]) {
		http.NotFound(w, r)
		return
	}
	domain := parts[1]
	root := len(parts) == 2 || (len(parts) == 3 && parts[2] == "")
	transfer := len(parts) >= 4 && (parts[2] == "transfer" || parts[2] == "files")
	if !root && !(transfer && s.opts.Transfers != nil) {
		http.NotFound(w, r)
		return
	}
	user, status := s.authenticate(r, domain, personalOnly)
	if status != 0 {
		writeJSON(w, status, map[string]string{"error": http.StatusText(status)})
		return
	}
	r = r.WithContext(WithUser(r.Context(), user))
	if transfer {
		s.opts.Transfers.ServeHTTP(w, r)
		return
	}
	if version := r.Header.Get("MCP-Protocol-Version"); version != "" && !supportedVersion(version) {
		rpcError(w, 400, nil, -32600, "Unsupported protocol version")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(405)
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		rpcError(w, 415, nil, -32600, "Content-Type must be application/json")
		return
	}
	if !accepted(r.Header.Get("Accept"), "application/json") || !accepted(r.Header.Get("Accept"), "text/event-stream") {
		rpcError(w, 406, nil, -32600, "Accept must include application/json and text/event-stream")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.opts.MaxRequestBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		status := 400
		if errors.As(err, &tooLarge) {
			status = 413
		}
		rpcError(w, status, nil, -32700, "Cannot read JSON message")
		return
	}
	if !utf8.Valid(body) || !json.Valid(body) {
		rpcError(w, 400, nil, -32700, "Parse error")
		return
	}
	var msg map[string]json.RawMessage
	if json.Unmarshal(body, &msg) != nil || msg == nil {
		rpcError(w, 400, nil, -32600, "Invalid Request")
		return
	}
	var version string
	if json.Unmarshal(msg["jsonrpc"], &version) != nil || version != "2.0" {
		rpcError(w, 400, nil, -32600, "Invalid Request")
		return
	}
	id, hasID := msg["id"]
	if hasID && !validID(id) {
		rpcError(w, 400, nil, -32600, "Invalid request id")
		return
	}
	var method string
	methodRaw, hasMethod := msg["method"]
	if !hasMethod {
		// Stateless mode has no outstanding server requests, but accepts valid
		// client responses without sending another JSON-RPC response.
		_, result := msg["result"]
		errorRaw, failed := msg["error"]
		validError := false
		if failed {
			var e struct {
				Code    *int    `json:"code"`
				Message *string `json:"message"`
			}
			validError = json.Unmarshal(errorRaw, &e) == nil && e.Code != nil && e.Message != nil
		}
		if !hasID || result == failed || (failed && !validError) {
			rpcError(w, 400, nil, -32600, "Invalid response")
			return
		}
		w.WriteHeader(202)
		return
	}
	if json.Unmarshal(methodRaw, &method) != nil || method == "" {
		rpcError(w, 400, nil, -32600, "Invalid Request")
		return
	}
	if _, ok := msg["result"]; ok {
		rpcError(w, 400, nil, -32600, "Invalid Request")
		return
	}
	if _, ok := msg["error"]; ok {
		rpcError(w, 400, nil, -32600, "Invalid Request")
		return
	}
	params := map[string]json.RawMessage{}
	if raw, ok := msg["params"]; ok {
		if json.Unmarshal(raw, &params) != nil || params == nil {
			if hasID {
				rpcError(w, 200, id, -32602, "Invalid params")
			} else {
				w.WriteHeader(400)
			}
			return
		}
	}
	if !hasID {
		w.WriteHeader(202)
		return
	}
	result, code, message := s.dispatch(r.Context(), domain, method, params)
	if code != 0 {
		rpcError(w, 200, id, code, message)
		return
	}
	writeJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

// endpoints reports registered native service prefixes, never configuration
// URLs, credentials, or user-specific service data.
func (s *Server) endpoints() map[string][]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	endpoints := make(map[string][]string, 4)
	for _, domain := range []string{"pim", "knowledge", "home", "ops"} {
		seen := map[string]bool{}
		names := []string{}
		for name := range s.tools[domain] {
			if compactName(name) {
				continue
			}
			if service, _, ok := strings.Cut(name, "_"); ok && !seen[service] {
				seen[service] = true
				names = append(names, service)
			}
		}
		sort.Strings(names)
		endpoints["/mcp/"+domain] = names
	}
	return endpoints
}

func validID(id json.RawMessage) bool {
	var str string
	if json.Unmarshal(id, &str) == nil && string(id) != "null" {
		return true
	}
	var num json.Number
	if json.Unmarshal(id, &num) != nil {
		return false
	}
	// MCP request IDs are integers, not fractional numbers or null.
	return len(num) > 0 && !strings.ContainsAny(string(num), ".eE")
}

func (s *Server) dispatch(ctx context.Context, domain, method string, params map[string]json.RawMessage) (any, int, string) {
	switch method {
	case "initialize":
		var requested string
		var capabilities map[string]any
		var client struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		}
		if json.Unmarshal(params["protocolVersion"], &requested) != nil || requested == "" || json.Unmarshal(params["capabilities"], &capabilities) != nil || capabilities == nil || json.Unmarshal(params["clientInfo"], &client) != nil || client.Name == "" || client.Version == "" {
			return nil, -32602, "Invalid initialize params"
		}
		if !supportedVersion(requested) {
			requested = ProtocolVersion
		}
		instructions := s.opts.Instructions[domain]
		if instructions == "" {
			instructions = Instructions(domain, s.opts.CompactCatalog)
		}
		return map[string]any{"protocolVersion": requested, "capabilities": map[string]any{"tools": map[string]any{"listChanged": false}}, "serverInfo": map[string]string{"name": "ilnmors-" + domain, "version": s.opts.Version}, "instructions": instructions}, 0, ""
	case "ping":
		return map[string]any{}, 0, ""
	case "tools/list":
		if raw, ok := params["cursor"]; ok {
			var cursor string
			if json.Unmarshal(raw, &cursor) != nil || cursor != "" {
				return nil, -32602, "Invalid cursor"
			}
		}
		s.mu.RLock()
		defer s.mu.RUnlock()
		tools := make([]Tool, 0, len(s.tools[domain]))
		user := FromContext(ctx)
		for _, tool := range s.tools[domain] {
			if (!s.opts.CompactCatalog || compactName(tool.Name)) && toolAllowed(user, tool) {
				tools = append(tools, tool)
			}
		}
		sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
		return map[string]any{"tools": tools}, 0, ""
	case "tools/call":
		var name string
		args := map[string]any{}
		if json.Unmarshal(params["name"], &name) != nil || name == "" {
			return nil, -32602, "Missing tool name"
		}
		if raw, ok := params["arguments"]; ok {
			if json.Unmarshal(raw, &args) != nil || args == nil {
				return nil, -32602, "Tool arguments must be an object"
			}
		}
		return s.callTool(ctx, domain, name, args), 0, ""
	default:
		return nil, -32601, "Method not found"
	}
}
func toolAllowed(user RequestUser, tool Tool) bool {
	return user.HasScope("write") || (user.HasScope("read") && tool.Annotations != nil && tool.Annotations.ReadOnlyHint)
}

func (s *Server) callTool(ctx context.Context, domain, name string, args map[string]any) CallToolResult {
	if s.opts.CompactCatalog && !compactName(name) {
		return s.toolError(NewRoutingErrorCode("Native service names are not directly exposed in compact mode.", "Call tools_search for this service, inspect the returned exact name/schema, then service_read or service_write. Do not repeat this direct call.", "compact_routing"))
	}
	s.mu.RLock()
	tool, ok := s.tools[domain][name]
	s.mu.RUnlock()
	if !ok {
		return s.toolError(fmt.Errorf("Unknown tool: %s", name))
	}
	if !toolAllowed(FromContext(ctx), tool) {
		return s.toolError(&PermissionDeniedError{Detail: "The current access key scopes do not permit calling this tool."})
	}
	raw, err := tool.Handler(ctx, args)
	if err != nil {
		return s.toolError(err)
	}
	switch value := raw.(type) {
	case CallToolResult:
		if value.Content == nil {
			value.Content = []ContentBlock{}
		}
		return value
	case *CallToolResult:
		if value == nil {
			return s.toolError(errors.New("invalid tool result"))
		}
		result := *value
		if result.Content == nil {
			result.Content = []ContentBlock{}
		}
		return result
	case []ContentBlock:
		if value == nil {
			value = []ContentBlock{}
		}
		return CallToolResult{Content: value}
	case string:
		rendered, failed := limits.NormalizeToolOutput(value, s.maxChars(), args)
		return CallToolResult{Content: []ContentBlock{{Type: "text", Text: rendered}}, IsError: failed}
	default:
		body, err := json.Marshal(raw)
		if err != nil {
			return s.toolError(errors.New("invalid tool result"))
		}
		result := CallToolResult{Content: []ContentBlock{{Type: "text", Text: string(body)}}}
		if object, ok := raw.(map[string]any); ok {
			result.StructuredContent = object
		}
		return result
	}
}
func (s *Server) maxChars() int {
	n := s.opts.Config.Server.DefaultMaxChars
	if n <= 0 {
		return 6000
	}
	return n
}
func (s *Server) toolError(err error) CallToolResult {
	secrets := []string{}
	for _, v := range []*string{s.opts.Config.Server.AuthToken, s.opts.Config.Server.SecretKey} {
		if v != nil {
			secrets = append(secrets, *v)
		}
	}
	rendered, _ := limits.NormalizeToolOutput("Error: "+limits.SanitizeError(err, secrets...), s.maxChars(), nil)
	var routing *RoutingError
	if errors.As(err, &routing) {
		var body map[string]any
		_ = json.Unmarshal([]byte(rendered), &body)
		body["error"] = routing.Code
		body["next_action"] = routing.NextAction
		body["repeat_unchanged"] = false
		rendered = limits.FormatJSON(body, s.maxChars())
	}
	return CallToolResult{Content: []ContentBlock{{Type: "text", Text: rendered}}, IsError: true}
}

// Caller identity lives in the transport context shared by the new health and
// transfer packages. A nil set retains legacy full-access defaults; an explicit
// empty set grants nothing. Always authenticate before exposing these handlers.
type StringSet map[string]struct{}

func NewStringSet(values ...string) StringSet {
	set := make(StringSet, len(values))
	for _, value := range values {
		if value = strings.ToLower(strings.TrimSpace(value)); value != "" {
			set[value] = struct{}{}
		}
	}
	return set
}
func (s StringSet) Has(value string) bool { _, ok := s[value]; return ok }
func FullScopes() StringSet               { return NewStringSet("read", "write") }
func FullDomains() StringSet              { return NewStringSet("pim", "knowledge", "home", "ops") }

const AuthViaAPIKeyPersonal = "api-key-personal"
const AuthViaAPIKeyBridge = "api-key-bridge"

type RequestUser struct {
	Email, Name, UserID, Role string
	Scopes, Domains           StringSet
	KeyKind, KeyID, AuthVia   string
}

func DefaultUser() RequestUser {
	return RequestUser{Role: "user", Scopes: FullScopes(), Domains: FullDomains(), AuthVia: "legacy"}
}
func (u RequestUser) IsAdmin() bool {
	role := strings.ToLower(strings.TrimSpace(u.Role))
	return role == "admin" || role == "admins"
}
func (u RequestUser) HasScope(scope string) bool {
	if u.Scopes == nil {
		return FullScopes().Has(scope)
	}
	return u.Scopes.Has(scope)
}
func (u RequestUser) HasDomain(domain string) bool {
	if u.Domains == nil {
		return FullDomains().Has(domain)
	}
	return u.Domains.Has(domain)
}
func (u RequestUser) NormalizedEmail() string { return strings.ToLower(strings.TrimSpace(u.Email)) }

type callerKey struct{}

// WithUser snapshots scopes and domains to keep concurrent requests isolated.
func WithUser(ctx context.Context, user RequestUser) context.Context {
	if user.Role == "" {
		user.Role = "user"
	}
	if user.AuthVia == "" {
		user.AuthVia = "legacy"
	}
	if user.Scopes == nil {
		user.Scopes = FullScopes()
	} else {
		copy := make(StringSet, len(user.Scopes))
		for k := range user.Scopes {
			copy[k] = struct{}{}
		}
		user.Scopes = copy
	}
	if user.Domains == nil {
		user.Domains = FullDomains()
	} else {
		copy := make(StringSet, len(user.Domains))
		for k := range user.Domains {
			copy[k] = struct{}{}
		}
		user.Domains = copy
	}
	return context.WithValue(ctx, callerKey{}, user)
}
func FromContext(ctx context.Context) RequestUser {
	if ctx != nil {
		if user, ok := ctx.Value(callerKey{}).(RequestUser); ok {
			return user
		}
	}
	return DefaultUser()
}

var ErrPermissionDenied = errors.New("permission denied")

type PermissionDeniedError struct{ Detail string }

func (e *PermissionDeniedError) Error() string { return e.Detail }
func (e *PermissionDeniedError) Unwrap() error { return ErrPermissionDenied }
func RequireUserEmail(ctx context.Context, requireHeader bool) (string, error) {
	if email := FromContext(ctx).NormalizedEmail(); email != "" {
		return email, nil
	}
	detail := "No user email configured for this request."
	if requireHeader {
		detail = "User identity header (X-Client-User-Email) is missing; refusing access to personal service data."
	}
	return "", &PermissionDeniedError{Detail: detail}
}

// RoutingError carries recovery guidance through wrapped handler errors.
type RoutingError struct{ Detail, NextAction, Code string }

func (e *RoutingError) Error() string { return e.Detail }
func NewRoutingErrorCode(detail, nextAction, code string) *RoutingError {
	if code == "" {
		code = "invalid_tool"
	}
	return &RoutingError{Detail: detail, NextAction: nextAction, Code: code}
}

// Instructions ports the Python domain entry guidance.
func Instructions(domain string, compact bool) string {
	route := "Use only the tools exposed by this server and their argument schemas. "
	if compact {
		route = "Call tools_search(query=service), then search one exact returned name for its argument schema. " +
			"Call service_read or service_write with that tool_name and arguments. " +
			"Native names are router targets, not directly exposed functions. "
	}
	domainMap := map[string]string{
		"pim":       "OxiCloud=calendars/contacts/files; Kaneo=TODO/Kanban workspaces/projects/columns/tasks",
		"knowledge": "Outline=wiki; BookStack=books/pages; Linkding=bookmarks; Immich=photos/albums; Readur=OCR documents/labels",
		"home":      "Sure=finance; Tandoor=recipes/meals/shopping; Mastodon=social posts",
		"ops":       "Forgejo=Git/issues/releases; Prometheus=metrics; Loki=logs (admin only)",
	}[domain]
	if domainMap == "" {
		domainMap = domain
	}

	var b strings.Builder
	b.WriteString("Homelab ")
	b.WriteString(strings.ToUpper(domain))
	b.WriteString(" usage. ERROR CONTRACT: a result with terminal=true ends tool use for this task. Make NO further tool calls, including search/health/file/chat tools; give a final answer explaining the blocker. ")
	b.WriteString("Domain map: ")
	b.WriteString(domainMap)
	b.WriteString(". Discover actual availability. ")
	b.WriteString(route)
	b.WriteString("Use client-exposed prefixes verbatim. If only search_tools/call_tool are available, discover this server's wrappers there first. ")
	b.WriteString("Never invent tools, substitute notes/chat search, or use display_file to invoke MCP. If no connector tools are available, report the missing connection and stop. ")
	b.WriteString("For zero matches, broaden once to the service name; if still empty, report unsupported/unavailable. ")
	b.WriteString("For argument errors, inspect the exact schema and correct once. Never repeat an unchanged failing call. Stop on auth/permission errors; verify state before retrying an uncertain write. ")
	b.WriteString("Search accepts singular/plural and Korean action words. service_counts is the full visible inventory; filtered matches are not all capabilities. Use access=write for write tools. ")
	b.WriteString("Continue lists only with returned next_offset/next_cursor while has_more. Writes require user intent. Health success is not proof all tools work. ")
	b.WriteString("Files: any service may offer transfers; discover <service>_<resource>_transfer_info_get (e.g. oxicloud_file_transfer_info_get; Open WebUI attachments use the OxiCloud File Transfer toolkit). Never paste file base64 into chat. ")
	b.WriteString("Finish with a concise user-visible result or a specific blocker, in the user's language.")
	return b.String()
}
