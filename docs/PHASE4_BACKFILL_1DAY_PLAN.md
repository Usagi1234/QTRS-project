# Phase 4 — ONE-DAY bounded backfill (PROPOSAL, nothing executed)

Status: **PROPOSAL. NOT APPROVED, NOT EXECUTED.** No market data has been downloaded for it and none
has been written to any database. **Revision 4**, corrected after the FINAL bounded-runner review
(round 2/2) returned FAIL: the ten original properties passed but seven additional ones failed and the
delivered CLI was still the pre-correction binary. All seventeen independent properties now pass, and
the lifecycle is exercised through the **actual compiled CLI**. This revision states only what those
tests prove.

What changed in revision 2, in one line each:

- The row count is **4,410**, not 3,996: with persisted aggregates the collector also derives **414**
  open-interest aggregate rows (NMD-03).
- **10** `market_series` identity rows, not "up to 6" (NMD-03).
- The "≈6 requests = 0.25 % of the budget" claim is **withdrawn**: requests and weight are different
  units, and kline weight depends on the requested limit (NMD-04).
- A fixed `[from, to)` window, a per-endpoint limit, real attempt/retry/weight accounting and an
  execution permit now **exist in code** and are locally tested, instead of being promised (NMD-01/02).
- The universal "every missing window becomes a gap row" promise is replaced by the behaviour that is
  actually implemented and tested, including gap-only persistence and gap resolution (NMD-07).

## 1. Row arithmetic for one complete UTC day — verified in code and by test

| Item | Rows | Derivation |
|---|---|---|
| Trade candles 1m | **1,440** | 1440 minutes |
| Mark candles 1m | **1,440** | 1440 minutes |
| Open-interest observations 5m | **≤ 288** | 1440/5, an **upper bound**, not a guarantee |
| Candle aggregates, both series | **828** | (288+96+24+6) × 2 |
| **Open-interest aggregates** | **414** | 288+96+24+6, for the one unit currently emitted |
| **Logical data rows (upper bound)** | **4,410** | sum of the above |
| Funding events | **UNKNOWN** | read from actual venue events; absence is **not** a gap |

Counted separately, never folded into the figure above: **10** `market_series` identity rows (1m + four
derived timeframes, for each of trade and mark), **up to 12 watermark rows** — one per (series, stream),
so 10 candle-series watermarks plus the funding and open-interest anchors, and the funding watermark
materializes only once an actual event is stored — **one audit row per applied batch, including each
derived-aggregate batch, so it is not one audit row per HTTP request**, gap rows, and
correction/revision rows. Replay adds its own audit row by design. A configured subset of streams or
timeframes reduces all of these numbers, and the planner recomputes them rather than assuming the full
case.

`qtrs-market bounded-backfill -mode plan` prints exactly these numbers for the requested window, with no
network and no database access, and a test asserts 1,440/1,440/288/828/414/4,410/10.

## 2. The execution contract that now exists in code

| Concern | Implementation |
|---|---|
| Fixed day | `-from`/`-to` are **required**; there is no rolling "now − days" default. The window must be UTC, aligned to the coarsest aggregated timeframe, fully elapsed past the finality margin, and at most one complete UTC day. |
| No escape | Every incoming record, derived bar, gap and checkpoint is checked against the window; a venue row outside it is **discarded, not stored**, and a watermark may not pass the window end. |
| Per-endpoint limits | Kline limit and **open-interest limit are separate**; forwarding a 1000-row kline limit to open interest is refused locally (its recorded maximum is 500). |
| Stream selection | Taken from the configuration and, for a permitted Neon run, additionally from the permit's stream list. |
| Budgets | Logical calls, HTTP attempts, retries, reserved weight, wall clock, connect/statement timeouts, data rows, revision rows, metadata rows, queries, max batch rows and an estimated relation-growth ceiling. **A zero ceiling is invalid in bounded mode** — it can no longer mean "unlimited". |
| Stop behaviour | Every ceiling is checked **before** the work; crossing one stops the run with the ceiling named. |
| Replay | An explicit `-mode replay` re-reads the same completed interval once: rows are written idempotently, the audit row is added, and the watermark **does not move in either direction**. A replay reaching past the watermark is refused. |
| Execute → replay | ONE approval covers one execute and **one** approved replay, sharing the same run, window, journal and **cumulative allowance**. A repeat execute is refused (`ErrRunAlreadyCompleted`); a second replay is refused (`ErrReplayAlreadyDone`). Choosing a different run id or directory to get a fresh budget is not a supported path. |
| Statements | Every SQL statement is charged **before it is issued** and refused when the query allowance is spent, including the authorization proof, the lock-ownership check, BEGIN and COMMIT. Cleanup (ROLLBACK, advisory unlock) is **never refused**, is still recorded, and any resulting overspend is reported as `query_overspend`. |
| Durability | A journal write, fsync or close failure is **latched**: the run cannot report `COMPLETED`, `journal_durability_failed` is set, and `journal_in_flight` says whether durable reservations remain. Recovery is a **manual decision**; nothing is auto-resumed and no journal or partial data is deleted. |
| Continuation | A **durable journal** is the authority. Its path is derived from the run identity, so a restart finds it without being told; a nil `-prior-usage` can no longer look like a fresh run. Usage is persisted **before** the work it pays for, with fsync and atomic replace; corrupt, foreign, stale or negative records are refused; cumulative **elapsed time** is restored, so a restart gets no fresh wall-clock allowance; a record left with work in flight is **crash-suspect and fails closed** — resuming after a crash is explicitly **not** supported; and a cleanly closed run **cannot execute again**. `-usage-out` is an optional, non-authoritative copy. |
| Authorization binding | The run field of every batch id must equal the permitted run **exactly** (structured delimiter, not a prefix). `ReplayAllowed`, `PersistAggregates`, the permitted stream set and the exact budget fingerprint are all consulted, and **every row, event, observation, aggregate, gap and gap-resolution payload** is validated against the approved window inside the write path, not just the batch header. |
| Ceilings | Reservations hold capacity **in flight**, so two overlapping reservations cannot spend the same allowance; the **actual** effect is re-checked inside the transaction **before commit** (an unbudgeted correction rolls the batch back); statements are counted as **issued**, including BEGIN/COMMIT, preflight and cleanup; a rollback refunds nothing it spent. |
| Target and session | Static permit/config/window/target checks and TLS validation happen **before dialing**: direct Neon only (no pooler), certificate verification on with the hostname pinned to the approved host, no TLS fallback, exact (case-sensitive) database and role. Connect, statement and whole-run deadlines are in force **before the first operation**, including the authorization proof and the lock acquisition. Every write runs on the **same proven connection**, which re-verifies that it still holds the exclusive run lock. The migration proof checks the applied checksum **and** the live schema shape, not ten table names. |
| Authorization | A configuration cannot authorize a Neon write. Only an Owner **execution permit** can, and it must match the configuration SHA-256, the window, the target fingerprint, the applied migration checksum and a manual invocation. |

## 3. Weight and traffic — sourced, not inferred

Recorded endpoint table (also printed by the CLI):

| Endpoint | Max limit | Weight | Verified this round? |
|---|---|---|---|
| `/fapi/v1/exchangeInfo` | — | 1 | no |
| `/fapi/v1/klines` | 1500 | tiered: ≤100→1, ≤500→2, ≤1000→5, ≤1500→10 | no |
| `/fapi/v1/markPriceKlines` | 1500 | same tiers | no |
| `/fapi/v1/fundingRate` | 1000 | 1 | no |
| `/futures/data/openInterestHist` | **500** | 1 | no |

**Every row is marked unverified**, because no live documentation fetch was performed in this round.
The runner therefore pre-charges each call at its endpoint's **highest** tier, so an underestimate
cannot create invisible headroom. A limit above the recorded maximum is rejected before any request.

For one day at `batch_limit` 1000, as computed by `bounded-backfill -mode plan` (not hand-written):
trade **2** calls, mark **2** calls, open interest **1** call at limit 500 (288 observations fit in one
chunk), funding **1** call — **6 nominal first-pass logical requests**, which the recorded
**unverified** table would pre-charge at **42** weight (5+5 per kline tier at limit 1000 → 10+10 per
series, +1 open interest, +1 funding, at worst-case tiers). Earlier revisions said 3 open-interest calls
and 8 requests / 44 weight; both were wrong.

Neither number is a measured venue cost or a headroom guarantee: the table is **unverified**, so it is a
model that is deliberately pessimistic, and **retries, preflights and replay traffic are additional and
counted separately**. Weight is charged at **every HTTP attempt**, not once per logical call, so a retry
cannot ride for free; a retry is refused outright when the remaining weight cannot pay for it. The
venue's `X-MBX-USED-WEIGHT-*` header is **IP-cumulative**, so it is recorded as an observation and never
subtracted into a per-run figure; a wildly inconsistent header aborts the run as an accounting mismatch.

Rate handling: a `Retry-After` hint is honoured **in full** and is never shortened by the local backoff
cap; if the hint does not fit the remaining wall-clock deadline the run **stops** instead of retrying
early. 403 and 418 remain terminal with no bypass.

## 4. Gap, dedupe and recovery behaviour — as implemented and tested

- Gap resolution is **scoped**: a repair may only resolve gaps of its own stream, series kind and
  timeframe, and only when the supporting stored row actually exists. A trade/1m arrival therefore
  cannot resolve an open-interest/5m gap, successful open-interest ingest resolves its own gaps, and
  resolution happens **inside the repairing transaction**, under its budget, with errors surfaced.
- Missing 1m windows inside a served interval are enumerated and written as `missing_source_bars`.
- A window the venue **refuses** is written once as `venue_history_unavailable` and is **not** also
  counted as an ordinary missing bar.
- A stream that returns nothing at all produces a **gap-only batch** with its own audit row when writes
  are authorized, and a **structured unavailability error** otherwise. It is never a silent empty-batch
  drop.
- Open-interest expected windows are enumerated because the endpoint has a fixed period. **Funding has
  no expected count**: its absence is reported as "no settlement in this window", never as a gap.
- When a later run supplies a window that was previously a gap, the gap row is **marked resolved** with
  the run that filled it. Gap rows are never deleted, so the history stays.
- Dedupe: re-ingesting the same interval yields **0 new data rows, all duplicates**, and no watermark
  regression. The extra audit row is correct provenance, not a duplicate-data failure.
- Recovery: resume continues from the persisted checkpoint inside the window. **No fault injection and
  no deletion on any production target.**

## 5. Measurement plan

Before and after, per `market_*` table: `pg_table_size`, `pg_indexes_size`, `pg_total_relation_size`,
row counts and revision counts. Plus duration, logical calls, HTTP attempts, retries, pre-charged
weight, observed weight headers, insert latency and query counts. WAL volume **only if the target
exposes it**, provider compute **only if the provider actually reports it**; otherwise both are
recorded as `NOT_MEASURABLE` rather than estimated.

The relation-growth ceiling is an **estimate**, pre-charged per row, and is documented as such: hard
stops come from the row, batch, call, attempt, weight and wall-clock ceilings. The 90-day
**100–197 MiB** figure remains arithmetic with WAL excluded and is **not** a measurement or a cost.

## 6. What the Owner's final card must fix

1. **Target** — the exact fingerprint `host:port/database/role` (no DSN in the card; the DSN stays in
   the secure file).
2. **Day** — one complete UTC day as `-from`/`-to`.
3. **Config SHA-256** — the hash of the configuration file that must be in force, parsed and hashed
   from **one** read of the same bytes. The shipped example
   `configs/market_backfill_1day.example.yaml` has `writes_enabled: false`, so its hash is **NOT** the
   hash the final card will carry: a write-enabled file is a different file. The card must bind the
   **actual enabled bytes**, after they have been reviewed.
4. **Budgets** — the ceiling set in §2, with concrete **feasible** numbers. Revision 3 proposed
   `max_batch_rows` 1,500 and `metadata_rows` 2,000, which could not fit a native 1,440-row batch;
   the planner now reports `max_planned_batch_rows` so this is checkable. Proposed starting values,
   which the CLI also uses as its defaults:

   | Ceiling | Value | Why it fits |
   |---|---|---|
   | `max_batch_rows` | **3,200** | the largest single reservation is `kline_limit + 3` = **1,003** at limit 1000, so this has ample headroom |
   | `data_rows` | 6,000 | 4,410 logical upper bound + headroom |
   | `revision_rows` | 500 | none expected on a first load |
   | `metadata_rows` | 6,000 | identities, watermarks, audit rows, gaps and gap resolutions |
   | `queries` | 60,000 | statements are now charged individually, roughly four per row plus overhead |
   | `logical_calls` / `http_attempts` / `retries` | 64 / 128 / 16 | 6 nominal calls plus retries, replay and preflight |
   | `reserved_weight` | 600 | 42 nominal model weight, with room for retries |
   | `wall_clock` / `connect` / `statement` | 15 min / 15 s / 30 s | the statement bound is enforced **client-side** per statement |
   | `relation_growth_bytes` | 64 MiB | an **estimate**, not a hard limit |

   These remain proposals the Owner may change **before** approval.
5. **Streams** and whether **persisted aggregates** are included (the 828 + 414 rows).
6. **Replay** — whether a bounded replay of the same day is permitted in the same approval.
7. **Manual invocation** — the permit is refused unless it states manual use; no scheduler, no
   automatic follow-on, no 90-day continuation.
8. **Journal directory** — an owner-only path for the durable run journal. Execute and replay refuse to
   start without it.

The permit is an **unsigned invocation manifest**: its `approval_id` and `manual_invocation` fields are
assertions, not cryptographic proof of an Owner decision. The authorization source remains the manual
Owner approval receipt binding the exact reviewed bytes, day, target and limits.

Explicitly **not** included and **not** authorized by such a card: any DDL, any deletion, any fault
injection, a second day, the 90-day backfill, archive ingest, WebSocket, or any trading action.

## 7. Current status of the pieces

| Piece | State |
|---|---|
| Bounded runner, permit, budget ledger, endpoint table, gap-only and gap-resolution paths | **Implemented, locally tested** on the approved disposable target |
| Neon write | **Not performed, not authorized.** No permit exists in the repository and none was created |
| Data written anywhere by this subtask | **0 real market rows**; local tests used fixtures and cleaned up after themselves |
| Independent review of the new scope | **Round 1 returned FAIL; this is the corrected round 2, pending final targeted review** — not a Phase 4 PASS and not a data-writes-ready statement |

### Statements deliberately withdrawn in revision 3

"Caps are never reset", "all ceilings are checked before work", "resume from the persisted checkpoint",
"only the permit stands before a connection" and "secret-free errors" were asserted in revision 2
beyond what the code enforced. Each is now either implemented and pinned by a property test, or stated
with its real limit:

- **Crash resume is NOT supported.** A crash-suspect journal fails closed; it is not resumed.
- **Byte growth is an estimate**, and can overshoot; hard stops come from the row, batch, call,
  attempt, weight and wall-clock ceilings.
- **Execution completion is not coverage completion.** A `COMPLETED` run reports per-stream
  availability separately, and `coverage_complete` is true only when every enabled stream served its
  whole window.
- **Funding completeness is UNKNOWN when the page is full.** The endpoint's pagination and truncation
  behaviour was not established, so a full page is reported as possibly truncated rather than complete.
- The endpoint weight table is **unverified** in this round: it is a conservative model, not a measured
  venue cost.
