package kelly

import (
	"errors"
	"math"
	"math/rand"
	"reflect"
	"testing"
)

func randTable(r *rand.Rand) []Outcome {
	n := 2 + r.Intn(5)
	w := make([]float64, n)
	sum := 0.0
	for i := range w {
		w[i] = 0.05 + r.Float64()
		sum += w[i]
	}
	out := make([]Outcome, n)
	for i := range out {
		out[i] = Outcome{P: w[i] / sum, R: -0.9 + 3.4*r.Float64()}
	}
	return out
}

func TestBinaryClosedFormMatchesSolver(t *testing.T) {
	cases := [][3]float64{{0.6, 1, 1}, {0.55, 2, 1}, {0.4, 3, 0.5}, {0.7, 0.8, 1.5}}
	for _, c := range cases {
		out, err := Binary(c[0], c[1], c[2])
		if err != nil {
			t.Fatal(err)
		}
		raw := BinaryRaw(c[0], c[1], c[2])
		got := Optimize(out, RuinCap(out, 0.01))
		if want := math.Max(0, raw); math.Abs(got-want) > 1e-9 {
			t.Errorf("p=%v b=%v a=%v: solver %v closed form %v", c[0], c[1], c[2], got, want)
		}
	}
}

// Independent oracle: dense grid search over f.
func gridMax(out []Outcome, upper float64) (bestF, bestG float64) {
	const n = 20000
	bestG = math.Inf(-1)
	for i := 0; i <= n; i++ {
		f := upper * float64(i) / n
		if g := LogGrowth(out, f); g > bestG {
			bestF, bestG = f, g
		}
	}
	return
}

func TestOptimizeMatchesGridOracle(t *testing.T) {
	r := rand.New(rand.NewSource(42))
	checked := 0
	for i := 0; i < 300; i++ {
		out := randTable(r)
		upper := math.Min(0.8, RuinCap(out, 0.05))
		f := Optimize(out, upper)
		gf, gg := gridMax(out, upper)
		if LogGrowth(out, f) < gg-1e-9 {
			t.Fatalf("case %d: solver growth %v below grid %v", i, LogGrowth(out, f), gg)
		}
		if math.Abs(f-gf) > upper/20000*2+1e-6 && gg > 1e-9 {
			t.Fatalf("case %d: f=%v grid=%v", i, f, gf)
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("no cases")
	}
}

func TestConcavityAlongGrid(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	for i := 0; i < 100; i++ {
		out := randTable(r)
		up := math.Min(0.9, RuinCap(out, 0.05))
		for k := 1; k < 100; k++ {
			a, b, c := up*float64(k-1)/100, up*float64(k)/100, up*float64(k+1)/100
			if LogGrowth(out, a)+LogGrowth(out, c)-2*LogGrowth(out, b) > 1e-12 {
				t.Fatalf("not concave case %d k=%d", i, k)
			}
		}
	}
}

func TestInvariantsRandomised(t *testing.T) {
	r := rand.New(rand.NewSource(99))
	for i := 0; i < 500; i++ {
		out := randTable(r)
		p := DefaultParams()
		p.BankrollUSD = 10000
		p.TokenCeil = 100000
		p.DMax = 0.02 + 0.1*r.Float64()
		p.SigmaP2 = 0.25 * r.Float64()
		p.LambdaFrac = 0.2 + 0.8*r.Float64()
		p.FMax = 0.1 + 0.9*r.Float64()
		v, err := Evaluate(out, p)
		if err != nil {
			t.Fatal(err)
		}
		if v.AdjustedKelly < 0 || v.AdjustedKelly > p.FMax+1e-12 {
			t.Fatalf("adjusted %v outside [0,%v]", v.AdjustedKelly, p.FMax)
		}
		if v.RuinMargin < -1e-9 {
			t.Fatalf("ruin barrier violated: %v", v.RuinMargin)
		}
		if c := CVaR(out, v.AdjustedKelly, p.Alpha); c > p.DMax+1e-9 {
			t.Fatalf("CVaR %v exceeds cap %v", c, p.DMax)
		}
		if v.AdjustedKelly > v.OptimalKelly+1e-12 {
			t.Fatalf("shrinkage increased stake")
		}
		// Oracle: constrained optimum from grid never beats solver's optimum.
		upper := math.Min(p.FMax, RuinCap(out, p.EpsRuin))
		if cv := CVaR(out, 1, p.Alpha); cv > 0 {
			upper = math.Min(upper, p.DMax/cv)
		}
		_, gg := gridMax(out, upper)
		if LogGrowth(out, v.OptimalKelly) < gg-1e-9 {
			t.Fatalf("optimum below grid oracle")
		}
	}
}

func TestMonotonicShrinkage(t *testing.T) {
	out, _ := Binary(0.62, 1.2, 1)
	p := DefaultParams()
	p.BankrollUSD = 1000
	prev := math.Inf(1)
	for s := 0.0; s <= 0.25; s += 0.01 {
		p.SigmaP2 = s
		v, _ := Evaluate(out, p)
		if v.AdjustedKelly > prev+1e-12 {
			t.Fatalf("not monotone in sigma_p2 at %v", s)
		}
		prev = v.AdjustedKelly
	}
	// Kurtosis: heavier tail table (rare large loss) gives smaller or equal stake
	// for identical eta when kurtosis term is isolated via the Shrink function.
	prev = math.Inf(1)
	for k := 0.0; k < 50; k += 1 {
		d := Shrink(k, 0, 0.05, p)
		f := p.LambdaFrac * 0.2 / d
		if f > prev {
			t.Fatalf("not monotone in kurtosis")
		}
		prev = f
	}
	prev = math.Inf(1)
	for g := 2.0; g >= -2; g -= 0.25 {
		f := 1 / Shrink(0, g, 0, p)
		if f > prev+1e-15 && g < 0 {
			t.Fatalf("not monotone in skew")
		}
		prev = f
	}
}

func TestMonotoneEndToEndKurtosis(t *testing.T) {
	// Same mean/variance family: add a rare crash atom of growing depth.
	p := DefaultParams()
	p.BankrollUSD = 1000
	p.SigmaP2 = 0
	p.DMax = 0
	p.EtaTail, p.EtaSkew = 0.5, 0.5
	prev := math.Inf(1)
	for _, depth := range []float64{0.5, 0.6, 0.7, 0.8, 0.9} {
		out := []Outcome{{0.7, 0.3}, {0.29, -0.2}, {0.01, -depth}}
		v, err := Evaluate(out, p)
		if err != nil {
			t.Fatal(err)
		}
		if v.AdjustedKelly > prev+1e-12 {
			t.Fatalf("stake rose as crash deepened: %v > %v", v.AdjustedKelly, prev)
		}
		prev = v.AdjustedKelly
	}
}

func TestNoRuinBarrierBinds(t *testing.T) {
	out := []Outcome{{0.9, 5}, {0.1, -0.99}}
	p := DefaultParams()
	p.FMax, p.DMax, p.LambdaFrac, p.EpsRuin = 1, 0, 1, 0.2
	p.SigmaP2, p.EtaTail, p.EtaSkew = 0, 0, 0
	v, _ := Evaluate(out, p)
	if v.RuinMargin < -1e-9 {
		t.Fatalf("ruin margin %v", v.RuinMargin)
	}
	if v.AdjustedKelly > (1-0.2)/0.99+1e-9 {
		t.Fatalf("exceeds ruin cap")
	}
}

func TestCVaRCapBindsAndHedges(t *testing.T) {
	out := []Outcome{{0.8, 1}, {0.2, -1}}
	p := DefaultParams()
	p.FMax, p.LambdaFrac, p.DMax, p.Alpha = 1, 1, 0.05, 0.9
	p.SigmaP2, p.EtaTail, p.EtaSkew = 0, 0, 0
	p.BankrollUSD = 1000
	v, _ := Evaluate(out, p)
	if v.BindingConstraint != BindCVaR {
		t.Fatalf("binding=%s", v.BindingConstraint)
	}
	p.BankrollUSD = 1000
	v, _ = Evaluate(out, p)
	if v.Decision != Hedge {
		t.Fatalf("decision=%s", v.Decision)
	}
	if c := CVaR(out, v.AdjustedKelly, 0.9); math.Abs(c-0.05) > 1e-9 {
		t.Fatalf("cvar=%v", c)
	}
}

func TestGateDecisions(t *testing.T) {
	p := DefaultParams()
	p.BankrollUSD = 1000
	p.TokenCeil = 1000
	p.SigmaP2 = 0.01
	p.DMax = 0.5
	good, _ := Binary(0.65, 1, 1)
	v, _ := Evaluate(good, p)
	if v.Decision != Execute || v.ApprovedBudgetUSD <= 0 || v.ApprovedTokenBudget <= 0 {
		t.Fatalf("expected EXECUTE: %+v", v)
	}
	bad, _ := Binary(0.4, 1, 1)
	if v, _ := Evaluate(bad, p); v.Decision != Abstain || v.BindingConstraint != BindNoEdge || v.ApprovedBudgetUSD != 0 {
		t.Fatalf("expected ABSTAIN no edge: %+v", v)
	}
	p.SigmaP2 = 0.25
	p.EtaEpistemic = 20
	if v, _ := Evaluate(good, p); v.Decision != EscalateHuman {
		t.Fatalf("expected ESCALATE: %+v", v)
	}
	p = DefaultParams()
	p.BankrollUSD, p.SigmaP2, p.HumanApprovalUSD = 1e6, 0, 100
	if v, _ := Evaluate(good, p); v.Decision != EscalateHuman || v.BindingConstraint != BindHumanApproval {
		t.Fatalf("expected human approval: %+v", v)
	}
}

func TestZeroBankrollFailsClosed(t *testing.T) {
	out, _ := Binary(0.9, 2, 1)
	p := DefaultParams()
	p.BankrollUSD, p.TokenCeil = 0, 5000
	v, err := Evaluate(out, p)
	if err != nil || v.Decision != Abstain || v.ApprovedBudgetUSD != 0 || v.ApprovedTokenBudget != 0 || v.BindingConstraint != BindInvalidBank {
		t.Fatalf("%+v %v", v, err)
	}
}

func TestRejectsNonFiniteAndNegative(t *testing.T) {
	nan, inf := math.NaN(), math.Inf(1)
	for _, c := range [][3]float64{{nan, 1, 1}, {0.5, nan, 1}, {0.5, inf, 1}, {0.5, -1, 1}, {0.5, 1, 0}, {0.5, 1, -2}, {1.5, 1, 1}, {0.5, 1, inf}} {
		if _, err := Binary(c[0], c[1], c[2]); !errors.Is(err, ErrInvalid) {
			t.Errorf("accepted %v", c)
		}
	}
	if _, err := Evaluate([]Outcome{{0.5, nan}, {0.5, 1}}, DefaultParams()); !errors.Is(err, ErrInvalid) {
		t.Error("NaN return accepted")
	}
	if _, err := Evaluate([]Outcome{{0.4, 1}, {0.4, -0.5}}, DefaultParams()); !errors.Is(err, ErrInvalid) {
		t.Error("bad probability sum accepted")
	}
	p := DefaultParams()
	p.BankrollUSD = nan
	good, _ := Binary(0.6, 1, 1)
	if _, err := Evaluate(good, p); !errors.Is(err, ErrInvalid) {
		t.Error("NaN bankroll accepted")
	}
}

func TestDeterminism100Runs(t *testing.T) {
	r := rand.New(rand.NewSource(5))
	out := randTable(r)
	p := DefaultParams()
	p.BankrollUSD, p.TokenCeil = 5000, 10000
	first, err := Evaluate(out, p)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		v, _ := Evaluate(out, p)
		if !reflect.DeepEqual(v, first) {
			t.Fatalf("run %d differs", i)
		}
	}
	if len(first.RationaleHash) != 64 {
		t.Fatal("bad hash")
	}
}

func TestMomentsKnown(t *testing.T) {
	s, k := Moments([]Outcome{{0.5, -1}, {0.5, 1}})
	if math.Abs(s) > 1e-12 || math.Abs(k+2) > 1e-12 {
		t.Fatalf("skew=%v kurt=%v", s, k)
	}
}

func TestFrontier(t *testing.T) {
	out, _ := Binary(0.6, 1, 1)
	p := DefaultParams()
	pts, err := Frontier(out, p, 20)
	if err != nil || len(pts) != 21 || pts[0].F != 0 {
		t.Fatalf("%v %v", pts, err)
	}
}

func TestBinaryCapped(t *testing.T) {
	nan, inf := math.NaN(), math.Inf(1)
	if got := BinaryCapped(0.6, 1, 1, 0.25, 0.05); math.Abs(got-0.2) > 1e-12 {
		t.Fatalf("interior: %v", got)
	}
	if got := BinaryCapped(0.9, 5, 1, 0.25, 0.05); got != 0.25 {
		t.Fatalf("f_max cap: %v", got)
	}
	// Ruin cap (1-eps)/a binds when a is large and f_max is loose.
	if got := BinaryCapped(0.99, 100, 4, 1, 0.2); math.Abs(got-0.2) > 1e-12 {
		t.Fatalf("ruin cap: %v", got)
	}
	if got := BinaryCapped(0.4, 1, 1, 0.25, 0.05); got != 0 {
		t.Fatalf("no edge: %v", got)
	}
	for _, c := range [][5]float64{{nan, 1, 1, .25, .05}, {.5, inf, 1, .25, .05}, {.5, 0, 1, .25, .05}, {.5, 1, -1, .25, .05},
		{1.5, 1, 1, .25, .05}, {.5, 1, 1, 0, .05}, {.5, 1, 1, .25, 0}, {.5, 1, 1, .25, 1}, {.5, 1, 1, nan, .05}} {
		if got := BinaryCapped(c[0], c[1], c[2], c[3], c[4]); got != 0 {
			t.Errorf("%v accepted: %v", c, got)
		}
	}
	// Matches the numeric optimiser on [0, cap].
	r := rand.New(rand.NewSource(3))
	for i := 0; i < 200; i++ {
		p, b, a := r.Float64(), 0.1+5*r.Float64(), 0.1+2*r.Float64()
		out, _ := Binary(p, b, a)
		cap := math.Min(0.3, RuinCap(out, 0.05))
		if want, got := Optimize(out, cap), BinaryCapped(p, b, a, 0.3, 0.05); math.Abs(want-got) > 1e-9 {
			t.Fatalf("p=%v b=%v a=%v: closed %v optimiser %v", p, b, a, got, want)
		}
	}
}
