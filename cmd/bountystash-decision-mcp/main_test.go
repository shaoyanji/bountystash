package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaoyanji/bountystash/internal/decision/pgfake"
	mcp "github.com/shaoyanji/bountystash/internal/mcp/decision"
)

const (
	tokA = "alice-token-0123456789"
	tokB = "bob-token-0123456789abc"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func mustParse(t *testing.T, args []string, env map[string]string) config {
	t.Helper()
	c, err := parseConfig(args, envOf(env), io.Discard)
	if err != nil {
		t.Fatalf("parseConfig(%v): %v", args, err)
	}
	return c
}

func TestParseConfigDefaultsAndEnv(t *testing.T) {
	c := mustParse(t, []string{"-tenant", "acme"}, nil)
	if c.transport != "stdio" || c.addr != "127.0.0.1:8787" || c.defaultTier != "sandbox" || c.pgDSN != "" || len(c.origins) != 0 {
		t.Fatalf("defaults: %+v", c)
	}
	env := map[string]string{
		"DECISION_PG_DSN": "postgres://env-dsn/db", mcp.EnvTokens: "a:" + tokA, mcp.EnvTiers: "a=desk",
		mcp.EnvOrigins: "https://one.example, https://two.example", mcp.EnvDefaultTier: "desk",
	}
	c = mustParse(t, []string{"-transport", "http"}, env)
	if c.pgDSN != "postgres://env-dsn/db" || c.tokens != "a:"+tokA || c.tiers != "a=desk" || c.defaultTier != "desk" ||
		len(c.origins) != 2 || c.origins[1] != "https://two.example" {
		t.Fatalf("env: %+v", c)
	}
}

func TestParseConfigFlagsOverrideEnv(t *testing.T) {
	env := map[string]string{"DECISION_PG_DSN": "postgres://env-dsn/db", mcp.EnvDefaultTier: "desk", mcp.EnvOrigins: "https://env.example"}
	c := mustParse(t, []string{"-transport", "http", "-pg-dsn", "postgres://flag-dsn/db", "-default-tier", "enterprise",
		"-allowed-origins", "https://flag.example", "-addr", "127.0.0.1:0"}, env)
	if c.pgDSN != "postgres://flag-dsn/db" || c.defaultTier != "enterprise" || c.addr != "127.0.0.1:0" ||
		len(c.origins) != 1 || c.origins[0] != "https://flag.example" {
		t.Fatalf("%+v", c)
	}
}

func TestParseConfigValidation(t *testing.T) {
	cases := []struct {
		name string
		args []string
		env  map[string]string
		want string
	}{
		{"stdio needs tenant", nil, nil, "-tenant is required"},
		{"bad tenant", []string{"-tenant", "bad id"}, nil, "-tenant is required"},
		{"unknown transport", []string{"-transport", "carrier-pigeon"}, nil, "unknown transport"},
		{"pg and data", []string{"-transport", "http", "-pg-dsn", "x", "-data", "f"}, nil, "cannot be combined"},
		{"pg and usage", []string{"-transport", "http", "-pg-dsn", "x", "-usage-data", "f"}, nil, "cannot be combined"},
		{"pg from env and data", []string{"-transport", "http", "-data", "f"}, map[string]string{"DECISION_PG_DSN": "x"}, "cannot be combined"},
		{"stray argument", []string{"-tenant", "a", "extra"}, nil, "unexpected argument"},
		{"unknown flag", []string{"-nope"}, nil, "flag provided but not defined"},
	}
	for _, c := range cases {
		_, err := parseConfig(c.args, envOf(c.env), io.Discard)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err=%v want containing %q", c.name, err, c.want)
		}
	}
	if _, err := parseConfig([]string{"-h"}, envOf(nil), io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("-h: %v", err)
	}
}

func TestBuildPlaneRejectsBadConfigBeforeOpeningAnything(t *testing.T) {
	opened := false
	d := deps{openPG: func(string) (*sql.DB, error) { opened = true; return pgfake.New().Open(), nil }}
	dir := t.TempDir()
	bad := []config{
		{transport: "http", tokens: "", defaultTier: "sandbox"},                             // no tokens
		{transport: "http", tokens: "a:short", defaultTier: "sandbox"},                      // token too short
		{transport: "http", tokens: "a:" + tokA, defaultTier: "gold"},                       // bad tier
		{transport: "http", tokens: "a:" + tokA, defaultTier: "desk", tiers: "a=gold"},      // bad tier spec
		{transport: "http", tokens: "a:" + tokA, defaultTier: "desk", tiers: "bad id=desk"}, // bad tenant in spec
		{transport: "stdio", tenant: "a", defaultTier: "sandbox", data: dir},                // data path is a directory
	}
	for i, c := range bad {
		if p, _, err := buildPlane(c, d); err == nil {
			p.Close()
			t.Errorf("case %d accepted", i)
		}
	}
	if opened {
		t.Error("postgres opened despite no pg-dsn")
	}
	// A failed plane build closes the pool it opened.
	closed := false
	fake := pgfake.New()
	d = deps{openPG: func(string) (*sql.DB, error) { closed = true; return fake.Open(), nil }}
	if _, _, err := buildPlane(config{transport: "http", tokens: "", pgDSN: "x"}, d); err == nil || !closed {
		t.Fatalf("expected failure after open: %v", err)
	}
	// Open failure propagates.
	d = deps{openPG: func(string) (*sql.DB, error) { return nil, errors.New("no route") }}
	if _, _, err := buildPlane(config{transport: "stdio", tenant: "a", defaultTier: "sandbox", pgDSN: "x"}, d); err == nil || !strings.Contains(err.Error(), "no route") {
		t.Fatalf("%v", err)
	}
}

func call(h http.Handler, method, path, tok, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func httpConfig(extra func(*config)) config {
	c := config{transport: "http", tokens: "alice:" + tokA + ",bob:" + tokB, defaultTier: "sandbox", tiers: "alice=desk"}
	if extra != nil {
		extra(&c)
	}
	return c
}

func TestMemoryHTTPRoundTripWithAuthTiersAndLimits(t *testing.T) {
	p, db, err := buildPlane(httpConfig(nil), deps{})
	if err != nil || db != nil {
		t.Fatalf("%v %v", err, db)
	}
	defer p.Close()
	h := p.Handler()
	srv := httptest.NewServer(h)
	defer srv.Close()

	if w := call(h, "POST", "/mcp/decision", "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); w.Code != 401 {
		t.Fatalf("no token: %d", w.Code)
	}
	call1 := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"workflow_context_sculpt","arguments":{"context_id":"c1","product_vertical":"energy_ppa","bankroll_usd":100}}}`
	if w := call(h, "POST", "/mcp/decision", tokA, call1); w.Code != 200 || !strings.Contains(w.Body.String(), `"isError":false`) {
		t.Fatalf("tool call: %d %s", w.Code, w.Body)
	}
	// Tier wiring: alice is desk (burst 30), bob falls back to sandbox (burst 5).
	if w := call(h, "GET", "/api/v1/decision/agents/capacity", tokA, ""); w.Header().Get("X-RateLimit-Limit") != "30" {
		t.Fatalf("alice limit %q", w.Header().Get("X-RateLimit-Limit"))
	}
	var last *httptest.ResponseRecorder
	for i := 0; i < 6; i++ {
		last = call(h, "GET", "/api/v1/decision/agents/capacity", tokB, "")
	}
	if last.Code != 429 || last.Header().Get("Retry-After") == "" || last.Header().Get("X-RateLimit-Limit") != "5" {
		t.Fatalf("bob sandbox burst: %d %v", last.Code, last.Header())
	}
	if w := call(h, "GET", "/api/v1/decision/contexts/c1", tokB, ""); w.Code != 429 && w.Code != 404 {
		t.Fatalf("cross-tenant read: %d", w.Code)
	}
	// Usage over a real socket.
	req, _ := http.NewRequest("GET", srv.URL+"/api/v1/decision/usage", nil)
	req.Header.Set("Authorization", "Bearer "+tokA)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var u struct {
		TenantID string `json:"tenant_id"`
		Tier     string `json:"tier"`
		Totals   struct {
			Calls     int64 `json:"calls"`
			CostUnits int64 `json:"cost_units"`
		} `json:"totals"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&u); err != nil || resp.StatusCode != 200 {
		t.Fatalf("usage: %d %v", resp.StatusCode, err)
	}
	if u.TenantID != "alice" || u.Tier != "desk" || u.Totals.Calls != 2 || u.Totals.CostUnits != 2 {
		t.Fatalf("usage: %+v", u)
	}
}

func TestOriginAllowlistWired(t *testing.T) {
	p, _, err := buildPlane(httpConfig(func(c *config) { c.origins = []string{"https://console.example"} }), deps{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	r := httptest.NewRequest("POST", "/mcp/decision", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	r.Header.Set("Authorization", "Bearer "+tokA)
	r.Header.Set("Origin", "https://evil.example")
	w := httptest.NewRecorder()
	p.Handler().ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatalf("origin: %d", w.Code)
	}
}

func TestFileStoreWiringPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	cfg := httpConfig(func(c *config) { c.data = filepath.Join(dir, "ledger.jsonl") })
	p, _, err := buildPlane(cfg, deps{})
	if err != nil {
		t.Fatal(err)
	}
	mk := `{"context_id":"persist","product_vertical":"cve_terminal","bankroll_usd":42}`
	if w := call(p.Handler(), "POST", "/api/v1/decision/contexts", tokA, mk); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"ledger.jsonl", "ledger.jsonl.usage"} { // usage defaults to <data>.usage
		if fi, err := os.Stat(filepath.Join(dir, f)); err != nil || fi.Size() == 0 || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", f, fi, err)
		}
	}
	p2, _, err := buildPlane(cfg, deps{})
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	w := call(p2.Handler(), "GET", "/api/v1/decision/contexts/persist", tokA, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"bankroll_usd":42`) {
		t.Fatalf("after restart: %d %s", w.Code, w.Body)
	}
	if w := call(p2.Handler(), "GET", "/api/v1/decision/usage", tokA, ""); !strings.Contains(w.Body.String(), `"calls":2`) {
		t.Fatalf("usage after restart: %s", w.Body)
	}
	// A corrupted ledger stops startup.
	if err := os.WriteFile(cfg.data, []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := buildPlane(cfg, deps{}); err == nil {
		t.Fatal("corrupt ledger accepted")
	}
	// Explicit usage file overrides the default location.
	cfg2 := httpConfig(func(c *config) { c.usageFile = filepath.Join(dir, "only-usage.jsonl") })
	p3, _, err := buildPlane(cfg2, deps{})
	if err != nil {
		t.Fatal(err)
	}
	call(p3.Handler(), "GET", "/api/v1/decision/agents/capacity", tokA, "")
	p3.Close()
	if fi, err := os.Stat(cfg2.usageFile); err != nil || fi.Size() == 0 {
		t.Fatalf("usage file: %v", err)
	}
}

func TestQuotaOverrideComesFromUsageFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	m, err := mcp.OpenFileMeter(path)
	if err != nil {
		t.Fatal(err)
	}
	daily := int64(1)
	if err := m.SetQuota(mcp.QuotaRow{TenantID: "alice", Tier: mcp.TierDesk, DailyUnits: &daily}); err != nil {
		t.Fatal(err)
	}
	m.Close()
	p, _, err := buildPlane(httpConfig(func(c *config) { c.usageFile = path }), deps{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	two := `{"context_id":"nope"}`
	if w := call(p.Handler(), "POST", "/api/v1/decision/kelly/evaluate", tokA, two); w.Code != 429 { // cost 2 > 1
		t.Fatalf("stored quota ignored: %d", w.Code)
	}
}

// pgHandlers registers just enough statements for a single-tenant ledger and
// usage store, and records which tables were written.
func pgFake() (*pgfake.DB, map[string]int) {
	f := pgfake.New()
	wrote := map[string]int{}
	seq := map[string]int64{}
	head := map[string]string{}
	f.Handle("DESC LIMIT 1", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		t := a[0].(string)
		if seq[t] == 0 {
			return []string{"tenant_seq", "hash"}, nil, nil
		}
		return []string{"tenant_seq", "hash"}, [][]driver.Value{{seq[t], head[t]}}, nil
	})
	f.Handle("INSERT INTO decision_events", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		t := a[0].(string)
		seq[t] = a[1].(int64)
		head[t] = a[8].(string)
		wrote["decision_events"]++
		return []string{"id"}, [][]driver.Value{{seq[t]}}, nil
	})
	f.Handle("INSERT INTO decision_contexts", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		wrote["decision_contexts"]++
		return nil, nil, nil
	})
	f.Handle("INSERT INTO decision_usage_events", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		wrote["decision_usage_events"]++
		return nil, nil, nil
	})
	f.Handle("FROM decision_events WHERE tenant_id = $1", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		return nil, nil, nil // no history: every context lookup is "not found"
	})
	f.Handle("FROM decision_tenant_quotas", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		return nil, nil, nil
	})
	f.Handle("LIMIT $4", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		return nil, nil, nil
	})
	f.Handle("GROUP BY operation", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		return nil, nil, nil
	})
	return f, wrote
}

func TestPostgresWiringUsesPGStoreAndMeter(t *testing.T) {
	f, wrote := pgFake()
	var gotDSN string
	d := deps{openPG: func(dsn string) (*sql.DB, error) { gotDSN = dsn; return f.Open(), nil }}
	p, db, err := buildPlane(httpConfig(func(c *config) { c.pgDSN = "postgres://example.invalid/db" }), d)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	defer p.Close()
	if gotDSN != "postgres://example.invalid/db" || db == nil {
		t.Fatalf("dsn=%q db=%v", gotDSN, db)
	}
	w := call(p.Handler(), "POST", "/api/v1/decision/contexts", tokA, `{"context_id":"pg1","product_vertical":"eval_pipeline","bankroll_usd":10}`)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if wrote["decision_events"] != 1 || wrote["decision_contexts"] != 1 || wrote["decision_usage_events"] != 1 {
		t.Fatalf("PostgreSQL stores not used: %v", wrote)
	}
	if w := call(p.Handler(), "GET", "/api/v1/decision/usage", tokA, ""); w.Code != 200 {
		t.Fatalf("usage over PG meter: %d %s", w.Code, w.Body)
	}
}

func TestStdioWiring(t *testing.T) {
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}` + "\n" +
		`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}` + "\n")
	var out bytes.Buffer
	if err := run(context.Background(), []string{"-tenant", "acme"}, envOf(nil), in, &out, io.Discard, deps{}); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(&out)
	var lines []string
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if len(lines) != 2 { // the notification gets no reply
		t.Fatalf("lines: %q", lines)
	}
	var init struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct{ Name string }
		}
	}
	var list struct {
		Result struct{ Tools []struct{ Name string } }
	}
	if json.Unmarshal([]byte(lines[0]), &init) != nil || init.Result.ProtocolVersion != "2025-06-18" || init.Result.ServerInfo.Name != "bountystash-decision" {
		t.Fatalf("initialize: %s", lines[0])
	}
	if json.Unmarshal([]byte(lines[1]), &list) != nil || len(list.Result.Tools) != 6 {
		t.Fatalf("tools/list: %s", lines[1])
	}
	// Over real pipes with a file-backed ledger.
	pr, pw := io.Pipe()
	var out2 bytes.Buffer
	done := make(chan error, 1)
	data := filepath.Join(t.TempDir(), "stdio.jsonl")
	go func() {
		done <- run(context.Background(), []string{"-tenant", "acme", "-data", data}, envOf(nil), pr, &out2, io.Discard, deps{})
	}()
	io.WriteString(pw, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"workflow_context_sculpt","arguments":{"product_vertical":"cve_terminal","bankroll_usd":5}}}`+"\n")
	pw.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out2.String(), `"isError":false`) {
		t.Fatalf("stdio tool call: %s", out2.String())
	}
	if fi, err := os.Stat(data); err != nil || fi.Size() == 0 {
		t.Fatalf("ledger not written: %v", err)
	}
}

func TestRunHTTPServesAndShutsDown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	addrCh := make(chan net.Addr, 1)
	done := make(chan error, 1)
	env := envOf(map[string]string{mcp.EnvTokens: "alice:" + tokA})
	go func() {
		done <- run(ctx, []string{"-transport", "http", "-addr", "127.0.0.1:0"}, env, nil, io.Discard, io.Discard,
			deps{onListen: func(a net.Addr) { addrCh <- a }})
	}()
	var addr net.Addr
	select {
	case addr = <-addrCh:
	case err := <-done:
		t.Fatalf("exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("not listening")
	}
	req, _ := http.NewRequest("POST", "http://"+addr.String()+"/mcp/decision", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Authorization", "Bearer "+tokA)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("%v %v", resp, err)
	}
	resp.Body.Close()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not shut down")
	}
}

func TestRunHTTPWithoutTokensFailsClosed(t *testing.T) {
	err := run(context.Background(), []string{"-transport", "http", "-addr", "127.0.0.1:0"}, envOf(nil), nil, io.Discard, io.Discard, deps{})
	if err == nil || !strings.Contains(err.Error(), mcp.EnvTokens) {
		t.Fatalf("%v", err)
	}
	// Address already in use is reported, not swallowed.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	env := envOf(map[string]string{mcp.EnvTokens: "alice:" + tokA})
	if err := run(context.Background(), []string{"-transport", "http", "-addr", ln.Addr().String()}, env, nil, io.Discard, io.Discard, deps{}); err == nil {
		t.Fatal("bind conflict not reported")
	}
}
