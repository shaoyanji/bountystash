// Command bountystash-decision-mcp serves the Kelly/Shannon decision plane
// over MCP (stdio or Streamable HTTP) and the /api/v1/decision REST API.
//
//	bountystash-decision-mcp -transport stdio -tenant acme -data ./ledger.jsonl
//	BOUNTYSTASH_DECISION_TOKENS='acme:<token>' bountystash-decision-mcp -transport http -addr 127.0.0.1:8787
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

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
	flag.Parse()

	var store workflow.Store = workflow.NewMemStore()
	if *data != "" {
		fs, err := workflow.OpenFileStore(*data)
		if err != nil {
			return err
		}
		defer fs.Close()
		store = fs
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
		h := &mcp.HTTP{Server: srv, Auth: auth, AllowedOrigins: allowed}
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
