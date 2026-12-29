package decision

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shaoyanji/bountystash/internal/decision/workflow"
)

func newServer() *Server {
	l := workflow.NewLedger(workflow.NewMemStore(), func() string { return "2025-01-01T00:00:00Z" })
	return &Server{Engine: &Engine{L: l}, Version: "test"}
}

type reply struct {
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
	ID     json.RawMessage `json:"id"`
}

func raw(t *testing.T, s *Server, tenant, body string) (reply, bool) {
	t.Helper()
	b, ok := s.Handle(tenant, []byte(body))
	if !ok {
		return reply{}, false
	}
	var r reply
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatalf("bad response %s: %v", b, err)
	}
	return r, true
}

// call invokes a tool and returns the decoded structured result, or the RPC error.
func call(t *testing.T, s *Server, tenant, tool, args string) (map[string]any, *rpcError, bool) {
	t.Helper()
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, args)
	r, _ := raw(t, s, tenant, body)
	if r.Error != nil {
		return nil, r.Error, false
	}
	var res struct {
		StructuredContent map[string]any `json:"structuredContent"`
		IsError           bool           `json:"isError"`
	}
	if err := json.Unmarshal(r.Result, &res); err != nil {
		t.Fatal(err)
	}
	return res.StructuredContent, nil, res.IsError
}

func mustCall(t *testing.T, s *Server, tenant, tool, args string) map[string]any {
	t.Helper()
	out, rerr, isErr := call(t, s, tenant, tool, args)
	if rerr != nil || isErr {
		t.Fatalf("%s failed: %+v isErr=%v", tool, rerr, isErr)
	}
	return out
}

func mkContext(t *testing.T, s *Server, tenant, id, bankroll string) {
	t.Helper()
	mustCall(t, s, tenant, "workflow_context_sculpt", fmt.Sprintf(
		`{"context_id":%q,"product_vertical":"cve_terminal","bankroll_usd":%s,"linked_cve_id":"CVE-2024-12345",
		 "risk_policy":{"f_max":0.25,"lambda_frac":0.5,"eps_ruin":0.05,"alpha":0.95,"d_max":0.5,"eta_tail":0.1,"eta_skew":0.25,"eta_epistemic":4,"min_fraction":0.0001,"escalate_shrink":0.2,"token_ceiling":100000},
		 "evidence_add":[{"kind":"kb","ref":"kb/exploit-notes"}]}`, id, bankroll))
}

func traces(n int) string {
	var parts []string
	for i := 0; i < n; i++ {
		score := float64(i%10)/10 + 0.05
		label := (i*7)%10 < int(score*10+1)
		parts = append(parts, fmt.Sprintf(`{"score":%.2f,"label":%v,"features":[%d,%d]}`, score, label, i%5, i%3))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func TestProtocolBasics(t *testing.T) {
	s := newServer()
	r, _ := raw(t, s, "t1", `{"jsonrpc":"2.0","id":"a","method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)
	if r.Error != nil || !strings.Contains(string(r.Result), `"2025-03-26"`) || string(r.ID) != `"a"` {
		t.Fatalf("%+v", r)
	}
	if _, ok := raw(t, s, "t1", `{"jsonrpc":"2.0","method":"notifications/initialized"}`); ok {
		t.Fatal("notification got a response")
	}
	r, _ = raw(t, s, "t1", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	var tl struct{ Tools []struct{ Name string } }
	json.Unmarshal(r.Result, &tl)
	want := []string{"workflow_context_sculpt", "decision_model_build", "kelly_evaluate_decision", "subagent_bandwidth_estimate", "subagent_delegate_plan", "outcome_record_feedback"}
	if len(tl.Tools) != 6 {
		t.Fatalf("%+v", tl)
	}
	for i, n := range want {
		if tl.Tools[i].Name != n {
			t.Fatalf("tool %d = %s", i, tl.Tools[i].Name)
		}
	}
	for body, code := range map[string]int{
		`{not json`: CodeParse,
		`{"jsonrpc":"1.0","id":1,"method":"ping"}`:       CodeInvalidRequest,
		`{"jsonrpc":"2.0","id":1}`:                       CodeInvalidRequest,
		`{"jsonrpc":"2.0","id":{"x":1},"method":"ping"}`: CodeInvalidRequest,
		`[]`: CodeInvalidRequest,
		`{"jsonrpc":"2.0","id":3,"method":"nope"}`:                   CodeMethodNotFound,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{}}`: CodeInvalidParams,
	} {
		r, _ := raw(t, s, "t1", body)
		if r.Error == nil || r.Error.Code != code {
			t.Errorf("%s => %+v want %d", body, r.Error, code)
		}
	}
	b, ok := s.Handle("t1", []byte(`[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","method":"notifications/initialized"},{"jsonrpc":"2.0","id":2,"method":"ping"}]`))
	var batch []reply
	if !ok || json.Unmarshal(b, &batch) != nil || len(batch) != 2 {
		t.Fatalf("batch: %s", b)
	}
}

func TestEndToEndFlow(t *testing.T) {
	s := newServer()
	mkContext(t, s, "acme", "c1", "10000")
	out := mustCall(t, s, "acme", "decision_model_build", fmt.Sprintf(`{"context_id":"c1","query_features":[2,1],"traces":%s}`, traces(120)))
	if out["digest"] == "" || out["trace_count"].(float64) != 120 {
		t.Fatalf("%v", out)
	}
	v := mustCall(t, s, "acme", "kelly_evaluate_decision", `{"context_id":"c1","score":0.85,"win_multiple":1.5,"loss_multiple":1}`)
	verdict := v["verdict"].(map[string]any)
	if verdict["decision"] == nil || verdict["rationale_hash"] == "" {
		t.Fatalf("%v", v)
	}
	adj := verdict["adjusted_kelly"].(float64)
	if adj < 0 || adj > 0.25 {
		t.Fatal("adjusted out of range")
	}
	est := mustCall(t, s, "acme", "subagent_bandwidth_estimate", `{"task_class":"triage","t_sla_seconds":30,"agents":[
		{"id":"fast","r_tok":200,"w_eff":100000,"telemetry":{"accuracy":0.9,"grounding":0.9,"hallucination":0.05,"retry":0.05,"ece":0.05}}]}`)
	if rows := est["rows"].([]any); len(rows) != 1 || rows[0].(map[string]any)["capacity_bits_per_s"].(float64) <= 0 {
		t.Fatalf("%v", est)
	}
	fb := mustCall(t, s, "acme", "outcome_record_feedback", `{"context_id":"c1","score":0.7,"label":true,"agent_id":"fast","task_class":"triage",
		"telemetry":{"accuracy":0.95,"grounding":0.9,"hallucination":0.02,"retry":0.02,"ece":0.02}}`)
	if fb["rebuilt"] != true || fb["live_snr"].(float64) <= 0 {
		t.Fatalf("%v", fb)
	}
	// Live SNR now feeds estimates that omit telemetry.
	est = mustCall(t, s, "acme", "subagent_bandwidth_estimate", `{"task_class":"triage","t_sla_seconds":30,"agents":[{"id":"fast","r_tok":200,"w_eff":100000}]}`)
	if est["rows"].([]any)[0].(map[string]any)["snr"].(float64) <= 0 {
		t.Fatal("live telemetry not applied")
	}
	for _, uri := range []string{"bountystash://contexts/c1", "bountystash://models/c1/latest", "bountystash://agents/capacity"} {
		r, _ := raw(t, s, "acme", fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":%q}}`, uri))
		if r.Error != nil {
			t.Fatalf("%s: %+v", uri, r.Error)
		}
	}
	// A strong-edge explicit table so a budget exists for delegation.
	mustCall(t, s, "acme", "kelly_evaluate_decision", `{"context_id":"c1","outcomes":[{"p":0.7,"r":1},{"p":0.3,"r":-0.5}],"sigma_p2":0.0}`)
	plan := mustCall(t, s, "acme", "subagent_delegate_plan", `{"context_id":"c1","task_class":"triage","i_req_bits":3000,"t_sla_seconds":60,
		"self":{"id":"orch","r_tok":10,"w_eff":100000,"telemetry":{"accuracy":0.6,"grounding":0.6,"hallucination":0.2,"retry":0.1,"ece":0.1}},
		"candidates":[{"id":"fast","r_tok":200,"w_eff":100000,"cost_per_unit":0.5}]}`)
	if plan["plan"].(map[string]any)["mode"] == nil {
		t.Fatal("no plan")
	}
	ledger, _ := s.Engine.LedgerPage("acme", "c1", 0, 500)
	kinds := map[string]bool{}
	for _, e := range ledger {
		kinds[e.Kind] = true
	}
	for _, k := range []string{workflow.EvContext, workflow.EvModel, workflow.EvVerdict, workflow.EvPlan, workflow.EvFeedback} {
		if !kinds[k] {
			t.Errorf("ledger missing %s", k)
		}
	}
	all, _ := s.Engine.L.Store.Events("acme", "")
	if err := workflow.Verify(all); err != nil {
		t.Fatal(err)
	}
}

func TestCrossTenantIsolation(t *testing.T) {
	s := newServer()
	mkContext(t, s, "alice", "secret", "5000")
	mustCall(t, s, "alice", "decision_model_build", fmt.Sprintf(`{"context_id":"secret","traces":%s}`, traces(40)))
	for _, tool := range []struct{ name, args string }{
		{"workflow_context_sculpt", `{"context_id":"secret","action":"snapshot"}`},
		{"decision_model_build", `{"context_id":"secret"}`},
		{"kelly_evaluate_decision", `{"context_id":"secret","p":0.6,"win_multiple":1,"loss_multiple":1}`},
		{"outcome_record_feedback", `{"context_id":"secret","score":0.5,"label":true}`},
		{"subagent_delegate_plan", `{"context_id":"secret","task_class":"x","i_req_bits":1,"t_sla_seconds":1,"self":{"id":"s","r_tok":1,"w_eff":1},"candidates":[]}`},
	} {
		_, rerr, isErr := call(t, s, "mallory", tool.name, tool.args)
		if rerr == nil && !isErr {
			t.Errorf("%s leaked across tenants", tool.name)
		}
	}
	for _, uri := range []string{"bountystash://contexts/secret", "bountystash://models/secret/latest"} {
		r, _ := raw(t, s, "mallory", fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":%q}}`, uri))
		if r.Error == nil || r.Error.Code != CodeNotFound {
			t.Errorf("%s: %+v", uri, r.Error)
		}
	}
	// resources/list must not show alice's ids.
	r, _ := raw(t, s, "mallory", `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`)
	if strings.Contains(string(r.Result), "secret") {
		t.Fatal("resource list leaked id")
	}
	// Tenant spoofing through arguments is rejected.
	_, rerr, _ := call(t, s, "mallory", "workflow_context_sculpt", `{"tenant_id":"alice","context_id":"secret","action":"snapshot"}`)
	if rerr == nil || rerr.Code != CodeInvalidParams {
		t.Fatalf("tenant_id arg accepted: %+v", rerr)
	}
	// Mallory creating the same id gets a separate context and alice is unchanged.
	mkContext(t, s, "mallory", "secret", "1")
	a := mustCall(t, s, "alice", "workflow_context_sculpt", `{"context_id":"secret","action":"snapshot"}`)
	if a["bankroll_usd"].(float64) != 5000 || a["tenant_id"] != "alice" {
		t.Fatalf("%v", a)
	}
	if ev, _ := s.Engine.LedgerPage("mallory", "", 0, 500); len(ev) != 1 {
		t.Fatalf("mallory sees %d events", len(ev))
	}
}

func TestRejectsNonFiniteAndNegative(t *testing.T) {
	s := newServer()
	mkContext(t, s, "t", "c", "1000")
	bad := []string{
		`{"context_id":"c","p":0.6,"win_multiple":1e999,"loss_multiple":1}`,
		`{"context_id":"c","p":0.6,"win_multiple":1,"loss_multiple":-1e999}`,
		`{"context_id":"c","p":0.6,"win_multiple":-1,"loss_multiple":1}`,
		`{"context_id":"c","p":0.6,"win_multiple":1,"loss_multiple":-0.5}`,
		`{"context_id":"c","p":0.6,"win_multiple":0,"loss_multiple":1}`,
		`{"context_id":"c","p":1.5,"win_multiple":1,"loss_multiple":1}`,
		`{"context_id":"c","p":-0.1,"win_multiple":1,"loss_multiple":1}`,
		`{"context_id":"c","p":"NaN","win_multiple":1,"loss_multiple":1}`,
		`{"context_id":"c","p":0.6,"win_multiple":"Infinity","loss_multiple":1}`,
		`{"context_id":"c","p":0.6,"win_multiple":1}`,
		`{"context_id":"c","win_multiple":1,"loss_multiple":1}`,
		`{"context_id":"c","p":0.6,"score":0.6,"win_multiple":1,"loss_multiple":1}`,
		`{"context_id":"c","outcomes":[{"p":0.5,"r":1e999},{"p":0.5,"r":-1}]}`,
		`{"context_id":"c","outcomes":[{"p":0.9,"r":1},{"p":0.9,"r":-1}]}`,
		`{"context_id":"c","outcomes":[{"p":-0.5,"r":1},{"p":1.5,"r":-1}]}`,
		`{"context_id":"c","outcomes":[]}`,
		`{"context_id":"c","p":0.6,"win_multiple":1,"loss_multiple":1,"sigma_p2":0.9}`,
		`{"context_id":"c","p":0.6,"win_multiple":1,"loss_multiple":1,"extra":1}`,
	}
	for _, a := range bad {
		if _, rerr, isErr := call(t, s, "t", "kelly_evaluate_decision", a); rerr == nil || rerr.Code != CodeInvalidParams || isErr {
			t.Errorf("accepted %s => %+v", a, rerr)
		}
	}
	for tool, args := range map[string]string{
		"outcome_record_feedback":     `{"context_id":"c","score":1e999,"label":true}`,
		"decision_model_build":        `{"context_id":"c","traces":[{"score":2,"label":true}]}`,
		"workflow_context_sculpt":     `{"context_id":"n","product_vertical":"energy_ppa","bankroll_usd":-5}`,
		"subagent_bandwidth_estimate": `{"task_class":"k","t_sla_seconds":0,"agents":[{"id":"a","r_tok":1,"w_eff":1}]}`,
		"subagent_delegate_plan":      `{"context_id":"c","task_class":"k","i_req_bits":-1,"t_sla_seconds":1,"self":{"id":"s","r_tok":1,"w_eff":1},"candidates":[]}`,
	} {
		if _, rerr, _ := call(t, s, "t", tool, args); rerr == nil || rerr.Code != CodeInvalidParams {
			t.Errorf("%s accepted bad input: %+v", tool, rerr)
		}
	}
	// Nothing invalid was written for the failed evaluation attempts.
	ev, _ := s.Engine.LedgerPage("t", "c", 0, 500)
	for _, e := range ev {
		if e.Kind == workflow.EvVerdict {
			t.Fatal("invalid request produced a verdict")
		}
	}
}

func TestZeroBankrollFailsClosed(t *testing.T) {
	s := newServer()
	mkContext(t, s, "t", "zero", "0")
	v := mustCall(t, s, "t", "kelly_evaluate_decision", `{"context_id":"zero","p":0.9,"win_multiple":3,"loss_multiple":1,"sigma_p2":0}`)["verdict"].(map[string]any)
	if v["decision"] != "ABSTAIN" || v["approved_budget_usd"].(float64) != 0 || v["approved_token_budget"].(float64) != 0 {
		t.Fatalf("%v", v)
	}
	plan := mustCall(t, s, "t", "subagent_delegate_plan", `{"context_id":"zero","task_class":"k","i_req_bits":1000,"t_sla_seconds":10,
		"self":{"id":"s","r_tok":1,"w_eff":1000},"candidates":[{"id":"x","r_tok":500,"w_eff":1e6,"cost_per_unit":1,"telemetry":{"accuracy":1,"grounding":1,"hallucination":0,"retry":0,"ece":0}}]}`)
	p := plan["plan"].(map[string]any)
	if p["mode"] != "INFEASIBLE" || plan["effective_budget_usd"].(float64) != 0 {
		t.Fatalf("%v", plan)
	}
	// Delegation without any verdict is refused outright.
	mkContext(t, s, "t", "noverdict", "1000")
	if _, rerr, _ := call(t, s, "t", "subagent_delegate_plan", `{"context_id":"noverdict","task_class":"k","i_req_bits":1,"t_sla_seconds":1,"self":{"id":"s","r_tok":1,"w_eff":1},"candidates":[]}`); rerr == nil {
		t.Fatal("delegation allowed without verdict")
	}
}

func TestUnvettedProbabilityIsShrunk(t *testing.T) {
	s := newServer()
	mkContext(t, s, "t", "c", "1000")
	raw1 := mustCall(t, s, "t", "kelly_evaluate_decision", `{"context_id":"c","p":0.7,"win_multiple":1,"loss_multiple":1}`)["verdict"].(map[string]any)
	known := mustCall(t, s, "t", "kelly_evaluate_decision", `{"context_id":"c","p":0.7,"win_multiple":1,"loss_multiple":1,"sigma_p2":0}`)["verdict"].(map[string]any)
	if raw1["adjusted_kelly"].(float64) >= known["adjusted_kelly"].(float64) {
		t.Fatal("no-model default must be more conservative")
	}
	// With a model, a caller cannot lower sigma below the model's.
	mustCall(t, s, "t", "decision_model_build", fmt.Sprintf(`{"context_id":"c","traces":%s}`, traces(5)))
	low := mustCall(t, s, "t", "kelly_evaluate_decision", `{"context_id":"c","p":0.7,"win_multiple":1,"loss_multiple":1,"sigma_p2":0}`)["verdict"].(map[string]any)
	if low["adjusted_kelly"].(float64) >= known["adjusted_kelly"].(float64) {
		t.Fatal("caller lowered model uncertainty")
	}
}

func TestEscalateBlocksSpend(t *testing.T) {
	s := newServer()
	mkContext(t, s, "t", "c", "100000")
	mustCall(t, s, "t", "workflow_context_sculpt", `{"context_id":"c","risk_policy":{"f_max":0.25,"lambda_frac":0.5,"eps_ruin":0.05,"alpha":0.95,"d_max":0.5,"eta_tail":0.1,"eta_skew":0.25,"eta_epistemic":4,"human_approval_usd":10}}`)
	v := mustCall(t, s, "t", "kelly_evaluate_decision", `{"context_id":"c","p":0.7,"win_multiple":1,"loss_multiple":1,"sigma_p2":0}`)["verdict"].(map[string]any)
	if v["decision"] != "ESCALATE_HUMAN" {
		t.Fatalf("%v", v)
	}
	plan := mustCall(t, s, "t", "subagent_delegate_plan", `{"context_id":"c","task_class":"k","i_req_bits":1000,"t_sla_seconds":10,"self":{"id":"s","r_tok":1,"w_eff":1000},
		"candidates":[{"id":"x","r_tok":500,"w_eff":1e6,"cost_per_unit":1,"telemetry":{"accuracy":1,"grounding":1,"hallucination":0,"retry":0,"ece":0}}]}`)
	if plan["effective_budget_usd"].(float64) != 0 {
		t.Fatal("spend released while human approval pending")
	}
}

func TestContextVersioning(t *testing.T) {
	s := newServer()
	mkContext(t, s, "t", "c", "100")
	if _, rerr, _ := call(t, s, "t", "workflow_context_sculpt", `{"context_id":"c","bankroll_usd":5,"expected_version":7}`); rerr == nil {
		t.Fatal("stale version accepted")
	}
	c := mustCall(t, s, "t", "workflow_context_sculpt", `{"context_id":"c","bankroll_usd":5,"expected_version":1}`)
	if c["version"].(float64) != 2 || c["bankroll_usd"].(float64) != 5 {
		t.Fatalf("%v", c)
	}
	// Create without id yields a generated deterministic id.
	g := mustCall(t, s, "t", "workflow_context_sculpt", `{"product_vertical":"energy_ppa","bankroll_usd":10}`)
	if !strings.HasPrefix(g["id"].(string), "ctx_") {
		t.Fatal(g)
	}
}

func TestDeterminism100Runs(t *testing.T) {
	script := func() string {
		s := newServer()
		mkContext(t, s, "t", "c", "10000")
		var sb strings.Builder
		for _, step := range []struct{ tool, args string }{
			{"decision_model_build", fmt.Sprintf(`{"context_id":"c","query_features":[1,1],"traces":%s}`, traces(150))},
			{"kelly_evaluate_decision", `{"context_id":"c","score":0.8,"win_multiple":1.4,"loss_multiple":1}`},
			{"kelly_evaluate_decision", `{"context_id":"c","outcomes":[{"p":0.6,"r":0.8},{"p":0.35,"r":-0.4},{"p":0.05,"r":-0.9}],"sigma_p2":0.01}`},
			{"subagent_delegate_plan", `{"context_id":"c","task_class":"k","i_req_bits":4000,"t_sla_seconds":60,"overhead":{"handoff_bits_per_s":1,"cross_talk_bits_per_s":2},
				"self":{"id":"s","r_tok":10,"w_eff":1e5,"telemetry":{"accuracy":0.6,"grounding":0.6,"hallucination":0.2,"retry":0.1,"ece":0.1}},
				"candidates":[{"id":"a","r_tok":200,"w_eff":1e5,"cost_per_unit":1,"telemetry":{"accuracy":0.9,"grounding":0.9,"hallucination":0.05,"retry":0.05,"ece":0.05}},
				{"id":"b","r_tok":150,"w_eff":1e5,"cost_per_unit":0.7,"telemetry":{"accuracy":0.85,"grounding":0.8,"hallucination":0.08,"retry":0.05,"ece":0.05}}]}`},
		} {
			b, _ := s.Handle("t", []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, step.tool, step.args)))
			sb.Write(b)
		}
		evs, _ := s.Engine.L.Store.Events("t", "")
		sb.WriteString(evs[len(evs)-1].Hash) // whole ledger chain fingerprint
		return sb.String()
	}
	first := script()
	if strings.Contains(first, `"error"`) {
		t.Fatalf("script failed: %s", first)
	}
	for i := 0; i < 100; i++ {
		if script() != first {
			t.Fatalf("run %d differs", i)
		}
	}
}

func TestStdio(t *testing.T) {
	s := newServer()
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n\n" + `{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" + `garbage` + "\n")
	var out bytes.Buffer
	if err := s.ServeStdio(in, &out, "t"); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[1], "-32700") {
		t.Fatalf("%q", out.String())
	}
}

func httpDo(h http.Handler, method, path, tok, body string, hdr map[string]string) *httptest.ResponseRecorder {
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

func TestHTTPTransportAndREST(t *testing.T) {
	auth, err := ParseTokens("alice:alice-token-0123456789,bob:bob-token-0123456789abc")
	if err != nil {
		t.Fatal(err)
	}
	h := (&HTTP{Server: newServer(), Auth: auth, AllowedOrigins: []string{"https://console.example"}}).Handler()
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	if w := httpDo(h, "POST", "/mcp/decision", "", ping, nil); w.Code != 401 {
		t.Fatalf("no token: %d", w.Code)
	}
	if w := httpDo(h, "POST", "/mcp/decision", "wrong-token-0123456789", ping, nil); w.Code != 401 {
		t.Fatalf("bad token: %d", w.Code)
	}
	if w := httpDo(h, "POST", "/mcp/decision", "alice-token-0123456789", ping, map[string]string{"Origin": "https://evil.example"}); w.Code != 403 {
		t.Fatalf("origin: %d", w.Code)
	}
	if w := httpDo(h, "POST", "/mcp/decision", "alice-token-0123456789", ping, map[string]string{"Origin": "https://console.example"}); w.Code != 200 {
		t.Fatalf("allowed origin: %d", w.Code)
	}
	if w := httpDo(h, "POST", "/mcp/decision", "alice-token-0123456789", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil); w.Code != 202 {
		t.Fatalf("notification: %d", w.Code)
	}
	if w := httpDo(h, "GET", "/mcp/decision", "alice-token-0123456789", "", nil); w.Code != 405 {
		t.Fatalf("GET: %d", w.Code)
	}
	if w := httpDo(h, "POST", "/mcp/decision", "alice-token-0123456789", strings.Repeat("x", maxBody+10), nil); w.Code != 413 {
		t.Fatalf("oversize: %d", w.Code)
	}

	const v1 = "/api/v1/decision"
	A, B := "alice-token-0123456789", "bob-token-0123456789abc"
	w := httpDo(h, "POST", v1+"/contexts", A, `{"context_id":"c1","product_vertical":"energy_ppa","bankroll_usd":1000}`, nil)
	if w.Code != 200 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if w := httpDo(h, "GET", v1+"/contexts/c1", B, "", nil); w.Code != 404 {
		t.Fatalf("cross-tenant GET: %d", w.Code)
	}
	if w := httpDo(h, "GET", v1+"/contexts/c1", A, "", nil); w.Code != 200 {
		t.Fatalf("GET: %d", w.Code)
	}
	if w := httpDo(h, "POST", v1+"/contexts", A, `{"context_id":"c1","bankroll_usd":1,"expected_version":9}`, nil); w.Code != 409 {
		t.Fatalf("conflict: %d %s", w.Code, w.Body)
	}
	if w := httpDo(h, "POST", v1+"/kelly/evaluate", A, `{"context_id":"c1","p":0.6,"win_multiple":-1,"loss_multiple":1}`, nil); w.Code != 422 {
		t.Fatalf("bad odds: %d", w.Code)
	}
	if w := httpDo(h, "POST", v1+"/kelly/evaluate", A, `{"context_id":"c1","p":0.6,"win_multiple":1,"loss_multiple":1}`, nil); w.Code != 200 {
		t.Fatalf("evaluate: %d %s", w.Code, w.Body)
	}
	if w := httpDo(h, "POST", v1+"/models/build", A, fmt.Sprintf(`{"context_id":"c1","traces":%s}`, traces(60)), nil); w.Code != 200 {
		t.Fatalf("build: %d %s", w.Code, w.Body)
	}
	for _, p := range []string{"/ledger?context_id=c1", "/ui/risk-frontier?context_id=c1", "/ui/reliability-curve?context_id=c1", "/ui/capacity-heatmap", "/agents/capacity", "/models/c1/latest"} {
		if w := httpDo(h, "GET", v1+p, A, "", nil); w.Code != 200 {
			t.Errorf("%s: %d %s", p, w.Code, w.Body)
		}
		if p != "/ui/capacity-heatmap" && p != "/agents/capacity" {
			if w := httpDo(h, "GET", v1+p, B, "", nil); w.Code != 404 {
				t.Errorf("%s cross-tenant: %d", p, w.Code)
			}
		}
	}
	var fr struct{ Points []struct{ F, Growth float64 } }
	w = httpDo(h, "GET", v1+"/ui/risk-frontier?context_id=c1", A, "", nil)
	json.Unmarshal(w.Body.Bytes(), &fr)
	if len(fr.Points) != 41 {
		t.Fatalf("frontier points %d", len(fr.Points))
	}
	for _, p := range fr.Points {
		if math.IsNaN(p.Growth) {
			t.Fatal("NaN in frontier")
		}
	}
}

func TestParseTokens(t *testing.T) {
	for _, bad := range []string{"", "nocolon", "t:short", ":tokentokentokentoken", "bad id:tokentokentokentoken"} {
		if _, err := ParseTokens(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
