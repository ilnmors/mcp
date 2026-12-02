// Package config loads ilnmors-mcp configuration and resolves secrets.
//
// It mirrors src/ilnmors_mcp/config.py: YAML configuration, ${ENV_VAR}
// expansion, <key>_file secret files, ILNMORS_MCP_* environment fallbacks, and
// the per-user credential accessors used by the service adapters.
package config

import (
	"fmt"
	"math"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

const (
	defaultHost            = "127.0.0.1"
	defaultPort            = 8090
	defaultMaxChars        = 6000
	defaultHTTPTimeout     = 15.0
	defaultDatabasePort    = 5432
	defaultDatabaseSSLMode = "verify-full"
	defaultSessionTTL      = 28800
	minSessionTTL          = 300
)

var envPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// CredentialStore is the part of the dynamic credential store that AppConfig
// needs. Implementations backed by PostgreSQL report IsDynamic() == true.
type CredentialStore interface {
	IsDynamic() bool
}

// ServerConfig describes the MCP listener and shared server secrets.
type ServerConfig struct {
	Host               string
	Port               int
	UIHost             *string
	UIPort             *int
	PublicURL          *string
	AuthToken          *string
	SecretKey          *string
	CABundle           *string
	DefaultMaxChars    int
	HTTPTimeoutSeconds float64
	RequireUserHeader  bool
	DefaultUser        *string
	DefaultRole        string
}

// EffectiveUIHost returns the UI listener host, falling back to the MCP host.
func (c ServerConfig) EffectiveUIHost() string {
	if c.UIHost != nil && *c.UIHost != "" {
		return *c.UIHost
	}
	return c.Host
}

// DefaultServerConfig returns the same defaults as the Python dataclass.
func DefaultServerConfig() ServerConfig {
	return ServerConfig{
		Host:               defaultHost,
		Port:               defaultPort,
		DefaultMaxChars:    defaultMaxChars,
		HTTPTimeoutSeconds: defaultHTTPTimeout,
		RequireUserHeader:  true,
		DefaultRole:        "user",
	}
}

// DatabaseConfig describes the optional PostgreSQL credential store.
type DatabaseConfig struct {
	DSN         *string
	Host        *string
	Port        int
	Name        *string
	User        *string
	Password    *string
	SSLMode     string
	SSLRootCert *string
}

// IsConfigured reports whether the database has enough settings to connect.
func (c DatabaseConfig) IsConfigured() bool {
	if c.DSN != nil && *c.DSN != "" {
		return true
	}
	return nonEmpty(c.Host) && nonEmpty(c.Name) && nonEmpty(c.User)
}

// DefaultDatabaseConfig returns the same defaults as the Python dataclass.
func DefaultDatabaseConfig() DatabaseConfig {
	return DatabaseConfig{Port: defaultDatabasePort, SSLMode: defaultDatabaseSSLMode}
}

// OidcConfig describes the OIDC login used by the self-service key UI.
type OidcConfig struct {
	Issuer            *string
	ClientID          *string
	ClientSecret      *string
	Scopes            []string
	GroupsClaim       string
	AllowedGroups     []string
	AdminGroups       []string
	AuthMethod        string
	SessionTTLSeconds int
}

// IsConfigured reports whether OIDC login has an issuer and client credentials.
func (c OidcConfig) IsConfigured() bool {
	return nonEmpty(c.Issuer) && nonEmpty(c.ClientID) && nonEmpty(c.ClientSecret)
}

// DefaultOidcConfig returns the same defaults as the Python dataclass.
func DefaultOidcConfig() OidcConfig {
	return OidcConfig{
		Scopes:            []string{"openid", "email", "profile", "groups"},
		GroupsClaim:       "groups",
		AdminGroups:       []string{"admins"},
		AuthMethod:        "client_secret_basic",
		SessionTTLSeconds: defaultSessionTTL,
	}
}

// AppConfig is the fully resolved runtime configuration.
type AppConfig struct {
	Server          ServerConfig
	Database        DatabaseConfig
	Oidc            OidcConfig
	Users           map[string]map[string]map[string]any
	Services        map[string]map[string]any
	CredentialStore CredentialStore
}

// DefaultAppConfig returns an AppConfig with the Python dataclass defaults.
func DefaultAppConfig() *AppConfig {
	return &AppConfig{
		Server:   DefaultServerConfig(),
		Database: DefaultDatabaseConfig(),
		Oidc:     DefaultOidcConfig(),
		Users:    map[string]map[string]map[string]any{},
		Services: map[string]map[string]any{},
	}
}

// WithStore returns a copy of the configuration bound to a credential store.
func (c *AppConfig) WithStore(store CredentialStore) *AppConfig {
	clone := *c
	clone.CredentialStore = store
	return &clone
}

// HasDynamicStore reports whether credentials can be resolved from a dynamic
// store (the encrypted database or an explicitly attached store).
func (c *AppConfig) HasDynamicStore() bool {
	return (c.CredentialStore != nil && c.CredentialStore.IsDynamic()) || c.Database.IsConfigured()
}

// ServiceCfg returns a service's static configuration, or an empty map.
func (c *AppConfig) ServiceCfg(name string) map[string]any {
	if val, ok := c.Services[name]; ok && val != nil {
		return val
	}
	return map[string]any{}
}

// UserServiceCfg returns static per-user credentials for email and service.
// It never falls back to another user.
func (c *AppConfig) UserServiceCfg(email string, service string) map[string]any {
	email = NormalizeEmail(email)
	if email == "" {
		return nil
	}
	userEntry, ok := c.Users[email]
	if !ok {
		return nil
	}
	svcEntry, ok := userEntry[service]
	if !ok {
		return nil
	}
	return svcEntry
}

// HasAnyUserFor reports whether any static user has every required secret for
// service, or whether a dynamic store makes that unnecessary.
func (c *AppConfig) HasAnyUserFor(service string, requiredSecrets ...string) bool {
	if c.HasDynamicStore() {
		return true
	}
	for _, entry := range c.Users {
		svc, ok := entry[service]
		if !ok || svc == nil {
			continue
		}
		allPresent := true
		for _, required := range requiredSecrets {
			if ResolveSecret(svc, required) == nil {
				allPresent = false
				break
			}
		}
		if allPresent {
			return true
		}
	}
	return false
}

// NormalizeEmail lowercases and trims an email address for map lookup.
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func nonEmpty(value *string) bool {
	return value != nil && *value != ""
}

// ResolveSecretValue trims raw, expands ${ENV_VAR} references, and returns nil
// when the result is empty. Missing environment variables expand to "".
func ResolveSecretValue(raw any) *string {
	if raw == nil {
		return nil
	}
	text := strings.TrimSpace(pyString(raw))
	if text == "" {
		return nil
	}
	expanded := envPattern.ReplaceAllStringFunc(text, func(match string) string {
		name := envPattern.FindStringSubmatch(match)[1]
		return os.Getenv(name)
	})
	expanded = strings.TrimSpace(expanded)
	if expanded == "" {
		return nil
	}
	return &expanded
}

// ResolveSecret resolves <key>_file first, then <key> (supporting ${ENV_VAR}).
// A secret file is read and trimmed; unreadable or empty files fall through.
func ResolveSecret(mapping map[string]any, key string) *string {
	if len(mapping) == 0 {
		return nil
	}
	if path := ResolveSecretValue(mapping[key+"_file"]); path != nil {
		if info, err := os.Stat(*path); err == nil && info.Mode().IsRegular() {
			if data, err := os.ReadFile(*path); err == nil {
				if value := strings.TrimSpace(string(data)); value != "" {
					return &value
				}
			}
		}
	}
	return ResolveSecretValue(mapping[key])
}

// LoadConfig loads YAML from path, or from ILNMORS_MCP_CONFIG/config.yaml when
// path is empty. A missing file falls back to ILNMORS_MCP_* environment values.
func LoadConfig(path string) (*AppConfig, error) {
	cfgPath := path
	if cfgPath == "" {
		if env, ok := os.LookupEnv("ILNMORS_MCP_CONFIG"); ok {
			cfgPath = env
		} else {
			cfgPath = "config.yaml"
		}
	}
	info, err := os.Stat(cfgPath)
	if err != nil || !info.Mode().IsRegular() {
		return loadFromEnv()
	}
	return loadFromFile(cfgPath)
}

func loadFromEnv() (*AppConfig, error) {
	port, err := intEnv("ILNMORS_MCP_PORT", defaultPort)
	if err != nil {
		return nil, err
	}
	uiPort, err := parseOptionalPort(nil, "ILNMORS_MCP_UI_PORT")
	if err != nil {
		return nil, err
	}
	requireHeader := true
	if raw, ok := os.LookupEnv("ILNMORS_MCP_REQUIRE_USER_HEADER"); ok {
		switch strings.ToLower(raw) {
		case "0", "false", "no":
			requireHeader = false
		}
	}
	defaultUser := ResolveSecretValue(os.Getenv("ILNMORS_MCP_DEFAULT_USER"))
	role := strings.TrimSpace(os.Getenv("ILNMORS_MCP_DEFAULT_ROLE"))
	if role == "" {
		role = "user"
	}
	cfg := DefaultAppConfig()
	host := defaultHost
	if env, ok := os.LookupEnv("ILNMORS_MCP_HOST"); ok {
		host = env
	}
	cfg.Server = ServerConfig{
		Host:               host,
		Port:               port,
		UIHost:             ResolveSecretValue(os.Getenv("ILNMORS_MCP_UI_HOST")),
		UIPort:             uiPort,
		PublicURL:          ResolveSecretValue(os.Getenv("ILNMORS_MCP_PUBLIC_URL")),
		AuthToken:          ResolveSecretValue(os.Getenv("ILNMORS_MCP_AUTH_TOKEN")),
		SecretKey:          ResolveSecretValue(os.Getenv("ILNMORS_MCP_SECRET_KEY")),
		CABundle:           ResolveSecretValue(os.Getenv("SSL_CERT_FILE")),
		DefaultMaxChars:    defaultMaxChars,
		HTTPTimeoutSeconds: defaultHTTPTimeout,
		RequireUserHeader:  requireHeader,
		DefaultUser:        lowerOptional(defaultUser),
		DefaultRole:        strings.ToLower(role),
	}
	return cfg, nil
}

func loadFromFile(path string) (*AppConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}
	raw := map[string]any{}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("config: parse %s: %w", path, err)
	}
	if raw == nil {
		raw = map[string]any{}
	}

	srv, err := configSection(raw["server"], "server")
	if err != nil {
		return nil, err
	}
	caBundle := ResolveSecretValue(srv["ca_bundle"])
	if caBundle == nil {
		caBundle = ResolveSecretValue(os.Getenv("SSL_CERT_FILE"))
	}
	defaultUser := ResolveSecretValue(srv["default_user"])
	if defaultUser == nil {
		defaultUser = ResolveSecretValue(os.Getenv("ILNMORS_MCP_DEFAULT_USER"))
	}
	defaultRole := ResolveSecretValue(srv["default_role"])
	if defaultRole == nil {
		defaultRole = ResolveSecretValue(os.Getenv("ILNMORS_MCP_DEFAULT_ROLE"))
	}
	publicURL := ResolveSecretValue(srv["public_url"])
	if publicURL == nil {
		publicURL = ResolveSecretValue(os.Getenv("ILNMORS_MCP_PUBLIC_URL"))
	}
	if publicURL != nil {
		trimmed := strings.TrimRight(*publicURL, "/")
		publicURL = &trimmed
	}

	host := defaultHost
	if value, ok := srv["host"]; ok && value != nil {
		host = pyString(value)
	} else if env, ok := os.LookupEnv("ILNMORS_MCP_HOST"); ok {
		host = env
	}
	port, err := intField(srv, "port", "ILNMORS_MCP_PORT", defaultPort)
	if err != nil {
		return nil, err
	}
	uiHost := ResolveSecretValue(srv["ui_host"])
	if uiHost == nil {
		uiHost = ResolveSecretValue(os.Getenv("ILNMORS_MCP_UI_HOST"))
	}
	uiPort, err := parseOptionalPort(srv["ui_port"], "ILNMORS_MCP_UI_PORT")
	if err != nil {
		return nil, err
	}
	maxChars, err := intFieldValue(srv["default_max_chars"], "server.default_max_chars", defaultMaxChars)
	if err != nil {
		return nil, err
	}
	timeout, err := floatFieldValue(srv["http_timeout_seconds"], "server.http_timeout_seconds", defaultHTTPTimeout)
	if err != nil {
		return nil, err
	}
	requireHeader := true
	if value, ok := srv["require_user_header"]; ok {
		requireHeader = pythonTruthy(value)
	}

	defaultRoleValue := "user"
	if defaultRole != nil {
		defaultRoleValue = *defaultRole
	}

	server := ServerConfig{
		Host:               host,
		Port:               port,
		UIHost:             uiHost,
		UIPort:             uiPort,
		PublicURL:          publicURL,
		AuthToken:          firstSecret(ResolveSecret(srv, "auth_token"), ResolveSecretValue(os.Getenv("ILNMORS_MCP_AUTH_TOKEN"))),
		SecretKey:          firstSecret(ResolveSecret(srv, "secret_key"), ResolveSecretValue(os.Getenv("ILNMORS_MCP_SECRET_KEY"))),
		CABundle:           caBundle,
		DefaultMaxChars:    maxChars,
		HTTPTimeoutSeconds: timeout,
		RequireUserHeader:  requireHeader,
		DefaultUser:        lowerOptional(defaultUser),
		DefaultRole:        strings.ToLower(defaultRoleValue),
	}

	dbRaw, err := configSection(raw["database"], "database")
	if err != nil {
		return nil, err
	}
	dbPort, err := intFieldValue(dbRaw["port"], "database.port", defaultDatabasePort)
	if err != nil {
		return nil, err
	}
	sslMode := defaultDatabaseSSLMode
	if value, ok := dbRaw["sslmode"]; ok {
		if text := strings.TrimSpace(pyString(value)); text != "" {
			sslMode = text
		}
	}
	sslRootCert := ResolveSecretValue(dbRaw["sslrootcert"])
	if sslRootCert == nil {
		sslRootCert = caBundle
	}
	password := firstSecret(ResolveSecret(dbRaw, "password"), ResolveSecretValue(os.Getenv("ILNMORS_MCP_POSTGRES_PASSWORD")))
	database := DatabaseConfig{
		DSN:         firstSecret(ResolveSecret(dbRaw, "dsn"), ResolveSecretValue(os.Getenv("ILNMORS_MCP_DB_DSN"))),
		Host:        ResolveSecretValue(dbRaw["host"]),
		Port:        dbPort,
		Name:        ResolveSecretValue(dbRaw["name"]),
		User:        ResolveSecretValue(dbRaw["user"]),
		Password:    password,
		SSLMode:     sslMode,
		SSLRootCert: sslRootCert,
	}

	oidcRaw, err := configSection(raw["oidc"], "oidc")
	if err != nil {
		return nil, err
	}
	issuer := ResolveSecretValue(oidcRaw["issuer"])
	if issuer != nil {
		trimmed := strings.TrimRight(*issuer, "/")
		issuer = &trimmed
	}
	authMethod := "client_secret_basic"
	if value, ok := oidcRaw["auth_method"]; ok {
		authMethod = strings.ToLower(strings.TrimSpace(pyString(value)))
	}
	if authMethod != "client_secret_basic" && authMethod != "client_secret_post" {
		return nil, fmt.Errorf("Unsupported oidc.auth_method: %q", authMethod)
	}
	groupsClaim := ResolveSecretValue(os.Getenv("ILNMORS_MCP_OIDC_GROUPS_CLAIM"))
	if groupsClaim == nil {
		groupsClaim = ResolveSecretValue(oidcRaw["groups_claim"])
	}
	if groupsClaim == nil {
		fallback := "groups"
		groupsClaim = &fallback
	}
	allowedRaw := any(nil)
	if env, ok := os.LookupEnv("ILNMORS_MCP_OIDC_ALLOWED_GROUPS"); ok {
		allowedRaw = env
	} else {
		allowedRaw = oidcRaw["allowed_groups"]
	}
	adminRaw := any(nil)
	if env, ok := os.LookupEnv("ILNMORS_MCP_OIDC_ADMIN_GROUPS"); ok {
		adminRaw = env
	} else {
		adminRaw = oidcRaw["admin_groups"]
	}
	ttl, err := intFieldValue(oidcRaw["session_ttl_seconds"], "oidc.session_ttl_seconds", defaultSessionTTL)
	if err != nil {
		return nil, err
	}
	if ttl < minSessionTTL {
		ttl = minSessionTTL
	}
	oidc := OidcConfig{
		Issuer:            issuer,
		ClientID:          ResolveSecretValue(oidcRaw["client_id"]),
		ClientSecret:      firstSecret(ResolveSecret(oidcRaw, "client_secret"), ResolveSecretValue(os.Getenv("ILNMORS_MCP_OIDC_CLIENT_SECRET"))),
		Scopes:            parseStringTuple(oidcRaw["scopes"], []string{"openid", "email", "profile", "groups"}),
		GroupsClaim:       *groupsClaim,
		AllowedGroups:     lowerAll(parseStringTuple(allowedRaw, nil)),
		AdminGroups:       lowerAll(parseStringTuple(adminRaw, []string{"admins"})),
		AuthMethod:        authMethod,
		SessionTTLSeconds: ttl,
	}

	users := map[string]map[string]map[string]any{}
	if usersRaw, err := configSection(raw["users"], "users"); err != nil {
		return nil, err
	} else {
		for email, userValue := range usersRaw {
			userCfg, ok := asStringMap(userValue)
			if !ok {
				continue
			}
			services := map[string]map[string]any{}
			for service, serviceValue := range userCfg {
				if svcCfg, ok := asStringMap(serviceValue); ok {
					services[service] = svcCfg
				}
			}
			users[NormalizeEmail(email)] = services
		}
	}

	services := map[string]map[string]any{}
	if servicesRaw, err := configSection(raw["services"], "services"); err != nil {
		return nil, err
	} else {
		for name, value := range servicesRaw {
			if cfg, ok := asStringMap(value); ok {
				services[name] = cfg
			}
		}
	}

	return &AppConfig{
		Server:   server,
		Database: database,
		Oidc:     oidc,
		Users:    users,
		Services: services,
	}, nil
}

// parseOptionalPort mirrors the Python helper: a value present in YAML wins
// over ILNMORS_MCP_UI_PORT, and empty values mean "not configured".
func parseOptionalPort(raw any, envVar string) (*int, error) {
	value := raw
	if value == nil {
		env, ok := os.LookupEnv(envVar)
		if !ok {
			return nil, nil
		}
		value = env
	}
	text := strings.TrimSpace(pyString(value))
	if text == "" {
		return nil, nil
	}
	port, err := strconv.Atoi(text)
	if err != nil {
		return nil, fmt.Errorf("Port must be an integer, got %q", text)
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("Port must be between 1 and 65535, got %d", port)
	}
	return &port, nil
}

func parseStringTuple(raw any, fallback []string) []string {
	if raw == nil {
		return cloneStrings(fallback)
	}
	switch value := raw.(type) {
	case string:
		items := splitGroupList(value)
		if len(items) == 0 {
			return cloneStrings(fallback)
		}
		return items
	case []any:
		items := make([]string, 0, len(value))
		for _, item := range value {
			text := strings.TrimSpace(pyString(item))
			if text != "" {
				items = append(items, text)
			}
		}
		if len(items) == 0 {
			return cloneStrings(fallback)
		}
		return items
	case []string:
		items := make([]string, 0, len(value))
		for _, item := range value {
			text := strings.TrimSpace(item)
			if text != "" {
				items = append(items, text)
			}
		}
		if len(items) == 0 {
			return cloneStrings(fallback)
		}
		return items
	default:
		return cloneStrings(fallback)
	}
}

func splitGroupList(value string) []string {
	items := strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || unicode.IsSpace(r)
	})
	result := make([]string, 0, len(items))
	for _, item := range items {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

func lowerAll(values []string) []string {
	result := make([]string, len(values))
	for i, value := range values {
		result[i] = strings.ToLower(value)
	}
	return result
}

func cloneStrings(values []string) []string {
	if len(values) == 0 {
		return []string{}
	}
	return append([]string(nil), values...)
}

func firstSecret(values ...*string) *string {
	for _, value := range values {
		if value != nil && *value != "" {
			return value
		}
	}
	return nil
}

func lowerOptional(value *string) *string {
	if value == nil {
		return nil
	}
	lower := strings.ToLower(*value)
	return &lower
}

func configSection(raw any, name string) (map[string]any, error) {
	if raw == nil || !pythonTruthy(raw) {
		return map[string]any{}, nil
	}
	section, ok := asStringMap(raw)
	if !ok {
		return nil, fmt.Errorf("config: %s must be a mapping", name)
	}
	return section, nil
}

func asStringMap(raw any) (map[string]any, bool) {
	if raw == nil {
		return nil, false
	}
	switch value := raw.(type) {
	case map[string]any:
		return value, true
	case map[any]any:
		result := make(map[string]any, len(value))
		for key, child := range value {
			text, ok := key.(string)
			if !ok {
				return nil, false
			}
			result[text] = child
		}
		return result, true
	}
	rv := reflect.ValueOf(raw)
	if rv.Kind() != reflect.Map || rv.Type().Key().Kind() != reflect.String {
		return nil, false
	}
	result := make(map[string]any, rv.Len())
	iter := rv.MapRange()
	for iter.Next() {
		result[iter.Key().String()] = iter.Value().Interface()
	}
	return result, true
}

func intField(section map[string]any, key, envVar string, defaultValue int) (int, error) {
	value, ok := section[key]
	if !ok || value == nil {
		if env, present := os.LookupEnv(envVar); present {
			parsed, err := parseIntAny(env)
			if err != nil {
				return 0, fmt.Errorf("config: %s: %w", envVar, err)
			}
			return parsed, nil
		}
		return defaultValue, nil
	}
	return intFieldValue(value, key, defaultValue)
}

func intFieldValue(value any, field string, defaultValue int) (int, error) {
	if value == nil {
		return defaultValue, nil
	}
	parsed, err := parseIntAny(value)
	if err != nil {
		return 0, fmt.Errorf("config: %s: %w", field, err)
	}
	return parsed, nil
}

func floatFieldValue(value any, field string, defaultValue float64) (float64, error) {
	if value == nil {
		return defaultValue, nil
	}
	switch typed := value.(type) {
	case float64:
		return typed, nil
	case float32:
		return float64(typed), nil
	case int:
		return float64(typed), nil
	case int64:
		return float64(typed), nil
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		if err != nil {
			return 0, fmt.Errorf("config: %s: invalid number %q", field, typed)
		}
		return parsed, nil
	case bool:
		if typed {
			return 1, nil
		}
		return 0, nil
	default:
		return 0, fmt.Errorf("config: %s: invalid number %q", field, pyString(value))
	}
}

func parseIntAny(raw any) (int, error) {
	switch value := raw.(type) {
	case int:
		return value, nil
	case int8:
		return int(value), nil
	case int16:
		return int(value), nil
	case int32:
		return int(value), nil
	case int64:
		return int(value), nil
	case uint:
		return int(value), nil
	case uint8:
		return int(value), nil
	case uint16:
		return int(value), nil
	case uint32:
		return int(value), nil
	case uint64:
		return int(value), nil
	case float32:
		return int(value), nil
	case float64:
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return 0, fmt.Errorf("invalid integer %q", pyString(value))
		}
		return int(value), nil
	case bool:
		if value {
			return 1, nil
		}
		return 0, nil
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			return 0, fmt.Errorf("invalid integer %q", value)
		}
		return parsed, nil
	default:
		return 0, fmt.Errorf("invalid integer %q", pyString(raw))
	}
}

func intEnv(name string, defaultValue int) (int, error) {
	env, ok := os.LookupEnv(name)
	if !ok {
		return defaultValue, nil
	}
	parsed, err := parseIntAny(env)
	if err != nil {
		return 0, fmt.Errorf("config: %s: %w", name, err)
	}
	return parsed, nil
}

// pythonTruthy reproduces Python bool(): null/0/""/empty containers are false,
// and any non-empty string (including "false") is true.
func pythonTruthy(raw any) bool {
	switch value := raw.(type) {
	case nil:
		return false
	case bool:
		return value
	case string:
		return value != ""
	}
	rv := reflect.ValueOf(raw)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int() != 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return rv.Uint() != 0
	case reflect.Float32, reflect.Float64:
		return rv.Float() != 0
	case reflect.Slice, reflect.Map, reflect.Array:
		return rv.Len() > 0
	}
	return true
}

// pyString approximates Python str() for YAML scalar values.
func pyString(raw any) string {
	switch value := raw.(type) {
	case nil:
		return "None"
	case string:
		return value
	case bool:
		if value {
			return "True"
		}
		return "False"
	case float64:
		return strconv.FormatFloat(value, 'g', -1, 64)
	default:
		return fmt.Sprint(value)
	}
}
