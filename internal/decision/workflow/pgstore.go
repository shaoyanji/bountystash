package workflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// PGStore is a Store backed by PostgreSQL through database/sql. It matches
// db/migrations/0008_decision_plane.sql.
//
// The package imports no driver. The caller opens the *sql.DB (the app uses
// the "pgx" driver) and passes it in.
//
// Every statement is scoped by tenant_id = $1 and runs inside a transaction
// that first sets app.tenant_id, so the forced row-level-security policies in
// the migration are a second barrier behind the WHERE clauses.
//
// Appends take the same per-tenant advisory lock the chain trigger takes
// (pg_advisory_xact_lock(hashtextextended(tenant, 0))), read the chain head,
// and insert the next link in one transaction. Two concurrent appends for one
// tenant therefore serialise and cannot fork the chain. The advisory lock is
// transaction-scoped, so it is released on commit or rollback.
//
// Assumption: Event.At is stored as TIMESTAMPTZ, which keeps microseconds.
// Append normalises At to UTC RFC 3339 truncated to microseconds before
// hashing, so the stored value reproduces the hashed string exactly. The
// payload is kept verbatim in payload_raw for the same reason (JSONB does not
// preserve key order or number formatting).
type PGStore struct {
	DB      *sql.DB
	Timeout time.Duration // per operation; 0 means 15s
}

// NewPGStore returns a PGStore over db.
func NewPGStore(db *sql.DB) *PGStore { return &PGStore{DB: db} }

const (
	qSetTenant = `SELECT set_config('app.tenant_id', $1, true)`
	qLock      = `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`
	qHead      = `SELECT tenant_seq, hash FROM decision_events WHERE tenant_id = $1 ORDER BY tenant_seq DESC LIMIT 1`

	qInsertEvent = `INSERT INTO decision_events (tenant_id, tenant_seq, context_id, kind, at, payload, payload_raw, prev_hash, hash)
VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $8, $9) RETURNING id`

	qUpsertContext = `INSERT INTO decision_contexts (tenant_id, context_id, product_vertical, bankroll_usd, risk_policy, evidence, linked_work_id, linked_cve_id, version, content_sha256, event_id)
VALUES ($1, $2, $3, $4::numeric, $5::jsonb, $6::jsonb, $7::uuid, $8, $9, $10, $11)
ON CONFLICT (tenant_id, context_id) DO UPDATE SET product_vertical = EXCLUDED.product_vertical, bankroll_usd = EXCLUDED.bankroll_usd,
risk_policy = EXCLUDED.risk_policy, evidence = EXCLUDED.evidence, linked_work_id = EXCLUDED.linked_work_id, linked_cve_id = EXCLUDED.linked_cve_id,
version = EXCLUDED.version, content_sha256 = EXCLUDED.content_sha256, event_id = EXCLUDED.event_id
WHERE decision_contexts.tenant_id = $1`

	qInsertModel = `INSERT INTO decision_model_versions (tenant_id, context_id, digest, parent_digest, context_sha256, trace_count, policy, metrics, event_id)
VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8::jsonb, $9) ON CONFLICT (tenant_id, context_id, digest) DO NOTHING`

	qEvents    = `SELECT id, tenant_seq, context_id, kind, at, payload_raw, prev_hash, hash FROM decision_events WHERE tenant_id = $1 ORDER BY tenant_seq`
	qEventsCtx = `SELECT id, tenant_seq, context_id, kind, at, payload_raw, prev_hash, hash FROM decision_events WHERE tenant_id = $1 AND context_id = $2 ORDER BY tenant_seq`
)

func (s *PGStore) ctx() (context.Context, context.CancelFunc) {
	d := s.Timeout
	if d <= 0 {
		d = 15 * time.Second
	}
	return context.WithTimeout(context.Background(), d)
}

// NormalizeAt parses an RFC 3339 timestamp and returns the canonical form
// used for hashing and storage: UTC, microsecond precision.
func NormalizeAt(at string) (string, time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("%w: at must be RFC 3339", ErrInvalid)
	}
	t = t.UTC().Truncate(time.Microsecond)
	return t.Format(time.RFC3339Nano), t, nil
}

func validKind(k string) bool {
	switch k {
	case EvContext, EvModel, EvVerdict, EvPlan, EvFeedback:
		return true
	}
	return false
}

// sqlState extracts an SQLSTATE from driver errors (pgconn.PgError has this method).
func sqlState(err error) string {
	var s interface{ SQLState() string }
	if errors.As(err, &s) {
		return s.SQLState()
	}
	return ""
}

func wrapSQL(op string, err error) error {
	switch sqlState(err) {
	case "23503": // foreign_key_violation: linked work item or CVE does not exist
		return fmt.Errorf("%w: referenced work item or CVE not found (%s)", ErrInvalid, op)
	case "23514", "22P02", "22P05": // check_violation, invalid_text_representation, untranslatable_character (jsonb rejects \u0000)
		return fmt.Errorf("%w: %s rejected by database constraint", ErrInvalid, op)
	}
	return fmt.Errorf("decision store %s: %w", op, err)
}

func (s *PGStore) begin(ctx context.Context, tenant string, readOnly bool) (*sql.Tx, error) {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: readOnly})
	if err != nil {
		return nil, wrapSQL("begin", err)
	}
	if _, err := tx.ExecContext(ctx, qSetTenant, tenant); err != nil {
		_ = tx.Rollback()
		return nil, wrapSQL("set tenant", err)
	}
	return tx, nil
}

// Append implements Store.
func (s *PGStore) Append(e Event) (Event, error) {
	if !ValidID(e.TenantID) || !ValidID(e.ContextID) {
		return Event{}, fmt.Errorf("%w: tenant_id and context_id must be valid ids", ErrInvalid)
	}
	if !validKind(e.Kind) {
		return Event{}, fmt.Errorf("%w: unknown event kind", ErrInvalid)
	}
	if !json.Valid(e.Payload) {
		return Event{}, fmt.Errorf("%w: payload is not valid JSON", ErrInvalid)
	}
	at, atTime, err := NormalizeAt(e.At)
	if err != nil {
		return Event{}, err
	}
	e.At = at
	e.Payload = append(json.RawMessage(nil), e.Payload...)

	ctx, cancel := s.ctx()
	defer cancel()
	tx, err := s.begin(ctx, e.TenantID, false)
	if err != nil {
		return Event{}, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit

	if _, err := tx.ExecContext(ctx, qLock, e.TenantID); err != nil {
		return Event{}, wrapSQL("lock chain", err)
	}
	var headSeq int64
	var headHash string
	switch err := tx.QueryRowContext(ctx, qHead, e.TenantID).Scan(&headSeq, &headHash); {
	case errors.Is(err, sql.ErrNoRows):
		headSeq, headHash = 0, strings.Repeat("0", 64)
	case err != nil:
		return Event{}, wrapSQL("read chain head", err)
	}
	e.TenantSeq = headSeq + 1
	e.PrevHash = strings.TrimSpace(headHash)
	e.Hash = ComputeHash(e)

	if err := tx.QueryRowContext(ctx, qInsertEvent, e.TenantID, e.TenantSeq, e.ContextID, e.Kind, atTime,
		string(e.Payload), string(e.Payload), e.PrevHash, e.Hash).Scan(&e.Seq); err != nil {
		return Event{}, wrapSQL("insert event", err)
	}
	if err := project(ctx, tx, e); err != nil {
		return Event{}, err
	}
	if err := tx.Commit(); err != nil {
		return Event{}, wrapSQL("commit", err)
	}
	return e, nil
}

// project maintains the decision_contexts and decision_model_versions read
// projections inside the append transaction.
func project(ctx context.Context, tx *sql.Tx, e Event) error {
	switch e.Kind {
	case EvContext:
		var c Context
		if err := json.Unmarshal(e.Payload, &c); err != nil {
			return fmt.Errorf("%w: context payload: %v", ErrInvalid, err)
		}
		if c.TenantID != e.TenantID || c.ID != e.ContextID {
			return fmt.Errorf("%w: context payload does not match event keys", ErrInvalid)
		}
		pol, _ := json.Marshal(c.RiskPolicy)
		ev, _ := json.Marshal(c.Evidence)
		var work, cve any
		if c.LinkedWorkID != "" {
			work = c.LinkedWorkID
		}
		if c.LinkedCVEID != "" {
			cve = c.LinkedCVEID
		}
		if _, err := tx.ExecContext(ctx, qUpsertContext, e.TenantID, e.ContextID, string(c.Vertical),
			strconv.FormatFloat(c.BankrollUSD, 'f', 4, 64), string(pol), string(ev), work, cve,
			c.Version, c.SHA256, e.Seq); err != nil {
			return wrapSQL("project context", err)
		}
	case EvModel:
		var m struct {
			Digest       string          `json:"digest"`
			ParentDigest string          `json:"parent_digest"`
			ContextSHA   string          `json:"context_sha256"`
			TraceCount   int             `json:"trace_count"`
			Policy       json.RawMessage `json:"policy"`
			Metrics      json.RawMessage `json:"metrics"`
		}
		if err := json.Unmarshal(e.Payload, &m); err != nil || len(m.Digest) != 64 {
			return fmt.Errorf("%w: model payload", ErrInvalid)
		}
		var parent any
		if m.ParentDigest != "" {
			parent = m.ParentDigest
		}
		if _, err := tx.ExecContext(ctx, qInsertModel, e.TenantID, e.ContextID, m.Digest, parent, m.ContextSHA,
			m.TraceCount, string(m.Policy), string(m.Metrics), e.Seq); err != nil {
			return wrapSQL("project model", err)
		}
	}
	return nil
}

// Events implements Store.
func (s *PGStore) Events(tenantID, contextID string) ([]Event, error) {
	if !ValidID(tenantID) {
		return nil, fmt.Errorf("%w: tenant_id malformed", ErrInvalid)
	}
	ctx, cancel := s.ctx()
	defer cancel()
	tx, err := s.begin(ctx, tenantID, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var rows *sql.Rows
	if contextID == "" {
		rows, err = tx.QueryContext(ctx, qEvents, tenantID)
	} else {
		rows, err = tx.QueryContext(ctx, qEventsCtx, tenantID, contextID)
	}
	if err != nil {
		return nil, wrapSQL("read events", err)
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var at time.Time
		var payload string
		if err := rows.Scan(&e.Seq, &e.TenantSeq, &e.ContextID, &e.Kind, &at, &payload, &e.PrevHash, &e.Hash); err != nil {
			return nil, wrapSQL("scan event", err)
		}
		e.TenantID = tenantID
		e.At = at.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
		e.Payload = json.RawMessage(payload)
		e.PrevHash, e.Hash = strings.TrimSpace(e.PrevHash), strings.TrimSpace(e.Hash)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, wrapSQL("read events", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, wrapSQL("commit", err)
	}
	return out, nil
}

// VerifyTenant reads a tenant's whole chain and verifies it.
func (s *PGStore) VerifyTenant(tenantID string) error {
	evs, err := s.Events(tenantID, "")
	if err != nil {
		return err
	}
	return Verify(evs)
}
