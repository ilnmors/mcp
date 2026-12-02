// Package oidc implements hardened OIDC Authorization Code Flow with PKCE (S256),
// asymmetric-only JWKS ID-token verification, and userinfo subject cross-checking.
package oidc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"

	"github.com/ilnmors/ilnmors-mcp/internal/crypto"
)

const (
	stateTTLSeconds     = 300
	discoveryTTL        = time.Hour
	maxHTTPResponseSize = 1 << 20 // 1 MiB
)

var allowedIDTokenAlgs = []string{"RS256", "RS384", "RS512", "ES256", "ES384", "ES512", "PS256"}

var ErrOIDC = errors.New("oidc error")

// Config configures the OIDC relying party.
type Config struct {
	Issuer        string
	ClientID      string
	ClientSecret  string
	PublicURL     string
	Scopes        []string
	GroupsClaim   string
	AllowedGroups []string
	AdminGroups   []string
	AuthMethod    string // "client_secret_basic" (default) or "client_secret_post"
	HTTPClient    *http.Client
}

// AuthenticatedUser represents a verified OIDC user identity.
type AuthenticatedUser struct {
	Email   string   `json:"email"`
	Name    string   `json:"name"`
	Groups  []string `json:"groups"`
	IsAdmin bool     `json:"is_admin"`
}

// Client is an OIDC relying party compatible with Authelia.
type Client struct {
	cfg        Config
	keyring    *crypto.KeyRing
	httpClient *http.Client

	mu           sync.Mutex
	provider     *gooidc.Provider
	providerExp  time.Time
	userInfoURL  string
}

// NewClient constructs a validated OIDC Client.
func NewClient(cfg Config, keyring *crypto.KeyRing) (*Client, error) {
	if strings.TrimSpace(cfg.Issuer) == "" || strings.TrimSpace(cfg.ClientID) == "" || strings.TrimSpace(cfg.ClientSecret) == "" {
		return nil, fmt.Errorf("%w: OIDC configuration is incomplete (issuer, client_id, client_secret)", ErrOIDC)
	}
	if strings.TrimSpace(cfg.PublicURL) == "" {
		return nil, fmt.Errorf("%w: server.public_url is required when OIDC is enabled", ErrOIDC)
	}
	if keyring == nil {
		return nil, fmt.Errorf("%w: keyring is required", ErrOIDC)
	}
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = []string{"openid", "email", "profile", "groups"}
	}
	if strings.TrimSpace(cfg.GroupsClaim) == "" {
		cfg.GroupsClaim = "groups"
	}
	if strings.TrimSpace(cfg.AuthMethod) == "" {
		cfg.AuthMethod = "client_secret_basic"
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{
			Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &Client{
		cfg:        cfg,
		keyring:    keyring,
		httpClient: hc,
	}, nil
}

// RedirectURI returns the registered OIDC callback URL.
func (c *Client) RedirectURI() string {
	return strings.TrimRight(strings.TrimSpace(c.cfg.PublicURL), "/") + "/auth/oidc/callback"
}

func (c *Client) getProvider(ctx context.Context) (*gooidc.Provider, string, error) {
	c.mu.Lock()
	if c.provider != nil && time.Now().Before(c.providerExp) {
		p, ui := c.provider, c.userInfoURL
		c.mu.Unlock()
		return p, ui, nil
	}
	c.mu.Unlock()

	issuer := strings.TrimRight(strings.TrimSpace(c.cfg.Issuer), "/")
	pCtx := gooidc.ClientContext(ctx, c.httpClient)
	p, err := gooidc.NewProvider(pCtx, issuer)
	if err != nil {
		return nil, "", fmt.Errorf("%w: failed to fetch OIDC discovery document: %v", ErrOIDC, err)
	}
	var claims struct {
		Issuer                string `json:"issuer"`
		AuthorizationEndpoint string `json:"authorization_endpoint"`
		TokenEndpoint         string `json:"token_endpoint"`
		JWKSURI               string `json:"jwks_uri"`
		UserInfoEndpoint      string `json:"userinfo_endpoint"`
	}
	if err := p.Claims(&claims); err != nil {
		return nil, "", fmt.Errorf("%w: invalid discovery claims: %v", ErrOIDC, err)
	}
	if strings.TrimRight(claims.Issuer, "/") != issuer {
		return nil, "", fmt.Errorf("%w: OIDC discovery issuer does not match configured issuer", ErrOIDC)
	}
	if claims.AuthorizationEndpoint == "" || claims.TokenEndpoint == "" || claims.JWKSURI == "" {
		return nil, "", fmt.Errorf("%w: OIDC discovery missing required endpoints", ErrOIDC)
	}

	c.mu.Lock()
	c.provider = p
	c.userInfoURL = claims.UserInfoEndpoint
	c.providerExp = time.Now().Add(discoveryTTL)
	c.mu.Unlock()
	return p, claims.UserInfoEndpoint, nil
}

func randB64U(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func pkceChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// StartLogin generates the OIDC authorization URL and signed short-lived state cookie.
func (c *Client) StartLogin(ctx context.Context) (authURL string, stateCookie string, err error) {
	p, _, err := c.getProvider(ctx)
	if err != nil {
		return "", "", err
	}
	state, err := randB64U(32)
	if err != nil {
		return "", "", fmt.Errorf("%w: rand state: %v", ErrOIDC, err)
	}
	nonce, err := randB64U(32)
	if err != nil {
		return "", "", fmt.Errorf("%w: rand nonce: %v", ErrOIDC, err)
	}
	verifier, err := randB64U(48)
	if err != nil {
		return "", "", fmt.Errorf("%w: rand verifier: %v", ErrOIDC, err)
	}

	params := url.Values{}
	params.Set("response_type", "code")
	params.Set("client_id", c.cfg.ClientID)
	params.Set("redirect_uri", c.RedirectURI())
	params.Set("scope", strings.Join(c.cfg.Scopes, " "))
	params.Set("state", state)
	params.Set("nonce", nonce)
	params.Set("code_challenge", pkceChallengeS256(verifier))
	params.Set("code_challenge_method", "S256")

	authURL = p.Endpoint().AuthURL + "?" + params.Encode()
	stateCookie, err = c.keyring.SignToken(crypto.PurposeOIDCState, map[string]any{
		"state":    state,
		"nonce":    nonce,
		"verifier": verifier,
	}, stateTTLSeconds)
	if err != nil {
		return "", "", fmt.Errorf("%w: sign state cookie: %v", ErrOIDC, err)
	}
	return authURL, stateCookie, nil
}

// HandleCallback verifies the state cookie, exchanges the authorization code with PKCE,
// verifies the ID token via JWKS, optionally cross-checks userinfo, and returns the user.
func (c *Client) HandleCallback(ctx context.Context, code, state, stateCookie string) (*AuthenticatedUser, error) {
	if code == "" || state == "" || stateCookie == "" {
		return nil, fmt.Errorf("%w: missing OIDC callback parameters", ErrOIDC)
	}
	saved, err := c.keyring.VerifyToken(crypto.PurposeOIDCState, stateCookie, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: OIDC login state expired or invalid", ErrOIDC)
	}
	expectedState, _ := saved["state"].(string)
	expectedNonce, _ := saved["nonce"].(string)
	verifier, _ := saved["verifier"].(string)
	if expectedState == "" || expectedNonce == "" || verifier == "" ||
		subtle.ConstantTimeCompare([]byte(state), []byte(expectedState)) != 1 {
		return nil, fmt.Errorf("%w: OIDC state mismatch", ErrOIDC)
	}

	p, userInfoURL, err := c.getProvider(ctx)
	if err != nil {
		return nil, err
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", c.RedirectURI())
	form.Set("code_verifier", verifier)
	if c.cfg.AuthMethod != "client_secret_basic" {
		form.Set("client_id", c.cfg.ClientID)
		form.Set("client_secret", c.cfg.ClientSecret)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Endpoint().TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("%w: build token request: %v", ErrOIDC, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if c.cfg.AuthMethod == "client_secret_basic" {
		req.SetBasicAuth(c.cfg.ClientID, c.cfg.ClientSecret)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: OIDC token exchange failed", ErrOIDC)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: OIDC token exchange returned status %d", ErrOIDC, resp.StatusCode)
	}
	var tokenResp struct {
		IDToken     string `json:"id_token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxHTTPResponseSize)).Decode(&tokenResp); err != nil {
		return nil, fmt.Errorf("%w: decode token response: %v", ErrOIDC, err)
	}
	if tokenResp.IDToken == "" {
		return nil, fmt.Errorf("%w: OIDC token response missing id_token", ErrOIDC)
	}

	verifierCfg := &gooidc.Config{
		ClientID:             c.cfg.ClientID,
		SupportedSigningAlgs: allowedIDTokenAlgs,
	}
	idToken, err := p.Verifier(verifierCfg).Verify(gooidc.ClientContext(ctx, c.httpClient), tokenResp.IDToken)
	if err != nil {
		return nil, fmt.Errorf("%w: ID token verification failed: %v", ErrOIDC, err)
	}
	if subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(expectedNonce)) != 1 {
		return nil, fmt.Errorf("%w: ID token nonce mismatch", ErrOIDC)
	}

	merged := map[string]any{}
	if err := idToken.Claims(&merged); err != nil {
		return nil, fmt.Errorf("%w: parse ID token claims: %v", ErrOIDC, err)
	}

	if userInfoURL != "" && tokenResp.AccessToken != "" {
		uiReq, err := http.NewRequestWithContext(ctx, http.MethodGet, userInfoURL, nil)
		if err != nil {
			return nil, fmt.Errorf("%w: build userinfo request: %v", ErrOIDC, err)
		}
		uiReq.Header.Set("Authorization", "Bearer "+tokenResp.AccessToken)
		uiReq.Header.Set("Accept", "application/json")
		uiResp, err := c.httpClient.Do(uiReq)
		if err != nil {
			return nil, fmt.Errorf("%w: OIDC userinfo request failed", ErrOIDC)
		}
		defer uiResp.Body.Close()
		if uiResp.StatusCode < 200 || uiResp.StatusCode >= 300 {
			return nil, fmt.Errorf("%w: OIDC userinfo returned status %d", ErrOIDC, uiResp.StatusCode)
		}
		var uiData map[string]any
		if err := json.NewDecoder(io.LimitReader(uiResp.Body, maxHTTPResponseSize)).Decode(&uiData); err != nil || uiData == nil {
			return nil, fmt.Errorf("%w: invalid OIDC userinfo payload", ErrOIDC)
		}
		if uiSub, ok := uiData["sub"]; ok && uiSub != nil {
			if fmt.Sprint(uiSub) != idToken.Subject {
				return nil, fmt.Errorf("%w: OIDC userinfo subject does not match ID token subject", ErrOIDC)
			}
		}
		for k, v := range uiData {
			merged[k] = v
		}
	}

	if ev, ok := merged["email_verified"].(bool); ok && !ev {
		return nil, fmt.Errorf("%w: user email is not verified by OIDC provider", ErrOIDC)
	}
	email := strings.ToLower(strings.TrimSpace(stringClaim(merged["email"])))
	if email == "" || !strings.Contains(email, "@") {
		return nil, fmt.Errorf("%w: OIDC provider did not return a valid email claim", ErrOIDC)
	}
	name := strings.TrimSpace(stringClaim(merged["name"]))
	if name == "" {
		name = strings.TrimSpace(stringClaim(merged["preferred_username"]))
	}
	if name == "" {
		name = email
	}

	groups := extractGroups(merged[c.cfg.GroupsClaim])
	allowed := normalizeGroupList(c.cfg.AllowedGroups)
	if len(allowed) > 0 && !hasIntersection(groups, allowed) {
		return nil, fmt.Errorf("%w: user is not a member of any allowed OIDC group", ErrOIDC)
	}
	admins := normalizeGroupList(c.cfg.AdminGroups)
	isAdmin := len(admins) > 0 && hasIntersection(groups, admins)

	return &AuthenticatedUser{
		Email:   email,
		Name:    name,
		Groups:  groups,
		IsAdmin: isAdmin,
	}, nil
}

func stringClaim(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func extractGroups(raw any) []string {
	seen := map[string]struct{}{}
	switch v := raw.(type) {
	case []any:
		for _, item := range v {
			g := strings.ToLower(strings.TrimSpace(fmt.Sprint(item)))
			if g != "" {
				seen[g] = struct{}{}
			}
		}
	case []string:
		for _, item := range v {
			g := strings.ToLower(strings.TrimSpace(item))
			if g != "" {
				seen[g] = struct{}{}
			}
		}
	case string:
		g := strings.ToLower(strings.TrimSpace(v))
		if g != "" {
			seen[g] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for g := range seen {
		out = append(out, g)
	}
	sort.Strings(out)
	return out
}

func normalizeGroupList(in []string) []string {
	out := make([]string, 0, len(in))
	for _, g := range in {
		g = strings.ToLower(strings.TrimSpace(g))
		if g != "" {
			out = append(out, g)
		}
	}
	return out
}

func hasIntersection(a, b []string) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}
