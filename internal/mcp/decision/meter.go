package decision

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// UsageEvent is one metered call. It maps 1:1 to decision_usage_events.
type UsageEvent struct {
	TenantID   string    `json:"tenant_id"`
	Tier       Tier      `json:"tier"`
	Operation  string    `json:"operation"`
	ToolName   string    `json:"tool_name"`
	Vertical   string    `json:"vertical"`
	StatusCode int       `json:"status_code"`
	CostUnits  int64     `json:"cost_units"`
	LatencyMS  int64     `json:"latency_ms"`
	RecordedAt time.Time `json:"recorded_at"`
}

func (e UsageEvent) validate() error {
	switch {
	case e.TenantID == "":
		return errors.New("usage: tenant_id required")
	case e.Operation == "":
		return errors.New("usage: operation required")
	case e.CostUnits < 0 || e.LatencyMS < 0:
		return errors.New("usage: cost_units and latency_ms must be >= 0")
	case e.StatusCode < 100 || e.StatusCode > 599:
		return errors.New("usage: status_code out of range")
	}
	if _, ok := tierLimits[e.Tier]; !ok {
		return errors.New("usage: unknown tier")
	}
	return nil
}

// OpTotal aggregates events by operation and tool.
type OpTotal struct {
	Operation string `json:"operation"`
	ToolName  string `json:"tool_name"`
	Calls     int64  `json:"calls"`
	Units     int64  `json:"cost_units"`
	Errors    int64  `json:"errors"` // status >= 400
}

// Usage is a tenant's metered activity in [From, To).
type Usage struct {
	From        time.Time    `json:"from"`
	To          time.Time    `json:"to"`
	Calls       int64        `json:"calls"`
	Units       int64        `json:"cost_units"`
	ByOperation []OpTotal    `json:"by_operation"`
	Recent      []UsageEvent `json:"recent"`
}

// MeterStore persists usage events and per-tenant quota overrides. Every
// method is scoped by tenant.
type MeterStore interface {
	// Record appends an event.
	Record(UsageEvent) error
	// Usage totals events in [from, to) and returns up to `recent` newest events.
	Usage(tenant string, from, to time.Time, recent int) (Usage, error)
	// Quota returns the tenant's override row, if any.
	Quota(tenant string) (QuotaRow, bool, error)
	// SetQuota creates or replaces the tenant's override row.
	SetQuota(QuotaRow) error
}

func sortTotals(m map[[2]string]*OpTotal) []OpTotal {
	out := make([]OpTotal, 0, len(m))
	for _, v := range m {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Operation != out[j].Operation {
			return out[i].Operation < out[j].Operation
		}
		return out[i].ToolName < out[j].ToolName
	})
	return out
}

// maxMemEvents bounds the in-memory event list per tenant. When exceeded the
// oldest events are dropped, so totals from MemMeter are exact only below it.
const maxMemEvents = 100_000

// MemMeter is an in-memory MeterStore.
type MemMeter struct {
	mu     sync.Mutex
	events map[string][]UsageEvent
	quotas map[string]QuotaRow
}

// NewMemMeter returns an empty store.
func NewMemMeter() *MemMeter {
	return &MemMeter{events: map[string][]UsageEvent{}, quotas: map[string]QuotaRow{}}
}

// Record implements MeterStore.
func (m *MemMeter) Record(e UsageEvent) error {
	if err := e.validate(); err != nil {
		return err
	}
	e.RecordedAt = e.RecordedAt.UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	list := append(m.events[e.TenantID], e)
	if len(list) > maxMemEvents {
		list = append([]UsageEvent(nil), list[len(list)-maxMemEvents:]...)
	}
	m.events[e.TenantID] = list
	return nil
}

// Usage implements MeterStore.
func (m *MemMeter) Usage(tenant string, from, to time.Time, recent int) (Usage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := Usage{From: from.UTC(), To: to.UTC(), Recent: []UsageEvent{}}
	agg := map[[2]string]*OpTotal{}
	var inRange []UsageEvent
	for _, e := range m.events[tenant] {
		if e.RecordedAt.Before(from) || !e.RecordedAt.Before(to) {
			continue
		}
		inRange = append(inRange, e)
		k := [2]string{e.Operation, e.ToolName}
		t := agg[k]
		if t == nil {
			t = &OpTotal{Operation: e.Operation, ToolName: e.ToolName}
			agg[k] = t
		}
		t.Calls++
		t.Units += e.CostUnits
		if e.StatusCode >= 400 {
			t.Errors++
		}
		u.Calls++
		u.Units += e.CostUnits
	}
	u.ByOperation = sortTotals(agg)
	for i := len(inRange) - 1; i >= 0 && len(u.Recent) < recent; i-- {
		u.Recent = append(u.Recent, inRange[i])
	}
	return u, nil
}

// Quota implements MeterStore.
func (m *MemMeter) Quota(tenant string) (QuotaRow, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q, ok := m.quotas[tenant]
	return q, ok, nil
}

// SetQuota implements MeterStore.
func (m *MemMeter) SetQuota(q QuotaRow) error {
	if err := q.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.quotas[q.TenantID] = q
	return nil
}

// FileMeter is a MemMeter that also appends every record to a JSON-lines file.
// On open it replays the file; a malformed line stops startup.
type FileMeter struct {
	*MemMeter
	wmu sync.Mutex
	f   *os.File
}

type meterLine struct {
	Usage *UsageEvent `json:"usage,omitempty"`
	Quota *QuotaRow   `json:"quota,omitempty"`
}

// OpenFileMeter opens or creates path with 0600 permissions.
func OpenFileMeter(path string) (*FileMeter, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	m := &FileMeter{MemMeter: NewMemMeter(), f: f}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 4<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var l meterLine
		if err := json.Unmarshal([]byte(line), &l); err != nil || (l.Usage == nil) == (l.Quota == nil) {
			f.Close()
			return nil, fmt.Errorf("usage file line %d is malformed", n)
		}
		if l.Usage != nil {
			err = m.MemMeter.Record(*l.Usage)
		} else {
			err = m.MemMeter.SetQuota(*l.Quota)
		}
		if err != nil {
			f.Close()
			return nil, fmt.Errorf("usage file line %d: %w", n, err)
		}
	}
	if err := sc.Err(); err != nil {
		f.Close()
		return nil, err
	}
	return m, nil
}

func (m *FileMeter) write(l meterLine) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	m.wmu.Lock()
	defer m.wmu.Unlock()
	if _, err := m.f.Write(append(b, '\n')); err != nil {
		return err
	}
	return m.f.Sync()
}

// Record implements MeterStore; the event is durable before it is counted.
func (m *FileMeter) Record(e UsageEvent) error {
	if err := e.validate(); err != nil {
		return err
	}
	if err := m.write(meterLine{Usage: &e}); err != nil {
		return err
	}
	return m.MemMeter.Record(e)
}

// SetQuota implements MeterStore.
func (m *FileMeter) SetQuota(q QuotaRow) error {
	if err := q.Validate(); err != nil {
		return err
	}
	if err := m.write(meterLine{Quota: &q}); err != nil {
		return err
	}
	return m.MemMeter.SetQuota(q)
}

// Close closes the file.
func (m *FileMeter) Close() error { return m.f.Close() }
