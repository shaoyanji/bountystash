-- Decision plane metering: per-tenant quota overrides and an append-only
-- usage event log. Mirrors internal/mcp/decision (QuotaRow, UsageEvent).
-- Tier defaults live in code (sandbox, desk, enterprise); a row here only
-- records the tenant's tier and optional overrides. NULL means "tier default".

BEGIN;

CREATE TABLE decision_tenant_quotas (
    tenant_id   TEXT PRIMARY KEY CHECK (tenant_id ~ '^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$'),
    tier        TEXT NOT NULL CHECK (tier IN ('sandbox', 'desk', 'enterprise')),
    rps         DOUBLE PRECISION CHECK (rps IS NULL OR (rps > 0 AND rps <= 100000)),
    burst       INTEGER CHECK (burst IS NULL OR (burst > 0 AND burst <= 1000000)),
    daily_units BIGINT CHECK (daily_units IS NULL OR daily_units >= 0),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE decision_usage_events (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id   TEXT NOT NULL CHECK (tenant_id ~ '^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$'),
    tier        TEXT NOT NULL CHECK (tier IN ('sandbox', 'desk', 'enterprise')),
    operation   TEXT NOT NULL CHECK (operation <> ''),
    tool_name   TEXT NOT NULL DEFAULT '',
    vertical    TEXT NOT NULL DEFAULT '' CHECK (vertical IN ('', 'work_queue', 'cve_terminal', 'energy_ppa', 'eval_pipeline')),
    status_code INTEGER NOT NULL CHECK (status_code BETWEEN 100 AND 599),
    cost_units  BIGINT NOT NULL CHECK (cost_units >= 0),
    latency_ms  BIGINT NOT NULL CHECK (latency_ms >= 0),
    recorded_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX decision_usage_events_tenant_time_idx ON decision_usage_events (tenant_id, recorded_at DESC);
CREATE INDEX decision_usage_events_tenant_op_idx ON decision_usage_events (tenant_id, operation, tool_name);

-- Usage events are append-only, like decision_events.
CREATE FUNCTION decision_usage_events_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'decision_usage_events is append-only';
END;
$$;

CREATE TRIGGER decision_usage_events_no_change BEFORE UPDATE OR DELETE ON decision_usage_events
    FOR EACH ROW EXECUTE FUNCTION decision_usage_events_immutable();
-- TRUNCATE bypasses row triggers and row-level security, so it needs its own.
CREATE TRIGGER decision_usage_events_no_truncate BEFORE TRUNCATE ON decision_usage_events
    FOR EACH STATEMENT EXECUTE FUNCTION decision_usage_events_immutable();

ALTER TABLE decision_tenant_quotas ENABLE ROW LEVEL SECURITY;
ALTER TABLE decision_usage_events  ENABLE ROW LEVEL SECURITY;
ALTER TABLE decision_tenant_quotas FORCE ROW LEVEL SECURITY;
ALTER TABLE decision_usage_events  FORCE ROW LEVEL SECURITY;

CREATE POLICY decision_tenant_quotas_tenant ON decision_tenant_quotas
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY decision_usage_events_tenant ON decision_usage_events
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

COMMIT;
