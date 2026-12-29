// Command bountystash-decision-mcp serves the Kelly/Shannon decision plane
// over MCP (stdio or Streamable HTTP) and the /api/v1/decision REST API.
//
//	bountystash-decision-mcp -transport stdio -tenant acme -data ./ledger.jsonl
//	BOUNTYSTASH_DECISION_TOKENS='acme:<token>' bountystash-decision-mcp -transport http -addr 127.0.0.1:8787
//
// The same handlers are mounted in the main web server when
// BOUNTYSTASH_DECISION_TOKENS is set there (see internal/app).
//
// Storage: in-memory by default, a JSON-lines file with -data, or PostgreSQL
// with -pg-dsn (or DECISION_PG_DSN). PostgreSQL needs migrations 0008 and 0009
// applied first; this command does not run migrations.
//
// HTTP mode enforces per-tenant rate limits and daily quotas. Tiers come from
// BOUNTYSTASH_DECISION_TIERS ("tenant=desk,other=enterprise"), -default-tier,
// and rows in decision_tenant_quotas (or the usage file), which win.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver

	"github.com/shaoyanji/bountystash/internal/decision/workflow"
	mcp "github.com/shaoyanji/bountystash/internal/mcp/decision"
	"github.com/shaoyanji/bountystash/internal/version"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	err := run(ctx, os.Args[1:], os.Getenv, os.Stdin, os.Stdout, os.Stderr, deps{})
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "bountystash-decision-mcp:", err)
		os.Exit(1)
	}
}

// config is the parsed command line merged with the environment.
type config struct {
	transport   string
	tenant      string
	addr        string
	data        string
	usageFile   string
	pgDSN       string
	origins     []string
	defaultTier string
	tokens      string
	tiers       string
}

// deps are the seams tests replace.
type deps struct {
	// openPG opens the PostgreSQL pool; nil means the real pgx driver.
	openPG func(dsn string) (*sql.DB, error)
	// onListen is called with the bound address once HTTP mode is serving.
	onListen func(net.Addr)
}

// parseConfig reads flags from args. Flag defaults come from env, so a flag
// overrides its environment variable. It returns flag.ErrHelp for -h.
func parseConfig(args []string, env func(string) string, stderr io.Writer) (config, error) {
	var c config
	var origins string
	fs := flag.NewFlagSet("bountystash-decision-mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.transport, "transport", "stdio", "stdio or http")
	fs.StringVar(&c.tenant, "tenant", "", "tenant id (stdio transport)")
	fs.StringVar(&c.addr, "addr", "127.0.0.1:8787", "listen address (http transport)")
	fs.StringVar(&c.data, "data", "", "append-only ledger file; empty = in-memory")
	fs.StringVar(&c.pgDSN, "pg-dsn", env("DECISION_PG_DSN"), "PostgreSQL DSN for the ledger and usage store (env DECISION_PG_DSN)")
	fs.StringVar(&c.usageFile, "usage-data", "", "usage events JSON-lines file; default is <data>.usage when -data is set, else in-memory")
	fs.StringVar(&origins, "allowed-origins", env(mcp.EnvOrigins), "comma-separated Origin allowlist for browser clients (env "+mcp.EnvOrigins+")")
	defTier := env(mcp.EnvDefaultTier)
	if defTier == "" {
		defTier = string(mcp.TierSandbox)
	}
	fs.StringVar(&c.defaultTier, "default-tier", defTier, "tier for tenants without an assignment: sandbox, desk or enterprise (env "+mcp.EnvDefaultTier+")")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	if fs.NArg() > 0 {
		return config{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	c.origins = mcp.SplitList(origins)
	c.tokens = env(mcp.EnvTokens)
	c.tiers = env(mcp.EnvTiers)
	switch c.transport {
	case "stdio":
		if !workflow.ValidID(c.tenant) {
			return config{}, errors.New("-tenant is required for stdio and must match [A-Za-z0-9][A-Za-z0-9_.-]{0,63}")
		}
	case "http":
	default:
		return config{}, fmt.Errorf("unknown transport %q", c.transport)
	}
	if c.pgDSN != "" && (c.data != "" || c.usageFile != "") {
		return config{}, errors.New("-pg-dsn cannot be combined with -data or -usage-data")
	}
	return c, nil
}

// buildPlane assembles stores, engine, limiter and handler from c. When a
// PostgreSQL DSN is configured the returned *sql.DB is owned by the caller.
func buildPlane(c config, d deps) (*mcp.Plane, *sql.DB, error) {
	pc := mcp.PlaneConfig{
		Tokens: c.tokens, RequireTokens: c.transport == "http",
		AllowedOrigins: c.origins, DefaultTier: c.defaultTier, TierSpec: c.tiers,
		DataFile: c.data, UsageFile: c.usageFile, Version: version.BuildInfo(),
	}
	var db *sql.DB
	if c.pgDSN != "" {
		open := d.openPG
		if open == nil {
			open = openPG
		}
		var err error
		if db, err = open(c.pgDSN); err != nil {
			return nil, nil, err
		}
		pc.DB = db
	}
	p, err := mcp.NewPlane(pc)
	if err != nil {
		if db != nil {
			_ = db.Close()
		}
		return nil, nil, err
	}
	return p, db, nil
}

// run is the testable entry point.
func run(ctx context.Context, args []string, env func(string) string, stdin io.Reader, stdout, stderr io.Writer, d deps) error {
	c, err := parseConfig(args, env, stderr)
	if err != nil {
		return err
	}
	plane, db, err := buildPlane(c, d)
	if err != nil {
		return err
	}
	defer plane.Close()
	if db != nil {
		defer db.Close()
	}
	if c.transport == "stdio" {
		return plane.Server.ServeStdio(stdin, stdout, c.tenant)
	}
	ln, err := net.Listen("tcp", c.addr)
	if err != nil {
		return err
	}
	return serveHTTP(ctx, ln, plane.Handler(), d.onListen)
}

func serveHTTP(ctx context.Context, ln net.Listener, h http.Handler, onListen func(net.Addr)) error {
	hs := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second}
	done := make(chan error, 1)
	go func() { done <- hs.Serve(ln) }()
	log.Printf("decision plane listening on %s (%s)", ln.Addr(), version.BuildInfo())
	if onListen != nil {
		onListen(ln.Addr())
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
		if err := <-done; err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

// openPG opens and pings a PostgreSQL pool.
func openPG(dsn string) (*sql.DB, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	db.SetMaxOpenConns(20)
	db.SetConnMaxLifetime(30 * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return db, nil
}
