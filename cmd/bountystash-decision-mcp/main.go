// Command bountystash-decision-mcp serves the Kelly/Shannon decision plane
// over MCP (stdio or Streamable HTTP) and the /api/v1/decision REST API.
//
//	bountystash-decision-mcp -transport stdio -tenant acme -data ./ledger.jsonl
//	BOUNTYSTASH_DECISION_TOKENS='acme:<token>' bountystash-decision-mcp -transport http -addr 127.0.0.1:8787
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
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver

	"github.com/shaoyanji/bountystash/internal/decision/workflow"
	mcp "github.com/shaoyanji/bountystash/internal/mcp/decision"
	"github.com/shaoyanji/bountystash/internal/version"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "bountystash-decision-mcp:", err)
		os.Exit(1)
	}
}

func run() error {
	transport := flag.String("transport", "stdio", "stdio or http")
	tenant := flag.String("tenant", "", "tenant id (stdio transport)")
	addr := flag.String("addr", "127.0.0.1:8787", "listen address (http transport)")
	data := flag.String("data", "", "append-only ledger file; empty = in-memory")
	origins := flag.String("allowed-origins", "", "comma-separated Origin allowlist for browser clients")
	pgDSN := flag.String("pg-dsn", os.Getenv("DECISION_PG_DSN"), "PostgreSQL DSN for the ledger and usage store (env DECISION_PG_DSN)")
	usageFile := flag.String("usage-data", "", "usage events JSON-lines file; default is <data>.usage when -data is set, else in-memory")
	defaultTier := flag.String("default-tier", "sandbox", "tier for tenants without an assignment: sandbox, desk or enterprise")
	flag.Parse()

	var store workflow.Store = workflow.NewMemStore()
	var meter mcp.MeterStore = mcp.NewMemMeter()
	switch {
	case *pgDSN != "":
		if *data != "" || *usageFile != "" {
			return fmt.Errorf("-pg-dsn cannot be combined with -data or -usage-data")
		}
		db, err := openPG(*pgDSN)
		if err != nil {
			return err
		}
		defer db.Close()
		store, meter = workflow.NewPGStore(db), mcp.NewPGMeter(db)
	case *data != "":
		fs, err := workflow.OpenFileStore(*data)
		if err != nil {
			return err
		}
		defer fs.Close()
		store = fs
		path := *usageFile
		if path == "" {
			path = *data + ".usage"
		}
		fm, err := mcp.OpenFileMeter(path)
		if err != nil {
			return err
		}
		defer fm.Close()
		meter = fm
	case *usageFile != "":
		fm, err := mcp.OpenFileMeter(*usageFile)
		if err != nil {
			return err
		}
		defer fm.Close()
		meter = fm
	}
	ledger := workflow.NewLedger(store, func() string { return time.Now().UTC().Format(time.RFC3339) })
	srv := &mcp.Server{Engine: &mcp.Engine{L: ledger}, Version: version.BuildInfo()}

	switch *transport {
	case "stdio":
		if !workflow.ValidID(*tenant) {
			return fmt.Errorf("-tenant is required for stdio and must match [A-Za-z0-9][A-Za-z0-9_.-]{0,63}")
		}
		return srv.ServeStdio(os.Stdin, os.Stdout, *tenant)
	case "http":
		auth, err := mcp.ParseTokens(os.Getenv("BOUNTYSTASH_DECISION_TOKENS"))
		if err != nil {
			return fmt.Errorf("BOUNTYSTASH_DECISION_TOKENS: %w", err)
		}
		var allowed []string
		for _, o := range strings.Split(*origins, ",") {
			if o = strings.TrimSpace(o); o != "" {
				allowed = append(allowed, o)
			}
		}
		tier, err := mcp.ParseTier(*defaultTier)
		if err != nil {
			return fmt.Errorf("-default-tier: %w", err)
		}
		static, err := parseTiers(os.Getenv("BOUNTYSTASH_DECISION_TIERS"))
		if err != nil {
			return fmt.Errorf("BOUNTYSTASH_DECISION_TIERS: %w", err)
		}
		h := &mcp.HTTP{Server: srv, Auth: auth, AllowedOrigins: allowed,
			Limiter: mcp.NewLimiter(meter, tier, static), Meter: meter}
		hs := &http.Server{Addr: *addr, Handler: h.Handler(), ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second}
		go func() {
			stop := make(chan os.Signal, 1)
			signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
			<-stop
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = hs.Shutdown(ctx)
		}()
		log.Printf("decision plane listening on %s (%s)", *addr, version.BuildInfo())
		if err := hs.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	}
	return fmt.Errorf("unknown transport %q", *transport)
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

// parseTiers parses "tenant=tier,tenant2=tier".
func parseTiers(spec string) (map[string]mcp.Tier, error) {
	out := map[string]mcp.Tier{}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok || !workflow.ValidID(k) {
			return nil, fmt.Errorf("%q must be tenant=tier", part)
		}
		t, err := mcp.ParseTier(v)
		if err != nil {
			return nil, err
		}
		out[k] = t
	}
	return out, nil
}
