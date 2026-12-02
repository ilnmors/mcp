// Package accesskeys implements digest-only MCP bearer keys and their persistence.
package accesskeys

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	KindPersonal        = "personal"
	KindBridge          = "bridge"
	DomainPIM           = "pim"
	DomainKnowledge     = "knowledge"
	DomainHome          = "home"
	DomainOps           = "ops"
	ScopeRead           = "read"
	ScopeWrite          = "write"
	ImportedKeyIDPrefix = "imported-"
	maxPresentedLen     = 256
	maxExpiryDays       = 3650
)

var (
	ErrValidation = errors.New("invalid access key request")
	ErrForbidden  = errors.New("access key request forbidden")
)

// AllowedKinds, AllowedDomains and AllowedScopes return fresh slices so callers
// cannot change the validation policy.
func AllowedKinds() []string   { return []string{KindPersonal, KindBridge} }
func AllowedDomains() []string { return []string{DomainPIM, DomainKnowledge, DomainHome, DomainOps} }
func AllowedScopes() []string  { return []string{ScopeRead, ScopeWrite} }
func DefaultDomains() []string { return []string{DomainPIM, DomainKnowledge, DomainHome} }
func DefaultScopes() []string  { return []string{ScopeRead} }

// HashPresentedKey hashes the exact presented UTF-8 value without normalization.
func HashPresentedKey(presented string) string {
	sum := sha256.Sum256([]byte(presented))
	return hex.EncodeToString(sum[:])
}

// GenerateAccessKey returns presented key, lookup ID, display prefix and digest.
// Only the digest and metadata should be persisted.
func GenerateAccessKey() (presented, keyID, prefix, digest string, err error) {
	idBytes, secretBytes := make([]byte, 8), make([]byte, 32)
	if _, err = rand.Read(idBytes); err != nil {
		return
	}
	if _, err = rand.Read(secretBytes); err != nil {
		return
	}
	keyID = base64.RawURLEncoding.EncodeToString(idBytes)
	prefix = "ilak." + keyID
	presented = prefix + "." + base64.RawURLEncoding.EncodeToString(secretBytes)
	digest = HashPresentedKey(presented)
	return
}

// SplitPresentedKey recognizes issued-key shapes; false allows legacy fallback.
// Like the Python parser, it checks shape rather than restricting the alphabet.
func SplitPresentedKey(raw string) (keyID, normalized string, ok bool) {
	value := strings.TrimSpace(raw)
	if n := utf8.RuneCountInString(value); n < 14 || n > maxPresentedLen {
		return "", "", false
	}
	parts := strings.Split(value, ".")
	if len(parts) != 3 || parts[0] != "ilak" || parts[1] == "" || parts[2] == "" || utf8.RuneCountInString(parts[1]) > 64 || utf8.RuneCountInString(parts[2]) > 128 {
		return "", "", false
	}
	return parts[1], value, true
}

func ImportedKeyID(presented string) string {
	return ImportedKeyIDPrefix + HashPresentedKey(strings.TrimSpace(presented))[:24]
}

// ImportOptions describes metadata for an existing bearer value. Empty Role and
// Kind default to admin and bridge; nil domains/scopes grant all allowed values.
type ImportOptions struct {
	Name, Owner, Role, Kind string
	Domains, Scopes         []string
}

func ImportExistingKey(presented string, opts ImportOptions) (AccessKeyRecord, error) {
	value := strings.TrimSpace(presented)
	n := utf8.RuneCountInString(value)
	if n < 16 || n > maxPresentedLen || hasControlChars(value) {
		return AccessKeyRecord{}, fmt.Errorf("%w: imported key must be 16-256 printable characters", ErrValidation)
	}
	if _, _, ok := SplitPresentedKey(value); ok {
		return AccessKeyRecord{}, fmt.Errorf("%w: issued ilak keys are created through the UI, not imported", ErrValidation)
	}
	if opts.Role == "" {
		opts.Role = "admin"
	}
	if opts.Kind == "" {
		opts.Kind = KindBridge
	}
	if !contains(AllowedKinds(), opts.Kind) {
		return AccessKeyRecord{}, fmt.Errorf("%w: unsupported kind %q", ErrValidation, opts.Kind)
	}
	if opts.Domains == nil {
		opts.Domains = AllowedDomains()
	}
	if opts.Scopes == nil {
		opts.Scopes = AllowedScopes()
	}
	for _, v := range opts.Domains {
		if !contains(AllowedDomains(), v) {
			return AccessKeyRecord{}, fmt.Errorf("%w: unknown domain or scope", ErrValidation)
		}
	}
	for _, v := range opts.Scopes {
		if !contains(AllowedScopes(), v) {
			return AccessKeyRecord{}, fmt.Errorf("%w: unknown domain or scope", ErrValidation)
		}
	}
	return AccessKeyRecord{KeyID: ImportedKeyID(value), Prefix: "imported", KeyDigest: HashPresentedKey(value), Name: opts.Name, Owner: normalize(opts.Owner), Role: opts.Role, Kind: opts.Kind, Domains: cloneStrings(opts.Domains), Scopes: cloneStrings(opts.Scopes), CreatedAt: time.Now().UTC()}, nil
}

func DigestMatches(record AccessKeyRecord, presented string) bool {
	return subtle.ConstantTimeCompare([]byte(record.KeyDigest), []byte(HashPresentedKey(presented))) == 1
}

// AccessKeySpec contains validated issue metadata. Identity is supplied separately
// by the authenticated UI session, never by the request payload.
type AccessKeySpec struct {
	Name      string
	Kind      string
	Domains   []string
	Scopes    []string
	ExpiresAt *time.Time
}

// IssueRequest accepts decoded JSON values as well as native strings/slices and
// time.Time expiry values. A zero Now uses the current UTC time.
type IssueRequest struct {
	Name      any
	Kind      any
	Domains   any
	Scopes    any
	ExpiresAt any
	IsAdmin   bool
	Now       time.Time
}

func ValidateIssueRequest(req IssueRequest) (AccessKeySpec, error) {
	name, ok := req.Name.(string)
	if !ok {
		return AccessKeySpec{}, fmt.Errorf("%w: name must be a string", ErrValidation)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return AccessKeySpec{}, fmt.Errorf("%w: name is required", ErrValidation)
	}
	if utf8.RuneCountInString(name) > 100 {
		return AccessKeySpec{}, fmt.Errorf("%w: name exceeds 100 characters", ErrValidation)
	}
	if hasControlChars(name) {
		return AccessKeySpec{}, fmt.Errorf("%w: name contains forbidden control characters", ErrValidation)
	}
	kind := KindPersonal
	if req.Kind != nil {
		kind = normalize(fmt.Sprint(req.Kind))
	}
	if !contains(AllowedKinds(), kind) {
		return AccessKeySpec{}, fmt.Errorf("%w: unsupported kind %q", ErrValidation, kind)
	}
	if kind == KindBridge && !req.IsAdmin {
		return AccessKeySpec{}, fmt.Errorf("%w: only admins may issue trusted-bridge keys", ErrForbidden)
	}
	domains, err := cleanScopeList(req.Domains, AllowedDomains(), DefaultDomains(), "domain")
	if err != nil {
		return AccessKeySpec{}, err
	}
	if contains(domains, DomainOps) && !req.IsAdmin {
		return AccessKeySpec{}, fmt.Errorf("%w: only admins may issue keys with the ops domain", ErrForbidden)
	}
	scopes, err := cleanScopeList(req.Scopes, AllowedScopes(), DefaultScopes(), "scope")
	if err != nil {
		return AccessKeySpec{}, err
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	expiry, err := normalizeExpiry(req.ExpiresAt, now)
	if err != nil {
		return AccessKeySpec{}, err
	}
	return AccessKeySpec{Name: name, Kind: kind, Domains: domains, Scopes: scopes, ExpiresAt: expiry}, nil
}

func cleanScopeList(raw any, allowed, defaults []string, label string) ([]string, error) {
	if raw == nil {
		return cloneStrings(defaults), nil
	}
	var items []string
	switch v := raw.(type) {
	case string:
		items = strings.Fields(strings.ReplaceAll(v, ",", " "))
	case []string:
		items = v
	case []any:
		for _, item := range v {
			items = append(items, fmt.Sprint(item))
		}
	default:
		return nil, fmt.Errorf("%w: %ss must be a list", ErrValidation, label)
	}
	out := make([]string, 0, len(items))
	for _, v := range items {
		item := normalize(v)
		if !contains(allowed, item) {
			return nil, fmt.Errorf("%w: unsupported %s: %q", ErrValidation, label, item)
		}
		if !contains(out, item) {
			out = append(out, item)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: at least one %s is required", ErrValidation, label)
	}
	return out, nil
}

func normalizeExpiry(raw any, now time.Time) (*time.Time, error) {
	if raw == nil {
		return nil, nil
	}
	var parsed time.Time
	switch v := raw.(type) {
	case time.Time:
		parsed = v
	case string:
		value := strings.TrimSpace(v)
		if value == "" {
			return nil, nil
		}
		var err error
		// ISO 8601 offsets, fractional seconds and naive UTC timestamps/date values.
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05Z0700", "2006-01-02T15:04:05", "2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05", "2006-01-02T15:04", "2006-01-02"} {
			parsed, err = time.Parse(layout, value)
			if err == nil {
				break
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%w: expires_at must be an ISO 8601 datetime", ErrValidation)
		}
	default:
		return nil, fmt.Errorf("%w: expires_at must be an ISO 8601 datetime string", ErrValidation)
	}
	parsed = parsed.UTC()
	if !parsed.After(now) {
		return nil, fmt.Errorf("%w: expires_at must be in the future", ErrValidation)
	}
	if parsed.After(now.Add(maxExpiryDays * 24 * time.Hour)) {
		return nil, fmt.Errorf("%w: expires_at may be at most 3650 days in the future", ErrValidation)
	}
	return &parsed, nil
}

// AccessKeyRecord stores metadata and a one-way digest, never the raw bearer key.
type AccessKeyRecord struct {
	KeyID      string     `json:"key_id"`
	Prefix     string     `json:"prefix"`
	KeyDigest  string     `json:"-"`
	Name       string     `json:"name"`
	Owner      string     `json:"owner"`
	Role       string     `json:"role"`
	Kind       string     `json:"kind"`
	Domains    []string   `json:"domains"`
	Scopes     []string   `json:"scopes"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
}

func (r AccessKeyRecord) IsRevoked() bool { return r.RevokedAt != nil }

// IsExpired accepts an optional clock value for deterministic boundary checks.
func (r AccessKeyRecord) IsExpired(now ...time.Time) bool {
	if r.ExpiresAt == nil {
		return false
	}
	moment := time.Now()
	if len(now) > 0 {
		moment = now[0]
	}
	return !moment.Before(*r.ExpiresAt)
}
func (r AccessKeyRecord) IsActive(now ...time.Time) bool {
	return !r.IsRevoked() && !r.IsExpired(now...)
}
func (r AccessKeyRecord) IsAdminRole() bool {
	role := normalize(r.Role)
	return role == "admin" || role == "admins"
}

func isoTime(t time.Time) string {
	t = t.UTC().Truncate(time.Microsecond)
	if t.Nanosecond() == 0 {
		return t.Format("2006-01-02T15:04:05+00:00")
	}
	return t.Format("2006-01-02T15:04:05.000000+00:00")
}
func optionalISO(t *time.Time) any {
	if t == nil {
		return nil
	}
	return isoTime(*t)
}
func (r AccessKeyRecord) ToPublicDict() map[string]any {
	return map[string]any{"key_id": r.KeyID, "prefix": r.Prefix, "name": r.Name, "owner": r.Owner, "role": r.Role, "kind": r.Kind, "domains": cloneStrings(r.Domains), "scopes": cloneStrings(r.Scopes), "created_at": isoTime(r.CreatedAt), "expires_at": optionalISO(r.ExpiresAt), "revoked_at": optionalISO(r.RevokedAt), "last_used_at": optionalISO(r.LastUsedAt)}
}

// AccessKeyStore persists issued/imported digest-only key records.
type AccessKeyStore interface {
	Initialize(context.Context) error
	Close()
	Create(context.Context, AccessKeyRecord) error
	Get(context.Context, string) (*AccessKeyRecord, error)
	ListForOwner(context.Context, string) ([]AccessKeyRecord, error)
	Revoke(context.Context, string) (bool, error)
	TouchLastUsed(context.Context, string) error
}

type MemoryAccessKeyStore struct {
	mu   sync.RWMutex
	rows map[string]AccessKeyRecord
}

func NewMemoryAccessKeyStore() *MemoryAccessKeyStore {
	return &MemoryAccessKeyStore{rows: make(map[string]AccessKeyRecord)}
}
func (s *MemoryAccessKeyStore) Initialize(ctx context.Context) error { return ctx.Err() }
func (s *MemoryAccessKeyStore) Close()                               {}
func (s *MemoryAccessKeyStore) Create(ctx context.Context, record AccessKeyRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rows == nil {
		s.rows = make(map[string]AccessKeyRecord)
	}
	s.rows[record.KeyID] = cloneRecord(record)
	return nil
}
func (s *MemoryAccessKeyStore) Get(ctx context.Context, id string) (*AccessKeyRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.rows[id]
	if !ok {
		return nil, nil
	}
	r = cloneRecord(r)
	return &r, nil
}
func (s *MemoryAccessKeyStore) ListForOwner(ctx context.Context, owner string) ([]AccessKeyRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	email := normalize(owner)
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]AccessKeyRecord, 0)
	for _, r := range s.rows {
		if r.Owner == email {
			out = append(out, cloneRecord(r))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].KeyID > out[j].KeyID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}
func (s *MemoryAccessKeyStore) Revoke(ctx context.Context, id string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rows[id]
	if !ok || r.RevokedAt != nil {
		return false, nil
	}
	now := time.Now().UTC()
	r.RevokedAt = &now
	s.rows[id] = r
	return true, nil
}
func (s *MemoryAccessKeyStore) TouchLastUsed(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rows[id]
	if !ok {
		return nil
	}
	now := time.Now().UTC()
	r.LastUsedAt = &now
	s.rows[id] = r
	return nil
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS api_access_keys (
    key_id TEXT PRIMARY KEY,
    key_prefix TEXT NOT NULL,
    key_digest TEXT NOT NULL,
    name TEXT NOT NULL,
    owner TEXT NOT NULL,
    role TEXT NOT NULL,
    kind TEXT NOT NULL,
    domains TEXT NOT NULL,
    scopes TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ,
    revoked_at TIMESTAMPTZ,
    last_used_at TIMESTAMPTZ
);
`
const ownerIndexSQL = `
CREATE INDEX IF NOT EXISTS api_access_keys_owner_idx ON api_access_keys (owner);
`
const createSQL = `
INSERT INTO api_access_keys (
    key_id, key_prefix, key_digest, name, owner, role, kind,
    domains, scopes, created_at, expires_at, revoked_at, last_used_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
ON CONFLICT (key_id) DO NOTHING
`
const recordColumns = "key_id, key_prefix, key_digest, name, owner, role, kind, domains, scopes, created_at, expires_at, revoked_at, last_used_at"
const getSQL = "SELECT " + recordColumns + " FROM api_access_keys WHERE key_id = $1"
const listSQL = "SELECT " + recordColumns + " FROM api_access_keys WHERE owner = $1 ORDER BY created_at DESC, key_id"
const revokeSQL = "UPDATE api_access_keys SET revoked_at = NOW() WHERE key_id = $1 AND revoked_at IS NULL"
const touchSQL = "UPDATE api_access_keys SET last_used_at = NOW() WHERE key_id = $1"

type postgresDB interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
	Close()
}

// PostgresAccessKeyStore owns the supplied pool; Close closes it. pgxpool handles
// broken connections and acquires a healthy connection for subsequent operations.
type PostgresAccessKeyStore struct{ db postgresDB }

func NewPostgresAccessKeyStore(pool *pgxpool.Pool) *PostgresAccessKeyStore {
	return &PostgresAccessKeyStore{db: pool}
}
func (s *PostgresAccessKeyStore) Initialize(ctx context.Context) error {
	if _, err := s.db.Exec(ctx, schemaSQL); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, ownerIndexSQL)
	return err
}
func (s *PostgresAccessKeyStore) Close() { s.db.Close() }
func (s *PostgresAccessKeyStore) Create(ctx context.Context, r AccessKeyRecord) error {
	_, err := s.db.Exec(ctx, createSQL, r.KeyID, r.Prefix, r.KeyDigest, r.Name, r.Owner, r.Role, r.Kind, strings.Join(r.Domains, ","), strings.Join(r.Scopes, ","), r.CreatedAt, r.ExpiresAt, r.RevokedAt, r.LastUsedAt)
	return err
}
func scanRecord(row interface{ Scan(...any) error }) (*AccessKeyRecord, error) {
	var r AccessKeyRecord
	var domains, scopes string
	err := row.Scan(&r.KeyID, &r.Prefix, &r.KeyDigest, &r.Name, &r.Owner, &r.Role, &r.Kind, &domains, &scopes, &r.CreatedAt, &r.ExpiresAt, &r.RevokedAt, &r.LastUsedAt)
	if err != nil {
		return nil, err
	}
	r.Domains, r.Scopes = splitList(domains), splitList(scopes)
	r.CreatedAt = r.CreatedAt.UTC()
	for _, p := range []**time.Time{&r.ExpiresAt, &r.RevokedAt, &r.LastUsedAt} {
		if *p != nil {
			t := (**p).UTC()
			*p = &t
		}
	}
	return &r, nil
}
func (s *PostgresAccessKeyStore) Get(ctx context.Context, id string) (*AccessKeyRecord, error) {
	r, err := scanRecord(s.db.QueryRow(ctx, getSQL, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return r, err
}
func (s *PostgresAccessKeyStore) ListForOwner(ctx context.Context, owner string) ([]AccessKeyRecord, error) {
	rows, err := s.db.Query(ctx, listSQL, normalize(owner))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AccessKeyRecord, 0)
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
func (s *PostgresAccessKeyStore) Revoke(ctx context.Context, id string) (bool, error) {
	tag, err := s.db.Exec(ctx, revokeSQL, id)
	return tag.RowsAffected() > 0, err
}
func (s *PostgresAccessKeyStore) TouchLastUsed(ctx context.Context, id string) error {
	_, err := s.db.Exec(ctx, touchSQL, id)
	return err
}

func normalize(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
func contains(values []string, s string) bool {
	for _, v := range values {
		if v == s {
			return true
		}
	}
	return false
}
func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
func cloneStrings(v []string) []string { out := make([]string, len(v)); copy(out, v); return out }
func cloneRecord(r AccessKeyRecord) AccessKeyRecord {
	r.Domains, r.Scopes = cloneStrings(r.Domains), cloneStrings(r.Scopes)
	for _, p := range []**time.Time{&r.ExpiresAt, &r.RevokedAt, &r.LastUsedAt} {
		if *p != nil {
			t := **p
			*p = &t
		}
	}
	return r
}
func splitList(s string) []string {
	out := make([]string, 0)
	for _, part := range strings.Split(s, ",") {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

var _ AccessKeyStore = (*MemoryAccessKeyStore)(nil)
var _ AccessKeyStore = (*PostgresAccessKeyStore)(nil)
