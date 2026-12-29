\set ON_ERROR_STOP on
\echo '=== CATALOG: RLS ==='
SELECT relname, relrowsecurity, relforcerowsecurity
FROM pg_class
WHERE relname LIKE 'decision_%' AND relkind = 'r'
ORDER BY relname;

\echo '=== CATALOG: POLICIES ==='
SELECT tablename, policyname, cmd, qual, with_check
FROM pg_policies
WHERE tablename LIKE 'decision_%'
ORDER BY tablename, policyname;

\echo '=== CATALOG: TRIGGERS ==='
SELECT tgrelid::regclass AS tbl, tgname, tgenabled
FROM pg_trigger
WHERE tgrelid::regclass::text LIKE 'decision_%' AND NOT tgisinternal
ORDER BY 1, 2;

\echo '=== CATALOG: TABLE COUNT ==='
SELECT count(*) AS decision_table_count
FROM information_schema.tables
WHERE table_schema = 'public' AND table_name LIKE 'decision_%';

\echo '=== CATALOG ASSERTIONS ==='
DO $$
DECLARE
  t text;
  bad int;
BEGIN
  -- all decision_* tables must have RLS forced on
  SELECT count(*) INTO bad
  FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
  WHERE n.nspname='public' AND c.relname LIKE 'decision_%' AND c.relkind='r'
    AND (c.relrowsecurity IS FALSE OR c.relforcerowsecurity IS FALSE);
  IF bad > 0 THEN RAISE EXCEPTION 'FAIL: % decision tables without forced RLS', bad; END IF;

  -- each decision_* table must have exactly one *_tenant policy, cmd ALL, with the tenant predicate
  FOR t IN
    SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
    WHERE n.nspname='public' AND c.relname LIKE 'decision_%' AND c.relkind='r'
  LOOP
    IF (SELECT count(*) FROM pg_policies WHERE schemaname='public' AND tablename=t AND policyname LIKE '%_tenant') <> 1 THEN
      RAISE EXCEPTION 'FAIL: % does not have exactly one *_tenant policy', t;
    END IF;
    IF (SELECT cmd FROM pg_policies WHERE schemaname='public' AND tablename=t AND policyname LIKE '%_tenant') <> 'ALL' THEN
      RAISE EXCEPTION 'FAIL: % *_tenant policy is not ALL', t;
    END IF;
    IF (SELECT count(*) FROM pg_policies WHERE schemaname='public' AND tablename=t AND policyname LIKE '%_tenant'
        AND qual ILIKE '%current_setting%app.tenant_id%true%'
        AND with_check ILIKE '%current_setting%app.tenant_id%true%') <> 1 THEN
      RAISE EXCEPTION 'FAIL: % *_tenant policy missing tenant predicate', t;
    END IF;
  END LOOP;

  -- required triggers must be enabled
  IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname='decision_events_chain_guard' AND tgenabled IN ('O','R','A')) THEN
    RAISE EXCEPTION 'FAIL: decision_events_chain_guard missing/disabled';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname='decision_events_no_update' AND tgenabled IN ('O','R','A')) THEN
    RAISE EXCEPTION 'FAIL: decision_events_no_update missing/disabled';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname='decision_events_no_truncate' AND tgenabled IN ('O','R','A')) THEN
    RAISE EXCEPTION 'FAIL: decision_events_no_truncate missing/disabled';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname='decision_usage_events_no_change' AND tgenabled IN ('O','R','A')) THEN
    RAISE EXCEPTION 'FAIL: decision_usage_events_no_change missing/disabled';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname='decision_usage_events_no_truncate' AND tgenabled IN ('O','R','A')) THEN
    RAISE EXCEPTION 'FAIL: decision_usage_events_no_truncate missing/disabled';
  END IF;

  RAISE NOTICE 'PASS catalog assertions';
END $$;


BEGIN;
SET LOCAL app.tenant_id = 'tenantA';

INSERT INTO decision_events (tenant_id, tenant_seq, context_id, kind, at, payload, payload_raw, prev_hash, hash)
VALUES ('tenantA', 1, 'ctx1', 'context.snapshot', now(), '{"v":1}'::jsonb, '{"v":1}', repeat('0',64), repeat('a',64));
INSERT INTO decision_events (tenant_id, tenant_seq, context_id, kind, at, payload, payload_raw, prev_hash, hash)
VALUES ('tenantA', 2, 'ctx1', 'model.built', now(), '{"v":2}'::jsonb, '{"v":2}', repeat('a',64), repeat('b',64));
SELECT 'chain genesis+extend OK, rows=' || count(*) FROM decision_events;

DO $$ BEGIN
  INSERT INTO decision_events (tenant_id, tenant_seq, context_id, kind, at, payload, payload_raw, prev_hash, hash)
  VALUES ('tenantA', 4, 'ctx1', 'kelly.verdict', now(), '{"v":3}'::jsonb, '{"v":3}', repeat('b',64), repeat('c',64));
  RAISE EXCEPTION 'FAIL: chain mismatch not blocked';
EXCEPTION WHEN raise_exception THEN
  IF SQLERRM LIKE 'FAIL:%' THEN RAISE; END IF;
  RAISE NOTICE 'PASS chain mismatch blocked: %', SQLERRM;
END $$;

DO $$ BEGIN
  UPDATE decision_events SET kind = 'kelly.verdict' WHERE tenant_seq = 1;
  RAISE EXCEPTION 'FAIL: UPDATE not blocked';
EXCEPTION WHEN raise_exception THEN
  IF SQLERRM LIKE 'FAIL:%' THEN RAISE; END IF;
  RAISE NOTICE 'PASS decision_events UPDATE blocked: %', SQLERRM;
END $$;

DO $$ BEGIN
  DELETE FROM decision_events WHERE tenant_seq = 1;
  RAISE EXCEPTION 'FAIL: DELETE not blocked';
EXCEPTION WHEN raise_exception THEN
  IF SQLERRM LIKE 'FAIL:%' THEN RAISE; END IF;
  RAISE NOTICE 'PASS decision_events DELETE blocked: %', SQLERRM;
END $$;

DO $$ BEGIN
  TRUNCATE decision_events CASCADE;
  RAISE EXCEPTION 'FAIL: TRUNCATE not blocked';
EXCEPTION WHEN raise_exception THEN
  IF SQLERRM LIKE 'FAIL:%' THEN RAISE; END IF;
  RAISE NOTICE 'PASS decision_events TRUNCATE blocked: %', SQLERRM;
END $$;

INSERT INTO decision_tenant_quotas (tenant_id, tier, rps) VALUES ('tenantA', 'desk', 10);
INSERT INTO decision_usage_events (tenant_id, tier, operation, status_code, cost_units, latency_ms, recorded_at)
VALUES ('tenantA', 'desk', 'evaluate', 200, 1, 5, now());

DO $$ BEGIN
  UPDATE decision_usage_events SET cost_units = 99;
  RAISE EXCEPTION 'FAIL: usage UPDATE not blocked';
EXCEPTION WHEN raise_exception THEN
  IF SQLERRM LIKE 'FAIL:%' THEN RAISE; END IF;
  RAISE NOTICE 'PASS decision_usage_events UPDATE blocked: %', SQLERRM;
END $$;

DO $$ BEGIN
  DELETE FROM decision_usage_events;
  RAISE EXCEPTION 'FAIL: usage DELETE not blocked';
EXCEPTION WHEN raise_exception THEN
  IF SQLERRM LIKE 'FAIL:%' THEN RAISE; END IF;
  RAISE NOTICE 'PASS decision_usage_events DELETE blocked: %', SQLERRM;
END $$;

SET LOCAL app.tenant_id = 'tenantB';
SELECT 'RLS tenantB sees decision_events=' || (SELECT count(*) FROM decision_events)
    || ' quotas=' || (SELECT count(*) FROM decision_tenant_quotas)
    || ' usage=' || (SELECT count(*) FROM decision_usage_events);

DO $$ BEGIN
  INSERT INTO decision_usage_events (tenant_id, tier, operation, status_code, cost_units, latency_ms, recorded_at)
  VALUES ('tenantA', 'desk', 'evaluate', 200, 1, 5, now());
  RAISE EXCEPTION 'FAIL: cross-tenant insert not blocked';
EXCEPTION WHEN OTHERS THEN
  IF SQLERRM LIKE 'FAIL:%' THEN RAISE; END IF;
  RAISE NOTICE 'PASS cross-tenant RLS WITH CHECK blocked: %', SQLERRM;
END $$;

ROLLBACK;
