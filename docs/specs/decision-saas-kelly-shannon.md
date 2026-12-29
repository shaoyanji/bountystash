# Bountystash Decision Plane: Kelly-Shannon MCP SaaS

Status: implemented on branch `feat/decision-saas-kelly-shannon`. Core packages are Go standard library only and build with `CGO_ENABLED=0`. The PostgreSQL store, per-tenant rate limiting, daily quotas and usage metering are implemented (sections 4, 8). The decision routes are mounted in the main web server (section 6.1), and the CVE valuation in `internal/vulnerability` uses `internal/decision/kelly` (section 3.4).

## 1. Reconciliation with the live repositories

This spec was written after reading `README.md`, `PLAN.md`, `AGENTS.md`, `internal/app/routes.go`, `internal/vulnerability/score.go`, `db/migrations/0001..0007`, `cmd/console-api`, and the `bountystash-console` worker (`src/contact-worker.js`).

| Topic | Live state | Consequence for this spec |
|---|---|---|
| Default branch | `master` (no `main` exists on `origin`). | The feature branch is cut from `origin/master`. |
| Migrations | `db/migrations/NNNN_*.sql`, each wrapped in `BEGIN; ... COMMIT;`. There is no top-level `migrations/`. | The new schema is `db/migrations/0008_decision_plane.sql`. |
| HTTP router | `chi` in `internal/app/routes.go`. Human routes: `/`, `POST /draft`, `/work/{id}`, `/work/{id}/history`, `/review`, `/vulnerabilities[/{id}]`. JSON: `/api/work`, `/api/work/{id}`, `/api/search`, `/api/vulnerabilities/{id}/valuation`, `/api/events/recent`, `POST /api/draft`. `/healthz` and `/api/healthz`. | Decision routes live under a new `/api/v1/decision/` prefix and `/mcp/decision`. They are mounted on the same chi router when `BOUNTYSTASH_DECISION_TOKENS` is set (section 6.1). No existing route changes. |
| IDs | `work_items.id UUID`; `vulnerabilities.cve_id TEXT` with a `CVE-YYYY-NNNN+` check. | `linked_work_id` is validated as UUID and `linked_cve_id` against the same CVE regex. The migration declares matching foreign keys. |
| Existing Kelly | `internal/vulnerability/score.go` had a private `kellyFraction` (binary, capped at 0.25, no input validation). | Now delegates to `kelly.BinaryCapped` (section 3.4). Public API and values are unchanged for valid input. |
| Event trail | `backend_events` is append-only and keyed by work item. | `decision_events` follows the same principle but is tenant-scoped and hash-chained. |
| Database driver | `go.mod` already carries `pgx/v5`; `internal/app/db.go` opens it as `sql.Open("pgx", ...)`. | The stores take a `*sql.DB`. Only `cmd/bountystash-decision-mcp` imports the driver, so core packages stay standard library only. |
| Console | `bountystash-console` is a static, 14 KB-budget site. Its Cloudflare worker proxies only `/api/contact`, `/api/status` and `/api/work` to `cmd/console-api`. | Console views in section 7 are contracts. Surfacing them needs the worker allowlist extended to `/api/v1/decision/*`. That repository was not modified. |
| Tenancy | The existing app has no tenant concept. | Tenancy is introduced only inside the decision plane (bearer token to tenant). |

## 2. Architecture

```
agent / console ──► /mcp/decision (JSON-RPC 2.0)  ─┐
                ──► /api/v1/decision/* (REST)      ├─► Engine ─► Ledger ─► Store (Mem | File | Postgres)
stdio client    ──► cmd/bountystash-decision-mcp  ─┘      │
                                   ┌──────────────────────┼───────────────────────┐
                              kelly (gate)        model (calibrator)       bandwidth (Shannon-Hartley)
```

The ledger store is chosen at startup: in-memory, JSON-lines file (`-data`), or PostgreSQL (`-pg-dsn` / `DECISION_PG_DSN`). Usage metering follows the same choice.

| Package | Role |
|---|---|
| `internal/decision/kelly` | Log-growth optimiser, no-ruin and CVaR caps, shrinkage, action gate. |
| `internal/decision/model` | Beta-Binomial posterior, PAVA and temperature calibration, OOD inflation, policy compilation. |
| `internal/decision/bandwidth` | `B`, `SNR`, `C`, water-filling, coordination-overhead guard. |
| `internal/decision/workflow` | `Context`, hash-chained `Event`, `Store` (memory, JSON-lines file, PostgreSQL `PGStore`), `Ledger`. |
| `internal/decision/pgfake` | Test-only in-process `database/sql` driver used to test the PostgreSQL stores without a server. |
| `internal/decision/pglive` | Test-only helper that creates and drops a migrated scratch schema (and restricted roles) on a real server for the live tests. |
| `internal/mcp/decision` | Engine (the six tools), JSON-RPC server, stdio, HTTP, REST, bearer auth, `Limiter` (token bucket and daily quota), `MeterStore` (memory, file, PostgreSQL). |
| `internal/mcp/decision` (`NewPlane`) | One constructor that builds stores, engine, limiter and handler from a `PlaneConfig`; used by both the standalone binary and the main server, so they share configuration. |
| `cmd/bountystash-decision-mcp` | Standalone binary (`parseConfig`, `buildPlane`, `run`). |

State is event-sourced. The latest context, latest model, live telemetry, and latest verdict are all derived by replaying the tenant's ledger, so every answer is auditable.

Determinism: no package reads a clock or random source. The only timestamps are `Event.At`, injected by the caller. Floats that enter a digest or hash are rounded to 12 decimals first, so bytes do not depend on last-bit platform differences.

## 3. Mathematics and invariants

### 3.1 Kelly gate

Let R be a discrete payoff table `{(p_j, r_j)}` (net return per unit staked). Binary case: win `b` with probability `p`, lose `a`: `R = {(p, +b), (1-p, -a)}` and `f_raw = p/a - (1-p)/b`.

**Objective.** `g(f) = Σ p_j ln(1 + f r_j)`.

**Concavity and uniqueness.** `g'(f) = Σ p_j r_j / (1 + f r_j)` and `g''(f) = -Σ p_j r_j² / (1 + f r_j)² ≤ 0`, strictly negative unless every `r_j` with positive mass is 0. So `g'` is strictly decreasing on the feasible interval and has at most one root. `Optimize` bisects on `g'` (200 steps, no randomness). It returns 0 if `g'(0) ≤ 0` (no edge), the upper bound if `g'` is still positive there, and the root otherwise. This is the safeguarded form of the Newton step requested in the brief, and it cannot diverge.

**Constraints.**
- No ruin: `1 + f r_min ≥ ε` gives `f ≤ (1-ε)/(-r_min)` when `r_min < 0`.
- CVaR: `CVaR_α(-fR) = f · CVaR_α(-R)` for `f ≥ 0` (positive homogeneity), so `CVaR_α(-fR) ≤ D_max` gives `f ≤ D_max / CVaR_α(-R)` when the denominator is positive. CVaR uses fractional atom weights for the exact `(1-α)` tail mass.
- Hard cap `f ≤ f_max`.

Because `g` is concave and all three constraints are upper bounds on `f`, the constrained optimum is `f_opt = min(f*, f_max, ruin_cap, cvar_cap)`. `BindingConstraint` names whichever bound was tightest.

**Shrinkage.** `f_adj = clamp(λ f_opt / (1 + η_tail max(0,κ₂) + η_skew max(0,-γ₁) + η_ep σ_p²), 0, f_max)`.
- Monotonicity: the denominator is non-decreasing in κ₂, in negative skew, and in σ_p², so `f_adj` is non-increasing in each.
- Safety preserved: `λ ≤ 1` and denominator `≥ 1`, so `f_adj ≤ f_opt`, and the ruin and CVaR caps (upper bounds) still hold.

`RawKelly` is the optimum with only the ruin barrier. `OptimalKelly` adds `f_max` and CVaR. `AdjustedKelly` is `f_adj`.

**Gate order** (first match wins):

| Order | Condition | Decision | Binding label |
|---|---|---|---|
| 1 | bankroll ≤ 0 | `ABSTAIN` (budgets 0) | `zero_bankroll` |
| 2 | `f_opt ≤ 0` | `ABSTAIN` | `no_edge` |
| 3 | `f_adj < min_fraction` | `ABSTAIN` | `min_fraction` |
| 4 | `1/denominator < escalate_shrink` | `ESCALATE_HUMAN` | `uncertainty_shrinkage` |
| 5 | `human_approval_usd > 0` and budget above it | `ESCALATE_HUMAN` | `human_approval_threshold` |
| 6 | CVaR or ruin cap was binding | `HEDGE` | `cvar` / `no_ruin` |
| 7 | otherwise | `EXECUTE` | `f_max`, `none`, or `uncertainty_shrinkage` |

`ApprovedBudgetUSD = f_adj · bankroll`. `ApprovedTokenBudget = floor(f_adj · token_ceiling)`. `RuinMargin = 1 + f_adj r_min - ε`. `RationaleHash` is the SHA-256 of the canonical JSON of rounded outcomes, parameters, decision, adjusted fraction and binding constraint.

**Fail-closed rules.** NaN, Inf, negative or zero odds, probabilities outside `[0,1]`, and tables that do not sum to 1 within 1e-9 return `ErrInvalid` (JSON-RPC `-32602`, HTTP 422). With no built model, `sigma_p2` defaults to the maximum 0.25. Callers may raise but never lower the model's `sigma_p2`.

### 3.2 Decision model builder

Input: context SHA, parent digest, traces ordered by ledger sequence, config.

1. **Beta-Binomial.** Posterior `Beta(α₀ + s, β₀ + n - s)`, mean `α/(α+β)`, variance `αβ/((α+β)²(α+β+1))`.
2. **Calibration.** With `n ≥ isotonic_min` (default 30): PAVA over `(score, label)` sorted by score then sequence, giving a monotone step function. Below that: temperature scaling `σ(logit(s)/T)`, `T` found by golden-section on log-loss over `[0.25, 8]`. Metrics: Brier and 10-bin ECE for raw and calibrated scores, plus the reliability bins.
3. **Empirical payoffs.** If at least `empirical_min` (8) traces carry a payoff, a recency-weighted empirical table is built (weight `0.5^(age/half_life)`). A conservative tail atom (worst loss deepened by `tail_pad`, mass `1/(n+1)`) is added, and `σ_p² = 0.25/(n+1)`. A Student-t fit is **not** implemented; the pad is the fat-tail hedge.
4. **OOD inflation.** `σ_p² ← min(0.25, σ_p² · (1 + (n_min - n)/max(1,n)) · (1 + (d/d₀)²))`, where the first factor applies when `n < n_min` and the second when the RMS standardised feature distance `d` exceeds `d₀`. Since `f_adj` falls as `σ_p²` rises, inflation pushes the gate toward `ESCALATE_HUMAN` and `ABSTAIN`.
5. **Policy artifact.** A JSON document with schema `bountystash.decision.policy/v1`: posterior, calibrator breakpoints, `σ_p²`, ordered cue rules (cues are tested before any probability label) and the tie-break order `ABSTAIN > ESCALATE_HUMAN > HEDGE > EXECUTE`. `digest = SHA-256(policy JSON)` and `id = "dm_" + digest[:16]`. Identical inputs give identical digests, an unchanged rebuild is a no-op (`unchanged: true`), and `parent_digest` links versions.

### 3.3 Shannon-Hartley delegation

- `B_i = min(R_i / max(1, Q_i), W_i / T_sla) · (1 - ρ_i)`
- `SNR = Acc · Grounding / (Halluc + Retry + ECE + 0.001)`
- `C = B · log₂(1 + SNR)`

Monotonic by construction: `B` falls with `ρ` and queue depth; `SNR` falls with hallucination, retry and ECE; `C` rises with `SNR`; `C(SNR=0)=0`. These are tested.

**Water-filling.** Maximise `Σ B_i log₂(1 + w_i s_i)` with `s_i = SNR_i/σ_i²`, `Σ c_i w_i ≤ K`, `w_i ≥ 0`. KKT gives `w_i = max(0, ν B_i/c_i - 1/s_i)`. Agents are sorted by `B_i s_i / c_i`, and the active prefix is grown until the new agent would get `w ≤ 0`, with `ν = (K + Σ c_i/s_i) / Σ B_i`. The budget is spent exactly. A brute-force random-allocation oracle in the tests never beats it.

**Guard.** `δ(m) = handoff·m + cross_talk·m(m-1)/2`. For each fan-out `m = 1..M` the planner computes `net(m) = Σ rate - δ(m)` and keeps the best `m`. Delegation is accepted only if `net > C_self` and `net ≥ γ C_req`. Otherwise the plan is `INFEASIBLE` and no allocation is returned. Local execution wins first when `C_self ≥ γ C_req`.

**Budget binding.** `subagent_delegate_plan` reads the latest Kelly verdict for the context. Only `EXECUTE` and `HEDGE` release the approved USD budget. `ABSTAIN` and `ESCALATE_HUMAN` set `K = 0`. With no verdict the call is rejected.

### 3.4 Use of the Kelly package by CVE valuation

`vulnerability.Value` sizes a security spend as a binary Kelly bet: win multiple `b = expected_loss / stake`, loss multiple 1, win probability `fix_success_probability`. It calls `kelly.BinaryCapped(p, b, 1, 0.25, 0.05)`, the closed form `p - (1-p)/b` clamped to `[0, min(f_max, (1-ε)/a)]`. Because log growth is concave, clamping equals optimising on the capped interval; a test checks this against `kelly.Optimize`.

Behaviour is identical to the previous private function for finite inputs (tested against the old formula over a grid). Intentional hardening: NaN or infinite inputs, and a non-positive loss or stake, return 0 instead of NaN. The 25% cap and the `[0,1]` clamp of the probability are unchanged.

## 4. Ledger and SQL

`Event{tenant_seq, tenant_id, context_id, kind, at, payload, prev_hash, hash}` with `hash = SHA-256(prev_hash | tenant_seq | tenant_id | context_id | kind | at | payload)`. Genesis `prev_hash` is 64 zeros. Kinds: `context.snapshot`, `model.built`, `kelly.verdict`, `delegation.plan`, `outcome.recorded`. `workflow.Verify` detects any edit. `FileStore` re-verifies every chain on startup and refuses to start on corruption. The global arrival counter is not serialised, so tenants cannot infer each other's volume.

`db/migrations/0008_decision_plane.sql` creates:
- `decision_events`: append-only. Triggers reject UPDATE, DELETE and TRUNCATE, and an insert trigger takes a per-tenant advisory lock and enforces the chain.
- `decision_contexts`: latest snapshot projection with foreign keys to `work_items(id)` and `vulnerabilities(cve_id)`.
- `decision_model_versions`: content-addressed models.
- Row-level security (forced) on all three tables, keyed on `current_setting('app.tenant_id')`.

### PostgreSQL store (`workflow.PGStore`)

`PGStore` implements `Store` over `*sql.DB` and matches the tables above column for column.

- **Tenant scoping.** Every statement filters on `tenant_id = $1`, and every transaction first runs `set_config('app.tenant_id', $1, true)`, so the forced row-level-security policies are a second barrier.
- **Atomic chain append.** One transaction takes `pg_advisory_xact_lock(hashtextextended(tenant, 0))` (the same key the chain trigger uses), reads the head `(tenant_seq, hash)`, computes the next hash, inserts the event, and updates the projections. Concurrent appends for one tenant serialise, so the chain cannot fork. The lock is released on commit or rollback.
- **Projections in the same transaction.** `context.snapshot` upserts `decision_contexts`; `model.built` inserts `decision_model_versions`. A failure in either rolls back the event.
- **Foreign keys.** An unknown `linked_work_id` or `linked_cve_id` raises SQLSTATE 23503, which the store reports as `ErrInvalid` (HTTP 422).
- **Exact bytes.** JSONB reorders keys and rewrites numbers, so the hash would not verify against `payload`. The migration therefore also stores the exact bytes in `payload_raw TEXT` with `CHECK (payload_raw::jsonb = payload)`; reads and hashes use `payload_raw`. `Event.At` is normalised to UTC, microsecond precision (the TIMESTAMPTZ resolution) before hashing. `0008` was amended in place for this; it had not been applied anywhere.
- **Timeouts.** Each operation runs under a 15 s context by default.

### Metering schema (`db/migrations/0009_decision_metering.sql`)

- `decision_tenant_quotas(tenant_id PK, tier, rps, burst, daily_units, updated_at)`: tier plus optional overrides. NULL means the tier default.
- `decision_usage_events(id, tenant_id, tier, operation, tool_name, vertical, status_code, cost_units, latency_ms, recorded_at)` with indexes on `(tenant_id, recorded_at DESC)` and `(tenant_id, operation, tool_name)`. UPDATE and DELETE are blocked by trigger, so retention needs a deliberate maintenance step.
- Forced row-level security on both tables, keyed on `app.tenant_id`.

**Verification status.** The default `go test` run exercises both stores through `pgfake`, which checks the Go code's statements and ordering, not the SQL text. The live tests (`TestPGStoreLive*` in `internal/decision/workflow`, `TestPGMeterLive*` in `internal/mcp/decision`) run only when `BOUNTYSTASH_TEST_PG_DSN` is set. Each test creates a scratch schema, applies every file in `db/migrations`, and drops the schema afterwards (helper: `internal/decision/pglive`).

Verified against a real server (Neon, PostgreSQL 18.7, direct non-pooled endpoint, `neondb_owner`):

- Migrations `0001` to `0009` apply cleanly, including the `payload_raw::jsonb = payload` CHECK, `hashtextextended`, the chain, immutability and truncate triggers, forced RLS and the foreign keys to `work_items` and `vulnerabilities`.
- Both stores pass their full contracts as the owner role and as a freshly created role that owns nothing and has only table privileges (including TRUNCATE).
- Driver behaviour with pgx: `$n::jsonb` with string parameters, `numeric` passed as a string (`bankroll_usd` reads back as `1234567.8912`), `CHAR(64)` hashes, UUID parameters, nanosecond non-UTC timestamps normalised to microsecond UTC and re-hashed identically after a round trip, and payloads that JSONB would reorder or rewrite (duplicate keys, `1.0`, `1e2`, 20-digit integers) verifying from `payload_raw`.
- Foreign keys: a missing work item or CVE returns `ErrInvalid` and rolls back the whole append, leaving the ledger unchanged.
- Row-level security: in the Neon default role `neondb_owner`, `BYPASSRLS` is set, so tests as that role prove nothing about RLS. As the restricted role, a session with another tenant's `app.tenant_id`, or none, reads zero rows from all four tenant tables and gets SQLSTATE `42501` on cross-tenant inserts. A cross-tenant UPDATE changes zero rows.
- Append-only: UPDATE, DELETE and `TRUNCATE ... CASCADE` on `decision_events` and UPDATE, DELETE and TRUNCATE on `decision_usage_events` are rejected by trigger for a role that holds those privileges. A plain `TRUNCATE decision_events` is refused earlier by PostgreSQL because the projections reference it.
- Chain trigger: a gapped `tenant_seq` and a wrong `prev_hash` are rejected; `payload` and `payload_raw` disagreeing is a check violation.
- Concurrency: 6 tenants with 4 writers each (10 appends per writer, 240 appends), spread over three pools (two sessions as owner, one as the restricted role) produced no errors, no deadlocks, contiguous `tenant_seq` and verifiable unforked chains. The metering store took 720 concurrent `Record` and `SetQuota` calls (3 tenants, 6 writers each) across three pools with exact totals.
- The `bountystash-decision-mcp` binary, run over HTTP with `-pg-dsn` as the restricted role against a dedicated schema: context create, Kelly evaluation, `/usage`, `/contexts` and `/ledger` all worked, and the data, hash chain and usage totals were still there after a restart.

Defects found by these runs and fixed: the metering migration lacked a TRUNCATE trigger on `decision_usage_events` (TRUNCATE bypasses row triggers and RLS); a payload containing `\u0000` made `::jsonb` fail with SQLSTATE `22P05`, which surfaced as an internal error instead of `ErrInvalid`.

Second run (2026-12-29): a Neon branch of the live `bountystash` project (PostgreSQL 16.16, direct endpoint, `eu-central-1`). The branch held migrations `0001` to `0007` and no `decision_*` tables; `0008` and `0009` applied cleanly in order. `TestPGStoreLive*` (4 tests) and `TestPGMeterLive*` (4 tests, with `owner` and `restricted-role` subtests) passed with `-race`. The HTTP binary then ran with `-pg-dsn` as a role created with `NOBYPASSRLS`, no ownership and table privileges only (including TRUNCATE), with `ALTER ROLE ... SET search_path = public`: context create, Kelly evaluation, `/usage`, `/contexts` and `/ledger` worked, and ledger, contexts and usage totals survived a restart. This closes the PostgreSQL 16 item below for the direct endpoint.

Not verified:

- Neon's pooled endpoint (PgBouncer transaction mode). The stores use only transaction-scoped state, so they should work there, but nothing was run against it. Use the direct endpoint.
- Neon silently drops a `search_path` startup parameter (DSN `?search_path=` has no effect), so the application must run in the schema that holds the tables: either use `public`, or give the role `ALTER ROLE ... SET search_path`. The smoke run used the second method.
- Behaviour under real load, long-running transactions, failover and Neon scale-to-zero cold starts.
- Roles other than the two described above (for example a Supabase `authenticated` role with its own grants).

## 5. MCP surface

Transport: stdio (newline-delimited JSON) and Streamable HTTP at `POST /mcp/decision` (JSON responses; `GET` and `DELETE` return 405; notifications return 202). Protocol versions `2025-06-18`, `2025-03-26`, `2024-11-05`. Batches up to 50.

Auth: `Authorization: Bearer <token>`. Tokens come from `BOUNTYSTASH_DECISION_TOKENS="tenant:token,..."` (min 16 bytes, stored as SHA-256, constant-time compared). With no tokens the HTTP server refuses to start. `Origin` is checked against `-allowed-origins`. Bodies are capped at 1 MiB. stdio takes the tenant from `-tenant`.

Admission: after authentication, every request passes the tenant's rate limiter (section 8). Denials return HTTP 429 and, for `/mcp/decision`, a JSON-RPC error with code `-32029` and `data: {reason: "rate"|"quota", retry_after_seconds}`; the `id` is the request id for a single request and `null` for a batch.

Errors: `-32700` parse, `-32600` invalid request, `-32601` unknown method, `-32602` invalid or non-finite input, unknown field, unknown tool, `-32002` resource not found. An unknown or other-tenant context in a tool call returns a normal result with `isError: true` and text `not found`, identical for both cases.

Resources: `bountystash://contexts/{id}`, `bountystash://models/{id}/latest`, `bountystash://agents/capacity` (live SNR table).

Tools (full JSON Schemas are served by `tools/list` and live in `internal/mcp/decision/tools.go`; every schema sets `additionalProperties: false`, and the server decodes strictly):

| Tool | Required | Notable fields |
|---|---|---|
| `workflow_context_sculpt` | none (create needs `product_vertical`, `bankroll_usd`) | `context_id`, `action` (`upsert`\|`snapshot`), `risk_policy`, `evidence_add[]`, `linked_work_id`, `linked_cve_id`, `expected_version` |
| `decision_model_build` | `context_id` | `prior{alpha,beta}`, `n_min`, `isotonic_min`, `ood_threshold`, `half_life`, `tail_pad`, `query_features[]`, `continuous`, `traces[]` |
| `kelly_evaluate_decision` | `context_id` | one of: `p` or `score` with `win_multiple` and `loss_multiple`; or `outcomes[{p,r}]`; or an empirical model. Optional `sigma_p2`. |
| `subagent_bandwidth_estimate` | `task_class`, `t_sla_seconds`, `agents[]` | agent: `id`, `r_tok`, `w_eff`, `rho_ctx`, `queue_depth`, `cost_per_unit`, `noise_var`, `telemetry` (falls back to live telemetry) |
| `subagent_delegate_plan` | `context_id`, `task_class`, `i_req_bits`, `t_sla_seconds`, `self`, `candidates[]` | `budget_usd` (extra cap), `gamma`, `overhead`, `max_fanout` |
| `outcome_record_feedback` | `context_id` | `score`+`label` (+`payoff`, `features`) and/or `agent_id`+`task_class`+`telemetry`; `rebuild` (default true) |

Example verdict result:

```json
{"verdict":{"decision":"HEDGE","raw_kelly":0.3,"optimal_kelly":0.1,"adjusted_kelly":0.0404,
"approved_budget_usd":40.41,"approved_token_budget":40,"expected_log_growth":0.0113,"cvar95":0.0404,
"ruin_margin":0.9096,"binding_constraint":"cvar","rationale_hash":"<64 hex>"}}
```

## 6. REST API (v1)

All routes require the bearer token. Bodies are the tool argument objects above. Statuses: 200, 401, 403 (origin), 404 (missing or other tenant), 409 (version conflict), 413, 422 (invalid input), 429 (rate limit or daily quota).

| Method and path | Backing operation |
|---|---|
| `POST /api/v1/decision/contexts` | `workflow_context_sculpt` |
| `GET /api/v1/decision/contexts?vertical=` | list the tenant's contexts (section 7) |
| `GET /api/v1/decision/contexts/{id}` | snapshot |
| `POST /api/v1/decision/models/build` | `decision_model_build` |
| `GET /api/v1/decision/models/{id}/latest` | latest model |
| `POST /api/v1/decision/kelly/evaluate` | `kelly_evaluate_decision` |
| `POST /api/v1/decision/agents/bandwidth` | `subagent_bandwidth_estimate` |
| `POST /api/v1/decision/agents/delegate-plan` | `subagent_delegate_plan` |
| `GET /api/v1/decision/agents/capacity` | live SNR table |
| `POST /api/v1/decision/outcomes` | `outcome_record_feedback` |
| `GET /api/v1/decision/ledger?context_id=&vertical=&after=&limit=` | audit events |
| `GET /api/v1/decision/ui/risk-frontier?context_id=` | console view data |
| `GET /api/v1/decision/ui/reliability-curve?context_id=` | console view data |
| `GET /api/v1/decision/ui/capacity-heatmap` | console view data |
| `GET /api/v1/decision/usage?recent=N` | tenant usage for the current UTC day (N in 0..200, default 20) |
| `POST /mcp/decision` | JSON-RPC 2.0 |

### 6.1 Mounting in the main web server

`internal/app/routes.go` mounts `/mcp/decision` and `/api/v1/decision/*` on the existing chi router, after all other routes. The decision handler owns the Origin allowlist, the 1 MiB body cap, bearer authentication, the rate limiter and quota, and metering, so none of that applies to any other route. The main router has no global middleware, and tests assert that `/healthz`, `/api/healthz`, `/examples`, `/api/examples`, the manifest, `/api/work`, `/vulnerabilities` and others return identical status and body with and without the plane.

**Fail closed.** If `BOUNTYSTASH_DECISION_TOKENS` is unset or blank nothing is mounted and the decision paths return 404. Decision settings without tokens are ignored, and a log line says so. Any invalid decision setting (short token, unknown tier, unknown store, contradictory store options) makes startup fail rather than fall back silently.

| Variable | Meaning |
|---|---|
| `BOUNTYSTASH_DECISION_TOKENS` | `tenant:token,...` (tokens at least 16 bytes). Enables the plane. |
| `BOUNTYSTASH_DECISION_ORIGINS` | Comma-separated Origin allowlist. |
| `BOUNTYSTASH_DECISION_DEFAULT_TIER` | `sandbox` (default), `desk` or `enterprise`. |
| `BOUNTYSTASH_DECISION_TIERS` | `tenant=tier,...` overrides. |
| `BOUNTYSTASH_DECISION_STORE` | `memory`, `file` or `postgres`. Empty means `file` if a data file is set, else `memory`. `postgres` reuses the `DATABASE_URL` pool and needs migrations 0008 and 0009. |
| `BOUNTYSTASH_DECISION_DATA` | JSON-lines ledger for the `file` store. |
| `BOUNTYSTASH_DECISION_USAGE_DATA` | Usage log for the `file` store; default is the data file plus `.usage`. |

The standalone binary reads the same `BOUNTYSTASH_DECISION_*` variables, plus `DECISION_PG_DSN` for its own PostgreSQL pool. A flag overrides its environment variable. `-pg-dsn` cannot be combined with `-data` or `-usage-data`. Limiter and meter state is per process, so the web server and a standalone instance do not share buckets.

The `memory` store loses data on restart and the `file` store is for a single process. Use `postgres` for a durable deployment.

## 7. Console UI contracts (`bountystash-console`, read-only reference)

The console is static HTML with a 14 KB budget, so each view should be a small progressive enhancement that fetches one JSON document. The feeds below carry everything a view needs, so the console never reconstructs state from raw ledger events. All routes are tenant scoped, authenticated, rate limited and metered as reads (cost 1). Every field added after the first release is additive; the original keys keep their names, types and status codes.

`vertical` (on the list and ledger routes) must be one of `work_queue`, `cve_terminal`, `energy_ppa`, `eval_pipeline`; anything else returns 422. An empty `vertical=` means no filter.

### Context list: `GET /api/v1/decision/contexts[?vertical=]`

Metered as `rest:contexts.list`. Sorted by `id`; `{"contexts":[]}` when the tenant has none.

```json
{"contexts":[{"id":"c1","product_vertical":"energy_ppa","bankroll_usd":10000,"version":2,"content_sha256":"<64 hex>",
  "linked_work_id":"<uuid, omitted if empty>","linked_cve_id":"<CVE id, omitted if empty>",
  "has_model":true,"model_digest":"<omitted if no model>","has_verdict":true,"latest_decision":"HEDGE (omitted if no verdict)",
  "updated_at":"2025-01-01T00:00:00Z"}]}
```

`updated_at` is the timestamp of the latest ledger event of any kind for that context. `GET /ledger?vertical=` keeps only events whose context currently has that vertical (latest snapshot), and keeps the meaning of `context_id`, `after` and `limit`.

### Risk Frontier: `GET /ui/risk-frontier?context_id=`

Built from the latest `kelly.verdict` event and the context. 404 if the context or a verdict is missing.

| Field | Meaning |
|---|---|
| `points[]` (`f`, `expected_log_growth`, `cvar`), `raw_kelly`, `adjusted_kelly`, `d_max`, `f_max`, `decision` | original contract, 41 points |
| `context_id`, `product_vertical`, `model_digest` (omitted without a model) | identity |
| `optimal_kelly`, `shrink_factor`, `expected_log_growth`, `cvar95` | gate internals |
| `approved_budget_usd`, `approved_token_budget`, `bankroll_usd`, `human_approval_usd` | budget; `bankroll_usd` is the bankroll the verdict used |
| `binding_constraint` | which cap or rule decided the result |
| `eps_ruin`, `ruin_margin`, `ruin_barrier` | `ruin_barrier = (1 - eps_ruin) / abs(r_min)`, the largest stake before the no-ruin floor; the key is omitted when no outcome loses |
| `skewness`, `excess_kurtosis`, `rationale_hash` | shrinkage inputs and audit hash |

Plot growth against `f`, mark `adjusted_kelly`, draw vertical rules at `f_max` and `ruin_barrier`, and shade where `cvar > d_max`.

### Calibration Reliability Curve: `GET /ui/reliability-curve?context_id=`

Built from the latest model. 404 if there is no model.

| Field | Meaning |
|---|---|
| `method`, `bins[]` (`lo`, `hi`, `n`, `mean_pred`, `observed`), `ece_raw`, `ece_calibrated`, `brier_raw`, `brier_calibrated`, `n`, `model_digest` | original contract |
| `context_id`, `product_vertical`, `kind` | identity; `kind` is `beta_binomial` or `empirical_weighted` |
| `sigma_p2` | epistemic variance fed to the Kelly shrinkage |
| `ood_active`, `ood_distance`, `ood_threshold`, `n_min` | OOD inflation state: active when the sample count is below `n_min` or the distance exceeds the threshold |
| `base_rate`, `posterior_mean`, `trace_count` | Beta-Binomial posterior and sample size |

### Shannon-Hartley Capacity Heatmap: `GET /ui/capacity-heatmap`

```json
{"cells":[{"agent_id":"fast","task_class":"triage","telemetry":{...},"snr":16.2,"bits_per_token":4.1,
  "tier":"t1","bandwidth_tok_per_s":80,"capacity_bits_per_s":328,"rho_ctx":0.2,"queue_depth":2,
  "allocation_effort":20,"allocation_share_bits":3000,"allocation_rate_bits_per_s":400,"allocation_cost_usd":10}],
 "latest_plan":{"context_id":"c1","task_class":"triage","at":"...","kelly_decision":"HEDGE","kelly_budget_usd":1000,
  "effective_budget_usd":1000,"mode":"DELEGATE","reason":"...","c_req_bits_per_s":50,"c_self_bits_per_s":9,"fanout":2,
  "gross_capacity_bits_per_s":900,"coordination_loss_bits_per_s":3,"net_capacity_bits_per_s":897,"total_cost_usd":10,
  "coord_guard":"ACCEPT","allocations":[{"agent_id":"fast","effort":20,"cost_usd":10,"rate_bits_per_s":400,"share_bits":3000}]}}
```

- A cell exists for every `(agent_id, task_class)` with telemetry. `snr` and `bits_per_token` come from live telemetry. Rows are sorted by agent, then class. Multiply `bits_per_token` by `B` for bits/sec.
- The channel fields (`tier`, `bandwidth_tok_per_s` = `B_i`, `capacity_bits_per_s` = `C_{i,k}` at the plan's `t_sla`, `rho_ctx`, `queue_depth`) come from the agent snapshots stored in the latest delegation plan for the same class, otherwise the latest plan that included that agent. The `allocation_*` fields come from the same rule over plan allocations. A later LOCAL plan has no allocations, so a cell keeps its last allocation. These fields are omitted while unobserved, so a telemetry-only cell is unchanged.
- `latest_plan` is the tenant's most recent plan (omitted if none). `coord_guard` is `ACCEPT` when `mode` is `DELEGATE` and `net_capacity_bits_per_s >= c_req_bits_per_s`, `LOCAL` when `mode` is `LOCAL`, otherwise `REJECT` (overhead or budget made delegation unworkable). `allocations` is `[]` when nothing was delegated.
- Plan events gained `task_class` and `agent_snapshots` (the orchestrator first, then each candidate: `agent_id`, `tier`, `r_tok`, `w_eff`, `rho_ctx`, `queue_depth`, `bandwidth_tok_per_s`, `capacity_bits_per_s`), both `omitempty`. Plans recorded earlier still replay: they appear in `latest_plan` without `task_class`, and contribute allocations to cells through the agent-level fallback but no channel metrics.

### Decision Audit Ledger: `GET /ledger`

`{events:[{tenant_seq, context_id, kind, at, payload, prev_hash, hash}]}`. Page with `after`. A client can recompute each hash to verify the chain.

Pillar mapping: `work_queue` contexts link a `linked_work_id` from `POST /draft`; `cve_terminal` contexts link a CVE and can use `/api/vulnerabilities/{id}/valuation` output as evidence; `energy_ppa` contexts supply `outcomes[]` (PPA and weather-derivative scenarios); `eval_pipeline` contexts feed `outcome_record_feedback` telemetry. The console worker's proxy allowlist still needs `/api/v1/decision/*` before these views can call the API.

## 8. Tiers, rate limiting and metering

### Tiers

| Tier | Sustained rate | Burst | Daily quota (cost units, UTC day) |
|---|---|---|---|
| `sandbox` (default) | 1 request/s | 5 | 1,000 |
| `desk` | 5 request/s | 30 | 50,000 |
| `enterprise` | 50 request/s | 200 | 1,000,000 |

A tenant's plan is resolved in this order: a row in `decision_tenant_quotas` (tier plus optional `rps`, `burst`, `daily_units` overrides), then `BOUNTYSTASH_DECISION_TIERS="tenant=tier,..."`, then `-default-tier`. Plans are cached for one minute.

### Enforcement (`Limiter`)

- **Token bucket per tenant.** Capacity is `burst`, refill is `rps`. One HTTP request takes one token. A JSON-RPC batch takes one token per item, capped at `burst`, so a large batch is limited by the daily quota rather than rejected forever.
- **Daily quota per tenant.** Each call is charged cost units, checked before the bucket so a quota denial does not burn tokens. The day resets at 00:00 UTC.
- **Costs.** `decision_model_build` 5, `subagent_delegate_plan` 3, `kelly_evaluate_decision` 2, every other tool 1, `resources/read` 1, REST reads 1, `usage` 0. Other MCP methods (`initialize`, `ping`, `tools/list`) cost 0 units but still take a bucket token. A cost-0 request is allowed after the quota is exhausted.
- **Isolation and memory.** State is one entry per tenant. A tenant at its limit never affects another. Entries are bounded (10,000 by default); idle full buckets are evicted first, then the least recently seen.
- **Restarts.** On first sight of a tenant each day the limiter reads the day's usage from the meter store, so quota survives a restart. Buckets restart full.
- **Scope.** State is per process. With several replicas the effective rate is multiplied by the replica count.

Denied requests return `429 Too Many Requests` with `Retry-After` (whole seconds), `X-RateLimit-Limit`, `X-RateLimit-Remaining` and `X-RateLimit-Reset` (Unix seconds). For a rate denial the headers describe the bucket; for a quota denial they describe the daily quota and `Reset` is the next UTC midnight. Allowed requests carry the bucket headers too. Unauthenticated requests are rejected before the limiter and create no state.

### Metering (`MeterStore`)

Every authenticated `tools/call` and `resources/read` over MCP, and every `/api/v1/decision/*` request, records a `UsageEvent` with `tenant_id`, `tier`, `operation`, `tool_name`, `vertical`, `status_code`, `cost_units`, `latency_ms`, `recorded_at`.

- `operation` is `mcp:tools/call`, `mcp:resources/read`, or `rest:<name>`. `vertical` comes from the call's `product_vertical` argument or the referenced context.
- `status_code` for MCP calls maps the JSON-RPC result to the equivalent HTTP status (invalid params 422, not found 404, success 200).
- A batch records one event per call; `latency_ms` is the whole request's duration.
- 429 responses are not stored, so a flood cannot grow the table. A metering failure is logged and never fails the request.
- Implementations: memory (capped at 100,000 events per tenant, so totals are exact only below that), JSON-lines file (`<data>.usage` or `-usage-data`), PostgreSQL.

`GET /api/v1/decision/usage` returns, for the authenticated tenant:

```json
{"tenant_id":"acme","tier":"desk","limits":{"rps":5,"burst":30,"daily_units":50000},
 "period":{"from":"...T00:00:00Z","to":"...T00:00:00Z"},
 "totals":{"calls":9,"cost_units":12},
 "by_operation":[{"operation":"mcp:tools/call","tool_name":"kelly_evaluate_decision","calls":1,"cost_units":2,"errors":1}],
 "daily_quota":{"limit":50000,"used":12,"remaining":49988,"resets_at":"...T00:00:00Z"},
 "recent":[{"tenant_id":"acme","tier":"desk","operation":"rest:usage","tool_name":"","vertical":"","status_code":200,"cost_units":0,"latency_ms":1,"recorded_at":"..."}]}
```

Billing, invoicing and token rotation are not implemented.

## 9. Rollout

1. Done: engine, tools, REST, file ledger, `0008` migration, tests.
2. Done: PostgreSQL ledger store, `0009` metering migration, rate limiting, quotas, usage endpoint, `-pg-dsn`.
3. Next: run `TestPGStoreLive` and both migrations against a real PostgreSQL server (this was not possible here).
4. Done: decision routes mounted in `internal/app/routes.go` (token auth, fail closed).
5. Done: `vulnerability.kellyFraction` uses `kelly.BinaryCapped`.
6. Next: extend the console worker allowlist; add a Student-t tail option to the model builder.
7. Shared rate-limit state across replicas, token rotation, billing.

## 10. Verification

Tests (all in `go test -race -count=1 ./...`):
- Kelly: grid-search oracle on 300 random tables, concavity check, closed-form versus solver, ruin barrier, CVaR cap equality, monotonic shrinkage (sigma, kurtosis, skew, deepening crash atom), gate decisions, zero bankroll, non-finite rejection, 100-run determinism.
- Model: posterior, PAVA monotonicity and Brier/ECE improvement, temperature fallback, OOD and small-n inflation, empirical table validity, 100-run byte-identical policy and input-order invariance.
- Bandwidth: formula, monotonicity, water-filling oracle, local/delegate/infeasible modes, noisy fan-out rejected, fan-out capped by cross-talk, budget monotonicity, 100-run determinism with shuffled candidates.
- MCP: protocol errors, batches, cross-tenant reads and writes, `tenant_id` argument spoofing, 1e999 and negative odds, zero-bankroll, escalation blocks spend, optimistic versioning, 100-run determinism of the full ledger hash, stdio, HTTP auth/origin/size, REST isolation.
- PostgreSQL stores, live (skipped unless `BOUNTYSTASH_TEST_PG_DSN` is set): contracts as owner and as a restricted role, foreign keys and rollback, round trips, RLS isolation, append-only and chain triggers, concurrent tenants across pools, `PGMeter` quotas and usage.
- PostgreSQL store (through `pgfake`): contract parity with the memory and file stores, every statement tenant-scoped, RLS emulation, rollback on SQL error and foreign-key failure, bad-input rejection, 12 concurrent writers across two tenants producing single unforked chains.
- Limiter: bucket burst and refill math with an injected clock, Retry-After rounding, batch charging, daily quota and UTC rollover, quota denial not burning tokens, tenant isolation, bounded memory, restart seeding, plan precedence, exact concurrency (20 goroutines admit exactly `burst` calls).
- Metering and HTTP: 429 headers and JSON-RPC error shape, quota 429 over MCP and REST, per-operation totals and daily remaining on `/usage`, tenant-scoped usage, 429 not stored, file persistence and quota surviving a restart, metering failure not failing a request, backwards compatibility with no limiter or meter.
- Main server (`internal/app`): decision plane disabled without tokens (404), invalid settings fail startup, 401/403/413/429 behaviour on the mounted routes, tier overrides, usage endpoint, file and PostgreSQL store selection, `LoadConfig` environment parsing, and unchanged status and body for existing routes with and without the plane.
- Standalone command: flag and environment precedence, `-pg-dsn` exclusion with `-data`/`-usage-data`, validation before any store opens, memory and file wiring (including restart persistence and corrupt-ledger refusal), PostgreSQL wiring through `pgfake`, stdio `initialize` and `tools/list` over pipes, HTTP serve and graceful shutdown.
- CVE valuation: parity with the previous Kelly formula over a grid, agreement with `kelly.Optimize`, edge cases (no edge, extreme payoffs, NaN and Inf), and a source check that no private Kelly arithmetic remains.
- Console feeds: context list (empty, sorted, vertical filter, 422, tenant isolation, model and verdict flags, metering and rate limiting), ledger `vertical` filter with `context_id`, `after` and `limit`, every added field on the three UI feeds, telemetry-only versus post-plan heatmap states, `ACCEPT`/`LOCAL`/`REJECT` guard, class-specific and agent-fallback channel metrics, replay of plan events written before `task_class` and `agent_snapshots` existed, and the same payloads through the main web server.
