# QTRS Roadmap

> Research-first | Virtual capital only | Live trading disabled  
> Single source of truth for phase order — read with the rest of `docs/`  
> Restored to Owner-approved Phase 0–12 sequence (QTRS-P0-CLOSURE-FINAL, 2026-11-30)

## Milestone status

| Milestone | Phases | Status |
|---|---|---|
| M0 | 0 Planning, docs, schema validation | **DONE** (QTRS-P0-CLOSE) |
| M1 | 1 Foundation (Go / PostgreSQL / Docker) | **DONE** / **OWNER_APPROVED** / **CLOSED** (QTRS-P1-001-CLOSE; accepted implementation QTRS-P1-001/r1) |
| M2 | 2–3 News ingest + OpenBot/Discord | Phase 2 **DONE** / **OWNER_APPROVED** / **CLOSED** (QTRS-P2-001/r3); Phase 3 **NOT_READY** / **PAUSED** (Owner-authorized pause 2026-12-07; historically recorded as NOT_STARTED / NOT_AUTHORIZED before Phase 3 work was authorized). **M2 remains incomplete**: Phase 3 is neither accepted nor closed |
| M3 | 4–5 Market data + features/labels | Not started |
| M4 | 6–9 Backtest, ML, news features, validation | Not started |
| M5 | 10–11 Dashboard + paper trading | Not started |
| Later | 12 Optional live trading | Out of scope until separate explicit Owner approval |

Note: Earlier bootstrap scaffolding (Go/Python/Compose/migration) exists on disk and was reused by Phase 1/2 work. Phase 0 Master Planning remains closed under QTRS-P0-CLOSE. Phase 2 is closed under QTRS-P2-001/r3 (Owner APR-004). Phase 3+ still requires separate Owner authorization; closing Phase 2 does not complete milestone M2.

Status claims for day-to-day progress belong in `DEVELOPMENT_PROGRESS.md`.

## Phase 0 — Project Planning, Documentation, and Schema Validation
Deliver master docs listed in README, including OpenBot PoC intel-contract hardening.

Phase 0 documentation must define (not implement):
- Versioned intel schema `openbot_intel_report.v1` with required `schema_version` and `event_id`
- Raw vs normalized storage, deterministic dedupe/revisions
- Feature eligibility and `feature_available_at` rules
- Separation of intel features from future price labels
- Token-efficient agent output requirements
- Machine-readable JSON Schema at `schemas/news-report.v1.schema.json` (documentation artifact; not runtime code)
- Archived original PoC fixture + normalized valid example under `fixtures/news/`
- Proposed ingest API only — no backend implementation in Phase 0

**Exit gate:** docs complete and consistent, Reviewer verified on disk, Chief Analyst readiness report, Project Owner approval before Phase 1.

## Phase 1 — Go Backend, PostgreSQL, and Docker Foundation
Establish the modular monolith foundation: Go service layout, PostgreSQL connectivity, Docker Compose baseline, configuration/secrets via environment variables, migrations scaffolding, health/doctor commands, and reuse/inventory of existing bootstrap without treating bootstrap as Phase 0/1 closure.

**Exit gate:** reproducible local bring-up of foundation services, migration path documented, no live trading, secrets not committed, independent phase review PASS.

**Status (QTRS-P1-001-CLOSE):** Phase 1 **DONE** / **OWNER_APPROVED** / **CLOSED**. Accepted implementation: QTRS-P1-001/r1. Independent Reviewer **PASS**. Deferred LOW debt: RV-P1-001..004 in `docs/DEFERRED_FINDINGS.md`.

**Not in Phase 1:** market-data collectors, news ingest runtime, OpenBot/Discord delivery, ML, dashboard, paper/live trading.

## Phase 2 — News Intelligence and Authenticated Ingestion API
Implement authenticated news / OpenBot intel ingestion against the Phase 0 contract:

- Authenticated ingest and Reviewer-only authority
- Canonical JSON Schema validation (`schemas/news-report.v1.schema.json`)
- Raw report preservation (append-only)
- Normalization to `openbot_intel_report.v1` items
- Trusted backend timestamps (`received_at`, `revision_available_at`, `feature_available_at`)
- Deterministic identifier verification (`v1:sha256:…`)
- Persistent deduplication and revision tracking
- Feature eligibility validation and point-in-time integrity (`revision_available_at <= as_of`)
- Quarantine of invalid raw reports
- Address deferred schema notes N1/N2/L2 as documented in `docs/DEFERRED_FINDINGS.md` (or earlier if blocking)

**Exit gate:** authenticated ingest fixtures pass; raw/normalized lineage preserved; schema + eligibility gates enforced at runtime; no fabricated timestamps; independent phase review PASS.

**Status (QTRS-P2-001/r3 / APR-004):** Phase 2 **DONE** / **OWNER_APPROVED** / **CLOSED**. Accepted implementation: QTRS-P2-001/r3 (HEAD `b1d57c85…` + current implementation manifest `8a14ea35…a1d7`). Final Reviewer **PASS**; Chief Analyst **READY_FOR_OWNER**; Owner acceptance 2026-12-01T07:32:21.843Z. Deferred debt: RV-P2-005 / RV-P2-006 (and inherited Phase 0/1 debt) in `docs/DEFERRED_FINDINGS.md`. Phase 3 must not start.

## Phase 3 — OpenBot and Discord Integration
Operationalize agent delivery and notifications:

- OpenBot workflow integration (without unauthorized prompt/system-instruction edits unless separately approved)
- Discord webhook delivery via Postgres outbox
- Delivery failure handling, retry, and idempotency
- Prospective news collection start (trusted capture times from Phase 2)
- Owner-approved scheduling only (OpenBot routines / Owner-visible schedules — not hidden provider cron)

**Exit gate (UNCHANGED):** durable outbox delivery, redaction rules enforced, prospective collection running under approved schedule, independent phase review PASS.

**Present status (2026-12-07, Owner-authorized pause): Phase 3 is NOT_READY / PAUSED — not accepted, not closed.**
Source, applied workflow revision 66, the side-by-side CLI and all prior evidence are preserved; Schedule **OFF** and
the producer session **disarmed**. Partially satisfied, with the evidence classes kept distinct: durable outbox delivery
and redaction rest on **Developer-attested receipts, structurally corroborated by the transport contract** (the
transport always appends `wait=true` and records `sent`/`http-ok` only on a non-empty `message_id` **and** an exact
expected-channel match, so the attested row state is not producible by a bodiless 204 or a mismatched channel) — but
they were **not independently queried**: no DB access was authorized and no raw request/response transcript was
retained. Retry/idempotency is **fully executed evidence** (tests ran against a real persisted row). **Not satisfied:**
real news ingested end to end — the Chief join, the C3 production drain, `deliver --replay` ingest and
`review-revision` have **never** been proven in a live run. Details: `docs/DEVELOPMENT_PROGRESS.md`. Any resumption
requires separate Owner authorization.

## Phase 4 — Historical and Real-time Market Data Collection
Historical + REST + closed-candle WebSocket for BTCUSDT 15m/1h.  
**Exit gate:** idempotent import, explained gaps, replay fixtures match, restart gap-fill works; no open-candle prediction inputs.

## Phase 5 — Technical Indicators and Feature Engineering
Indicators and labels with leakage controls; overlapping-horizon purge/embargo.  
When intel features are wired (Phase 8), consume only `feature_ready` items with `feature_available_at <= as_of` per `DATA_CONTRACT.md`.  
**Exit gate:** reproducible features, no post-warm-up NaNs, future edits do not change past features.

## Phase 6 — Backtesting Engine
Time-ordered Spot long/flat engine with fees/slippage and baselines.  
**Exit gate:** ledger reconcile, known fixtures pass, no clairvoyant fills.

## Phase 7 — Machine Learning
Start simple (e.g. logistic regression), then stronger models as justified; time splits only.  
**Exit gate:** deterministic inference, traceable artifacts, baseline comparison.

## Phase 8 — News Feature Integration
Join verified intel features into research pipelines under leakage-safe availability rules; enforce PIT revision selection.  
**Exit gate:** intel features only when eligible; no label contamination; sample-size / capture-time limitations documented in results.

## Phase 9 — Statistical Validation
Metrics and gates in `VALIDATION_CRITERIA.md`. Accept NO-GO; do not weaken gates for real money.

## Phase 10 — Research Dashboard
Next.js health/prediction/experiment views and GO/NO-GO presentation surfaces.

## Phase 11 — Paper Trading
1,000 THB virtual capital; planned calendar duration (at least 90 days in current plan); freeze model versions per evaluation window.

## Phase 12 — Optional Live Trading
Separate program only after **new explicit Owner approval**, legal/account checks, and hard safety controls. Live trading remains disabled until then.

## Fixed research bounds
- BTC/USDT Spot
- Signal cadence 15m; primary horizon 1h; additional research horizons 15m and 4h
- Virtual capital 1,000 THB
- Live trading disabled until Phase 12 + separate approval
- 80–90% selected accuracy is a hypothesis to test, not an assumed outcome

## After Phase 0 approval (historical)
1. Start Phase 1 foundation only (Go / PostgreSQL / Docker) — inventory and reuse bootstrap where valid — **completed under QTRS-P1-001/r1; closed under QTRS-P1-001-CLOSE**
2. Do not start Phase 2+ without the corresponding Owner phase approval
3. Do not prioritize UI or complex models before foundation and data integrity are stable

## After Phase 1 closeout (QTRS-P1-001-CLOSE)
1. Phase 2 required separate Owner authorization — **completed** under QTRS-P2-001/r3 (APR-004)
2. Treat RV-P1-001..004 recommendations as deferred debt only — not authorization to remediate
3. Strengthen test database isolation (RV-P1-002) before valuable/production-like datasets — addressed for the disposable APR-003 target under r3; inherited deferred debt remains as recorded

## After Phase 2 closeout (QTRS-P2-001/r3 / APR-004)
1. Phase 3 required separate Owner authorization — it was subsequently authorized, worked on, and is now
   **NOT_READY / PAUSED** as of 2026-12-07 (neither accepted nor closed)
2. Treat RV-P2-005 / RV-P2-006 (and inherited deferred findings) as deferred debt only — not authorization to remediate
3. Disposable test-instance lifecycle/cleanup and any git commit/push require separate Owner decisions
4. Do not treat M2 as complete while Phase 3 is unaccepted

## After the Phase 3 pause (2026-12-07)
1. Phase 3 stays **NOT_READY / PAUSED**; resuming it needs separate Owner authorization
2. A **proposal** exists to allow Phase 4 to start without Phase 3 acceptance, and to widen Phase 4 to two symbols
   on Neon/cloud: `docs/PHASE4_MARKET_DATA_PROPOSAL.md`, status **PROPOSED / IMPLEMENTATION_NOT_AUTHORIZED**.
   **Nothing in that proposal is approved**: this roadmap's dependency order, asset scope (BTCUSDT the only **enabled** symbol; a disabled ETHUSDT entry pre-exists, no SOLUSDT entry),
   architecture and provider choices stand unchanged until the Owner decides.
