package decision

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// PGMeter is a MeterStore over PostgreSQL (db/migrations/0009_decision_metering.sql).
// Like workflow.PGStore it imports no driver and scopes every statement by
// tenant_id after setting app.tenant_id for row-level security.
type PGMeter struct {
	DB      *sql.DB
	Timeout time.Duration // per operation; 0 means 10s
}

// NewPGMeter returns a PGMeter over db.
func NewPGMeter(db *sql.DB) *PGMeter { return &PGMeter{DB: db} }

const (
	qMeterTenant = `SELECT set_config('app.tenant_id', $1, true)`

	qInsertUsage = `INSERT INTO decision_usage_events (tenant_id, tier, operation, tool_name, vertical, status_code, cost_units, latency_ms, recorded_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`

	qUsageTotals = `SELECT operation, tool_name, COUNT(*)::bigint, COALESCE(SUM(cost_units), 0)::bigint, (COUNT(*) FILTER (WHERE status_code >= 400))::bigint
FROM decision_usage_events WHERE tenant_id = $1 AND recorded_at >= $2 AND recorded_at < $3
GROUP BY operation, tool_name ORDER BY operation, tool_name`

	qUsageRecent = `SELECT tier, operation, tool_name, vertical, status_code, cost_units, latency_ms, recorded_at
FROM decision_usage_events WHERE tenant_id = $1 AND recorded_at >= $2 AND recorded_at < $3
ORDER BY recorded_at DESC, id DESC LIMIT $4`

	qQuotaGet = `SELECT tier, rps, burst, daily_units FROM decision_tenant_quotas WHERE tenant_id = $1`

	qQuotaSet = `INSERT INTO decision_tenant_quotas (tenant_id, tier, rps, burst, daily_units, updated_at)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (tenant_id) DO UPDATE SET tier = EXCLUDED.tier, rps = EXCLUDED.rps, burst = EXCLUDED.burst,
daily_units = EXCLUDED.daily_units, updated_at = EXCLUDED.updated_at
WHERE decision_tenant_quotas.tenant_id = $1`
)

func (m *PGMeter) tx(tenant string, readOnly bool) (*sql.Tx, context.Context, context.CancelFunc, error) {
	d := m.Timeout
	if d <= 0 {
		d = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), d)
	tx, err := m.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: readOnly})
	if err != nil {
		cancel()
		return nil, nil, nil, fmt.Errorf("usage store begin: %w", err)
	}
	if _, err := tx.ExecContext(ctx, qMeterTenant, tenant); err != nil {
		_ = tx.Rollback()
		cancel()
		return nil, nil, nil, fmt.Errorf("usage store set tenant: %w", err)
	}
	return tx, ctx, cancel, nil
}

// Record implements MeterStore.
func (m *PGMeter) Record(e UsageEvent) error {
	if err := e.validate(); err != nil {
		return err
	}
	tx, ctx, cancel, err := m.tx(e.TenantID, false)
	if err != nil {
		return err
	}
	defer cancel()
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, qInsertUsage, e.TenantID, string(e.Tier), e.Operation, e.ToolName, e.Vertical,
		e.StatusCode, e.CostUnits, e.LatencyMS, e.RecordedAt.UTC()); err != nil {
		return fmt.Errorf("usage store insert: %w", err)
	}
	return tx.Commit()
}

// Usage implements MeterStore.
func (m *PGMeter) Usage(tenant string, from, to time.Time, recent int) (Usage, error) {
	u := Usage{From: from.UTC(), To: to.UTC(), ByOperation: []OpTotal{}, Recent: []UsageEvent{}}
	tx, ctx, cancel, err := m.tx(tenant, true)
	if err != nil {
		return u, err
	}
	defer cancel()
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, qUsageTotals, tenant, from.UTC(), to.UTC())
	if err != nil {
		return u, fmt.Errorf("usage store totals: %w", err)
	}
	for rows.Next() {
		var t OpTotal
		if err := rows.Scan(&t.Operation, &t.ToolName, &t.Calls, &t.Units, &t.Errors); err != nil {
			rows.Close()
			return u, fmt.Errorf("usage store scan: %w", err)
		}
		u.ByOperation = append(u.ByOperation, t)
		u.Calls += t.Calls
		u.Units += t.Units
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return u, err
	}
	rows.Close()
	if recent > 0 {
		rr, err := tx.QueryContext(ctx, qUsageRecent, tenant, from.UTC(), to.UTC(), recent)
		if err != nil {
			return u, fmt.Errorf("usage store recent: %w", err)
		}
		defer rr.Close()
		for rr.Next() {
			e := UsageEvent{TenantID: tenant}
			var tier string
			if err := rr.Scan(&tier, &e.Operation, &e.ToolName, &e.Vertical, &e.StatusCode, &e.CostUnits, &e.LatencyMS, &e.RecordedAt); err != nil {
				return u, fmt.Errorf("usage store scan: %w", err)
			}
			e.Tier, e.RecordedAt = Tier(tier), e.RecordedAt.UTC()
			u.Recent = append(u.Recent, e)
		}
		if err := rr.Err(); err != nil {
			return u, err
		}
	}
	return u, tx.Commit()
}

// Quota implements MeterStore.
func (m *PGMeter) Quota(tenant string) (QuotaRow, bool, error) {
	tx, ctx, cancel, err := m.tx(tenant, true)
	if err != nil {
		return QuotaRow{}, false, err
	}
	defer cancel()
	defer func() { _ = tx.Rollback() }()
	q := QuotaRow{TenantID: tenant}
	var tier string
	var rps sql.NullFloat64
	var burst, daily sql.NullInt64
	switch err := tx.QueryRowContext(ctx, qQuotaGet, tenant).Scan(&tier, &rps, &burst, &daily); {
	case errors.Is(err, sql.ErrNoRows):
		return QuotaRow{}, false, nil
	case err != nil:
		return QuotaRow{}, false, fmt.Errorf("usage store quota: %w", err)
	}
	q.Tier = Tier(tier)
	if rps.Valid {
		q.RPS = &rps.Float64
	}
	if burst.Valid {
		b := int(burst.Int64)
		q.Burst = &b
	}
	if daily.Valid {
		q.DailyUnits = &daily.Int64
	}
	if err := q.Validate(); err != nil {
		return QuotaRow{}, false, err
	}
	return q, true, tx.Commit()
}

// SetQuota implements MeterStore.
func (m *PGMeter) SetQuota(q QuotaRow) error {
	if err := q.Validate(); err != nil {
		return err
	}
	tx, ctx, cancel, err := m.tx(q.TenantID, false)
	if err != nil {
		return err
	}
	defer cancel()
	defer func() { _ = tx.Rollback() }()
	var rps, burst, daily any
	if q.RPS != nil {
		rps = *q.RPS
	}
	if q.Burst != nil {
		burst = int64(*q.Burst)
	}
	if q.DailyUnits != nil {
		daily = *q.DailyUnits
	}
	if _, err := tx.ExecContext(ctx, qQuotaSet, q.TenantID, string(q.Tier), rps, burst, daily, time.Now().UTC()); err != nil {
		return fmt.Errorf("usage store set quota: %w", err)
	}
	return tx.Commit()
}
