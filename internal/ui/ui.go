// Package ui implements the hardened public-facing OIDC self-service Web UI
// (listener port 8091) for ilnmors-mcp.
//
// The UI listener mounts zero /mcp/* routes. It only serves the login flow,
// the /api/me, key-management, and access-key endpoints, health, and embedded
// static assets.
package ui

import (
	"bytes"
	"context"
	"crypto/hmac"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"net"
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
	"github.com/ilnmors/ilnmors-mcp/internal/crypto"
	"github.com/ilnmors/ilnmors-mcp/internal/oidc"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
)

const (
	maxMutationBodyBytes = 16 * 1024
	maxRateLimiterKeys   = 4096
	defaultSessionTTL    = 28800
)

const cspHeader = "default-src 'none'; " +
	"script-src 'self'; " +
	"style-src 'self'; " +
	"img-src 'self' data:; " +
	"connect-src 'self'; " +
	"form-action 'self'; " +
	"frame-ancestors 'none'; " +
	"base-uri 'none'"

//go:embed static/*
var embeddedStatic embed.FS

type staticAsset struct {
	contentType string
	content     []byte
}

var staticAssets = mustLoadStaticAssets()

func mustLoadStaticAssets() map[string]staticAsset {
	definitions := map[string]string{
		"app.css":     "text/css; charset=utf-8",
		"app.js":      "application/javascript; charset=utf-8",
		"favicon.svg": "image/svg+xml",
	}
	assets := make(map[string]staticAsset, len(definitions))
	for name, contentType := range definitions {
		content, err := embeddedStatic.ReadFile("static/" + name)
		if err != nil {
			panic("ui: embedded static asset missing: " + name)
		}
		assets[name] = staticAsset{contentType: contentType, content: content}
	}
	return assets
}

const indexHTML = `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>ilnmors-mcp</title>
  <link rel="icon" type="image/svg+xml" href="/static/favicon.svg">
  <link rel="stylesheet" href="/static/app.css">
</head>
<body>
  <header class="topbar">
    <div class="topbar-inner">
      <a class="brand" href="/">
        <img class="brand-icon" src="/static/favicon.svg" alt="" width="24" height="24">
        <span class="brand-title">ilnmors-mcp</span>
      </a>
      <div id="user-controls" class="user-controls"></div>
    </div>
  </header>
  <main class="container">
    <section id="banner" class="banner hidden" role="status" aria-live="polite"></section>
    <section id="login-view" class="card login-card hidden">
      <img class="login-icon" src="/static/favicon.svg" alt="" width="48" height="48">
      <h1>ilnmors-mcp</h1>
      <a class="btn btn-primary btn-block" href="/auth/login">Sign in with Authelia</a>
    </section>
    <section id="dashboard-view" class="hidden">
      <div class="dash-head">
        <div class="dash-title-row">
          <h1>API Keys</h1>
          <span id="summary-pill" class="summary-pill"></span>
        </div>
        <div id="domain-tabs" class="domain-tabs" role="tablist" aria-label="Filter by domain"></div>
      </div>
      <section id="access-keys-section" class="domain-section hidden">
        <h2 class="domain-heading">MCP Access Keys</h2>
        <p class="access-keys-hint">
          Bearer keys that MCP clients (agents, OpenWebUI connections) use on the internal
          /mcp endpoints. Personal keys act as you; admins can also issue shared bridge keys.
        </p>
        <div id="access-key-created" class="card hidden"></div>
        <div id="access-keys-list" class="access-key-list"></div>
        <form id="access-key-form" class="card" autocomplete="off"></form>
      </section>
      <div id="services-root" class="services-root"></div>
    </section>
  </main>
  <script src="/static/app.js" defer></script>
</body>
</html>
`

const authErrorHTML = `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Sign-in Error — ilnmors-mcp</title>
  <link rel="icon" type="image/svg+xml" href="/static/favicon.svg">
  <link rel="stylesheet" href="/static/app.css">
</head>
<body>
  <main class="container">
    <section class="card login-card">
      <img class="login-icon" src="/static/favicon.svg" alt="" width="48" height="48">
      <h1>Sign-in failed</h1>
      <p class="error-note">Session expired or verification failed.</p>
      <a class="btn btn-primary btn-block" href="/auth/login">Try again</a>
    </section>
  </main>
</body>
</html>
`

// OIDCProvider is the subset of oidc.Client used by the UI.
type OIDCProvider interface {
	StartLogin(ctx context.Context) (authURL string, stateCookie string, err error)
	HandleCallback(ctx context.Context, code, state, stateCookie string) (*oidc.AuthenticatedUser, error)
}

// Dependencies are the runtime collaborators of the UI listener.
type Dependencies struct {
	Store          store.CredentialStore
	Keyring        *crypto.KeyRing
	OIDC           OIDCProvider
	AccessKeyStore accesskeys.AccessKeyStore
	// HTTPClient is used only by the SSRF-safe connection test endpoint.
	// Redirects are always disabled regardless of this client's settings.
	HTTPClient *http.Client
}

// BuildUIHandler returns the hardened Web UI handler (ZERO /mcp/* routes).
func BuildUIHandler(cfg *config.AppConfig, deps Dependencies) (http.Handler, error) {
	if cfg == nil {
		return nil, errors.New("ui: configuration is required")
	}
	if deps.Store == nil {
		return nil, errors.New("ui: credential store is required")
	}
	if deps.Keyring == nil {
		return nil, errors.New("ui: keyring is required")
	}
	if deps.OIDC == nil {
		return nil, errors.New("ui: OIDC provider is required")
	}

	secureCookies := isHTTPSPublic(cfg)
	sessionTTL := cfg.Oidc.SessionTTLSeconds
	if sessionTTL <= 0 {
		sessionTTL = defaultSessionTTL
	}

	server := &uiServer{
		cfg:             cfg,
		store:           deps.Store,
		keyring:         deps.Keyring,
		oidc:            deps.OIDC,
		accessKeyStore:  deps.AccessKeyStore,
		httpClient:      deps.HTTPClient,
		secureCookies:   secureCookies,
		sessionCookie:   unprefixedOrHost(secureCookies, "mcp_session"),
		stateCookie:     unprefixedOrHost(secureCookies, "mcp_oidc"),
		sessionTTL:      int64(sessionTTL),
		authLimiter:     NewSlidingWindowRateLimiter(20, time.Minute, maxRateLimiterKeys),
		mutateLimiter:   NewSlidingWindowRateLimiter(30, time.Minute, maxRateLimiterKeys),
		connectionLimit: NewSlidingWindowRateLimiter(12, time.Minute, maxRateLimiterKeys),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", server.handleHealthz)
	mux.HandleFunc("/", server.handleRootFallback)
	mux.HandleFunc("GET /favicon.ico", server.handleFavicon)
	mux.HandleFunc("GET /static/{file}", server.handleStatic)
	mux.HandleFunc("GET /auth/login", server.handleAuthLogin)
	mux.HandleFunc("GET /auth/oidc/callback", server.handleAuthCallback)
	mux.HandleFunc("POST /auth/logout", server.handleAuthLogout)
	mux.HandleFunc("GET /api/me", server.handleAPIMe)
	mux.HandleFunc("GET /api/keys", server.handleAPIListKeys)
	mux.HandleFunc("PUT /api/keys/{service}", server.handleAPIPutKey)
	mux.HandleFunc("DELETE /api/keys/{service}", server.handleAPIDeleteKey)
	mux.HandleFunc("POST /api/keys/{service}/test", server.handleAPITestKey)
	mux.HandleFunc("GET /api/access-keys", server.handleAPIListAccessKeys)
	mux.HandleFunc("POST /api/access-keys", server.handleAPICreateAccessKey)
	mux.HandleFunc("DELETE /api/access-keys/{key_id}", server.handleAPIRevokeAccessKey)

	return securityHeadersMiddleware(mux), nil
}

func unprefixedOrHost(secure bool, name string) string {
	if secure {
		return "__Host-" + name
	}
	return name
}

func isHTTPSPublic(cfg *config.AppConfig) bool {
	if cfg == nil || cfg.Server.PublicURL == nil {
		return false
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(*cfg.Server.PublicURL)), "https://")
}

// securityHeadersMiddleware applies the strict headers to every response,
// including errors, 404s, and static files.
func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers := w.Header()
		headers.Set("Content-Security-Policy", cspHeader)
		headers.Set("X-Content-Type-Options", "nosniff")
		headers.Set("X-Frame-Options", "DENY")
		headers.Set("Referrer-Policy", "no-referrer")
		headers.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()")
		if strings.HasPrefix(r.URL.Path, "/static/") || r.URL.Path == "/favicon.ico" {
			headers.Set("Cache-Control", "public, max-age=300")
		} else {
			headers.Set("Cache-Control", "no-store")
			headers.Set("Pragma", "no-cache")
		}
		next.ServeHTTP(w, r)
	})
}

type uiServer struct {
	cfg            *config.AppConfig
	store          store.CredentialStore
	keyring        *crypto.KeyRing
	oidc           OIDCProvider
	accessKeyStore accesskeys.AccessKeyStore
	httpClient     *http.Client

	secureCookies bool
	sessionCookie string
	stateCookie   string
	sessionTTL    int64

	authLimiter     *SlidingWindowRateLimiter
	mutateLimiter   *SlidingWindowRateLimiter
	connectionLimit *SlidingWindowRateLimiter
}

// --- Response helpers ---

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeHTML(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

type apiError struct {
	status  int
	message string
}

func (e *apiError) write(w http.ResponseWriter) {
	writeJSON(w, e.status, map[string]any{"error": e.message})
}

func internalError(w http.ResponseWriter) {
	writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "internal error"})
}

// --- Sessions and cookies ---

func (s *uiServer) session(r *http.Request) map[string]any {
	cookie, err := r.Cookie(s.sessionCookie)
	if err != nil || cookie.Value == "" {
		return nil
	}
	data, err := s.keyring.VerifyToken(crypto.PurposeSession, cookie.Value, 0)
	if err != nil {
		return nil
	}
	email, _ := data["email"].(string)
	jti, _ := data["jti"].(string)
	if email == "" || jti == "" {
		return nil
	}
	return data
}

func (s *uiServer) setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		Secure:   s.secureCookies,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *uiServer) clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(1, 0).UTC(),
		Secure:   s.secureCookies,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// --- CSRF / origin ---

func (s *uiServer) expectedOrigin(r *http.Request) string {
	if s.cfg.Server.PublicURL != nil {
		if parsed, err := url.Parse(strings.TrimSpace(*s.cfg.Server.PublicURL)); err == nil && parsed.Scheme != "" && parsed.Host != "" {
			return strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host)
		}
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + strings.ToLower(r.Host)
}

// checkCSRFAndOrigin enforces all mutation layers: a SameSite=Lax session
// cookie (checked by the caller), an Origin/Sec-Fetch-Site check against
// public_url, and the per-session X-CSRF-Token header.
func (s *uiServer) checkCSRFAndOrigin(r *http.Request, session map[string]any) *apiError {
	expected := s.expectedOrigin(r)
	origin := strings.ToLower(strings.TrimSpace(r.Header.Get("Origin")))
	if origin != "" {
		if !hmac.Equal([]byte(origin), []byte(expected)) {
			return &apiError{status: http.StatusForbidden, message: "invalid origin"}
		}
	} else {
		fetchSite := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
		if fetchSite != "" && fetchSite != "same-origin" {
			return &apiError{status: http.StatusForbidden, message: "cross-site request blocked"}
		}
	}

	jti, _ := session["jti"].(string)
	if !s.keyring.VerifyCSRFToken(jti, r.Header.Get("X-CSRF-Token")) {
		return &apiError{status: http.StatusForbidden, message: "invalid csrf token"}
	}
	return nil
}

// --- Body parsing ---

func readJSONBody(w http.ResponseWriter, r *http.Request) (map[string]any, *apiError) {
	if rawLength := strings.TrimSpace(r.Header.Get("Content-Length")); rawLength != "" {
		if length, err := strconv.ParseInt(rawLength, 10, 64); err == nil && length > maxMutationBodyBytes {
			return nil, &apiError{status: http.StatusRequestEntityTooLarge, message: "payload too large"}
		}
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxMutationBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) || len(raw) > maxMutationBodyBytes {
			return nil, &apiError{status: http.StatusRequestEntityTooLarge, message: "payload too large"}
		}
		return nil, &apiError{status: http.StatusBadRequest, message: "invalid json"}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}

	decoder := json.NewDecoder(bytes.NewReader(raw))
	var parsed any
	if err := decoder.Decode(&parsed); err != nil {
		return nil, &apiError{status: http.StatusBadRequest, message: "invalid json"}
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, &apiError{status: http.StatusBadRequest, message: "invalid json"}
	}
	object, ok := parsed.(map[string]any)
	if !ok {
		return nil, &apiError{status: http.StatusBadRequest, message: "json object required"}
	}
	return object, nil
}

// --- Route handlers ---

func (s *uiServer) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	// The public listener exposes minimal health only: no version, auth mode,
	// or service list.
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *uiServer) handleRootFallback(w http.ResponseWriter, r *http.Request) {
	// "/" is the methodless ServeMux fallback: every unknown path (including
	// /mcp/*) is a plain 404 for any method, and only the exact root is the UI.
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	writeHTML(w, http.StatusOK, indexHTML)
}

func (s *uiServer) handleFavicon(w http.ResponseWriter, r *http.Request) {
	s.writeStatic(w, r, "favicon.svg")
}

func (s *uiServer) handleStatic(w http.ResponseWriter, r *http.Request) {
	s.writeStatic(w, r, r.PathValue("file"))
}

func (s *uiServer) writeStatic(w http.ResponseWriter, r *http.Request, name string) {
	asset, ok := staticAssets[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", asset.contentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(asset.content)
}

func (s *uiServer) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if !s.authLimiter.Allow(clientIPKey(r)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many requests"})
		return
	}
	authURL, stateCookie, err := s.oidc.StartLogin(r.Context())
	if err != nil {
		writeHTML(w, http.StatusBadGateway, authErrorHTML)
		return
	}
	s.setCookie(w, s.stateCookie, stateCookie, 300)
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (s *uiServer) handleAuthCallback(w http.ResponseWriter, r *http.Request) {
	if !s.authLimiter.Allow(clientIPKey(r)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many requests"})
		return
	}

	query := r.URL.Query()
	if query.Get("error") != "" {
		s.clearCookie(w, s.stateCookie)
		writeHTML(w, http.StatusBadRequest, authErrorHTML)
		return
	}

	code := strings.TrimSpace(query.Get("code"))
	state := strings.TrimSpace(query.Get("state"))
	stateCookie := ""
	if cookie, err := r.Cookie(s.stateCookie); err == nil {
		stateCookie = cookie.Value
	}

	user, err := s.oidc.HandleCallback(r.Context(), code, state, stateCookie)
	if err != nil || user == nil || user.Email == "" {
		s.clearCookie(w, s.stateCookie)
		writeHTML(w, http.StatusUnauthorized, authErrorHTML)
		return
	}

	groups := append([]string(nil), user.Groups...)
	if groups == nil {
		groups = []string{}
	}
	sessionToken, err := s.keyring.SignToken(crypto.PurposeSession, map[string]any{
		"email":    user.Email,
		"name":     user.Name,
		"groups":   groups,
		"is_admin": user.IsAdmin,
	}, s.sessionTTL)
	if err != nil {
		s.clearCookie(w, s.stateCookie)
		writeHTML(w, http.StatusInternalServerError, authErrorHTML)
		return
	}

	s.clearCookie(w, s.stateCookie)
	s.setCookie(w, s.sessionCookie, sessionToken, int(s.sessionTTL))
	http.Redirect(w, r, "/", http.StatusFound)
}

func (s *uiServer) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	session := s.session(r)
	if session == nil {
		s.clearCookie(w, s.sessionCookie)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if err := s.checkCSRFAndOrigin(r, session); err != nil {
		err.write(w)
		return
	}
	s.clearCookie(w, s.sessionCookie)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *uiServer) handleAPIMe(w http.ResponseWriter, r *http.Request) {
	session := s.session(r)
	if session == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"authenticated": false})
		return
	}
	email, _ := session["email"].(string)
	name, _ := session["name"].(string)
	if name == "" {
		name = email
	}
	jti, _ := session["jti"].(string)
	csrfToken, err := s.keyring.CSRFTokenFor(jti)
	if err != nil {
		internalError(w)
		return
	}
	isAdmin, _ := session["is_admin"].(bool)
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated":       true,
		"email":               email,
		"name":                name,
		"is_admin":            isAdmin,
		"access_keys_enabled": s.accessKeyStore != nil,
		"csrf_token":          csrfToken,
	})
}

func (s *uiServer) handleAPIListKeys(w http.ResponseWriter, r *http.Request) {
	session := s.session(r)
	if session == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	email, _ := session["email"].(string)
	isAdmin, _ := session["is_admin"].(bool)

	saved, err := s.store.ListConfigured(r.Context(), email)
	if err != nil {
		internalError(w)
		return
	}
	services := ConfiguredUserServices(s.cfg, isAdmin)
	items := make([]map[string]any, 0, len(services))
	for _, spec := range services {
		updatedAt, configured := saved[spec.Name]
		items = append(items, spec.ToPublicDict(configured, updatedAt))
	}
	writeJSON(w, http.StatusOK, map[string]any{"services": items})
}

func (s *uiServer) resolveService(rawName string, isAdmin bool) (string, *apiError) {
	name := strings.ToLower(strings.TrimSpace(rawName))
	if _, ok := ServiceCatalog[name]; !ok || serviceBaseURL(s.cfg, name) == "" {
		return "", &apiError{status: http.StatusNotFound, message: "unknown service"}
	}
	if ServiceCatalog[name].AdminOnly && !isAdmin {
		return "", &apiError{status: http.StatusForbidden, message: "forbidden"}
	}
	return name, nil
}

func (s *uiServer) handleAPIPutKey(w http.ResponseWriter, r *http.Request) {
	session := s.session(r)
	if session == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	if err := s.checkCSRFAndOrigin(r, session); err != nil {
		err.write(w)
		return
	}
	email, _ := session["email"].(string)
	isAdmin, _ := session["is_admin"].(bool)
	if !s.mutateLimiter.Allow(config.NormalizeEmail(email)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many requests"})
		return
	}
	service, svcErr := s.resolveService(r.PathValue("service"), isAdmin)
	if svcErr != nil {
		svcErr.write(w)
		return
	}
	body, bodyErr := readJSONBody(w, r)
	if bodyErr != nil {
		bodyErr.write(w)
		return
	}
	cleaned, err := ValidateCredentialPayload(service, body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	updatedAt, err := s.store.Upsert(r.Context(), email, service, cleaned)
	if err != nil {
		internalError(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"service":    service,
		"configured": true,
		"updated_at": updatedAt,
	})
}

func (s *uiServer) handleAPIDeleteKey(w http.ResponseWriter, r *http.Request) {
	session := s.session(r)
	if session == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	if err := s.checkCSRFAndOrigin(r, session); err != nil {
		err.write(w)
		return
	}
	email, _ := session["email"].(string)
	isAdmin, _ := session["is_admin"].(bool)
	if !s.mutateLimiter.Allow(config.NormalizeEmail(email)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many requests"})
		return
	}
	service, svcErr := s.resolveService(r.PathValue("service"), isAdmin)
	if svcErr != nil {
		svcErr.write(w)
		return
	}
	deleted, err := s.store.Delete(r.Context(), email, service)
	if err != nil {
		internalError(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"service":    service,
		"configured": false,
		"deleted":    deleted,
	})
}

func (s *uiServer) handleAPITestKey(w http.ResponseWriter, r *http.Request) {
	session := s.session(r)
	if session == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	if err := s.checkCSRFAndOrigin(r, session); err != nil {
		err.write(w)
		return
	}
	email, _ := session["email"].(string)
	isAdmin, _ := session["is_admin"].(bool)
	if !s.connectionLimit.Allow(config.NormalizeEmail(email)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many requests"})
		return
	}
	service, svcErr := s.resolveService(r.PathValue("service"), isAdmin)
	if svcErr != nil {
		svcErr.write(w)
		return
	}

	body, bodyErr := readJSONBody(w, r)
	if bodyErr != nil {
		bodyErr.write(w)
		return
	}

	var creds map[string]string
	if len(body) > 0 {
		cleaned, err := ValidateCredentialPayload(service, body)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		creds = cleaned
	} else {
		stored, err := s.store.Get(r.Context(), email, service)
		if err != nil {
			internalError(w)
			return
		}
		if len(stored) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok":          false,
				"status":      "not_configured",
				"http_status": nil,
			})
			return
		}
		creds = stored
	}

	result := TestServiceConnection(r.Context(), s.cfg, service, creds, s.httpClient)
	writeJSON(w, http.StatusOK, result)
}

// --- Access keys ---

// requireAccessKeyStore returns nil when the session and store are usable.
func (s *uiServer) requireAccessKeyStore(session map[string]any) *apiError {
	if session == nil {
		return &apiError{status: http.StatusUnauthorized, message: "unauthorized"}
	}
	if s.accessKeyStore == nil {
		return &apiError{status: http.StatusNotFound, message: "access keys are not enabled"}
	}
	return nil
}

func (s *uiServer) handleAPIListAccessKeys(w http.ResponseWriter, r *http.Request) {
	session := s.session(r)
	if err := s.requireAccessKeyStore(session); err != nil {
		err.write(w)
		return
	}
	email, _ := session["email"].(string)
	records, err := s.accessKeyStore.ListForOwner(r.Context(), email)
	if err != nil {
		internalError(w)
		return
	}
	items := make([]map[string]any, 0, len(records))
	for _, record := range records {
		items = append(items, record.ToPublicDict())
	}
	writeJSON(w, http.StatusOK, map[string]any{"access_keys": items})
}

func (s *uiServer) handleAPICreateAccessKey(w http.ResponseWriter, r *http.Request) {
	session := s.session(r)
	if err := s.requireAccessKeyStore(session); err != nil {
		err.write(w)
		return
	}
	if err := s.checkCSRFAndOrigin(r, session); err != nil {
		err.write(w)
		return
	}
	email, _ := session["email"].(string)
	isAdmin, _ := session["is_admin"].(bool)
	if !s.mutateLimiter.Allow(config.NormalizeEmail(email)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many requests"})
		return
	}

	body, bodyErr := readJSONBody(w, r)
	if bodyErr != nil {
		bodyErr.write(w)
		return
	}

	// Owner and role are derived from the validated OIDC session only; the
	// request payload may never choose them.
	supported := map[string]struct{}{
		"name": {}, "kind": {}, "domains": {}, "scopes": {}, "expires_at": {},
	}
	unknown := make([]string, 0)
	for key := range body {
		if _, ok := supported[key]; !ok {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "Unsupported field(s): " + strings.Join(unknown, ", "),
		})
		return
	}

	spec, err := accesskeys.ValidateIssueRequest(accesskeys.IssueRequest{
		Name:      body["name"],
		Kind:      body["kind"],
		Domains:   body["domains"],
		Scopes:    body["scopes"],
		ExpiresAt: body["expires_at"],
		IsAdmin:   isAdmin,
	})
	if err != nil {
		switch {
		case errors.Is(err, accesskeys.ErrForbidden):
			writeJSON(w, http.StatusForbidden, map[string]any{"error": err.Error()})
		case errors.Is(err, accesskeys.ErrValidation):
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		}
		return
	}

	presented, keyID, prefix, digest, err := accesskeys.GenerateAccessKey()
	if err != nil {
		internalError(w)
		return
	}
	role := "user"
	if isAdmin {
		role = "admin"
	}
	record := accesskeys.AccessKeyRecord{
		KeyID:     keyID,
		Prefix:    prefix,
		KeyDigest: digest,
		Name:      spec.Name,
		Owner:     config.NormalizeEmail(email),
		Role:      role,
		Kind:      spec.Kind,
		Domains:   spec.Domains,
		Scopes:    spec.Scopes,
		CreatedAt: time.Now().UTC(),
		ExpiresAt: spec.ExpiresAt,
	}
	if err := s.accessKeyStore.Create(r.Context(), record); err != nil {
		internalError(w)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"created": true,
		// The raw key is returned exactly once and never stored or listed again.
		"key":        presented,
		"access_key": record.ToPublicDict(),
	})
}

func (s *uiServer) handleAPIRevokeAccessKey(w http.ResponseWriter, r *http.Request) {
	session := s.session(r)
	if err := s.requireAccessKeyStore(session); err != nil {
		err.write(w)
		return
	}
	if err := s.checkCSRFAndOrigin(r, session); err != nil {
		err.write(w)
		return
	}
	email, _ := session["email"].(string)
	isAdmin, _ := session["is_admin"].(bool)
	if !s.mutateLimiter.Allow(config.NormalizeEmail(email)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "too many requests"})
		return
	}

	keyID := strings.TrimSpace(r.PathValue("key_id"))
	record, err := s.accessKeyStore.Get(r.Context(), keyID)
	if err != nil {
		internalError(w)
		return
	}
	if record == nil || (record.Owner != config.NormalizeEmail(email) && !isAdmin) {
		// 404 for both unknown and foreign keys (no existence probing).
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown key"})
		return
	}
	changed, err := s.accessKeyStore.Revoke(r.Context(), keyID)
	if err != nil {
		internalError(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"revoked":         changed,
		"already_revoked": record.RevokedAt != nil,
		"key_id":          keyID,
	})
}

// --- Rate limiting ---

// SlidingWindowRateLimiter is a bounded in-memory sliding-window limiter. It
// caps both requests per window and the number of tracked keys, so a public
// listener cannot be used to exhaust memory.
type SlidingWindowRateLimiter struct {
	mu          sync.Mutex
	maxRequests int
	window      time.Duration
	maxKeys     int
	buckets     map[string][]time.Time
	now         func() time.Time
}

// NewSlidingWindowRateLimiter builds a limiter. maxKeys <= 0 means one key.
func NewSlidingWindowRateLimiter(maxRequests int, window time.Duration, maxKeys int) *SlidingWindowRateLimiter {
	if maxKeys <= 0 {
		maxKeys = 1
	}
	return &SlidingWindowRateLimiter{
		maxRequests: maxRequests,
		window:      window,
		maxKeys:     maxKeys,
		buckets:     make(map[string][]time.Time),
		now:         time.Now,
	}
}

// Allow reports whether one more request for key fits in the window.
func (l *SlidingWindowRateLimiter) Allow(key string) bool {
	return l.allowAt(key, l.now())
}

func (l *SlidingWindowRateLimiter) allowAt(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.maxRequests <= 0 {
		return false
	}
	cutoff := now.Add(-l.window)

	if len(l.buckets) >= l.maxKeys {
		if _, exists := l.buckets[key]; !exists {
			// Evict expired buckets first; if still full, evict an arbitrary
			// (oldest-by-iteration) bucket to keep memory bounded.
			for candidate, timestamps := range l.buckets {
				if len(timestamps) == 0 || timestamps[len(timestamps)-1].Before(cutoff) {
					delete(l.buckets, candidate)
				}
			}
			if len(l.buckets) >= l.maxKeys {
				for candidate := range l.buckets {
					delete(l.buckets, candidate)
					break
				}
			}
		}
	}

	timestamps := l.buckets[key]
	first := 0
	for first < len(timestamps) && timestamps[first].Before(cutoff) {
		first++
	}
	if first > 0 {
		timestamps = timestamps[first:]
	}
	if len(timestamps) >= l.maxRequests {
		l.buckets[key] = timestamps
		return false
	}
	timestamps = append(timestamps, now)
	l.buckets[key] = timestamps
	return true
}

// clientIPKey mirrors the Python limiter key: first X-Forwarded-For hop, then
// the socket address, capped at 64 code points.
func clientIPKey(r *http.Request) string {
	if forwarded := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); forwarded != "" {
		first := strings.TrimSpace(strings.Split(forwarded, ",")[0])
		if first != "" {
			return truncateRunes(first, 64)
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		return truncateRunes(host, 64)
	}
	if r.RemoteAddr != "" {
		return truncateRunes(r.RemoteAddr, 64)
	}
	return "unknown"
}

func truncateRunes(value string, limit int) string {
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	return string([]rune(value)[:limit])
}
