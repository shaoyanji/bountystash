package workflow

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/shaoyanji/bountystash/internal/decision/pglive"
)

// These tests run against a real PostgreSQL server and skip unless
// BOUNTYSTASH_TEST_PG_DSN is set (see internal/decision/pglive).

const liveWorkID = "7f1c2a3e-1111-4222-8333-444455556666"

func liveFixtures(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO vulnerabilities (cve_id, description) VALUES ('CVE-2024-12345', 'fixture')`); err != nil {
		t.Fatalf("vulnerability fixture: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO work_items (id, kind, visibility, status) VALUES ($1, 'bounty', 'public', 'open')`, liveWorkID); err != nil {
		t.Fatalf("work item fixture: %v", err)
	}
}

func countEvents(t *testing.T, s Store, tenant string) int {
	t.Helper()
	evs, err := s.Events(tenant, "")
	if err != nil {
		t.Fatal(err)
	}
	return len(evs)
}

// TestPGStoreLiveLinksAndRoundTrips covers foreign keys to work_items and
// vulnerabilities, UUID parameters, numeric as a string, CHAR(64) hashes,
// timestamp round-tripping and payloads JSONB would rewrite.
func TestPGStoreLiveLinksAndRoundTrips(t *testing.T) {
	env := pglive.Open(t)
	liveFixtures(t, env.Owner)
	s := NewPGStore(env.Owner)
	l := ledgerFor(s)

	c := ctx("tenantA", "linked")
	c.LinkedWorkID = liveWorkID
	c.BankrollUSD = 1234567.8912
	put, err := l.PutContext(c, 0)
	if err != nil {
		t.Fatalf("put linked context: %v", err)
	}
	var work, cve, bankroll, sha string
	var shaLen int
	if err := env.Owner.QueryRow(`SELECT linked_work_id::text, linked_cve_id, bankroll_usd::text, content_sha256, length(content_sha256)
FROM decision_contexts WHERE tenant_id = 'tenantA' AND context_id = 'linked'`).Scan(&work, &cve, &bankroll, &sha, &shaLen); err != nil {
		t.Fatal(err)
	}
	if work != liveWorkID || cve != "CVE-2024-12345" || bankroll != "1234567.8912" || sha != put.SHA256 || shaLen != 64 {
		t.Fatalf("projection row: %s %s %s %s %d", work, cve, bankroll, sha, shaLen)
	}

	before := countEvents(t, s, "tenantA")
	for name, mut := range map[string]func(*Context){
		"missing work item": func(c *Context) { c.LinkedWorkID = "00000000-0000-4000-8000-000000000000" },
		"missing CVE":       func(c *Context) { c.LinkedCVEID = "CVE-1999-0001" },
	} {
		bad := ctx("tenantA", "bad-"+strings.ReplaceAll(name, " ", "-"))
		mut(&bad)
		if _, err := l.PutContext(bad, 0); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%s: want ErrInvalid, got %v", name, err)
		}
	}
	if got := countEvents(t, s, "tenantA"); got != before {
		t.Fatalf("failed projection left %d extra events (append must roll back)", got-before)
	}
	if err := s.VerifyTenant("tenantA"); err != nil {
		t.Fatal(err)
	}

	// Timestamps: a nanosecond, non-UTC input must come back as the
	// normalised microsecond UTC string the hash was computed over.
	ev, err := s.Append(Event{TenantID: "tenantT", ContextID: "t", Kind: EvFeedback,
		At: "2025-03-04T05:06:07.123456789+02:00", Payload: []byte(`{"b":1,"a":[1.0,1e2,12345678901234567890],"s":"é\u2028"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if ev.At != "2025-03-04T03:06:07.123456Z" {
		t.Fatalf("normalised at = %s", ev.At)
	}
	got, err := s.Events("tenantT", "")
	if err != nil || len(got) != 1 {
		t.Fatalf("read back: %v %d", err, len(got))
	}
	if got[0].At != ev.At || got[0].Hash != ev.Hash || string(got[0].Payload) != string(ev.Payload) {
		t.Fatalf("round trip differs:\n%+v\n%+v", got[0], ev)
	}
	if err := Verify(got); err != nil {
		t.Fatalf("verify after round trip: %v", err)
	}

	// Payloads PostgreSQL's jsonb cannot hold must be rejected as invalid
	// input, not surface as an internal error, and must not leave a row.
	for name, payload := range map[string]string{
		"NUL escape": `{"a":"\u0000"}`,
	} {
		_, err := s.Append(Event{TenantID: "tenantT", ContextID: "t", Kind: EvFeedback, At: "2025-01-01T00:00:00Z", Payload: []byte(payload)})
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("%s: want ErrInvalid, got %v", name, err)
		}
	}
	if n := countEvents(t, s, "tenantT"); n != 1 {
		t.Fatalf("tenantT has %d events after rejected payloads", n)
	}
	// Duplicate keys and key order survive verbatim in payload_raw.
	dup, err := s.Append(Event{TenantID: "tenantT", ContextID: "t", Kind: EvFeedback, At: "2025-01-01T00:00:00Z", Payload: []byte(`{"z":1,"a":2,"a":3}`)})
	if err != nil {
		t.Fatalf("duplicate keys: %v", err)
	}
	if err := s.VerifyTenant("tenantT"); err != nil {
		t.Fatal(err)
	}
	if dup.TenantSeq != 2 {
		t.Fatalf("seq %d", dup.TenantSeq)
	}
}

// TestPGStoreLiveRowLevelSecurity connects as a role that owns nothing and
// has only table privileges, so row-level security applies to it even if the
// DSN's role bypasses it.
func TestPGStoreLiveRowLevelSecurity(t *testing.T) {
	env := pglive.Open(t)
	t.Logf("DSN role bypasses RLS: %v", env.OwnerBypassesRLS())
	liveFixtures(t, env.Owner)
	app := env.AppRole()
	s := NewPGStore(app)

	// The full store contract must hold for a restricted role.
	contract(t, s)

	// A third tenant row, written through the restricted role.
	l := ledgerFor(s)
	if _, err := l.PutContext(ctx("tenantC", "c1"), 0); err != nil {
		t.Fatal(err)
	}

	tenantTx := func(tenant string) *sql.Tx {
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

	for _, table := range []string{"decision_events", "decision_contexts"} {
		tx := tenantTx("tenantB")
		if n := count(tx, table, "tenantA"); n != 0 {
			t.Errorf("%s: tenantB session reads %d tenantA rows", table, n)
		}
		if n := count(tx, table, "tenantB"); n == 0 {
			t.Errorf("%s: tenantB session cannot read its own rows", table)
		}
		_ = tx.Rollback()
		tx = tenantTx("")
		if n := count(tx, table, "tenantA"); n != 0 {
			t.Errorf("%s: session without app.tenant_id reads %d rows", table, n)
		}
		_ = tx.Rollback()
	}

	insertEvent := `INSERT INTO decision_events (tenant_id, tenant_seq, context_id, kind, at, payload, payload_raw, prev_hash, hash)
VALUES ($1, $2, 'c1', 'feedback', now(), '{}'::jsonb, '{}', repeat('0', 64), repeat('1', 64))`
	for name, tc := range map[string]struct{ session, tenant string }{
		"wrong tenant":  {"tenantB", "tenantA"},
		"no tenant set": {"", "tenantA"},
	} {
		tx := tenantTx(tc.session)
		_, err := tx.Exec(insertEvent, tc.tenant, 1)
		_ = tx.Rollback()
		if err == nil || sqlState(err) != "42501" {
			t.Errorf("%s: insert into decision_events = %v, want 42501", name, err)
		}
	}
	tx := tenantTx("tenantB")
	var anyID int64
	if err := tx.QueryRow(`SELECT id FROM decision_events WHERE tenant_id = 'tenantB' LIMIT 1`).Scan(&anyID); err != nil {
		t.Fatal(err)
	}
	_, err := tx.Exec(`INSERT INTO decision_contexts (tenant_id, context_id, product_vertical, bankroll_usd, risk_policy, version, content_sha256, event_id)
VALUES ('tenantA', 'x', 'work_queue', 1, '{}'::jsonb, 1, repeat('0', 64), $1)`, anyID)
	_ = tx.Rollback()
	if sqlState(err) != "42501" {
		t.Errorf("cross-tenant insert into decision_contexts = %v, want 42501", err)
	}
	// Cross-tenant UPDATE affects no rows.
	tx = tenantTx("tenantB")
	res, err := tx.Exec(`UPDATE decision_contexts SET bankroll_usd = 0 WHERE tenant_id = 'tenantA'`)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 0 {
		t.Errorf("cross-tenant update changed %d rows", n)
	}
	_ = tx.Rollback()

	// Append-only triggers hold for a role with UPDATE/DELETE/TRUNCATE privileges,
	// even inside its own tenant.
	for name, stmt := range map[string]string{
		"update": `UPDATE decision_events SET kind = 'feedback' WHERE tenant_id = 'tenantA'`,
		"delete": `DELETE FROM decision_events WHERE tenant_id = 'tenantA'`,
		// Plain TRUNCATE is refused earlier, by the foreign keys from the
		// projections; CASCADE reaches the BEFORE TRUNCATE trigger.
		"truncate cascade": `TRUNCATE decision_events CASCADE`,
	} {
		tx := tenantTx("tenantA")
		_, err := tx.Exec(stmt)
		_ = tx.Rollback()
		if err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s on decision_events = %v, want append-only error", name, err)
		}
	}

	tx = tenantTx("tenantA")
	if _, err := tx.Exec(`TRUNCATE decision_events`); err == nil {
		t.Error("plain TRUNCATE of decision_events succeeded")
	}
	_ = tx.Rollback()
	if n := countEvents(t, s, "tenantA"); n != 6 {
		t.Errorf("tenantA has %d events after attacks, want 6", n)
	}

	// The chain trigger refuses a link that does not extend the chain, even
	// when row-level security lets the insert through.
	for name, tc := range map[string]struct {
		seq  int
		prev string
	}{
		"gap in tenant_seq": {9, strings.Repeat("0", 64)},
		"wrong prev_hash":   {0, strings.Repeat("f", 64)},
	} {
		var head int
		var headHash string
		htx := tenantTx("tenantA")
		if err := htx.QueryRow(`SELECT tenant_seq, hash FROM decision_events WHERE tenant_id = 'tenantA' ORDER BY tenant_seq DESC LIMIT 1`).Scan(&head, &headHash); err != nil {
			t.Fatal(err)
		}
		_ = htx.Rollback()
		seq, prev := tc.seq, tc.prev
		if seq == 0 {
			seq = head + 1
		} else {
			prev = strings.TrimSpace(headHash)
		}
		tx := tenantTx("tenantA")
		_, err := tx.Exec(`INSERT INTO decision_events (tenant_id, tenant_seq, context_id, kind, at, payload, payload_raw, prev_hash, hash)
VALUES ('tenantA', $1, 'c1', 'feedback', now(), '{}'::jsonb, '{}', $2, repeat('2', 64))`, seq, prev)
		_ = tx.Rollback()
		if err == nil || !strings.Contains(err.Error(), "chain mismatch") {
			t.Errorf("%s: %v, want chain mismatch", name, err)
		}
	}
	// payload and payload_raw must agree.
	tx = tenantTx("tenantD")
	_, err = tx.Exec(`INSERT INTO decision_events (tenant_id, tenant_seq, context_id, kind, at, payload, payload_raw, prev_hash, hash)
VALUES ('tenantD', 1, 'c1', 'feedback', now(), '{"a":1}'::jsonb, '{"a":2}', repeat('0', 64), repeat('3', 64))`)
	_ = tx.Rollback()
	if sqlState(err) != "23514" {
		t.Errorf("inconsistent payload = %v, want check violation", err)
	}
	if err := s.VerifyTenant("tenantA"); err != nil {
		t.Fatal(err)
	}
}

// TestPGStoreLiveConcurrentTenants appends from many goroutines, through two
// separate connection pools (two server processes), for several tenants at
// once. Chains must not fork, tenant_seq must be contiguous, and no append may
// fail (deadlock, serialization or unique violations).
func TestPGStoreLiveConcurrentTenants(t *testing.T) {
	env := pglive.Open(t)
	pools := []*sql.DB{env.Owner, env.NewOwnerPool()}
	if !env.OwnerBypassesRLS() {
		pools = append(pools, env.AppRole())
	}
	for _, p := range pools {
		p.SetMaxOpenConns(8)
	}
	stores := make([]*PGStore, len(pools))
	for i, p := range pools {
		stores[i] = NewPGStore(p)
	}

	tenants := []string{"tc0", "tc1", "tc2", "tc3", "tc4", "tc5"}
	const writersPerTenant, perWriter = 4, 10
	var wg sync.WaitGroup
	errs := make(chan error, len(tenants)*writersPerTenant*perWriter)
	for ti, tenant := range tenants {
		for w := 0; w < writersPerTenant; w++ {
			s := stores[(ti+w)%len(stores)]
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < perWriter; i++ {
					_, err := s.Append(Event{TenantID: tenant, ContextID: "c", Kind: EvFeedback,
						At: "2025-01-01T00:00:00Z", Payload: []byte(fmt.Sprintf(`{"w":%d,"i":%d}`, w, i))})
					if err != nil {
						errs <- fmt.Errorf("%s w%d i%d: %w", tenant, w, i, err)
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
	want := writersPerTenant * perWriter
	for _, tenant := range tenants {
		evs, err := stores[0].Events(tenant, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) != want {
			t.Fatalf("%s: %d events, want %d", tenant, len(evs), want)
		}
		for i, e := range evs {
			if e.TenantSeq != int64(i+1) {
				t.Fatalf("%s: position %d has tenant_seq %d", tenant, i, e.TenantSeq)
			}
		}
		if err := Verify(evs); err != nil {
			t.Fatalf("%s: chain forked or broken: %v", tenant, err)
		}
	}
}
