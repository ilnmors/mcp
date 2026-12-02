// Package reqctx carries the per-request user identity and the authorization
// guards ported from ilnmors_mcp.context.
//
// The Python original stores the identity in a ContextVar. Go handlers carry it
// in the context.Context instead, so concurrent requests never share identity.
package reqctx

import (
	"context"
	"errors"
	"sort"
	"strings"
)

const (
	// ScopeRead permits read-only tools; ScopeWrite also permits write tools.
	ScopeRead  = "read"
	ScopeWrite = "write"

	// DomainPIM, DomainKnowledge, DomainHome and DomainOps name the MCP
	// service domains that can be mounted per endpoint.
	DomainPIM       = "pim"
	DomainKnowledge = "knowledge"
	DomainHome      = "home"
	DomainOps       = "ops"

	// RoleUser is the default role; RoleAdmin unlocks admin-only services.
	RoleUser  = "user"
	RoleAdmin = "admin"

	// KeyKind describes the credential that produced the identity.
	KeyKindLegacy   = "legacy"
	KeyKindPersonal = "personal"
	KeyKindBridge   = "bridge"

	// AuthViaLegacy marks shared-token and header callers; issued access keys
	// report AuthViaAPIKeyPersonal or AuthViaAPIKeyBridge.
	AuthViaLegacy         = "legacy"
	AuthViaAPIKeyPersonal = "api-key-personal"
	AuthViaAPIKeyBridge   = "api-key-bridge"
)

// StringSet is a set of strings used for scopes, domains and search
// vocabulary. The zero value is not usable; build one with NewStringSet.
type StringSet map[string]struct{}

// NewStringSet returns a set holding every non-empty value, trimmed and
// lower-cased so scope and domain comparisons stay case-insensitive.
func NewStringSet(values ...string) StringSet {
	set := make(StringSet, len(values))
	set.Add(values...)
	return set
}

// Add inserts each non-empty value, trimmed and lower-cased.
func (s StringSet) Add(values ...string) {
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if value != "" {
			s[value] = struct{}{}
		}
	}
}

// Has reports whether value is present.
func (s StringSet) Has(value string) bool {
	_, ok := s[value]
	return ok
}

// Len returns the number of members.
func (s StringSet) Len() int { return len(s) }

// Sorted returns the members in ascending order.
func (s StringSet) Sorted() []string {
	out := make([]string, 0, len(s))
	for value := range s {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

// Clone returns an independent copy.
func (s StringSet) Clone() StringSet {
	out := make(StringSet, len(s))
	for value := range s {
		out[value] = struct{}{}
	}
	return out
}

// Union returns the members of either set.
func (s StringSet) Union(other StringSet) StringSet {
	out := s.Clone()
	for value := range other {
		out[value] = struct{}{}
	}
	return out
}

// Intersect returns the members present in both sets.
func (s StringSet) Intersect(other StringSet) StringSet {
	out := make(StringSet)
	for value := range s {
		if other.Has(value) {
			out[value] = struct{}{}
		}
	}
	return out
}

// Difference returns the members of s that are absent from other.
func (s StringSet) Difference(other StringSet) StringSet {
	out := make(StringSet)
	for value := range s {
		if !other.Has(value) {
			out[value] = struct{}{}
		}
	}
	return out
}

// ContainsAll reports whether every member of other is present in s.
func (s StringSet) ContainsAll(other StringSet) bool {
	for value := range other {
		if !s.Has(value) {
			return false
		}
	}
	return true
}

// FullScopes returns the default scope set of legacy callers: read and write.
func FullScopes() StringSet {
	return NewStringSet(ScopeRead, ScopeWrite)
}

// FullDomains returns the default domain set of legacy callers.
func FullDomains() StringSet {
	return NewStringSet(DomainPIM, DomainKnowledge, DomainHome, DomainOps)
}

// RequestUser identifies the caller of one request.
//
// A nil Scopes or Domains set means "full", matching the Python dataclass
// defaults, so legacy shared-token and header callers keep their behaviour.
type RequestUser struct {
	Email   string
	Name    string
	UserID  string
	Role    string
	Scopes  StringSet
	Domains StringSet
	// KeyKind and KeyID identify an issued access key (see internal/accesskeys
	// Kind); both stay empty for legacy callers.
	KeyKind string
	KeyID   string
	AuthVia string
}

// DefaultUser returns the same identity the Python ContextVar defaults to.
func DefaultUser() RequestUser {
	return RequestUser{
		Role:    RoleUser,
		Scopes:  FullScopes(),
		Domains: FullDomains(),
		AuthVia: AuthViaLegacy,
	}
}

// IsAdmin reports whether the role is admin or admins, ignoring case and
// surrounding whitespace.
func (u RequestUser) IsAdmin() bool {
	switch strings.ToLower(strings.TrimSpace(u.Role)) {
	case "admin", "admins":
		return true
	}
	return false
}

// EffectiveScopes returns the scopes carried by the credential, defaulting to
// the full set when none were recorded.
func (u RequestUser) EffectiveScopes() StringSet {
	if u.Scopes == nil {
		return FullScopes()
	}
	return u.Scopes
}

// HasScope reports whether the credential carries scope.
func (u RequestUser) HasScope(scope string) bool {
	return u.EffectiveScopes().Has(scope)
}

// EffectiveDomains returns the domains the identity may reach, defaulting to
// the full set when none were recorded.
func (u RequestUser) EffectiveDomains() StringSet {
	if u.Domains == nil {
		return FullDomains()
	}
	return u.Domains
}

// HasDomain reports whether the identity may reach domain.
func (u RequestUser) HasDomain(domain string) bool {
	return u.EffectiveDomains().Has(domain)
}

// NormalizedEmail returns the email address trimmed and lower-cased, or the
// empty string when the identity has none.
func (u RequestUser) NormalizedEmail() string {
	return strings.ToLower(strings.TrimSpace(u.Email))
}

// ErrPermissionDenied is the sentinel wrapped by PermissionDeniedError.
var ErrPermissionDenied = errors.New("permission denied")

// PermissionDeniedError reports that the current user lacks access to a
// service or tool.
type PermissionDeniedError struct {
	Detail string
}

// Error implements error.
func (e *PermissionDeniedError) Error() string { return e.Detail }

// Unwrap allows errors.Is(err, ErrPermissionDenied).
func (e *PermissionDeniedError) Unwrap() error { return ErrPermissionDenied }

type userKey struct{}

// WithUser returns a context carrying user, normalizing empty role, scopes,
// domains and auth source to the legacy defaults.
func WithUser(ctx context.Context, user RequestUser) context.Context {
	if user.Role == "" {
		user.Role = RoleUser
	}
	if user.Scopes == nil {
		user.Scopes = FullScopes()
	}
	if user.Domains == nil {
		user.Domains = FullDomains()
	}
	if user.AuthVia == "" {
		user.AuthVia = AuthViaLegacy
	}
	return context.WithValue(ctx, userKey{}, user)
}

// FromContext returns the user stored in ctx, or the default identity when the
// context carries none.
func FromContext(ctx context.Context) RequestUser {
	if ctx != nil {
		if user, ok := ctx.Value(userKey{}).(RequestUser); ok {
			return user
		}
	}
	return DefaultUser()
}

// RequireUserEmail returns the caller's normalized email address.
func RequireUserEmail(ctx context.Context, requireHeader bool) (string, error) {
	user := FromContext(ctx)
	if email := user.NormalizedEmail(); email != "" {
		return email, nil
	}
	if requireHeader {
		return "", &PermissionDeniedError{Detail: "User identity header (X-Client-User-Email) is missing; " +
			"refusing access to personal service data."}
	}
	return "", &PermissionDeniedError{Detail: "No user email configured for this request."}
}

// RequireAdmin returns the caller when the role is admin, otherwise a
// PermissionDeniedError.
func RequireAdmin(ctx context.Context) (RequestUser, error) {
	user := FromContext(ctx)
	if !user.IsAdmin() {
		return user, &PermissionDeniedError{Detail: "Admin role (X-Client-User-Role: admin) is required for /mcp/ops tools."}
	}
	return user, nil
}
