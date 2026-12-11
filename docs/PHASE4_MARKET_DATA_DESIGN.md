# Phase 4 — Market Data Design and Contract (Binance USDⓈ-M BTCUSDT PERPETUAL)

Status: **IMPLEMENTED (round QTRS-P4-001/r2, after independent review round 1 returned FAIL on the r1
"implementation done" claim), pending final independent review.**
Not accepted, not closed. No Neon migration and no real market data write is authorized.
Round 2 added the runtime collector, writers and readers for all four series, a serialized monotonic
watermark, a pool-bound write guard, and a precision gate. See §13a for the r2 disposition.

Scope of this document: the market-data layer only. It defines identity, time, numeric and storage
semantics for public Futures market data. It does not define, enable or describe any trading
behaviour — there is no order, cancel, leverage, margin, live or paper path in this phase.

## 1. Asset and contract scope

| Dimension | Value | Enforcement |
|---|---|---|
| Exchange | `binance` | constant + DB CHECK |
| Market type | `futures_usdm` | constant + DB CHECK |
| Symbol | `BTCUSDT` **only** | `AllowedSymbol` constant, identity validation, DB CHECK |
| Contract type | `PERPETUAL` **only** | `AllowedContractType` constant, DB CHECK |
| SOLUSDT and every other symbol | **out of scope** | rejected by `RequireSymbolInScope`, by configuration validation and by DB CHECK |

Scope is encoded as Go constants and database CHECK constraints rather than configuration, so a
configuration edit can narrow behaviour but can never introduce a second asset. `configs/assets.yaml`
is untouched: BTCUSDT remains the enabled Spot research asset, ETHUSDT remains disabled, and there is
still no SOLUSDT entry.

## 2. Environment and source separation

Two planes exist and they never mix:

| Plane | Environment | Source kinds | May be stored as price history? |
|---|---|---|---|
| Public production market data | `production_public` | `rest_public`, `ws_public`, `archive_public` | yes |
| Demo execution capability | `demo_execution` | `demo_rest_private` | **never** |

- `market_series.environment` has `CHECK (environment = 'production_public')`, so a Demo row cannot
  physically be registered as a market series.
- `SeriesIdentity.Validate` rejects `demo_execution` and `demo_rest_private` with
  `ErrDemoAsPublicHistory`.
- A Demo execution snapshot is a **different Go type** (`ExecutionSnapshotIdentity`) with no timeframe
  and no series kind, and its `IsPriceHistory()` returns false. It cannot be passed where a series is
  expected.
- The public client holds **no API key, secret or signing material at all** — there is no field for
  one. Public requests are therefore credential-free by construction, and `AssertPublicNoCredential`
  additionally fails the request if a key or signature is ever present.
- The public host is the constant `fapi.binance.com`. The Demo host is unreachable from the
  market-data path, so Demo prices cannot enter public history even by misconfiguration.

## 3. Time semantics

- All timestamps are UTC (`TIMESTAMPTZ`), and alignment is computed in UTC, never in local time.
- `open_time` is aligned to a whole multiple of the interval since the Unix epoch.
- **Close is stored exclusive**: `close_time_exclusive_utc = open_time_utc + timeframe`.
- Binance reports an **inclusive** close at `open + interval - 1 ms`. It is normalized exactly once,
  at ingest, by `NormalizeBinanceClose`, which also verifies the contract: a close that is not
  precisely `open + interval - 1 ms` is **rejected** (`ErrCloseMismatch`) rather than silently
  reinterpreted.
- A bar is usable only when its whole window lies in the past (`IsFinalized`). Open or partially
  formed bars are never stored and never used as aggregation input.
- Three time facts are kept distinct on every row and none is invented: `source_event_time_utc`
  (the venue's own instant), `observed_at_utc` (when this process saw the response) and
  `ingested_at_utc` (when the row was written). `availability_at_utc` is the earliest as-of time a
  reader may use the row; a derived bar inherits the **maximum** availability of its sources, so a
  point-in-time reader can never see an aggregate before its inputs.

## 4. Numeric exactness

- No `float`, `double precision`, `real` or `money` column exists anywhere in the market schema; a
  test asserts this against the DDL text.
- Prices and quantities are `NUMERIC(38,12)`; the funding rate is `NUMERIC(38,18)`.
- In Go, prices and quantities never pass through `float64`. `market.Dec` is an exact base-10 decimal
  (`unscaled × 10⁻ˢᶜᵃˡᵉ` on `math/big`), parsed from the venue's own decimal strings, summed exactly
  and written back as decimal text. Exponent notation, `NaN`, `Inf` and padded input are rejected.
- Aggregation therefore sums volume exactly: 0.001+0.002+0.003+0.004+0.005 is exactly 0.015, and
  1000 × 0.001 is exactly 1.

## 5. Storage schema (migration `0004_market_data.sql`)

Additive only. Migrations 0001–0003 are not edited and their applied checksums are pinned by a test.
No pre-existing table is referenced, so the paused Phase 3 and news objects are untouched.

| Table | Purpose |
|---|---|
| `market_series` | identity registry (exchange, market type, symbol, contract type, series kind, timeframe, environment) |
| `market_trade_candles` | real traded OHLCV |
| `market_mark_candles` | mark-price OHLC — **no volume column at all** |
| `market_candle_corrections` | append-only correction history |
| `market_funding_events` | funding occurrences, `settled` vs `estimated` distinct |
| `market_open_interest_observations` | venue open-interest readings, unit explicit |
| `market_open_interest_aggregates` | locally derived OI statistics, unit explicit, `provenance = 'derived'` |
| `market_sync_watermarks` | resumable ingest position per series and stream |
| `market_gaps` | explained gaps with reason and expected/present counts |
| `market_ingest_batches` | batch provenance: window, row count, observed rate headers |

Key invariants:

- **Trade and mark series are separate tables.** Binance returns volume-shaped fields for mark price
  klines that are **not traded volume**; the mark table has no volume, trade-count or taker columns,
  and `MarkCandle` has no such fields either, so a fabricated mark "volume" is impossible.
- **Open-interest observations are separate from aggregates**, and both carry
  `unit ∈ {base_contracts, quote_usdt}`. Aggregating across mixed units is rejected in code.
  Open interest and funding are never derived from, or summed with, OHLCV volume.
- **Idempotency**: `PRIMARY KEY (series_id, open_time_utc, revision)` plus a partial unique index on
  `(series_id, open_time_utc) WHERE superseded_at_utc IS NULL`. Re-applying an identical batch
  inserts zero extra rows (proved by test, pending execution — see §9).
- **Corrections never overwrite.** A changed venue payload for a stored window supersedes the old
  revision (`superseded_at_utc`), inserts a new revision and appends a row to
  `market_candle_corrections` with the previous and new payloads.
- **Atomic checkpointing.** Candles, gaps, the batch audit row and the watermark advance in one
  transaction, so a crash can never leave the watermark ahead of its data. `Checkpoint.Advance`
  returns a new watermark and never mutates in place.

## 6. Aggregation rules

- Native series: 1m. Derived: 5m, 15m, 1h, 4h, aligned to UTC.
- A window is emitted **only** when every expected 1m bar is present, final and finalized. Otherwise a
  `market_gaps` row is recorded with the reason: `missing_source_bars`, `source_bar_not_finalized`,
  `source_bar_marked_non_final` or `duplicate_source_bar`. Nothing is interpolated or back-filled from
  neighbours.
- `open` is the first bar's open, `close` the last bar's close, `high`/`low` the exact max/min, volume
  and taker volume exact sums, trade count an integer sum.
- Provenance is recorded, not inferred: `native` means the venue returned the bar at that timeframe,
  `derived` means local aggregation produced it. Both are visible in the stored identity.
- Out-of-order arrival is tolerated by sorting before use; a duplicated source bar is a recorded gap,
  not a silent de-duplication.

## 7. Public availability — measured, not assumed

Measured on **2026-12-08T07:11Z** by `qtrs-market probe-public` with 7 bounded requests, no credentials,
observed weight 3 (evidence: `artifacts/QTRS-P4-001/r1/public_availability.json`).

| Fact | Result |
|---|---|
| BTCUSDT PERPETUAL | `status = TRADING`, onboard `2019-09-08T17:55:00Z` |
| 1m **trade** klines 90 days back | **available** (3 rows at 2026-09-09T07:11Z) |
| 1m **mark price** klines 90 days back | **available** (3 rows at the same window) |
| Open interest 5m, 30 days back | **refused**: HTTP 400 code `-1130` `startTime is invalid` |
| Open interest 5m, 25 days back | **available** |
| Funding events, recent 3 days | 9 settled events; **observed** intervals 28 799–28 800 s |
| Funding events, 90 days back | available (5 rows in a 48 h window) |
| Public `REQUEST_WEIGHT` limit | **2400 per minute** |

Consequences recorded as obligations:

- **Open-interest retention is shorter than 30 days.** The venue refuses an out-of-range `startTime`
  with an error, not an empty array. The configuration therefore uses **25 days**, the deepest proven
  horizon. The exact boundary between 25 and 30 days was **not bisected** and remains unknown.
- **The funding cadence is observed, never assumed.** The probed window showed ~8 h spacing
  (28 799–28 800 s), but no 8 h schedule is encoded anywhere: `interval_since_previous_seconds` is
  computed from consecutive events and is `NULL` for the first event. The total number of funding
  events over 90 days was not enumerated.
- **The public weight ceiling is 2400/min, not the Demo's 6000/min.** The earlier Demo figure must not
  be used for capacity planning. Demo-sourced filters are likewise not production parameters.
- **Archive coverage is unestablished**: no `data.binance.vision` object or checksum was downloaded.
- Authoritative BTCUSDT constraints from the **public** host: `tickSize 0.10`,
  `LOT_SIZE.stepSize 0.001` (min 0.001, max 1000), `MARKET_LOT_SIZE.stepSize 0.001` (max 120),
  `MIN_NOTIONAL 50`. Reported `pricePrecision 2` / `quantityPrecision 3` are recorded separately and are
  **not** substitutes for tick or step size. These values are public-host facts at that timestamp, not
  immutable constants.

## 8. Backfill cost — arithmetic, with assumptions

From `qtrs-market estimate` (no network, no database), for 90 days, both series, persisted aggregates,
25 days of 5m open interest:

| Quantity | Rows |
|---|---|
| 1m trade candles | 129,600 |
| 1m mark candles | 129,600 |
| 1m base total | **259,200** |
| Derived 5m / 15m / 1h / 4h (both series) | 51,840 / 17,280 / 4,320 / 1,080 = **74,520** |
| Candle total | **333,720** |
| Open interest 5m × 25 days | 7,200 |
| Funding events | **unknown** until the schedule is observed |
| Grand total | **340,920** |

Storage band: **100–197 MiB**, under stated assumptions (220–420 B per candle row including the
23-byte tuple header and alignment; 90–190 B per row of index overhead for the primary key, the partial
current-revision unique index and the as-of index; 160–300 B per open-interest row). Revisions and
corrections are excluded. WAL during backfill is additional and of the same order as the inserted data
plus index maintenance. **These are arithmetic bands, not measurements**, and no monetary cost, Neon
compute plan or price is asserted anywhere.

Choice recorded: aggregates are **persisted** rather than derived on read. Deriving on read would save
74,520 rows (~22% of the total) but moves repeated aggregation cost into every query and loses the
ability to pin a derived bar's availability. The row and storage cost is small in absolute terms, so
determinism and point-in-time correctness were preferred. The flag
`collection.persist_aggregates` makes the opposite choice available without code changes.

## 9. Database target policy and write guard

- The write pipeline is **off by default** (`storage.writes_enabled: false`).
- The target class is **derived from the pool the store actually holds** (`NewStore` reads the live
  `pgxpool` configuration). A caller cannot declare it: `StoreOptions` has no class field, so
  mislabelling a Neon pool as the approved disposable target is not expressible (review finding D-5).
  `ClassifyTarget` remains for CLI preflight reporting only, and a test asserts the two agree.
- `Store.WritesAuthorized` fails closed and requires **two independent conditions**: the pool-derived
  class is `approved_disposable_test` with writes explicitly enabled, **and** the live connection
  proves it through the unmodified `internal/testdb` guard (connected database/role, live TCP peer,
  provisioning-owned `qtrs_isolation.disposable_marker` of the required version that the runner cannot
  write, not a template/reserved database, no superuser/CREATEDB role). A success is cached; a failure
  never is. **Neon writes are refused even when the flag is on** (`ErrNeonWritesNotAuthorized`),
  development-database writes are refused, and an unclassified, multi-host or unix-socket target is
  refused. No SSL guard is weakened anywhere: a non-Neon TLS target classifies as `unknown`.
- The store issues **no DDL** and never calls the migrator, so no schema is created implicitly. In
  particular `Migrator.Status`/`Up` are avoided on Neon because their `ensureTable` step would
  `CREATE TABLE IF NOT EXISTS schema_migrations`, which is a write.
- Integration tests target the approved disposable database only, through the existing
  `testdb` isolation guard — unchanged, not weakened, and never pointed at Neon.

**Executed in r2.** After two clearance attempts failed (an empty approval string in r1, then a supplied
DSN that resolved to a different database and role), the Owner authorized creating a new isolated local
target. Migration `0004` is now **applied and proven to re-apply idempotently**, and all nine DB
integration tests pass against
`127.0.0.1:5433/qtrs_p4_test_disposable_r2/qtrs_p4_test_runner_r2`. See §13a for the numbers. Neon,
`qtrs_dev`, `qtrs_test` and the older `qtrs_test_disposable` were not written to, migrated or altered.

## 10. Neon read-only verification (application UTC behaviour)

Run on **2026-12-08T07:13:07.803661Z** via `qtrs-market neon-verify`, direct (non-pooler) Neon endpoint,
TLS strengthened to `verify-full` on the connection with certificate and hostname verification active
(evidence: `artifacts/QTRS-P4-001/r1/neon_set_utc_readonly.json`).

| Check | Result |
|---|---|
| Connect through the application pool (`storage.OpenPool`) | PASS, 942 ms |
| Application `SET TIME ZONE 'UTC'` in `AfterConnect` | **PASS — `SHOW timezone` = `UTC`** |
| `BEGIN READ ONLY` | PASS |
| `SELECT 1` | PASS |
| `transaction_read_only` | `on` |
| Timezone inside the read-only transaction | `UTC` |
| `market_*` tables present on Neon | **0** (reported as a fact; absence is not authorization to migrate) |
| `ROLLBACK` | PASS |
| DDL / DML / migrations / role-default changes / `ensureTable` calls | **0 / 0 / 0 / 0 / 0** |

This supersedes the earlier observation that the session timezone was `GMT`: that run relied on
**startup runtime parameters**, which this target does not apply. The application's own per-connection
`SET TIME ZONE 'UTC'` **does** work, so UTC session semantics are satisfied by the existing code path,
not by any persistent `ALTER ROLE` or `ALTER DATABASE` (none was made). Startup runtime parameters are
treated as unreliable on this target, and explicit `BEGIN READ ONLY` is the enforcement mechanism for
read-only work.

## 11. Runtime portability (macOS development, Windows runtime)

- `cmd/qtrs-market` is a **separate binary** that imports only `internal/market`, `internal/storage`
  and `internal/testdb`. It does **not** import `internal/delivery` or `internal/schedule`, so it
  carries none of their `syscall.Flock` dependency.
- Verified cross-builds with `CGO_ENABLED=0`: `GOOS=windows GOARCH=amd64` **OK** and
  `GOOS=windows GOARCH=arm64` **OK**.
- `cmd/qtrs` still fails to cross-compile for Windows (`internal/delivery` uses `syscall.Flock`,
  which is Unix-only). That is a **pre-existing, module-wide limitation and out of scope here**; the
  news/delivery path was not ported.
- Stop handling uses `os.Interrupt` only — no `SIGTERM` or other Unix-specific signal assumption.
  Paths come from flags and are cleaned with `path/filepath`; timeouts are explicit.
- **No native Windows test was run.** Cross-compilation is not a runtime pass. The Owner's PC
  architecture is unknown, so both amd64 and arm64 were built. Manual acceptance commands for the
  target machine:

```
set CGO_ENABLED=0
go build -o qtrs-market.exe ./cmd/qtrs-market
qtrs-market.exe version
qtrs-market.exe estimate -days 90 -oi-days 25
qtrs-market.exe probe-public -days 90 -oi-days 25 -sample 3
qtrs-market.exe aggregate-file -in fixtures\market\btcusdt_perp_1m_sample.json -timeframe 5m
```

Expected: `version` prints the tool identity; `estimate` prints 259,200 base rows and 74,520 aggregate
rows; `probe-public` reports `credentials_sent: false` and the public 2400/min weight limit;
`aggregate-file` emits one 5m bar and one `missing_source_bars` gap. Anything else is a Windows-specific
defect and must be reported rather than worked around.

## 12. Not authorized / not done

- **No Neon migration.** Migration 0004 is not applied anywhere; `qtrs-market migration-plan` prints
  the file, its hash and the approval scope it would need, and applies nothing.
- **No real market-data write**, no 90-day backfill, no new local development database.
- **No trading of any kind.** No order, cancel, leverage, margin, live or paper path exists. The Demo
  account's `canTrade = false` remains an **unresolved execution prerequisite with an unknown cause**;
  it was deliberately not diagnosed and no permission was requested or changed.
- **No WebSocket client yet.** Only bounded public REST is implemented; the schema already separates
  `ws_public` as a source kind for a later authorized round.
- No archive (`data.binance.vision`) ingest, no checksum verification of archive objects.
- No AI/ML, no Discord control, no scheduler arming. Phase 3 stays **NOT_READY / PAUSED** with the
  news schedule **OFF**; nothing in the news, workflow, session, binary, slot or token artefacts was
  touched.
- No commit, no push, no deletion, no dependency installation (the only third-party packages used are
  the already-present `pgx` and `yaml.v3`).

## 13. Exact approval scope needed next

1. **Record the disposable-target clearance** (`QTRS_TEST_DB_APPROVED_IDENTITY` for the provisioned
   disposable database) so the written integration tests can execute and migration 0004 can be proved
   to apply, idempotently, outside Neon. This is the blocking item for §9.
2. **Apply migration 0004 to the Neon direct endpoint — DDL only, no data.** Scope: the ten
   `market_*` objects in `migrations/sql/0004_market_data.sql`, hash recorded in the receipt; no
   change to 0001–0003; no role or database default changes.
3. **Enable the market write pipeline for one named target** and perform a **bounded** backfill —
   proposed first slice: 7 days of 1m trade candles only, to measure real row size, index growth and
   WAL on the disposable database before any 90-day run.
4. **Then** the full 90-day backfill with the measured figures in hand.

Each of the four is a separate decision. Nothing beyond item 1's preparation has been executed.

## 13a. Round 2 (QTRS-P4-001/r2) — what review round 1 required, and what changed

Review round 1 returned **FAIL against the r1 "implementation done" claim** (the delivered subset was
sound but was a foundation, not a pipeline). Round 2 closes that gap.

### Runtime collection (was D-1: the configuration was inert)

`internal/market/collector.go` is the orchestration, and `cmd/qtrs-market` exposes it as
`backfill`, `sync` and `collect`. The shipped configuration is now consumed end to end: identity,
`native_timeframe`, `aggregate_timeframes`, `persist_aggregates`, the four stream flags, `candle_days`,
`open_interest_days`/`period`, `funding_days`, `batch_limit`, `request_spacing_ms`, `poll_interval`,
`finality_margin`, `max_requests_per_minute`, the four HTTP limits, `writes_enabled` and
`allowed_target_class`. The `collect` report echoes the effective values it used, so a decorative
setting would be visible. Two semantics were corrected while wiring it:

- `max_requests_per_minute` is a **pace**, not a run cap: it sets the minimum interval between venue
  calls, together with `request_spacing_ms`. A whole-run ceiling exists only when a caller passes
  `-request-budget`, because a 90-day backfill legitimately needs thousands of calls.
- Aggregation uses a **carry-over buffer** plus a per-timeframe "already aggregated through" marker, so
  a window that straddles two fetch batches is produced exactly once, and never from a partial window.

Bounded, resumable, stoppable: `signal.NotifyContext(os.Interrupt)` only, cancellation checked every
loop, a terminal venue condition (403/418, redirect refusal, credential-on-public-path) ends the run
instead of retrying, and every batch advances its checkpoint atomically.

### All four series persist and read back (was D-2)

| Series | Writer | Point-in-time reader |
|---|---|---|
| Trade candles 1m + derived 5m/15m/1h/4h | `ApplyTradeBatch` | `TradeCandlesAsOf` |
| Mark candles 1m + derived | `ApplyMarkBatch` | `MarkCandlesAsOf` (no volume unit exists) |
| Funding, actual events | `ApplyFundingBatch` | `FundingEventsAsOf` (+ observed intervals) |
| Open interest observations | `ApplyOpenInterestBatch` | `OpenInterestAsOf` (unit explicit) |
| Open interest aggregates | same call, separate table | `OpenInterestAggregatesAsOf` (always `derived`) |

Each stream commits in **its own transaction** — never all series in one unbounded transaction. Funding
and open interest are symbol-scoped at the venue, so their watermark bookkeeping is anchored to the
symbol's registered trade series row; the anchor is bookkeeping only and never turns funding or open
interest into OHLCV. A batch that mixes open-interest units is refused (`ErrUnitMismatch`).

### Serialized, monotonic checkpointing (was D-4)

Inside one transaction, in this order: `pg_advisory_xact_lock` on (series, stream) in its own numeric
space; series row resolved or created **inside the transaction**; watermark read `FOR UPDATE`; rows
written; gaps recorded; batch audit row; then a **conditional** watermark upsert that fires only when it
moves strictly forward and otherwise rejects the batch (`ErrWatermarkBackwards`). A concurrency test
applies two overlapping batches for the same series and asserts the watermark cannot end up behind the
later one, and that no committed row is lost.

One further defect surfaced while testing this and is fixed: with a strict contiguity rule, a single
recorded gap would have frozen the stream forever. A forward jump is now allowed **only** when recorded
`market_gaps` rows fully cover the skipped span (exact walk, any hole refuses), so an explained gap
resumes and an unexplained hole still cannot be skipped.

### The guard is bound to the connection, not to a label (was D-5)

See §9. `StoreOptions` has no class field; the class comes from the live pool; the first write
additionally requires `internal/testdb.AuthorizeConnected` to pass on that pool. Negative unit tests
cover a mislabelled Neon pool, a dev pool, an unclassified host, a TLS non-Neon host, multi-host and
unix-socket DSNs, an empty clearance string and a nil pool — all refusals, and all executed outside the
gated integration tests so they run on every build.

### Precision is enforced before SQL (was D-7)

`FitsNumeric` checks trimmed scale and integer digits against the target column, and `SQLNumeric` /
`SQLFundingRate` are the only render paths on a write. `NUMERIC(38,12)` allows 26 integer digits and 12
decimals; `NUMERIC(38,18)` is used for the funding rate. A 13-decimal quantity is **rejected**, not
rounded; trailing zeros are correctly treated as insignificant; an aggregate that outgrows the column
errors instead of overflowing silently. Record validation applies the same gate, so a bad value cannot
reach the store at all.

### Test-only seam removed from production code (was D-8)

The base-URL override is now unexported, reachable only through `export_test.go`, and it refuses any
host that is not loopback — checked at construction and again on every request. The public host stays a
constant and the path allowlist always applies.

### Timing and provenance (was D-9)

A supersede now uses one `correctionInstant` per transaction: the database clock, never earlier than the
observation that caused the correction, and recorded identically on the superseded row and on the
`market_candle_corrections` entry. Venue-claimed observation times stay in their own columns. The r1
receipt's probe timestamp is corrected to the artefact's own `started_utc` of
**2026-12-08T07:12:38.851804Z**.

### Pre-existing module-wide build block (D-6, out of scope)

`go build ./...` and `go vet ./...` fail before compiling anything:

```
found packages main (AFTER__cmd__qtrs__main.go) and delivery (AFTER__internal__delivery__slot.go) in
artifacts/QTRS-P3-001/r1/evidence-freeze-20261202T072625Z-apr016-STOP/before_copies
```

Stray `.go` copies inside a Phase 3 evidence freeze are part of the module. `Makefile` and
`.github/workflows/ci.yml` use `./...`, so project-wide CI cannot run. This is **pre-existing, caused by
retained Phase 3 evidence, and out of scope here**: no Phase 3 artefact was modified, renamed or
deleted, and no package was ported. Phase 4 verification therefore uses target-scoped commands
(`./internal/market/`, `./cmd/qtrs-market/`). Repairing it — by moving or renaming those copies — is an
Owner decision, because the files are evidence.

### Integration target created under explicit Owner authorization

The Owner authorized creating what was needed ("I only have what I supplied; create anything additional
needed yourself"). One new isolated target was provisioned and **nothing existing was reset, reused or
deleted**: database `qtrs_p4_test_disposable_r2` (from `template0`) and role
`qtrs_p4_test_runner_r2` (`LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT`) on `127.0.0.1:5433`,
plus a provisioner-owned `qtrs_isolation.disposable_marker` (`qtrs-disposable-v1`) the runner may only
`SELECT`. The runner's password was generated with `crypto/rand`; only a locally computed
**SCRAM-SHA-256 verifier** was sent to the server, so the plaintext never appears in a server log, on a
command line or in any artefact. The DSN lives in a `0600` file inside a `0700` directory outside the
repository; the receipt records the **path only**.

### r2 verification results

- `gofmt -l` clean; `go vet ./internal/market/ ./cmd/qtrs-market/` clean.
- `go test ./internal/market/ -count=1 -p 1 -v` → **91 tests PASS, 0 FAIL, 0 SKIP** (99 including
  subtests), with the **nine DB integration tests executed**, and a second consecutive run also green,
  which proves per-run fixture isolation and idempotent re-application.
- On the new target: all four migrations applied (`0001`–`0003` **unmodified** plus `0004`), 10
  `market_*` tables, 23 indexes, **0** inexact numeric columns, `market_trade_candles` back to 0 rows
  after per-run cleanup.
- Fixtures are confined to a synthetic, strictly increasing per-run window and a unique batch prefix;
  cleanup deletes only rows from that window or prefix. No `TRUNCATE`, no `DROP`, no touching of
  `0001`–`0003` objects or news data.
- Untouched and verified: `qtrs_dev` and `qtrs_test` hold **0** `market_*` tables; the older
  `qtrs_test_disposable` is unchanged; Neon received no DDL and no write in this round.
- No market backfill was run against the database: integration used fixtures only. The one real-network
  exercise was a bounded dry run (4 requests, writes off).

## 14. Owner acceptance of the REST subset, and the Neon schema migration (2026-12-08)

**Acceptance (narrow, recorded exactly as given):** the Owner accepted **only the reviewed
CONDITIONAL_PASS REST foundation subset**. **Phase 4 is NOT accepted and NOT closed.** Phase 3 remains
**NOT_READY / PAUSED** and **M2 remains incomplete** — unchanged by this acceptance. Deferred items are
recorded in `docs/DEFERRED_FINDINGS.md`: archive ingest **PAUSED** (P4-DEF-001), closed-candle
WebSocket **DEFERRED but mandatory before Automated Demo Trading** (P4-DEF-002, not optional and not
deleted), and the pre-existing `./...` CI block (P4-DEF-003). Proposed acceptance criteria for closing
the phase are in `docs/QTRS_ROADMAP.md` and are **proposals pending Owner decision**, authorizing no
later phase.

**Migration executed: `0004_market_data.sql` only, schema only, then stopped.**

| Item | Result |
|---|---|
| Approved file | `migrations/sql/0004_market_data.sql`, SHA-256 `fc6c4803…75bdf0`, verified before reading and **again immediately before executing** |
| `0001`–`0003` on disk | hashes match the pinned values `c0fe44d6…`, `66b7634f…`, `808c33fd…` |
| `0001`–`0003` on the target | already applied with **matching checksums** (applied 2026-12-04T20:06:25.825458Z); none re-applied, no `ensureTable` bootstrap |
| Target | Owner's **direct** Neon endpoint (not pooler), TLS **verify-full** enforced, connected database and role matched the Owner DSN (asserted as booleans; no DSN, host, role or password recorded anywhere) |
| Server | PostgreSQL **18.7**, `current_schema` `public`, `search_path` `"$user", public` |
| Session time zone | **UTC**, set by the application `SET TIME ZONE 'UTC'` **before** execution |
| Serialization | session advisory lock `0x4E454F4E00000004` taken **before** the precheck, in its own namespace, released at the end |
| Market objects before | 0 tables, 0 indexes |
| Execution | **one explicit transaction** (not read-only): 25 statements from the approved file **plus one** `schema_migrations` row, committed together — 2026-12-08T12:21:03.606582Z → 12:21:04.580805Z |
| Post-commit structure | **10** `market_*` tables, **23** indexes, **81** CHECK constraints, **6** foreign keys, **10** primary keys, **19** `NUMERIC(38,12)`, **1** `NUMERIC(38,18)`, **45** `TIMESTAMPTZ`, **0** inexact numeric columns, **0** plain `TIMESTAMP` |
| Mark table | **0** volume-shaped columns |
| Data | **0 rows in every market table**; no seeding and **no `market_series` insert** |
| `schema_migrations` | 3 rows → 4; only `0004` added, all prior rows byte-identical (version, checksum and `applied_at` compared) |
| Pre-existing objects | same table set before and after; bounded row counts unchanged (limit 200,000 rows per table); **no row payload was read** |
| Re-run | correctly detected the approved checksum already applied and performed a **NO-OP**: 0 DDL transactions, 0 commits, 0 inserts |

Mutation accounting for the migration run: DDL transactions **1**, commits **1**, rollbacks **1** (the
read-only preflight), `schema_migrations` rows inserted **1**, other DML statements **0**, DROP/ALTER of
pre-existing objects **0**, persistent role or database setting changes **0**, market data rows written
**0**, `market_series` inserts **0**, old migrations applied **0**, `ensureTable` calls **0**, collector
runs **0**. These are counted statements, not assumed zeros: the migration itself does mutate objects
and does add its tracking row, and both are stated as such.

**Stopped there by design.** `storage.writes_enabled` remains `false`, the write guard still refuses
Neon regardless of that flag, and the collector was not started. A one-day backfill exists only as a
**proposal** in `docs/PHASE4_BACKFILL_1DAY_PLAN.md` — verified arithmetic 1,440 + 1,440 + ≤288 + 828 =
**3,996** logical rows plus an unknown funding count, with nothing downloaded or written.

**Not changed in this round:** no market SQL, source, configuration or guard edit, and no change to the
corrected r2 manifest. Previously passing tests are reused as-is; nothing was re-run, because no code
changed. The only new artefacts are documentation and the migration evidence.
