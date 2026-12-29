package decision

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2025, 3, 10, 12, 0, 0, 0, time.UTC)} }
func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func fixedPlan(l Limits) func(string) Plan {
	return func(string) Plan { return Plan{Tier: TierDesk, Limits: l} }
}

func TestTokenBucketBurstAndRefill(t *testing.T) {
	c := newClock()
	l := &Limiter{Now: c.Now, Plans: fixedPlan(Limits{RPS: 2, Burst: 4, DailyUnits: 100})}
	for i, want := range []int64{3, 2, 1, 0} {
		d := l.Admit("a", 1, 0)
		if !d.Allowed || d.Remaining != want || d.Limit != 4 {
			t.Fatalf("call %d: %+v", i, d)
		}
	}
	d := l.Admit("a", 1, 0)
	if d.Allowed || d.Reason != "rate" || d.RetryAfter != time.Second || d.Remaining != 0 {
		t.Fatalf("expected rate denial: %+v", d)
	}
	if want := c.Now().Add(2 * time.Second); !d.Reset.Equal(want) { // 4 tokens at 2/s
		t.Fatalf("reset=%v want %v", d.Reset, want)
	}
	c.Add(500 * time.Millisecond) // +1 token
	if d := l.Admit("a", 1, 0); !d.Allowed || d.Remaining != 0 {
		t.Fatalf("refill: %+v", d)
	}
	c.Add(time.Hour) // refill caps at burst
	if d := l.Admit("a", 1, 0); !d.Allowed || d.Remaining != 3 {
		t.Fatalf("cap: %+v", d)
	}
	// Slow rate: Retry-After rounds up to whole seconds.
	l2 := &Limiter{Now: c.Now, Plans: fixedPlan(Limits{RPS: 0.25, Burst: 1, DailyUnits: 100})}
	l2.Admit("x", 1, 0)
	if d := l2.Admit("x", 1, 0); d.Allowed || d.RetryAfter != 4*time.Second {
		t.Fatalf("%+v", d)
	}
}

func TestBatchChargedAtMostBurst(t *testing.T) {
	c := newClock()
	l := &Limiter{Now: c.Now, Plans: fixedPlan(Limits{RPS: 1, Burst: 5, DailyUnits: 1000})}
	d := l.Admit("a", 50, 10)
	if !d.Allowed || d.Remaining != 0 || d.DailyUsed != 10 {
		t.Fatalf("%+v", d)
	}
	if d := l.Admit("a", 1, 0); d.Allowed {
		t.Fatal("bucket should be empty after a full-burst batch")
	}
}

func TestDailyQuotaAndMidnightReset(t *testing.T) {
	c := newClock() // 12:00 UTC
	l := &Limiter{Now: c.Now, Plans: fixedPlan(Limits{RPS: 100, Burst: 100, DailyUnits: 10})}
	for i := 0; i < 2; i++ {
		if d := l.Admit("a", 1, 4); !d.Allowed {
			t.Fatalf("call %d: %+v", i, d)
		}
	}
	before := l.Snapshot("a").Remaining
	d := l.Admit("a", 1, 4)
	if d.Allowed || d.Reason != "quota" || d.Limit != 10 || d.Remaining != 2 || d.DailyUsed != 8 {
		t.Fatalf("%+v", d)
	}
	if d.RetryAfter != 12*time.Hour || !d.Reset.Equal(time.Date(2025, 3, 11, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("quota reset: %v %v", d.RetryAfter, d.Reset)
	}
	if after := l.Snapshot("a").Remaining; after != before {
		t.Fatalf("quota denial burned bucket tokens: %d -> %d", before, after)
	}
	if d := l.Admit("a", 1, 2); !d.Allowed || d.DailyRemaining != 0 {
		t.Fatalf("exact fit: %+v", d)
	}
	if d := l.Admit("a", 1, 0); !d.Allowed {
		t.Fatal("cost-0 calls must pass when quota is exhausted")
	}
	c.Add(12 * time.Hour) // next UTC day
	if d := l.Admit("a", 1, 10); !d.Allowed || d.DailyUsed != 10 {
		t.Fatalf("new day: %+v", d)
	}
}

func TestTenantIsolationAndBoundedMemory(t *testing.T) {
	c := newClock()
	l := &Limiter{Now: c.Now, Plans: fixedPlan(Limits{RPS: 1, Burst: 2, DailyUnits: 5}), MaxTenants: 3}
	l.Admit("a", 1, 5)
	l.Admit("a", 1, 0)
	if d := l.Admit("a", 1, 0); d.Allowed {
		t.Fatal("A should be throttled")
	}
	if d := l.Admit("a", 1, 1); d.Allowed {
		t.Fatal("A should be out of quota")
	}
	if d := l.Admit("b", 1, 5); !d.Allowed || d.Remaining != 1 {
		t.Fatalf("B throttled by A: %+v", d)
	}
	for i := 0; i < 50; i++ {
		l.Admit(string(rune('c'+i%20))+"x", 1, 0)
		if n := l.Tracked(); n > 3 {
			t.Fatalf("tracked=%d exceeds bound", n)
		}
	}
}

func TestLimiterSeedsDailyUsageAndRefreshesPlan(t *testing.T) {
	c := newClock()
	plan := Limits{RPS: 10, Burst: 10, DailyUnits: 1000}
	var calls int
	l := &Limiter{Now: c.Now, PlanTTL: time.Minute,
		Plans: func(string) Plan { return Plan{Tier: TierDesk, Limits: plan} },
		Used: func(tenant string, from, to time.Time) (int64, error) {
			calls++
			if !from.Equal(time.Date(2025, 3, 10, 0, 0, 0, 0, time.UTC)) || !to.Equal(from.Add(24*time.Hour)) {
				t.Errorf("bad window %v %v", from, to)
			}
			return 990, nil
		}}
	if d := l.Admit("a", 1, 20); d.Allowed || d.DailyUsed != 990 {
		t.Fatalf("restart must resume usage: %+v", d)
	}
	l.Admit("a", 1, 5)
	if calls != 1 {
		t.Fatalf("Used called %d times", calls)
	}
	plan.DailyUnits = 2000
	if d := l.Admit("a", 1, 20); d.Allowed {
		t.Fatal("plan change must wait for TTL")
	}
	c.Add(2 * time.Minute)
	if d := l.Admit("a", 1, 20); !d.Allowed || d.Plan.Limits.DailyUnits != 2000 {
		t.Fatalf("plan not refreshed: %+v", d)
	}
}

func TestNewLimiterPlanPrecedence(t *testing.T) {
	m := NewMemMeter()
	rps, daily := 7.0, int64(42)
	if err := m.SetQuota(QuotaRow{TenantID: "custom", Tier: TierEnterprise, RPS: &rps, DailyUnits: &daily}); err != nil {
		t.Fatal(err)
	}
	l := NewLimiter(m, TierSandbox, map[string]Tier{"static": TierDesk})
	cases := map[string]Plan{
		"nobody": {TierSandbox, tierLimits[TierSandbox]},
		"static": {TierDesk, tierLimits[TierDesk]},
		"custom": {TierEnterprise, Limits{RPS: 7, Burst: 200, DailyUnits: 42}},
	}
	for tenant, want := range cases {
		if got := l.Snapshot(tenant).Plan; got != want {
			t.Errorf("%s: %+v want %+v", tenant, got, want)
		}
	}
}

func TestQuotaRowValidation(t *testing.T) {
	neg, zero, big := -1.0, 0.0, 1e9
	n0, nn := 0, -5
	d := int64(-1)
	bad := []QuotaRow{{TenantID: "t", Tier: "gold"}, {Tier: TierDesk}, {TenantID: "t", Tier: TierDesk, RPS: &neg},
		{TenantID: "t", Tier: TierDesk, RPS: &zero}, {TenantID: "t", Tier: TierDesk, RPS: &big},
		{TenantID: "t", Tier: TierDesk, Burst: &n0}, {TenantID: "t", Tier: TierDesk, Burst: &nn},
		{TenantID: "t", Tier: TierDesk, DailyUnits: &d}}
	for i, q := range bad {
		if q.Validate() == nil {
			t.Errorf("case %d accepted", i)
		}
	}
	for _, s := range []string{"sandbox", "desk", "enterprise"} {
		if _, err := ParseTier(s); err != nil {
			t.Error(err)
		}
	}
	if _, err := ParseTier("free"); err == nil {
		t.Error("unknown tier accepted")
	}
	if _, ok := TierDefaults("x"); ok {
		t.Error("unknown tier has defaults")
	}
}

func TestLimiterConcurrentAdmitIsExact(t *testing.T) {
	c := newClock() // frozen: no refill
	l := &Limiter{Now: c.Now, Plans: fixedPlan(Limits{RPS: 1, Burst: 50, DailyUnits: 1000})}
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 20; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if l.Admit("a", 1, 1).Allowed {
					allowed.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if allowed.Load() != 50 {
		t.Fatalf("allowed %d, want exactly burst 50", allowed.Load())
	}
	if l.Snapshot("a").DailyUsed != 50 {
		t.Fatal("daily usage drifted")
	}
}

func TestCostTable(t *testing.T) {
	if CostOfTool("decision_model_build") != 5 || CostOfTool("subagent_delegate_plan") != 3 || CostOfTool("nope") != 1 {
		t.Fatal("cost table")
	}
}
