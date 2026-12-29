package app

import (
	"database/sql"
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shaoyanji/bountystash/internal/decision/pgfake"
	mcpdecision "github.com/shaoyanji/bountystash/internal/mcp/decision"
)

const (
	tokA = "alice-token-0123456789"
	tokB = "bob-token-0123456789abc"
)

// emptyDB answers every query with no rows, which is enough for routes that
// only need the database to be reachable.
func emptyDB() (*sql.DB, *pgfake.DB) {
	f := pgfake.New()
	f.Handle("", func(*pgfake.Tx, string, []driver.Value) ([]string, [][]driver.Value, error) { return nil, nil, nil })
	return f.Open(), f
}

func decisionCfg() DecisionConfig {
	return DecisionConfig{Tokens: "alice:" + tokA + ",bob:" + tokB, DefaultTier: "sandbox", Tiers: "alice=desk"}
}

func newTestRouter(t *testing.T, d DecisionConfig) http.Handler {
	t.Helper()
	db, _ := emptyDB()
	h, err := newRouter(Config{Decision: d}, db)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func do(h http.Handler, method, path, tok, body string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"}`

var existingRoutes = []string{
	"/healthz", "/api/healthz", "/examples", "/examples/does-not-exist", "/api/examples",
	"/.well-known/bountystash-manifest", "/api/work", "/api/review", "/vulnerabilities", "/api/vulnerabilities",
	"/api/status-not-here", "/static/missing.css", "/history", "/api/events/recent",
}

func TestExistingRoutesAreUnchangedByMountingDecision(t *testing.T) {
	off := newTestRouter(t, DecisionConfig{})
	on := newTestRouter(t, decisionCfg())
	for _, path := range existingRoutes {
		a, b := do(off, "GET", path, "", "", nil), do(on, "GET", path, "", "", nil)
		if a.Code != b.Code || a.Body.String() != b.Body.String() || a.Header().Get("Content-Type") != b.Header().Get("Content-Type") {
			t.Errorf("%s changed: %d/%q -> %d/%q", path, a.Code, a.Header().Get("Content-Type"), b.Code, b.Header().Get("Content-Type"))
		}
		// No decision headers or auth demands leak onto other routes.
		if b.Header().Get("X-RateLimit-Limit") != "" || b.Code == http.StatusUnauthorized {
			t.Errorf("%s picked up decision behaviour: %d %v", path, b.Code, b.Header())
		}
	}
	if w := do(on, "GET", "/healthz", "", "", nil); w.Code != 200 || w.Body.String() != "ok" {
		t.Fatalf("healthz: %d %q", w.Code, w.Body)
	}
	if w := do(on, "GET", "/api/healthz", "", "", nil); w.Code != 200 {
		t.Fatalf("api healthz: %d", w.Code)
	}
	if w := do(on, "GET", "/api/work", "", "", nil); w.Code >= 500 {
		t.Fatalf("api work: %d", w.Code)
	}
	// Non-decision POST routes keep their own behaviour (no bearer demand).
	if w := do(on, "POST", "/draft", "", "title=x", nil); w.Code == http.StatusUnauthorized || w.Code == http.StatusTooManyRequests {
		t.Fatalf("/draft affected: %d", w.Code)
	}
}

func TestDecisionDisabledWithoutTokens(t *testing.T) {
	for _, d := range []DecisionConfig{{}, {Store: "postgres", DefaultTier: "desk"}} { // settings without tokens do nothing
		h := newTestRouter(t, d)
		for _, p := range [][2]string{{"POST", "/mcp/decision"}, {"GET", "/api/v1/decision/usage"}, {"POST", "/api/v1/decision/contexts"}} {
			w := do(h, p[0], p[1], tokA, ping, nil)
			if w.Code != http.StatusNotFound {
				t.Errorf("%s %s with no tokens configured: %d", p[0], p[1], w.Code)
			}
		}
	}
}

func TestDecisionMountedAuthAndToolCall(t *testing.T) {
	h := newTestRouter(t, decisionCfg())
	for _, c := range []struct{ method, path string }{{"POST", "/mcp/decision"}, {"GET", "/api/v1/decision/usage"}, {"GET", "/api/v1/decision/agents/capacity"}} {
		if w := do(h, c.method, c.path, "", ping, nil); w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%s %s without token: %d", c.method, c.path, w.Code)
		}
		if w := do(h, c.method, c.path, "wrong-token-0123456789", ping, nil); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s wrong token: %d", c.method, c.path, w.Code)
		}
	}
	call := `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"workflow_context_sculpt","arguments":{"context_id":"c1","product_vertical":"cve_terminal","bankroll_usd":250}}}`
	w := do(h, "POST", "/mcp/decision", tokA, call, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"isError":false`) || !strings.Contains(w.Body.String(), `"id":9`) {
		t.Fatalf("tool call: %d %s", w.Code, w.Body)
	}
	if w.Header().Get("X-RateLimit-Limit") != "30" { // alice is on the desk tier
		t.Fatalf("tier not applied: %v", w.Header())
	}
	// REST view of the same context, tenant scoped.
	if w := do(h, "GET", "/api/v1/decision/contexts/c1", tokA, "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"bankroll_usd":250`) {
		t.Fatalf("REST get: %d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/api/v1/decision/contexts/c1", tokB, "", nil); w.Code != 404 {
		t.Fatalf("cross-tenant read: %d", w.Code)
	}
	u := do(h, "GET", "/api/v1/decision/usage", tokA, "", nil)
	if u.Code != 200 || !strings.Contains(u.Body.String(), `"tenant_id":"alice"`) || !strings.Contains(u.Body.String(), `"tier":"desk"`) ||
		!strings.Contains(u.Body.String(), `"calls":2`) || !strings.Contains(u.Body.String(), `"mcp:tools/call"`) {
		t.Fatalf("usage: %d %s", u.Code, u.Body)
	}
	// Bob made exactly one call (the cross-tenant read above) and none of alice's.
	if ub := do(h, "GET", "/api/v1/decision/usage", tokB, "", nil); !strings.Contains(ub.Body.String(), `"calls":1`) || strings.Contains(ub.Body.String(), "tools/call") {
		t.Fatalf("bob sees alice's usage: %s", ub.Body)
	}
	// MCP over GET is not offered; unknown decision paths 404 from the decision mux.
	if w := do(h, "GET", "/mcp/decision", tokA, "", nil); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp/decision: %d", w.Code)
	}
	if w := do(h, "GET", "/api/v1/decision/nope", tokA, "", nil); w.Code != http.StatusNotFound {
		t.Fatalf("unknown path: %d", w.Code)
	}
}

func TestDecisionRateLimitOriginAndBodyCapOnMainServer(t *testing.T) {
	d := decisionCfg()
	d.Origins = []string{"https://console.example"}
	h := newTestRouter(t, d)
	// Sandbox bob: burst 5, then 429 with headers and a JSON-RPC error body.
	for i := 0; i < 5; i++ {
		if w := do(h, "POST", "/mcp/decision", tokB, ping, nil); w.Code != 200 {
			t.Fatalf("call %d: %d", i, w.Code)
		}
	}
	w := do(h, "POST", "/mcp/decision", tokB, ping, nil)
	if w.Code != 429 || w.Header().Get("Retry-After") == "" || w.Header().Get("X-RateLimit-Remaining") != "0" ||
		w.Header().Get("X-RateLimit-Limit") != "5" || w.Header().Get("X-RateLimit-Reset") == "" ||
		!strings.Contains(w.Body.String(), `"code":-32029`) || !strings.Contains(w.Body.String(), `"id":1`) {
		t.Fatalf("429: %d %v %s", w.Code, w.Header(), w.Body)
	}
	if w := do(h, "GET", "/api/v1/decision/agents/capacity", tokB, "", nil); w.Code != 429 {
		t.Fatalf("REST shares the bucket: %d", w.Code)
	}
	// Bob being throttled does not touch alice or the public routes.
	if w := do(h, "POST", "/mcp/decision", tokA, ping, nil); w.Code != 200 {
		t.Fatalf("alice throttled: %d", w.Code)
	}
	if w := do(h, "GET", "/healthz", "", "", nil); w.Code != 200 {
		t.Fatalf("healthz throttled: %d", w.Code)
	}
	// Origin allowlist applies to decision routes only.
	if w := do(h, "POST", "/mcp/decision", tokA, ping, map[string]string{"Origin": "https://evil.example"}); w.Code != 403 {
		t.Fatalf("origin: %d", w.Code)
	}
	if w := do(h, "POST", "/mcp/decision", tokA, ping, map[string]string{"Origin": "https://console.example"}); w.Code != 200 {
		t.Fatalf("allowed origin: %d", w.Code)
	}
	if w := do(h, "GET", "/healthz", "", "", map[string]string{"Origin": "https://evil.example"}); w.Code != 200 {
		t.Fatalf("origin check leaked onto healthz: %d", w.Code)
	}
	// 1 MiB body cap.
	if w := do(h, "POST", "/mcp/decision", tokA, strings.Repeat("x", (1<<20)+16), nil); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("body cap: %d", w.Code)
	}
}

func TestDecisionDailyQuotaFromStoredOverride(t *testing.T) {
	dir := t.TempDir()
	usage := filepath.Join(dir, "usage.jsonl")
	m, err := mcpdecision.OpenFileMeter(usage)
	if err != nil {
		t.Fatal(err)
	}
	one := int64(1)
	if err := m.SetQuota(mcpdecision.QuotaRow{TenantID: "alice", Tier: mcpdecision.TierDesk, DailyUnits: &one}); err != nil {
		t.Fatal(err)
	}
	m.Close()
	h := newTestRouter(t, DecisionConfig{Tokens: "alice:" + tokA, Store: "file", DataFile: filepath.Join(dir, "l.jsonl"), UsageFile: usage})
	kelly := `{"jsonrpc":"2.0","id":"q","method":"tools/call","params":{"name":"kelly_evaluate_decision","arguments":{"context_id":"x"}}}`
	w := do(h, "POST", "/mcp/decision", tokA, kelly, nil) // costs 2 against a 1-unit day
	if w.Code != 429 || !strings.Contains(w.Body.String(), `"reason":"quota"`) || w.Header().Get("X-RateLimit-Limit") != "1" {
		t.Fatalf("quota: %d %v %s", w.Code, w.Header(), w.Body)
	}
	if w := do(h, "GET", "/api/v1/decision/usage", tokA, "", nil); w.Code != 200 {
		t.Fatalf("usage must remain readable: %d", w.Code)
	}
}

func TestDecisionStoreSelection(t *testing.T) {
	dir := t.TempDir()
	bad := map[string]DecisionConfig{
		"unknown store":      {Tokens: "a:" + tokA, Store: "redis"},
		"file without data":  {Tokens: "a:" + tokA, Store: "file"},
		"memory with data":   {Tokens: "a:" + tokA, Store: "memory", DataFile: filepath.Join(dir, "x")},
		"postgres with data": {Tokens: "a:" + tokA, Store: "postgres", DataFile: filepath.Join(dir, "x")},
		"short token":        {Tokens: "a:short"},
		"bad default tier":   {Tokens: "a:" + tokA, DefaultTier: "gold"},
		"bad tier spec":      {Tokens: "a:" + tokA, Tiers: "a=gold"},
	}
	for name, d := range bad {
		db, _ := emptyDB()
		if h, err := newRouter(Config{Decision: d}, db); err == nil || h != nil {
			t.Errorf("%s accepted", name)
		}
	}

	// File store: ledger survives a second router built over the same file.
	d := DecisionConfig{Tokens: "alice:" + tokA, DataFile: filepath.Join(dir, "ledger.jsonl")}
	h := newTestRouter(t, d)
	mk := `{"context_id":"keep","product_vertical":"energy_ppa","bankroll_usd":7}`
	if w := do(h, "POST", "/api/v1/decision/contexts", tokA, mk, nil); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// The first router still holds the files open; reopening the same ledger in
	// a second process is what a restart does, and the file store allows it.
	h2 := newTestRouter(t, d)
	if w := do(h2, "GET", "/api/v1/decision/contexts/keep", tokA, "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"bankroll_usd":7`) {
		t.Fatalf("not persisted: %d %s", w.Code, w.Body)
	}
}

func TestDecisionPostgresStoreUsesMainPool(t *testing.T) {
	f := pgfake.New()
	wrote := map[string]int{}
	var seq int64
	var head string
	f.Handle("DESC LIMIT 1", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		if seq == 0 {
			return []string{"tenant_seq", "hash"}, nil, nil
		}
		return []string{"tenant_seq", "hash"}, [][]driver.Value{{seq, head}}, nil
	})
	f.Handle("INSERT INTO decision_events", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		seq, head = a[1].(int64), a[8].(string)
		wrote["events"]++
		return []string{"id"}, [][]driver.Value{{seq}}, nil
	})
	f.Handle("INSERT INTO decision_contexts", func(*pgfake.Tx, string, []driver.Value) ([]string, [][]driver.Value, error) {
		wrote["contexts"]++
		return nil, nil, nil
	})
	f.Handle("INSERT INTO decision_usage_events", func(*pgfake.Tx, string, []driver.Value) ([]string, [][]driver.Value, error) {
		wrote["usage"]++
		return nil, nil, nil
	})
	f.Handle("", func(*pgfake.Tx, string, []driver.Value) ([]string, [][]driver.Value, error) { return nil, nil, nil })
	h, err := newRouter(Config{Decision: DecisionConfig{Tokens: "alice:" + tokA, Store: "postgres"}}, f.Open())
	if err != nil {
		t.Fatal(err)
	}
	mk := `{"context_id":"pg","product_vertical":"cve_terminal","bankroll_usd":3}`
	if w := do(h, "POST", "/api/v1/decision/contexts", tokA, mk, nil); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if wrote["events"] != 1 || wrote["contexts"] != 1 || wrote["usage"] != 1 {
		t.Fatalf("PostgreSQL stores not used: %v", wrote)
	}
}

func TestLoadConfigReadsDecisionEnv(t *testing.T) {
	t.Setenv(mcpdecision.EnvTokens, "a:"+tokA)
	t.Setenv(mcpdecision.EnvOrigins, "https://one.example, https://two.example")
	t.Setenv(mcpdecision.EnvDefaultTier, "desk")
	t.Setenv(mcpdecision.EnvTiers, "a=enterprise")
	t.Setenv("BOUNTYSTASH_DECISION_STORE", " Postgres ")
	t.Setenv("BOUNTYSTASH_DECISION_DATA", "/tmp/ledger")
	t.Setenv("BOUNTYSTASH_DECISION_USAGE_DATA", "/tmp/usage")
	d := LoadConfig().Decision
	if !d.Enabled() || d.Tokens != "a:"+tokA || len(d.Origins) != 2 || d.Origins[1] != "https://two.example" ||
		d.DefaultTier != "desk" || d.Tiers != "a=enterprise" || d.Store != "postgres" || d.DataFile != "/tmp/ledger" || d.UsageFile != "/tmp/usage" {
		t.Fatalf("%+v", d)
	}
	t.Setenv(mcpdecision.EnvTokens, "  ")
	if LoadConfig().Decision.Enabled() {
		t.Fatal("blank tokens must disable the plane")
	}
}

func TestMainServerServesContextsListAndEnrichedFeeds(t *testing.T) {
	h := newTestRouter(t, DecisionConfig{Tokens: "alice:" + tokA, DefaultTier: "enterprise"})
	post := func(path, body string) *httptest.ResponseRecorder { return do(h, "POST", path, tokA, body, nil) }
	if w := post("/api/v1/decision/contexts", `{"context_id":"c1","product_vertical":"energy_ppa","bankroll_usd":1000}`); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	post("/api/v1/decision/contexts", `{"context_id":"c2","product_vertical":"cve_terminal","bankroll_usd":50}`)
	if w := post("/api/v1/decision/kelly/evaluate", `{"context_id":"c1","outcomes":[{"p":0.7,"r":1},{"p":0.3,"r":-0.5}],"sigma_p2":0}`); w.Code != 200 {
		t.Fatalf("evaluate: %d %s", w.Code, w.Body)
	}
	if w := post("/api/v1/decision/models/build", `{"context_id":"c1","traces":[{"score":0.6,"label":true},{"score":0.4,"label":false}]}`); w.Code != 200 {
		t.Fatalf("build: %d %s", w.Code, w.Body)
	}

	list := do(h, "GET", "/api/v1/decision/contexts", tokA, "", nil)
	if list.Code != 200 || !strings.Contains(list.Body.String(), `"id":"c1"`) || strings.Index(list.Body.String(), `"id":"c1"`) > strings.Index(list.Body.String(), `"id":"c2"`) ||
		!strings.Contains(list.Body.String(), `"has_verdict":true`) || !strings.Contains(list.Body.String(), `"has_model":true`) {
		t.Fatalf("list: %d %s", list.Code, list.Body)
	}
	if w := do(h, "GET", "/api/v1/decision/contexts?vertical=cve_terminal", tokA, "", nil); !strings.Contains(w.Body.String(), `"id":"c2"`) || strings.Contains(w.Body.String(), `"id":"c1"`) {
		t.Fatalf("filter: %s", w.Body)
	}
	if w := do(h, "GET", "/api/v1/decision/contexts?vertical=nope", tokA, "", nil); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid vertical: %d", w.Code)
	}
	if w := do(h, "GET", "/api/v1/decision/contexts", "", "", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("list without token: %d", w.Code)
	}
	if w := do(h, "GET", "/api/v1/decision/ledger?vertical=energy_ppa", tokA, "", nil); w.Code != 200 || strings.Contains(w.Body.String(), `"context_id":"c2"`) {
		t.Fatalf("ledger filter: %d %s", w.Code, w.Body)
	}
	for path, keys := range map[string][]string{
		"/api/v1/decision/ui/risk-frontier?context_id=c1":     {`"points"`, `"raw_kelly"`, `"ruin_barrier":1.9`, `"approved_budget_usd"`, `"product_vertical":"energy_ppa"`, `"rationale_hash"`},
		"/api/v1/decision/ui/reliability-curve?context_id=c1": {`"bins"`, `"model_digest"`, `"sigma_p2"`, `"ood_active"`, `"trace_count":2`, `"kind":"beta_binomial"`},
		"/api/v1/decision/ui/capacity-heatmap":                {`"cells":[]`},
	} {
		w := do(h, "GET", path, tokA, "", nil)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		for _, k := range keys {
			if !strings.Contains(w.Body.String(), k) {
				t.Errorf("%s missing %s in %s", path, k, w.Body)
			}
		}
	}
	// Non-decision routes are still untouched.
	if w := do(h, "GET", "/healthz", "", "", nil); w.Code != 200 || w.Body.String() != "ok" {
		t.Fatalf("healthz: %d", w.Code)
	}
}
