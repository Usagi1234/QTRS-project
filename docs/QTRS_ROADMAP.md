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
**Authorized scope (Owner authorization relayed 2026-12-08, task QTRS-P4-001/r1):** Binance **USDⓈ-M
BTCUSDT PERPETUAL only** — no SOLUSDT, no second asset, no multi-asset infrastructure. Public production
market data only; the Demo environment is an execution plane and is never a source of price history.
Collected: 1m trade OHLCV and 1m mark-price candles over 90 days, funding from **actual exchange events**
(no fixed 8 h assumption), and 5m open interest only as far back as the venue actually serves it
(**measured: 25 days accepted, 30 days refused with HTTP 400 code −1130**). Derived timeframes
5m/15m/1h/4h, UTC-aligned, from finalized complete windows only. Design and contract:
`docs/PHASE4_MARKET_DATA_DESIGN.md`.

**Exit gate:** idempotent import, explained gaps, replay fixtures match, restart gap-fill works; no
open-candle prediction inputs; exact decimal prices/quantities; mark candles never treated as traded
volume; Neon migration and data writes performed only under their own separate Owner approvals.

**Status 2026-12-08:** the **REST foundation subset is explicitly Owner-accepted** (the reviewed
CONDITIONAL_PASS subset only). **Phase 4 as a whole is NOT accepted and NOT closed.** Migration
`0004_market_data.sql` (reviewed r2 text) is **applied to the Neon direct endpoint, schema only**, with
**zero market data rows written**. 15m/1h remain target research cadences and are produced as derived
timeframes.

**Owner decisions recorded with that acceptance:**
- **Archive ingest (`data.binance.vision`): PAUSED.** Not implemented, not cancelled — `docs/DEFERRED_FINDINGS.md` P4-DEF-001.
- **Closed-candle WebSocket: DEFERRED but MANDATORY before Automated Demo Trading.** Not optional and
  not deleted from the plan — P4-DEF-002.
- Data writes remain unauthorized: the collector stays off, `writes_enabled` is false and the write
  guard still refuses Neon.

**PROPOSED (pending Owner decision — nothing here is approved) — acceptance criteria to close Phase 4:**
1. WebSocket closed-candle ingest implemented and proven, as the stated pre-condition for Automated
   Demo Trading.
2. A bounded, Owner-approved first backfill actually written and measured, replacing the arithmetic
   storage band with measurement — the one-day plan in `docs/PHASE4_BACKFILL_1DAY_PLAN.md` is a
   **proposal only**.
3. Gap, dedupe and resume integrity demonstrated against stored data rather than fixtures.
4. Final independent review PASS on the whole phase, not only the REST subset.
These are **proposed criteria for the Owner to accept, amend or reject**; no later phase is authorized,
scheduled or activated by recording them.

*Superseded plan (retained for history):* "Historical + REST + closed-candle WebSocket for BTCUSDT
15m/1h" — **superseded** by the Futures scope above. Spot BTCUSDT remains the asset registry's only
enabled symbol and `configs/research.yaml` still declares the Spot research asset; the Futures identity
lives in the isolated `configs/market_futures.yaml` and does not alter either file. The WebSocket part of
the original plan is **not yet implemented** (bounded public REST only so far).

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
- BTC/USDT Spot — **conflict flagged, not resolved (2026-12-08):** Phase 4 is now authorized for
  BTCUSDT **USDⓈ-M PERPETUAL** public market data, while Phases 6 and 11 and this bound still say Spot.
  Changing a fixed research bound is an Owner decision, so this line is left as written and the
  divergence is recorded for the Owner to settle before Phase 5/6 work begins.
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
2. `docs/PHASE4_MARKET_DATA_PROPOSAL.md` proposed starting Phase 4 without Phase 3 acceptance and widening it
   to two symbols on Neon/cloud. The Owner has since decided **in part** (2026-12-08): Phase 4 may start
   while Phase 3 stays paused, and the asset scope is **BTCUSDT only** — the two-symbol/SOLUSDT widening
   was **not approved** and remains out of scope. Treat the proposal as **partially superseded** by the
   Phase 4 section above and by `docs/PHASE4_MARKET_DATA_DESIGN.md`; anything in it beyond that scope
   (migration, data writes, AI consumption, Discord control) is still unapproved.
3. Later-phase ideas appearing in Phase 4 documents are **proposals only** and do not authorize themselves.

## After the Phase 4 REST-subset acceptance (2026-12-08)
1. **Accepted:** the reviewed REST foundation subset only. **Phase 4 stays open**; Phase 3 stays
   **NOT_READY / PAUSED** and **M2 remains incomplete** — neither is changed by this acceptance.
2. **Approved and done:** the `0004` schema migration on the Neon direct endpoint, **DDL only**. The
   approval stopped there by design: **no market data write is authorized**.
3. **Still unapproved:** enabling the write pipeline, any backfill (including the proposed one-day
   slice), the WebSocket implementation, archive ingest, and anything touching orders, cancels,
   leverage, margin, live or paper trading. `canTrade = false` remains unresolved and undiagnosed.

## After the Accelerated Demo MVP development approval (2026-12-11)
1. The **MVP-first proposal is now DEVELOPMENT-APPROVED** (QTRS-DEMO-MVP-001). The approval covers
   writing and testing the code in `docs/DEMO_MVP.md`. It is **not** an acceptance and authorizes
   **no** real Demo order, paid model call, database write or live trading.
2. **Phase 4 stays open. Phase 3 stays NOT_READY / PAUSED. M2 remains incomplete.** Nothing in the
   Demo MVP changes any of those, and no phase pass is claimed.
3. **`canTrade = false` is RESOLVED, root cause PROVEN** (2026-12-11, read-only diagnosis):
   `/fapi/v3/account` does not send the capability booleans at all and an absent boolean decodes to
   false, while `/fapi/v2/account` on the same host with the same credentials reports
   `canTrade=true`. The Demo account **is** trade-capable. No Owner action and no venue-side change
   is required; the fix is in code. Evidence:
   `artifacts/QTRS-DEMO-MVP-001/r1/demo_diagnosis.json`.
4. **Deferred, not passed:** the full 90-day backtest, machine learning, the dashboard, native
   Windows execution and the cloud backend. The MVP uses a bounded recent warmup; there is **no**
   90-day data requirement for it.
5. **Still unapproved:** every real Demo order, test order, cancellation or protection placement;
   any permission, leverage, margin or position-mode change; any Neon migration or Neon write; the
   real backfill; paid AI or provider purchases; live trading; resuming Phase 3; schedule, workflow
   or agent changes. The shipped order venue refuses by construction.
6. Activation requires the Owner to decide the numeric risk, budget and session values and the
   recording target: see `artifacts/QTRS-DEMO-MVP-001/r1/ACTIVATION_PROPOSAL.md`. The example
   configuration ships safe (`trading_enabled: false`, `ai.providers_enabled: false`) and every
   number in it is a placeholder, not an approved parameter.
7. **2026-12-12:** the r2 final review is **FAIL**. The r3 correction (deployable `serve`, disabled by
   default) is delivered for review under `artifacts/QTRS-DEMO-MVP-001/r3/`. It approves no real
   Demo order, Neon write or deployment.
8. **2026-12-12:** the r3 independent code review is **FAIL** (R3-01 to R3-06) and activation is
   **NOT_READY**. The r4 correction is delivered for review under `artifacts/QTRS-DEMO-MVP-001/r4/`.
   It approves no real Demo order, Neon write or deployment.
9. **2026-12-12:** the r4 independent code review is **FAIL** (R4-01, R4-02) and activation is
   **NOT_READY**. The r5 correction is delivered for review under `artifacts/QTRS-DEMO-MVP-001/r5/`.
   It approves no real Demo order, Neon write or deployment.
10. **2026-12-12:** the r5 independent code review is **FAIL** (R5-01) and activation is
   **NOT_READY**. The r6 correction is delivered for review under `artifacts/QTRS-DEMO-MVP-001/r6/`.
   It approves no real Demo order, Neon write or deployment.
