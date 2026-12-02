package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeStore struct {
	dynamic bool
}

func (f fakeStore) IsDynamic() bool { return f.dynamic }

var configEnvKeys = []string{
	"ILNMORS_MCP_CONFIG",
	"ILNMORS_MCP_HOST",
	"ILNMORS_MCP_PORT",
	"ILNMORS_MCP_UI_HOST",
	"ILNMORS_MCP_UI_PORT",
	"ILNMORS_MCP_PUBLIC_URL",
	"ILNMORS_MCP_AUTH_TOKEN",
	"ILNMORS_MCP_SECRET_KEY",
	"ILNMORS_MCP_REQUIRE_USER_HEADER",
	"ILNMORS_MCP_DEFAULT_USER",
	"ILNMORS_MCP_DEFAULT_ROLE",
	"ILNMORS_MCP_DB_DSN",
	"ILNMORS_MCP_POSTGRES_PASSWORD",
	"ILNMORS_MCP_OIDC_GROUPS_CLAIM",
	"ILNMORS_MCP_OIDC_ALLOWED_GROUPS",
	"ILNMORS_MCP_OIDC_ADMIN_GROUPS",
	"ILNMORS_MCP_OIDC_CLIENT_SECRET",
	"SSL_CERT_FILE",
	"TEST_AUTH_TOKEN",
	"TEST_DB_PASSWORD",
	"TEST_CLIENT_SECRET",
	"TEST_API_TOKEN",
	"TEST_SECRET_FILE",
}

func clearConfigEnv(t *testing.T) {
	t.Helper()
	for _, key := range configEnvKeys {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("Unsetenv(%s): %v", key, err)
		}
	}
}

func writeTempFile(t *testing.T, name string, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	return writeTempFile(t, "config.yaml", content)
}

func TestResolveSecretValue(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("TEST_API_TOKEN", "env-secret-123")

	if got := ResolveSecretValue(nil); got != nil {
		t.Fatalf("nil should resolve to nil, got %q", *got)
	}
	if got := ResolveSecretValue("   "); got != nil {
		t.Fatalf("blank should resolve to nil, got %q", *got)
	}
	if got := ResolveSecretValue("  plain-value  "); got == nil || *got != "plain-value" {
		t.Fatalf("plain value = %v", got)
	}
	if got := ResolveSecretValue("${TEST_API_TOKEN}"); got == nil || *got != "env-secret-123" {
		t.Fatalf("env expansion = %v", got)
	}
	if got := ResolveSecretValue("prefix-${TEST_API_TOKEN}-suffix"); got == nil || *got != "prefix-env-secret-123-suffix" {
		t.Fatalf("embedded env expansion = %v", got)
	}
	if got := ResolveSecretValue("${MISSING_TEST_VARIABLE}"); got != nil {
		t.Fatalf("missing env variable should resolve to nil, got %q", *got)
	}
	if got := ResolveSecretValue("${lower_case_allowed}"); got != nil {
		t.Fatalf("missing lower-case env variable should resolve to nil, got %q", *got)
	}
}

func TestResolveSecretFileThenValue(t *testing.T) {
	clearConfigEnv(t)
	secretPath := writeTempFile(t, "token.secret", "  super-secret-value \n")
	t.Setenv("TEST_API_TOKEN", "env-secret-123")

	if got := ResolveSecret(map[string]any{"token_file": secretPath}, "token"); got == nil || *got != "super-secret-value" {
		t.Fatalf("file secret = %v", got)
	}
	if got := ResolveSecret(map[string]any{"token": "${TEST_API_TOKEN}"}, "token"); got == nil || *got != "env-secret-123" {
		t.Fatalf("env secret = %v", got)
	}
	if got := ResolveSecret(map[string]any{"token": "   "}, "token"); got != nil {
		t.Fatalf("blank secret = %v", got)
	}
	if got := ResolveSecret(nil, "token"); got != nil {
		t.Fatalf("nil mapping = %v", got)
	}

	// The file wins over the inline value.
	if got := ResolveSecret(map[string]any{"token_file": secretPath, "token": "inline"}, "token"); got == nil || *got != "super-secret-value" {
		t.Fatalf("file precedence = %v", got)
	}

	// Missing or empty files fall through to the inline value.
	emptyPath := writeTempFile(t, "empty.secret", " \n\t")
	cases := []map[string]any{
		{"token_file": filepath.Join(t.TempDir(), "absent"), "token": "fallback"},
		{"token_file": emptyPath, "token": "fallback"},
	}
	for _, mapping := range cases {
		if got := ResolveSecret(mapping, "token"); got == nil || *got != "fallback" {
			t.Fatalf("fallback for %v = %v", mapping, got)
		}
	}

	// <key>_file itself supports ${ENV_VAR}.
	t.Setenv("TEST_SECRET_FILE", secretPath)
	if got := ResolveSecret(map[string]any{"token_file": "${TEST_SECRET_FILE}"}, "token"); got == nil || *got != "super-secret-value" {
		t.Fatalf("env file path = %v", got)
	}
}

func TestLoadConfigPathFromEnvironment(t *testing.T) {
	clearConfigEnv(t)
	path := writeConfig(t, "server:\n  host: \"10.1.2.3\"\n  port: 8123\n")
	t.Setenv("ILNMORS_MCP_CONFIG", path)
	cfg, err := LoadConfig("")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Server.Host != "10.1.2.3" || cfg.Server.Port != 8123 {
		t.Fatalf("listener = %q:%d", cfg.Server.Host, cfg.Server.Port)
	}

	t.Setenv("ILNMORS_MCP_CONFIG", filepath.Join(t.TempDir(), "absent.yaml"))
	t.Setenv("ILNMORS_MCP_HOST", "10.9.8.7")
	cfg, err = LoadConfig("")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Server.Host != "10.9.8.7" {
		t.Fatalf("missing ILNMORS_MCP_CONFIG target should fall back to env, got %q", cfg.Server.Host)
	}

	// An explicitly empty ILNMORS_MCP_CONFIG means "." in Python, not
	// config.yaml, so the environment-only branch is used.
	t.Setenv("ILNMORS_MCP_CONFIG", "")
	t.Setenv("ILNMORS_MCP_HOST", "10.9.8.6")
	cfg, err = LoadConfig("")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Server.Host != "10.9.8.6" {
		t.Fatalf("empty ILNMORS_MCP_CONFIG should use env, got %q", cfg.Server.Host)
	}
}

func TestLoadConfigMissingFileUsesEnvironment(t *testing.T) {
	clearConfigEnv(t)
	missing := filepath.Join(t.TempDir(), "absent.yaml")
	t.Setenv("ILNMORS_MCP_HOST", "0.0.0.0")
	t.Setenv("ILNMORS_MCP_PORT", "9099")
	t.Setenv("ILNMORS_MCP_UI_HOST", "127.0.0.2")
	t.Setenv("ILNMORS_MCP_UI_PORT", "9091")
	t.Setenv("ILNMORS_MCP_PUBLIC_URL", "https://mcp.example.test/")
	t.Setenv("ILNMORS_MCP_AUTH_TOKEN", "env-auth-token")
	t.Setenv("ILNMORS_MCP_SECRET_KEY", "${TEST_AUTH_TOKEN}")
	t.Setenv("TEST_AUTH_TOKEN", "env-secret-key")
	t.Setenv("ILNMORS_MCP_REQUIRE_USER_HEADER", "false")
	t.Setenv("ILNMORS_MCP_DEFAULT_USER", "  IL@Example.COM ")
	t.Setenv("ILNMORS_MCP_DEFAULT_ROLE", " Admin ")
	t.Setenv("SSL_CERT_FILE", "/etc/ssl/test-root.crt")

	cfg, err := LoadConfig(missing)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	server := cfg.Server
	if server.Host != "0.0.0.0" || server.Port != 9099 {
		t.Fatalf("host/port = %q/%d", server.Host, server.Port)
	}
	if server.UIHost == nil || *server.UIHost != "127.0.0.2" {
		t.Fatalf("ui_host = %v", server.UIHost)
	}
	if server.UIPort == nil || *server.UIPort != 9091 {
		t.Fatalf("ui_port = %v", server.UIPort)
	}
	if server.PublicURL == nil || *server.PublicURL != "https://mcp.example.test/" {
		t.Fatalf("env-only public_url is not rstrip'ed like Python: %v", server.PublicURL)
	}
	if server.AuthToken == nil || *server.AuthToken != "env-auth-token" {
		t.Fatalf("auth_token = %v", server.AuthToken)
	}
	if server.SecretKey == nil || *server.SecretKey != "env-secret-key" {
		t.Fatalf("secret_key = %v", server.SecretKey)
	}
	if server.CABundle == nil || *server.CABundle != "/etc/ssl/test-root.crt" {
		t.Fatalf("ca_bundle = %v", server.CABundle)
	}
	if server.RequireUserHeader {
		t.Fatal("require_user_header should be false")
	}
	if server.DefaultUser == nil || *server.DefaultUser != "il@example.com" {
		t.Fatalf("default_user = %v", server.DefaultUser)
	}
	if server.DefaultRole != "admin" {
		t.Fatalf("default_role = %q", server.DefaultRole)
	}
	if server.EffectiveUIHost() != "127.0.0.2" {
		t.Fatalf("effective_ui_host = %q", server.EffectiveUIHost())
	}
	if server.DefaultMaxChars != 6000 || server.HTTPTimeoutSeconds != 15.0 {
		t.Fatalf("defaults = %d/%v", server.DefaultMaxChars, server.HTTPTimeoutSeconds)
	}
	if cfg.Database.Port != 5432 || cfg.Database.SSLMode != "verify-full" {
		t.Fatalf("database defaults = %+v", cfg.Database)
	}
	if cfg.Oidc.SessionTTLSeconds != 28800 || cfg.Oidc.AuthMethod != "client_secret_basic" {
		t.Fatalf("oidc defaults = %+v", cfg.Oidc)
	}
	if len(cfg.Users) != 0 || len(cfg.Services) != 0 {
		t.Fatalf("env-only config should have no users/services")
	}
}

func TestLoadConfigMissingFileDefaults(t *testing.T) {
	clearConfigEnv(t)
	cfg, err := LoadConfig(filepath.Join(t.TempDir(), "absent.yaml"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Server.Host != "127.0.0.1" || cfg.Server.Port != 8090 {
		t.Fatalf("default listener = %q:%d", cfg.Server.Host, cfg.Server.Port)
	}
	if cfg.Server.UIHost != nil || cfg.Server.UIPort != nil {
		t.Fatalf("ui listener should be unset: %v/%v", cfg.Server.UIHost, cfg.Server.UIPort)
	}
	if !cfg.Server.RequireUserHeader || cfg.Server.DefaultRole != "user" {
		t.Fatalf("default server flags = %+v", cfg.Server)
	}
	if cfg.Server.EffectiveUIHost() != "127.0.0.1" {
		t.Fatalf("effective_ui_host = %q", cfg.Server.EffectiveUIHost())
	}
}

func TestLoadConfigDirectoryFallsBackToEnvironment(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("ILNMORS_MCP_HOST", "10.0.0.5")
	cfg, err := LoadConfig(t.TempDir())
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Server.Host != "10.0.0.5" {
		t.Fatalf("host = %q", cfg.Server.Host)
	}
}

func TestLoadConfigYAML(t *testing.T) {
	clearConfigEnv(t)
	secretKeyPath := writeTempFile(t, "secret-key", "  file-secret-key-value \n")
	clientSecretPath := writeTempFile(t, "oidc-secret", "oidc-file-secret\n")
	caPath := writeTempFile(t, "ca.crt", "CA\n")
	rootCertPath := writeTempFile(t, "root.crt", "ROOT\n")
	t.Setenv("TEST_AUTH_TOKEN", "expanded-auth-token")
	t.Setenv("TEST_DB_PASSWORD", "expanded-db-password")

	path := writeConfig(t, fmt.Sprintf(`
server:
  host: "0.0.0.0"
  port: 8099
  ui_host: "127.0.0.2"
  ui_port: 9091
  public_url: "https://mcp.example.test/"
  auth_token: "${TEST_AUTH_TOKEN}"
  secret_key_file: %q
  ca_bundle: %q
  default_max_chars: 7000
  http_timeout_seconds: 12.5
  require_user_header: false
  default_user: " IL@Example.COM "
  default_role: "Admin"
database:
  dsn: "postgres://user:pass@db.example.test/mcp"
  host: "db.example.test"
  port: 6543
  name: "mcp_db"
  user: "mcp"
  password: "${TEST_DB_PASSWORD}"
  sslmode: " "
  sslrootcert: %q
oidc:
  issuer: "https://auth.example.test///"
  client_id: "mcp-client"
  client_secret_file: %q
  scopes: "openid, email profile"
  groups_claim: "roles"
  allowed_groups: ["Admins", "Users"]
  admin_groups: "Admins, Ops"
  auth_method: " CLIENT_SECRET_POST "
  session_ttl_seconds: 120
users:
  IL@Example.COM:
    linkding:
      token: "il-secret-token"
    broken: "not-a-map"
services:
  linkding:
    base_url: "http://linkding.local"
  invalid: "nope"
`, secretKeyPath, caPath, rootCertPath, clientSecretPath))

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	server := cfg.Server
	if server.Host != "0.0.0.0" || server.Port != 8099 {
		t.Fatalf("host/port = %q/%d", server.Host, server.Port)
	}
	if server.EffectiveUIHost() != "127.0.0.2" {
		t.Fatalf("effective_ui_host = %q", server.EffectiveUIHost())
	}
	if server.UIPort == nil || *server.UIPort != 9091 {
		t.Fatalf("ui_port = %v", server.UIPort)
	}
	if server.PublicURL == nil || *server.PublicURL != "https://mcp.example.test" {
		t.Fatalf("public_url = %v", server.PublicURL)
	}
	if server.AuthToken == nil || *server.AuthToken != "expanded-auth-token" {
		t.Fatalf("auth_token = %v", server.AuthToken)
	}
	if server.SecretKey == nil || *server.SecretKey != "file-secret-key-value" {
		t.Fatalf("secret_key = %v", server.SecretKey)
	}
	if server.CABundle == nil || *server.CABundle != caPath {
		t.Fatalf("ca_bundle = %v", server.CABundle)
	}
	if server.DefaultMaxChars != 7000 || server.HTTPTimeoutSeconds != 12.5 {
		t.Fatalf("limits = %d/%v", server.DefaultMaxChars, server.HTTPTimeoutSeconds)
	}
	if server.RequireUserHeader {
		t.Fatal("require_user_header should be false")
	}
	if server.DefaultUser == nil || *server.DefaultUser != "il@example.com" || server.DefaultRole != "admin" {
		t.Fatalf("default identity = %v/%q", server.DefaultUser, server.DefaultRole)
	}

	db := cfg.Database
	if db.DSN == nil || *db.DSN != "postgres://user:pass@db.example.test/mcp" {
		t.Fatalf("dsn = %v", db.DSN)
	}
	if db.Host == nil || *db.Host != "db.example.test" || db.Port != 6543 {
		t.Fatalf("database listener = %v/%d", db.Host, db.Port)
	}
	if db.Name == nil || *db.Name != "mcp_db" || db.User == nil || *db.User != "mcp" {
		t.Fatalf("database identity = %v/%v", db.Name, db.User)
	}
	if db.Password == nil || *db.Password != "expanded-db-password" {
		t.Fatalf("database password = %v", db.Password)
	}
	if db.SSLMode != "verify-full" {
		t.Fatalf("blank sslmode should default, got %q", db.SSLMode)
	}
	if db.SSLRootCert == nil || *db.SSLRootCert != rootCertPath {
		t.Fatalf("sslrootcert = %v", db.SSLRootCert)
	}
	if !db.IsConfigured() {
		t.Fatal("database with dsn should be configured")
	}

	oidc := cfg.Oidc
	if oidc.Issuer == nil || *oidc.Issuer != "https://auth.example.test" {
		t.Fatalf("issuer = %v", oidc.Issuer)
	}
	if oidc.ClientID == nil || *oidc.ClientID != "mcp-client" {
		t.Fatalf("client_id = %v", oidc.ClientID)
	}
	if oidc.ClientSecret == nil || *oidc.ClientSecret != "oidc-file-secret" {
		t.Fatalf("client_secret = %v", oidc.ClientSecret)
	}
	if strings.Join(oidc.Scopes, ",") != "openid,email,profile" {
		t.Fatalf("scopes = %v", oidc.Scopes)
	}
	if oidc.GroupsClaim != "roles" {
		t.Fatalf("groups_claim = %q", oidc.GroupsClaim)
	}
	if strings.Join(oidc.AllowedGroups, ",") != "admins,users" {
		t.Fatalf("allowed_groups = %v", oidc.AllowedGroups)
	}
	if strings.Join(oidc.AdminGroups, ",") != "admins,ops" {
		t.Fatalf("admin_groups = %v", oidc.AdminGroups)
	}
	if oidc.AuthMethod != "client_secret_post" {
		t.Fatalf("auth_method = %q", oidc.AuthMethod)
	}
	if oidc.SessionTTLSeconds != 300 {
		t.Fatalf("session_ttl_seconds should be clamped to 300, got %d", oidc.SessionTTLSeconds)
	}
	if !oidc.IsConfigured() {
		t.Fatal("oidc with issuer/client should be configured")
	}

	if got := cfg.UserServiceCfg("IL@Example.COM", "linkding"); got["token"] != "il-secret-token" {
		t.Fatalf("user service config = %v", got)
	}
	if got := cfg.UserServiceCfg("il@example.com", "linkding"); got["token"] != "il-secret-token" {
		t.Fatalf("normalized user lookup = %v", got)
	}
	if got := cfg.UserServiceCfg("family@example.internal", "linkding"); got != nil {
		t.Fatalf("another user must not fall back: %v", got)
	}
	if got := cfg.UserServiceCfg("", "linkding"); got != nil {
		t.Fatalf("empty user = %v", got)
	}
	if got := cfg.UserServiceCfg("il@example.com", "broken"); got != nil {
		t.Fatalf("non-map service entry should be absent: %v", got)
	}

	if cfg.ServiceCfg("linkding")["base_url"] != "http://linkding.local" {
		t.Fatalf("service config = %v", cfg.ServiceCfg("linkding"))
	}
	if got := cfg.ServiceCfg("missing"); got == nil || len(got) != 0 {
		t.Fatalf("missing service should be an empty map, got %#v", got)
	}
	if _, ok := cfg.Services["invalid"]; ok {
		t.Fatal("non-map services entry should be filtered out")
	}

	// User credential checks use a static-only copy because a configured
	// PostgreSQL store intentionally satisfies every service.
	staticCfg := *cfg
	staticCfg.Database = DefaultDatabaseConfig()
	if !staticCfg.HasAnyUserFor("linkding", "token") {
		t.Fatal("expected a user with a linkding token")
	}
	if staticCfg.HasAnyUserFor("linkding", "missing_secret") {
		t.Fatal("required secret is absent")
	}
	if !staticCfg.HasAnyUserFor("linkding") {
		t.Fatal("a user with the service should satisfy an empty secret list")
	}
	if staticCfg.HasAnyUserFor("outline", "token") {
		t.Fatal("no user has outline credentials")
	}
	if !cfg.HasDynamicStore() {
		t.Fatal("configured database should enable the dynamic store")
	}
}

func TestLoadConfigEnvironmentFallbacksInFile(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("ILNMORS_MCP_HOST", "10.0.0.9")
	t.Setenv("ILNMORS_MCP_PORT", "7777")
	t.Setenv("ILNMORS_MCP_UI_PORT", "7778")
	t.Setenv("ILNMORS_MCP_PUBLIC_URL", "https://env.example.test/")
	t.Setenv("ILNMORS_MCP_DEFAULT_USER", "ENV@Example.COM")
	t.Setenv("ILNMORS_MCP_DEFAULT_ROLE", " Ops ")
	t.Setenv("SSL_CERT_FILE", "/etc/ssl/env-root.crt")
	t.Setenv("ILNMORS_MCP_DB_DSN", "postgres://env/db")
	t.Setenv("ILNMORS_MCP_POSTGRES_PASSWORD", "env-db-password")
	t.Setenv("ILNMORS_MCP_OIDC_GROUPS_CLAIM", "memberOf")
	t.Setenv("ILNMORS_MCP_OIDC_ALLOWED_GROUPS", "Admins, Users")
	t.Setenv("ILNMORS_MCP_OIDC_ADMIN_GROUPS", "")
	t.Setenv("ILNMORS_MCP_OIDC_CLIENT_SECRET", "env-oidc-secret")

	path := writeConfig(t, `
server: {}
database: {}
oidc:
  issuer: "https://auth.example.test/"
  client_id: "env-client"
  allowed_groups: ["ignored"]
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	server := cfg.Server
	if server.Host != "10.0.0.9" || server.Port != 7777 {
		t.Fatalf("env listener fallback = %q/%d", server.Host, server.Port)
	}
	if server.UIPort == nil || *server.UIPort != 7778 {
		t.Fatalf("env ui_port = %v", server.UIPort)
	}
	if server.PublicURL == nil || *server.PublicURL != "https://env.example.test" {
		t.Fatalf("env public_url = %v", server.PublicURL)
	}
	if server.DefaultUser == nil || *server.DefaultUser != "env@example.com" {
		t.Fatalf("env default_user = %v", server.DefaultUser)
	}
	if server.DefaultRole != "ops" {
		t.Fatalf("env default_role = %q", server.DefaultRole)
	}
	if server.CABundle == nil || *server.CABundle != "/etc/ssl/env-root.crt" {
		t.Fatalf("env ca_bundle = %v", server.CABundle)
	}
	if cfg.Database.DSN == nil || *cfg.Database.DSN != "postgres://env/db" {
		t.Fatalf("env dsn = %v", cfg.Database.DSN)
	}
	if cfg.Database.Password == nil || *cfg.Database.Password != "env-db-password" {
		t.Fatalf("env database password = %v", cfg.Database.Password)
	}
	if cfg.Database.SSLRootCert == nil || *cfg.Database.SSLRootCert != "/etc/ssl/env-root.crt" {
		t.Fatalf("sslrootcert should fall back to ca_bundle: %v", cfg.Database.SSLRootCert)
	}
	if cfg.Oidc.GroupsClaim != "memberOf" {
		t.Fatalf("env groups_claim = %q", cfg.Oidc.GroupsClaim)
	}
	if strings.Join(cfg.Oidc.AllowedGroups, ",") != "admins,users" {
		t.Fatalf("env allowed_groups = %v", cfg.Oidc.AllowedGroups)
	}
	if strings.Join(cfg.Oidc.AdminGroups, ",") != "admins" {
		t.Fatalf("empty env admin groups should keep the default: %v", cfg.Oidc.AdminGroups)
	}
	if cfg.Oidc.ClientSecret == nil || *cfg.Oidc.ClientSecret != "env-oidc-secret" {
		t.Fatalf("env oidc client secret = %v", cfg.Oidc.ClientSecret)
	}
}

func TestParseOptionalPort(t *testing.T) {
	clearConfigEnv(t)
	env := "ILNMORS_MCP_UI_PORT"

	if got, err := parseOptionalPort(nil, env); err != nil || got != nil {
		t.Fatalf("unset env = %v, %v", got, err)
	}
	t.Setenv(env, "")
	if got, err := parseOptionalPort(nil, env); err != nil || got != nil {
		t.Fatalf("blank env = %v, %v", got, err)
	}
	t.Setenv(env, "8091")
	if got, err := parseOptionalPort(nil, env); err != nil || got == nil || *got != 8091 {
		t.Fatalf("env port = %v, %v", got, err)
	}
	if got, err := parseOptionalPort(9090, env); err != nil || got == nil || *got != 9090 {
		t.Fatalf("explicit port should win = %v, %v", got, err)
	}
	if got, err := parseOptionalPort("1", env); err != nil || got == nil || *got != 1 {
		t.Fatalf("minimum port = %v, %v", got, err)
	}
	if got, err := parseOptionalPort(65535, env); err != nil || got == nil || *got != 65535 {
		t.Fatalf("maximum port = %v, %v", got, err)
	}

	for _, raw := range []any{0, 65536, -1} {
		if _, err := parseOptionalPort(raw, env); err == nil {
			t.Fatalf("port %v should be rejected", raw)
		}
	}
	for _, raw := range []any{"abc", "1.5"} {
		if _, err := parseOptionalPort(raw, env); err == nil {
			t.Fatalf("port %q should be rejected", raw)
		}
	}
}

func TestLoadConfigInvalidUIPortEnvironment(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("ILNMORS_MCP_UI_PORT", "70000")
	if _, err := LoadConfig(filepath.Join(t.TempDir(), "absent.yaml")); err == nil {
		t.Fatal("expected an invalid ui_port error")
	}
}

func TestLoadConfigInvalidOidcAuthMethod(t *testing.T) {
	clearConfigEnv(t)
	path := writeConfig(t, `
oidc:
  auth_method: "private_key_jwt"
`)
	_, err := LoadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "Unsupported oidc.auth_method") {
		t.Fatalf("expected unsupported auth method error, got %v", err)
	}
}

func TestLoadConfigRequireUserHeaderTruthiness(t *testing.T) {
	clearConfigEnv(t)
	cases := []struct {
		name     string
		yaml     string
		expected bool
	}{
		{"default", "", true},
		{"false", "server:\n  require_user_header: false\n", false},
		{"zero", "server:\n  require_user_header: 0\n", false},
		{"true", "server:\n  require_user_header: true\n", true},
		// Python bool("false") is True; preserve that quirk.
		{"string false", "server:\n  require_user_header: \"false\"\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, tc.yaml)
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatalf("LoadConfig: %v", err)
			}
			if cfg.Server.RequireUserHeader != tc.expected {
				t.Fatalf("require_user_header = %v, want %v", cfg.Server.RequireUserHeader, tc.expected)
			}
		})
	}
}

func TestLoadConfigRejectsNonMappingSections(t *testing.T) {
	clearConfigEnv(t)
	for _, content := range []string{
		"server: \"not-a-map\"\n",
		"users: \"not-a-map\"\n",
		"services: [1, 2]\n",
		"oidc: 5\n",
		"- a\n- b\n",
	} {
		if _, err := LoadConfig(writeConfig(t, content)); err == nil {
			t.Fatalf("expected error for %q", content)
		}
	}
}

func TestLoadConfigInvalidYAML(t *testing.T) {
	clearConfigEnv(t)
	if _, err := LoadConfig(writeConfig(t, "server: [\n")); err == nil {
		t.Fatal("expected a YAML parse error")
	}
}

func TestConfigDefaultsAndHelpers(t *testing.T) {
	server := DefaultServerConfig()
	if server.EffectiveUIHost() != "127.0.0.1" {
		t.Fatalf("default effective host = %q", server.EffectiveUIHost())
	}
	empty := ""
	custom := "0.0.0.0"
	server.UIHost = &empty
	if server.EffectiveUIHost() != "127.0.0.1" {
		t.Fatalf("empty ui_host should fall back: %q", server.EffectiveUIHost())
	}
	server.UIHost = &custom
	if server.EffectiveUIHost() != custom {
		t.Fatalf("explicit ui_host = %q", server.EffectiveUIHost())
	}

	db := DefaultDatabaseConfig()
	if db.IsConfigured() {
		t.Fatal("default database should not be configured")
	}
	host, name, user := "db", "mcp", "mcp"
	db.Host, db.Name, db.User = &host, &name, &user
	if !db.IsConfigured() {
		t.Fatal("host/name/user should configure the database")
	}

	oidc := DefaultOidcConfig()
	if oidc.IsConfigured() {
		t.Fatal("default oidc should not be configured")
	}
	issuer, clientID, clientSecret := "https://auth", "client", "secret"
	oidc.Issuer, oidc.ClientID, oidc.ClientSecret = &issuer, &clientID, &clientSecret
	if !oidc.IsConfigured() {
		t.Fatal("complete oidc settings should be configured")
	}
}

func TestDynamicStoreAndUserIsolation(t *testing.T) {
	cfg := DefaultAppConfig()
	if cfg.HasDynamicStore() {
		t.Fatal("default config should not have a dynamic store")
	}
	if cfg.HasAnyUserFor("linkding", "token") {
		t.Fatal("no users should mean no static credentials")
	}

	static := cfg.WithStore(fakeStore{dynamic: false})
	if static.HasDynamicStore() {
		t.Fatal("non-dynamic store alone should not count")
	}
	cfg.Users = map[string]map[string]map[string]any{
		"il@example.internal": {
			"linkding": {"token": "il-token"},
			"outline":  {"token_file": "/nonexistent/secret"},
		},
	}
	if !cfg.HasAnyUserFor("linkding", "token") {
		t.Fatal("static token should be found")
	}
	if cfg.HasAnyUserFor("outline", "token") {
		t.Fatal("unreadable secret file should not satisfy HasAnyUserFor")
	}

	original := cfg.WithStore(fakeStore{dynamic: false})
	dynamic := original.WithStore(fakeStore{dynamic: true})
	if !dynamic.HasDynamicStore() {
		t.Fatal("dynamic store should be detected")
	}
	if original.HasDynamicStore() {
		t.Fatal("WithStore must not mutate the original config")
	}
	if !dynamic.HasAnyUserFor("anything") {
		t.Fatal("dynamic store should satisfy any service")
	}

	// A configured database enables the dynamic store even without a store.
	dsn := "postgres://db"
	cfg.Database.DSN = &dsn
	if !cfg.HasDynamicStore() {
		t.Fatal("configured database should enable the dynamic store")
	}
}
