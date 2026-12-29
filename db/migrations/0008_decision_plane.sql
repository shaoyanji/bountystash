-- Decision plane: multi-tenant, append-only, hash-chained audit ledger plus
-- read projections. Mirrors internal/decision/workflow (Event, Context) and
-- internal/decision/model (Version). Applied to a real server by the live tests (BOUNTYSTASH_TEST_PG_DSN).

BEGIN;

CREATE TABLE decision_events (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id     TEXT        NOT NULL CHECK (tenant_id ~ '^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$'),
    tenant_seq    BIGINT      NOT NULL CHECK (tenant_seq > 0),
    context_id    TEXT        NOT NULL CHECK (context_id ~ '^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$'),
    kind          TEXT        NOT NULL CHECK (kind IN ('context.snapshot','model.built','kelly.verdict','delegation.plan','outcome.recorded')),
    at            TIMESTAMPTZ NOT NULL,
    payload       JSONB       NOT NULL,
    -- Exact bytes the hash chain was computed over. JSONB reorders keys and
    -- rewrites numbers, so verification must use this column, not payload.
    payload_raw   TEXT        NOT NULL,
    prev_hash     CHAR(64)    NOT NULL,
    hash          CHAR(64)    NOT NULL,
    CONSTRAINT decision_events_payload_consistent CHECK (payload_raw::jsonb = payload),
    CONSTRAINT decision_events_tenant_seq_unique UNIQUE (tenant_id, tenant_seq),
    CONSTRAINT decision_events_hash_unique UNIQUE (tenant_id, hash)
);

CREATE INDEX decision_events_context_idx ON decision_events (tenant_id, context_id, tenant_seq);
CREATE INDEX decision_events_kind_idx ON decision_events (tenant_id, kind, tenant_seq);

-- Append-only: block UPDATE and DELETE for every role, including the owner.
CREATE FUNCTION decision_events_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'decision_events is append-only';
END;
$$;

CREATE TRIGGER decision_events_no_update BEFORE UPDATE OR DELETE ON decision_events
    FOR EACH ROW EXECUTE FUNCTION decision_events_immutable();
CREATE TRIGGER decision_events_no_truncate BEFORE TRUNCATE ON decision_events
    FOR EACH STATEMENT EXECUTE FUNCTION decision_events_immutable();

-- Hash-chain guard: a new event must extend the tenant's chain exactly.
CREATE FUNCTION decision_events_chain() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    last_seq  BIGINT;
    last_hash CHAR(64);
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended(NEW.tenant_id, 0));
    SELECT tenant_seq, hash INTO last_seq, last_hash
      FROM decision_events WHERE tenant_id = NEW.tenant_id ORDER BY tenant_seq DESC LIMIT 1;
    IF last_seq IS NULL THEN
        IF NEW.tenant_seq <> 1 OR NEW.prev_hash <> repeat('0', 64) THEN
            RAISE EXCEPTION 'decision_events: bad genesis';
        END IF;
    ELSIF NEW.tenant_seq <> last_seq + 1 OR NEW.prev_hash <> last_hash THEN
        RAISE EXCEPTION 'decision_events: chain mismatch';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER decision_events_chain_guard BEFORE INSERT ON decision_events
    FOR EACH ROW EXECUTE FUNCTION decision_events_chain();

-- Projection of the latest context snapshot per (tenant, context).
CREATE TABLE decision_contexts (
    tenant_id       TEXT        NOT NULL,
    context_id      TEXT        NOT NULL,
    product_vertical TEXT       NOT NULL CHECK (product_vertical IN ('work_queue','cve_terminal','energy_ppa','eval_pipeline')),
    bankroll_usd    NUMERIC(20,4) NOT NULL CHECK (bankroll_usd >= 0),
    risk_policy     JSONB       NOT NULL,
    evidence        JSONB       NOT NULL DEFAULT '[]'::jsonb,
    linked_work_id  UUID REFERENCES work_items(id) ON DELETE RESTRICT,
    linked_cve_id   TEXT REFERENCES vulnerabilities(cve_id) ON DELETE RESTRICT,
    version         INTEGER     NOT NULL CHECK (version > 0),
    content_sha256  CHAR(64)    NOT NULL,
    event_id        BIGINT      NOT NULL REFERENCES decision_events(id),
    PRIMARY KEY (tenant_id, context_id)
);

CREATE INDEX decision_contexts_work_idx ON decision_contexts (linked_work_id) WHERE linked_work_id IS NOT NULL;
CREATE INDEX decision_contexts_cve_idx  ON decision_contexts (linked_cve_id)  WHERE linked_cve_id  IS NOT NULL;

-- Content-addressed model versions (digest = SHA-256 of the policy JSON).
CREATE TABLE decision_model_versions (
    tenant_id     TEXT      NOT NULL,
    context_id    TEXT      NOT NULL,
    digest        CHAR(64)  NOT NULL,
    parent_digest CHAR(64),
    context_sha256 CHAR(64) NOT NULL,
    trace_count   INTEGER   NOT NULL CHECK (trace_count >= 0),
    policy        JSONB     NOT NULL,
    metrics       JSONB     NOT NULL,
    event_id      BIGINT    NOT NULL REFERENCES decision_events(id),
    PRIMARY KEY (tenant_id, context_id, digest),
    FOREIGN KEY (tenant_id, context_id) REFERENCES decision_contexts (tenant_id, context_id)
);

-- Row-level security: every statement is scoped to app.tenant_id set per connection.
ALTER TABLE decision_events         ENABLE ROW LEVEL SECURITY;
ALTER TABLE decision_contexts       ENABLE ROW LEVEL SECURITY;
ALTER TABLE decision_model_versions ENABLE ROW LEVEL SECURITY;
ALTER TABLE decision_events         FORCE ROW LEVEL SECURITY;
ALTER TABLE decision_contexts       FORCE ROW LEVEL SECURITY;
ALTER TABLE decision_model_versions FORCE ROW LEVEL SECURITY;

CREATE POLICY decision_events_tenant ON decision_events
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY decision_contexts_tenant ON decision_contexts
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY decision_model_versions_tenant ON decision_model_versions
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

COMMIT;
