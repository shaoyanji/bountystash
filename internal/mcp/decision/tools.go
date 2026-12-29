package decision

type obj = map[string]any

func num(desc string) obj  { return obj{"type": "number", "description": desc} }
func str(desc string) obj  { return obj{"type": "string", "description": desc} }
func intg(desc string) obj { return obj{"type": "integer", "description": desc} }
func boolean(desc string) obj {
	return obj{"type": "boolean", "description": desc}
}
func arr(items obj, desc string) obj {
	return obj{"type": "array", "items": items, "description": desc}
}
func schema(props obj, required ...string) obj {
	s := obj{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

var telemetrySchema = schema(obj{
	"accuracy": num("0..1"), "grounding": num("0..1"), "hallucination": num("0..1"),
	"retry": num("0..1"), "ece": num("0..1"), "n": intg("sample count"),
}, "accuracy", "grounding", "hallucination", "retry", "ece")

var agentSchema = schema(obj{
	"id": str("agent identifier"), "tier": str("model tier label"),
	"r_tok": num("sustained tokens/sec, > 0"), "w_eff": num("effective context window in tokens, > 0"),
	"rho_ctx": num("context saturation in [0,1)"), "queue_depth": intg("pending requests, >= 0"),
	"cost_per_unit": num("USD per effort unit; > 0 for delegates"), "noise_var": num("channel noise variance, default 1"),
	"telemetry": telemetrySchema,
}, "id", "r_tok", "w_eff")

var riskPolicySchema = schema(obj{
	"f_max": num("(0,1]"), "lambda_frac": num("(0,1]"), "eps_ruin": num("(0,1)"), "alpha": num("(0,1)"),
	"d_max": num(">= 0, 0 disables CVaR cap"), "eta_tail": num(">= 0"), "eta_skew": num(">= 0"),
	"eta_epistemic": num(">= 0"), "min_fraction": num(">= 0"), "escalate_shrink": num("[0,1]"),
	"human_approval_usd": num(">= 0, 0 disables"), "token_ceiling": intg(">= 0"),
})

var evidenceSchema = schema(obj{
	"kind": obj{"type": "string", "enum": []string{"kb", "cve", "ppa", "work", "eval"}},
	"ref":  str("opaque reference"), "summary": str("short text"), "sha256": str("64 lowercase hex"),
}, "kind", "ref")

var outcomeSchema = schema(obj{"p": num("probability"), "r": num("net return per unit staked")}, "p", "r")

// toolDefs returns the MCP tool catalogue. Maps marshal with sorted keys, so
// the listing is byte-stable.
func toolDefs() []obj {
	ctxID := str("context identifier")
	return []obj{
		{"name": "workflow_context_sculpt", "description": "Create, update or snapshot a tenant workflow context and attach KB/CVE/PPA/work evidence.",
			"inputSchema": schema(obj{
				"context_id": ctxID, "action": obj{"type": "string", "enum": []string{"upsert", "snapshot"}},
				"product_vertical": obj{"type": "string", "enum": []string{"work_queue", "cve_terminal", "energy_ppa", "eval_pipeline"}},
				"bankroll_usd":     num(">= 0"), "risk_policy": riskPolicySchema, "evidence_add": arr(evidenceSchema, "evidence packets to merge"),
				"linked_work_id": str("work item UUID"), "linked_cve_id": str("CVE-YYYY-NNNN"), "expected_version": intg("optimistic concurrency"),
			})},
		{"name": "decision_model_build", "description": "Fit and calibrate a deterministic, content-addressed decision model from recorded traces plus optional inline eval traces.",
			"inputSchema": schema(obj{
				"context_id": ctxID, "prior": schema(obj{"alpha": num("> 0"), "beta": num("> 0")}, "alpha", "beta"),
				"n_min": intg("minimum samples before OOD inflation stops"), "isotonic_min": intg("below this use temperature scaling"),
				"ood_threshold": num("standardised distance"), "half_life": num("recency half-life in traces"), "tail_pad": num("tail pad fraction"),
				"query_features": arr(obj{"type": "number"}, "current context features"), "continuous": boolean("force empirical payoff model"),
				"traces": arr(schema(obj{"score": num("[0,1]"), "label": boolean("realised outcome"), "payoff": num("net return"), "features": arr(obj{"type": "number"}, "")}, "score", "label"), "inline eval traces"),
			}, "context_id")},
		{"name": "kelly_evaluate_decision", "description": "Compute the skew/tail/epistemic-adjusted Kelly fraction, budget caps, CVaR and an EXECUTE|HEDGE|ESCALATE_HUMAN|ABSTAIN verdict.",
			"inputSchema": schema(obj{
				"context_id": ctxID, "p": num("win probability (binary)"), "score": num("raw score calibrated by the model (binary)"),
				"win_multiple": num("b > 0"), "loss_multiple": num("a > 0"), "outcomes": arr(outcomeSchema, "explicit payoff table"),
				"sigma_p2": num("[0,0.25]; cannot lower the model's value"),
			}, "context_id")},
		{"name": "subagent_bandwidth_estimate", "description": "Compute Shannon-Hartley bandwidth, SNR and capacity for candidate subagents.",
			"inputSchema": schema(obj{"task_class": str("task class"), "t_sla_seconds": num("> 0"), "agents": arr(agentSchema, "candidates")},
				"task_class", "t_sla_seconds", "agents")},
		{"name": "subagent_delegate_plan", "description": "Water-filling delegation bounded by the latest Kelly budget and a coordination-overhead guard.",
			"inputSchema": schema(obj{
				"context_id": ctxID, "task_class": str("task class"), "i_req_bits": num("> 0"), "t_sla_seconds": num("> 0"),
				"budget_usd": num("optional extra cap"), "gamma": num("local margin, default 1"), "self": agentSchema,
				"candidates": arr(agentSchema, "delegates"),
				"overhead":   schema(obj{"handoff_bits_per_s": num(">= 0"), "cross_talk_bits_per_s": num(">= 0")}),
				"max_fanout": intg("0 = unlimited"),
			}, "context_id", "task_class", "i_req_bits", "t_sla_seconds", "self", "candidates")},
		{"name": "outcome_record_feedback", "description": "Record a realised outcome and/or eval telemetry; updates priors, calibrator and live subagent SNR.",
			"inputSchema": schema(obj{
				"context_id": ctxID, "score": num("raw predicted probability [0,1]"), "label": boolean("realised outcome"),
				"payoff": num("realised net return"), "features": arr(obj{"type": "number"}, ""),
				"agent_id": str("agent for telemetry"), "task_class": str("task class for telemetry"), "telemetry": telemetrySchema,
				"rebuild": boolean("rebuild model if one exists (default true)"),
			}, "context_id")},
	}
}
