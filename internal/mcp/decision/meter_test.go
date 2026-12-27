package decision

import (
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shaoyanji/bountystash/internal/decision/pgfake"
)

func ev(tenant, op, tool, vert string, status int, cost int64, at time.Time) UsageEvent {
	return UsageEvent{TenantID: tenant, Tier: TierDesk, Operation: op, ToolName: tool, Vertical: vert,
		StatusCode: status, CostUnits: cost, LatencyMS: 7, RecordedAt: at}
}

// meterContract is the behaviour every MeterStore must share.
func meterContract(t *testing.T, s MeterStore) {
	t.Helper()
	day := time.Date(2025, 3, 10, 0, 0, 0, 0, time.UTC)
	end := day.Add(24 * time.Hour)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.Record(ev("a", "mcp:tools/call", "kelly_evaluate_decision", "energy_ppa", 200, 2, day.Add(1*time.Hour))))
	must(s.Record(ev("a", "mcp:tools/call", "kelly_evaluate_decision", "energy_ppa", 422, 2, day.Add(2*time.Hour))))
	must(s.Record(ev("a", "mcp:tools/call", "decision_model_build", "cve_terminal", 200, 5, day.Add(3*time.Hour))))
	must(s.Record(ev("a", "rest:ledger", "", "", 200, 1, day.Add(4*time.Hour))))
	must(s.Record(ev("a", "rest:ledger", "", "", 200, 1, day.Add(-time.Hour)))) // previous day
	must(s.Record(ev("b", "rest:ledger", "", "", 200, 1, day.Add(5*time.Hour))))

	u, err := s.Usage("a", day, end, 2)
	must(err)
	if u.Calls != 4 || u.Units != 10 {
		t.Fatalf("totals: %+v", u)
	}
	want := []OpTotal{
		{"mcp:tools/call", "decision_model_build", 1, 5, 0},
		{"mcp:tools/call", "kelly_evaluate_decision", 2, 4, 1},
		{"rest:ledger", "", 1, 1, 0},
	}
	if len(u.ByOperation) != 3 {
		t.Fatalf("by op: %+v", u.ByOperation)
	}
	for i, w := range want {
		if u.ByOperation[i] != w {
			t.Errorf("by op %d: %+v want %+v", i, u.ByOperation[i], w)
		}
	}
	if len(u.Recent) != 2 || u.Recent[0].Operation != "rest:ledger" || u.Recent[1].ToolName != "decision_model_build" {
		t.Fatalf("recent order: %+v", u.Recent)
	}
	if ub, _ := s.Usage("b", day, end, 5); ub.Calls != 1 || len(ub.Recent) != 1 || ub.Recent[0].TenantID != "b" {
		t.Fatalf("tenant b: %+v", ub)
	}
	if uc, _ := s.Usage("c", day, end, 5); uc.Calls != 0 || len(uc.Recent) != 0 {
		t.Fatalf("tenant c: %+v", uc)
	}
	if u0, _ := s.Usage("a", day, end, 0); len(u0.Recent) != 0 || u0.Units != 10 {
		t.Fatalf("recent=0: %+v", u0)
	}
	// Window is half-open.
	if ue, _ := s.Usage("a", day, day.Add(time.Hour), 5); ue.Calls != 0 {
		t.Fatalf("end exclusive: %+v", ue)
	}

	// Quotas.
	if _, ok, err := s.Quota("a"); err != nil || ok {
		t.Fatalf("no quota expected: %v %v", ok, err)
	}
	rps, daily := 3.5, int64(77)
	must(s.SetQuota(QuotaRow{TenantID: "a", Tier: TierDesk, RPS: &rps, DailyUnits: &daily}))
	q, ok, err := s.Quota("a")
	if err != nil || !ok || q.Tier != TierDesk || *q.RPS != 3.5 || *q.DailyUnits != 77 || q.Burst != nil {
		t.Fatalf("quota: %+v %v %v", q, ok, err)
	}
	must(s.SetQuota(QuotaRow{TenantID: "a", Tier: TierEnterprise}))
	if q, _, _ := s.Quota("a"); q.Tier != TierEnterprise || q.RPS != nil || q.DailyUnits != nil {
		t.Fatalf("quota replace: %+v", q)
	}
	if _, ok, _ := s.Quota("b"); ok {
		t.Fatal("quota leaked to tenant b")
	}
	// Invalid input is rejected.
	for _, bad := range []UsageEvent{
		{}, ev("a", "", "", "", 200, 1, day), ev("a", "x", "", "", 99, 1, day), ev("a", "x", "", "", 200, -1, day),
		{TenantID: "a", Tier: "gold", Operation: "x", StatusCode: 200},
	} {
		if s.Record(bad) == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if s.SetQuota(QuotaRow{TenantID: "a", Tier: "gold"}) == nil {
		t.Error("bad quota accepted")
	}
}

type usageRow struct {
	tenant, tier, op, tool, vert string
	status                       int64
	cost, latency                int64
	at                           time.Time
	id                           int
}

func newMeterFake() (*pgfake.DB, *[]usageRow, map[string][]driver.Value) {
	f := pgfake.New()
	var rows []usageRow
	quotas := map[string][]driver.Value{}
	deny := func(tx *pgfake.Tx, tenant driver.Value) error {
		if tx.Tenant == "" || tx.Tenant != tenant {
			return &pgfake.StateError{Code: "42501", Msg: "rls"}
		}
		return nil
	}
	f.Handle("INSERT INTO decision_usage_events", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		if err := deny(tx, a[0]); err != nil {
			return nil, nil, err
		}
		rows = append(rows, usageRow{a[0].(string), a[1].(string), a[2].(string), a[3].(string), a[4].(string),
			a[5].(int64), a[6].(int64), a[7].(int64), a[8].(time.Time), len(rows) + 1})
		return nil, nil, nil
	})
	inRange := func(r usageRow, a []driver.Value) bool {
		return r.tenant == a[0] && !r.at.Before(a[1].(time.Time)) && r.at.Before(a[2].(time.Time))
	}
	f.Handle("GROUP BY operation, tool_name", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		if err := deny(tx, a[0]); err != nil {
			return nil, nil, err
		}
		type k struct{ op, tool string }
		agg := map[k]*[3]int64{}
		var keys []k
		for _, r := range rows {
			if !inRange(r, a) {
				continue
			}
			kk := k{r.op, r.tool}
			if agg[kk] == nil {
				agg[kk] = &[3]int64{}
				keys = append(keys, kk)
			}
			agg[kk][0]++
			agg[kk][1] += r.cost
			if r.status >= 400 {
				agg[kk][2]++
			}
		}
		for i := range keys { // ORDER BY operation, tool_name
			for j := i + 1; j < len(keys); j++ {
				if keys[j].op < keys[i].op || (keys[j].op == keys[i].op && keys[j].tool < keys[i].tool) {
					keys[i], keys[j] = keys[j], keys[i]
				}
			}
		}
		var out [][]driver.Value
		for _, kk := range keys {
			g := agg[kk]
			out = append(out, []driver.Value{kk.op, kk.tool, g[0], g[1], g[2]})
		}
		return nil, out, nil
	})
	f.Handle("LIMIT $4", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		if err := deny(tx, a[0]); err != nil {
			return nil, nil, err
		}
		var sel []usageRow
		for _, r := range rows {
			if inRange(r, a) {
				sel = append(sel, r)
			}
		}
		for i := range sel { // ORDER BY recorded_at DESC, id DESC
			for j := i + 1; j < len(sel); j++ {
				if sel[j].at.After(sel[i].at) || (sel[j].at.Equal(sel[i].at) && sel[j].id > sel[i].id) {
					sel[i], sel[j] = sel[j], sel[i]
				}
			}
		}
		if lim := int(a[3].(int64)); len(sel) > lim {
			sel = sel[:lim]
		}
		var out [][]driver.Value
		for _, r := range sel {
			out = append(out, []driver.Value{r.tier, r.op, r.tool, r.vert, r.status, r.cost, r.latency, r.at})
		}
		return nil, out, nil
	})
	f.Handle("INSERT INTO decision_tenant_quotas", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		if err := deny(tx, a[0]); err != nil {
			return nil, nil, err
		}
		quotas[a[0].(string)] = []driver.Value{a[1], a[2], a[3], a[4]}
		return nil, nil, nil
	})
	f.Handle("FROM decision_tenant_quotas", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		if err := deny(tx, a[0]); err != nil {
			return nil, nil, err
		}
		if v, ok := quotas[a[0].(string)]; ok {
			return nil, [][]driver.Value{v}, nil
		}
		return nil, nil, nil
	})
	return f, &rows, quotas
}

func TestMeterStoreContractParity(t *testing.T) {
	t.Run("memory", func(t *testing.T) { meterContract(t, NewMemMeter()) })
	t.Run("file", func(t *testing.T) {
		m, err := OpenFileMeter(filepath.Join(t.TempDir(), "u.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		defer m.Close()
		meterContract(t, m)
	})
	t.Run("postgres-fake", func(t *testing.T) {
		f, _, _ := newMeterFake()
		meterContract(t, NewPGMeter(f.Open()))
		for _, q := range f.Statements() {
			if strings.HasPrefix(q, "SELECT") && !strings.Contains(q, "tenant_id = $1") {
				t.Errorf("unscoped statement: %s", q)
			}
		}
	})
}

func TestPGMeterErrorsAndRLS(t *testing.T) {
	f, rows, _ := newMeterFake()
	m := NewPGMeter(f.Open())
	at := time.Date(2025, 3, 10, 1, 0, 0, 0, time.UTC)
	f.FailOn("INSERT INTO decision_usage_events", errors.New("disk full"))
	if err := m.Record(ev("a", "x", "", "", 200, 1, at)); err == nil || len(*rows) != 0 {
		t.Fatalf("expected failure without side effects: %v", err)
	}
	f.ClearFailures()
	f.FailOn("GROUP BY", errors.New("down"))
	if _, err := m.Usage("a", at, at.Add(time.Hour), 1); err == nil {
		t.Fatal("expected usage failure")
	}
	f.ClearFailures()
	f.FailOn("FROM decision_tenant_quotas", errors.New("down"))
	if _, _, err := m.Quota("a"); err == nil {
		t.Fatal("expected quota failure")
	}
	f.ClearFailures()
	// RLS emulation: a session scoped to tenant b cannot insert for tenant a.
	db := f.Open()
	tx, _ := db.Begin()
	tx.Exec(qMeterTenant, "b")
	if _, err := tx.Exec(qInsertUsage, "a", "desk", "x", "", "", 200, 1, 1, at); err == nil {
		t.Fatal("RLS emulation allowed cross-tenant insert")
	}
	tx.Rollback()
}

func TestFileMeterPersistsAndRejectsCorruption(t *testing.T) {
	p := filepath.Join(t.TempDir(), "u.jsonl")
	m, err := OpenFileMeter(p)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2025, 3, 10, 1, 0, 0, 0, time.UTC)
	daily := int64(9)
	if err := m.Record(ev("a", "rest:x", "", "", 200, 3, at)); err != nil {
		t.Fatal(err)
	}
	if err := m.SetQuota(QuotaRow{TenantID: "a", Tier: TierDesk, DailyUnits: &daily}); err != nil {
		t.Fatal(err)
	}
	m.Close()
	m2, err := OpenFileMeter(p)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := m2.Usage("a", at.Truncate(24*time.Hour), at.Truncate(24*time.Hour).Add(24*time.Hour), 5)
	q, ok, _ := m2.Quota("a")
	if u.Units != 3 || !ok || *q.DailyUnits != 9 {
		t.Fatalf("reload: %+v %+v", u, q)
	}
	m2.Close()
	if err := writeFile(p, "not json\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileMeter(p); err == nil {
		t.Fatal("corrupt file accepted")
	}
}

func TestMemMeterBounded(t *testing.T) {
	m := NewMemMeter()
	at := time.Date(2025, 3, 10, 1, 0, 0, 0, time.UTC)
	for i := 0; i < maxMemEvents+10; i++ {
		m.Record(ev("a", "x", "", "", 200, 1, at))
	}
	if u, _ := m.Usage("a", at.Add(-time.Hour), at.Add(time.Hour), 0); u.Calls != maxMemEvents {
		t.Fatalf("calls=%d", u.Calls)
	}
}
