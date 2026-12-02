package accesskeys

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestGenerateAndParseAccessKey(t *testing.T) {
	seen := map[string]bool{}
	for range 50 {
		key, id, prefix, digest, err := GenerateAccessKey()
		if err != nil {
			t.Fatal(err)
		}
		if seen[key] {
			t.Fatal("duplicate random key")
		}
		seen[key] = true
		parts := strings.Split(key, ".")
		if len(parts) != 3 || parts[0] != "ilak" || parts[1] != id || prefix != "ilak."+id {
			t.Fatalf("bad key shape: %q", key)
		}
		idRaw, err := base64.RawURLEncoding.DecodeString(id)
		if err != nil || len(idRaw) != 8 {
			t.Fatal("bad random ID")
		}
		secretRaw, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil || len(secretRaw) != 32 {
			t.Fatal("secret must contain 256 random bits")
		}
		gotID, normalized, ok := SplitPresentedKey(" \n" + key + "\t")
		if !ok || gotID != id || normalized != key {
			t.Fatal("parse failed")
		}
		if digest != HashPresentedKey(key) || !DigestMatches(AccessKeyRecord{KeyDigest: digest}, key) || DigestMatches(AccessKeyRecord{KeyDigest: digest}, key+"x") {
			t.Fatal("digest mismatch")
		}
	}
	if got := HashPresentedKey("abc"); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatal(got)
	}
	if HashPresentedKey(" key ") == HashPresentedKey("key") {
		t.Fatal("hash must not normalize input")
	}
}

func TestSplitPresentedKeyBoundaries(t *testing.T) {
	for _, raw := range []string{"", " ", "legacy-shared-token", "ilak.a.b", "ILAK.12345678.secret", "ilak..123456789", "ilak.123456789.", "ilak.12345678.secret.extra", "ilak." + strings.Repeat("a", 65) + ".secret", "ilak.id." + strings.Repeat("b", 129), strings.Repeat("x", 257)} {
		if _, _, ok := SplitPresentedKey(raw); ok {
			t.Errorf("accepted %q", raw)
		}
	}
	for _, raw := range []string{"ilak.12345678.x", "ilak." + strings.Repeat("a", 64) + "." + strings.Repeat("b", 128), "ilak.한글아이디.비밀문자열"} {
		if _, _, ok := SplitPresentedKey(raw); !ok {
			t.Errorf("rejected valid Python shape %q", raw)
		}
	}
}

func TestImportExistingKey(t *testing.T) {
	const key = "legacy-existing-token-123"
	opts := ImportOptions{Name: "old bridge", Owner: " User@Example.COM "}
	r, err := ImportExistingKey(" \t"+key+"\n", opts)
	if err != nil {
		t.Fatal(err)
	}
	if r.KeyID != ImportedKeyID(key) || r.KeyID != ImportedKeyID(" "+key+" ") || r.Prefix != "imported" || r.Owner != "user@example.com" || r.Kind != KindBridge || r.Role != "admin" || !DigestMatches(r, key) || !r.IsActive() {
		t.Fatalf("bad import: %+v", r)
	}
	if !reflect.DeepEqual(r.Domains, AllowedDomains()) || !reflect.DeepEqual(r.Scopes, AllowedScopes()) || r.CreatedAt.Location() != time.UTC {
		t.Fatal("bad import defaults")
	}
	opts.Domains, opts.Scopes = []string{}, []string{}
	r, err = ImportExistingKey(key, opts)
	if err != nil || len(r.Domains) != 0 || len(r.Scopes) != 0 {
		t.Fatal("Python permits explicitly empty imported scopes")
	}
	opts.Domains, opts.Scopes = []string{DomainHome}, []string{ScopeWrite}
	r, err = ImportExistingKey(key, opts)
	if err != nil {
		t.Fatal(err)
	}
	opts.Domains[0] = DomainOps
	if r.Domains[0] != DomainHome {
		t.Fatal("import aliases options")
	}
	generated, _, _, _, _ := GenerateAccessKey()
	for _, value := range []string{"short", strings.Repeat("x", 257), "legacy-token-\x00-invalid", "legacy-token-\x7f-invalid", generated} {
		if _, err := ImportExistingKey(value, ImportOptions{}); !errors.Is(err, ErrValidation) {
			t.Errorf("accepted invalid import %q: %v", value, err)
		}
	}
	for _, options := range []ImportOptions{{Kind: "superuser"}, {Domains: []string{"unknown"}}, {Scopes: []string{"execute"}}} {
		if _, err := ImportExistingKey(key, options); !errors.Is(err, ErrValidation) {
			t.Errorf("accepted invalid options %+v", options)
		}
	}
}

func TestValidateIssueRequest(t *testing.T) {
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	spec, err := ValidateIssueRequest(IssueRequest{Name: "  My key  ", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Name != "My key" || spec.Kind != KindPersonal || !reflect.DeepEqual(spec.Domains, DefaultDomains()) || !reflect.DeepEqual(spec.Scopes, DefaultScopes()) || spec.ExpiresAt != nil {
		t.Fatalf("bad defaults: %+v", spec)
	}
	spec.Domains[0] = DomainOps
	next, _ := ValidateIssueRequest(IssueRequest{Name: "new"})
	if next.Domains[0] != DomainPIM {
		t.Fatal("defaults were mutated")
	}
	req := IssueRequest{Name: strings.Repeat("가", 100), Kind: " BRIDGE ", Domains: " OPS, pim HOME,pim ", Scopes: []any{" READ ", "write", "read"}, IsAdmin: true, ExpiresAt: "2026-12-03T09:00:00+09:00", Now: now}
	spec, err = ValidateIssueRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Kind != KindBridge || !reflect.DeepEqual(spec.Domains, []string{"ops", "pim", "home"}) || !reflect.DeepEqual(spec.Scopes, []string{"read", "write"}) || !spec.ExpiresAt.Equal(now.Add(24*time.Hour)) || spec.ExpiresAt.Location() != time.UTC {
		t.Fatalf("bad normalization: %+v", spec)
	}
}

func TestValidateIssueRequestErrors(t *testing.T) {
	tests := []struct {
		name string
		req  IssueRequest
		want error
	}{
		{"nonstring name", IssueRequest{Name: 42}, ErrValidation},
		{"missing name", IssueRequest{Name: " \t "}, ErrValidation},
		{"long name", IssueRequest{Name: strings.Repeat("가", 101)}, ErrValidation},
		{"name control", IssueRequest{Name: "abc\x00def"}, ErrValidation},
		{"name DEL", IssueRequest{Name: "abc\x7fdef"}, ErrValidation},
		{"unknown kind", IssueRequest{Name: "key", Kind: "robot"}, ErrValidation},
		{"empty kind", IssueRequest{Name: "key", Kind: ""}, ErrValidation},
		{"bridge forbidden", IssueRequest{Name: "key", Kind: KindBridge}, ErrForbidden},
		{"ops forbidden", IssueRequest{Name: "key", Domains: []string{"pim", "ops"}}, ErrForbidden},
		{"domains type", IssueRequest{Name: "key", Domains: 1}, ErrValidation},
		{"domains empty", IssueRequest{Name: "key", Domains: []string{}}, ErrValidation},
		{"domains blank", IssueRequest{Name: "key", Domains: " , "}, ErrValidation},
		{"domains unknown", IssueRequest{Name: "key", Domains: []string{"unknown"}}, ErrValidation},
		{"scopes type", IssueRequest{Name: "key", Scopes: map[string]string{}}, ErrValidation},
		{"scopes empty", IssueRequest{Name: "key", Scopes: []any{}}, ErrValidation},
		{"scopes unknown", IssueRequest{Name: "key", Scopes: "execute"}, ErrValidation},
		{"scopes invalid element", IssueRequest{Name: "key", Scopes: []any{123}}, ErrValidation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ValidateIssueRequest(tt.req); !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestIssueExpiryBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	max := now.Add(3650 * 24 * time.Hour)
	cases := []struct {
		raw   any
		valid bool
		want  *time.Time
	}{
		{nil, true, nil}, {" ", true, nil}, {now.Add(time.Nanosecond), true, timePtr(now.Add(time.Nanosecond))}, {max, true, &max},
		{now, false, nil}, {now.Add(-time.Second), false, nil}, {max.Add(time.Nanosecond), false, nil},
		{"tomorrow", false, nil}, {42, false, nil}, {"2026-12-03T00:00:00Z", true, timePtr(now.Add(24 * time.Hour))},
		{"2026-12-03T00:00:00", true, timePtr(now.Add(24 * time.Hour))}, {"2026-12-03", true, timePtr(now.Add(24 * time.Hour))},
	}
	for _, tt := range cases {
		t.Run(fmt.Sprint(tt.raw), func(t *testing.T) {
			spec, err := ValidateIssueRequest(IssueRequest{Name: "key", ExpiresAt: tt.raw, Now: now})
			if !tt.valid {
				if !errors.Is(err, ErrValidation) {
					t.Fatalf("accepted %v", tt.raw)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.want == nil {
				if spec.ExpiresAt != nil {
					t.Fatal("expected nil expiry")
				}
			} else if spec.ExpiresAt == nil || !spec.ExpiresAt.Equal(*tt.want) {
				t.Fatalf("got %v, want %v", spec.ExpiresAt, tt.want)
			}
		})
	}
}
func timePtr(t time.Time) *time.Time { return &t }

func TestRecordStateAndPublicMetadata(t *testing.T) {
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	r := AccessKeyRecord{KeyID: "id", Prefix: "ilak.id", KeyDigest: HashPresentedKey("secret"), Role: " Admins ", CreatedAt: now.In(time.FixedZone("offset", 3600)), Domains: []string{"pim"}, Scopes: []string{"read"}}
	if !r.IsActive(now) || r.IsExpired(now) || r.IsRevoked() || !r.IsAdminRole() {
		t.Fatal("invalid initial state")
	}
	r.ExpiresAt = timePtr(now.Add(time.Second))
	if !r.IsActive(now) || r.IsActive(now.Add(time.Second)) || !r.IsExpired(now.Add(time.Second)) {
		t.Fatal("expiry boundary failed")
	}
	r.ExpiresAt = nil
	r.RevokedAt = &now
	if r.IsActive(now) || !r.IsRevoked() {
		t.Fatal("revoked key active")
	}
	public := r.ToPublicDict()
	for _, name := range []string{"key_digest", "digest", "presented", "secret"} {
		if _, ok := public[name]; ok {
			t.Fatalf("public metadata leaks %s", name)
		}
	}
	if public["expires_at"] != nil || public["created_at"] != "2026-12-02T00:00:00+00:00" {
		t.Fatalf("bad public timestamps: %+v", public)
	}
	public["domains"].([]string)[0] = "ops"
	if r.Domains[0] != "pim" {
		t.Fatal("public metadata aliases record")
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), r.KeyDigest) || strings.Contains(string(raw), "key_digest") {
		t.Fatal("JSON leaked digest")
	}
	r.Role = "reader"
	if r.IsAdminRole() {
		t.Fatal("reader treated as admin")
	}
}

func TestMemoryAccessKeyStoreLifecycle(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryAccessKeyStore()
	defer s.Close()
	if err := s.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get(ctx, "missing"); err != nil || got != nil {
		t.Fatal("missing key must return nil")
	}
	now := time.Now().UTC()
	for _, r := range []AccessKeyRecord{
		{KeyID: "a", Owner: "user@example.com", CreatedAt: now, Domains: []string{"pim"}, ExpiresAt: timePtr(now.Add(time.Hour))},
		{KeyID: "b", Owner: "user@example.com", CreatedAt: now, Domains: []string{"home"}},
		{KeyID: "new", Owner: "user@example.com", CreatedAt: now.Add(time.Second)},
		{KeyID: "other", Owner: "other@example.com", CreatedAt: now.Add(2 * time.Second)},
	} {
		if err := s.Create(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.ListForOwner(ctx, " User@Example.COM ")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || rows[0].KeyID != "new" || rows[1].KeyID != "b" || rows[2].KeyID != "a" {
		t.Fatalf("wrong memory order: %+v", rows)
	}
	if changed, err := s.Revoke(ctx, "a"); err != nil || !changed {
		t.Fatal("revoke failed")
	}
	if changed, err := s.Revoke(ctx, "a"); err != nil || changed {
		t.Fatal("second revoke must be false")
	}
	if changed, err := s.Revoke(ctx, "missing"); err != nil || changed {
		t.Fatal("missing revoke must be false")
	}
	before, _ := s.Get(ctx, "a")
	stamp := *before.RevokedAt
	if err := s.TouchLastUsed(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	after, _ := s.Get(ctx, "a")
	if after.LastUsedAt == nil || !after.RevokedAt.Equal(stamp) || after.IsActive(now) {
		t.Fatal("touch changed revocation")
	}
	if err := s.TouchLastUsed(ctx, "missing"); err != nil {
		t.Fatal(err)
	}
	rows, _ = s.ListForOwner(ctx, "user@example.com")
	if len(rows) != 3 {
		t.Fatal("listing must include revoked keys")
	}
}

func TestMemoryStoreCopyIsolationAndConcurrency(t *testing.T) {
	ctx := context.Background()
	var s MemoryAccessKeyStore
	now := time.Now().UTC()
	r := AccessKeyRecord{KeyID: "id", Owner: "owner", CreatedAt: now, Domains: []string{"pim"}, Scopes: []string{"read"}, ExpiresAt: timePtr(now.Add(time.Hour))}
	if err := s.Create(ctx, r); err != nil {
		t.Fatal(err)
	}
	r.Domains[0] = "ops"
	*r.ExpiresAt = now
	got, _ := s.Get(ctx, "id")
	if got.Domains[0] != "pim" || !got.IsActive(now) {
		t.Fatal("create retained mutable input")
	}
	got.Domains[0] = "ops"
	*got.ExpiresAt = now
	listed, _ := s.ListForOwner(ctx, "owner")
	listed[0].Scopes[0] = "write"
	*listed[0].ExpiresAt = now
	got, _ = s.Get(ctx, "id")
	if got.Domains[0] != "pim" || got.Scopes[0] != "read" || !got.IsActive(now) {
		t.Fatal("reads retained mutable output")
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			for range 20 {
				_ = s.TouchLastUsed(ctx, "id")
				_, _ = s.Get(ctx, "id")
				_, _ = s.ListForOwner(ctx, "owner")
				_, _ = s.Revoke(ctx, "id")
			}
		})
	}
	wg.Wait()
	got, _ = s.Get(ctx, "id")
	if !got.IsRevoked() || got.LastUsedAt == nil {
		t.Fatal("concurrent operations lost data")
	}
}

func TestMemoryStoreCancelledContext(t *testing.T) {
	s := NewMemoryAccessKeyStore()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !errors.Is(s.Initialize(ctx), context.Canceled) {
		t.Fatal("initialize ignored cancellation")
	}
	if !errors.Is(s.Create(ctx, AccessKeyRecord{KeyID: "id"}), context.Canceled) {
		t.Fatal("create ignored cancellation")
	}
	if _, err := s.Get(ctx, "id"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.ListForOwner(ctx, "owner"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.Revoke(ctx, "id"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := s.TouchLastUsed(ctx, "id"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// These fakes test the actual pgx boundary, including scan types, query arguments,
// NULL timestamps, command tags and row errors without a PostgreSQL service.
type dbCall struct {
	sql    string
	args   []any
	values []any
	rows   [][]any
	err    error
	tag    string
}
type fakeDB struct {
	t      *testing.T
	calls  []dbCall
	closed bool
}

func (f *fakeDB) take(sql string, args []any) dbCall {
	f.t.Helper()
	if len(f.calls) == 0 {
		f.t.Fatalf("unexpected query %s", sql)
	}
	call := f.calls[0]
	f.calls = f.calls[1:]
	if strings.Join(strings.Fields(sql), " ") != strings.Join(strings.Fields(call.sql), " ") || !reflect.DeepEqual(args, call.args) {
		f.t.Fatalf("query mismatch\ngot %q %#v\nwant %q %#v", sql, args, call.sql, call.args)
	}
	return call
}
func (f *fakeDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	c := f.take(sql, args)
	return pgconn.NewCommandTag(c.tag), c.err
}
func (f *fakeDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	c := f.take(sql, args)
	return fakeRow{c.values, c.err}
}
func (f *fakeDB) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	c := f.take(sql, args)
	if c.err != nil {
		return nil, c.err
	}
	return &fakeRows{values: c.rows}, nil
}
func (f *fakeDB) Close() { f.closed = true }

type fakeRow struct {
	values []any
	err    error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(r.values) != len(dest) {
		return fmt.Errorf("scan columns mismatch")
	}
	for i, value := range r.values {
		target := reflect.ValueOf(dest[i]).Elem()
		if value == nil {
			target.SetZero()
		} else {
			target.Set(reflect.ValueOf(value))
		}
	}
	return nil
}

type fakeRows struct {
	pgx.Rows
	values [][]any
	index  int
	closed bool
	err    error
}

func (r *fakeRows) Next() bool {
	if r.index >= len(r.values) {
		return false
	}
	r.index++
	return true
}
func (r *fakeRows) Scan(dest ...any) error { return (fakeRow{r.values[r.index-1], nil}).Scan(dest...) }
func (r *fakeRows) Close()                 { r.closed = true }
func (r *fakeRows) Err() error             { return r.err }

func TestPostgresAccessKeyStoreQueriesAndMapping(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	offset := now.In(time.FixedZone("offset", 3600))
	expiry := offset.Add(time.Hour)
	r := AccessKeyRecord{KeyID: "id", Prefix: "ilak.id", KeyDigest: HashPresentedKey("not-persisted"), Name: "key", Owner: "owner", Role: "admin", Kind: KindBridge, Domains: []string{"pim", "ops"}, Scopes: []string{"read", "write"}, CreatedAt: offset, ExpiresAt: &expiry}
	values := []any{r.KeyID, r.Prefix, r.KeyDigest, r.Name, r.Owner, r.Role, r.Kind, "pim,,ops,", "read,write", offset, &expiry, nil, nil}
	db := &fakeDB{t: t, calls: []dbCall{
		{sql: schemaSQL}, {sql: ownerIndexSQL},
		{sql: createSQL, args: []any{r.KeyID, r.Prefix, r.KeyDigest, r.Name, r.Owner, r.Role, r.Kind, "pim,ops", "read,write", r.CreatedAt, r.ExpiresAt, r.RevokedAt, r.LastUsedAt}, tag: "INSERT 0 1"},
		{sql: getSQL, args: []any{"id"}, values: values},
		{sql: getSQL, args: []any{"missing"}, err: pgx.ErrNoRows},
		{sql: listSQL, args: []any{"owner"}, rows: [][]any{values}},
		{sql: revokeSQL, args: []any{"id"}, tag: "UPDATE 1"}, {sql: revokeSQL, args: []any{"id"}, tag: "UPDATE 0"},
		{sql: touchSQL, args: []any{"id"}, tag: "UPDATE 1"},
	}}
	s := &PostgresAccessKeyStore{db: db}
	if err := s.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, r); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, "id")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Domains, r.Domains) || !reflect.DeepEqual(got.Scopes, r.Scopes) || got.ExpiresAt.Location() != time.UTC || got.CreatedAt.Location() != time.UTC || !got.ExpiresAt.Equal(expiry) || got.RevokedAt != nil || got.LastUsedAt != nil {
		t.Fatalf("bad mapped record %+v", got)
	}
	if missing, err := s.Get(ctx, "missing"); err != nil || missing != nil {
		t.Fatal("bad missing record")
	}
	rows, err := s.ListForOwner(ctx, " OWNER ")
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if changed, err := s.Revoke(ctx, "id"); err != nil || !changed {
		t.Fatal(changed, err)
	}
	if changed, err := s.Revoke(ctx, "id"); err != nil || changed {
		t.Fatal(changed, err)
	}
	if err := s.TouchLastUsed(ctx, "id"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if !db.closed || len(db.calls) != 0 {
		t.Fatal("close or unconsumed calls")
	}
}

func TestPostgresAccessKeyStoreErrors(t *testing.T) {
	boom := errors.New("database unavailable")
	tests := []struct {
		name string
		call dbCall
		run  func(*PostgresAccessKeyStore) error
	}{
		{"initialize", dbCall{sql: schemaSQL, err: boom}, func(s *PostgresAccessKeyStore) error { return s.Initialize(context.Background()) }},
		{"create", dbCall{sql: createSQL, args: []any{"", "", "", "", "", "", "", "", "", time.Time{}, (*time.Time)(nil), (*time.Time)(nil), (*time.Time)(nil)}, err: boom}, func(s *PostgresAccessKeyStore) error { return s.Create(context.Background(), AccessKeyRecord{}) }},
		{"get", dbCall{sql: getSQL, args: []any{"id"}, err: boom}, func(s *PostgresAccessKeyStore) error { _, err := s.Get(context.Background(), "id"); return err }},
		{"list", dbCall{sql: listSQL, args: []any{"owner"}, err: boom}, func(s *PostgresAccessKeyStore) error {
			_, err := s.ListForOwner(context.Background(), "owner")
			return err
		}},
		{"revoke", dbCall{sql: revokeSQL, args: []any{"id"}, err: boom}, func(s *PostgresAccessKeyStore) error { _, err := s.Revoke(context.Background(), "id"); return err }},
		{"touch", dbCall{sql: touchSQL, args: []any{"id"}, err: boom}, func(s *PostgresAccessKeyStore) error { return s.TouchLastUsed(context.Background(), "id") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := &fakeDB{t: t, calls: []dbCall{tt.call}}
			if err := tt.run(&PostgresAccessKeyStore{db: db}); !errors.Is(err, boom) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestPublicTimestampPythonPrecision(t *testing.T) {
	base := time.Date(2026, 12, 2, 0, 0, 0, 100000000, time.UTC)
	if got := isoTime(base); got != "2026-12-02T00:00:00.100000+00:00" {
		t.Fatal(got)
	}
	if got := isoTime(base.Add(123456789 * time.Nanosecond)); got != "2026-12-02T00:00:00.223456+00:00" {
		t.Fatal(got)
	}
}

func TestPostgresScanErrors(t *testing.T) {
	ctx := context.Background()
	db := &fakeDB{t: t, calls: []dbCall{{sql: getSQL, args: []any{"id"}, values: []any{"bad column count"}}, {sql: listSQL, args: []any{"owner"}, rows: [][]any{{"bad column count"}}}}}
	s := &PostgresAccessKeyStore{db: db}
	if _, err := s.Get(ctx, "id"); err == nil {
		t.Fatal("scan error ignored by Get")
	}
	if _, err := s.ListForOwner(ctx, "owner"); err == nil {
		t.Fatal("scan error ignored by ListForOwner")
	}
}
