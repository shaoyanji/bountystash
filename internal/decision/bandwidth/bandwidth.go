// Package bandwidth models subagents as noisy channels (Shannon-Hartley) and
// plans delegation with water-filling under a budget and a coordination
// overhead guard. Pure standard library, deterministic.
package bandwidth

import (
	"errors"
	"fmt"
	"math"
	"sort"
)

// Epsilon keeps the SNR denominator positive.
const Epsilon = 1e-3

// ErrInvalid wraps validation failures.
var ErrInvalid = errors.New("bandwidth: invalid input")

func inv(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

func fin(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }

// Telemetry is eval-harness + KB-grounding evidence for one (agent, class).
type Telemetry struct {
	Accuracy      float64 `json:"accuracy"`      // [0,1]
	Grounding     float64 `json:"grounding"`     // [0,1]
	Hallucination float64 `json:"hallucination"` // [0,1]
	Retry         float64 `json:"retry"`         // [0,1]
	ECE           float64 `json:"ece"`           // [0,1]
	N             int     `json:"n"`
}

func (t Telemetry) validate() error {
	for name, x := range map[string]float64{"accuracy": t.Accuracy, "grounding": t.Grounding, "hallucination": t.Hallucination, "retry": t.Retry, "ece": t.ECE} {
		if !fin(x) || x < 0 || x > 1 {
			return inv("telemetry %s must be in [0,1]", name)
		}
	}
	if t.N < 0 {
		return inv("telemetry n must be >= 0")
	}
	return nil
}

// SNR = Accuracy*Grounding / (Hallucination + Retry + ECE + eps).
func SNR(t Telemetry) float64 {
	return t.Accuracy * t.Grounding / (t.Hallucination + t.Retry + t.ECE + Epsilon)
}

// Observe folds a new observation into t with an exponential moving average
// (alpha in (0,1]); the first observation replaces an empty record.
func (t Telemetry) Observe(o Telemetry, alpha float64) (Telemetry, error) {
	if err := o.validate(); err != nil {
		return t, err
	}
	if !fin(alpha) || alpha <= 0 || alpha > 1 {
		return t, inv("alpha must be in (0,1]")
	}
	if t.N == 0 {
		o.N = 1
		return o, nil
	}
	mix := func(a, b float64) float64 { return (1-alpha)*a + alpha*b }
	return Telemetry{
		Accuracy: mix(t.Accuracy, o.Accuracy), Grounding: mix(t.Grounding, o.Grounding),
		Hallucination: mix(t.Hallucination, o.Hallucination), Retry: mix(t.Retry, o.Retry),
		ECE: mix(t.ECE, o.ECE), N: t.N + 1,
	}, nil
}

// Agent describes a subagent or model tier.
type Agent struct {
	ID          string    `json:"id"`
	Tier        string    `json:"tier,omitempty"`
	RTok        float64   `json:"r_tok"`         // sustained tokens/sec
	WEff        float64   `json:"w_eff"`         // effective context window, tokens
	Rho         float64   `json:"rho_ctx"`       // context saturation in [0,1)
	QueueDepth  int       `json:"queue_depth"`   // pending requests
	CostPerUnit float64   `json:"cost_per_unit"` // USD per effort unit (w=1)
	NoiseVar    float64   `json:"noise_var"`     // sigma_i^2, default 1
	Telemetry   Telemetry `json:"telemetry"`
}

func (a Agent) validate() error {
	switch {
	case a.ID == "":
		return inv("agent id required")
	case !fin(a.RTok) || a.RTok <= 0:
		return inv("agent %s: r_tok must be > 0", a.ID)
	case !fin(a.WEff) || a.WEff <= 0:
		return inv("agent %s: w_eff must be > 0", a.ID)
	case !fin(a.Rho) || a.Rho < 0 || a.Rho >= 1:
		return inv("agent %s: rho_ctx must be in [0,1)", a.ID)
	case a.QueueDepth < 0:
		return inv("agent %s: queue_depth must be >= 0", a.ID)
	case !fin(a.CostPerUnit) || a.CostPerUnit < 0:
		return inv("agent %s: cost_per_unit must be >= 0", a.ID)
	case !fin(a.NoiseVar) || a.NoiseVar < 0:
		return inv("agent %s: noise_var must be >= 0", a.ID)
	}
	return a.Telemetry.validate()
}

func (a Agent) noise() float64 {
	if a.NoiseVar == 0 {
		return 1
	}
	return a.NoiseVar
}

// B returns effective bandwidth in tokens/sec.
func B(a Agent, tSLA float64) float64 {
	q := math.Max(1, float64(a.QueueDepth))
	return math.Min(a.RTok/q, a.WEff/tSLA) * (1 - a.Rho)
}

// Capacity returns B*log2(1+SNR) in effective bits/sec.
func Capacity(b, snr float64) float64 { return b * math.Log2(1+snr) }

// Row is one entry of the capacity table.
type Row struct {
	AgentID  string  `json:"agent_id"`
	Tier     string  `json:"tier,omitempty"`
	B        float64 `json:"bandwidth_tok_per_s"`
	SNR      float64 `json:"snr"`
	Capacity float64 `json:"capacity_bits_per_s"`
}

// Table computes B, SNR and C for every agent, sorted by agent ID.
func Table(agents []Agent, tSLA float64) ([]Row, error) {
	if !fin(tSLA) || tSLA <= 0 {
		return nil, inv("t_sla_seconds must be > 0")
	}
	rows := make([]Row, 0, len(agents))
	seen := map[string]bool{}
	for _, a := range agents {
		if err := a.validate(); err != nil {
			return nil, err
		}
		if seen[a.ID] {
			return nil, inv("duplicate agent id %s", a.ID)
		}
		seen[a.ID] = true
		b, s := B(a, tSLA), SNR(a.Telemetry)
		rows = append(rows, Row{a.ID, a.Tier, rnd(b), rnd(s), rnd(Capacity(b, s))})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].AgentID < rows[j].AgentID })
	return rows, nil
}

// Overhead is delta_C_coord(m) = Handoff*m + CrossTalk*m(m-1)/2 (bits/sec).
type Overhead struct {
	Handoff   float64 `json:"handoff_bits_per_s"`
	CrossTalk float64 `json:"cross_talk_bits_per_s"`
}

// Loss returns the capacity lost to coordinating m subagents; m=0 costs 0.
func (o Overhead) Loss(m int) float64 {
	if m <= 0 {
		return 0
	}
	return o.Handoff*float64(m) + o.CrossTalk*float64(m*(m-1))/2
}

// PlanRequest is the input to Plan.
type PlanRequest struct {
	IReqBits   float64  `json:"i_req_bits"`
	TSLA       float64  `json:"t_sla_seconds"`
	BudgetUSD  float64  `json:"budget_usd"` // K_budget, already capped by the Kelly gate
	Gamma      float64  `json:"gamma"`      // local sufficiency margin, default 1
	Self       Agent    `json:"self"`
	Candidates []Agent  `json:"candidates"`
	Overhead   Overhead `json:"overhead"`
	MaxFanout  int      `json:"max_fanout"` // 0 = all candidates
}

// Allocation is one water-filling result line.
type Allocation struct {
	AgentID  string  `json:"agent_id"`
	Effort   float64 `json:"effort"`          // w_i
	CostUSD  float64 `json:"cost_usd"`        // cost_i * w_i
	Rate     float64 `json:"rate_bits_per_s"` // B_i*log2(1+w_i*SNR_i/sigma_i^2)
	ShareBit float64 `json:"share_bits"`      // portion of I_req
}

// Mode of a plan.
const (
	ModeLocal      = "LOCAL"
	ModeDelegate   = "DELEGATE"
	ModeInfeasible = "INFEASIBLE"
)

// Plan is the delegation result.
type Plan struct {
	Mode          string        `json:"mode"`
	Reason        string        `json:"reason"`
	CReq          float64       `json:"c_req_bits_per_s"`
	CSelf         float64       `json:"c_self_bits_per_s"`
	Fanout        int           `json:"fanout"`
	GrossCapacity float64       `json:"gross_capacity_bits_per_s"`
	CoordLoss     float64       `json:"coordination_loss_bits_per_s"`
	NetCapacity   float64       `json:"net_capacity_bits_per_s"`
	TotalCostUSD  float64       `json:"total_cost_usd"`
	Allocations   []Allocation  `json:"allocations"`
	FanoutCurve   []FanoutPoint `json:"fanout_curve"`
}

// FanoutPoint records the net capacity achieved at fan-out m.
type FanoutPoint struct {
	M     int     `json:"m"`
	Gross float64 `json:"gross"`
	Loss  float64 `json:"loss"`
	Net   float64 `json:"net"`
	Cost  float64 `json:"cost_usd"`
}

type cand struct {
	id      string
	b, s, c float64
	eff     float64 // b*s/c, marginal rate per dollar at zero effort
}

// WaterFill maximises sum_i B_i*log2(1+w_i*s_i) subject to sum_i c_i*w_i <= K,
// w_i >= 0. KKT: w_i = max(0, nu*B_i/c_i - 1/s_i) where nu is the common
// water level fixed by the budget. Zero-cost agents are rejected earlier.
func waterFill(cs []cand, K float64) []float64 {
	order := make([]int, len(cs))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		if cs[order[a]].eff != cs[order[b]].eff {
			return cs[order[a]].eff > cs[order[b]].eff
		}
		return cs[order[a]].id < cs[order[b]].id
	})
	w := make([]float64, len(cs))
	var sumB, sumCs float64 // sum b_i, sum c_i/s_i over the active prefix
	nu := 0.0
	active := 0
	for k, i := range order {
		c := cs[i]
		// Budget identity: nu*sum(b_i) - sum(c_i/s_i) = K over the active set.
		nSumB, nC := sumB+c.b, sumCs+c.c/c.s
		level := (K + nC) / nSumB
		if level*c.b/c.c <= 1/c.s { // agent k would get w<=0 at this level
			break
		}
		sumB, sumCs, nu, active = nSumB, nC, level, k+1
	}
	for _, i := range order[:active] {
		c := cs[i]
		w[i] = math.Max(0, nu*c.b/c.c-1/c.s)
	}
	return w
}

// Delegate decides local vs delegate and allocates effort across subagents.
func Delegate(req PlanRequest) (Plan, error) { return plan(req) }

func plan(req PlanRequest) (Plan, error) {
	if !fin(req.IReqBits) || req.IReqBits <= 0 {
		return Plan{}, inv("i_req_bits must be > 0")
	}
	if !fin(req.TSLA) || req.TSLA <= 0 {
		return Plan{}, inv("t_sla_seconds must be > 0")
	}
	if !fin(req.BudgetUSD) || req.BudgetUSD < 0 {
		return Plan{}, inv("budget_usd must be >= 0")
	}
	if req.Gamma == 0 {
		req.Gamma = 1
	}
	if !fin(req.Gamma) || req.Gamma <= 0 {
		return Plan{}, inv("gamma must be > 0")
	}
	if !fin(req.Overhead.Handoff) || req.Overhead.Handoff < 0 || !fin(req.Overhead.CrossTalk) || req.Overhead.CrossTalk < 0 {
		return Plan{}, inv("overhead terms must be finite and >= 0")
	}
	if req.MaxFanout < 0 {
		return Plan{}, inv("max_fanout must be >= 0")
	}
	if err := req.Self.validate(); err != nil {
		return Plan{}, err
	}
	seen := map[string]bool{req.Self.ID: true}
	var cs []cand
	for _, a := range req.Candidates {
		if err := a.validate(); err != nil {
			return Plan{}, err
		}
		if seen[a.ID] {
			return Plan{}, inv("duplicate agent id %s", a.ID)
		}
		seen[a.ID] = true
		if a.CostPerUnit <= 0 {
			return Plan{}, inv("agent %s: delegate cost_per_unit must be > 0", a.ID)
		}
		b := B(a, req.TSLA)
		s := SNR(a.Telemetry) / a.noise()
		if b <= 0 || s <= 0 {
			continue // dead channel, cannot carry information
		}
		cs = append(cs, cand{id: a.ID, b: b, s: s, c: a.CostPerUnit, eff: b * s / a.CostPerUnit})
	}
	sort.SliceStable(cs, func(i, j int) bool {
		if cs[i].eff != cs[j].eff {
			return cs[i].eff > cs[j].eff
		}
		return cs[i].id < cs[j].id
	})

	p := Plan{CReq: req.IReqBits / req.TSLA}
	selfSNR := SNR(req.Self.Telemetry)
	p.CSelf = Capacity(B(req.Self, req.TSLA), selfSNR)
	p.Allocations = []Allocation{}
	p.FanoutCurve = []FanoutPoint{}

	maxM := len(cs)
	if req.MaxFanout > 0 && req.MaxFanout < maxM {
		maxM = req.MaxFanout
	}
	bestNet, bestM := math.Inf(-1), 0
	var bestAlloc []Allocation
	var bestGross, bestLoss, bestCost float64
	if req.BudgetUSD > 0 {
		for m := 1; m <= maxM; m++ {
			sub := cs[:m]
			w := waterFill(sub, req.BudgetUSD)
			var gross, cost float64
			al := make([]Allocation, 0, m)
			for i, c := range sub {
				if w[i] <= 0 {
					continue
				}
				rate := c.b * math.Log2(1+w[i]*c.s)
				gross += rate
				cost += c.c * w[i]
				al = append(al, Allocation{AgentID: c.id, Effort: rnd(w[i]), CostUSD: rnd(c.c * w[i]), Rate: rnd(rate)})
			}
			loss := req.Overhead.Loss(len(al))
			net := gross - loss
			p.FanoutCurve = append(p.FanoutCurve, FanoutPoint{M: len(al), Gross: rnd(gross), Loss: rnd(loss), Net: rnd(net), Cost: rnd(cost)})
			if net > bestNet+1e-12 {
				bestNet, bestM, bestAlloc, bestGross, bestLoss, bestCost = net, len(al), al, gross, loss, cost
			}
		}
	}

	selfOK := p.CSelf >= req.Gamma*p.CReq
	delegateOK := bestM > 0 && bestNet > p.CSelf && bestNet >= req.Gamma*p.CReq
	switch {
	case selfOK:
		p.Mode, p.Reason = ModeLocal, "orchestrator capacity meets gamma*C_req"
	case delegateOK:
		p.Mode, p.Reason = ModeDelegate, "net delegated capacity exceeds C_self and gamma*C_req"
		p.Fanout, p.GrossCapacity, p.CoordLoss, p.NetCapacity, p.TotalCostUSD = bestM, rnd(bestGross), rnd(bestLoss), rnd(bestNet), rnd(bestCost)
		total := 0.0
		for _, a := range bestAlloc {
			total += a.Rate
		}
		for i := range bestAlloc {
			bestAlloc[i].ShareBit = rnd(req.IReqBits * bestAlloc[i].Rate / total)
		}
		p.Allocations = bestAlloc
	case bestM > 0 && bestNet <= p.CSelf:
		p.Mode, p.Reason = ModeInfeasible, "coordination overhead consumes capacity gain; delegation rejected and local capacity is insufficient"
		p.NetCapacity = rnd(bestNet)
		p.CoordLoss = rnd(bestLoss)
		p.GrossCapacity = rnd(bestGross)
	case bestM > 0:
		p.Mode, p.Reason = ModeInfeasible, "net capacity below gamma*C_req within budget and deadline"
		p.NetCapacity, p.CoordLoss, p.GrossCapacity = rnd(bestNet), rnd(bestLoss), rnd(bestGross)
	default:
		p.Mode, p.Reason = ModeInfeasible, "no budget or no usable delegate channel"
	}
	p.CReq, p.CSelf = rnd(p.CReq), rnd(p.CSelf)
	return p, nil
}

func rnd(x float64) float64 { return math.Round(x*1e9) / 1e9 }
