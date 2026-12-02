// ilnmors-mcp-import-key stores only the digest of an existing bearer key.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ilnmors/ilnmors-mcp/internal/accesskeys"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/jackc/pgx/v5/pgxpool"
)

type storeFactory func(context.Context, config.DatabaseConfig) (accesskeys.AccessKeyStore, error)

func poolConfig(db config.DatabaseConfig) (*pgxpool.Config, error) {
	dsn := ""
	if db.DSN != nil && *db.DSN != "" {
		dsn = *db.DSN
	} else {
		values := url.Values{"port": {strconv.Itoa(db.Port)}, "sslmode": {db.SSLMode}}
		if db.SSLMode == "" {
			values.Set("sslmode", "verify-full")
		}
		for key, value := range map[string]*string{"host": db.Host, "dbname": db.Name, "user": db.User, "password": db.Password, "sslrootcert": db.SSLRootCert} {
			if value != nil {
				values.Set(key, *value)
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

func postgresStore(ctx context.Context, db config.DatabaseConfig) (accesskeys.AccessKeyStore, error) {
	cfg, err := poolConfig(db)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return accesskeys.NewPostgresAccessKeyStore(pool), nil
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer, factory storeFactory) int {
	flags := flag.NewFlagSet("ilnmors-mcp-import-key", flag.ContinueOnError)
	flags.SetOutput(stderr)
	name := flags.String("name", "", "Access-key record name (required)")
	owner := flags.String("owner", "", "Admin who owns the record (required)")
	role := flags.String("role", "admin", "Owner role")
	kind := flags.String("kind", "bridge", "personal or bridge")
	domains := flags.String("domains", strings.Join(accesskeys.AllowedDomains(), ","), "Comma-separated domains")
	scopes := flags.String("scopes", strings.Join(accesskeys.AllowedScopes(), ","), "Comma-separated scopes")
	path := flags.String("config", "", "Configuration file")
	tokenFile := flags.String("token-file", "", "Read bearer value from a file instead of the environment or stdin")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	seen := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { seen[f.Name] = true })
	if !seen["name"] || !seen["owner"] || flags.NArg() != 0 {
		fmt.Fprintln(stderr, "--name and --owner are required; positional arguments are not accepted")
		return 2
	}
	if *kind != "bridge" && *kind != "personal" {
		fmt.Fprintln(stderr, "invalid: kind must be personal or bridge")
		return 2
	}
	source := stdin
	var file *os.File
	if seen["token-file"] {
		var err error
		file, err = os.Open(*tokenFile)
		if err != nil {
			fmt.Fprintln(stderr, "unable to read token file")
			return 2
		}
		defer file.Close()
		source = file
	} else if value := os.Getenv("ILNMORS_MCP_ACCESS_KEY"); value != "" {
		source = strings.NewReader(value)
	}
	value, err := io.ReadAll(io.LimitReader(source, 4097))
	if err != nil || !utf8.Valid(value) {
		fmt.Fprintln(stderr, "unable to read token")
		return 2
	}
	if len(value) > 4096 {
		fmt.Fprintln(stderr, "invalid: token input is too large")
		return 2
	}
	cfg, err := config.LoadConfig(*path)
	if err != nil {
		fmt.Fprintln(stderr, "unable to load configuration")
		return 1
	}
	if !cfg.Database.IsConfigured() {
		fmt.Fprintln(stderr, "database is not configured")
		return 2
	}
	record, err := accesskeys.ImportExistingKey(strings.TrimSpace(string(value)), accesskeys.ImportOptions{Name: *name, Owner: *owner, Role: *role, Kind: *kind, Domains: strings.Split(*domains, ","), Scopes: strings.Split(*scopes, ",")})
	if err != nil {
		fmt.Fprintln(stderr, "invalid: "+strings.TrimPrefix(err.Error(), accesskeys.ErrValidation.Error()+": "))
		return 2
	}
	// ImportExistingKey defaults empty roles; the CLI preserves an explicit empty role.
	record.Role = *role
	ctx := context.Background()
	store, err := factory(ctx, cfg.Database)
	if err != nil {
		fmt.Fprintln(stderr, "unable to open access-key store")
		return 1
	}
	defer store.Close()
	if err := store.Initialize(ctx); err != nil {
		fmt.Fprintln(stderr, "unable to initialize access-key store")
		return 1
	}
	existing, err := store.Get(ctx, record.KeyID)
	if err != nil {
		fmt.Fprintln(stderr, "unable to read access-key store")
		return 1
	}
	if existing != nil {
		if existing.IsActive() {
			fmt.Fprintf(stdout, "already stored: %s (%s, %s)\n", record.KeyID, existing.Kind, existing.Name)
			return 0
		}
		fmt.Fprintf(stderr, "%s exists but is revoked or expired; not reactivated\n", record.KeyID)
		return 3
	}
	if err := store.Create(ctx, record); err != nil {
		fmt.Fprintln(stderr, "unable to store access key")
		return 1
	}
	fmt.Fprintf(stdout, "stored %s kind=%s owner=%s domains=%s scopes=%s\n", record.KeyID, record.Kind, record.Owner, strings.Join(record.Domains, ","), strings.Join(record.Scopes, ","))
	return 0
}

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, postgresStore)) }
