package decision

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	tokA = "alice-token-0123456789"
	tokB = "bob-token-0123456789abc"
	v1   = "/api/v1/decision"
)

type rig struct {
	h     http.Handler
	meter MeterStore
	clk   *clock
	lim   *Limiter
	logs  []string
}

func newRig(t *testing.T, meter MeterStore, tiers map[string]Tier) *rig {
	t.Helper()
	auth, err := ParseTokens("alice:" + tokA + ",bob:" + tokB)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{meter: meter, clk: newClock()}
	r.lim = NewLimiter(meter, TierSandbox, tiers)
	r.lim.Now = r.clk.Now
	h := &HTTP{Server: newServer(), Auth: auth, Limiter: r.lim, Meter: meter, Now: r.clk.Now,
		Logf: func(f string, a ...any) { r.logs = append(r.logs, fmt.Sprintf(f, a...)) }}
	r.h = h.Handler()
	return r
}

func (r *rig) do(method, path, tok, body string) *httptest.ResponseRecorder {
	return httpDo(r.h, method, path, tok, body, nil)
}

func (r *rig) usage(t *testing.T, tok, query string) usageResponse {
	t.Helper()
	w := r.do("GET", v1+"/usage"+query, tok, "")
	if w.Code != 200 {
		t.Fatalf("usage: %d %s", w.Code, w.Body)
	}
	var u usageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &u); err != nil {
		t.Fatal(err)
	}
	return u
}

const ping = `{"jsonrpc":"2.0","id":7,"method":"ping"}`

func TestRateLimit429HeadersAndJSONRPCShape(t *testing.T) {
	r := newRig(t, NewMemMeter(), nil) // sandbox: burst 5, 1 rps
	for i := 0; i < 5; i++ {
		w := r.do("POST", "/mcp/decision", tokA, ping)
		if w.Code != 200 || w.Header().Get("X-RateLimit-Limit") != "5" || w.Header().Get("X-RateLimit-Remaining") != strconv.Itoa(4-i) {
			t.Fatalf("call %d: %d %v", i, w.Code, w.Header())
		}
	}
	w := r.do("POST", "/mcp/decision", tokA, ping)
	if w.Code != 429 {
		t.Fatalf("status %d", w.Code)
	}
	hd := w.Header()
	if hd.Get("Retry-After") != "1" || hd.Get("X-RateLimit-Limit") != "5" || hd.Get("X-RateLimit-Remaining") != "0" {
		t.Fatalf("headers: %v", hd)
	}
	reset, err := strconv.ParseInt(hd.Get("X-RateLimit-Reset"), 10, 64)
	if err != nil || reset != r.clk.Now().Add(5*time.Second).Unix() {
		t.Fatalf("reset=%q want %d", hd.Get("X-RateLimit-Reset"), r.clk.Now().Add(5*time.Second).Unix())
	}
	var body struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   struct {
			Code    int            `json:"code"`
			Message string         `json:"message"`
			Data    map[string]any `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.JSONRPC != "2.0" || string(body.ID) != "7" || body.Error.Code != CodeRateLimited ||
		body.Error.Data["reason"] != "rate" || body.Error.Data["retry_after_seconds"].(float64) != 1 {
		t.Fatalf("body: %s", w.Body)
	}
	// A different tenant is unaffected.
	if w := r.do("POST", "/mcp/decision", tokB, ping); w.Code != 200 {
		t.Fatalf("bob throttled by alice: %d", w.Code)
	}
	// After the clock advances the bucket refills.
	r.clk.Add(time.Second)
	if w := r.do("POST", "/mcp/decision", tokA, ping); w.Code != 200 {
		t.Fatalf("no refill: %d", w.Code)
	}
	// REST routes use the same bucket and answer with a JSON error body.
	w = r.do("GET", v1+"/agents/capacity", tokA, "")
	if w.Code != 429 || !strings.Contains(w.Body.String(), `"reason":"rate"`) || w.Header().Get("Retry-After") == "" {
		t.Fatalf("rest 429: %d %s %v", w.Code, w.Body, w.Header())
	}
	// Unauthenticated requests never reach the limiter or create state.
	before := r.lim.Tracked()
	if w := r.do("POST", "/mcp/decision", "wrong-token-0123456789", ping); w.Code != 401 || r.lim.Tracked() != before {
		t.Fatalf("unauth: %d tracked %d->%d", w.Code, before, r.lim.Tracked())
	}
	// Rejected requests are not stored.
	u, _ := r.meter.Usage("alice", dayStart(r.clk.Now()), dayStart(r.clk.Now()).Add(24*time.Hour), 50)
	for _, e := range u.Recent {
		if e.StatusCode == 429 {
			t.Fatal("429 stored")
		}
	}
}

func dayStart(t time.Time) time.Time { s, _ := dayOf(t); return s }

func TestDailyQuota429OverMCPAndREST(t *testing.T) {
	m := NewMemMeter()
	daily := int64(6)
	m.SetQuota(QuotaRow{TenantID: "alice", Tier: TierDesk, DailyUnits: &daily})
	r := newRig(t, m, nil)
	build := `{"jsonrpc":"2.0","id":"x1","method":"tools/call","params":{"name":"decision_model_build","arguments":{"context_id":"nope"}}}`
	if w := r.do("POST", "/mcp/decision", tokA, build); w.Code != 200 { // cost 5, within 6
		t.Fatalf("first build: %d %s", w.Code, w.Body)
	}
	w := r.do("POST", "/mcp/decision", tokA, build)
	if w.Code != 429 || w.Header().Get("X-RateLimit-Limit") != "6" || w.Header().Get("X-RateLimit-Remaining") != "1" {
		t.Fatalf("quota 429: %d %v", w.Code, w.Header())
	}
	if ra, _ := strconv.Atoi(w.Header().Get("Retry-After")); ra != 12*3600 {
		t.Fatalf("retry-after=%d", ra)
	}
	if want := strconv.FormatInt(dayStart(r.clk.Now()).Add(24*time.Hour).Unix(), 10); w.Header().Get("X-RateLimit-Reset") != want {
		t.Fatalf("reset %s want %s", w.Header().Get("X-RateLimit-Reset"), want)
	}
	if !strings.Contains(w.Body.String(), `"reason":"quota"`) || !strings.Contains(w.Body.String(), `"id":"x1"`) {
		t.Fatalf("body: %s", w.Body)
	}
	if w := r.do("POST", v1+"/models/build", tokA, `{"context_id":"nope"}`); w.Code != 429 {
		t.Fatalf("REST quota: %d", w.Code)
	}
	// Cheap read still fits (1 unit) and usage is always readable.
	if w := r.do("GET", v1+"/agents/capacity", tokA, ""); w.Code != 200 {
		t.Fatalf("1-unit call: %d", w.Code)
	}
	u := r.usage(t, tokA, "")
	if u.Daily.Limit != 6 || u.Daily.Used != 6 || u.Daily.Remaining != 0 {
		t.Fatalf("daily: %+v", u.Daily)
	}
	if w := r.do("GET", v1+"/agents/capacity", tokA, ""); w.Code != 429 {
		t.Fatalf("exhausted: %d", w.Code)
	}
	if w := r.do("GET", v1+"/usage", tokA, ""); w.Code != 200 {
		t.Fatalf("usage must stay readable: %d", w.Code)
	}
	// Bob has the sandbox default of 1000 units.
	if w := r.do("POST", "/mcp/decision", tokB, build); w.Code != 200 {
		t.Fatalf("bob: %d", w.Code)
	}
}

func TestBatchAdmissionCountsItems(t *testing.T) {
	r := newRig(t, NewMemMeter(), nil)
	batch := `[` + strings.Repeat(ping+",", 5) + ping + `]` // 6 items > burst 5: charged burst, allowed
	if w := r.do("POST", "/mcp/decision", tokA, batch); w.Code != 200 || w.Header().Get("X-RateLimit-Remaining") != "0" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	w := r.do("POST", "/mcp/decision", tokA, batch)
	if w.Code != 429 {
		t.Fatalf("%d", w.Code)
	}
	var e struct{ ID json.RawMessage }
	json.Unmarshal(w.Body.Bytes(), &e)
	if string(e.ID) != "null" {
		t.Fatalf("batch rejection id=%s", e.ID)
	}
}

func TestUsageEndpointAccuracyAndMetering(t *testing.T) {
	r := newRig(t, NewMemMeter(), map[string]Tier{"alice": TierDesk})
	mk := r.do("POST", v1+"/contexts", tokA, `{"context_id":"c1","product_vertical":"energy_ppa","bankroll_usd":1000}`)
	if mk.Code != 200 {
		t.Fatal(mk.Body)
	}
	r.clk.Add(1500 * time.Millisecond)
	if w := r.do("POST", v1+"/kelly/evaluate", tokA, `{"context_id":"c1","p":0.6,"win_multiple":1,"loss_multiple":1}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if w := r.do("POST", v1+"/kelly/evaluate", tokA, `{"context_id":"c1","p":0.6,"win_multiple":-1,"loss_multiple":1}`); w.Code != 422 {
		t.Fatal(w.Code)
	}
	if w := r.do("GET", v1+"/contexts/c1", tokA, ""); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := r.do("GET", v1+"/contexts/missing", tokA, ""); w.Code != 404 {
		t.Fatal(w.Code)
	}
	// MCP calls: metered tools/call and resources/read; ping and initialize are not.
	mcpCall := func(body string) { r.do("POST", "/mcp/decision", tokA, body) }
	mcpCall(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	mcpCall(ping)
	mcpCall(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"workflow_context_sculpt","arguments":{"context_id":"c1","action":"snapshot"}}}`)
	mcpCall(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"kelly_evaluate_decision","arguments":{"context_id":"c1","p":2,"win_multiple":1,"loss_multiple":1}}}`)
	mcpCall(`{"jsonrpc":"2.0","id":4,"method":"resources/read","params":{"uri":"bountystash://contexts/c1"}}`)
	mcpCall(`[{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"subagent_bandwidth_estimate","arguments":{"task_class":"k","t_sla_seconds":10,"agents":[{"id":"a","r_tok":10,"w_eff":1000}]}}},{"jsonrpc":"2.0","method":"notifications/initialized"}]`)

	u := r.usage(t, tokA, "?recent=50")
	// REST: contexts(1)+kelly(2)+kelly(2)+get(1)+get(1) = 7; MCP: sculpt(1)+kelly(2)+resource(1)+bandwidth(1) = 5.
	if u.TenantID != "alice" || u.Tier != TierDesk || u.Limits != tierLimits[TierDesk] {
		t.Fatalf("identity: %+v", u)
	}
	if u.Totals.Calls != 9 || u.Totals.CostUnits != 12 {
		t.Fatalf("totals: %+v", u.Totals)
	}
	if u.Daily.Limit != 50000 || u.Daily.Used != 12 || u.Daily.Remaining != 49988 || !u.Daily.ResetsAt.Equal(u.Period.To) {
		t.Fatalf("daily: %+v", u.Daily)
	}
	byKey := map[string]OpTotal{}
	for _, o := range u.ByOperation {
		byKey[o.Operation+"|"+o.ToolName] = o
	}
	checks := map[string]OpTotal{
		"rest:workflow_context_sculpt|workflow_context_sculpt": {"rest:workflow_context_sculpt", "workflow_context_sculpt", 1, 1, 0},
		"rest:kelly_evaluate_decision|kelly_evaluate_decision": {"rest:kelly_evaluate_decision", "kelly_evaluate_decision", 2, 4, 1},
		"rest:contexts.get|":                           {"rest:contexts.get", "", 2, 2, 1},
		"mcp:tools/call|kelly_evaluate_decision":       {"mcp:tools/call", "kelly_evaluate_decision", 1, 2, 1},
		"mcp:tools/call|workflow_context_sculpt":       {"mcp:tools/call", "workflow_context_sculpt", 1, 1, 0},
		"mcp:tools/call|subagent_bandwidth_estimate":   {"mcp:tools/call", "subagent_bandwidth_estimate", 1, 1, 0},
		"mcp:resources/read|bountystash://contexts/c1": {"mcp:resources/read", "bountystash://contexts/c1", 1, 1, 0},
	}
	for k, want := range checks {
		if byKey[k] != want {
			t.Errorf("%s: %+v want %+v", k, byKey[k], want)
		}
	}
	if _, ok := byKey["mcp:ping|"]; ok || len(u.ByOperation) != len(checks) {
		t.Fatalf("unexpected operations: %+v", u.ByOperation)
	}
	for _, e := range u.Recent {
		if e.TenantID != "alice" || e.Tier != TierDesk || e.LatencyMS < 0 || e.RecordedAt.IsZero() {
			t.Fatalf("event: %+v", e)
		}
		if e.ToolName == "kelly_evaluate_decision" && e.Vertical != "energy_ppa" {
			t.Fatalf("vertical missing: %+v", e)
		}
	}
	// Bob sees none of it, and usage output respects tenant scoping.
	if ub := r.usage(t, tokB, ""); ub.Totals.Calls != 0 || ub.Tier != TierSandbox || len(ub.Recent) != 0 {
		t.Fatalf("bob: %+v", ub)
	}
	// The earlier usage call is itself metered at cost 0.
	if u2 := r.usage(t, tokA, "?recent=1"); u2.Totals.Calls != 10 || u2.Totals.CostUnits != 12 || len(u2.Recent) != 1 || u2.Recent[0].Operation != "rest:usage" {
		t.Fatalf("second read: %+v", u2.Totals)
	}
	if w := r.do("GET", v1+"/usage?recent=999", tokA, ""); w.Code != 422 {
		t.Fatalf("recent bound: %d", w.Code)
	}
	if w := r.do("GET", v1+"/usage", "", ""); w.Code != 401 {
		t.Fatalf("usage unauth: %d", w.Code)
	}
}

func TestMeteringPersistsAndQuotaSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	m, err := OpenFileMeter(path)
	if err != nil {
		t.Fatal(err)
	}
	daily := int64(10)
	m.SetQuota(QuotaRow{TenantID: "alice", Tier: TierDesk, DailyUnits: &daily})
	r := newRig(t, m, nil)
	build := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"decision_model_build","arguments":{"context_id":"c"}}}`
	for i := 0; i < 2; i++ { // 2 x 5 units
		if w := r.do("POST", "/mcp/decision", tokA, build); w.Code != 200 {
			t.Fatalf("call %d: %d", i, w.Code)
		}
	}
	m.Close()

	m2, err := OpenFileMeter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	r2 := newRig(t, m2, nil)
	r2.clk.t = r.clk.Now() // same day
	if w := r2.do("POST", "/mcp/decision", tokA, build); w.Code != 429 {
		t.Fatalf("restarted limiter forgot usage: %d", w.Code)
	}
	if u := r2.usage(t, tokA, ""); u.Totals.CostUnits != 10 || u.Daily.Remaining != 0 || u.Limits.DailyUnits != 10 {
		t.Fatalf("persisted usage: %+v", u)
	}
}

func TestNoLimiterNoMeterKeepsOldBehaviour(t *testing.T) {
	auth, _ := ParseTokens("alice:" + tokA)
	h := (&HTTP{Server: newServer(), Auth: auth}).Handler()
	for i := 0; i < 50; i++ {
		w := httpDo(h, "POST", "/mcp/decision", tokA, ping, nil)
		if w.Code != 200 || w.Header().Get("X-RateLimit-Limit") != "" {
			t.Fatalf("%d %v", w.Code, w.Header())
		}
	}
	if w := httpDo(h, "GET", v1+"/usage", tokA, "", nil); w.Code != 404 {
		t.Fatalf("usage without meter: %d", w.Code)
	}
}

type failingMeter struct{ MeterStore }

func (failingMeter) Record(UsageEvent) error { return fmt.Errorf("meter down") }

func TestMeterFailureDoesNotFailRequest(t *testing.T) {
	r := newRig(t, failingMeter{NewMemMeter()}, nil)
	if w := r.do("GET", v1+"/agents/capacity", tokA, ""); w.Code != 200 {
		t.Fatalf("%d", w.Code)
	}
	if len(r.logs) == 0 || !strings.Contains(r.logs[0], "record failed") {
		t.Fatalf("logs: %v", r.logs)
	}
}

func TestRPCStatusMapping(t *testing.T) {
	cases := map[string]int{
		`{"result":{}}`: 200, `{"result":{"isError":true}}`: 404, `{"error":{"code":-32602}}`: 422,
		`{"error":{"code":-32601}}`: 404, `{"error":{"code":-32002}}`: 404, `{"error":{"code":-32700}}`: 400,
		`{"error":{"code":-32603}}`: 500, `nonsense`: 500,
	}
	for in, want := range cases {
		if got := rpcStatus(json.RawMessage(in)); got != want {
			t.Errorf("%s => %d want %d", in, got, want)
		}
	}
	if len(classifyMCP([]byte(`{bad`))) != 1 || len(classifyMCP([]byte(`[{bad`))) != 0 || len(classifyMCP(nil)) != 0 {
		t.Error("classify leniency")
	}
}
