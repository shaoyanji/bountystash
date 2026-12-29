// Package decision exposes the Kelly/Shannon decision plane over MCP
// (JSON-RPC 2.0 on stdio and Streamable HTTP) and a versioned REST API.
//
// Tenant identity always comes from the transport (bearer token or process
// flag), never from tool arguments. Every tool argument struct is decoded
// strictly, so a `tenant_id` argument is rejected as an unknown field.
package decision

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/shaoyanji/bountystash/internal/decision/bandwidth"
	"github.com/shaoyanji/bountystash/internal/decision/kelly"
	"github.com/shaoyanji/bountystash/internal/decision/model"
	"github.com/shaoyanji/bountystash/internal/decision/workflow"
)

// Error kinds surfaced by the engine.
var (
	ErrBadParams = errors.New("invalid params")
	ErrNotFound  = errors.New("not found")
	ErrUnknown   = errors.New("unknown tool")
)

func badf(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrBadParams, fmt.Sprintf(format, a...))
}

// classify maps domain errors to ErrBadParams / ErrNotFound.
func classify(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, workflow.ErrNotFound):
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	case errors.Is(err, workflow.ErrInvalid), errors.Is(err, kelly.ErrInvalid), errors.Is(err, model.ErrInvalid),
		errors.Is(err, bandwidth.ErrInvalid), errors.Is(err, workflow.ErrConflict):
		return fmt.Errorf("%w: %v", ErrBadParams, err)
	}
	return err
}

// Engine implements the tools over a ledger.
type Engine struct {
	L *workflow.Ledger
}

// telemetryAlpha is the EMA weight for live SNR updates.
const telemetryAlpha = 0.2

func decodeStrict(raw json.RawMessage, v any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return badf("%v", err)
	}
	if dec.More() {
		return badf("trailing data after arguments")
	}
	return nil
}

// CallTool dispatches one tool for one tenant.
func (e *Engine) CallTool(tenant, name string, args json.RawMessage) (any, error) {
	if !workflow.ValidID(tenant) {
		return nil, badf("tenant identity missing")
	}
	var (
		out any
		err error
	)
	switch name {
	case "workflow_context_sculpt":
		out, err = e.sculpt(tenant, args)
	case "decision_model_build":
		out, err = e.build(tenant, args)
	case "kelly_evaluate_decision":
		out, err = e.evaluate(tenant, args)
	case "subagent_bandwidth_estimate":
		out, err = e.estimate(tenant, args)
	case "subagent_delegate_plan":
		out, err = e.delegate(tenant, args)
	case "outcome_record_feedback":
		out, err = e.feedback(tenant, args)
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnknown, name)
	}
	return out, classify(err)
}

// ---- workflow_context_sculpt -------------------------------------------

type sculptArgs struct {
	ContextID       string               `json:"context_id"`
	Action          string               `json:"action"`
	Vertical        *workflow.Vertical   `json:"product_vertical"`
	BankrollUSD     *float64             `json:"bankroll_usd"`
	RiskPolicy      *workflow.RiskPolicy `json:"risk_policy"`
	EvidenceAdd     []workflow.Evidence  `json:"evidence_add"`
	LinkedWorkID    *string              `json:"linked_work_id"`
	LinkedCVEID     *string              `json:"linked_cve_id"`
	ExpectedVersion *int                 `json:"expected_version"`
}

func (e *Engine) sculpt(tenant string, raw json.RawMessage) (any, error) {
	var a sculptArgs
	if err := decodeStrict(raw, &a); err != nil {
		return nil, err
	}
	switch a.Action {
	case "", "upsert", "snapshot":
	default:
		return nil, badf("action must be upsert or snapshot")
	}
	if a.Action == "snapshot" {
		if a.ContextID == "" {
			return nil, badf("context_id required for snapshot")
		}
		return e.L.GetContext(tenant, a.ContextID)
	}
	defer e.L.Lock()()
	return e.sculptLocked(tenant, a)
}

func (e *Engine) sculptLocked(tenant string, a sculptArgs) (any, error) {
	var cur workflow.Context
	var base int
	id := a.ContextID
	if id != "" {
		c, err := e.L.GetContext(tenant, id)
		switch {
		case err == nil:
			cur, base = c, c.Version
		case errors.Is(err, workflow.ErrNotFound):
			cur = workflow.Context{ID: id, TenantID: tenant, RiskPolicy: workflow.DefaultRiskPolicy()}
		default:
			return nil, err
		}
	} else {
		evs, err := e.L.Store.Events(tenant, "")
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d", tenant, len(evs)+1)))
		id = "ctx_" + hex.EncodeToString(sum[:])[:12]
		cur = workflow.Context{ID: id, TenantID: tenant, RiskPolicy: workflow.DefaultRiskPolicy()}
	}
	if a.ExpectedVersion != nil && *a.ExpectedVersion != base {
		return nil, fmt.Errorf("%w: expected_version %d, current %d", workflow.ErrConflict, *a.ExpectedVersion, base)
	}
	if base == 0 && (a.Vertical == nil || a.BankrollUSD == nil) {
		return nil, badf("product_vertical and bankroll_usd are required to create a context")
	}
	if a.Vertical != nil {
		cur.Vertical = *a.Vertical
	}
	if a.BankrollUSD != nil {
		cur.BankrollUSD = *a.BankrollUSD
	}
	if a.RiskPolicy != nil {
		cur.RiskPolicy = *a.RiskPolicy
	}
	if a.LinkedWorkID != nil {
		cur.LinkedWorkID = *a.LinkedWorkID
	}
	if a.LinkedCVEID != nil {
		cur.LinkedCVEID = *a.LinkedCVEID
	}
	cur.Evidence = append(append([]workflow.Evidence(nil), cur.Evidence...), a.EvidenceAdd...)
	cur.TenantID = tenant
	// PutContext re-locks; use an unlocked inner path by releasing via a fresh ledger call.
	return e.putUnlocked(cur, base)
}

// putUnlocked mirrors Ledger.PutContext without taking the (already held) lock.
func (e *Engine) putUnlocked(c workflow.Context, base int) (workflow.Context, error) {
	if err := c.Validate(); err != nil {
		return workflow.Context{}, err
	}
	c.Seal()
	c.Version = base + 1
	if _, err := e.L.Record(c.TenantID, c.ID, workflow.EvContext, c); err != nil {
		return workflow.Context{}, err
	}
	return c, nil
}

// ---- feedback + traces ---------------------------------------------------

type feedbackRecord struct {
	Score     *float64             `json:"score,omitempty"`
	Label     *bool                `json:"label,omitempty"`
	Payoff    *float64             `json:"payoff,omitempty"`
	Features  []float64            `json:"features,omitempty"`
	AgentID   string               `json:"agent_id,omitempty"`
	TaskClass string               `json:"task_class,omitempty"`
	Telemetry *bandwidth.Telemetry `json:"telemetry,omitempty"`
}

func (f feedbackRecord) validate() error {
	if (f.Score == nil) != (f.Label == nil) {
		return badf("score and label must be provided together")
	}
	if f.Score == nil && f.Telemetry == nil {
		return badf("provide score+label and/or telemetry")
	}
	if f.Score != nil && (math.IsNaN(*f.Score) || *f.Score < 0 || *f.Score > 1) {
		return badf("score must be in [0,1]")
	}
	if f.Telemetry != nil && (f.AgentID == "" || f.TaskClass == "") {
		return badf("telemetry requires agent_id and task_class")
	}
	if (f.AgentID != "" && !workflow.ValidID(f.AgentID)) || (f.TaskClass != "" && !workflow.ValidID(f.TaskClass)) {
		return badf("agent_id/task_class malformed")
	}
	if f.Payoff != nil && (math.IsNaN(*f.Payoff) || math.IsInf(*f.Payoff, 0)) {
		return badf("payoff not finite")
	}
	if len(f.Features) > 64 {
		return badf("too many features")
	}
	return nil
}

func (e *Engine) traces(tenant, ctxID string) ([]model.Trace, error) {
	fbs, meta, err := workflow.Replay[feedbackRecord](e.L, tenant, ctxID, workflow.EvFeedback)
	if err != nil {
		return nil, err
	}
	var out []model.Trace
	for i, f := range fbs {
		if f.Score == nil {
			continue
		}
		t := model.Trace{Seq: meta[i].TenantSeq, Score: *f.Score, Label: *f.Label, Features: f.Features}
		if f.Payoff != nil {
			t.Payoff, t.HasPayoff = *f.Payoff, true
		}
		out = append(out, t)
	}
	return out, nil
}

type telemetryKey struct{ Agent, Class string }

// liveTelemetry replays all tenant feedback into EMA telemetry.
func (e *Engine) liveTelemetry(tenant string) (map[telemetryKey]bandwidth.Telemetry, error) {
	fbs, _, err := workflow.Replay[feedbackRecord](e.L, tenant, "", workflow.EvFeedback)
	if err != nil {
		return nil, err
	}
	m := map[telemetryKey]bandwidth.Telemetry{}
	for _, f := range fbs {
		if f.Telemetry == nil {
			continue
		}
		k := telemetryKey{f.AgentID, f.TaskClass}
		nt, err := m[k].Observe(*f.Telemetry, telemetryAlpha)
		if err != nil {
			continue // cannot happen for validated events; skip defensively
		}
		m[k] = nt
	}
	return m, nil
}

type traceArg struct {
	Score    float64   `json:"score"`
	Label    bool      `json:"label"`
	Payoff   *float64  `json:"payoff"`
	Features []float64 `json:"features"`
}

type feedbackArgs struct {
	ContextID string               `json:"context_id"`
	Score     *float64             `json:"score"`
	Label     *bool                `json:"label"`
	Payoff    *float64             `json:"payoff"`
	Features  []float64            `json:"features"`
	AgentID   string               `json:"agent_id"`
	TaskClass string               `json:"task_class"`
	Telemetry *bandwidth.Telemetry `json:"telemetry"`
	Rebuild   *bool                `json:"rebuild"`
}

// FeedbackResult is returned by outcome_record_feedback.
type FeedbackResult struct {
	TenantSeq int64          `json:"tenant_seq"`
	Traces    int            `json:"trace_count"`
	Rebuilt   bool           `json:"rebuilt"`
	Model     *model.Version `json:"model,omitempty"`
	LiveSNR   *float64       `json:"live_snr,omitempty"`
}

func (e *Engine) feedback(tenant string, raw json.RawMessage) (any, error) {
	var a feedbackArgs
	if err := decodeStrict(raw, &a); err != nil {
		return nil, err
	}
	if a.ContextID == "" {
		return nil, badf("context_id required")
	}
	rec := feedbackRecord{Score: a.Score, Label: a.Label, Payoff: a.Payoff, Features: a.Features,
		AgentID: a.AgentID, TaskClass: a.TaskClass, Telemetry: a.Telemetry}
	if err := rec.validate(); err != nil {
		return nil, err
	}
	if rec.Telemetry != nil {
		if _, err := (bandwidth.Telemetry{}).Observe(*rec.Telemetry, 1); err != nil {
			return nil, err
		}
	}
	defer e.L.Lock()()
	if _, err := e.L.GetContext(tenant, a.ContextID); err != nil {
		return nil, err
	}
	ev, err := e.L.Record(tenant, a.ContextID, workflow.EvFeedback, rec)
	if err != nil {
		return nil, err
	}
	res := FeedbackResult{TenantSeq: ev.TenantSeq}
	ts, err := e.traces(tenant, a.ContextID)
	if err != nil {
		return nil, err
	}
	res.Traces = len(ts)
	if rec.Telemetry != nil {
		live, err := e.liveTelemetry(tenant)
		if err != nil {
			return nil, err
		}
		s := bandwidth.SNR(live[telemetryKey{rec.AgentID, rec.TaskClass}])
		s = math.Round(s*1e9) / 1e9
		res.LiveSNR = &s
	}
	if prev, ok, err := e.latestModel(tenant, a.ContextID); err != nil {
		return nil, err
	} else if ok && (a.Rebuild == nil || *a.Rebuild) && rec.Score != nil {
		v, _, err := e.rebuild(tenant, a.ContextID, prev.Config)
		if err != nil {
			return nil, err
		}
		res.Rebuilt, res.Model = true, &v
	}
	return res, nil
}

// ---- decision_model_build ------------------------------------------------

type buildArgs struct {
	ContextID     string       `json:"context_id"`
	Prior         *model.Prior `json:"prior"`
	NMin          int          `json:"n_min"`
	IsotonicMin   int          `json:"isotonic_min"`
	OODThreshold  float64      `json:"ood_threshold"`
	HalfLife      float64      `json:"half_life"`
	TailPad       float64      `json:"tail_pad"`
	QueryFeatures []float64    `json:"query_features"`
	Continuous    bool         `json:"continuous"`
	Traces        []traceArg   `json:"traces"`
}

// BuildResult wraps a model version.
type BuildResult struct {
	model.Version
	Unchanged bool `json:"unchanged"`
}

func (e *Engine) latestModel(tenant, ctxID string) (model.Version, bool, error) {
	vs, _, err := workflow.Replay[model.Version](e.L, tenant, ctxID, workflow.EvModel)
	if err != nil || len(vs) == 0 {
		return model.Version{}, false, err
	}
	return vs[len(vs)-1], true, nil
}

func (e *Engine) rebuild(tenant, ctxID string, cfg model.Config) (model.Version, bool, error) {
	c, err := e.L.GetContext(tenant, ctxID)
	if err != nil {
		return model.Version{}, false, err
	}
	cfg.Vertical = string(c.Vertical)
	ts, err := e.traces(tenant, ctxID)
	if err != nil {
		return model.Version{}, false, err
	}
	prev, ok, err := e.latestModel(tenant, ctxID)
	if err != nil {
		return model.Version{}, false, err
	}
	parent := ""
	if ok {
		parent = prev.Digest
	}
	v, err := model.Build(c.SHA256, parent, ts, cfg)
	if err != nil {
		return model.Version{}, false, err
	}
	if ok && prev.Digest == v.Digest {
		return prev, true, nil
	}
	if _, err := e.L.Record(tenant, ctxID, workflow.EvModel, v); err != nil {
		return model.Version{}, false, err
	}
	return v, false, nil
}

func (e *Engine) build(tenant string, raw json.RawMessage) (any, error) {
	var a buildArgs
	if err := decodeStrict(raw, &a); err != nil {
		return nil, err
	}
	if a.ContextID == "" {
		return nil, badf("context_id required")
	}
	if len(a.Traces) > 10000 {
		return nil, badf("too many inline traces (max 10000)")
	}
	cfg := model.Config{NMin: a.NMin, IsotonicMin: a.IsotonicMin, OODThreshold: a.OODThreshold,
		HalfLife: a.HalfLife, TailPad: a.TailPad, QueryFeatures: a.QueryFeatures, Continuous: a.Continuous}
	if a.Prior != nil {
		cfg.Prior = *a.Prior
		if !(a.Prior.Alpha > 0) || !(a.Prior.Beta > 0) || math.IsInf(a.Prior.Alpha, 0) || math.IsInf(a.Prior.Beta, 0) {
			return nil, badf("prior alpha and beta must be finite and > 0")
		}
	}
	if a.NMin < 0 || a.IsotonicMin < 0 || a.HalfLife < 0 || a.TailPad < 0 || a.OODThreshold < 0 {
		return nil, badf("negative config value")
	}
	defer e.L.Lock()()
	if _, err := e.L.GetContext(tenant, a.ContextID); err != nil {
		return nil, err
	}
	for i, t := range a.Traces {
		rec := feedbackRecord{Score: &t.Score, Label: &t.Label, Payoff: t.Payoff, Features: t.Features}
		if err := rec.validate(); err != nil {
			return nil, badf("trace %d: %v", i, err)
		}
	}
	for _, t := range a.Traces {
		t := t
		rec := feedbackRecord{Score: &t.Score, Label: &t.Label, Payoff: t.Payoff, Features: t.Features}
		if _, err := e.L.Record(tenant, a.ContextID, workflow.EvFeedback, rec); err != nil {
			return nil, err
		}
	}
	v, unchanged, err := e.rebuild(tenant, a.ContextID, cfg)
	if err != nil {
		return nil, err
	}
	return BuildResult{Version: v, Unchanged: unchanged}, nil
}

// ---- kelly_evaluate_decision ---------------------------------------------

type evalArgs struct {
	ContextID    string          `json:"context_id"`
	P            *float64        `json:"p"`
	Score        *float64        `json:"score"`
	WinMultiple  *float64        `json:"win_multiple"`
	LossMultiple *float64        `json:"loss_multiple"`
	Outcomes     []kelly.Outcome `json:"outcomes"`
	SigmaP2      *float64        `json:"sigma_p2"`
}

// VerdictRecord is the audited result of a gate evaluation.
type VerdictRecord struct {
	ModelDigest string          `json:"model_digest,omitempty"`
	Outcomes    []kelly.Outcome `json:"outcomes"`
	Params      kelly.Params    `json:"params"`
	CalibratedP *float64        `json:"calibrated_p,omitempty"`
	Verdict     kelly.Verdict   `json:"verdict"`
}

func paramsFor(c workflow.Context, sigma float64) kelly.Params {
	r := c.RiskPolicy
	return kelly.Params{FMax: r.FMax, LambdaFrac: r.LambdaFrac, EpsRuin: r.EpsRuin, Alpha: r.Alpha, DMax: r.DMax,
		EtaTail: r.EtaTail, EtaSkew: r.EtaSkew, EtaEpistemic: r.EtaEpistemic, SigmaP2: sigma,
		MinFraction: r.MinFraction, EscalateShrink: r.EscalateShrink, HumanApprovalUSD: r.HumanApprovalUSD,
		BankrollUSD: c.BankrollUSD, TokenCeil: r.TokenCeiling}
}

func (e *Engine) evaluate(tenant string, raw json.RawMessage) (any, error) {
	var a evalArgs
	if err := decodeStrict(raw, &a); err != nil {
		return nil, err
	}
	if a.ContextID == "" {
		return nil, badf("context_id required")
	}
	defer e.L.Lock()()
	c, err := e.L.GetContext(tenant, a.ContextID)
	if err != nil {
		return nil, err
	}
	mv, hasModel, err := e.latestModel(tenant, a.ContextID)
	if err != nil {
		return nil, err
	}
	// Fail closed on unvetted probabilities: without a model, use the maximum variance.
	sigma := 0.25
	if hasModel {
		sigma = mv.Policy.SigmaP2
	}
	if a.SigmaP2 != nil {
		if math.IsNaN(*a.SigmaP2) || *a.SigmaP2 < 0 || *a.SigmaP2 > 0.25 {
			return nil, badf("sigma_p2 must be in [0,0.25]")
		}
		sigma = math.Max(sigma, *a.SigmaP2) // callers can raise uncertainty, never lower it below the model
		if !hasModel {
			sigma = *a.SigmaP2
		}
	}
	rec := VerdictRecord{}
	var table []kelly.Outcome
	switch {
	case len(a.Outcomes) > 0:
		if a.P != nil || a.Score != nil || a.WinMultiple != nil || a.LossMultiple != nil {
			return nil, badf("outcomes cannot be combined with p/score/win_multiple/loss_multiple")
		}
		if len(a.Outcomes) > 5000 {
			return nil, badf("too many outcomes")
		}
		table = a.Outcomes
	case a.WinMultiple != nil || a.LossMultiple != nil:
		if a.WinMultiple == nil || a.LossMultiple == nil {
			return nil, badf("win_multiple and loss_multiple are both required")
		}
		if (a.P == nil) == (a.Score == nil) {
			return nil, badf("provide exactly one of p or score")
		}
		p := 0.0
		if a.P != nil {
			p = *a.P
		} else {
			if !hasModel {
				return nil, badf("score requires a built decision model")
			}
			if math.IsNaN(*a.Score) || *a.Score < 0 || *a.Score > 1 {
				return nil, badf("score must be in [0,1]")
			}
			p, _ = mv.Predict(*a.Score)
		}
		table, err = kelly.Binary(p, *a.WinMultiple, *a.LossMultiple)
		if err != nil {
			return nil, err
		}
		rec.CalibratedP = &p
	case hasModel && mv.Policy.Kind == model.KindEmpirical:
		table = mv.Policy.Outcomes
	default:
		return nil, badf("provide outcomes, or p/score with win_multiple and loss_multiple, or build an empirical model")
	}
	params := paramsFor(c, sigma)
	v, err := kelly.Evaluate(table, params)
	if err != nil {
		return nil, err
	}
	rec.Outcomes, rec.Params, rec.Verdict = table, params, v
	if hasModel {
		rec.ModelDigest = mv.Digest
	}
	if _, err := e.L.Record(tenant, a.ContextID, workflow.EvVerdict, rec); err != nil {
		return nil, err
	}
	return rec, nil
}

// ---- bandwidth ------------------------------------------------------------

type agentArg struct {
	ID          string               `json:"id"`
	Tier        string               `json:"tier"`
	RTok        float64              `json:"r_tok"`
	WEff        float64              `json:"w_eff"`
	Rho         float64              `json:"rho_ctx"`
	QueueDepth  int                  `json:"queue_depth"`
	CostPerUnit float64              `json:"cost_per_unit"`
	NoiseVar    float64              `json:"noise_var"`
	Telemetry   *bandwidth.Telemetry `json:"telemetry"`
}

func (a agentArg) resolve(class string, live map[telemetryKey]bandwidth.Telemetry) bandwidth.Agent {
	ag := bandwidth.Agent{ID: a.ID, Tier: a.Tier, RTok: a.RTok, WEff: a.WEff, Rho: a.Rho,
		QueueDepth: a.QueueDepth, CostPerUnit: a.CostPerUnit, NoiseVar: a.NoiseVar}
	if a.Telemetry != nil {
		ag.Telemetry = *a.Telemetry
	} else {
		ag.Telemetry = live[telemetryKey{a.ID, class}]
	}
	return ag
}

type estimateArgs struct {
	TaskClass string     `json:"task_class"`
	TSLA      float64    `json:"t_sla_seconds"`
	Agents    []agentArg `json:"agents"`
}

func (e *Engine) estimate(tenant string, raw json.RawMessage) (any, error) {
	var a estimateArgs
	if err := decodeStrict(raw, &a); err != nil {
		return nil, err
	}
	if !workflow.ValidID(a.TaskClass) {
		return nil, badf("task_class required")
	}
	if len(a.Agents) == 0 || len(a.Agents) > 100 {
		return nil, badf("agents must contain 1..100 entries")
	}
	live, err := e.liveTelemetry(tenant)
	if err != nil {
		return nil, err
	}
	ags := make([]bandwidth.Agent, len(a.Agents))
	for i, x := range a.Agents {
		ags[i] = x.resolve(a.TaskClass, live)
	}
	rows, err := bandwidth.Table(ags, a.TSLA)
	if err != nil {
		return nil, err
	}
	return map[string]any{"task_class": a.TaskClass, "t_sla_seconds": a.TSLA, "rows": rows}, nil
}

type delegateArgs struct {
	ContextID  string             `json:"context_id"`
	TaskClass  string             `json:"task_class"`
	IReqBits   float64            `json:"i_req_bits"`
	TSLA       float64            `json:"t_sla_seconds"`
	BudgetUSD  *float64           `json:"budget_usd"`
	Gamma      float64            `json:"gamma"`
	Self       agentArg           `json:"self"`
	Candidates []agentArg         `json:"candidates"`
	Overhead   bandwidth.Overhead `json:"overhead"`
	MaxFanout  int                `json:"max_fanout"`
}

// DelegateResult is the audited delegation outcome.
type DelegateResult struct {
	KellyDecision  kelly.Decision `json:"kelly_decision"`
	KellyBudgetUSD float64        `json:"kelly_budget_usd"`
	EffectiveUSD   float64        `json:"effective_budget_usd"`
	Plan           bandwidth.Plan `json:"plan"`
	// TaskClass and AgentSnapshots were added for the console feeds. Events
	// recorded before they existed lack both and still decode.
	TaskClass      string          `json:"task_class,omitempty"`
	AgentSnapshots []AgentSnapshot `json:"agent_snapshots,omitempty"`
}

// AgentSnapshot is the channel state of one agent as seen by a delegation plan.
type AgentSnapshot struct {
	AgentID    string  `json:"agent_id"`
	Tier       string  `json:"tier,omitempty"`
	RTok       float64 `json:"r_tok"`
	WEff       float64 `json:"w_eff"`
	Rho        float64 `json:"rho_ctx"`
	QueueDepth int     `json:"queue_depth"`
	B          float64 `json:"bandwidth_tok_per_s"`
	C          float64 `json:"capacity_bits_per_s"`
}

func snapshotOf(a bandwidth.Agent, tSLA float64) AgentSnapshot {
	b := bandwidth.B(a, tSLA)
	return AgentSnapshot{AgentID: a.ID, Tier: a.Tier, RTok: a.RTok, WEff: a.WEff, Rho: a.Rho, QueueDepth: a.QueueDepth,
		B: round9(b), C: round9(bandwidth.Capacity(b, bandwidth.SNR(a.Telemetry)))}
}

func (e *Engine) delegate(tenant string, raw json.RawMessage) (any, error) {
	var a delegateArgs
	if err := decodeStrict(raw, &a); err != nil {
		return nil, err
	}
	if a.ContextID == "" || !workflow.ValidID(a.TaskClass) {
		return nil, badf("context_id and task_class required")
	}
	if len(a.Candidates) > 50 {
		return nil, badf("too many candidates (max 50)")
	}
	defer e.L.Lock()()
	if _, err := e.L.GetContext(tenant, a.ContextID); err != nil {
		return nil, err
	}
	vs, _, err := workflow.Replay[VerdictRecord](e.L, tenant, a.ContextID, workflow.EvVerdict)
	if err != nil {
		return nil, err
	}
	if len(vs) == 0 {
		return nil, badf("no Kelly verdict for this context; call kelly_evaluate_decision first")
	}
	last := vs[len(vs)-1].Verdict
	budget := last.ApprovedBudgetUSD
	// Only EXECUTE and HEDGE release spend. ABSTAIN and ESCALATE_HUMAN fail closed.
	if last.Decision != kelly.Execute && last.Decision != kelly.Hedge {
		budget = 0
	}
	if a.BudgetUSD != nil {
		if math.IsNaN(*a.BudgetUSD) || *a.BudgetUSD < 0 {
			return nil, badf("budget_usd must be >= 0")
		}
		budget = math.Min(budget, *a.BudgetUSD)
	}
	live, err := e.liveTelemetry(tenant)
	if err != nil {
		return nil, err
	}
	req := bandwidth.PlanRequest{IReqBits: a.IReqBits, TSLA: a.TSLA, BudgetUSD: budget, Gamma: a.Gamma,
		Self: a.Self.resolve(a.TaskClass, live), Overhead: a.Overhead, MaxFanout: a.MaxFanout}
	for _, c := range a.Candidates {
		req.Candidates = append(req.Candidates, c.resolve(a.TaskClass, live))
	}
	plan, err := bandwidth.Delegate(req)
	if err != nil {
		return nil, err
	}
	res := DelegateResult{KellyDecision: last.Decision, KellyBudgetUSD: last.ApprovedBudgetUSD, EffectiveUSD: budget, Plan: plan,
		TaskClass: a.TaskClass, AgentSnapshots: []AgentSnapshot{snapshotOf(req.Self, req.TSLA)}}
	for _, c := range req.Candidates {
		res.AgentSnapshots = append(res.AgentSnapshots, snapshotOf(c, req.TSLA))
	}
	if _, err := e.L.Record(tenant, a.ContextID, workflow.EvPlan, res); err != nil {
		return nil, err
	}
	return res, nil
}

// ---- resources and read models --------------------------------------------

// CapacityRow is one live (agent, class) SNR entry.
type CapacityRow struct {
	AgentID            string              `json:"agent_id"`
	TaskClass          string              `json:"task_class"`
	Telemetry          bandwidth.Telemetry `json:"telemetry"`
	SNR                float64             `json:"snr"`
	SpectralEfficiency float64             `json:"bits_per_token"` // log2(1+SNR): capacity per token/sec of bandwidth

	// Channel and allocation fields come from recorded delegation plans. They
	// are pointers so a cell with telemetry only serialises exactly as before.
	Tier                   string   `json:"tier,omitempty"`
	BandwidthTokPerS       *float64 `json:"bandwidth_tok_per_s,omitempty"`
	CapacityBitsPerS       *float64 `json:"capacity_bits_per_s,omitempty"`
	RhoCtx                 *float64 `json:"rho_ctx,omitempty"`
	QueueDepth             *int     `json:"queue_depth,omitempty"`
	AllocationEffort       *float64 `json:"allocation_effort,omitempty"`
	AllocationShareBits    *float64 `json:"allocation_share_bits,omitempty"`
	AllocationRateBitsPerS *float64 `json:"allocation_rate_bits_per_s,omitempty"`
	AllocationCostUSD      *float64 `json:"allocation_cost_usd,omitempty"`
}

// Capacity returns the tenant's live telemetry table, sorted.
func (e *Engine) Capacity(tenant string) ([]CapacityRow, error) {
	live, err := e.liveTelemetry(tenant)
	if err != nil {
		return nil, err
	}
	rows := []CapacityRow{}
	for k, t := range live {
		s := bandwidth.SNR(t)
		rows = append(rows, CapacityRow{AgentID: k.Agent, TaskClass: k.Class, Telemetry: t, SNR: round9(s), SpectralEfficiency: round9(math.Log2(1 + s))})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].AgentID != rows[j].AgentID {
			return rows[i].AgentID < rows[j].AgentID
		}
		return rows[i].TaskClass < rows[j].TaskClass
	})
	return rows, nil
}

func round9(x float64) float64 { return math.Round(x*1e9) / 1e9 }

// Context returns the tenant's context snapshot.
func (e *Engine) Context(tenant, id string) (workflow.Context, error) {
	c, err := e.L.GetContext(tenant, id)
	return c, classify(err)
}

// LatestModel returns the latest model for a context.
func (e *Engine) LatestModel(tenant, id string) (model.Version, error) {
	if _, err := e.L.GetContext(tenant, id); err != nil {
		return model.Version{}, classify(err)
	}
	v, ok, err := e.latestModel(tenant, id)
	if err != nil {
		return model.Version{}, err
	}
	if !ok {
		return model.Version{}, fmt.Errorf("%w: no model built for context", ErrNotFound)
	}
	return v, nil
}

// ContextIDs lists a tenant's context ids, sorted.
func (e *Engine) ContextIDs(tenant string) ([]string, error) {
	evs, err := e.L.Store.Events(tenant, "")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, ev := range evs {
		if ev.Kind == workflow.EvContext {
			seen[ev.ContextID] = true
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}
