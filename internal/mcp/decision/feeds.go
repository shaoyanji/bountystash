package decision

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"

	"github.com/shaoyanji/bountystash/internal/decision/bandwidth"
	"github.com/shaoyanji/bountystash/internal/decision/kelly"
	"github.com/shaoyanji/bountystash/internal/decision/model"
	"github.com/shaoyanji/bountystash/internal/decision/workflow"
)

// parseVertical validates an optional product_vertical filter. An empty value
// means no filter.
func parseVertical(s string) (workflow.Vertical, error) {
	if s == "" {
		return "", nil
	}
	v := workflow.Vertical(s)
	if !v.Valid() {
		return "", badf("vertical must be one of work_queue, cve_terminal, energy_ppa, eval_pipeline")
	}
	return v, nil
}

// ---- contexts list ----------------------------------------------------------

// ContextSummary is one row of GET /api/v1/decision/contexts.
type ContextSummary struct {
	ID            string         `json:"id"`
	Vertical      string         `json:"product_vertical"`
	BankrollUSD   float64        `json:"bankroll_usd"`
	Version       int            `json:"version"`
	SHA256        string         `json:"content_sha256"`
	LinkedWorkID  string         `json:"linked_work_id,omitempty"`
	LinkedCVEID   string         `json:"linked_cve_id,omitempty"`
	HasModel      bool           `json:"has_model"`
	ModelDigest   string         `json:"model_digest,omitempty"`
	HasVerdict    bool           `json:"has_verdict"`
	LatestVerdict kelly.Decision `json:"latest_decision,omitempty"`
	UpdatedAt     string         `json:"updated_at"`
}

// Contexts summarises the tenant's contexts from one pass over its ledger,
// sorted by id, optionally restricted to one vertical.
func (e *Engine) Contexts(tenant, vertical string) ([]ContextSummary, error) {
	want, err := parseVertical(vertical)
	if err != nil {
		return nil, err
	}
	evs, err := e.L.Store.Events(tenant, "")
	if err != nil {
		return nil, err
	}
	byID := map[string]*ContextSummary{}
	for _, ev := range evs {
		cs := byID[ev.ContextID]
		switch ev.Kind {
		case workflow.EvContext:
			var c workflow.Context
			if json.Unmarshal(ev.Payload, &c) != nil || c.TenantID != tenant {
				continue
			}
			if cs == nil {
				cs = &ContextSummary{ID: c.ID}
				byID[ev.ContextID] = cs
			}
			cs.Vertical, cs.BankrollUSD, cs.Version, cs.SHA256 = string(c.Vertical), c.BankrollUSD, c.Version, c.SHA256
			cs.LinkedWorkID, cs.LinkedCVEID = c.LinkedWorkID, c.LinkedCVEID
		case workflow.EvModel:
			var m struct {
				Digest string `json:"digest"`
			}
			if cs != nil && json.Unmarshal(ev.Payload, &m) == nil && m.Digest != "" {
				cs.HasModel, cs.ModelDigest = true, m.Digest
			}
		case workflow.EvVerdict:
			var v VerdictRecord
			if cs != nil && json.Unmarshal(ev.Payload, &v) == nil {
				cs.HasVerdict, cs.LatestVerdict = true, v.Verdict.Decision
			}
		}
		if cs != nil {
			cs.UpdatedAt = ev.At
		}
	}
	out := make([]ContextSummary, 0, len(byID))
	for _, cs := range byID {
		if want == "" || cs.Vertical == string(want) {
			out = append(out, *cs)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// ---- ledger -----------------------------------------------------------------

// LedgerPage returns audit events for a context after a tenant_seq cursor.
func (e *Engine) LedgerPage(tenant, ctxID string, after int64, limit int) ([]workflow.Event, error) {
	return e.LedgerPageFiltered(tenant, ctxID, "", after, limit)
}

// LedgerPageFiltered is LedgerPage restricted to contexts whose latest
// snapshot has the given vertical ("" = no restriction).
func (e *Engine) LedgerPageFiltered(tenant, ctxID, vertical string, after int64, limit int) ([]workflow.Event, error) {
	want, err := parseVertical(vertical)
	if err != nil {
		return nil, err
	}
	if ctxID != "" {
		if _, err := e.L.GetContext(tenant, ctxID); err != nil {
			return nil, classify(err)
		}
	}
	evs, err := e.L.Store.Events(tenant, ctxID)
	if err != nil {
		return nil, err
	}
	var match map[string]bool
	if want != "" {
		all, err := e.Contexts(tenant, string(want))
		if err != nil {
			return nil, err
		}
		match = make(map[string]bool, len(all))
		for _, c := range all {
			match[c.ID] = true
		}
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	out := []workflow.Event{}
	for _, ev := range evs {
		if ev.TenantSeq > after && len(out) < limit && (match == nil || match[ev.ContextID]) {
			out = append(out, ev)
		}
	}
	return out, nil
}

// ---- risk frontier ------------------------------------------------------------

// RiskFrontierView is the body of GET /ui/risk-frontier. The first six fields
// are the original contract; the rest were added for the console.
type RiskFrontierView struct {
	Points        []kelly.FrontierPoint `json:"points"`
	RawKelly      float64               `json:"raw_kelly"`
	AdjustedKelly float64               `json:"adjusted_kelly"`
	DMax          float64               `json:"d_max"`
	FMax          float64               `json:"f_max"`
	Decision      kelly.Decision        `json:"decision"`

	ContextID           string   `json:"context_id"`
	ProductVertical     string   `json:"product_vertical"`
	ModelDigest         string   `json:"model_digest,omitempty"`
	OptimalKelly        float64  `json:"optimal_kelly"`
	ShrinkFactor        float64  `json:"shrink_factor"`
	ExpectedLogGrowth   float64  `json:"expected_log_growth"`
	CVaR95              float64  `json:"cvar95"`
	ApprovedBudgetUSD   float64  `json:"approved_budget_usd"`
	ApprovedTokenBudget int64    `json:"approved_token_budget"`
	BankrollUSD         float64  `json:"bankroll_usd"`
	HumanApprovalUSD    float64  `json:"human_approval_usd"`
	BindingConstraint   string   `json:"binding_constraint"`
	EpsRuin             float64  `json:"eps_ruin"`
	RuinMargin          float64  `json:"ruin_margin"`
	RuinBarrier         *float64 `json:"ruin_barrier,omitempty"` // (1-eps_ruin)/|r_min|; absent without a losing outcome
	Skewness            float64  `json:"skewness"`
	ExcessKurtosis      float64  `json:"excess_kurtosis"`
	RationaleHash       string   `json:"rationale_hash"`
}

// RiskFrontier returns the curve and gate details for the latest verdict.
// bankroll_usd is the bankroll the verdict was computed with.
func (e *Engine) RiskFrontier(tenant, ctxID string) (RiskFrontierView, error) {
	c, err := e.L.GetContext(tenant, ctxID)
	if err != nil {
		return RiskFrontierView{}, classify(err)
	}
	vs, _, err := workflow.Replay[VerdictRecord](e.L, tenant, ctxID, workflow.EvVerdict)
	if err != nil {
		return RiskFrontierView{}, err
	}
	if len(vs) == 0 {
		return RiskFrontierView{}, fmt.Errorf("%w: no verdict for context", ErrNotFound)
	}
	v := vs[len(vs)-1]
	pts, err := kelly.Frontier(v.Outcomes, v.Params, 40)
	if err != nil {
		return RiskFrontierView{}, classify(err)
	}
	vd := v.Verdict
	out := RiskFrontierView{
		Points: pts, RawKelly: vd.RawKelly, AdjustedKelly: vd.AdjustedKelly, DMax: v.Params.DMax, FMax: v.Params.FMax, Decision: vd.Decision,
		ContextID: ctxID, ProductVertical: string(c.Vertical), ModelDigest: v.ModelDigest,
		OptimalKelly: vd.OptimalKelly, ShrinkFactor: vd.ShrinkFactor, ExpectedLogGrowth: vd.ExpectedLogGrowth, CVaR95: vd.CVaR95,
		ApprovedBudgetUSD: vd.ApprovedBudgetUSD, ApprovedTokenBudget: vd.ApprovedTokenBudget,
		BankrollUSD: v.Params.BankrollUSD, HumanApprovalUSD: v.Params.HumanApprovalUSD, BindingConstraint: vd.BindingConstraint,
		EpsRuin: v.Params.EpsRuin, RuinMargin: vd.RuinMargin, Skewness: vd.Skewness, ExcessKurtosis: vd.ExcessKurtosis,
		RationaleHash: vd.RationaleHash,
	}
	if rmin := kelly.MinReturn(v.Outcomes); rmin < 0 && !math.IsInf(rmin, 0) {
		b := math.Round((1-v.Params.EpsRuin)/-rmin*1e12) / 1e12
		out.RuinBarrier = &b
	}
	return out, nil
}

// ---- reliability curve --------------------------------------------------------

// ReliabilityView is the body of GET /ui/reliability-curve.
type ReliabilityView struct {
	Method          string      `json:"method"`
	Bins            []model.Bin `json:"bins"`
	ECERaw          float64     `json:"ece_raw"`
	ECECalibrated   float64     `json:"ece_calibrated"`
	BrierRaw        float64     `json:"brier_raw"`
	BrierCalibrated float64     `json:"brier_calibrated"`
	N               int         `json:"n"`
	ModelDigest     string      `json:"model_digest"`

	ContextID       string  `json:"context_id"`
	ProductVertical string  `json:"product_vertical"`
	Kind            string  `json:"kind"`
	SigmaP2         float64 `json:"sigma_p2"`
	OODActive       bool    `json:"ood_active"`
	OODDistance     float64 `json:"ood_distance"`
	OODThreshold    float64 `json:"ood_threshold"`
	NMin            int     `json:"n_min"`
	BaseRate        float64 `json:"base_rate"`
	PosteriorMean   float64 `json:"posterior_mean"`
	TraceCount      int     `json:"trace_count"`
}

// ReliabilityCurve returns calibration quality and uncertainty for the latest model.
func (e *Engine) ReliabilityCurve(tenant, ctxID string) (ReliabilityView, error) {
	v, err := e.LatestModel(tenant, ctxID)
	if err != nil {
		return ReliabilityView{}, err
	}
	c, err := e.L.GetContext(tenant, ctxID)
	if err != nil {
		return ReliabilityView{}, classify(err)
	}
	return ReliabilityView{
		Method: v.Policy.Calibrator.Method, Bins: v.Metrics.Bins, ECERaw: v.Metrics.ECERaw, ECECalibrated: v.Metrics.ECECal,
		BrierRaw: v.Metrics.BrierRaw, BrierCalibrated: v.Metrics.BrierCal, N: v.Metrics.N, ModelDigest: v.Digest,
		ContextID: ctxID, ProductVertical: string(c.Vertical), Kind: v.Policy.Kind, SigmaP2: v.Policy.SigmaP2,
		OODActive: v.Metrics.OODActive, OODDistance: v.Metrics.OODDist, OODThreshold: v.Config.OODThreshold, NMin: v.Policy.NMin,
		BaseRate: v.Metrics.BaseRate, PosteriorMean: v.Policy.PosteriorP, TraceCount: v.TraceCount,
	}, nil
}

// ---- capacity heatmap -----------------------------------------------------------

// LatestPlanView summarises the tenant's most recent delegation plan.
type LatestPlanView struct {
	ContextID          string                 `json:"context_id"`
	TaskClass          string                 `json:"task_class,omitempty"`
	At                 string                 `json:"at"`
	KellyDecision      kelly.Decision         `json:"kelly_decision"`
	KellyBudgetUSD     float64                `json:"kelly_budget_usd"`
	EffectiveBudgetUSD float64                `json:"effective_budget_usd"`
	Mode               string                 `json:"mode"`
	Reason             string                 `json:"reason"`
	CReq               float64                `json:"c_req_bits_per_s"`
	CSelf              float64                `json:"c_self_bits_per_s"`
	Fanout             int                    `json:"fanout"`
	GrossCapacity      float64                `json:"gross_capacity_bits_per_s"`
	CoordLoss          float64                `json:"coordination_loss_bits_per_s"`
	NetCapacity        float64                `json:"net_capacity_bits_per_s"`
	TotalCostUSD       float64                `json:"total_cost_usd"`
	CoordGuard         string                 `json:"coord_guard"` // ACCEPT | LOCAL | REJECT
	Allocations        []bandwidth.Allocation `json:"allocations"`
}

// CoordGuard classifies a plan: ACCEPT when delegation was chosen and its net
// capacity covers the requirement, LOCAL when the orchestrator keeps the task,
// REJECT otherwise (overhead or budget made delegation unworkable).
func CoordGuard(p bandwidth.Plan) string {
	switch {
	case p.Mode == bandwidth.ModeLocal:
		return "LOCAL"
	case p.Mode == bandwidth.ModeDelegate && p.NetCapacity >= p.CReq:
		return "ACCEPT"
	}
	return "REJECT"
}

// HeatmapView is the body of GET /ui/capacity-heatmap.
type HeatmapView struct {
	Cells      []CapacityRow   `json:"cells"`
	LatestPlan *LatestPlanView `json:"latest_plan,omitempty"`
}

// CapacityHeatmap returns the live SNR cells, each enriched with the latest
// channel snapshot and allocation seen in a delegation plan for the same
// (agent, task class), falling back to the latest for the agent alone.
func (e *Engine) CapacityHeatmap(tenant string) (HeatmapView, error) {
	cells, err := e.Capacity(tenant)
	if err != nil {
		return HeatmapView{}, err
	}
	plans, meta, err := workflow.Replay[DelegateResult](e.L, tenant, "", workflow.EvPlan)
	if err != nil {
		return HeatmapView{}, err
	}
	chanClass := map[telemetryKey]AgentSnapshot{}
	chanAgent := map[string]AgentSnapshot{}
	allocClass := map[telemetryKey]bandwidth.Allocation{}
	allocAgent := map[string]bandwidth.Allocation{}
	for _, p := range plans { // oldest first, so later plans overwrite
		for _, s := range p.AgentSnapshots {
			chanAgent[s.AgentID] = s
			if p.TaskClass != "" {
				chanClass[telemetryKey{s.AgentID, p.TaskClass}] = s
			}
		}
		for _, a := range p.Plan.Allocations {
			allocAgent[a.AgentID] = a
			if p.TaskClass != "" {
				allocClass[telemetryKey{a.AgentID, p.TaskClass}] = a
			}
		}
	}
	for i := range cells {
		c := &cells[i]
		key := telemetryKey{c.AgentID, c.TaskClass}
		s, ok := chanClass[key]
		if !ok {
			s, ok = chanAgent[c.AgentID]
		}
		if ok {
			c.Tier = s.Tier
			c.BandwidthTokPerS, c.CapacityBitsPerS = ptr(s.B), ptr(s.C)
			c.RhoCtx, c.QueueDepth = ptr(s.Rho), ptr(s.QueueDepth)
		}
		a, ok := allocClass[key]
		if !ok {
			a, ok = allocAgent[c.AgentID]
		}
		if ok {
			c.AllocationEffort, c.AllocationShareBits = ptr(a.Effort), ptr(a.ShareBit)
			c.AllocationRateBitsPerS, c.AllocationCostUSD = ptr(a.Rate), ptr(a.CostUSD)
		}
	}
	view := HeatmapView{Cells: cells}
	if n := len(plans); n > 0 {
		p, m := plans[n-1], meta[n-1]
		allocs := p.Plan.Allocations
		if allocs == nil {
			allocs = []bandwidth.Allocation{}
		}
		view.LatestPlan = &LatestPlanView{
			ContextID: m.ContextID, TaskClass: p.TaskClass, At: m.At, KellyDecision: p.KellyDecision,
			KellyBudgetUSD: p.KellyBudgetUSD, EffectiveBudgetUSD: p.EffectiveUSD, Mode: p.Plan.Mode, Reason: p.Plan.Reason,
			CReq: p.Plan.CReq, CSelf: p.Plan.CSelf, Fanout: p.Plan.Fanout, GrossCapacity: p.Plan.GrossCapacity,
			CoordLoss: p.Plan.CoordLoss, NetCapacity: p.Plan.NetCapacity, TotalCostUSD: p.Plan.TotalCostUSD,
			CoordGuard: CoordGuard(p.Plan), Allocations: allocs,
		}
	}
	return view, nil
}

func ptr[T any](v T) *T { return &v }
