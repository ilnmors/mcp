// ilnmors-mcp serves internal MCP endpoints and a physically separate public UI.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ilnmors/ilnmors-mcp/internal/accesskeys"
	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/crypto"
	"github.com/ilnmors/ilnmors-mcp/internal/discovery"
	"github.com/ilnmors/ilnmors-mcp/internal/health"
	"github.com/ilnmors/ilnmors-mcp/internal/mcpproto"
	"github.com/ilnmors/ilnmors-mcp/internal/oidc"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
	"github.com/ilnmors/ilnmors-mcp/internal/services"
	"github.com/ilnmors/ilnmors-mcp/internal/store"
	"github.com/ilnmors/ilnmors-mcp/internal/transfers"
	"github.com/ilnmors/ilnmors-mcp/internal/ui"
	"github.com/ilnmors/ilnmors-mcp/internal/usage"
	"github.com/jackc/pgx/v5/pgxpool"
)

var domainRegistrars = map[string][]services.ServiceRegistrar{
	"pim":       {services.RegisterOxiCloud, services.RegisterKaneo},
	"knowledge": {services.RegisterOutline, services.RegisterBookstack, services.RegisterLinkding, services.RegisterImmich, services.RegisterReadur},
	"home":      {services.RegisterSure, services.RegisterTandoor, services.RegisterMastodon},
	"ops":       {services.RegisterForgejo, services.RegisterPrometheus, services.RegisterLoki},
}
var domains = []string{"pim", "knowledge", "home", "ops"}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("ilnmors-mcp", flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", "", "Path to config.yaml (overrides ILNMORS_MCP_CONFIG)")
	check := flags.Bool("check-config", false, "Validate configuration and print a secret-free summary, then exit")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	fail := func(err error) int { fmt.Fprintln(stderr, "Error:", err); return 1 }
	if flags.NArg() != 0 {
		return fail(errors.New("unexpected positional arguments"))
	}
	if *configPath != "" {
		info, err := os.Stat(*configPath)
		if err != nil || !info.Mode().IsRegular() {
			return fail(errors.New("config file not found or not a regular file"))
		}
	}
	cfg, err := config.LoadConfig(*configPath)
	if err != nil {
		return fail(err)
	}
	publicMCP, publicMCPErr := publicMCPEnabled()
	validation := errors.Join(validateConfig(cfg), publicMCPErr, validatePublicMCP(cfg, publicMCP))
	if *check {
		if err := json.NewEncoder(stdout).Encode(configSummary(cfg, validation, publicMCP)); err != nil {
			return fail(err)
		}
		if validation != nil {
			return fail(validation)
		}
		return 0
	}
	if validation != nil {
		return fail(validation)
	}
	var creds store.CredentialStore
	var keys accesskeys.AccessKeyStore
	if cfg.Database.IsConfigured() {
		ring, err := crypto.NewKeyRing(value(cfg.Server.SecretKey))
		if err != nil {
			return fail(err)
		}
		poolCfg, err := databasePoolConfig(cfg.Database)
		if err != nil {
			return fail(errors.New("invalid database configuration"))
		}
		pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
		if err != nil {
			return fail(errors.New("cannot create database pool"))
		}
		// Both stores share one pool; the entrypoint owns its one cleanup.
		defer pool.Close()
		pgCreds := store.NewPostgresCredentialStore(pool, ring)
		pgKeys := accesskeys.NewPostgresAccessKeyStore(pool)
		initCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err = pgCreds.Initialize(initCtx)
		if err == nil {
			err = pgKeys.Initialize(initCtx)
		}
		cancel()
		if err != nil {
			return fail(errors.New("cannot initialize PostgreSQL stores"))
		}
		creds, keys = pgCreds, pgKeys
	}
	client, err := services.NewHTTPClient(cfg, services.ClientOptions{NoRedirect: true})
	if err != nil {
		return fail(err)
	}
	defer client.CloseIdleConnections()
	compact := compactTools()
	mcp, public, err := buildHandlersWithPublicMCP(cfg, creds, keys, client, compact, publicMCP)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(stdout, "MCP listening on %s\n", address(cfg.Server.Host, cfg.Server.Port))
	if public != nil {
		fmt.Fprintf(stdout, "Web UI listening on %s\n", address(cfg.Server.EffectiveUIHost(), *cfg.Server.UIPort))
		if publicMCP {
			fmt.Fprintf(stdout, "Public MCP enabled on %s (/mcp/*, personal keys only)\n", address(cfg.Server.EffectiveUIHost(), *cfg.Server.UIPort))
		}
	}
	if err := serve(ctx, cfg, mcp, public); err != nil {
		return fail(err)
	}
	return 0
}

func value(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
func address(host string, port int) string { return net.JoinHostPort(host, strconv.Itoa(port)) }
func compactTools() bool {
	switch strings.ToLower(os.Getenv("ILNMORS_MCP_COMPACT_TOOLS")) {
	case "1", "true", "yes":
		return true
	}
	return false
}

func publicMCPEnabled() (bool, error) {
	raw := strings.TrimSpace(os.Getenv("ILNMORS_MCP_PUBLIC_MCP_ENABLED"))
	switch strings.ToLower(raw) {
	case "", "0", "false", "no":
		return false, nil
	case "1", "true", "yes":
		return true, nil
	default:
		return false, fmt.Errorf("ILNMORS_MCP_PUBLIC_MCP_ENABLED must be a boolean (true/false), got %q", raw)
	}
}

func validatePublicMCP(cfg *config.AppConfig, publicMCP bool) error {
	if !publicMCP {
		return nil
	}
	if cfg.Server.UIPort == nil {
		return errors.New("ILNMORS_MCP_PUBLIC_MCP_ENABLED requires server.ui_port")
	}
	return nil
}

func validateConfig(cfg *config.AppConfig) error {
	var errs []error
	if cfg.Server.Port < 1 || cfg.Server.Port > 65535 {
		errs = append(errs, errors.New("server.port must be between 1 and 65535"))
	}
	if cfg.Server.SecretKey != nil || cfg.Database.IsConfigured() || cfg.Server.UIPort != nil {
		if _, err := crypto.NewKeyRing(value(cfg.Server.SecretKey)); err != nil {
			errs = append(errs, err)
		}
	}
	if cfg.Server.UIPort != nil {
		if *cfg.Server.UIPort < 1 || *cfg.Server.UIPort > 65535 {
			errs = append(errs, errors.New("server.ui_port must be between 1 and 65535"))
		}
		if *cfg.Server.UIPort == cfg.Server.Port {
			errs = append(errs, errors.New("server.ui_port must differ from server.port"))
		}
		if !cfg.Database.IsConfigured() {
			errs = append(errs, errors.New("database is required when server.ui_port is enabled"))
		}
		if !cfg.Oidc.IsConfigured() {
			errs = append(errs, errors.New("oidc configuration is required when server.ui_port is enabled"))
		}
		u, err := url.Parse(value(cfg.Server.PublicURL))
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			errs = append(errs, errors.New("server.public_url must be an absolute http(s) URL when UI is enabled"))
		}
	}
	return errors.Join(errs...)
}

// configSummary never includes credentials, secret values or database DSNs.
func configSummary(cfg *config.AppConfig, validation error, publicMCP bool) map[string]any {
	endpoints := make(map[string][]string)
	for _, domain := range domains {
		cat := catalog.NewCatalog()
		for _, register := range domainRegistrars[domain] {
			cat = register(cat, cfg, nil, nil)
		}
		endpoints["/mcp/"+domain] = discovery.Services(cat)
	}
	mode := "static"
	if cfg.Database.IsConfigured() {
		mode = "postgresql"
	}
	authMode := "local-single-user"
	if cfg.Server.RequireUserHeader {
		authMode = "openwebui-headers"
	}
	var uiBind any
	if cfg.Server.UIPort != nil {
		uiBind = address(cfg.Server.EffectiveUIHost(), *cfg.Server.UIPort)
	}
	warnings := []string{}
	if validation != nil {
		warnings = append(warnings, validation.Error())
	}
	if cfg.Database.IsConfigured() && value(cfg.Server.AuthToken) != "" {
		warnings = append(warnings, "server.auth_token is ignored with a key store; import it with ilnmors-mcp-import-key")
	}
	if !cfg.Database.IsConfigured() && value(cfg.Server.AuthToken) == "" {
		warnings = append(warnings, "server.auth_token is unset; MCP endpoints have no bearer auth")
	}
	return map[string]any{"valid": validation == nil, "bind": address(cfg.Server.Host, cfg.Server.Port), "ui_bind": uiBind, "public_mcp_enabled": publicMCP, "storage_mode": mode, "auth_mode": authMode, "bearer_auth_enabled": cfg.Database.IsConfigured() || value(cfg.Server.AuthToken) != "", "oidc_enabled": cfg.Oidc.IsConfigured(), "secret_key_valid": len([]byte(value(cfg.Server.SecretKey))) >= crypto.MinSecretKeyBytes, "endpoints": endpoints, "warnings": warnings}
}

func databasePoolConfig(db config.DatabaseConfig) (*pgxpool.Config, error) {
	dsn := value(db.DSN)
	if dsn == "" {
		values := url.Values{"port": {strconv.Itoa(db.Port)}, "sslmode": {db.SSLMode}}
		if db.SSLMode == "" {
			values.Set("sslmode", "verify-full")
		}
		for key, v := range map[string]*string{"host": db.Host, "dbname": db.Name, "user": db.User, "password": db.Password, "sslrootcert": db.SSLRootCert} {
			if v != nil {
				values.Set(key, *v)
			}
		}
		dsn = "postgres:///?" + strings.ReplaceAll(values.Encode(), "+", "%20")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	cfg.ConnConfig.ConnectTimeout = 5 * time.Second
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "5000"
	return cfg, nil
}

func buildHandlers(cfg *config.AppConfig, creds store.CredentialStore, keys accesskeys.AccessKeyStore, client *http.Client, compact bool) (http.Handler, http.Handler, error) {
	return buildHandlersWithPublicMCP(cfg, creds, keys, client, compact, false)
}

func buildHandlersWithPublicMCP(cfg *config.AppConfig, creds store.CredentialStore, keys accesskeys.AccessKeyStore, client *http.Client, compact bool, publicMCP bool) (http.Handler, http.Handler, error) {
	if publicMCP && (cfg.Server.UIPort == nil || keys == nil) {
		return nil, nil, errors.New("public MCP requires server.ui_port and an access key store")
	}
	if creds != nil {
		cfg = cfg.WithStore(creds)
	}
	registry := transfers.NewRegistry(cfg)
	for _, register := range []func(*transfers.TransferRegistry, *config.AppConfig, store.CredentialStore, *http.Client) error{
		services.RegisterOutlineTransfers, services.RegisterImmichTransfers, services.RegisterSureTransfers, services.RegisterTandoorTransfers, services.RegisterMastodonTransfers,
	} {
		if err := register(registry, cfg, creds, client); err != nil {
			return nil, nil, err
		}
	}
	instructions := make(map[string]string)
	for _, domain := range domains {
		instructions[domain] = usage.Instructions(domain, compact)
	}
	server := mcpproto.NewServer(mcpproto.Options{Config: cfg, AccessKeyStore: keys, CompactCatalog: compact, Instructions: instructions, Transfers: registry})
	checker := health.NewChecker(cfg, client)
	for _, domain := range domains {
		cat := catalog.NewCatalog()
		for _, register := range domainRegistrars[domain] {
			cat = register(cat, cfg, creds, client)
		}
		if domain == "pim" {
			if _, enabled := cat.Get("oxicloud_file_transfer_info_get"); enabled {
				if err := registerOxiCloudTransfer(registry, cfg, creds, client); err != nil {
					return nil, nil, err
				}
			}
		}
		for _, tool := range cat.List() {
			if err := registerTool(server, domain, tool); err != nil {
				return nil, nil, err
			}
		}
		healthTool := services.Tool(catalog.HealthToolName, "Check service connectivity for the current caller in this domain.", true, false, true, true, services.SchemaObject(nil, map[string]any{}), func(ctx context.Context, _ map[string]any) (any, error) { return checker.CheckDomain(ctx, domain) })
		cat = services.AppendTools(cat, healthTool)
		if err := registerTool(server, domain, healthTool); err != nil {
			return nil, nil, err
		}
		for _, tool := range routerTools(cat, services.MaxChars(cfg)) {
			if err := registerTool(server, domain, tool); err != nil {
				return nil, nil, err
			}
		}
	}
	mcp := newMCPHandler(server, false)
	var public http.Handler
	if cfg.Server.UIPort != nil {
		ring, err := crypto.NewKeyRing(value(cfg.Server.SecretKey))
		if err != nil {
			return nil, nil, err
		}
		oc := cfg.Oidc
		provider, err := oidc.NewClient(oidc.Config{Issuer: value(oc.Issuer), ClientID: value(oc.ClientID), ClientSecret: value(oc.ClientSecret), PublicURL: value(cfg.Server.PublicURL), Scopes: oc.Scopes, GroupsClaim: oc.GroupsClaim, AllowedGroups: oc.AllowedGroups, AdminGroups: oc.AdminGroups, AuthMethod: oc.AuthMethod, HTTPClient: client}, ring)
		if err != nil {
			return nil, nil, err
		}
		public, err = ui.BuildUIHandler(cfg, ui.Dependencies{Store: creds, Keyring: ring, OIDC: provider, AccessKeyStore: keys, HTTPClient: client})
		if err != nil {
			return nil, nil, err
		}
		if publicMCP {
			publicMCPHandler := newMCPHandler(server.PublicHandler(), true)
			uiHandler := public
			public = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/mcp/") {
					publicMCPHandler.ServeHTTP(w, r)
					return
				}
				uiHandler.ServeHTTP(w, r)
			})
		}
	}
	return mcp, public, nil
}

func newMCPHandler(target http.Handler, stripForwardedHeaders bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := r
		if stripForwardedHeaders {
			req = r.Clone(r.Context())
			for _, name := range []string{"X-Client-User-Email", "X-Client-User-Role", "X-Client-User-Name", "X-Client-User-Id", "X-Client-User-Jwt"} {
				req.Header.Del(name)
			}
		}
		if strings.HasPrefix(req.URL.Path, "/mcp/pim/files/") {
			if req == r {
				req = r.Clone(r.Context())
			}
			u := *req.URL
			params := u.Query()
			params.Set("path", strings.TrimPrefix(u.Path, "/mcp/pim/files/"))
			u.Path = "/mcp/pim/transfer/oxicloud/file"
			u.RawPath = ""
			u.RawQuery = params.Encode()
			req.URL = &u
		}
		target.ServeHTTP(w, req)
	})
}

func registerTool(server *mcpproto.Server, domain string, def catalog.ToolDef) error {
	schema := map[string]any{}
	if err := json.Unmarshal(def.Schema(), &schema); err != nil {
		return err
	}
	if schema["type"] == nil {
		schema["type"] = "object"
	}
	a := def.Annotations()
	return server.RegisterTool(domain, mcpproto.Tool{Name: def.Name, Title: def.Title, Description: def.Description, InputSchema: schema, Annotations: &mcpproto.ToolAnnotations{ReadOnlyHint: a.ReadOnlyHint, DestructiveHint: a.DestructiveHint, IdempotentHint: a.IdempotentHint, OpenWorldHint: a.OpenWorldHint}, Handler: func(ctx context.Context, args map[string]any) (any, error) {
		result, err := def.Handler(serviceContext(ctx), args)
		var routing *usage.RoutingError
		if errors.As(err, &routing) {
			err = mcpproto.NewRoutingErrorCode(routing.Detail, routing.NextAction, routing.Code)
		}
		return result, err
	}})
}

// The transport and service packages use distinct context keys. Preserve the
// authenticated identity and explicit scope sets at their integration boundary.
func serviceContext(ctx context.Context) context.Context {
	u := mcpproto.FromContext(ctx)
	return reqctx.WithUser(ctx, reqctx.RequestUser{Email: u.Email, Name: u.Name, UserID: u.UserID, Role: u.Role, Scopes: reqctx.StringSet(u.Scopes), Domains: reqctx.StringSet(u.Domains), KeyID: u.KeyID, KeyKind: u.KeyKind, AuthVia: u.AuthVia})
}

func routerTools(cat *catalog.Catalog, maxChars int) []catalog.ToolDef {
	search := services.Tool(catalog.SearchToolName, discovery.SearchDescription(cat), true, false, true, false, services.SchemaObject(nil, map[string]any{
		"query": services.PropStringDefault("Service, object, action or exact tool name", ""), "limit": map[string]any{"type": "integer", "default": 10, "minimum": 1, "maximum": 10}, "offset": map[string]any{"type": "integer", "default": 0, "minimum": 0}, "include_schema": services.PropBoolNull("Include full argument schemas"), "access": map[string]any{"type": "string", "enum": []string{"all", "read", "write"}, "default": "all"},
	}), func(ctx context.Context, args map[string]any) (any, error) {
		query, err := services.StringArg(args, "query", "")
		if err != nil {
			return nil, err
		}
		limit, err := services.IntArg(args, "limit", 10)
		if err != nil {
			return nil, err
		}
		offset, err := services.IntArg(args, "offset", 0)
		if err != nil {
			return nil, err
		}
		access, err := services.StringArg(args, "access", "all")
		if err != nil {
			return nil, err
		}
		var include *bool
		if args["include_schema"] != nil {
			v, err := services.BoolArg(args, "include_schema", false)
			if err != nil {
				return nil, err
			}
			include = &v
		}
		return discovery.SearchJSON(cat, reqctx.FromContext(ctx), discovery.SearchRequest{Query: query, Limit: limit, Offset: offset, IncludeSchema: include, Access: discovery.Access(access)}, maxChars)
	})
	out := []catalog.ToolDef{search}
	for _, read := range []bool{true, false} {
		name, description := catalog.WriteToolName, discovery.WriteDescription(cat)
		if read {
			name, description = catalog.ReadToolName, discovery.ReadDescription(cat)
		}
		out = append(out, services.Tool(name, description, read, false, false, true, services.SchemaObject([]string{"tool_name"}, map[string]any{"tool_name": services.PropString("Exact name returned by tools_search"), "arguments": map[string]any{"type": "object", "default": map[string]any{}}}), func(ctx context.Context, args map[string]any) (any, error) {
			target, err := services.StringArg(args, "tool_name", "")
			if err != nil {
				return nil, err
			}
			arguments := map[string]any{}
			if args["arguments"] != nil {
				var ok bool
				arguments, ok = args["arguments"].(map[string]any)
				if !ok {
					return nil, errors.New("arguments must be an object")
				}
			}
			return discovery.Dispatch(ctx, cat, reqctx.FromContext(ctx), target, arguments, read)
		}))
	}
	return out
}

// Bind both sockets before serving so a UI bind failure cannot leave MCP running.
func serve(ctx context.Context, cfg *config.AppConfig, mcp, public http.Handler) error {
	handlers := []http.Handler{mcp}
	addresses := []string{address(cfg.Server.Host, cfg.Server.Port)}
	if public != nil {
		if cfg.Server.UIPort == nil {
			return errors.New("UI listener requires server.ui_port")
		}
		handlers = append(handlers, public)
		addresses = append(addresses, address(cfg.Server.EffectiveUIHost(), *cfg.Server.UIPort))
	}
	listeners := make([]net.Listener, 0, len(handlers))
	defer func() {
		for _, listener := range listeners {
			_ = listener.Close()
		}
	}()
	for _, addr := range addresses {
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("listen %s: %w", addr, err)
		}
		listeners = append(listeners, listener)
	}
	results := make(chan error, len(handlers))
	servers := make([]*http.Server, len(handlers))
	for i, handler := range handlers {
		server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 20}
		servers[i] = server
		go func() { results <- server.Serve(listeners[i]) }()
	}
	remaining := len(servers)
	var result error
	select {
	case <-ctx.Done():
	case err := <-results:
		remaining--
		if !errors.Is(err, http.ErrServerClosed) {
			result = err
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutdowns := make(chan error, len(servers))
	for _, server := range servers {
		go func() {
			err := server.Shutdown(shutdownCtx)
			if err != nil {
				_ = server.Close()
			}
			shutdowns <- err
		}()
	}
	for range servers {
		result = errors.Join(result, <-shutdowns)
	}
	for ; remaining > 0; remaining-- {
		err := <-results
		if !errors.Is(err, http.ErrServerClosed) {
			result = errors.Join(result, err)
		}
	}
	return result
}

// OxiCloud advertises the legacy files URL; reuse the registry's bounded spool,
// scope checks, preconditions and streaming response handling for its WebDAV I/O.
func registerOxiCloudTransfer(registry *transfers.TransferRegistry, cfg *config.AppConfig, creds store.CredentialStore, client *http.Client) error {
	if client == nil {
		var err error
		client, err = services.NewHTTPClient(cfg, services.ClientOptions{NoRedirect: true})
		if err != nil {
			return err
		}
	}
	hc := *client
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	request := func(ctx context.Context, method string, params map[string]string, body io.Reader) (*http.Request, error) {
		rel := strings.TrimLeft(params["path"], "/")
		// Reject encoded traversal too; paths from URL.Path have already been decoded
		// once, whereas query parameters on the generic route may still contain it.
		decoded := rel
		for range 4 {
			next, err := url.PathUnescape(decoded)
			if err != nil {
				return nil, &transfers.HTTPError{Status: 400, Code: "invalid_path_or_credentials"}
			}
			if next == decoded {
				break
			}
			decoded = next
		}
		if decoded == "" || strings.ContainsAny(decoded, "\\?#:%") {
			return nil, &transfers.HTTPError{Status: 400, Code: "invalid_path_or_credentials"}
		}
		for _, c := range decoded {
			if c < 32 || c == 127 {
				return nil, &transfers.HTTPError{Status: 400, Code: "invalid_path_or_credentials"}
			}
		}
		for _, segment := range strings.Split(decoded, "/") {
			if segment == ".." {
				return nil, &transfers.HTTPError{Status: 400, Code: "invalid_path_or_credentials"}
			}
		}
		rel = path.Clean(decoded)
		if rel == "." || strings.HasPrefix(rel, "/") {
			return nil, &transfers.HTTPError{Status: 400, Code: "invalid_path_or_credentials"}
		}
		auth, err := services.ResolveUserCreds(serviceContext(ctx), cfg, creds, "oxicloud")
		if err != nil {
			return nil, &transfers.HTTPError{Status: 400, Code: "invalid_path_or_credentials"}
		}
		root, _ := services.ServiceSetting(cfg, "oxicloud", "webdav_path").(string)
		if root == "" {
			root = "/webdav"
		}
		base, err := url.Parse(services.ServiceBaseURL(cfg, "oxicloud"))
		if err != nil {
			return nil, err
		}
		base.Path = strings.TrimRight(base.Path, "/") + "/" + strings.Trim(root, "/") + "/" + rel
		base.RawPath = ""
		base.RawQuery = ""
		base.Fragment = ""
		req, err := http.NewRequestWithContext(ctx, method, base.String(), body)
		if err != nil {
			return nil, err
		}
		req.SetBasicAuth(auth["username"], auth["app_password"])
		return req, nil
	}
	failure := func(status int) error {
		switch status {
		case 401, 403, 404, 409, 412, 416, 507:
		default:
			status = 502
		}
		return &transfers.HTTPError{Status: status, Code: "upstream_transfer_failed"}
	}
	return registry.Register(transfers.TransferKind{Service: "oxicloud", Kind: "file", Domain: "pim", MaxBytes: services.TransferMaxBytes(cfg, "oxicloud", transfers.DefaultMaxBytes), RequirePrecondition: true,
		Upload: func(ctx context.Context, in transfers.UploadRequest) (map[string]any, error) {
			req, err := request(ctx, http.MethodPut, in.Params, in.Body)
			if err != nil {
				return nil, err
			}
			req.ContentLength = in.Size
			req.Header.Set("Content-Type", in.ContentType)
			if in.IfMatch != "" {
				req.Header.Set("If-Match", in.IfMatch)
			}
			if in.IfNoneMatch != "" {
				req.Header.Set("If-None-Match", in.IfNoneMatch)
			}
			resp, err := hc.Do(req)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			if resp.StatusCode != 200 && resp.StatusCode != 201 && resp.StatusCode != 204 {
				return nil, failure(resp.StatusCode)
			}
			return map[string]any{"ok": true, "path": "/" + strings.TrimLeft(in.Params["path"], "/"), "bytes": in.Size, "sha256": in.SHA256, "etag": resp.Header.Get("ETag")}, nil
		},
		Download: func(ctx context.Context, in transfers.DownloadRequest) (*transfers.DownloadResponse, error) {
			req, err := request(ctx, http.MethodGet, in.Params, nil)
			if err != nil {
				return nil, err
			}
			if in.Range != "" {
				req.Header.Set("Range", in.Range)
			}
			if in.IfMatch != "" {
				req.Header.Set("If-Match", in.IfMatch)
			}
			resp, err := hc.Do(req)
			if err != nil {
				return nil, err
			}
			if resp.StatusCode != 200 && resp.StatusCode != 206 {
				resp.Body.Close()
				return nil, failure(resp.StatusCode)
			}
			var length *int64
			if resp.ContentLength >= 0 {
				n := resp.ContentLength
				length = &n
			}
			return &transfers.DownloadResponse{Body: resp.Body, Status: resp.StatusCode, ContentType: resp.Header.Get("Content-Type"), Filename: path.Base(in.Params["path"]), ContentLength: length, Headers: resp.Header}, nil
		},
	})
}
