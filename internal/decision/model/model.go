// Package model builds content-addressed decision models from append-only
// outcome and evaluation traces: Beta-Binomial posterior, isotonic (PAVA)
// calibration with a temperature-scaling fallback, OOD uncertainty inflation,
// and a deterministic JSON policy artifact.
//
// Build is a pure function of its input; there is no clock and no randomness.
package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/shaoyanji/bountystash/internal/decision/kelly"
)

// Kind of distribution model.
const (
	KindBetaBinomial = "beta_binomial"
	KindEmpirical    = "empirical_weighted"
)

// Trace is one append-only observation. Score is the raw predicted
// probability (from an agent or eval harness); Label is the realised binary
// outcome. Payoff is the realised net return when HasPayoff is set.
type Trace struct {
	Seq       int64     `json:"seq"`
	Score     float64   `json:"score"`
	Label     bool      `json:"label"`
	Payoff    float64   `json:"payoff,omitempty"`
	HasPayoff bool      `json:"has_payoff,omitempty"`
	Features  []float64 `json:"features,omitempty"`
}

// Prior is a Beta(Alpha, Beta) prior.
type Prior struct {
	Alpha float64 `json:"alpha"`
	Beta  float64 `json:"beta"`
}

// Config tunes the builder. Zero values are replaced by defaults.
type Config struct {
	Prior         Prior     `json:"prior"`
	NMin          int       `json:"n_min"`          // minimum samples before OOD inflation stops
	OODThreshold  float64   `json:"ood_threshold"`  // standardised feature distance
	IsotonicMin   int       `json:"isotonic_min"`   // below this use temperature scaling
	HalfLife      float64   `json:"half_life"`      // recency half-life in traces for empirical weights; 0 = uniform
	TailPad       float64   `json:"tail_pad"`       // extra loss depth added as a pseudo-atom, fraction of worst loss
	QueryFeatures []float64 `json:"query_features"` // current context features for OOD check
	Vertical      string    `json:"vertical"`       // informational, part of the digest
	Continuous    bool      `json:"continuous"`     // force empirical payoff model
	EmpiricalMin  int       `json:"empirical_min"`  // min payoff samples for empirical model
}

func (c Config) withDefaults() Config {
	if c.Prior.Alpha <= 0 || c.Prior.Beta <= 0 {
		c.Prior = Prior{1, 1}
	}
	if c.NMin == 0 {
		c.NMin = 30
	}
	if c.OODThreshold == 0 {
		c.OODThreshold = 3
	}
	if c.IsotonicMin == 0 {
		c.IsotonicMin = 30
	}
	if c.TailPad == 0 {
		c.TailPad = 0.25
	}
	if c.EmpiricalMin == 0 {
		c.EmpiricalMin = 8
	}
	return c
}

// ErrInvalid wraps validation failures.
var ErrInvalid = errors.New("model: invalid input")

func fin(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }

// Block is one isotonic step: scores up to and including Hi map to Value.
type Block struct {
	Hi    float64 `json:"hi"`
	Value float64 `json:"value"`
	N     int     `json:"n"`
}

// Calibrator maps raw scores to calibrated probabilities.
type Calibrator struct {
	Method      string  `json:"method"` // identity | isotonic | temperature
	Blocks      []Block `json:"blocks,omitempty"`
	Temperature float64 `json:"temperature,omitempty"`
}

// Apply returns the calibrated probability for raw score s.
func (c Calibrator) Apply(s float64) float64 {
	s = math.Min(1, math.Max(0, s))
	switch c.Method {
	case "isotonic":
		for _, b := range c.Blocks {
			if s <= b.Hi {
				return b.Value
			}
		}
		if n := len(c.Blocks); n > 0 {
			return c.Blocks[n-1].Value
		}
	case "temperature":
		return sigmoid(logit(s) / c.Temperature)
	}
	return s
}

// Metrics reports calibration quality on the training traces.
type Metrics struct {
	N         int     `json:"n"`
	BrierRaw  float64 `json:"brier_raw"`
	BrierCal  float64 `json:"brier_calibrated"`
	ECERaw    float64 `json:"ece_raw"`
	ECECal    float64 `json:"ece_calibrated"`
	Bins      []Bin   `json:"reliability_bins"`
	BaseRate  float64 `json:"base_rate"`
	OODDist   float64 `json:"ood_distance"`
	OODActive bool    `json:"ood_active"`
}

// Bin is a reliability-curve point (calibrated probability vs observed rate).
type Bin struct {
	Lo       float64 `json:"lo"`
	Hi       float64 `json:"hi"`
	N        int     `json:"n"`
	MeanPred float64 `json:"mean_pred"`
	Observed float64 `json:"observed"`
}

// Rule is a cue-before-label policy rule: cues are tested in order and the
// first match emits its action. Labels (calibrated probability buckets) are
// only consulted after all cue rules fail.
type Rule struct {
	Cue    string `json:"cue"`
	Action string `json:"action"`
}

// Policy is the immutable artifact compiled from a build.
type Policy struct {
	Schema     string          `json:"schema"`
	Kind       string          `json:"kind"`
	Vertical   string          `json:"vertical"`
	Posterior  Prior           `json:"posterior"`
	PosteriorP float64         `json:"posterior_mean"`
	SigmaP2    float64         `json:"sigma_p2"`
	Calibrator Calibrator      `json:"calibrator"`
	Rules      []Rule          `json:"cue_rules"`
	TieBreak   []string        `json:"tie_break_order"`
	NMin       int             `json:"n_min"`
	Outcomes   []kelly.Outcome `json:"outcomes,omitempty"`
}

// Version is a content-addressed decision model.
type Version struct {
	ID           string          `json:"id"`
	Digest       string          `json:"digest"`
	ParentDigest string          `json:"parent_digest,omitempty"`
	ContextSHA   string          `json:"context_sha256"`
	TraceCount   int             `json:"trace_count"`
	Policy       Policy          `json:"policy"`
	PolicyJSON   json.RawMessage `json:"policy_json"`
	Metrics      Metrics         `json:"metrics"`
	Config       Config          `json:"config"`
}

// Predict returns the calibrated probability and epistemic variance for a raw
// score. If score is NaN the posterior mean is used.
func (v Version) Predict(score float64) (p, sigma2 float64) {
	if !fin(score) {
		return v.Policy.PosteriorP, v.Policy.SigmaP2
	}
	return v.Policy.Calibrator.Apply(score), v.Policy.SigmaP2
}

// Build fits a model. parent is the previous digest ("" for the first build).
// Traces are processed in Seq order (ties by input order) regardless of how
// they were supplied.
func Build(contextSHA, parent string, traces []Trace, cfg Config) (Version, error) {
	cfg = cfg.withDefaults()
	if !fin(cfg.Prior.Alpha) || !fin(cfg.Prior.Beta) || cfg.NMin < 0 || !fin(cfg.OODThreshold) || cfg.OODThreshold <= 0 || cfg.TailPad < 0 || !fin(cfg.TailPad) {
		return Version{}, fmt.Errorf("%w: bad config", ErrInvalid)
	}
	for i, t := range traces {
		if !fin(t.Score) || t.Score < 0 || t.Score > 1 {
			return Version{}, fmt.Errorf("%w: trace %d score must be in [0,1]", ErrInvalid, i)
		}
		if t.HasPayoff && (!fin(t.Payoff)) {
			return Version{}, fmt.Errorf("%w: trace %d payoff not finite", ErrInvalid, i)
		}
		for _, x := range t.Features {
			if !fin(x) {
				return Version{}, fmt.Errorf("%w: trace %d feature not finite", ErrInvalid, i)
			}
		}
	}
	for _, x := range cfg.QueryFeatures {
		if !fin(x) {
			return Version{}, fmt.Errorf("%w: query feature not finite", ErrInvalid)
		}
	}
	ts := append([]Trace(nil), traces...)
	sort.SliceStable(ts, func(i, j int) bool { return ts[i].Seq < ts[j].Seq })
	n := len(ts)

	// Beta-Binomial posterior.
	succ := 0
	for _, t := range ts {
		if t.Label {
			succ++
		}
	}
	post := Prior{cfg.Prior.Alpha + float64(succ), cfg.Prior.Beta + float64(n-succ)}
	tot := post.Alpha + post.Beta
	pMean := post.Alpha / tot
	sigma2 := post.Alpha * post.Beta / (tot * tot * (tot + 1))

	cal := fitCalibrator(ts, cfg)
	m := metrics(ts, cal)
	m.BaseRate = r12(pMean)

	kind := KindBetaBinomial
	var outcomes []kelly.Outcome
	payoffs := 0
	for _, t := range ts {
		if t.HasPayoff {
			payoffs++
		}
	}
	if payoffs >= cfg.EmpiricalMin && (cfg.Continuous || payoffs == n) {
		kind = KindEmpirical
		outcomes = empirical(ts, cfg)
		// Epistemic variance proxy: worst-case Bernoulli variance / (n+1).
		sigma2 = 0.25 / (float64(payoffs) + 1)
	}

	// OOD inflation.
	dist := ood(ts, cfg.QueryFeatures)
	m.OODDist = r12(dist)
	infl := 1.0
	if n < cfg.NMin {
		infl *= 1 + float64(cfg.NMin-n)/math.Max(1, float64(n))
		m.OODActive = true
	}
	if dist > cfg.OODThreshold {
		r := dist / cfg.OODThreshold
		infl *= 1 + r*r
		m.OODActive = true
	}
	sigma2 = math.Min(0.25, sigma2*infl)

	pol := Policy{
		Schema: "bountystash.decision.policy/v1", Kind: kind, Vertical: cfg.Vertical,
		Posterior: Prior{r12(post.Alpha), r12(post.Beta)}, PosteriorP: r12(pMean), SigmaP2: r12(sigma2),
		Calibrator: roundCal(cal),
		Rules: []Rule{
			{"insufficient_samples", "ESCALATE_HUMAN"},
			{"ood_features", "ESCALATE_HUMAN"},
			{"calibrated_p_below_break_even", "ABSTAIN"},
			{"cvar_or_ruin_binding", "HEDGE"},
			{"default", "EXECUTE"},
		},
		TieBreak: []string{"ABSTAIN", "ESCALATE_HUMAN", "HEDGE", "EXECUTE"},
		NMin:     cfg.NMin, Outcomes: outcomes,
	}
	pj, err := json.Marshal(pol)
	if err != nil {
		return Version{}, err
	}
	sum := sha256.Sum256(pj)
	digest := hex.EncodeToString(sum[:])
	return Version{
		ID: "dm_" + digest[:16], Digest: digest, ParentDigest: parent, ContextSHA: contextSHA,
		TraceCount: n, Policy: pol, PolicyJSON: pj, Metrics: m, Config: cfg,
	}, nil
}

func r12(x float64) float64 { return math.Round(x*1e12) / 1e12 }

func roundCal(c Calibrator) Calibrator {
	out := Calibrator{Method: c.Method, Temperature: r12(c.Temperature)}
	for _, b := range c.Blocks {
		out.Blocks = append(out.Blocks, Block{r12(b.Hi), r12(b.Value), b.N})
	}
	return out
}

func sigmoid(x float64) float64 { return 1 / (1 + math.Exp(-x)) }

func logit(p float64) float64 {
	const e = 1e-6
	p = math.Min(1-e, math.Max(e, p))
	return math.Log(p / (1 - p))
}

func fitCalibrator(ts []Trace, cfg Config) Calibrator {
	n := len(ts)
	if n == 0 {
		return Calibrator{Method: "identity"}
	}
	if n < cfg.IsotonicMin {
		return fitTemperature(ts)
	}
	return Calibrator{Method: "isotonic", Blocks: pava(ts)}
}

// pava runs Pool-Adjacent-Violators on (score, label) sorted by score then Seq.
func pava(ts []Trace) []Block {
	idx := make([]int, len(ts))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		ta, tb := ts[idx[a]], ts[idx[b]]
		if ta.Score != tb.Score {
			return ta.Score < tb.Score
		}
		return ta.Seq < tb.Seq
	})
	type blk struct {
		sum float64
		n   int
		hi  float64
	}
	var st []blk
	for _, i := range idx {
		y := 0.0
		if ts[i].Label {
			y = 1
		}
		st = append(st, blk{y, 1, ts[i].Score})
		for len(st) >= 2 {
			a, b := st[len(st)-2], st[len(st)-1]
			if a.sum/float64(a.n) <= b.sum/float64(b.n) {
				break
			}
			st = st[:len(st)-2]
			st = append(st, blk{a.sum + b.sum, a.n + b.n, b.hi})
		}
	}
	out := make([]Block, len(st))
	for i, b := range st {
		out[i] = Block{Hi: b.hi, Value: b.sum / float64(b.n), N: b.n}
	}
	return out
}

// fitTemperature picks T in [0.25, 8] minimising log-loss by golden section.
func fitTemperature(ts []Trace) Calibrator {
	loss := func(T float64) float64 {
		s := 0.0
		for _, t := range ts {
			p := math.Min(1-1e-9, math.Max(1e-9, sigmoid(logit(t.Score)/T)))
			if t.Label {
				s -= math.Log(p)
			} else {
				s -= math.Log(1 - p)
			}
		}
		return s
	}
	lo, hi := 0.25, 8.0
	phi := (math.Sqrt(5) - 1) / 2
	c, d := hi-phi*(hi-lo), lo+phi*(hi-lo)
	for i := 0; i < 80; i++ {
		if loss(c) < loss(d) {
			hi = d
		} else {
			lo = c
		}
		c, d = hi-phi*(hi-lo), lo+phi*(hi-lo)
	}
	return Calibrator{Method: "temperature", Temperature: (lo + hi) / 2}
}

func metrics(ts []Trace, cal Calibrator) Metrics {
	m := Metrics{N: len(ts)}
	if len(ts) == 0 {
		return m
	}
	const nb = 10
	var rawB, calB float64
	type acc struct {
		n         int
		pred, obs float64
		rawPred   float64
	}
	var bins [nb]acc
	var rawBins [nb]acc
	for _, t := range ts {
		y := 0.0
		if t.Label {
			y = 1
		}
		pc := cal.Apply(t.Score)
		rawB += (t.Score - y) * (t.Score - y)
		calB += (pc - y) * (pc - y)
		bi := binIdx(pc, nb)
		bins[bi].n++
		bins[bi].pred += pc
		bins[bi].obs += y
		ri := binIdx(t.Score, nb)
		rawBins[ri].n++
		rawBins[ri].pred += t.Score
		rawBins[ri].obs += y
	}
	n := float64(len(ts))
	m.BrierRaw, m.BrierCal = r12(rawB/n), r12(calB/n)
	ece := func(b [nb]acc) float64 {
		e := 0.0
		for _, x := range b {
			if x.n > 0 {
				e += float64(x.n) / n * math.Abs(x.pred/float64(x.n)-x.obs/float64(x.n))
			}
		}
		return r12(e)
	}
	m.ECERaw, m.ECECal = ece(rawBins), ece(bins)
	for i, b := range bins {
		bin := Bin{Lo: float64(i) / nb, Hi: float64(i+1) / nb, N: b.n}
		if b.n > 0 {
			bin.MeanPred = r12(b.pred / float64(b.n))
			bin.Observed = r12(b.obs / float64(b.n))
		}
		m.Bins = append(m.Bins, bin)
	}
	return m
}

func binIdx(p float64, nb int) int {
	i := int(p * float64(nb))
	if i >= nb {
		i = nb - 1
	}
	if i < 0 {
		i = 0
	}
	return i
}

// empirical builds a recency-weighted payoff table, merging identical
// returns, and appends a conservative tail pad atom (worst loss deepened by
// TailPad) carrying mass 1/(n+1).
func empirical(ts []Trace, cfg Config) []kelly.Outcome {
	var xs []float64
	var ws []float64
	n := len(ts)
	for i, t := range ts {
		w := 1.0
		if cfg.HalfLife > 0 {
			w = math.Pow(0.5, float64(n-1-i)/cfg.HalfLife)
		}
		xs = append(xs, t.Payoff)
		ws = append(ws, w)
	}
	tot := 0.0
	for _, w := range ws {
		tot += w
	}
	agg := map[float64]float64{}
	for i, x := range xs {
		agg[r12(x)] += ws[i] / tot
	}
	keys := make([]float64, 0, len(agg))
	for k := range agg {
		keys = append(keys, k)
	}
	sort.Float64s(keys)
	padMass := 1 / float64(len(xs)+1)
	out := make([]kelly.Outcome, 0, len(keys)+1)
	for _, k := range keys {
		out = append(out, kelly.Outcome{P: r12(agg[k] * (1 - padMass)), R: k})
	}
	if worst := keys[0]; worst < 0 && cfg.TailPad > 0 {
		out = append(out, kelly.Outcome{P: r12(padMass), R: r12(worst * (1 + cfg.TailPad))})
	} else {
		// Renormalise without a pad atom.
		for i := range out {
			out[i].P = r12(out[i].P / (1 - padMass))
		}
	}
	// Absorb rounding residue into the largest atom so the table sums to 1.
	s := 0.0
	big := 0
	for i, o := range out {
		s += o.P
		if o.P > out[big].P {
			big = i
		}
	}
	out[big].P = r12(out[big].P + (1 - s))
	return out
}

// ood returns the RMS standardised distance of q from the training centroid.
func ood(ts []Trace, q []float64) float64 {
	if len(q) == 0 {
		return 0
	}
	var rows [][]float64
	for _, t := range ts {
		if len(t.Features) == len(q) {
			rows = append(rows, t.Features)
		}
	}
	if len(rows) < 2 {
		return 0
	}
	d := len(q)
	mean := make([]float64, d)
	for _, r := range rows {
		for j := range r {
			mean[j] += r[j] / float64(len(rows))
		}
	}
	sq := 0.0
	for j := 0; j < d; j++ {
		v := 0.0
		for _, r := range rows {
			v += (r[j] - mean[j]) * (r[j] - mean[j])
		}
		sd := math.Sqrt(v / float64(len(rows)-1))
		if sd < 1e-9 {
			sd = 1e-9
		}
		z := (q[j] - mean[j]) / sd
		sq += z * z
	}
	return math.Sqrt(sq / float64(d))
}
