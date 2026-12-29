package model

import (
	"bytes"
	"errors"
	"math"
	"math/rand"
	"testing"

	"github.com/shaoyanji/bountystash/internal/decision/kelly"
)

func synth(n int, seed int64, overconf bool) []Trace {
	r := rand.New(rand.NewSource(seed))
	ts := make([]Trace, n)
	for i := range ts {
		s := r.Float64()
		truth := s
		if overconf { // model says s but truth is pulled toward 0.5
			truth = 0.5 + 0.4*(s-0.5)
		}
		ts[i] = Trace{Seq: int64(i + 1), Score: s, Label: r.Float64() < truth, Features: []float64{r.NormFloat64(), r.NormFloat64()}}
	}
	return ts
}

func TestBetaPosterior(t *testing.T) {
	ts := []Trace{{Seq: 1, Score: .5, Label: true}, {Seq: 2, Score: .5, Label: true}, {Seq: 3, Score: .5, Label: false}}
	v, err := Build("ctx", "", ts, Config{Prior: Prior{1, 1}})
	if err != nil {
		t.Fatal(err)
	}
	if v.Policy.Posterior != (Prior{3, 2}) || math.Abs(v.Policy.PosteriorP-0.6) > 1e-12 {
		t.Fatalf("%+v", v.Policy)
	}
}

func TestPAVAMonotoneAndImprovesBrier(t *testing.T) {
	v, err := Build("c", "", synth(600, 1, true), Config{})
	if err != nil {
		t.Fatal(err)
	}
	if v.Policy.Calibrator.Method != "isotonic" {
		t.Fatal(v.Policy.Calibrator.Method)
	}
	prev := -1.0
	for _, b := range v.Policy.Calibrator.Blocks {
		if b.Value < prev {
			t.Fatalf("non-monotone blocks")
		}
		prev = b.Value
	}
	if v.Metrics.BrierCal >= v.Metrics.BrierRaw || v.Metrics.ECECal >= v.Metrics.ECERaw {
		t.Fatalf("calibration did not help: %+v", v.Metrics)
	}
	// Apply is monotone non-decreasing.
	last := -1.0
	for s := 0.0; s <= 1; s += 0.01 {
		p := v.Policy.Calibrator.Apply(s)
		if p < last-1e-12 {
			t.Fatal("Apply not monotone")
		}
		last = p
	}
}

func TestTemperatureFallbackShrinksOverconfidence(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	var ts []Trace
	for i := 0; i < 25; i++ {
		s := 0.95
		if i%2 == 0 {
			s = 0.05
		}
		truth := 0.5 + 0.2*(s-0.5)
		ts = append(ts, Trace{Seq: int64(i), Score: s, Label: r.Float64() < truth})
	}
	v, _ := Build("c", "", ts, Config{})
	if v.Policy.Calibrator.Method != "temperature" || v.Policy.Calibrator.Temperature <= 1 {
		t.Fatalf("%+v", v.Policy.Calibrator)
	}
	if p := v.Policy.Calibrator.Apply(0.95); p >= 0.95 {
		t.Fatalf("not shrunk: %v", p)
	}
}

func TestOODInflation(t *testing.T) {
	base := synth(200, 4, false)
	in, _ := Build("c", "", base, Config{QueryFeatures: []float64{0, 0}})
	out, _ := Build("c", "", base, Config{QueryFeatures: []float64{20, 20}})
	if out.Policy.SigmaP2 <= in.Policy.SigmaP2 || !out.Metrics.OODActive {
		t.Fatalf("ood sigma %v <= %v", out.Policy.SigmaP2, in.Policy.SigmaP2)
	}
	small, _ := Build("c", "", base[:5], Config{})
	if small.Policy.SigmaP2 <= in.Policy.SigmaP2 {
		t.Fatal("small-n not inflated")
	}
	empty, _ := Build("c", "", nil, Config{})
	if empty.Policy.SigmaP2 < 0.1 || empty.Policy.Calibrator.Method != "identity" {
		t.Fatalf("%+v", empty.Policy)
	}
	if empty.Policy.SigmaP2 > 0.25 {
		t.Fatal("cap exceeded")
	}
}

func TestOODFeedsKellyShrinkTowardAbstain(t *testing.T) {
	base := synth(100, 4, false)
	in, _ := Build("c", "", base, Config{QueryFeatures: []float64{0, 0}})
	out, _ := Build("c", "", base, Config{QueryFeatures: []float64{30, 30}})
	tbl, _ := kelly.Binary(0.62, 1, 1)
	run := func(s float64) kelly.Verdict {
		p := kelly.DefaultParams()
		p.BankrollUSD, p.SigmaP2, p.DMax = 1000, s, 0.5
		v, _ := kelly.Evaluate(tbl, p)
		return v
	}
	if run(out.Policy.SigmaP2).AdjustedKelly >= run(in.Policy.SigmaP2).AdjustedKelly {
		t.Fatal("OOD must reduce stake")
	}
}

func TestEmpiricalModel(t *testing.T) {
	var ts []Trace
	r := rand.New(rand.NewSource(9))
	for i := 0; i < 60; i++ {
		x := 0.3 + 0.5*r.NormFloat64()
		ts = append(ts, Trace{Seq: int64(i), Score: 0.5, Label: x > 0, Payoff: x, HasPayoff: true})
	}
	v, err := Build("c", "", ts, Config{HalfLife: 30})
	if err != nil {
		t.Fatal(err)
	}
	if v.Policy.Kind != KindEmpirical {
		t.Fatal(v.Policy.Kind)
	}
	if _, err := kelly.Validate(v.Policy.Outcomes); err != nil {
		t.Fatalf("outcome table invalid: %v", err)
	}
	worst := math.Inf(1)
	for _, o := range ts {
		worst = math.Min(worst, o.Payoff)
	}
	if kelly.MinReturn(v.Policy.Outcomes) >= worst {
		t.Fatal("tail pad missing")
	}
}

func TestRejectsBadInput(t *testing.T) {
	for _, tr := range []Trace{{Score: math.NaN()}, {Score: 1.5}, {Score: .5, HasPayoff: true, Payoff: math.Inf(1)}, {Score: .5, Features: []float64{math.NaN()}}} {
		if _, err := Build("c", "", []Trace{tr}, Config{}); !errors.Is(err, ErrInvalid) {
			t.Errorf("accepted %+v", tr)
		}
	}
}

func TestDeterminism100RunsAndOrderInvariance(t *testing.T) {
	ts := synth(300, 11, true)
	cfg := Config{QueryFeatures: []float64{0.5, -0.2}, Vertical: "cve_terminal"}
	first, err := Build("ctxsha", "", ts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		v, _ := Build("ctxsha", "", ts, cfg)
		if !bytes.Equal(v.PolicyJSON, first.PolicyJSON) || v.Digest != first.Digest || v.ID != first.ID {
			t.Fatalf("run %d differs", i)
		}
	}
	rev := make([]Trace, len(ts))
	for i := range ts {
		rev[len(ts)-1-i] = ts[i]
	}
	v, _ := Build("ctxsha", "", rev, cfg)
	if v.Digest != first.Digest {
		t.Fatal("digest depends on input order")
	}
	more, _ := Build("ctxsha", first.Digest, append(ts, Trace{Seq: 999, Score: .5, Label: true}), cfg)
	if more.Digest == first.Digest || more.ParentDigest != first.Digest {
		t.Fatal("new trace must change digest and link parent")
	}
}
