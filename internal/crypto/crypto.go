// Package crypto implements HKDF-SHA256 key derivation, AES-256-GCM credential
// encryption, and HMAC-SHA256 signed tokens compatible byte-for-byte with
// Python ilnmors_mcp.crypto.KeyRing.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	MinSecretKeyBytes = 32
	hkdfSalt          = "ilnmors-mcp-hkdf-v1"
	blobVersion       = byte(0x01)
	nonceLen          = 12
	tagLen            = 16
)

var (
	ErrCrypto = errors.New("crypto error")
	ErrToken  = errors.New("token error")
)

// TokenPurpose identifies the signing key domain for signed tokens.
type TokenPurpose string

const (
	PurposeSession   TokenPurpose = "session"
	PurposeOIDCState TokenPurpose = "oidc_state"
)

// KeyRing derives domain-separated subkeys from a single >= 32-byte master secret_key.
type KeyRing struct {
	credKey      []byte
	sessionKey   []byte
	oidcStateKey []byte
	csrfKey      []byte
	aead         cipher.AEAD
}

func deriveSubkey(master []byte, info string) ([]byte, error) {
	return hkdf.Key(sha256.New, master, []byte(hkdfSalt), info, 32)
}

// NewKeyRing constructs a KeyRing from a master secret_key (>= 32 UTF-8 bytes).
func NewKeyRing(secretKey string) (*KeyRing, error) {
	raw := []byte(secretKey)
	if len(raw) < MinSecretKeyBytes {
		return nil, fmt.Errorf("%w: server.secret_key must be at least %d bytes", ErrCrypto, MinSecretKeyBytes)
	}
	credKey, err := deriveSubkey(raw, "ilnmors-mcp:v1:credentials")
	if err != nil {
		return nil, fmt.Errorf("%w: hkdf credentials: %v", ErrCrypto, err)
	}
	sessionKey, err := deriveSubkey(raw, "ilnmors-mcp:v1:session")
	if err != nil {
		return nil, fmt.Errorf("%w: hkdf session: %v", ErrCrypto, err)
	}
	oidcStateKey, err := deriveSubkey(raw, "ilnmors-mcp:v1:oidc-state")
	if err != nil {
		return nil, fmt.Errorf("%w: hkdf oidc-state: %v", ErrCrypto, err)
	}
	csrfKey, err := deriveSubkey(raw, "ilnmors-mcp:v1:csrf")
	if err != nil {
		return nil, fmt.Errorf("%w: hkdf csrf: %v", ErrCrypto, err)
	}
	block, err := aes.NewCipher(credKey)
	if err != nil {
		return nil, fmt.Errorf("%w: aes cipher: %v", ErrCrypto, err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("%w: aes gcm: %v", ErrCrypto, err)
	}
	return &KeyRing{
		credKey:      credKey,
		sessionKey:   sessionKey,
		oidcStateKey: oidcStateKey,
		csrfKey:      csrfKey,
		aead:         aead,
	}, nil
}

func buildAAD(userEmail, service string) ([]byte, error) {
	emailNorm := strings.ToLower(strings.TrimSpace(userEmail))
	svcNorm := strings.ToLower(strings.TrimSpace(service))
	if emailNorm == "" || svcNorm == "" {
		return nil, fmt.Errorf("%w: user_email and service are required for AAD binding", ErrCrypto)
	}
	return []byte("v1:" + emailNorm + ":" + svcNorm), nil
}

// EncryptCredentials encrypts a per-user service credential map using AES-256-GCM
// with AAD bound to v1:<email>:<service>, matching Python ilnmors_mcp.crypto.
func (k *KeyRing) EncryptCredentials(userEmail, service string, payload map[string]string) ([]byte, error) {
	if payload == nil {
		payload = map[string]string{}
	}
	plaintext, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal credentials: %v", ErrCrypto, err)
	}
	aad, err := buildAAD(userEmail, service)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, nonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("%w: generate nonce: %v", ErrCrypto, err)
	}
	ciphertext := k.aead.Seal(nil, nonce, plaintext, aad)
	out := make([]byte, 0, 1+nonceLen+len(ciphertext))
	out = append(out, blobVersion)
	out = append(out, nonce...)
	out = append(out, ciphertext...)
	return out, nil
}

// DecryptCredentials decrypts and verifies an AAD-bound credential blob.
func (k *KeyRing) DecryptCredentials(userEmail, service string, blob []byte) (map[string]string, error) {
	if len(blob) < 1+nonceLen+tagLen {
		return nil, fmt.Errorf("%w: encrypted credential blob is truncated", ErrCrypto)
	}
	if blob[0] != blobVersion {
		return nil, fmt.Errorf("%w: unsupported encrypted credential version", ErrCrypto)
	}
	nonce := blob[1 : 1+nonceLen]
	ciphertext := blob[1+nonceLen:]
	aad, err := buildAAD(userEmail, service)
	if err != nil {
		return nil, err
	}
	plaintext, err := k.aead.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, fmt.Errorf("%w: credential authentication tag mismatch", ErrCrypto)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(plaintext, &rawMap); err != nil || rawMap == nil {
		return nil, fmt.Errorf("%w: decrypted credential payload is not valid JSON object", ErrCrypto)
	}
	result := make(map[string]string, len(rawMap))
	for key, val := range rawMap {
		strVal, ok := val.(string)
		if !ok {
			return nil, fmt.Errorf("%w: decrypted credential payload has non-string value", ErrCrypto)
		}
		result[key] = strVal
	}
	return result, nil
}

func (k *KeyRing) purposeKey(purpose TokenPurpose) ([]byte, error) {
	switch purpose {
	case PurposeSession:
		return k.sessionKey, nil
	case PurposeOIDCState:
		return k.oidcStateKey, nil
	default:
		return nil, fmt.Errorf("%w: unknown token purpose %q", ErrToken, purpose)
	}
}

func b64uEncode(data []byte) string {
	return base64.RawURLEncoding.EncodeToString(data)
}

func b64uDecode(text string) ([]byte, error) {
	out, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(text, "="))
	if err != nil {
		return nil, fmt.Errorf("%w: malformed base64url token", ErrToken)
	}
	return out, nil
}

func randomURLSafe(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return b64uEncode(buf), nil
}

// SignToken creates an HMAC-SHA256 signed compact token with iat, exp, and random jti.
func (k *KeyRing) SignToken(purpose TokenPurpose, data map[string]any, ttlSeconds int64) (string, error) {
	if ttlSeconds <= 0 {
		return "", fmt.Errorf("%w: ttl_seconds must be positive", ErrToken)
	}
	key, err := k.purposeKey(purpose)
	if err != nil {
		return "", err
	}
	now := time.Now().Unix()
	body := make(map[string]any, len(data)+3)
	for k2, v2 := range data {
		body[k2] = v2
	}
	body["iat"] = now
	body["exp"] = now + ttlSeconds
	if _, ok := body["jti"]; !ok {
		jti, err := randomURLSafe(16)
		if err != nil {
			return "", fmt.Errorf("%w: generate jti: %v", ErrToken, err)
		}
		body["jti"] = jti
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("%w: marshal token: %v", ErrToken, err)
	}
	payloadB64 := b64uEncode(encoded)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(payloadB64))
	sig := mac.Sum(nil)
	return payloadB64 + "." + b64uEncode(sig), nil
}

// VerifyToken verifies the HMAC signature and expiry of a signed token.
// If nowUnix is <= 0, time.Now().Unix() is used.
func (k *KeyRing) VerifyToken(purpose TokenPurpose, token string, nowUnix int64) (map[string]any, error) {
	key, err := k.purposeKey(purpose)
	if err != nil {
		return nil, err
	}
	if token == "" || !strings.Contains(token, ".") {
		return nil, fmt.Errorf("%w: missing or malformed token", ErrToken)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return nil, fmt.Errorf("%w: malformed token segments", ErrToken)
	}
	payloadB64, sigB64 := parts[0], parts[1]
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(payloadB64))
	expectedSig := mac.Sum(nil)

	suppliedSig, err := b64uDecode(sigB64)
	if err != nil {
		return nil, err
	}
	if !hmac.Equal(suppliedSig, expectedSig) {
		return nil, fmt.Errorf("%w: invalid token signature", ErrToken)
	}
	rawPayload, err := b64uDecode(payloadB64)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(strings.NewReader(string(rawPayload)))
	dec.UseNumber()
	var body map[string]any
	if err := dec.Decode(&body); err != nil || body == nil {
		return nil, fmt.Errorf("%w: corrupted token payload", ErrToken)
	}
	exp, err := jsonInt64(body["exp"])
	if err != nil {
		return nil, fmt.Errorf("%w: missing token timestamps", ErrToken)
	}
	iat, err := jsonInt64(body["iat"])
	if err != nil {
		return nil, fmt.Errorf("%w: missing token timestamps", ErrToken)
	}
	ts := nowUnix
	if ts <= 0 {
		ts = time.Now().Unix()
	}
	if ts >= exp {
		return nil, fmt.Errorf("%w: token has expired", ErrToken)
	}
	if iat > ts+30 {
		return nil, fmt.Errorf("%w: token issued in the future", ErrToken)
	}
	return body, nil
}

func jsonInt64(v any) (int64, error) {
	switch n := v.(type) {
	case json.Number:
		return n.Int64()
	case int64:
		return n, nil
	case float64:
		return int64(n), nil
	default:
		return 0, errors.New("not an int")
	}
}

// CSRFTokenFor derives a per-session CSRF token bound to sessionJTI.
func (k *KeyRing) CSRFTokenFor(sessionJTI string) (string, error) {
	if sessionJTI == "" {
		return "", fmt.Errorf("%w: session_jti is required", ErrToken)
	}
	mac := hmac.New(sha256.New, k.csrfKey)
	mac.Write([]byte(sessionJTI))
	return b64uEncode(mac.Sum(nil)), nil
}

// VerifyCSRFToken verifies a supplied CSRF token against sessionJTI in constant time.
func (k *KeyRing) VerifyCSRFToken(sessionJTI, supplied string) bool {
	if sessionJTI == "" || supplied == "" {
		return false
	}
	expected, err := k.CSRFTokenFor(sessionJTI)
	if err != nil {
		return false
	}
	return hmac.Equal([]byte(strings.TrimSpace(supplied)), []byte(expected))
}
