package workflow

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/shaoyanji/bountystash/internal/decision/pgfake"
)

// fakeLedgerDB emulates the parts of migration 0008 the store depends on:
// forced RLS on app.tenant_id, the chain trigger, unique keys, check
// constraints, the foreign keys to work_items/vulnerabilities, and rollback.
type fakeLedgerDB struct {
	*pgfake.DB
	events   map[string][]Event
	nextID   int64
	contexts map[string]map[string]any // tenant|id -> projection row
	models   map[string]bool
	works    map[string]bool
	cves     map[string]bool
}

func rls(tx *pgfake.Tx, tenant any) error {
	if tx.Tenant == "" || tx.Tenant != tenant {
		return &pgfake.StateError{Code: "42501", Msg: "row-level security policy violation"}
	}
	return nil
}

func newFake() *fakeLedgerDB {
	f := &fakeLedgerDB{DB: pgfake.New(), events: map[string][]Event{}, contexts: map[string]map[string]any{},
		models: map[string]bool{}, works: map[string]bool{}, cves: map[string]bool{"CVE-2024-12345": true}}

	f.Handle("DESC LIMIT 1", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		if err := rls(tx, a[0]); err != nil {
			return nil, nil, err
		}
		list := f.events[a[0].(string)]
		if len(list) == 0 {
			return []string{"tenant_seq", "hash"}, nil, nil
		}
		h := list[len(list)-1]
		return []string{"tenant_seq", "hash"}, [][]driver.Value{{h.TenantSeq, h.Hash}}, nil
	})
	f.Handle("INSERT INTO decision_events", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		tenant := a[0].(string)
		if err := rls(tx, tenant); err != nil {
			return nil, nil, err
		}
		list := f.events[tenant]
		seq, prev := a[1].(int64), a[7].(string)
		wantPrev, wantSeq := strings.Repeat("0", 64), int64(1)
		if n := len(list); n > 0 {
			wantPrev, wantSeq = list[n-1].Hash, list[n-1].TenantSeq+1
		}
		if seq != wantSeq || prev != wantPrev { // the chain trigger
			return nil, nil, &pgfake.StateError{Code: "P0001", Msg: "decision_events: chain mismatch"}
		}
		if a[5].(string) != a[6].(string) || !json.Valid([]byte(a[6].(string))) { // payload_raw::jsonb = payload
			return nil, nil, &pgfake.StateError{Code: "23514", Msg: "payload check"}
		}
		f.nextID++
		e := Event{Seq: f.nextID, TenantSeq: seq, TenantID: tenant, ContextID: a[2].(string), Kind: a[3].(string),
			At: a[4].(time.Time).UTC().Format(time.RFC3339Nano), Payload: json.RawMessage(a[6].(string)), PrevHash: prev, Hash: a[8].(string)}
		f.events[tenant] = append(list, e)
		tx.OnRollback(func() { f.events[tenant] = f.events[tenant][:len(f.events[tenant])-1]; f.nextID-- })
		return []string{"id"}, [][]driver.Value{{e.Seq}}, nil
	})
	f.Handle("INSERT INTO decision_contexts", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		if err := rls(tx, a[0]); err != nil {
			return nil, nil, err
		}
		if w, ok := a[6].(string); ok && !f.works[w] {
			return nil, nil, &pgfake.StateError{Code: "23503", Msg: "linked_work_id fkey"}
		}
		if c, ok := a[7].(string); ok && !f.cves[c] {
			return nil, nil, &pgfake.StateError{Code: "23503", Msg: "linked_cve_id fkey"}
		}
		key := a[0].(string) + "|" + a[1].(string)
		prev, had := f.contexts[key]
		f.contexts[key] = map[string]any{"vertical": a[2], "bankroll": a[3], "version": a[8], "sha": a[9], "event": a[10]}
		tx.OnRollback(func() {
			if had {
				f.contexts[key] = prev
			} else {
				delete(f.contexts, key)
			}
		})
		return nil, nil, nil
	})
	f.Handle("INSERT INTO decision_model_versions", func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
		if err := rls(tx, a[0]); err != nil {
			return nil, nil, err
		}
		if _, ok := f.contexts[a[0].(string)+"|"+a[1].(string)]; !ok {
			return nil, nil, &pgfake.StateError{Code: "23503", Msg: "model context fkey"}
		}
		key := fmt.Sprint(a[0], a[1], a[2])
		if !f.models[key] {
			f.models[key] = true
			tx.OnRollback(func() { delete(f.models, key) })
		}
		return nil, nil, nil
	})
	sel := func(withCtx bool) pgfake.Handler {
		return func(tx *pgfake.Tx, q string, a []driver.Value) ([]string, [][]driver.Value, error) {
			if err := rls(tx, a[0]); err != nil {
				return nil, nil, err
			}
			var rows [][]driver.Value
			for _, e := range f.events[a[0].(string)] {
				if withCtx && e.ContextID != a[1].(string) {
					continue
				}
				at, _ := time.Parse(time.RFC3339Nano, e.At)
				rows = append(rows, []driver.Value{e.Seq, e.TenantSeq, e.ContextID, e.Kind, at, string(e.Payload), e.PrevHash, e.Hash})
			}
			return []string{"id", "tenant_seq", "context_id", "kind", "at", "payload_raw", "prev_hash", "hash"}, rows, nil
		}
	}
	f.Handle("AND context_id = $2", sel(true))
	f.Handle("FROM decision_events WHERE tenant_id = $1 ORDER BY tenant_seq", sel(false))
	return f
}

func fixedNow() string { return "2025-01-01T00:00:00Z" }

func ledgerFor(s Store) *Ledger { return NewLedger(s, fixedNow) }

// contract exercises the Store behaviour every implementation must share.
func contract(t *testing.T, s Store) {
	t.Helper()
	l := ledgerFor(s)
	a, err := l.PutContext(ctx("tenantA", "c1"), 0)
	if err != nil || a.Version != 1 {
		t.Fatalf("put: %+v %v", a, err)
	}
	c2 := ctx("tenantA", "c1")
	c2.BankrollUSD = 4321.5
	if _, err := l.PutContext(c2, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := l.PutContext(ctx("tenantA", "c1"), 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("want conflict: %v", err)
	}
	digest := strings.Repeat("ab", 32)
	model := map[string]any{"digest": digest, "context_sha256": a.SHA256, "trace_count": 3, "policy": map[string]any{"z": 1, "a": 0.1}, "metrics": map[string]any{}}
	for _, k := range []string{EvModel, EvVerdict, EvPlan, EvFeedback} {
		payload := any(map[string]any{"k": k, "n": 1e-7, "big": 12345678901234567})
		if k == EvModel {
			payload = model
		}
		if _, err := l.Record("tenantA", "c1", k, payload); err != nil {
			t.Fatalf("record %s: %v", k, err)
		}
	}
	cur, err := l.GetContext("tenantA", "c1")
	if err != nil || cur.Version != 2 || cur.BankrollUSD != 4321.5 {
		t.Fatalf("latest context: %+v %v", cur, err)
	}
	fb, meta, err := Replay[map[string]any](l, "tenantA", "c1", EvFeedback)
	if err != nil || len(fb) != 1 || meta[0].TenantSeq != 6 {
		t.Fatalf("replay: %v %v %v", fb, meta, err)
	}
	evs, _ := s.Events("tenantA", "")
	if len(evs) != 6 {
		t.Fatalf("events=%d", len(evs))
	}
	if err := Verify(evs); err != nil {
		t.Fatalf("chain: %v", err)
	}
	if only, _ := s.Events("tenantA", "nope"); len(only) != 0 {
		t.Fatal("context filter leaked")
	}
	// Tenant isolation.
	if _, err := l.GetContext("tenantB", "c1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant read: %v", err)
	}
	if evsB, _ := s.Events("tenantB", ""); len(evsB) != 0 {
		t.Fatal("tenant B sees events")
	}
	if _, err := l.PutContext(ctx("tenantB", "c1"), 0); err != nil {
		t.Fatal(err)
	}
	evsB, _ := s.Events("tenantB", "")
	if len(evsB) != 1 || evsB[0].TenantSeq != 1 || evsB[0].PrevHash != strings.Repeat("0", 64) {
		t.Fatalf("tenant B chain: %+v", evsB)
	}
	if again, _ := s.Events("tenantA", ""); len(again) != 6 {
		t.Fatal("tenant A changed by B")
	}
}

func TestStoreContractParity(t *testing.T) {
	t.Run("memory", func(t *testing.T) { contract(t, NewMemStore()) })
	t.Run("file", func(t *testing.T) {
		fs, err := OpenFileStore(filepath.Join(t.TempDir(), "l.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		defer fs.Close()
		contract(t, fs)
	})
	t.Run("postgres-fake", func(t *testing.T) {
		f := newFake()
		contract(t, NewPGStore(f.Open()))
		if len(f.contexts) != 2 || len(f.models) != 1 {
			t.Fatalf("projections: contexts=%d models=%d", len(f.contexts), len(f.models))
		}
		if row := f.contexts["tenantA|c1"]; row["version"] != int64(2) || row["bankroll"] != "4321.5000" {
			t.Fatalf("context projection: %v", row)
		}
	})
}

func TestPGStoreEveryStatementIsTenantScoped(t *testing.T) {
	f := newFake()
	s := NewPGStore(f.Open())
	l := ledgerFor(s)
	l.PutContext(ctx("tenantA", "c1"), 0)
	l.Record("tenantA", "c1", EvFeedback, map[string]int{"x": 1})
	s.Events("tenantA", "c1")
	s.Events("tenantA", "")
	for _, q := range f.Statements() {
		if strings.HasPrefix(q, "SELECT") && !strings.Contains(q, "tenant_id = $1") {
			t.Errorf("unscoped SELECT: %s", q)
		}
		if strings.Contains(q, "UPDATE") && !strings.Contains(q, "tenant_id = $1") {
			t.Errorf("unscoped UPDATE: %s", q)
		}
	}
	// The fake enforces RLS: a statement under the wrong app.tenant_id is refused.
	db := f.Open()
	tx, _ := db.Begin()
	tx.Exec(qSetTenant, "tenantB")
	_, err := tx.Query(qEvents, "tenantA")
	tx.Rollback()
	if err == nil {
		t.Fatal("RLS emulation let tenant B read tenant A")
	}
}

func TestPGStoreRollbackOnSQLError(t *testing.T) {
	f := newFake()
	s := NewPGStore(f.Open())
	l := ledgerFor(s)
	f.FailOn("INSERT INTO decision_contexts", errors.New("boom"))
	if _, err := l.PutContext(ctx("t", "c"), 0); err == nil {
		t.Fatal("expected failure")
	}
	if evs, _ := s.Events("t", ""); len(evs) != 0 || len(f.events["t"]) != 0 || len(f.contexts) != 0 {
		t.Fatalf("event leaked after rollback: %d", len(f.events["t"]))
	}
	f.ClearFailures()
	if _, err := l.PutContext(ctx("t", "c"), 0); err != nil {
		t.Fatal(err)
	}
	if evs, _ := s.Events("t", ""); len(evs) != 1 || evs[0].TenantSeq != 1 {
		t.Fatalf("chain not clean after rollback: %+v", evs)
	}
	// Foreign-key failure (unknown CVE) maps to ErrInvalid and writes nothing.
	bad := ctx("t", "c2")
	bad.LinkedCVEID = "CVE-2030-99999"
	if _, err := l.PutContext(bad, 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
	bad = ctx("t", "c3")
	bad.LinkedWorkID = "123e4567-e89b-12d3-a456-426614174000"
	if _, err := l.PutContext(bad, 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("want ErrInvalid for work fk, got %v", err)
	}
	if evs, _ := s.Events("t", ""); len(evs) != 1 {
		t.Fatalf("failed puts leaked events: %d", len(evs))
	}
	f.works["123e4567-e89b-12d3-a456-426614174000"] = true
	if _, err := l.PutContext(bad, 0); err != nil {
		t.Fatalf("valid work link rejected: %v", err)
	}
	// Failure while reading the head also leaves state unchanged.
	f.FailOn("DESC LIMIT 1", errors.New("head down"))
	if _, err := l.Record("t", "c", EvFeedback, 1); err == nil {
		t.Fatal("expected head failure")
	}
	f.ClearFailures()
	if err := s.VerifyTenant("t"); err != nil {
		t.Fatal(err)
	}
}

func TestPGStoreRejectsBadEvents(t *testing.T) {
	s := NewPGStore(newFake().Open())
	good := Event{TenantID: "t", ContextID: "c", Kind: EvFeedback, At: fixedNow(), Payload: json.RawMessage(`{}`)}
	cases := map[string]func(*Event){
		"tenant":  func(e *Event) { e.TenantID = "bad id" },
		"context": func(e *Event) { e.ContextID = "" },
		"kind":    func(e *Event) { e.Kind = "other" },
		"at":      func(e *Event) { e.At = "yesterday" },
		"payload": func(e *Event) { e.Payload = json.RawMessage(`{`) },
	}
	for n, m := range cases {
		e := good
		m(&e)
		if _, err := s.Append(e); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s accepted: %v", n, err)
		}
	}
	if _, err := s.Events("bad id", ""); !errors.Is(err, ErrInvalid) {
		t.Error("bad tenant read accepted")
	}
	// Context payload that disagrees with event keys is refused.
	c := ctx("t", "other")
	c.Seal()
	c.Version = 1
	b, _ := json.Marshal(c)
	if _, err := s.Append(Event{TenantID: "t", ContextID: "c", Kind: EvContext, At: fixedNow(), Payload: b}); !errors.Is(err, ErrInvalid) {
		t.Errorf("mismatched context accepted: %v", err)
	}
	if _, err := s.Append(Event{TenantID: "t", ContextID: "c", Kind: EvModel, At: fixedNow(), Payload: json.RawMessage(`{"digest":"x"}`)}); !errors.Is(err, ErrInvalid) {
		t.Errorf("bad model payload accepted: %v", err)
	}
	// Sub-microsecond precision is normalised so the stored value hashes identically.
	e, err := s.Append(Event{TenantID: "t", ContextID: "c", Kind: EvFeedback, At: "2025-01-01T01:00:00.123456789+01:00", Payload: json.RawMessage(`{}`)})
	if err != nil || e.At != "2025-01-01T00:00:00.123456Z" {
		t.Fatalf("%+v %v", e, err)
	}
	if err := s.VerifyTenant("t"); err != nil {
		t.Fatal(err)
	}
}

func TestPGStoreConcurrentAppendsKeepSingleChain(t *testing.T) {
	f := newFake()
	s := NewPGStore(f.Open())
	var wg sync.WaitGroup
	const workers, per = 12, 15
	errs := make(chan error, workers*per)
	for w := 0; w < workers; w++ {
		tenant := []string{"tenantA", "tenantB"}[w%2]
		wg.Add(1)
		go func() {
			defer wg.Done()
			l := ledgerFor(s)
			for i := 0; i < per; i++ {
				if _, err := l.Record(tenant, "c", EvFeedback, map[string]int{"w": w, "i": i}); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	for _, tenant := range []string{"tenantA", "tenantB"} {
		evs, _ := s.Events(tenant, "")
		if len(evs) != workers/2*per {
			t.Fatalf("%s: %d events", tenant, len(evs))
		}
		if err := Verify(evs); err != nil {
			t.Fatalf("%s: forked chain: %v", tenant, err)
		}
		seqs := make([]int, len(evs))
		for i, e := range evs {
			seqs[i] = int(e.TenantSeq)
		}
		if !sort.IntsAreSorted(seqs) || seqs[len(seqs)-1] != len(evs) {
			t.Fatalf("%s: seq gaps", tenant)
		}
	}
}

func TestSQLStateMapping(t *testing.T) {
	if sqlState(errors.New("x")) != "" || sqlState(&pgfake.StateError{Code: "23503"}) != "23503" {
		t.Fatal("sqlState")
	}
	if !errors.Is(wrapSQL("op", &pgfake.StateError{Code: "23514"}), ErrInvalid) {
		t.Fatal("check violation not mapped")
	}
	if errors.Is(wrapSQL("op", errors.New("net")), ErrInvalid) {
		t.Fatal("generic error mapped to invalid")
	}
}

// TestPGStoreLive runs the contract against a real PostgreSQL server when
// BOUNTYSTASH_TEST_PG_DSN is set. It creates a scratch schema, applies every
// file in db/migrations, and drops the schema afterwards.
func TestPGStoreLive(t *testing.T) {
	dsn := os.Getenv("BOUNTYSTASH_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("BOUNTYSTASH_TEST_PG_DSN not set")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := fmt.Sprintf("bs_decision_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec("DROP SCHEMA " + schema + " CASCADE")
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	db, err := sql.Open("pgx", dsn+sep+"search_path="+schema)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	files, _ := filepath.Glob("../../../db/migrations/00*.sql")
	sort.Strings(files)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(b)); err != nil {
			t.Fatalf("migration %s: %v", f, err)
		}
	}
	if _, err := db.Exec(`INSERT INTO vulnerabilities (cve_id, description) VALUES ('CVE-2024-12345', 'fixture')`); err != nil {
		t.Logf("fixture vulnerability insert: %v", err)
	}
	contract(t, NewPGStore(db))
}
