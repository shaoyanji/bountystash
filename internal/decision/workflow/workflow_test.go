package workflow

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newLedger() *Ledger {
	return NewLedger(NewMemStore(), func() string { return "2025-01-01T00:00:00Z" })
}

func ctx(tenant, id string) Context {
	return Context{ID: id, TenantID: tenant, Vertical: CVETerminal, BankrollUSD: 1000, RiskPolicy: DefaultRiskPolicy(),
		LinkedCVEID: "CVE-2024-12345", Evidence: []Evidence{{Kind: EvidenceKB, Ref: "kb/b"}, {Kind: EvidenceCVE, Ref: "a"}}}
}

func TestPutGetAndVersioning(t *testing.T) {
	l := newLedger()
	c, err := l.PutContext(ctx("t1", "c1"), 0)
	if err != nil || c.Version != 1 || len(c.SHA256) != 64 {
		t.Fatalf("%+v %v", c, err)
	}
	if c.Evidence[0].Kind != EvidenceCVE {
		t.Fatal("evidence not sorted")
	}
	if _, err := l.PutContext(ctx("t1", "c1"), 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("want conflict, got %v", err)
	}
	c2 := ctx("t1", "c1")
	c2.BankrollUSD = 2000
	got, err := l.PutContext(c2, 1)
	if err != nil || got.Version != 2 || got.SHA256 == c.SHA256 {
		t.Fatalf("%+v %v", got, err)
	}
	cur, _ := l.GetContext("t1", "c1")
	if cur.BankrollUSD != 2000 {
		t.Fatal("latest not returned")
	}
}

func TestContentHashIgnoresVersionAndEvidenceOrder(t *testing.T) {
	a, b := ctx("t", "c"), ctx("t", "c")
	b.Evidence = []Evidence{b.Evidence[1], b.Evidence[0]}
	a.Seal()
	b.Seal()
	b.Version = 9
	if a.SHA256 != b.SHA256 {
		t.Fatal("hash must be order/version independent")
	}
}

func TestTenantIsolation(t *testing.T) {
	l := newLedger()
	if _, err := l.PutContext(ctx("tenantA", "shared"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := l.GetContext("tenantB", "shared"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant read leaked: %v", err)
	}
	// Same id under another tenant is an independent context.
	cb := ctx("tenantB", "shared")
	cb.BankrollUSD = 5
	if _, err := l.PutContext(cb, 0); err != nil {
		t.Fatal(err)
	}
	a, _ := l.GetContext("tenantA", "shared")
	if a.BankrollUSD != 1000 {
		t.Fatal("tenant A mutated by tenant B")
	}
	evs, _ := l.Store.Events("tenantB", "")
	for _, e := range evs {
		if e.TenantID != "tenantB" {
			t.Fatal("event leak")
		}
	}
}

func TestValidationRejects(t *testing.T) {
	muts := map[string]func(*Context){
		"vertical": func(c *Context) { c.Vertical = "bogus" },
		"nan":      func(c *Context) { c.BankrollUSD = math.NaN() },
		"neg":      func(c *Context) { c.BankrollUSD = -1 },
		"inf":      func(c *Context) { c.BankrollUSD = math.Inf(1) },
		"cve":      func(c *Context) { c.LinkedCVEID = "nope" },
		"work":     func(c *Context) { c.LinkedWorkID = "123" },
		"id":       func(c *Context) { c.ID = "../x" },
		"tenant":   func(c *Context) { c.TenantID = "" },
		"fmax":     func(c *Context) { c.RiskPolicy.FMax = 2 },
		"ekind":    func(c *Context) { c.Evidence[0].Kind = "x" },
		"sha":      func(c *Context) { c.Evidence[0].SHA256 = "zz" },
	}
	for n, m := range muts {
		c := ctx("t", "c")
		m(&c)
		if err := c.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s accepted", n)
		}
	}
}

func TestHashChainTamperDetection(t *testing.T) {
	l := newLedger()
	l.PutContext(ctx("t", "c"), 0)
	l.Record("t", "c", EvFeedback, map[string]int{"x": 1})
	evs, _ := l.Store.Events("t", "")
	if err := Verify(evs); err != nil {
		t.Fatal(err)
	}
	evs[0].Payload = []byte(`{"tampered":true}`)
	if err := Verify(evs); !errors.Is(err, ErrTampered) {
		t.Fatal("tamper not detected")
	}
}

func TestFileStorePersistsAndDetectsCorruption(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ledger.jsonl")
	s, err := OpenFileStore(p)
	if err != nil {
		t.Fatal(err)
	}
	l := NewLedger(s, func() string { return "2025-01-01T00:00:00Z" })
	if _, err := l.PutContext(ctx("t", "c"), 0); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s2, err := OpenFileStore(p)
	if err != nil {
		t.Fatal(err)
	}
	l2 := NewLedger(s2, l.Now)
	if c, err := l2.GetContext("t", "c"); err != nil || c.Version != 1 {
		t.Fatalf("%v %v", c, err)
	}
	s2.Close()
	b, _ := os.ReadFile(p)
	os.WriteFile(p, []byte(strings.Replace(string(b), "1000", "9999", 1)), 0o600)
	if _, err := OpenFileStore(p); err == nil {
		t.Fatal("corruption not detected")
	}
}

func TestReplay(t *testing.T) {
	l := newLedger()
	l.PutContext(ctx("t", "c"), 0)
	l.Record("t", "c", EvFeedback, map[string]int{"x": 1})
	l.Record("t", "c", EvFeedback, map[string]int{"x": 2})
	got, meta, err := Replay[map[string]int](l, "t", "c", EvFeedback)
	if err != nil || len(got) != 2 || got[1]["x"] != 2 || meta[0].TenantSeq != 2 {
		t.Fatalf("%v %v", got, err)
	}
}
