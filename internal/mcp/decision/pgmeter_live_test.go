package decision

import (
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shaoyanji/bountystash/internal/decision/pglive"
)

// These tests run against a real PostgreSQL server and skip unless
// BOUNTYSTASH_TEST_PG_DSN is set (see internal/decision/pglive).

func TestPGMeterLive(t *testing.T) {
	t.Run("owner", func(t *testing.T) {
		env := pglive.Open(t)
		meterContract(t, NewPGMeter(env.Owner))
	})
	// The DSN's role may bypass RLS; a role with only table privileges may not.
	t.Run("restricted-role", func(t *testing.T) {
		env := pglive.Open(t)
		meterContract(t, NewPGMeter(env.AppRole()))
	})
}

func TestPGMeterLiveRoundTripsAndQuotas(t *testing.T) {
	env := pglive.Open(t)
	m := NewPGMeter(env.Owner)

	// Microsecond precision and the half-open window [from, to).
	at := time.Date(2025, 3, 10, 12, 0, 0, 123456789, time.FixedZone("x", 2*3600))
	e := ev("rt", "rest:usage", "", "", 200, 3, at)
	if err := m.Record(e); err != nil {
		t.Fatal(err)
	}
	want := at.UTC().Truncate(time.Microsecond)
	u, err := m.Usage("rt", want, want.Add(time.Microsecond), 5)
	if err != nil || u.Calls != 1 || len(u.Recent) != 1 {
		t.Fatalf("window including event: %+v %v", u, err)
	}
	if got := u.Recent[0].RecordedAt; !got.Equal(want) || got.Location() != time.UTC {
		t.Fatalf("recorded_at %v, want %v UTC", got, want)
	}
	if u, _ := m.Usage("rt", want.Add(time.Microsecond), want.Add(time.Hour), 5); u.Calls != 0 {
		t.Fatalf("from is inclusive of later instants only: %+v", u)
	}
	if u, _ := m.Usage("rt", want.Add(-time.Hour), want, 5); u.Calls != 0 {
		t.Fatalf("to must be exclusive: %+v", u)
	}

	// Quota overrides: NULLs, float and bigint round trips, upsert.
	if _, ok, err := m.Quota("q"); ok || err != nil {
		t.Fatalf("missing quota: %v %v", ok, err)
	}
	rps, burst, daily := 0.1, 7, int64(1)<<40
	if err := m.SetQuota(QuotaRow{TenantID: "q", Tier: TierEnterprise, RPS: &rps, Burst: &burst, DailyUnits: &daily}); err != nil {
		t.Fatal(err)
	}
	got, ok, err := m.Quota("q")
	if err != nil || !ok || got.Tier != TierEnterprise || *got.RPS != 0.1 || *got.Burst != 7 || *got.DailyUnits != daily {
		t.Fatalf("quota round trip: %+v %v %v", got, ok, err)
	}
	if err := m.SetQuota(QuotaRow{TenantID: "q", Tier: TierSandbox}); err != nil {
		t.Fatal(err)
	}
	got, _, _ = m.Quota("q")
	if got.Tier != TierSandbox || got.RPS != nil || got.Burst != nil || got.DailyUnits != nil {
		t.Fatalf("upsert must replace overrides with NULLs: %+v", got)
	}
	var rows int
	if err := env.Owner.QueryRow(`SELECT count(*) FROM decision_tenant_quotas WHERE tenant_id = 'q'`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("quota rows %d %v", rows, err)
	}

	// A tenant id the table's CHECK rejects surfaces as an error, not a row.
	if err := m.Record(ev("bad tenant!", "x", "", "", 200, 1, at)); err == nil {
		t.Fatal("tenant id violating the CHECK constraint was stored")
	}
	if err := m.Record(ev("rt", "x", "", "nonsense", 200, 1, at)); err == nil {
		t.Fatal("unknown vertical was stored")
	}
}

func TestPGMeterLiveRowLevelSecurityAndImmutability(t *testing.T) {
	env := pglive.Open(t)
	t.Logf("DSN role bypasses RLS: %v", env.OwnerBypassesRLS())
	app := env.AppRole()
	m := NewPGMeter(app)
	at := time.Date(2025, 3, 10, 1, 0, 0, 0, time.UTC)
	for _, tenant := range []string{"ta", "tb"} {
		if err := m.Record(ev(tenant, "rest:ledger", "", "", 200, 1, at)); err != nil {
			t.Fatal(err)
		}
		if err := m.SetQuota(QuotaRow{TenantID: tenant, Tier: TierDesk}); err != nil {
			t.Fatal(err)
		}
	}

	session := func(tenant string) *sql.Tx {
		tx, err := app.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if tenant != "" {
			if _, err := tx.Exec(`SELECT set_config('app.tenant_id', $1, true)`, tenant); err != nil {
				t.Fatal(err)
			}
		}
		return tx
	}
	count := func(tx *sql.Tx, table, tenant string) int {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM `+table+` WHERE tenant_id = $1`, tenant).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, table := range []string{"decision_usage_events", "decision_tenant_quotas"} {
		tx := session("tb")
		if n := count(tx, table, "ta"); n != 0 {
			t.Errorf("%s: tenant tb session reads %d ta rows", table, n)
		}
		if n := count(tx, table, "tb"); n != 1 {
			t.Errorf("%s: tenant tb session sees %d own rows, want 1", table, n)
		}
		_ = tx.Rollback()
		tx = session("")
		if n := count(tx, table, "ta"); n != 0 {
			t.Errorf("%s: session without app.tenant_id reads %d rows", table, n)
		}
		_ = tx.Rollback()
	}
	for name, tenant := range map[string]string{"wrong tenant": "tb", "no tenant set": ""} {
		tx := session(tenant)
		_, err := tx.Exec(qInsertUsage, "ta", "desk", "x", "", "", 200, 1, 1, at)
		_ = tx.Rollback()
		if err == nil || !strings.Contains(err.Error(), "row-level security") {
			t.Errorf("usage insert, %s: %v", name, err)
		}
		tx = session(tenant)
		_, err = tx.Exec(`INSERT INTO decision_tenant_quotas (tenant_id, tier) VALUES ('tz', 'desk')`)
		_ = tx.Rollback()
		if err == nil || !strings.Contains(err.Error(), "row-level security") {
			t.Errorf("quota insert, %s: %v", name, err)
		}
	}
	// The store itself cannot be pointed at another tenant's rows.
	if u, err := m.Usage("tb", at.Add(-time.Hour), at.Add(time.Hour), 5); err != nil || u.Calls != 1 || u.Recent[0].TenantID != "tb" {
		t.Fatalf("tb usage: %+v %v", u, err)
	}
	tx := session("tb")
	res, err := tx.Exec(`UPDATE decision_tenant_quotas SET tier = 'enterprise' WHERE tenant_id = 'ta'`)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 0 {
		t.Errorf("cross-tenant quota update changed %d rows", n)
	}
	_ = tx.Rollback()

	// decision_usage_events is append-only, including for its own tenant.
	for name, stmt := range map[string]string{
		"update":   `UPDATE decision_usage_events SET cost_units = 0 WHERE tenant_id = 'ta'`,
		"delete":   `DELETE FROM decision_usage_events WHERE tenant_id = 'ta'`,
		"truncate": `TRUNCATE decision_usage_events`,
	} {
		tx := session("ta")
		_, err := tx.Exec(stmt)
		_ = tx.Rollback()
		if err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s on decision_usage_events = %v, want append-only error", name, err)
		}
	}
	if u, _ := m.Usage("ta", at.Add(-time.Hour), at.Add(time.Hour), 5); u.Calls != 1 {
		t.Fatalf("ta usage changed after attacks: %+v", u)
	}
}

func TestPGMeterLiveConcurrent(t *testing.T) {
	env := pglive.Open(t)
	pools := []*sql.DB{env.Owner, env.NewOwnerPool(), env.AppRole()}
	meters := make([]*PGMeter, len(pools))
	for i, p := range pools {
		p.SetMaxOpenConns(8)
		meters[i] = NewPGMeter(p)
	}
	tenants := []string{"m0", "m1", "m2"}
	const writers, per = 6, 20
	at := time.Date(2025, 3, 10, 1, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	errs := make(chan error, len(tenants)*writers*per*2)
	for ti, tenant := range tenants {
		for w := 0; w < writers; w++ {
			m := meters[(ti+w)%len(meters)]
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < per; i++ {
					if err := m.Record(ev(tenant, "rest:ledger", "", "", 200, 2, at)); err != nil {
						errs <- fmt.Errorf("record %s: %w", tenant, err)
					}
					// Concurrent upserts of one row must not fail on the unique key.
					burst := w + 1
					if err := m.SetQuota(QuotaRow{TenantID: tenant, Tier: TierDesk, Burst: &burst}); err != nil {
						errs <- fmt.Errorf("set quota %s: %w", tenant, err)
					}
				}
			}()
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	for _, tenant := range tenants {
		u, err := meters[0].Usage(tenant, at.Add(-time.Hour), at.Add(time.Hour), 0)
		if err != nil || u.Calls != writers*per || u.Units != 2*writers*per {
			t.Fatalf("%s: %+v %v", tenant, u, err)
		}
		if _, ok, err := meters[1].Quota(tenant); !ok || err != nil {
			t.Fatalf("%s quota: %v %v", tenant, ok, err)
		}
	}
}
