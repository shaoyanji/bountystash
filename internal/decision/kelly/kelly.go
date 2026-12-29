// Package kelly implements a risk-adjusted Kelly-criterion decision gate.
//
// It maximises E[ln(1+f*R)] over a discrete payoff table subject to a
// no-ruin barrier and a CVaR cap, shrinks the result for fat tails, negative
// skew and epistemic uncertainty, and maps it to a deterministic action.
//
// The package is pure standard library and has no hidden state or clock.
package kelly

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
)

// Decision is the action emitted by the gate.
type Decision string

const (
	Execute       Decision = "EXECUTE"
	Hedge         Decision = "HEDGE"
	EscalateHuman Decision = "ESCALATE_HUMAN"
	Abstain       Decision = "ABSTAIN"
)

// Binding constraint labels.
const (
	BindNone          = "none"
	BindFMax          = "f_max"
	BindNoRuin        = "no_ruin"
	BindCVaR          = "cvar"
	BindNoEdge        = "no_edge"
	BindInvalidBank   = "zero_bankroll"
	BindShrinkage     = "uncertainty_shrinkage"
	BindHumanApproval = "human_approval_threshold"
	BindMinFraction   = "min_fraction"
)

// Outcome is one atom of the payoff distribution. R is the net return per unit
// staked (win of b => R=+b, loss of a => R=-a). P is its probability.
type Outcome struct {
	P float64 `json:"p"`
	R float64 `json:"r"`
}

// Params configures the optimiser, shrinkage and gate. All fractions are
// relative to bankroll.
type Params struct {
	FMax       float64 `json:"f_max"`       // hard cap on allocation fraction, (0,1]
	LambdaFrac float64 `json:"lambda_frac"` // fractional Kelly multiplier, (0,1]
	EpsRuin    float64 `json:"eps_ruin"`    // 1+f*r_min must stay >= EpsRuin, (0,1)
	Alpha      float64 `json:"alpha"`       // CVaR confidence level, (0,1)
	DMax       float64 `json:"d_max"`       // CVaR_alpha(-f*R) cap as bankroll fraction; 0 disables

	EtaTail      float64 `json:"eta_tail"`
	EtaSkew      float64 `json:"eta_skew"`
	EtaEpistemic float64 `json:"eta_epistemic"`
	SigmaP2      float64 `json:"sigma_p2"` // posterior probability variance

	MinFraction      float64 `json:"min_fraction"`       // below this the gate abstains
	EscalateShrink   float64 `json:"escalate_shrink"`    // shrink factor below this escalates to a human
	HumanApprovalUSD float64 `json:"human_approval_usd"` // budgets above this need a human; 0 disables

	BankrollUSD float64 `json:"bankroll_usd"`
	TokenCeil   int64   `json:"token_ceiling"` // tokens approved at f=1
}

// DefaultParams returns conservative defaults. BankrollUSD must be set.
func DefaultParams() Params {
	return Params{
		FMax: 0.25, LambdaFrac: 0.5, EpsRuin: 0.05, Alpha: 0.95, DMax: 0.10,
		EtaTail: 0.10, EtaSkew: 0.25, EtaEpistemic: 8,
		SigmaP2: 0.25, MinFraction: 1e-4, EscalateShrink: 0.35,
	}
}

// Verdict is the deterministic gate output.
type Verdict struct {
	Decision            Decision `json:"decision"`
	RawKelly            float64  `json:"raw_kelly"`
	OptimalKelly        float64  `json:"optimal_kelly"`
	AdjustedKelly       float64  `json:"adjusted_kelly"`
	ShrinkFactor        float64  `json:"shrink_factor"`
	ApprovedBudgetUSD   float64  `json:"approved_budget_usd"`
	ApprovedTokenBudget int64    `json:"approved_token_budget"`
	ExpectedLogGrowth   float64  `json:"expected_log_growth"`
	CVaR95              float64  `json:"cvar95"`
	RuinMargin          float64  `json:"ruin_margin"`
	BindingConstraint   string   `json:"binding_constraint"`
	Skewness            float64  `json:"skewness"`
	ExcessKurtosis      float64  `json:"excess_kurtosis"`
	RationaleHash       string   `json:"rationale_hash"`
}

// ErrInvalid wraps every input-validation failure.
var ErrInvalid = errors.New("kelly: invalid input")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

func finite(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }

// Binary builds the two-atom table: win b with probability p, lose a otherwise.
func Binary(p, b, a float64) ([]Outcome, error) {
	if !finite(p) || p < 0 || p > 1 {
		return nil, invalid("p must be in [0,1]")
	}
	if !finite(b) || b <= 0 {
		return nil, invalid("win multiple b must be finite and > 0")
	}
	if !finite(a) || a <= 0 {
		return nil, invalid("loss multiple a must be finite and > 0")
	}
	return []Outcome{{P: p, R: b}, {P: 1 - p, R: -a}}, nil
}

// BinaryRaw is the closed form f = p/a - (1-p)/b (may be negative).
func BinaryRaw(p, b, a float64) float64 { return p/a - (1-p)/b }

// BinaryCapped returns the closed-form binary Kelly fraction clamped to
// [0, min(fMax, ruinCap)], where ruinCap = (1-epsRuin)/a is the largest stake
// that keeps 1 - f*a >= epsRuin. Because the log-growth objective is concave,
// clamping the unconstrained optimum equals optimising on the capped interval.
//
// It fails closed: non-finite inputs, p outside [0,1], b <= 0, a <= 0,
// fMax <= 0 or epsRuin outside (0,1) all return 0.
func BinaryCapped(p, b, a, fMax, epsRuin float64) float64 {
	if !finite(p) || p < 0 || p > 1 || !finite(b) || b <= 0 || !finite(a) || a <= 0 ||
		!finite(fMax) || fMax <= 0 || !finite(epsRuin) || epsRuin <= 0 || epsRuin >= 1 {
		return 0
	}
	upper := math.Min(fMax, (1-epsRuin)/a)
	f := BinaryRaw(p, b, a)
	if !finite(f) {
		return 0
	}
	return clamp(f, 0, upper)
}

// Validate checks a payoff table and returns it normalised (probabilities sum
// to 1 within 1e-9). Atoms with zero probability are dropped.
func Validate(out []Outcome) ([]Outcome, error) {
	if len(out) == 0 {
		return nil, invalid("empty outcome table")
	}
	sum := 0.0
	for i, o := range out {
		if !finite(o.P) || o.P < 0 {
			return nil, invalid("outcome %d: probability must be finite and >= 0", i)
		}
		if !finite(o.R) {
			return nil, invalid("outcome %d: return must be finite", i)
		}
		sum += o.P
	}
	if math.Abs(sum-1) > 1e-9 {
		return nil, invalid("probabilities sum to %.12g, want 1", sum)
	}
	res := make([]Outcome, 0, len(out))
	for _, o := range out {
		if o.P > 0 {
			res = append(res, Outcome{P: o.P / sum, R: o.R})
		}
	}
	return res, nil
}

// Validate checks parameter ranges.
func (p Params) Validate() error {
	switch {
	case !finite(p.FMax) || p.FMax <= 0 || p.FMax > 1:
		return invalid("f_max must be in (0,1]")
	case !finite(p.LambdaFrac) || p.LambdaFrac <= 0 || p.LambdaFrac > 1:
		return invalid("lambda_frac must be in (0,1]")
	case !finite(p.EpsRuin) || p.EpsRuin <= 0 || p.EpsRuin >= 1:
		return invalid("eps_ruin must be in (0,1)")
	case !finite(p.Alpha) || p.Alpha <= 0 || p.Alpha >= 1:
		return invalid("alpha must be in (0,1)")
	case !finite(p.DMax) || p.DMax < 0:
		return invalid("d_max must be finite and >= 0")
	case !finite(p.EtaTail) || p.EtaTail < 0 || !finite(p.EtaSkew) || p.EtaSkew < 0 || !finite(p.EtaEpistemic) || p.EtaEpistemic < 0:
		return invalid("eta coefficients must be finite and >= 0")
	case !finite(p.SigmaP2) || p.SigmaP2 < 0 || p.SigmaP2 > 0.25:
		return invalid("sigma_p2 must be in [0,0.25]")
	case !finite(p.MinFraction) || p.MinFraction < 0:
		return invalid("min_fraction must be finite and >= 0")
	case !finite(p.EscalateShrink) || p.EscalateShrink < 0 || p.EscalateShrink > 1:
		return invalid("escalate_shrink must be in [0,1]")
	case !finite(p.HumanApprovalUSD) || p.HumanApprovalUSD < 0:
		return invalid("human_approval_usd must be finite and >= 0")
	case !finite(p.BankrollUSD) || p.BankrollUSD < 0:
		return invalid("bankroll_usd must be finite and >= 0")
	case p.TokenCeil < 0:
		return invalid("token_ceiling must be >= 0")
	}
	return nil
}

// LogGrowth returns E[ln(1+f*R)]; -Inf if f breaches ruin on any atom.
func LogGrowth(out []Outcome, f float64) float64 {
	g := 0.0
	for _, o := range out {
		x := 1 + f*o.R
		if x <= 0 {
			return math.Inf(-1)
		}
		g += o.P * math.Log(x)
	}
	return g
}

// MinReturn is r_min, the worst return in the table.
func MinReturn(out []Outcome) float64 {
	m := math.Inf(1)
	for _, o := range out {
		m = math.Min(m, o.R)
	}
	return m
}

// RuinCap is the largest f with 1 + f*r_min >= eps. +Inf if r_min >= 0.
func RuinCap(out []Outcome, eps float64) float64 {
	rmin := MinReturn(out)
	if rmin >= 0 {
		return math.Inf(1)
	}
	return (1 - eps) / -rmin
}

// CVaR returns CVaR_alpha of the loss -f*R: the mean loss over the worst
// (1-alpha) probability mass. It is linear in f for f >= 0.
func CVaR(out []Outcome, f, alpha float64) float64 {
	type atom struct{ p, loss float64 }
	atoms := make([]atom, len(out))
	for i, o := range out {
		atoms[i] = atom{o.P, -f * o.R}
	}
	sort.SliceStable(atoms, func(i, j int) bool { return atoms[i].loss > atoms[j].loss })
	tail := 1 - alpha
	remaining, acc := tail, 0.0
	for _, a := range atoms {
		w := math.Min(a.p, remaining)
		acc += w * a.loss
		remaining -= w
		if remaining <= 1e-15 {
			break
		}
	}
	return acc / tail
}

// Moments returns skewness and excess kurtosis of R. Zero variance yields 0, 0.
func Moments(out []Outcome) (skew, exKurt float64) {
	mean := 0.0
	for _, o := range out {
		mean += o.P * o.R
	}
	var m2, m3, m4 float64
	for _, o := range out {
		d := o.R - mean
		m2 += o.P * d * d
		m3 += o.P * d * d * d
		m4 += o.P * d * d * d * d
	}
	if m2 < 1e-18 {
		return 0, 0
	}
	return m3 / math.Pow(m2, 1.5), m4/(m2*m2) - 3
}

// Optimize maximises E[ln(1+fR)] on [0, fUpper]. The objective is strictly
// concave when R is non-degenerate, so its derivative is strictly decreasing
// and bisection on g'(f) finds the unique maximiser. fUpper may be +Inf only
// if a loss atom exists (g' then crosses zero); it is clamped to ruinCap.
func Optimize(out []Outcome, fUpper float64) float64 {
	if fUpper <= 0 {
		return 0
	}
	deriv := func(f float64) float64 {
		s := 0.0
		for _, o := range out {
			s += o.P * o.R / (1 + f*o.R)
		}
		return s
	}
	if deriv(0) <= 0 {
		return 0
	}
	if math.IsInf(fUpper, 1) {
		return fUpper // unbounded, caller must always pass a finite cap
	}
	if deriv(fUpper) >= 0 {
		return fUpper
	}
	lo, hi := 0.0, fUpper
	for i := 0; i < 200; i++ {
		mid := 0.5 * (lo + hi)
		if deriv(mid) > 0 {
			lo = mid
		} else {
			hi = mid
		}
	}
	return 0.5 * (lo + hi)
}

// Shrink is the denominator of the shrinkage formula.
func Shrink(kappa, skew, sigmaP2 float64, p Params) float64 {
	return 1 + p.EtaTail*math.Max(0, kappa) + p.EtaSkew*math.Max(0, -skew) + p.EtaEpistemic*sigmaP2
}

// Evaluate runs the full gate on a payoff table. Zero bankroll fails closed
// with ABSTAIN. Malformed numeric input returns ErrInvalid.
func Evaluate(table []Outcome, p Params) (Verdict, error) {
	if err := p.Validate(); err != nil {
		return Verdict{}, err
	}
	out, err := Validate(table)
	if err != nil {
		return Verdict{}, err
	}
	rmin := MinReturn(out)
	skew, kurt := Moments(out)
	v := Verdict{Skewness: round(skew), ExcessKurtosis: round(kurt), RuinMargin: 1 - p.EpsRuin}

	ruinCap := RuinCap(out, p.EpsRuin)
	maxCap := p.FMax
	if rmin >= 0 {
		// No losing atom: log growth grows without bound; only f_max binds.
		ruinCap = math.Inf(1)
	}
	// Raw Kelly: unconstrained apart from the ruin barrier (and finite domain).
	rawCap := ruinCap
	if math.IsInf(rawCap, 1) {
		rawCap = 1
	}
	v.RawKelly = Optimize(out, rawCap)

	cvarCap := math.Inf(1)
	if p.DMax > 0 {
		if unit := CVaR(out, 1, p.Alpha); unit > 0 {
			cvarCap = p.DMax / unit
		}
	}
	upper, bind := maxCap, BindFMax
	if ruinCap < upper {
		upper, bind = ruinCap, BindNoRuin
	}
	if cvarCap < upper {
		upper, bind = cvarCap, BindCVaR
	}
	fOpt := Optimize(out, upper)
	if fOpt < upper-1e-12 {
		bind = BindNone // interior optimum: no constraint binds
	}
	v.OptimalKelly = fOpt

	den := Shrink(kurt, skew, p.SigmaP2, p)
	v.ShrinkFactor = p.LambdaFrac / den
	fAdj := clamp(p.LambdaFrac*fOpt/den, 0, p.FMax)
	v.AdjustedKelly = fAdj
	if fOpt > 0 && bind == BindNone && v.ShrinkFactor < 1 {
		bind = BindShrinkage
	}

	v.ApprovedBudgetUSD = fAdj * p.BankrollUSD
	v.ApprovedTokenBudget = int64(math.Floor(fAdj * float64(p.TokenCeil)))
	v.ExpectedLogGrowth = LogGrowth(out, fAdj)
	v.CVaR95 = CVaR(out, fAdj, 0.95)
	v.RuinMargin = 1 + fAdj*rmin - p.EpsRuin

	switch {
	case p.BankrollUSD <= 0:
		v.Decision, bind = Abstain, BindInvalidBank
		v.ApprovedBudgetUSD, v.ApprovedTokenBudget, v.AdjustedKelly = 0, 0, 0
		v.ExpectedLogGrowth, v.CVaR95, v.RuinMargin = 0, 0, 1-p.EpsRuin
	case fOpt <= 0:
		v.Decision, bind = Abstain, BindNoEdge
	case fAdj < p.MinFraction:
		v.Decision, bind = Abstain, BindMinFraction
	case v.ShrinkFactor/p.LambdaFrac < p.EscalateShrink:
		v.Decision, bind = EscalateHuman, BindShrinkage
	case p.HumanApprovalUSD > 0 && v.ApprovedBudgetUSD > p.HumanApprovalUSD:
		v.Decision, bind = EscalateHuman, BindHumanApproval
	case bind == BindCVaR || bind == BindNoRuin:
		v.Decision = Hedge
	default:
		v.Decision = Execute
	}
	v.BindingConstraint = bind
	v.RationaleHash = rationaleHash(out, p, v)
	roundVerdict(&v)
	return v, nil
}

// Frontier samples (f, growth, cvar) for n+1 points on [0, upper] for the
// console risk-frontier view.
type FrontierPoint struct {
	F      float64 `json:"f"`
	Growth float64 `json:"expected_log_growth"`
	CVaR   float64 `json:"cvar"`
}

// Frontier returns the sampled curve up to the tightest hard cap.
func Frontier(table []Outcome, p Params, n int) ([]FrontierPoint, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	out, err := Validate(table)
	if err != nil {
		return nil, err
	}
	if n < 2 || n > 1000 {
		return nil, invalid("n must be in [2,1000]")
	}
	upper := math.Min(p.FMax, RuinCap(out, p.EpsRuin))
	pts := make([]FrontierPoint, n+1)
	for i := range pts {
		f := upper * float64(i) / float64(n)
		pts[i] = FrontierPoint{F: round(f), Growth: round(LogGrowth(out, f)), CVaR: round(CVaR(out, f, p.Alpha))}
	}
	return pts, nil
}

func clamp(x, lo, hi float64) float64 { return math.Min(hi, math.Max(lo, x)) }

// round trims to 12 decimals so output bytes do not depend on FMA or
// platform-specific last-bit differences.
func round(x float64) float64 {
	if !finite(x) {
		return x
	}
	return math.Round(x*1e12) / 1e12
}

func roundVerdict(v *Verdict) {
	for _, p := range []*float64{&v.RawKelly, &v.OptimalKelly, &v.AdjustedKelly, &v.ShrinkFactor,
		&v.ApprovedBudgetUSD, &v.ExpectedLogGrowth, &v.CVaR95, &v.RuinMargin} {
		*p = round(*p)
	}
}

func rationaleHash(out []Outcome, p Params, v Verdict) string {
	rounded := make([]Outcome, len(out))
	for i, o := range out {
		rounded[i] = Outcome{round(o.P), round(o.R)}
	}
	payload := struct {
		Outcomes []Outcome `json:"outcomes"`
		Params   Params    `json:"params"`
		Decision Decision  `json:"decision"`
		Adjusted float64   `json:"adjusted"`
		Binding  string    `json:"binding"`
	}{rounded, p, v.Decision, round(v.AdjustedKelly), v.BindingConstraint}
	b, _ := json.Marshal(payload)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
