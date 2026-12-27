// Package workflow holds the tenant-isolated WorkflowContext and the
// append-only, hash-chained decision ledger. Every context mutation, model
// build, Kelly verdict, delegation plan and realised outcome is an Event;
// current state is a pure replay of events.
package workflow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Vertical is the product vertical a context belongs to.
type Vertical string

const (
	WorkQueue    Vertical = "work_queue"
	CVETerminal  Vertical = "cve_terminal"
	EnergyPPA    Vertical = "energy_ppa"
	EvalPipeline Vertical = "eval_pipeline"
)

// Valid reports whether v is a known vertical.
func (v Vertical) Valid() bool {
	switch v {
	case WorkQueue, CVETerminal, EnergyPPA, EvalPipeline:
		return true
	}
	return false
}

// Event kinds.
const (
	EvContext  = "context.snapshot"
	EvModel    = "model.built"
	EvVerdict  = "kelly.verdict"
	EvPlan     = "delegation.plan"
	EvFeedback = "outcome.recorded"
)

// Errors.
var (
	ErrNotFound = errors.New("workflow: not found")
	ErrInvalid  = errors.New("workflow: invalid input")
	ErrConflict = errors.New("workflow: version conflict")
	ErrTampered = errors.New("workflow: ledger hash chain broken")
)

// RiskPolicy is the per-context risk configuration (all fractions of bankroll).
type RiskPolicy struct {
	FMax             float64 `json:"f_max"`
	LambdaFrac       float64 `json:"lambda_frac"`
	EpsRuin          float64 `json:"eps_ruin"`
	Alpha            float64 `json:"alpha"`
	DMax             float64 `json:"d_max"`
	EtaTail          float64 `json:"eta_tail"`
	EtaSkew          float64 `json:"eta_skew"`
	EtaEpistemic     float64 `json:"eta_epistemic"`
	MinFraction      float64 `json:"min_fraction"`
	EscalateShrink   float64 `json:"escalate_shrink"`
	HumanApprovalUSD float64 `json:"human_approval_usd"`
	TokenCeiling     int64   `json:"token_ceiling"`
}

// DefaultRiskPolicy mirrors kelly.DefaultParams.
func DefaultRiskPolicy() RiskPolicy {
	return RiskPolicy{FMax: 0.25, LambdaFrac: 0.5, EpsRuin: 0.05, Alpha: 0.95, DMax: 0.10,
		EtaTail: 0.10, EtaSkew: 0.25, EtaEpistemic: 8, MinFraction: 1e-4, EscalateShrink: 0.35}
}

// Evidence kinds.
const (
	EvidenceKB   = "kb"
	EvidenceCVE  = "cve"
	EvidencePPA  = "ppa"
	EvidenceWork = "work"
	EvidenceEval = "eval"
)

// Evidence is an attached, hashed evidence packet reference.
type Evidence struct {
	Kind    string `json:"kind"`
	Ref     string `json:"ref"`
	Summary string `json:"summary,omitempty"`
	SHA256  string `json:"sha256,omitempty"`
}

// Context is the tenant-scoped workflow context.
type Context struct {
	ID           string     `json:"id"`
	TenantID     string     `json:"tenant_id"`
	Vertical     Vertical   `json:"product_vertical"`
	BankrollUSD  float64    `json:"bankroll_usd"`
	RiskPolicy   RiskPolicy `json:"risk_policy"`
	Evidence     []Evidence `json:"evidence_packets"`
	LinkedWorkID string     `json:"linked_work_id,omitempty"`
	LinkedCVEID  string     `json:"linked_cve_id,omitempty"`
	Version      int        `json:"version"`
	SHA256       string     `json:"content_sha256"`
}

var (
	idRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	cveRe  = regexp.MustCompile(`^CVE-[0-9]{4}-[0-9]{4,}$`)
	uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	shaRe  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ValidID reports whether s is an acceptable tenant or context identifier.
func ValidID(s string) bool { return idRe.MatchString(s) }

func fin(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }

// Validate checks all fields. The context hash is not checked here.
func (c Context) Validate() error {
	bad := func(f string, a ...any) error { return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(f, a...)) }
	switch {
	case !ValidID(c.TenantID):
		return bad("tenant_id malformed")
	case !ValidID(c.ID):
		return bad("context id malformed")
	case !c.Vertical.Valid():
		return bad("product_vertical must be work_queue|cve_terminal|energy_ppa|eval_pipeline")
	case !fin(c.BankrollUSD) || c.BankrollUSD < 0:
		return bad("bankroll_usd must be finite and >= 0")
	case c.LinkedWorkID != "" && !uuidRe.MatchString(c.LinkedWorkID):
		return bad("linked_work_id must be a UUID")
	case c.LinkedCVEID != "" && !cveRe.MatchString(c.LinkedCVEID):
		return bad("linked_cve_id must match CVE-YYYY-NNNN")
	case len(c.Evidence) > 200:
		return bad("too many evidence packets")
	}
	r := c.RiskPolicy
	for name, x := range map[string]float64{"f_max": r.FMax, "lambda_frac": r.LambdaFrac, "eps_ruin": r.EpsRuin, "alpha": r.Alpha,
		"d_max": r.DMax, "eta_tail": r.EtaTail, "eta_skew": r.EtaSkew, "eta_epistemic": r.EtaEpistemic,
		"min_fraction": r.MinFraction, "escalate_shrink": r.EscalateShrink, "human_approval_usd": r.HumanApprovalUSD} {
		if !fin(x) || x < 0 {
			return bad("risk_policy.%s must be finite and >= 0", name)
		}
	}
	if r.FMax <= 0 || r.FMax > 1 || r.LambdaFrac <= 0 || r.LambdaFrac > 1 || r.EpsRuin <= 0 || r.EpsRuin >= 1 || r.Alpha <= 0 || r.Alpha >= 1 || r.EscalateShrink > 1 {
		return bad("risk_policy range violation")
	}
	if r.TokenCeiling < 0 {
		return bad("risk_policy.token_ceiling must be >= 0")
	}
	for i, e := range c.Evidence {
		switch e.Kind {
		case EvidenceKB, EvidenceCVE, EvidencePPA, EvidenceWork, EvidenceEval:
		default:
			return bad("evidence %d: unknown kind", i)
		}
		if e.Ref == "" || len(e.Ref) > 512 || len(e.Summary) > 2048 {
			return bad("evidence %d: ref/summary size", i)
		}
		if e.SHA256 != "" && !shaRe.MatchString(e.SHA256) {
			return bad("evidence %d: sha256 must be 64 lowercase hex", i)
		}
	}
	return nil
}

// Seal sorts evidence deterministically (kind, ref), dedupes, and sets SHA256.
// SHA256 covers every field except Version and SHA256 itself.
func (c *Context) Seal() {
	sort.SliceStable(c.Evidence, func(i, j int) bool {
		a, b := c.Evidence[i], c.Evidence[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Ref < b.Ref
	})
	dedup := c.Evidence[:0:0]
	for _, e := range c.Evidence {
		if n := len(dedup); n > 0 && dedup[n-1].Kind == e.Kind && dedup[n-1].Ref == e.Ref {
			dedup[n-1] = e // last write wins
			continue
		}
		dedup = append(dedup, e)
	}
	c.Evidence = dedup
	if c.Evidence == nil {
		c.Evidence = []Evidence{}
	}
	cp := *c
	cp.Version, cp.SHA256 = 0, ""
	b, _ := json.Marshal(cp)
	s := sha256.Sum256(b)
	c.SHA256 = hex.EncodeToString(s[:])
}

// Event is one append-only ledger record.
type Event struct {
	Seq       int64           `json:"-"` // global arrival order; never exposed across tenants
	TenantSeq int64           `json:"tenant_seq"`
	TenantID  string          `json:"tenant_id"`
	ContextID string          `json:"context_id"`
	Kind      string          `json:"kind"`
	At        string          `json:"at"`
	Payload   json.RawMessage `json:"payload"`
	PrevHash  string          `json:"prev_hash"`
	Hash      string          `json:"hash"`
}

// ComputeHash returns the chain hash of e (Hash field ignored).
func ComputeHash(e Event) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%d|%s|%s|%s|%s|", e.PrevHash, e.TenantSeq, e.TenantID, e.ContextID, e.Kind, e.At)
	h.Write(e.Payload)
	return hex.EncodeToString(h.Sum(nil))
}

// Store is the persistence seam. Implementations must make Append atomic per
// tenant and never mutate or delete stored events. A PostgreSQL
// implementation maps to db/migrations/0008_decision_plane.sql.
type Store interface {
	// Append assigns Seq, TenantSeq, PrevHash and Hash, then persists e.
	Append(e Event) (Event, error)
	// Events returns a tenant's events in TenantSeq order, optionally for one context ("" = all).
	Events(tenantID, contextID string) ([]Event, error)
}

// MemStore is an in-memory Store.
type MemStore struct {
	mu     sync.Mutex
	seq    int64
	events map[string][]Event
}

// NewMemStore returns an empty store.
func NewMemStore() *MemStore { return &MemStore{events: map[string][]Event{}} }

// Append implements Store.
func (m *MemStore) Append(e Event) (Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.appendLocked(e), nil
}

func (m *MemStore) appendLocked(e Event) Event {
	list := m.events[e.TenantID]
	m.seq++
	e.Seq = m.seq
	e.TenantSeq = int64(len(list)) + 1
	e.PrevHash = strings.Repeat("0", 64)
	if n := len(list); n > 0 {
		e.PrevHash = list[n-1].Hash
	}
	e.Payload = append(json.RawMessage(nil), e.Payload...)
	e.Hash = ComputeHash(e)
	m.events[e.TenantID] = append(list, e)
	return e
}

// Events implements Store.
func (m *MemStore) Events(tenantID, contextID string) ([]Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Event
	for _, e := range m.events[tenantID] {
		if contextID == "" || e.ContextID == contextID {
			e.Payload = append(json.RawMessage(nil), e.Payload...)
			out = append(out, e)
		}
	}
	return out, nil
}

// Verify checks a tenant's hash chain from genesis.
func Verify(events []Event) error {
	prev := strings.Repeat("0", 64)
	for i, e := range events {
		if e.TenantSeq != int64(i+1) || e.PrevHash != prev || e.Hash != ComputeHash(e) {
			return fmt.Errorf("%w at tenant_seq %d", ErrTampered, e.TenantSeq)
		}
		prev = e.Hash
	}
	return nil
}

// Ledger is the tenant-scoped API over a Store. All lookups take the tenant
// explicitly; a context owned by another tenant is reported as ErrNotFound.
type Ledger struct {
	Store Store
	Now   func() string // RFC3339 UTC; injected so tests are deterministic
	mu    sync.Mutex    // serialises read-modify-write sequences
}

// NewLedger returns a ledger over s.
func NewLedger(s Store, now func() string) *Ledger { return &Ledger{Store: s, Now: now} }

// Record appends a typed payload as an event.
func (l *Ledger) Record(tenant, contextID, kind string, payload any) (Event, error) {
	if !ValidID(tenant) {
		return Event{}, fmt.Errorf("%w: tenant_id malformed", ErrInvalid)
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return Event{}, err
	}
	return l.Store.Append(Event{TenantID: tenant, ContextID: contextID, Kind: kind, At: l.Now(), Payload: b})
}

// Lock serialises a multi-step operation (read, decide, append).
func (l *Ledger) Lock() func() { l.mu.Lock(); return l.mu.Unlock }

// GetContext replays the latest context snapshot for (tenant, id).
func (l *Ledger) GetContext(tenant, id string) (Context, error) {
	evs, err := l.Store.Events(tenant, id)
	if err != nil {
		return Context{}, err
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == EvContext {
			var c Context
			if err := json.Unmarshal(evs[i].Payload, &c); err != nil {
				return Context{}, err
			}
			if c.TenantID != tenant {
				return Context{}, ErrNotFound
			}
			return c, nil
		}
	}
	return Context{}, ErrNotFound
}

// PutContext validates, seals and appends a new context version. The caller
// supplies the intended base version (0 for create); a mismatch is ErrConflict.
func (l *Ledger) PutContext(c Context, baseVersion int) (Context, error) {
	defer l.Lock()()
	cur, err := l.GetContext(c.TenantID, c.ID)
	switch {
	case errors.Is(err, ErrNotFound):
		if baseVersion != 0 {
			return Context{}, ErrConflict
		}
	case err != nil:
		return Context{}, err
	case cur.Version != baseVersion:
		return Context{}, ErrConflict
	}
	if err := c.Validate(); err != nil {
		return Context{}, err
	}
	c.Seal()
	c.Version = baseVersion + 1
	if _, err := l.Record(c.TenantID, c.ID, EvContext, c); err != nil {
		return Context{}, err
	}
	return c, nil
}

// Replay returns decoded payloads of events of one kind for a context, oldest first.
func Replay[T any](l *Ledger, tenant, contextID, kind string) ([]T, []Event, error) {
	evs, err := l.Store.Events(tenant, contextID)
	if err != nil {
		return nil, nil, err
	}
	var out []T
	var meta []Event
	for _, e := range evs {
		if e.Kind != kind {
			continue
		}
		var v T
		if err := json.Unmarshal(e.Payload, &v); err != nil {
			return nil, nil, err
		}
		out = append(out, v)
		meta = append(meta, e)
	}
	return out, meta, nil
}
