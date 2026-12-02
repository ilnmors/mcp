package oidc

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/ilnmors/ilnmors-mcp/internal/crypto"
)

func TestOIDCLoginAndCallback(t *testing.T) {
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa key: %v", err)
	}
	jwk := jose.JSONWebKey{
		Key:       &privKey.PublicKey,
		KeyID:     "test-kid-1",
		Algorithm: string(jose.RS256),
		Use:       "sig",
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: privKey}, (&jose.SignerOptions{}).WithHeader("kid", "test-kid-1"))
	if err != nil {
		t.Fatalf("new signer: %v", err)
	}

	var capturedNonce string
	var capturedChallenge string
	var srv *httptest.Server

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 srv.URL,
			"authorization_endpoint": srv.URL + "/authorize",
			"token_endpoint":         srv.URL + "/token",
			"jwks_uri":               srv.URL + "/jwks",
			"userinfo_endpoint":      srv.URL + "/userinfo",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{jwk}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", 400)
			return
		}
		if pkceChallengeS256(r.Form.Get("code_verifier")) != capturedChallenge {
			http.Error(w, "pkce mismatch", 400)
			return
		}
		claims := map[string]any{
			"iss":   srv.URL,
			"sub":   "user-123",
			"aud":   "mcp",
			"exp":   time.Now().Add(5 * time.Minute).Unix(),
			"iat":   time.Now().Unix(),
			"nonce": capturedNonce,
			"email": "il@example.com",
		}
		raw, _ := json.Marshal(claims)
		obj, err := signer.Sign(raw)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		compact, _ := obj.CompactSerialize()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id_token":     compact,
			"access_token": "at-123",
		})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sub":            "user-123",
			"email":          "il@example.com",
			"email_verified": true,
			"name":           "IL",
			"groups":         []string{"admins", "users"},
		})
	})

	srv = httptest.NewServer(mux)
	defer srv.Close()

	kr, err := crypto.NewKeyRing("0123456789abcdef0123456789abcdef-oidc-test-key")
	if err != nil {
		t.Fatalf("keyring: %v", err)
	}
	client, err := NewClient(Config{
		Issuer:        srv.URL,
		ClientID:      "mcp",
		ClientSecret:  "secret-123",
		PublicURL:     "https://mcp.example.com",
		AllowedGroups: []string{"admins", "users"},
		AdminGroups:   []string{"admins"},
		HTTPClient:    srv.Client(),
	}, kr)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	authURL, stateCookie, err := client.StartLogin(context.Background())
	if err != nil {
		t.Fatalf("StartLogin: %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authURL: %v", err)
	}
	q := parsed.Query()
	capturedNonce = q.Get("nonce")
	capturedChallenge = q.Get("code_challenge")
	state := q.Get("state")

	user, err := client.HandleCallback(context.Background(), "code-abc", state, stateCookie)
	if err != nil {
		t.Fatalf("HandleCallback: %v", err)
	}
	if user.Email != "il@example.com" || !user.IsAdmin || user.Name != "IL" {
		t.Fatalf("unexpected user: %#v", user)
	}

	// Wrong state must fail
	if _, err := client.HandleCallback(context.Background(), "code-abc", "wrong-state", stateCookie); err == nil {
		t.Fatal("expected error on state mismatch")
	}
}
