# Bountystash Decision Plane: Kelly-Shannon MCP SaaS

Status: implemented on branch `feat/decision-saas-kelly-shannon`. Core packages are Go standard library only and build with `CGO_ENABLED=0`.

## 1. Reconciliation with the live repositories

This spec was written after reading `README.md`, `PLAN.md`, `AGENTS.md`, `internal/app/routes.go`, `internal/vulnerability/score.go`, `db/migrations/0001..0007`, `cmd/console-api`, and the `bountystash-console` worker (`src/contact-worker.js`).

| Topic | Live state | Consequence for this spec |
|---|---|---|
| Default branch | `master` (no `main` exists on `origin`). | The feature branch is cut from `origin/master`. |
| Migrations | `db/migrations/NNNN_*.sql`, each wrapped in `BEGIN; ... COMMIT;`. There is no top-level `migrations/`. | The new schema is `db/migrations/0008_decision_plane.sql`. |
| HTTP router | `chi` in `internal/app/routes.go`. Human routes: `/`, `POST /draft`, `/work/{id}`, `/work/{id}/history`, `/review`, `/vulnerabilities[/{id}]`. JSON: `/api/work`, `/api/work/{id}`, `/api/search`, `/api/vulnerabilities/{id}/valuation`, `/api/events/recent`, `POST /api/draft`. `/healthz` and `/api/healthz`. | Decision routes live under a new `/api/v1/decision/` prefix and `/mcp/decision`. No existing route changes. |
| IDs | `work_items.id UUID`; `vulnerabilities.cve_id TEXT` with a `CVE-YYYY-NNNN+` check. | `linked_work_id` is validated as UUID and `linked_cve_id` against the same CVE regex. The migration declares matching foreign keys. |
| Existing Kelly | `internal/vulnerability/score.go` has a private `kellyFraction` (binary, capped at 0.25, no tail/ruin handling). | Left untouched. `internal/decision/kelly` is the general engine and uses the same 0.25 default for `f_max`. Switching the CVE valuation to the new package is a follow-up. |
| Event trail | `backend_events` is append-only and keyed by work item. | `decision_events` follows the same principle but is tenant-scoped and hash-chained. |
| Console | `bountystash-console` is a static, 14 KB-budget site. Its Cloudflare worker proxies only `/api/contact`, `/api/status` and `/api/work` to `cmd/console-api`. | Console views in section 7 are contracts. Surfacing them needs the worker allowlist extended to `/api/v1/decision/*`. That repository was not modified. |
| Tenancy | The existing app has no tenant concept. | Tenancy is introduced only inside the decision plane (bearer token to tenant). |

## 2. Architecture

```
agent / console ──► /mcp/decision (JSON-RPC 2.0)  ─┐
                ──► /api/v1/decision/* (REST)      ├─► Engine ─► Ledger ─► Store (Mem | File | Postgres*)
stdio client    ──► cmd/bountystash-decision-mcp  ─┘      │
                                   ┌──────────────────────┼───────────────────────┐
                              kelly (gate)        model (calibrator)       bandwidth (Shannon-Hartley)
```

\* The PostgreSQL `Store` implementation is not written. The `Store` interface and SQL migration are ready for it.

| Package | Role |
|---|---|
| `internal/decision/kelly` | Log-growth optimiser, no-ruin and CVaR caps, shrinkage, action gate. |
| `internal/decision/model` | Beta-Binomial posterior, PAVA and temperature calibration, OOD inflation, policy compilation. |
| `internal/decision/bandwidth` | `B`, `SNR`, `C`, water-filling, coordination-overhead guard. |
| `internal/decision/workflow` | `Context`, hash-chained `Event`, `Store` (memory, JSON-lines file), `Ledger`. |
| `internal/mcp/decision` | Engine (the six tools), JSON-RPC server, stdio, HTTP, REST, bearer auth. |
| `cmd/bountystash-decision-mcp` | Standalone binary. |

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

## 4. Ledger and SQL

`Event{tenant_seq, tenant_id, context_id, kind, at, payload, prev_hash, hash}` with `hash = SHA-256(prev_hash | tenant_seq | tenant_id | context_id | kind | at | payload)`. Genesis `prev_hash` is 64 zeros. Kinds: `context.snapshot`, `model.built`, `kelly.verdict`, `delegation.plan`, `outcome.recorded`. `workflow.Verify` detects any edit. `FileStore` re-verifies every chain on startup and refuses to start on corruption. The global arrival counter is not serialised, so tenants cannot infer each other's volume.

`db/migrations/0008_decision_plane.sql` creates:
- `decision_events`: append-only. Triggers reject UPDATE, DELETE and TRUNCATE, and an insert trigger takes a per-tenant advisory lock and enforces the chain.
- `decision_contexts`: latest snapshot projection with foreign keys to `work_items(id)` and `vulnerabilities(cve_id)`.
- `decision_model_versions`: content-addressed models.
- Row-level security (forced) on all three tables, keyed on `current_setting('app.tenant_id')`.

**Not verified:** no PostgreSQL server was available in the build environment, so the migration has not been executed. Apply it to a scratch database before relying on it.

## 5. MCP surface

Transport: stdio (newline-delimited JSON) and Streamable HTTP at `POST /mcp/decision` (JSON responses; `GET` and `DELETE` return 405; notifications return 202). Protocol versions `2025-06-18`, `2025-03-26`, `2024-11-05`. Batches up to 50.

Auth: `Authorization: Bearer <token>`. Tokens come from `BOUNTYSTASH_DECISION_TOKENS="tenant:token,..."` (min 16 bytes, stored as SHA-256, constant-time compared). With no tokens the HTTP server refuses to start. `Origin` is checked against `-allowed-origins`. Bodies are capped at 1 MiB. stdio takes the tenant from `-tenant`.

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

All routes require the bearer token. Bodies are the tool argument objects above. Statuses: 200, 401, 403 (origin), 404 (missing or other tenant), 409 (version conflict), 413, 422 (invalid input).

| Method and path | Backing operation |
|---|---|
| `POST /api/v1/decision/contexts` | `workflow_context_sculpt` |
| `GET /api/v1/decision/contexts/{id}` | snapshot |
| `POST /api/v1/decision/models/build` | `decision_model_build` |
| `GET /api/v1/decision/models/{id}/latest` | latest model |
| `POST /api/v1/decision/kelly/evaluate` | `kelly_evaluate_decision` |
| `POST /api/v1/decision/agents/bandwidth` | `subagent_bandwidth_estimate` |
| `POST /api/v1/decision/agents/delegate-plan` | `subagent_delegate_plan` |
| `GET /api/v1/decision/agents/capacity` | live SNR table |
| `POST /api/v1/decision/outcomes` | `outcome_record_feedback` |
| `GET /api/v1/decision/ledger?context_id=&after=&limit=` | audit events |
| `GET /api/v1/decision/ui/risk-frontier?context_id=` | console view data |
| `GET /api/v1/decision/ui/reliability-curve?context_id=` | console view data |
| `GET /api/v1/decision/ui/capacity-heatmap` | console view data |
| `POST /mcp/decision` | JSON-RPC 2.0 |

## 7. Console UI contracts (`bountystash-console`, read-only reference)

The console is static HTML with a 14 KB budget, so each view should be a small progressive enhancement that fetches one JSON document.

| View | Endpoint | Shape |
|---|---|---|
| Risk Frontier | `ui/risk-frontier` | `{points:[{f, expected_log_growth, cvar}], raw_kelly, adjusted_kelly, d_max, f_max, decision}`. Plot growth against `f`, mark `adjusted_kelly`, shade `cvar > d_max`. 41 points. |
| Calibration Reliability Curve | `ui/reliability-curve` | `{method, bins:[{lo,hi,n,mean_pred,observed}], ece_raw, ece_calibrated, brier_raw, brier_calibrated, n, model_digest}`. Plot `mean_pred` against `observed` with the diagonal. |
| Shannon-Hartley Capacity Heatmap | `ui/capacity-heatmap` | `{cells:[{agent_id, task_class, snr, bits_per_token, telemetry}]}`. Rows are agents, columns are task classes, colour is `bits_per_token = log2(1+SNR)`. Multiply by `B_i` client-side for bits/sec. |
| Decision Audit Ledger | `ledger` | `{events:[{tenant_seq, context_id, kind, at, payload, prev_hash, hash}]}`. Page with `after`. A client can recompute each hash to verify the chain. |

Required console change (out of scope here): add the `/api/v1/decision/` prefix to the worker's proxy allowlist and forward the bearer token. Pillar mapping: `work_queue` contexts link a `linked_work_id` from `POST /draft`; `cve_terminal` contexts link a CVE and can use `/api/vulnerabilities/{id}/valuation` output as evidence; `energy_ppa` contexts supply `outcomes[]` (PPA and weather-derivative scenarios); `eval_pipeline` contexts feed `outcome_record_feedback` telemetry.

## 8. Packaging

| Tier | Contents | Limits (proposed, not enforced in code) |
|---|---|---|
| Developer | stdio and HTTP MCP, in-memory or file ledger, 1 tenant | 10k events |
| Team | PostgreSQL ledger, 5 tenants, console views | 1M events, 60 req/min per token |
| Enterprise | Row-level security, dedicated database, token rotation, export of ledger with chain proof | custom |

Rate limiting, billing and token rotation are not implemented.

## 9. Rollout

1. This branch: engine, tools, REST, file ledger, migration, tests.
2. PostgreSQL `Store` (pgx, with `SET LOCAL app.tenant_id`) and migration test against a real server.
3. Mount `/api/v1/decision` in `internal/app/routes.go` behind the same token auth, and extend the console worker allowlist.
4. Replace `vulnerability.kellyFraction` with `kelly.Evaluate` and add a Student-t tail option to the model builder.
5. Rate limits, token rotation, tier enforcement.

## 10. Verification

Tests (all in `go test -race -count=1 ./...`):
- Kelly: grid-search oracle on 300 random tables, concavity check, closed-form versus solver, ruin barrier, CVaR cap equality, monotonic shrinkage (sigma, kurtosis, skew, deepening crash atom), gate decisions, zero bankroll, non-finite rejection, 100-run determinism.
- Model: posterior, PAVA monotonicity and Brier/ECE improvement, temperature fallback, OOD and small-n inflation, empirical table validity, 100-run byte-identical policy and input-order invariance.
- Bandwidth: formula, monotonicity, water-filling oracle, local/delegate/infeasible modes, noisy fan-out rejected, fan-out capped by cross-talk, budget monotonicity, 100-run determinism with shuffled candidates.
- MCP: protocol errors, batches, cross-tenant reads and writes, `tenant_id` argument spoofing, 1e999 and negative odds, zero-bankroll, escalation blocks spend, optimistic versioning, 100-run determinism of the full ledger hash, stdio, HTTP auth/origin/size, REST isolation.
