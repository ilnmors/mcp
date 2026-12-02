package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ilnmors/ilnmors-mcp/internal/accesskeys"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
)

const testToken = "test-only-existing-bearer-value"

type trackedStore struct {
	*accesskeys.MemoryAccessKeyStore
	closed  bool
	failure string
}

func (s *trackedStore) Close() { s.closed = true }
func (s *trackedStore) Initialize(ctx context.Context) error {
	if s.failure == "initialize" {
		return errors.New(testToken)
	}
	return s.MemoryAccessKeyStore.Initialize(ctx)
}
func (s *trackedStore) Get(ctx context.Context, id string) (*accesskeys.AccessKeyRecord, error) {
	if s.failure == "get" {
		return nil, errors.New(testToken)
	}
	return s.MemoryAccessKeyStore.Get(ctx, id)
}
func (s *trackedStore) Create(ctx context.Context, r accesskeys.AccessKeyRecord) error {
	if s.failure == "create" {
		return errors.New(testToken)
	}
	return s.MemoryAccessKeyStore.Create(ctx, r)
}

func configuredArgs(t *testing.T) []string {
	t.Helper()
	t.Setenv("ILNMORS_MCP_ACCESS_KEY", "")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("database:\n  dsn: postgres://user:password@localhost/mcp\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return []string{"--name", "Test bridge", "--owner", " Admin@Example ", "--config", path}
}
func execute(t *testing.T, args []string, input io.Reader, s *trackedStore) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(args, input, &out, &errOut, func(context.Context, config.DatabaseConfig) (accesskeys.AccessKeyStore, error) { return s, nil })
	if strings.Contains(out.String()+errOut.String(), testToken) {
		t.Fatal("token leaked")
	}
	return code, out.String(), errOut.String()
}

func TestImportDigestAndExistingLifecycle(t *testing.T) {
	args := configuredArgs(t)
	s := &trackedStore{MemoryAccessKeyStore: accesskeys.NewMemoryAccessKeyStore()}
	code, out, errOut := execute(t, args, strings.NewReader(" \n"+testToken+"\n"), s)
	if code != 0 || !strings.HasPrefix(out, "stored imported-") || errOut != "" || !s.closed {
		t.Fatalf("%d %q %q closed=%v", code, out, errOut, s.closed)
	}
	record, err := s.Get(context.Background(), accesskeys.ImportedKeyID(testToken))
	if err != nil || record == nil {
		t.Fatalf("record: %v %v", record, err)
	}
	if record.KeyDigest != accesskeys.HashPresentedKey(testToken) || record.Prefix != "imported" || record.Owner != "admin@example" || record.Role != "admin" || record.Kind != "bridge" || strings.Join(record.Domains, ",") != "pim,knowledge,home,ops" || strings.Join(record.Scopes, ",") != "read,write" {
		t.Fatalf("unexpected record: %+v", record)
	}
	code, out, _ = execute(t, args, strings.NewReader(testToken), s)
	if code != 0 || !strings.Contains(out, "already stored:") {
		t.Fatalf("%d %s", code, out)
	}
	_, _ = s.Revoke(context.Background(), record.KeyID)
	code, _, errOut = execute(t, args, strings.NewReader(testToken), s)
	if code != 3 || !strings.Contains(errOut, "not reactivated") {
		t.Fatalf("%d %s", code, errOut)
	}
}

func TestExpiredKeyIsNotReactivated(t *testing.T) {
	args := configuredArgs(t)
	s := &trackedStore{MemoryAccessKeyStore: accesskeys.NewMemoryAccessKeyStore()}
	r, err := accesskeys.ImportExistingKey(testToken, accesskeys.ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Second)
	r.ExpiresAt = &past
	if err := s.Create(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := execute(t, args, strings.NewReader(testToken), s)
	if code != 3 || !strings.Contains(errOut, "not reactivated") {
		t.Fatalf("%d %s", code, errOut)
	}
}

func TestTokenSourcesAndMetadata(t *testing.T) {
	for _, source := range []string{"stdin", "env", "file"} {
		t.Run(source, func(t *testing.T) {
			args := configuredArgs(t)
			args = append(args, "--kind", "personal", "--role", "user", "--domains", "pim,home", "--scopes", "read")
			input := "wrong-short"
			switch source {
			case "stdin":
				input = testToken
			case "env":
				t.Setenv("ILNMORS_MCP_ACCESS_KEY", testToken)
			case "file":
				t.Setenv("ILNMORS_MCP_ACCESS_KEY", "wrong-env")
				path := filepath.Join(t.TempDir(), "token")
				if err := os.WriteFile(path, []byte(testToken+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--token-file", path)
			}
			s := &trackedStore{MemoryAccessKeyStore: accesskeys.NewMemoryAccessKeyStore()}
			code, out, errOut := execute(t, args, strings.NewReader(input), s)
			if code != 0 || !strings.Contains(out, "kind=personal owner=admin@example domains=pim,home scopes=read") {
				t.Fatalf("%d %s %s", code, out, errOut)
			}
		})
	}
}

func TestInvalidInputAndArguments(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		extra       []string
	}{
		{"oversize-whitespace", testToken + strings.Repeat(" ", 8192), nil},
		{"short", "too-short", nil}, {"control", testToken + "\x00", nil}, {"issued", "ilak.identifier.long-secret", nil},
		{"domain", testToken, []string{"--domains", "unknown"}}, {"scope", testToken, []string{"--scopes", "unknown"}},
		{"kind", testToken, []string{"--kind", "unknown"}}, {"positional", testToken, []string{"extra"}},
		{"missing-file", testToken, []string{"--token-file", "/nonexistent/test-key"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append(configuredArgs(t), tc.extra...)
			s := &trackedStore{MemoryAccessKeyStore: accesskeys.NewMemoryAccessKeyStore()}
			code, out, _ := execute(t, args, strings.NewReader(tc.input), s)
			if code != 2 || out != "" || s.closed {
				t.Fatalf("code=%d output=%q closed=%v", code, out, s.closed)
			}
		})
	}
	for _, args := range [][]string{nil, {"--name", "x"}, {"--owner", "x"}, {"--unknown"}} {
		var out, errOut bytes.Buffer
		if code := run(args, strings.NewReader(testToken), &out, &errOut, nil); code != 2 {
			t.Fatalf("args %v: %d", args, code)
		}
	}
}

func TestStoreFailuresAreSafeAndClose(t *testing.T) {
	for _, failure := range []string{"initialize", "get", "create"} {
		t.Run(failure, func(t *testing.T) {
			args := configuredArgs(t)
			s := &trackedStore{MemoryAccessKeyStore: accesskeys.NewMemoryAccessKeyStore(), failure: failure}
			code, _, errOut := execute(t, args, strings.NewReader(testToken), s)
			if code != 1 || !s.closed || errOut == "" {
				t.Fatalf("code=%d closed=%v error=%q", code, s.closed, errOut)
			}
		})
	}
	t.Run("factory", func(t *testing.T) {
		args := configuredArgs(t)
		var out, errOut bytes.Buffer
		code := run(args, strings.NewReader(testToken), &out, &errOut, func(context.Context, config.DatabaseConfig) (accesskeys.AccessKeyStore, error) {
			return nil, errors.New(testToken)
		})
		if code != 1 || strings.Contains(errOut.String(), testToken) {
			t.Fatalf("%d %s", code, &errOut)
		}
	})
}

func TestUnconfiguredAndMalformedConfig(t *testing.T) {
	args := configuredArgs(t)
	path := args[len(args)-1]
	for _, tc := range []struct {
		body string
		code int
	}{{"{}", 2}, {"server: [", 1}} {
		if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
			t.Fatal(err)
		}
		var out, errOut bytes.Buffer
		code := run(args, strings.NewReader(testToken), &out, &errOut, nil)
		if code != tc.code || strings.Contains(errOut.String(), "postgres://") {
			t.Fatalf("%d %s", code, &errOut)
		}
	}
}

func TestPoolConfigEscapesCredentialsAndPreservesDSN(t *testing.T) {
	host, name, user, password, mode := "localhost", "db' name", "user@name", "p' a\\ss", "disable"
	cfg, err := poolConfig(config.DatabaseConfig{Host: &host, Port: 5433, Name: &name, User: &user, Password: &password, SSLMode: mode})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConnConfig.Host != host || cfg.ConnConfig.Database != name || cfg.ConnConfig.User != user || cfg.ConnConfig.Password != password || cfg.ConnConfig.Port != 5433 || cfg.ConnConfig.TLSConfig != nil || cfg.ConnConfig.ConnectTimeout != 5*time.Second || cfg.ConnConfig.RuntimeParams["statement_timeout"] != "5000" {
		t.Fatal("structured config did not round-trip")
	}
	dsn := "postgres://specific:pass@localhost:5434/explicit?sslmode=disable"
	cfg, err = poolConfig(config.DatabaseConfig{DSN: &dsn, Host: &host, Port: 5433})
	if err != nil || cfg.ConnConfig.Database != "explicit" || cfg.ConnConfig.Port != 5434 {
		t.Fatalf("DSN priority: %v", err)
	}
}
