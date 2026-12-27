package decision

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/shaoyanji/bountystash/internal/decision/bandwidth"
	"github.com/shaoyanji/bountystash/internal/decision/workflow"
)

// feedRig serves one Server to two tenants without rate limiting.
type feedRig struct {
	s      *Server
	alice  http.Handler
	bob    http.Handler
	tenant string
}

func newFeedRig() *feedRig {
	s := newServer()
	return &feedRig{s: s, tenant: "alice",
		alice: (&HTTP{Server: s, Auth: StaticAuth("alice")}).Handler(),
		bob:   (&HTTP{Server: s, Auth: StaticAuth("bob")}).Handler()}
}

func (f *feedRig) get(t *testing.T, h http.Handler, path string) (int, map[string]any, string) {
	t.Helper()
	w := httpDo(h, "GET", path, "x", "", nil)
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	return w.Code, m, w.Body.String()
}

func (f *feedRig) must(t *testing.T, path string) (map[string]any, string) {
	t.Helper()
	code, m, raw := f.get(t, f.alice, path)
	if code != 200 {
		t.Fatalf("GET %s: %d %s", path, code, raw)
	}
	return m, raw
}

func (f *feedRig) ctx(t *testing.T, id, vertical string, extra string) {
	t.Helper()
	mustCall(t, f.s, "alice", "workflow_context_sculpt",
		fmt.Sprintf(`{"context_id":%q,"product_vertical":%q,"bankroll_usd":10000%s}`, id, vertical, extra))
}

const strongEdge = `{"context_id":"%s","outcomes":[{"p":0.7,"r":1},{"p":0.3,"r":-0.5}],"sigma_p2":0}`

func ids(t *testing.T, m map[string]any) []string {
	t.Helper()
	list, ok := m["contexts"].([]any)
	if !ok {
		t.Fatalf("contexts is not an array: %v", m["contexts"])
	}
	var out []string
	for _, c := range list {
		out = append(out, c.(map[string]any)["id"].(string))
	}
	return out
}

func TestContextsListEmptyPopulatedSortedFilteredIsolated(t *testing.T) {
	f := newFeedRig()
	m, raw := f.must(t, "/api/v1/decision/contexts")
	if !strings.Contains(raw, `"contexts":[]`) || len(ids(t, m)) != 0 {
		t.Fatalf("empty list must be []: %s", raw)
	}
	f.ctx(t, "c-b", "energy_ppa", "")
	f.ctx(t, "c-c", "cve_terminal", "")
	f.ctx(t, "c-a", "cve_terminal", `,"linked_cve_id":"CVE-2024-12345","linked_work_id":"123e4567-e89b-12d3-a456-426614174000"`)
	m, raw = f.must(t, "/api/v1/decision/contexts")
	if got := strings.Join(ids(t, m), ","); got != "c-a,c-b,c-c" {
		t.Fatalf("order: %s", got)
	}
	list := m["contexts"].([]any)
	a, b := list[0].(map[string]any), list[1].(map[string]any)
	if a["product_vertical"] != "cve_terminal" || a["bankroll_usd"].(float64) != 10000 || a["version"].(float64) != 1 ||
		len(a["content_sha256"].(string)) != 64 || a["linked_cve_id"] != "CVE-2024-12345" || a["linked_work_id"] != "123e4567-e89b-12d3-a456-426614174000" ||
		a["has_model"] != false || a["has_verdict"] != false || a["updated_at"] == "" {
		t.Fatalf("summary: %v", a)
	}
	for _, k := range []string{"linked_work_id", "linked_cve_id", "model_digest", "latest_decision"} {
		if _, ok := b[k]; ok {
			t.Errorf("%s must be omitted when empty", k)
		}
	}
	if m2, _ := f.must(t, "/api/v1/decision/contexts?vertical=cve_terminal"); strings.Join(ids(t, m2), ",") != "c-a,c-c" {
		t.Fatalf("filter: %v", ids(t, m2))
	}
	if m2, _ := f.must(t, "/api/v1/decision/contexts?vertical=eval_pipeline"); len(ids(t, m2)) != 0 {
		t.Fatal("filter with no matches")
	}
	if m2, _ := f.must(t, "/api/v1/decision/contexts?vertical="); len(ids(t, m2)) != 3 {
		t.Fatal("empty vertical means no filter")
	}
	for _, bad := range []string{"bogus", "CVE_TERMINAL", "cve_terminal,energy_ppa"} {
		if code, _, body := f.get(t, f.alice, "/api/v1/decision/contexts?vertical="+bad); code != 422 {
			t.Errorf("vertical=%s: %d %s", bad, code, body)
		}
	}
	// Tenant isolation.
	if code, mb, raw := f.get(t, f.bob, "/api/v1/decision/contexts"); code != 200 || len(ids(t, mb)) != 0 || !strings.Contains(raw, `"contexts":[]`) {
		t.Fatalf("bob sees %s", raw)
	}
	mustCall(t, f.s, "bob", "workflow_context_sculpt", `{"context_id":"c-a","product_vertical":"work_queue","bankroll_usd":1}`)
	if _, mb, _ := f.get(t, f.bob, "/api/v1/decision/contexts"); len(ids(t, mb)) != 1 {
		t.Fatal("bob list")
	}
	if m3, _ := f.must(t, "/api/v1/decision/contexts?vertical=cve_terminal"); len(ids(t, m3)) != 2 {
		t.Fatal("alice list changed by bob")
	}
	if code, _, _ := httpStatus(f.alice, "POST", "/api/v1/decision/contexts"); code == 405 {
		t.Fatal("POST /contexts must still create")
	}
}

func httpStatus(h http.Handler, method, path string) (int, string, error) {
	w := httpDo(h, method, path, "x", `{"context_id":"post-ok","product_vertical":"work_queue","bankroll_usd":1}`, nil)
	return w.Code, w.Body.String(), nil
}

func TestContextsListReportsModelAndVerdictState(t *testing.T) {
	f := newFeedRig()
	f.ctx(t, "c1", "cve_terminal", "")
	f.ctx(t, "c2", "cve_terminal", "")
	mustCall(t, f.s, "alice", "decision_model_build", fmt.Sprintf(`{"context_id":"c1","traces":%s}`, traces(40)))
	mustCall(t, f.s, "alice", "kelly_evaluate_decision", fmt.Sprintf(strongEdge, "c1"))
	m, _ := f.must(t, "/api/v1/decision/contexts")
	c1, c2 := m["contexts"].([]any)[0].(map[string]any), m["contexts"].([]any)[1].(map[string]any)
	if c1["has_model"] != true || len(c1["model_digest"].(string)) != 64 || c1["has_verdict"] != true || c1["latest_decision"] == nil {
		t.Fatalf("c1: %v", c1)
	}
	if c2["has_model"] != false || c2["has_verdict"] != false {
		t.Fatalf("c2: %v", c2)
	}
	// A context update bumps version and keeps model/verdict flags.
	mustCall(t, f.s, "alice", "workflow_context_sculpt", `{"context_id":"c1","bankroll_usd":5}`)
	m, _ = f.must(t, "/api/v1/decision/contexts")
	if c1 = m["contexts"].([]any)[0].(map[string]any); c1["version"].(float64) != 2 || c1["bankroll_usd"].(float64) != 5 || c1["has_model"] != true {
		t.Fatalf("after update: %v", c1)
	}
}

func TestContextsListIsMeteredAsRead(t *testing.T) {
	r := newRig(t, NewMemMeter(), map[string]Tier{"alice": TierDesk})
	if w := r.do("GET", v1+"/contexts", tokA, ""); w.Code != 200 {
		t.Fatalf("%d", w.Code)
	}
	if w := r.do("GET", v1+"/contexts?vertical=nope", tokA, ""); w.Code != 422 {
		t.Fatalf("%d", w.Code)
	}
	if w := r.do("GET", v1+"/contexts", ""+"", ""); w.Code != 401 {
		t.Fatalf("unauthenticated list: %d", w.Code)
	}
	u := r.usage(t, tokA, "")
	var op *OpTotal
	for i := range u.ByOperation {
		if u.ByOperation[i].Operation == "rest:contexts.list" {
			op = &u.ByOperation[i]
		}
	}
	if op == nil || op.Calls != 2 || op.Units != 2 || op.Errors != 1 {
		t.Fatalf("metering: %+v", u.ByOperation)
	}
	// Shares the bucket: sandbox bob (burst 5) is throttled by repeated lists.
	var last int
	for i := 0; i < 6; i++ {
		last = r.do("GET", v1+"/contexts", tokB, "").Code
	}
	if last != 429 {
		t.Fatalf("list not rate limited: %d", last)
	}
}

func TestLedgerVerticalFilter(t *testing.T) {
	f := newFeedRig()
	f.ctx(t, "cve1", "cve_terminal", "")
	f.ctx(t, "ppa1", "energy_ppa", "")
	mustCall(t, f.s, "alice", "outcome_record_feedback", `{"context_id":"cve1","score":0.5,"label":true}`)
	mustCall(t, f.s, "alice", "outcome_record_feedback", `{"context_id":"ppa1","score":0.5,"label":false}`)
	count := func(q string) (int, map[string]bool) {
		m, _ := f.must(t, "/api/v1/decision/ledger"+q)
		seen := map[string]bool{}
		for _, e := range m["events"].([]any) {
			seen[e.(map[string]any)["context_id"].(string)] = true
		}
		return len(m["events"].([]any)), seen
	}
	if n, _ := count(""); n != 4 {
		t.Fatalf("unfiltered %d", n)
	}
	if n, seen := count("?vertical=cve_terminal"); n != 2 || !seen["cve1"] || seen["ppa1"] {
		t.Fatalf("cve filter: %d %v", n, seen)
	}
	if n, _ := count("?vertical=eval_pipeline"); n != 0 {
		t.Fatalf("empty filter: %d", n)
	}
	// context_id, after and limit keep their meaning alongside the filter.
	if n, _ := count("?vertical=energy_ppa&context_id=ppa1"); n != 2 {
		t.Fatalf("ctx+vertical: %d", n)
	}
	if n, _ := count("?vertical=cve_terminal&context_id=ppa1"); n != 0 {
		t.Fatalf("mismatched ctx+vertical: %d", n)
	}
	if n, _ := count("?vertical=cve_terminal&limit=1"); n != 1 {
		t.Fatalf("limit: %d", n)
	}
	m, _ := f.must(t, "/api/v1/decision/ledger?vertical=cve_terminal&after=1")
	if evs := m["events"].([]any); len(evs) != 1 || evs[0].(map[string]any)["tenant_seq"].(float64) != 3 {
		t.Fatalf("after: %v", evs)
	}
	if code, _, _ := f.get(t, f.alice, "/api/v1/decision/ledger?vertical=bogus"); code != 422 {
		t.Fatalf("invalid vertical: %d", code)
	}
	if code, _, _ := f.get(t, f.alice, "/api/v1/decision/ledger?vertical=cve_terminal&context_id=missing"); code != 404 {
		t.Fatalf("missing context: %d", code)
	}
	if code, mb, _ := f.get(t, f.bob, "/api/v1/decision/ledger?vertical=cve_terminal"); code != 200 || len(mb["events"].([]any)) != 0 {
		t.Fatalf("bob ledger: %d %v", code, mb)
	}
}

func TestRiskFrontierEnrichedFields(t *testing.T) {
	f := newFeedRig()
	f.ctx(t, "c1", "energy_ppa", "")
	mustCall(t, f.s, "alice", "workflow_context_sculpt", `{"context_id":"c1","risk_policy":{"f_max":0.25,"lambda_frac":0.5,"eps_ruin":0.05,"alpha":0.95,"d_max":0.5,"eta_tail":0.1,"eta_skew":0.25,"eta_epistemic":4,"human_approval_usd":500,"token_ceiling":1000,"min_fraction":0.0001,"escalate_shrink":0.2}}`)
	v1 := mustCall(t, f.s, "alice", "kelly_evaluate_decision", fmt.Sprintf(strongEdge, "c1"))["verdict"].(map[string]any)
	m, raw := f.must(t, "/api/v1/decision/ui/risk-frontier?context_id=c1")
	// Original contract is intact.
	for _, k := range []string{"points", "raw_kelly", "adjusted_kelly", "d_max", "f_max", "decision"} {
		if _, ok := m[k]; !ok {
			t.Errorf("legacy key %s missing", k)
		}
	}
	if len(m["points"].([]any)) != 41 || m["d_max"].(float64) != 0.5 || m["f_max"].(float64) != 0.25 || m["decision"] != v1["decision"] {
		t.Fatalf("legacy values: %s", raw)
	}
	if _, ok := m["model_digest"]; ok {
		t.Error("model_digest must be omitted before a model exists")
	}
	same := map[string]string{"raw_kelly": "raw_kelly", "adjusted_kelly": "adjusted_kelly", "optimal_kelly": "optimal_kelly", "shrink_factor": "shrink_factor",
		"expected_log_growth": "expected_log_growth", "cvar95": "cvar95", "approved_budget_usd": "approved_budget_usd", "approved_token_budget": "approved_token_budget",
		"binding_constraint": "binding_constraint", "ruin_margin": "ruin_margin", "skewness": "skewness", "excess_kurtosis": "excess_kurtosis", "rationale_hash": "rationale_hash"}
	for feed, verdict := range same {
		if fmt.Sprint(m[feed]) != fmt.Sprint(v1[verdict]) {
			t.Errorf("%s = %v, verdict %s = %v", feed, m[feed], verdict, v1[verdict])
		}
	}
	if m["context_id"] != "c1" || m["product_vertical"] != "energy_ppa" || m["bankroll_usd"].(float64) != 10000 ||
		m["human_approval_usd"].(float64) != 500 || m["eps_ruin"].(float64) != 0.05 || m["rationale_hash"] == "" {
		t.Fatalf("context fields: %s", raw)
	}
	// (1 - 0.05) / |-0.5|
	if rb, ok := m["ruin_barrier"].(float64); !ok || math.Abs(rb-1.9) > 1e-12 {
		t.Fatalf("ruin_barrier: %v", m["ruin_barrier"])
	}
	if m["approved_budget_usd"].(float64) <= 0 {
		t.Fatalf("expected a budget: %s", raw)
	}
	// No losing outcome: no ruin barrier key at all.
	mustCall(t, f.s, "alice", "kelly_evaluate_decision", `{"context_id":"c1","outcomes":[{"p":0.5,"r":1},{"p":0.5,"r":2}],"sigma_p2":0}`)
	if _, raw2 := f.must(t, "/api/v1/decision/ui/risk-frontier?context_id=c1"); strings.Contains(raw2, "ruin_barrier") {
		t.Fatalf("ruin_barrier present without a loss: %s", raw2)
	}
	// With a model the digest is reported.
	mustCall(t, f.s, "alice", "decision_model_build", fmt.Sprintf(`{"context_id":"c1","traces":%s}`, traces(40)))
	mustCall(t, f.s, "alice", "kelly_evaluate_decision", fmt.Sprintf(strongEdge, "c1"))
	m, _ = f.must(t, "/api/v1/decision/ui/risk-frontier?context_id=c1")
	lm, _ := f.s.Engine.LatestModel("alice", "c1")
	if m["model_digest"] != lm.Digest {
		t.Fatalf("model_digest %v want %s", m["model_digest"], lm.Digest)
	}
	// Errors keep their status codes.
	if code, _, _ := f.get(t, f.alice, "/api/v1/decision/ui/risk-frontier?context_id=none"); code != 404 {
		t.Fatalf("missing: %d", code)
	}
	f.ctx(t, "noverdict", "work_queue", "")
	if code, _, _ := f.get(t, f.alice, "/api/v1/decision/ui/risk-frontier?context_id=noverdict"); code != 404 {
		t.Fatalf("no verdict: %d", code)
	}
	if code, _, _ := f.get(t, f.bob, "/api/v1/decision/ui/risk-frontier?context_id=c1"); code != 404 {
		t.Fatalf("cross-tenant: %d", code)
	}
}

func TestReliabilityCurveEnrichedFields(t *testing.T) {
	f := newFeedRig()
	f.ctx(t, "c1", "eval_pipeline", "")
	if code, _, _ := f.get(t, f.alice, "/api/v1/decision/ui/reliability-curve?context_id=c1"); code != 404 {
		t.Fatalf("no model: %d", code)
	}
	b := mustCall(t, f.s, "alice", "decision_model_build", fmt.Sprintf(`{"context_id":"c1","query_features":[50,50],"traces":%s}`, traces(60)))
	m, raw := f.must(t, "/api/v1/decision/ui/reliability-curve?context_id=c1")
	for _, k := range []string{"method", "bins", "ece_raw", "ece_calibrated", "brier_raw", "brier_calibrated", "n", "model_digest"} {
		if _, ok := m[k]; !ok {
			t.Errorf("legacy key %s missing", k)
		}
	}
	if m["method"] != "isotonic" || m["n"].(float64) != 60 || m["model_digest"] != b["digest"] || len(m["bins"].([]any)) != 10 {
		t.Fatalf("legacy values: %s", raw)
	}
	pol := b["policy"].(map[string]any)
	met := b["metrics"].(map[string]any)
	if m["context_id"] != "c1" || m["product_vertical"] != "eval_pipeline" || m["kind"] != "beta_binomial" ||
		m["sigma_p2"] != pol["sigma_p2"] || m["posterior_mean"] != pol["posterior_mean"] || m["base_rate"] != met["base_rate"] ||
		m["trace_count"].(float64) != 60 || m["n_min"].(float64) != 30 || m["ood_threshold"].(float64) != 3 {
		t.Fatalf("model fields: %s", raw)
	}
	if m["ood_active"] != true || m["ood_distance"].(float64) <= 3 {
		t.Fatalf("OOD not reported: %s", raw)
	}
	// In-distribution query: OOD off, sigma smaller.
	mustCall(t, f.s, "alice", "decision_model_build", fmt.Sprintf(`{"context_id":"c1","query_features":[2,1]}`))
	m2, _ := f.must(t, "/api/v1/decision/ui/reliability-curve?context_id=c1")
	if m2["ood_active"] != false || m2["sigma_p2"].(float64) >= m["sigma_p2"].(float64) {
		t.Fatalf("in-distribution: %v %v", m2["ood_active"], m2["sigma_p2"])
	}
	// Small sample: n_min inflation reported as OOD-active.
	f.ctx(t, "small", "work_queue", "")
	mustCall(t, f.s, "alice", "decision_model_build", fmt.Sprintf(`{"context_id":"small","traces":%s}`, traces(5)))
	if ms, _ := f.must(t, "/api/v1/decision/ui/reliability-curve?context_id=small"); ms["ood_active"] != true || ms["method"] != "temperature" {
		t.Fatalf("small: %v", ms)
	}
	if code, _, _ := f.get(t, f.bob, "/api/v1/decision/ui/reliability-curve?context_id=c1"); code != 404 {
		t.Fatalf("cross-tenant: %d", code)
	}
}

func cellOf(t *testing.T, m map[string]any, agent, class string) map[string]any {
	t.Helper()
	for _, c := range m["cells"].([]any) {
		cm := c.(map[string]any)
		if cm["agent_id"] == agent && cm["task_class"] == class {
			return cm
		}
	}
	t.Fatalf("no cell %s/%s in %v", agent, class, m["cells"])
	return nil
}

const goodTel = `"telemetry":{"accuracy":0.9,"grounding":0.9,"hallucination":0.05,"retry":0.05,"ece":0.05}`

func delegateJSON(class string, iReq float64, overhead string, rho float64, queue int) string {
	return fmt.Sprintf(`{"context_id":"c1","task_class":%q,"i_req_bits":%v,"t_sla_seconds":60,%s
		"self":{"id":"orch","tier":"t0","r_tok":10,"w_eff":100000,"telemetry":{"accuracy":0.6,"grounding":0.6,"hallucination":0.2,"retry":0.1,"ece":0.1}},
		"candidates":[{"id":"fast","tier":"t1","r_tok":200,"w_eff":100000,"rho_ctx":%v,"queue_depth":%d,"cost_per_unit":0.5},
		              {"id":"slow","tier":"t2","r_tok":120,"w_eff":100000,"cost_per_unit":0.2}]}`, class, iReq, overhead, rho, queue)
}

func TestCapacityHeatmapTelemetryOnlyThenPlans(t *testing.T) {
	f := newFeedRig()
	f.ctx(t, "c1", "cve_terminal", "")
	for _, a := range []string{"fast", "slow"} {
		mustCall(t, f.s, "alice", "outcome_record_feedback", fmt.Sprintf(`{"context_id":"c1","agent_id":%q,"task_class":"triage",%s}`, a, goodTel))
	}
	// State 1: telemetry only. Cells keep their original shape and there is no latest_plan.
	m, raw := f.must(t, "/api/v1/decision/ui/capacity-heatmap")
	cell := cellOf(t, m, "fast", "triage")
	for _, k := range []string{"agent_id", "task_class", "telemetry", "snr", "bits_per_token"} {
		if _, ok := cell[k]; !ok {
			t.Errorf("legacy cell key %s missing", k)
		}
	}
	for _, k := range []string{"tier", "bandwidth_tok_per_s", "capacity_bits_per_s", "rho_ctx", "queue_depth", "allocation_effort", "allocation_share_bits", "allocation_rate_bits_per_s", "allocation_cost_usd"} {
		if _, ok := cell[k]; ok {
			t.Errorf("telemetry-only cell has %s", k)
		}
	}
	if strings.Contains(raw, "latest_plan") || len(m["cells"].([]any)) != 2 {
		t.Fatalf("telemetry-only: %s", raw)
	}
	// Empty tenant: cells is [] and nothing else.
	if _, rawBob := func() (int, string) { c, _, r := f.get(t, f.bob, "/api/v1/decision/ui/capacity-heatmap"); return c, r }(); strings.TrimSpace(rawBob) != `{"cells":[]}` {
		t.Fatalf("bob: %s", rawBob)
	}

	// A plan needs a verdict with a budget.
	if _, rerr, _ := call(t, f.s, "alice", "subagent_delegate_plan", delegateJSON("triage", 3000, "", 0, 0)); rerr == nil {
		t.Fatal("plan without verdict accepted")
	}
	mustCall(t, f.s, "alice", "kelly_evaluate_decision", fmt.Sprintf(strongEdge, "c1"))
	plan := mustCall(t, f.s, "alice", "subagent_delegate_plan", delegateJSON("triage", 3000, `"overhead":{"handoff_bits_per_s":1,"cross_talk_bits_per_s":1},`, 0.2, 2))
	if plan["task_class"] != "triage" || len(plan["agent_snapshots"].([]any)) != 3 || plan["plan"].(map[string]any)["mode"] != "DELEGATE" {
		t.Fatalf("plan result: %v", plan)
	}
	m, raw = f.must(t, "/api/v1/decision/ui/capacity-heatmap")
	cell = cellOf(t, m, "fast", "triage")
	if cell["tier"] != "t1" || cell["rho_ctx"].(float64) != 0.2 || cell["queue_depth"].(float64) != 2 {
		t.Fatalf("fast cell: %v", cell)
	}
	wantB := 80.0 // min(200/2, 100000/60) * (1-0.2)
	if math.Abs(cell["bandwidth_tok_per_s"].(float64)-wantB) > 1e-9 {
		t.Fatalf("B=%v want %v", cell["bandwidth_tok_per_s"], wantB)
	}
	wantC := wantB * math.Log2(1+cell["snr"].(float64))
	if math.Abs(cell["capacity_bits_per_s"].(float64)-wantC) > 1e-6 {
		t.Fatalf("C=%v want %v", cell["capacity_bits_per_s"], wantC)
	}
	for _, k := range []string{"allocation_effort", "allocation_share_bits", "allocation_rate_bits_per_s", "allocation_cost_usd"} {
		if cell[k].(float64) <= 0 {
			t.Errorf("%s = %v", k, cell[k])
		}
	}
	lp := m["latest_plan"].(map[string]any)
	if lp["context_id"] != "c1" || lp["task_class"] != "triage" || lp["mode"] != "DELEGATE" || lp["coord_guard"] != "ACCEPT" ||
		lp["at"] == "" || lp["kelly_decision"] == nil || lp["effective_budget_usd"].(float64) <= 0 || lp["kelly_budget_usd"].(float64) < lp["effective_budget_usd"].(float64) ||
		lp["fanout"].(float64) < 1 || lp["net_capacity_bits_per_s"].(float64) < lp["c_req_bits_per_s"].(float64) ||
		lp["total_cost_usd"].(float64) <= 0 || len(lp["allocations"].([]any)) == 0 || lp["reason"] == "" ||
		lp["c_self_bits_per_s"] == nil || lp["gross_capacity_bits_per_s"] == nil || lp["coordination_loss_bits_per_s"] == nil {
		t.Fatalf("latest_plan: %v", lp)
	}

	// A LOCAL plan: guard says LOCAL, allocations is [] and cells keep the last allocation they had.
	mustCall(t, f.s, "alice", "subagent_delegate_plan", delegateJSON("triage", 10, "", 0.2, 2))
	m, raw = f.must(t, "/api/v1/decision/ui/capacity-heatmap")
	lp = m["latest_plan"].(map[string]any)
	if lp["mode"] != "LOCAL" || lp["coord_guard"] != "LOCAL" || !strings.Contains(raw, `"allocations":[]`) {
		t.Fatalf("local plan: %v", lp)
	}
	if cellOf(t, m, "fast", "triage")["allocation_effort"] == nil {
		t.Fatal("allocation from the earlier delegating plan was dropped")
	}

	// A REJECT plan: overhead swamps any gain.
	mustCall(t, f.s, "alice", "subagent_delegate_plan", delegateJSON("triage", 3000, `"overhead":{"handoff_bits_per_s":1000000,"cross_talk_bits_per_s":1000000},`, 0.2, 2))
	m, _ = f.must(t, "/api/v1/decision/ui/capacity-heatmap")
	if lp = m["latest_plan"].(map[string]any); lp["mode"] != "INFEASIBLE" || lp["coord_guard"] != "REJECT" {
		t.Fatalf("rejected plan: %v", lp)
	}

	// Class-specific channel state and the agent-level fallback.
	for _, class := range []string{"other", "unseen"} {
		mustCall(t, f.s, "alice", "outcome_record_feedback", fmt.Sprintf(`{"context_id":"c1","agent_id":"fast","task_class":%q,%s}`, class, goodTel))
	}
	mustCall(t, f.s, "alice", "subagent_delegate_plan", delegateJSON("other", 3000, "", 0.5, 0))
	m, _ = f.must(t, "/api/v1/decision/ui/capacity-heatmap")
	if c := cellOf(t, m, "fast", "other"); c["rho_ctx"].(float64) != 0.5 {
		t.Fatalf("class-specific snapshot: %v", c)
	}
	if c := cellOf(t, m, "fast", "triage"); c["rho_ctx"].(float64) != 0.2 {
		t.Fatalf("triage snapshot must not be overwritten by another class: %v", c)
	}
	if c := cellOf(t, m, "fast", "unseen"); c["rho_ctx"].(float64) != 0.5 {
		t.Fatalf("fallback to latest for the agent: %v", c)
	}
	if code, mb, _ := f.get(t, f.bob, "/api/v1/decision/ui/capacity-heatmap"); code != 200 || mb["latest_plan"] != nil || len(mb["cells"].([]any)) != 0 {
		t.Fatalf("bob sees alice's plan: %v", mb)
	}
}

// Plan events written before agent_snapshots and task_class existed must still replay.
func TestLegacyPlanEventsReplay(t *testing.T) {
	f := newFeedRig()
	f.ctx(t, "c1", "cve_terminal", "")
	mustCall(t, f.s, "alice", "outcome_record_feedback", fmt.Sprintf(`{"context_id":"c1","agent_id":"fast","task_class":"triage",%s}`, goodTel))
	legacy := `{"kelly_decision":"EXECUTE","kelly_budget_usd":12.5,"effective_budget_usd":10,"plan":{"mode":"DELEGATE","reason":"old","c_req_bits_per_s":50,
		"c_self_bits_per_s":9,"fanout":1,"gross_capacity_bits_per_s":400,"coordination_loss_bits_per_s":2,"net_capacity_bits_per_s":398,"total_cost_usd":10,
		"allocations":[{"agent_id":"fast","effort":20,"cost_usd":10,"rate_bits_per_s":400,"share_bits":3000}],"fanout_curve":[]}}`
	var raw map[string]any
	json.Unmarshal([]byte(legacy), &raw)
	if _, err := f.s.Engine.L.Record("alice", "c1", workflow.EvPlan, raw); err != nil {
		t.Fatal(err)
	}
	var dr DelegateResult
	if err := json.Unmarshal([]byte(legacy), &dr); err != nil || dr.TaskClass != "" || dr.AgentSnapshots != nil || dr.Plan.Mode != "DELEGATE" {
		t.Fatalf("legacy decode: %+v %v", dr, err)
	}
	m, rawBody := f.must(t, "/api/v1/decision/ui/capacity-heatmap")
	lp := m["latest_plan"].(map[string]any)
	if _, has := lp["task_class"]; has || lp["mode"] != "DELEGATE" || lp["coord_guard"] != "ACCEPT" || lp["effective_budget_usd"].(float64) != 10 {
		t.Fatalf("legacy latest_plan: %v", lp)
	}
	cell := cellOf(t, m, "fast", "triage")
	if cell["allocation_effort"].(float64) != 20 || cell["allocation_share_bits"].(float64) != 3000 {
		t.Fatalf("allocation via agent fallback: %v", cell)
	}
	if _, has := cell["bandwidth_tok_per_s"]; has {
		t.Fatalf("legacy plan has no channel snapshot: %s", rawBody)
	}
	// A new-style plan still records the snapshot fields in the ledger payload.
	mustCall(t, f.s, "alice", "kelly_evaluate_decision", fmt.Sprintf(strongEdge, "c1"))
	mustCall(t, f.s, "alice", "subagent_delegate_plan", delegateJSON("triage", 3000, "", 0, 0))
	dr2, _, _ := workflow.Replay[DelegateResult](f.s.Engine.L, "alice", "c1", workflow.EvPlan)
	if len(dr2) != 2 || dr2[1].TaskClass != "triage" || len(dr2[1].AgentSnapshots) != 3 || dr2[1].AgentSnapshots[0].AgentID != "orch" {
		t.Fatalf("new plan payload: %+v", dr2)
	}
}

func TestCoordGuardClassification(t *testing.T) {
	cases := []struct {
		p    bandwidth.Plan
		want string
	}{
		{bandwidth.Plan{Mode: bandwidth.ModeLocal}, "LOCAL"},
		{bandwidth.Plan{Mode: bandwidth.ModeDelegate, NetCapacity: 100, CReq: 100}, "ACCEPT"},
		{bandwidth.Plan{Mode: bandwidth.ModeDelegate, NetCapacity: 99, CReq: 100}, "REJECT"},
		{bandwidth.Plan{Mode: bandwidth.ModeInfeasible, NetCapacity: 500, CReq: 100}, "REJECT"},
		{bandwidth.Plan{}, "REJECT"},
	}
	for _, c := range cases {
		if got := CoordGuard(c.p); got != c.want {
			t.Errorf("%+v => %s want %s", c.p, got, c.want)
		}
	}
}

func TestParseVertical(t *testing.T) {
	for _, ok := range []string{"", "work_queue", "cve_terminal", "energy_ppa", "eval_pipeline"} {
		if _, err := parseVertical(ok); err != nil {
			t.Errorf("%q rejected", ok)
		}
	}
	if _, err := parseVertical("x"); err == nil {
		t.Error("bad vertical accepted")
	}
}
