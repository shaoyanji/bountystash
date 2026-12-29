package bandwidth

import (
	"math"
	"math/rand"
	"reflect"
	"strconv"
	"testing"
)

func tel(acc, gr, h, r, e float64) Telemetry {
	return Telemetry{Accuracy: acc, Grounding: gr, Hallucination: h, Retry: r, ECE: e, N: 50}
}

func agent(id string, rtok, cost float64, t Telemetry) Agent {
	return Agent{ID: id, RTok: rtok, WEff: 1e6, CostPerUnit: cost, NoiseVar: 1, Telemetry: t}
}

func TestBandwidthFormula(t *testing.T) {
	a := Agent{ID: "a", RTok: 100, WEff: 3000, Rho: 0.25, QueueDepth: 4}
	// min(100/4, 3000/60) = 25 ; *(0.75)
	if got := B(a, 60); math.Abs(got-18.75) > 1e-12 {
		t.Fatal(got)
	}
	a.QueueDepth = 0
	if got := B(a, 60); math.Abs(got-37.5) > 1e-12 { // min(100,50)*0.75
		t.Fatal(got)
	}
}

func TestMonotonicity(t *testing.T) {
	base := Agent{ID: "a", RTok: 100, WEff: 1e5, Rho: 0.1, QueueDepth: 1}
	prev := math.Inf(1)
	for rho := 0.0; rho < 0.95; rho += 0.05 {
		base.Rho = rho
		if b := B(base, 10); b > prev {
			t.Fatal("B must fall as saturation rises")
		} else {
			prev = b
		}
	}
	prev = math.Inf(1)
	for q := 0; q < 20; q++ {
		base.Rho, base.QueueDepth = 0.1, q
		if b := B(base, 10); b > prev {
			t.Fatal("B must fall with queue depth")
		} else {
			prev = b
		}
	}
	prev = math.Inf(1)
	for h := 0.0; h <= 1; h += 0.05 {
		s := SNR(tel(.9, .9, h, .05, .05))
		if s > prev {
			t.Fatal("SNR must fall with hallucination")
		}
		prev = s
	}
	prev = -1
	for s := 0.0; s < 50; s += 1 {
		if c := Capacity(10, s); c < prev {
			t.Fatal("C must rise with SNR")
		} else {
			prev = c
		}
	}
	if Capacity(10, 0) != 0 {
		t.Fatal("zero SNR => zero capacity")
	}
}

func TestTelemetryObserve(t *testing.T) {
	var cur Telemetry
	cur, _ = cur.Observe(tel(.5, .5, .1, .1, .1), 0.5)
	cur, _ = cur.Observe(tel(.9, .9, .0, .0, .0), 0.5)
	if math.Abs(cur.Accuracy-0.7) > 1e-12 || cur.N != 2 {
		t.Fatalf("%+v", cur)
	}
	if _, err := cur.Observe(Telemetry{Accuracy: 2}, .5); err == nil {
		t.Fatal("accepted accuracy 2")
	}
}

func TestTableValidation(t *testing.T) {
	good := agent("a", 100, 1, tel(.9, .9, .05, .05, .05))
	bad := []Agent{
		{ID: "x", RTok: math.NaN(), WEff: 1}, {ID: "x", RTok: 1, WEff: 1, Rho: 1}, {ID: "", RTok: 1, WEff: 1},
		{ID: "x", RTok: -1, WEff: 1}, {ID: "x", RTok: 1, WEff: math.Inf(1)},
	}
	for _, b := range bad {
		if _, err := Table([]Agent{b}, 10); err == nil {
			t.Errorf("accepted %+v", b)
		}
	}
	if _, err := Table([]Agent{good, good}, 10); err == nil {
		t.Error("duplicate accepted")
	}
	if _, err := Table([]Agent{good}, 0); err == nil {
		t.Error("tsla 0 accepted")
	}
	rows, err := Table([]Agent{agent("b", 50, 1, tel(.9, .9, .05, .05, .05)), good}, 10)
	if err != nil || rows[0].AgentID != "a" {
		t.Fatal(rows, err)
	}
}

// Brute-force oracle: random feasible allocations never beat water-filling.
func TestWaterFillingOracle(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for trial := 0; trial < 50; trial++ {
		n := 2 + r.Intn(4)
		cs := make([]cand, n)
		for i := range cs {
			b, s, c := 5+50*r.Float64(), 0.2+8*r.Float64(), 0.2+3*r.Float64()
			cs[i] = cand{id: strconv.Itoa(i), b: b, s: s, c: c, eff: b * s / c}
		}
		K := 0.5 + 10*r.Float64()
		w := waterFill(cs, K)
		obj := func(w []float64) float64 {
			o := 0.0
			for i, c := range cs {
				o += c.b * math.Log2(1+w[i]*c.s)
			}
			return o
		}
		spent := 0.0
		for i, c := range cs {
			if w[i] < 0 {
				t.Fatal("negative effort")
			}
			spent += c.c * w[i]
		}
		if math.Abs(spent-K) > 1e-9*K {
			t.Fatalf("budget not exhausted: %v vs %v", spent, K)
		}
		best := obj(w)
		for k := 0; k < 3000; k++ {
			x := make([]float64, n)
			tot := 0.0
			for i := range x {
				x[i] = r.ExpFloat64()
				if r.Intn(3) == 0 {
					x[i] = 0
				}
				tot += x[i] * cs[i].c
			}
			if tot == 0 {
				continue
			}
			for i := range x {
				x[i] *= K / tot
			}
			if obj(x) > best+1e-9 {
				t.Fatalf("trial %d: random %v beats water-filling %v", trial, obj(x), best)
			}
		}
	}
}

func baseReq() PlanRequest {
	return PlanRequest{
		IReqBits: 6000, TSLA: 60, BudgetUSD: 20, Gamma: 1,
		Self: agent("self", 40, 0, tel(.6, .6, .2, .1, .1)),
		Candidates: []Agent{
			agent("a", 200, 1, tel(.92, .9, .03, .03, .03)),
			agent("b", 150, 1.5, tel(.9, .85, .05, .04, .04)),
			agent("c", 120, 0.8, tel(.85, .8, .08, .05, .05)),
		},
	}
}

func TestDelegatesWhenSelfInsufficient(t *testing.T) {
	req := baseReq()
	req.Overhead = Overhead{Handoff: 1, CrossTalk: 0.5}
	p, err := Delegate(req)
	if err != nil {
		t.Fatal(err)
	}
	if p.Mode != ModeDelegate || p.NetCapacity <= p.CSelf || p.TotalCostUSD > req.BudgetUSD+1e-6 {
		t.Fatalf("%+v", p)
	}
	share := 0.0
	for _, a := range p.Allocations {
		share += a.ShareBit
	}
	if math.Abs(share-req.IReqBits) > 1e-3 {
		t.Fatalf("shares sum %v", share)
	}
}

func TestLocalWhenSelfSufficient(t *testing.T) {
	req := baseReq()
	req.IReqBits = 10
	p, _ := Delegate(req)
	if p.Mode != ModeLocal || len(p.Allocations) != 0 {
		t.Fatalf("%+v", p)
	}
}

func TestNoisyFanoutRejected(t *testing.T) {
	req := baseReq()
	// Cross-talk so large that any fan-out loses more than it gains.
	req.Overhead = Overhead{Handoff: 5000, CrossTalk: 5000}
	p, _ := Delegate(req)
	if p.Mode != ModeInfeasible || len(p.Allocations) != 0 || p.NetCapacity > p.CSelf {
		t.Fatalf("expected rejection: %+v", p)
	}
}

func TestFanoutCappedByCrossTalk(t *testing.T) {
	req := baseReq()
	// Make three similar candidates; moderate cross-talk should stop short of m=3.
	req.Candidates = []Agent{
		agent("a", 200, 1, tel(.92, .9, .03, .03, .03)),
		agent("b", 190, 1, tel(.92, .9, .03, .03, .03)),
		agent("c", 180, 1, tel(.92, .9, .03, .03, .03)),
	}
	req.IReqBits = 3000
	req.Self = agent("self", 10, 0, tel(.6, .6, .2, .1, .1))
	req.Overhead = Overhead{Handoff: 0, CrossTalk: 0}
	free, _ := Delegate(req)
	req.Overhead = Overhead{Handoff: 0, CrossTalk: 600}
	capped, _ := Delegate(req)
	if free.Fanout <= capped.Fanout {
		t.Fatalf("cross-talk must reduce fan-out: free=%d capped=%d", free.Fanout, capped.Fanout)
	}
	for _, pt := range capped.FanoutCurve {
		if pt.Net > capped.NetCapacity+1e-6 {
			t.Fatalf("chosen fan-out is not the best on curve")
		}
	}
}

func TestMoreBudgetNeverHurts(t *testing.T) {
	req := baseReq()
	req.Overhead = Overhead{Handoff: 1}
	prev := -1.0
	for _, k := range []float64{1, 2, 5, 10, 20, 50} {
		req.BudgetUSD = k
		p, _ := Delegate(req)
		net := p.NetCapacity
		if p.Mode == ModeInfeasible && p.NetCapacity == 0 {
			continue
		}
		if net < prev-1e-9 {
			t.Fatalf("net capacity fell with budget at %v", k)
		}
		prev = net
	}
}

func TestZeroBudgetFailsClosed(t *testing.T) {
	req := baseReq()
	req.BudgetUSD = 0
	p, err := Delegate(req)
	if err != nil || p.Mode != ModeInfeasible || len(p.Allocations) != 0 {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestPlanRejectsBadInput(t *testing.T) {
	mut := []func(*PlanRequest){
		func(r *PlanRequest) { r.IReqBits = math.NaN() },
		func(r *PlanRequest) { r.TSLA = -1 },
		func(r *PlanRequest) { r.BudgetUSD = math.Inf(1) },
		func(r *PlanRequest) { r.BudgetUSD = -1 },
		func(r *PlanRequest) { r.Overhead.Handoff = -1 },
		func(r *PlanRequest) { r.Candidates[0].CostPerUnit = 0 },
		func(r *PlanRequest) { r.Candidates[0].ID = "self" },
	}
	for i, m := range mut {
		r := baseReq()
		m(&r)
		if _, err := Delegate(r); err == nil {
			t.Errorf("mutation %d accepted", i)
		}
	}
}

func TestDeterminism100Runs(t *testing.T) {
	req := baseReq()
	req.Overhead = Overhead{Handoff: 2, CrossTalk: 1}
	first, _ := Delegate(req)
	for i := 0; i < 100; i++ {
		// Shuffle candidate order: plan must not depend on it.
		r := req
		r.Candidates = []Agent{req.Candidates[(i)%3], req.Candidates[(i+1)%3], req.Candidates[(i+2)%3]}
		p, _ := Delegate(r)
		if !reflect.DeepEqual(p, first) {
			t.Fatalf("run %d differs", i)
		}
	}
}
