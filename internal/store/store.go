// Package store provides encrypted per-user service credential persistence.
package store

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/ilnmors/ilnmors-mcp/internal/crypto"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS user_credentials (
    user_email TEXT NOT NULL,
    service TEXT NOT NULL,
    encrypted_payload BYTEA NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_email, service)
);
`

// CredentialStore stores credentials encrypted and bound to their owner and service.
// Get returns nil, nil for a missing row. Upsert and ListConfigured use UTC ISO
// 8601 timestamps. Close releases the underlying pool for PostgreSQL stores.
type CredentialStore interface {
	IsDynamic() bool
	Initialize(context.Context) error
	Get(context.Context, string, string) (map[string]string, error)
	ListConfigured(context.Context, string) (map[string]string, error)
	Upsert(context.Context, string, string, map[string]string) (string, error)
	Delete(context.Context, string, string) (bool, error)
	Ping(context.Context) bool
	Close()
}

func norm(value string) string { return strings.ToLower(strings.TrimSpace(value)) }

// Match datetime.isoformat() including its explicit UTC offset and microseconds.
func isoUTC(t time.Time) string {
	t = t.UTC()
	if t.Nanosecond() == 0 {
		return t.Format("2006-01-02T15:04:05+00:00")
	}
	return t.Format("2006-01-02T15:04:05.000000+00:00")
}

type credentialID struct{ email, service string }
type credentialRow struct {
	blob      []byte
	updatedAt time.Time
}

// MemoryCredentialStore uses real AES-256-GCM even for in-memory credentials.
// Construct it with NewMemoryCredentialStore; it is safe for concurrent use.
type MemoryCredentialStore struct {
	keyring *crypto.KeyRing
	mu      sync.RWMutex
	rows    map[credentialID]credentialRow
}

func NewMemoryCredentialStore(keyring *crypto.KeyRing) *MemoryCredentialStore {
	return &MemoryCredentialStore{keyring: keyring, rows: make(map[credentialID]credentialRow)}
}

func (*MemoryCredentialStore) IsDynamic() bool                  { return true }
func (*MemoryCredentialStore) Initialize(context.Context) error { return nil }
func (*MemoryCredentialStore) Close()                           {}
func (*MemoryCredentialStore) Ping(context.Context) bool        { return true }

func (s *MemoryCredentialStore) Get(ctx context.Context, email, service string) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id := credentialID{norm(email), norm(service)}
	s.mu.RLock()
	row, ok := s.rows[id]
	s.mu.RUnlock()
	if !ok {
		return nil, nil
	}
	return s.keyring.DecryptCredentials(id.email, id.service, row.blob)
}

func (s *MemoryCredentialStore) ListConfigured(ctx context.Context, email string) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	email = norm(email)
	result := make(map[string]string)
	s.mu.RLock()
	defer s.mu.RUnlock()
	for id, row := range s.rows {
		if id.email == email {
			result[id.service] = isoUTC(row.updatedAt)
		}
	}
	return result, nil
}

func (s *MemoryCredentialStore) Upsert(ctx context.Context, email, service string, payload map[string]string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	id := credentialID{norm(email), norm(service)}
	blob, err := s.keyring.EncryptCredentials(id.email, id.service, payload)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC().Truncate(time.Microsecond)
	s.rows[id] = credentialRow{blob: blob, updatedAt: now}
	return isoUTC(now), nil
}

func (s *MemoryCredentialStore) Delete(ctx context.Context, email, service string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	id := credentialID{norm(email), norm(service)}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.rows[id]
	delete(s.rows, id)
	return ok, nil
}

// RawBlob returns a copy of the stored ciphertext for encryption/AAD tests.
func (s *MemoryCredentialStore) RawBlob(email, service string) []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return bytes.Clone(s.rows[credentialID{norm(email), norm(service)}].blob)
}

type postgresDB interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
	Ping(context.Context) error
	Close()
}

// PostgresCredentialStore owns the supplied pgx pool. Pool connections are
// automatically replaced by pgx when broken; each operation respects its context.
type PostgresCredentialStore struct {
	pool    postgresDB
	keyring *crypto.KeyRing
}

func NewPostgresCredentialStore(pool *pgxpool.Pool, keyring *crypto.KeyRing) *PostgresCredentialStore {
	return &PostgresCredentialStore{pool: pool, keyring: keyring}
}

func (*PostgresCredentialStore) IsDynamic() bool { return true }
func (s *PostgresCredentialStore) Initialize(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, schemaSQL)
	return err
}
func (s *PostgresCredentialStore) Close()                        { s.pool.Close() }
func (s *PostgresCredentialStore) Ping(ctx context.Context) bool { return s.pool.Ping(ctx) == nil }

func (s *PostgresCredentialStore) Get(ctx context.Context, email, service string) (map[string]string, error) {
	email, service = norm(email), norm(service)
	var blob []byte
	err := s.pool.QueryRow(ctx, `SELECT encrypted_payload FROM user_credentials WHERE user_email = $1 AND service = $2`, email, service).Scan(&blob)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.keyring.DecryptCredentials(email, service, blob)
}

func (s *PostgresCredentialStore) ListConfigured(ctx context.Context, email string) (map[string]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT service, updated_at FROM user_credentials WHERE user_email = $1 ORDER BY service`, norm(email))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]string)
	for rows.Next() {
		var service string
		var updatedAt time.Time
		if err := rows.Scan(&service, &updatedAt); err != nil {
			return nil, err
		}
		result[service] = isoUTC(updatedAt)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *PostgresCredentialStore) Upsert(ctx context.Context, email, service string, payload map[string]string) (string, error) {
	email, service = norm(email), norm(service)
	blob, err := s.keyring.EncryptCredentials(email, service, payload)
	if err != nil {
		return "", err
	}
	var updatedAt time.Time
	err = s.pool.QueryRow(ctx, `
INSERT INTO user_credentials (user_email, service, encrypted_payload, updated_at)
VALUES ($1, $2, $3, NOW())
ON CONFLICT (user_email, service)
DO UPDATE SET
    encrypted_payload = EXCLUDED.encrypted_payload,
    updated_at = NOW()
RETURNING updated_at
`, email, service, blob).Scan(&updatedAt)
	if err != nil {
		return "", err
	}
	return isoUTC(updatedAt), nil
}

func (s *PostgresCredentialStore) Delete(ctx context.Context, email, service string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM user_credentials WHERE user_email = $1 AND service = $2`, norm(email), norm(service))
	return tag.RowsAffected() > 0, err
}

var _ CredentialStore = (*MemoryCredentialStore)(nil)
var _ CredentialStore = (*PostgresCredentialStore)(nil)
