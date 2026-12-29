package decision

import (
	"errors"
	"fmt"
	"math"
	"sync"
	"time"
)

// Tier names a service plan.
type Tier string

// Service tiers.
const (
	TierSandbox    Tier = "sandbox"
	TierDesk       Tier = "desk"
	TierEnterprise Tier = "enterprise"
)

// Limits are the enforced numbers for one tenant.
//
// RPS and Burst define a token bucket over HTTP requests. DailyUnits caps the
// cost units charged per UTC day; see toolCost for what each call costs.
type Limits struct {
	RPS        float64 `json:"rps"`
	Burst      int     `json:"burst"`
	DailyUnits int64   `json:"daily_units"`
}

var tierLimits = map[Tier]Limits{
	TierSandbox:    {RPS: 1, Burst: 5, DailyUnits: 1_000},
	TierDesk:       {RPS: 5, Burst: 30, DailyUnits: 50_000},
	TierEnterprise: {RPS: 50, Burst: 200, DailyUnits: 1_000_000},
}

// TierDefaults returns the built-in limits for a tier.
func TierDefaults(t Tier) (Limits, bool) {
	l, ok := tierLimits[t]
	return l, ok
}

// ParseTier validates a tier name.
func ParseTier(s string) (Tier, error) {
	t := Tier(s)
	if _, ok := tierLimits[t]; !ok {
		return "", fmt.Errorf("unknown tier %q (want sandbox, desk or enterprise)", s)
	}
	return t, nil
}

// Plan is a tier plus the effective limits after overrides.
type Plan struct {
	Tier   Tier   `json:"tier"`
	Limits Limits `json:"limits"`
}

// QuotaRow is a per-tenant override stored in decision_tenant_quotas. Nil
// fields fall back to the tier default.
type QuotaRow struct {
	TenantID   string   `json:"tenant_id"`
	Tier       Tier     `json:"tier"`
	RPS        *float64 `json:"rps,omitempty"`
	Burst      *int     `json:"burst,omitempty"`
	DailyUnits *int64   `json:"daily_units,omitempty"`
}

// Validate checks ranges.
func (q QuotaRow) Validate() error {
	if _, ok := tierLimits[q.Tier]; !ok {
		return errors.New("quota: unknown tier")
	}
	if q.TenantID == "" {
		return errors.New("quota: tenant_id required")
	}
	if q.RPS != nil && (math.IsNaN(*q.RPS) || math.IsInf(*q.RPS, 0) || *q.RPS <= 0 || *q.RPS > 100000) {
		return errors.New("quota: rps must be in (0,100000]")
	}
	if q.Burst != nil && (*q.Burst <= 0 || *q.Burst > 1_000_000) {
		return errors.New("quota: burst must be in [1,1000000]")
	}
	if q.DailyUnits != nil && *q.DailyUnits < 0 {
		return errors.New("quota: daily_units must be >= 0")
	}
	return nil
}

// Plan merges the override over the tier defaults.
func (q QuotaRow) Plan() Plan {
	l := tierLimits[q.Tier]
	if q.RPS != nil {
		l.RPS = *q.RPS
	}
	if q.Burst != nil {
		l.Burst = *q.Burst
	}
	if q.DailyUnits != nil {
		l.DailyUnits = *q.DailyUnits
	}
	return Plan{Tier: q.Tier, Limits: l}
}

// Decision is the outcome of one admission check.
type Decision struct {
	Allowed    bool          `json:"allowed"`
	Reason     string        `json:"reason,omitempty"` // "rate" or "quota" when denied
	Plan       Plan          `json:"plan"`
	Limit      int64         `json:"limit"`     // the limit that applies to this decision
	Remaining  int64         `json:"remaining"` // what is left of it
	Reset      time.Time     `json:"reset"`
	RetryAfter time.Duration `json:"-"`

	DailyLimit     int64     `json:"daily_limit"`
	DailyUsed      int64     `json:"daily_used"`
	DailyRemaining int64     `json:"daily_remaining"`
	DailyReset     time.Time `json:"daily_reset"`
}

type entry struct {
	plan     Plan
	planAt   time.Time
	tokens   float64
	last     time.Time
	dayStart time.Time
	used     int64
	seen     time.Time
}

// Limiter enforces per-tenant token buckets and daily cost quotas. Each tenant
// has its own entry, so one tenant exhausting its limits never affects another.
// Memory is bounded by MaxTenants entries.
//
// State is per process. Running several replicas multiplies the effective
// rate by the replica count; daily usage is re-read from the meter store only
// when an entry is created.
type Limiter struct {
	// Now returns the current time; inject a fake clock in tests.
	Now func() time.Time
	// Plans resolves a tenant's plan. Results are cached for PlanTTL.
	Plans func(tenant string) Plan
	// Used returns cost units charged in [from, to). May be nil.
	Used func(tenant string, from, to time.Time) (int64, error)
	// MaxTenants bounds memory; 0 means 10000.
	MaxTenants int
	// PlanTTL is how long a resolved plan is cached; 0 means one minute.
	PlanTTL time.Duration

	mu sync.Mutex
	m  map[string]*entry
}

func (l *Limiter) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

func (l *Limiter) max() int {
	if l.MaxTenants > 0 {
		return l.MaxTenants
	}
	return 10000
}

func (l *Limiter) ttl() time.Duration {
	if l.PlanTTL > 0 {
		return l.PlanTTL
	}
	return time.Minute
}

func (l *Limiter) plan(tenant string) Plan {
	if l.Plans != nil {
		return l.Plans(tenant)
	}
	return Plan{Tier: TierSandbox, Limits: tierLimits[TierSandbox]}
}

func dayOf(t time.Time) (start, next time.Time) {
	start = t.UTC().Truncate(24 * time.Hour)
	return start, start.Add(24 * time.Hour)
}

// entryLocked returns the tenant's entry, refreshed for time, plan and day.
func (l *Limiter) entryLocked(tenant string, now time.Time) *entry {
	if l.m == nil {
		l.m = map[string]*entry{}
	}
	e, ok := l.m[tenant]
	if !ok {
		l.evictLocked(now)
		p := l.plan(tenant)
		e = &entry{plan: p, planAt: now, tokens: float64(p.Limits.Burst), last: now}
		start, next := dayOf(now)
		e.dayStart = start
		if l.Used != nil {
			if n, err := l.Used(tenant, start, next); err == nil {
				e.used = n
			}
		}
		l.m[tenant] = e
	}
	if now.Sub(e.planAt) >= l.ttl() {
		e.plan, e.planAt = l.plan(tenant), now
	}
	if start, _ := dayOf(now); start.After(e.dayStart) {
		e.dayStart, e.used = start, 0
	}
	if dt := now.Sub(e.last); dt > 0 {
		e.tokens = math.Min(float64(e.plan.Limits.Burst), e.tokens+e.plan.Limits.RPS*dt.Seconds())
		e.last = now
	}
	if e.tokens > float64(e.plan.Limits.Burst) {
		e.tokens = float64(e.plan.Limits.Burst)
	}
	e.seen = now
	return e
}

// evictLocked makes room for one new entry. Idle entries (bucket full) are
// dropped first since a fresh entry is equivalent; then the least recently seen.
func (l *Limiter) evictLocked(now time.Time) {
	if len(l.m) < l.max() {
		return
	}
	var oldest string
	var oldestSeen time.Time
	for k, e := range l.m {
		full := e.tokens+e.plan.Limits.RPS*now.Sub(e.last).Seconds() >= float64(e.plan.Limits.Burst)
		if full && (e.used == 0 || l.Used != nil) {
			delete(l.m, k)
		} else if oldest == "" || e.seen.Before(oldestSeen) {
			oldest, oldestSeen = k, e.seen
		}
	}
	if len(l.m) >= l.max() && oldest != "" {
		delete(l.m, oldest)
	}
}

func fill(d *Decision, e *entry, now time.Time) {
	d.Plan = e.plan
	_, next := dayOf(now)
	d.DailyLimit = e.plan.Limits.DailyUnits
	d.DailyUsed = e.used
	d.DailyRemaining = max(0, e.plan.Limits.DailyUnits-e.used)
	d.DailyReset = next
}

func ceilSeconds(sec float64) time.Duration {
	if sec < 1 {
		sec = 1
	}
	return time.Duration(math.Ceil(sec)) * time.Second
}

// Admit charges `tokens` bucket tokens and `cost` daily units for a request.
// A request needing more tokens than the burst size is charged the burst size,
// so a large batch is limited by the daily quota rather than rejected forever.
// The quota is checked first so a quota rejection does not burn bucket tokens.
func (l *Limiter) Admit(tenant string, tokens int, cost int64) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	e := l.entryLocked(tenant, now)
	lim := e.plan.Limits
	var d Decision
	fill(&d, e, now)

	if cost > 0 && e.used+cost > lim.DailyUnits {
		d.Reason = "quota"
		d.Limit, d.Remaining, d.Reset = lim.DailyUnits, d.DailyRemaining, d.DailyReset
		d.RetryAfter = ceilSeconds(d.DailyReset.Sub(now).Seconds())
		return d
	}
	need := float64(min(max(tokens, 0), lim.Burst))
	if e.tokens < need {
		d.Reason = "rate"
		d.Limit, d.Remaining = int64(lim.Burst), int64(math.Floor(e.tokens))
		d.Reset = now.Add(time.Duration((float64(lim.Burst) - e.tokens) / lim.RPS * float64(time.Second)))
		d.RetryAfter = ceilSeconds((need - e.tokens) / lim.RPS)
		return d
	}
	e.tokens -= need
	e.used += cost
	d.Allowed = true
	fill(&d, e, now)
	d.Limit, d.Remaining = int64(lim.Burst), int64(math.Floor(e.tokens))
	d.Reset = now.Add(time.Duration((float64(lim.Burst) - e.tokens) / lim.RPS * float64(time.Second)))
	return d
}

// Snapshot reports the tenant's current plan and counters without charging.
func (l *Limiter) Snapshot(tenant string) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	e := l.entryLocked(tenant, now)
	d := Decision{Allowed: true}
	fill(&d, e, now)
	d.Limit, d.Remaining = int64(e.plan.Limits.Burst), int64(math.Floor(e.tokens))
	d.Reset = now.Add(time.Duration((float64(e.plan.Limits.Burst) - e.tokens) / e.plan.Limits.RPS * float64(time.Second)))
	return d
}

// Tracked returns the number of tenant entries held in memory.
func (l *Limiter) Tracked() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.m)
}

// NewLimiter wires a Limiter to a meter store and static tier assignments.
// Precedence per tenant: stored quota row, then static tier, then defaultTier.
func NewLimiter(meter MeterStore, defaultTier Tier, static map[string]Tier) *Limiter {
	l := &Limiter{}
	l.Plans = func(tenant string) Plan {
		if meter != nil {
			if q, ok, err := meter.Quota(tenant); err == nil && ok {
				return q.Plan()
			}
		}
		t := defaultTier
		if s, ok := static[tenant]; ok {
			t = s
		}
		return QuotaRow{TenantID: tenant, Tier: t}.Plan()
	}
	if meter != nil {
		l.Used = func(tenant string, from, to time.Time) (int64, error) {
			u, err := meter.Usage(tenant, from, to, 0)
			return u.Units, err
		}
	}
	return l
}

// toolCost is the daily-quota cost of each tool call. Reads and cheap
// computations cost 1; heavier operations cost more.
var toolCost = map[string]int64{
	"workflow_context_sculpt":     1,
	"decision_model_build":        5,
	"kelly_evaluate_decision":     2,
	"subagent_bandwidth_estimate": 1,
	"subagent_delegate_plan":      3,
	"outcome_record_feedback":     1,
}

// CostOfTool returns the quota cost of a tool; unknown names cost 1.
func CostOfTool(name string) int64 {
	if c, ok := toolCost[name]; ok {
		return c
	}
	return 1
}
