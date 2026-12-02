package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ilnmors/ilnmors-mcp/internal/crypto"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func testKeyRing(t *testing.T) *crypto.KeyRing {
	t.Helper()
	k, err := crypto.NewKeyRing(strings.Repeat("test", 10))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestMemoryCredentialLifecycle(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryCredentialStore(testKeyRing(t))
	if err := s.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.IsDynamic() || !s.Ping(ctx) {
		t.Fatal("memory store should be dynamic and reachable")
	}
	if got, err := s.Get(ctx, "missing", "service"); err != nil || got != nil {
		t.Fatalf("missing: %v, %v", got, err)
	}
	if got, err := s.ListConfigured(ctx, "missing"); err != nil || len(got) != 0 {
		t.Fatalf("empty listing: %v, %v", got, err)
	}
	payload := map[string]string{"token": "private-test-token", "unicode": "한글"}
	ts, err := s.Upsert(ctx, " User@Example.COM ", " BookStack ", payload)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := time.Parse(time.RFC3339Nano, ts)
	_, offset := parsed.Zone()
	if err != nil || offset != 0 {
		t.Fatalf("timestamp: %q, %v", ts, err)
	}
	payload["token"] = "caller mutation"
	got, err := s.Get(ctx, "user@example.com", "bookstack")
	if err != nil || got["token"] != "private-test-token" || got["unicode"] != "한글" {
		t.Fatalf("roundtrip: %v, %v", got, err)
	}
	got["token"] = "result mutation"
	got, err = s.Get(ctx, " USER@EXAMPLE.COM ", "BOOKSTACK")
	if err != nil || got["token"] != "private-test-token" {
		t.Fatalf("result aliased storage: %v, %v", got, err)
	}
	if _, err := s.Upsert(ctx, "other@example.com", "forgejo", map[string]string{"token": "other"}); err != nil {
		t.Fatal(err)
	}
	configured, err := s.ListConfigured(ctx, " USER@example.com ")
	if err != nil || !reflect.DeepEqual(configured, map[string]string{"bookstack": ts}) {
		t.Fatalf("listing: %v, %v", configured, err)
	}
	if got, err := s.Get(ctx, "other@example.com", "bookstack"); err != nil || got != nil {
		t.Fatalf("cross-owner lookup: %v, %v", got, err)
	}
	if _, err := s.Upsert(ctx, "user@example.com", "bookstack", map[string]string{"replacement": "value"}); err != nil {
		t.Fatal(err)
	}
	got, err = s.Get(ctx, "user@example.com", "bookstack")
	if err != nil || !reflect.DeepEqual(got, map[string]string{"replacement": "value"}) {
		t.Fatalf("replacement: %v, %v", got, err)
	}
	for i, want := range []bool{true, false} {
		if deleted, err := s.Delete(ctx, " USER@EXAMPLE.COM ", " BOOKSTACK "); err != nil || deleted != want {
			t.Fatalf("delete %d: %v, %v", i, deleted, err)
		}
	}
	if got, err := s.Get(ctx, "user@example.com", "bookstack"); err != nil || got != nil {
		t.Fatalf("deleted row: %v, %v", got, err)
	}
	if _, err := s.Upsert(ctx, "empty@example.com", "service", nil); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get(ctx, "empty@example.com", "service"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty payload: %v, %v", got, err)
	}
}

func TestMemoryEncryptionAndAAD(t *testing.T) {
	ctx := context.Background()
	kr := testKeyRing(t)
	s := NewMemoryCredentialStore(kr)
	payload := map[string]string{"token": "secret-never-stored-as-plaintext"}
	if _, err := s.Upsert(ctx, "user@example.com", "bookstack", payload); err != nil {
		t.Fatal(err)
	}
	blob := s.RawBlob(" USER@example.com ", " BOOKSTACK ")
	if len(blob) < 29 || blob[0] != 1 || bytes.Contains(blob, []byte(payload["token"])) {
		t.Fatalf("not an encrypted v1 blob: %x", blob)
	}
	if _, err := s.Upsert(ctx, "user@example.com", "bookstack", payload); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(blob, s.RawBlob("user@example.com", "bookstack")) {
		t.Fatal("nonce reuse")
	}
	for _, id := range []credentialID{{"other@example.com", "bookstack"}, {"user@example.com", "forgejo"}} {
		t.Run(id.email+"/"+id.service, func(t *testing.T) {
			s.rows[id] = credentialRow{blob: blob}
			if got, err := s.Get(ctx, id.email, id.service); !errors.Is(err, crypto.ErrCrypto) || got != nil {
				t.Fatalf("AAD bypass: %v, %v", got, err)
			}
		})
	}
	copyBlob := s.RawBlob("user@example.com", "bookstack")
	copyBlob[len(copyBlob)-1] ^= 1
	if _, err := s.Get(ctx, "user@example.com", "bookstack"); err != nil {
		t.Fatalf("RawBlob leaked mutable storage: %v", err)
	}
	s.rows[credentialID{"user@example.com", "bookstack"}] = credentialRow{blob: copyBlob}
	if _, err := s.Get(ctx, "user@example.com", "bookstack"); !errors.Is(err, crypto.ErrCrypto) {
		t.Fatalf("tampering accepted: %v", err)
	}
	if s.RawBlob("missing", "missing") != nil {
		t.Fatal("missing raw blob")
	}
	for _, id := range []credentialID{{" ", "service"}, {"user", " "}} {
		if _, err := s.Upsert(ctx, id.email, id.service, payload); !errors.Is(err, crypto.ErrCrypto) {
			t.Fatalf("empty AAD accepted: %v", err)
		}
	}
}

func TestMemoryConcurrentUse(t *testing.T) {
	s := NewMemoryCredentialStore(testKeyRing(t))
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			email := fmt.Sprintf("user%d@example.com", i)
			if _, err := s.Upsert(ctx, email, "service", map[string]string{"token": email}); err != nil {
				t.Error(err)
				return
			}
			if got, err := s.Get(ctx, email, "service"); err != nil || got["token"] != email {
				t.Errorf("get: %v, %v", got, err)
			}
			if _, err := s.ListConfigured(ctx, email); err != nil {
				t.Error(err)
			}
			_ = s.RawBlob(email, "service")
			if ok, err := s.Delete(ctx, email, "service"); !ok || err != nil {
				t.Errorf("delete: %v, %v", ok, err)
			}
		})
	}
	wg.Wait()
}

func TestMemoryCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := NewMemoryCredentialStore(testKeyRing(t))
	if _, err := s.Upsert(ctx, "u", "s", nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, "u", "s"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.ListConfigured(ctx, "u"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.Delete(ctx, "u", "s"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(s.rows) != 0 {
		t.Fatal("cancelled write persisted")
	}
}

type fakeDB struct {
	exec     func(context.Context, string, ...any) (pgconn.CommandTag, error)
	query    func(context.Context, string, ...any) (pgx.Rows, error)
	queryRow func(context.Context, string, ...any) pgx.Row
	pingErr  error
	closed   bool
}

func (f *fakeDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return f.exec(ctx, sql, args...)
}
func (f *fakeDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return f.query(ctx, sql, args...)
}
func (f *fakeDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return f.queryRow(ctx, sql, args...)
}
func (f *fakeDB) Ping(context.Context) error { return f.pingErr }
func (f *fakeDB) Close()                     { f.closed = true }

type fakeRow func(...any) error

func (f fakeRow) Scan(dest ...any) error { return f(dest...) }

type fakeRows struct {
	pgx.Rows
	values  [][2]any
	next    int
	err     error
	scanErr error
	closed  bool
}

func (r *fakeRows) Next() bool { r.next++; return r.next <= len(r.values) }
func (r *fakeRows) Scan(dest ...any) error {
	if r.scanErr != nil {
		return r.scanErr
	}
	*dest[0].(*string) = r.values[r.next-1][0].(string)
	*dest[1].(*time.Time) = r.values[r.next-1][1].(time.Time)
	return nil
}
func (r *fakeRows) Err() error { return r.err }
func (r *fakeRows) Close()     { r.closed = true }

func TestPostgresCredentialQueries(t *testing.T) {
	ctx := context.WithValue(context.Background(), struct{}{}, "request")
	kr := testKeyRing(t)
	db := &fakeDB{}
	s := &PostgresCredentialStore{pool: db, keyring: kr}
	now := time.Date(2026, 12, 2, 12, 34, 56, 123456000, time.FixedZone("offset", 3600))
	var saved []byte
	db.exec = func(gotCtx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
		if gotCtx != ctx || sql != schemaSQL || len(args) != 0 {
			t.Fatalf("schema execution: %q %v", sql, args)
		}
		return pgconn.NewCommandTag("CREATE TABLE"), nil
	}
	if err := s.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	db.queryRow = func(gotCtx context.Context, sql string, args ...any) pgx.Row {
		if gotCtx != ctx || !strings.Contains(sql, "ON CONFLICT (user_email, service)") || !strings.Contains(sql, "RETURNING updated_at") || len(args) != 3 {
			t.Fatalf("upsert query: %q %v", sql, args)
		}
		if args[0] != "user@example.com" || args[1] != "bookstack" {
			t.Fatalf("normalization: %v", args)
		}
		saved = args[2].([]byte)
		if got, err := kr.DecryptCredentials(args[0].(string), args[1].(string), saved); err != nil || got["token"] != "private" {
			t.Fatalf("unencrypted database argument: %v %v", got, err)
		}
		return fakeRow(func(dest ...any) error { *dest[0].(*time.Time) = now; return nil })
	}
	ts, err := s.Upsert(ctx, " User@Example.COM ", " BookStack ", map[string]string{"token": "private"})
	if err != nil || ts != "2026-12-02T11:34:56.123456+00:00" {
		t.Fatalf("timestamp: %s, %v", ts, err)
	}
	db.queryRow = func(gotCtx context.Context, sql string, args ...any) pgx.Row {
		if gotCtx != ctx || sql != "SELECT encrypted_payload FROM user_credentials WHERE user_email = $1 AND service = $2" || !reflect.DeepEqual(args, []any{"user@example.com", "bookstack"}) {
			t.Fatalf("get: %q %v", sql, args)
		}
		return fakeRow(func(dest ...any) error { *dest[0].(*[]byte) = saved; return nil })
	}
	got, err := s.Get(ctx, " USER@example.com ", " BOOKSTACK ")
	if err != nil || got["token"] != "private" {
		t.Fatalf("get: %v, %v", got, err)
	}
	rows := &fakeRows{values: [][2]any{{"bookstack", now}}}
	db.query = func(gotCtx context.Context, sql string, args ...any) (pgx.Rows, error) {
		if gotCtx != ctx || sql != "SELECT service, updated_at FROM user_credentials WHERE user_email = $1 ORDER BY service" || !reflect.DeepEqual(args, []any{"user@example.com"}) {
			t.Fatalf("list: %q %v", sql, args)
		}
		return rows, nil
	}
	listed, err := s.ListConfigured(ctx, " USER@example.COM ")
	if err != nil || !reflect.DeepEqual(listed, map[string]string{"bookstack": ts}) || !rows.closed {
		t.Fatalf("list: %v, %v, closed=%v", listed, err, rows.closed)
	}
	for _, count := range []int{1, 0} {
		db.exec = func(gotCtx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
			if gotCtx != ctx || sql != "DELETE FROM user_credentials WHERE user_email = $1 AND service = $2" || !reflect.DeepEqual(args, []any{"user@example.com", "bookstack"}) {
				t.Fatalf("delete: %q %v", sql, args)
			}
			return pgconn.NewCommandTag(fmt.Sprintf("DELETE %d", count)), nil
		}
		if ok, err := s.Delete(ctx, " USER@example.com ", " BOOKSTACK "); err != nil || ok != (count > 0) {
			t.Fatalf("delete: %v, %v", ok, err)
		}
	}
	if !s.IsDynamic() || !s.Ping(ctx) {
		t.Fatal("expected dynamic and reachable")
	}
	db.pingErr = errors.New("offline")
	if s.Ping(ctx) {
		t.Fatal("offline ping succeeded")
	}
	s.Close()
	if !db.closed {
		t.Fatal("pool not closed")
	}
}

func TestPostgresCredentialFailures(t *testing.T) {
	ctx := context.Background()
	want := errors.New("database failure")
	db := &fakeDB{
		exec:     func(context.Context, string, ...any) (pgconn.CommandTag, error) { return pgconn.CommandTag{}, want },
		query:    func(context.Context, string, ...any) (pgx.Rows, error) { return nil, want },
		queryRow: func(context.Context, string, ...any) pgx.Row { return fakeRow(func(...any) error { return want }) },
	}
	s := &PostgresCredentialStore{pool: db, keyring: testKeyRing(t)}
	if err := s.Initialize(ctx); !errors.Is(err, want) {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, "u", "s"); !errors.Is(err, want) {
		t.Fatal(err)
	}
	if _, err := s.Upsert(ctx, "u", "s", nil); !errors.Is(err, want) {
		t.Fatal(err)
	}
	if _, err := s.Delete(ctx, "u", "s"); !errors.Is(err, want) {
		t.Fatal(err)
	}
	if _, err := s.ListConfigured(ctx, "u"); !errors.Is(err, want) {
		t.Fatal(err)
	}
	db.queryRow = func(context.Context, string, ...any) pgx.Row {
		return fakeRow(func(...any) error { return pgx.ErrNoRows })
	}
	if got, err := s.Get(ctx, "u", "s"); err != nil || got != nil {
		t.Fatalf("missing row: %v, %v", got, err)
	}
	db.queryRow = func(context.Context, string, ...any) pgx.Row {
		return fakeRow(func(dest ...any) error { *dest[0].(*[]byte) = []byte("invalid ciphertext"); return nil })
	}
	if _, err := s.Get(ctx, "u", "s"); !errors.Is(err, crypto.ErrCrypto) {
		t.Fatal(err)
	}
	if _, err := s.Upsert(ctx, " ", "s", nil); !errors.Is(err, crypto.ErrCrypto) {
		t.Fatal(err)
	}
	for _, failScan := range []bool{false, true} {
		rows := &fakeRows{values: [][2]any{{"s", time.Now()}}}
		if failScan {
			rows.scanErr = want
		} else {
			rows.err = want
		}
		db.query = func(context.Context, string, ...any) (pgx.Rows, error) { return rows, nil }
		if got, err := s.ListConfigured(ctx, "u"); !errors.Is(err, want) || got != nil || !rows.closed {
			t.Fatalf("iteration failure: %v, %v, closed=%v", got, err, rows.closed)
		}
	}
}

func TestISOUTC(t *testing.T) {
	if got := isoUTC(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); got != "2026-01-01T00:00:00+00:00" {
		t.Fatal(got)
	}
}
