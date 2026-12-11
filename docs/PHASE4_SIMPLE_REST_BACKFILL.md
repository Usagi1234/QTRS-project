# Phase 4 — Simple REST Backfill (QTRS-P4-001 / SIMPLE-REST / r2)

Status: IMPLEMENTED, NOT REVIEWED, NOT APPROVED FOR ANY REAL RUN.
Scope: Binance USDⓈ-M **BTCUSDT PERPETUAL**, public REST only.
Target used so far: the approved LOCAL disposable test database only.
Neon: **never contacted by this work**. No DDL, no data write, no migration.

---

## 1. What this replaces, and what is NOT claimed

The Owner **cancelled** the following requirements of the earlier bounded
runner:

| Cancelled requirement | Status now |
| --- | --- |
| Persistent approval ledger | CANCELLED — no such file or table exists on the new path |
| Custom Owner permit file | CANCELLED — no permit is loaded, parsed or required |
| Cross-run budget / usage carry-over | CANCELLED — limits are per invocation, in memory |
| Complex durable journal with phases | CANCELLED — nothing durable is written outside the market tables |
| Replay authorization and run-ID lifecycle | CANCELLED — a rerun is the same command with the same window |

Consequences stated plainly:

* The bounded runner's **review findings remain OPEN and HISTORICAL**. Nothing
  in them is claimed to be fixed, repaired or passing. The reviewed source,
  configuration and tests were frozen byte for byte in a non-repository
  Developer archive before the entrypoint was changed (manifest hash in the r1
  report).
* `bounded-backfill -mode execute` and `-mode replay` are **RETIRED**. They
  refuse before any configuration read, any secret read, any network call and
  any database connection. There is **no force or legacy flag**.
  `-mode plan` stays available because it is purely offline arithmetic.
* Old tests that asserted the cancelled properties are marked
  **NOT_APPLICABLE** in place, with their bytes and provenance kept. The
  applicable target, window, transaction, secret, limit and gap regressions are
  retained and still run.

---

## 2. The new command

```
qtrs-market simple-backfill \
  -config  configs/market_simple_backfill.example.yaml \
  -from    2026-12-09T00:00:00Z \
  -to      2026-12-10T00:00:00Z        # EXCLUSIVE
  [-execute -dsn-file <secure file>]
  [-venue-base http://127.0.0.1:PORT]  # loopback-only test stub
  [-out report.json]
```

* **Default is an OFFLINE PLAN.** It reads and hashes one configuration
  buffer, validates the whole invocation, prints the arithmetic — and opens no
  socket, touches no database and reads no secret. Supplying `-dsn-file`
  without `-execute` is refused rather than silently reading a secret.
* There is **no read-only or network dry-run default**. If such a mode is ever
  wanted it must be a separate explicit mode with its own report.
* `-execute` is **operator intent**, not evidence of Owner approval. The
  operational approval gate for real market-data writes stays entirely outside
  this CLI (the existing DataWrites gate). The report states this in every run.
* `-venue-base` only accepts a **loopback** host; anything else is refused
  outright. It exists so the built CLI can be acceptance-tested with no
  external network. The client type holds no credential at all.

### Configuration

`configs/market_simple_backfill.example.yaml` is an example, not an
authorization:

* no DSN, password or token — the DSN is supplied at invocation from a secure
  file outside the repository and must match the configured identity exactly;
* no chosen day — the window is always explicit on the command line;
* the target shown is the approved LOCAL disposable identity.

**The real day, the real target identity and the final limit values all still
need FINAL OWNER APPROVAL.**

---

## 3. Execution flow (execute mode)

1. One immutable configuration buffer is read and hashed. The hash is
   **provenance, never authority**.
2. The **whole invocation** is validated: flags, window (UTC, aligned to the
   coarsest aggregate, fully elapsed, at most one day, end exclusive), every
   cap positive, per-endpoint limits within that endpoint's own maximum.
3. The supplied DSN is matched against a **static allowlist** of host, port,
   database and role — exactly, with no host synthesis and no fallback. A Neon
   target must be the **direct endpoint** and is strengthened to TLS
   `verify-full` with certificate and host-name verification; a pooler endpoint
   or an insecure mode is refused. All of this happens **before any dial**.
4. The **whole-run context starts before the dial**; the connect attempt is
   bounded by the smaller of the connect timeout and the remaining run time.
5. On the live connection: `current_database()`/`current_user` are compared
   **exactly** to the allowlist, `SET SESSION TIME ZONE 'UTC'` is issued and
   `SHOW timezone` is asserted.
6. Migration `0004_market_data.sql` is validated **READ-ONLY** — its recorded
   version and checksum, plus the presence of the ten market tables. The
   migrator is never invoked; there is no `Up` and no `ensureTable`.
7. A single **cooperating-writer advisory lock** is taken with a bounded wait.
   **Every** repository transaction then runs on that same proven
   `*pgx.Conn` — there is no pool, so no session can inherit another's proof.
8. Every lock wait, `Exec`, `Query`, row scan, `BEGIN` and `COMMIT` is bounded
   by the client context. Inside each transaction `SET LOCAL statement_timeout`
   applies; no persistent session or role setting is changed.
9. **Cleanup runs on a separate short context**, so an expired run still rolls
   back, unlocks and closes. Success is reported **only after** reading the
   cleanup results, and nothing calls `os.Exit` on a path that would bypass the
   deferred work.
10. A **lost COMMIT acknowledgement** is classified `UNKNOWN_COMMIT_OUTCOME`:
    the run stops, partial data is **retained**, and nothing is retried blindly.

---

## 4. Limits — units and meaning

All limits are **per run, in memory, single sequential writer**. There is no
cross-run persistent quota, and nothing is promised about cumulative cost or
durability across manual invocations.

| Limit | Unit | Meaning |
| --- | --- | --- |
| `max_data_rows_per_run` | rows | THE row cap — see §5 |
| `max_http_attempts` | attempts | charged **before every** HTTP `Do`, retries included |
| `max_http_retries` | retries | separate ceiling inside the attempt ceiling |
| `max_pages_per_stream` | pages | a stopped stream is reported as NOT fully covered |
| `kline_limit` | rows/request | kline endpoints only |
| `open_interest_limit` | rows/request | the open-interest endpoint's own maximum is **500** and is never inherited from the kline limit |
| `funding_limit` | rows/request | funding endpoint only |
| `min_request_spacing` | duration | pacing between requests |
| `connect_timeout`, `statement_timeout`, `lock_wait_timeout`, `whole_run_timeout`, `cleanup_timeout` | duration | bounds described in §3 |

Other statements, deliberately:

* A `Retry-After` hint is waited **in full** or the run **stops**; it is never
  truncated. HTTP 403 and 418 stop the run with no bypass.
* The reported **model weight is not a measured venue cost**. The endpoint
  tier table is UNVERIFIED, so each attempt is pre-charged at the highest
  tier. `X-MBX-USED-WEIGHT-*` headers are **IP-cumulative observations**, not
  this run's cost. There is no weight ledger.
* There are **no byte, WAL or cloud-compute quotas**. Actual row, index and
  relation growth can only be observed in a later approved run; otherwise it
  is clearly estimated or UNKNOWN.

---

## 5. The one row cap

`max_data_rows_per_run` counts **each NEW market record exactly once**, across

* trade candles, mark candles, funding events, open-interest observations and
  derived aggregates, **and**
* correction revision inserts.

Initial inserts and revisions are **disjoint** sets, so a correction is **one**
row, never two. A duplicate counts **zero**, because it writes nothing.

The actual effect is determined **inside the current transaction, before
COMMIT**. If the running total would exceed the cap, the **entire current
batch** is rolled back — its data rows, its batch audit row, its checkpoint and
its gap resolutions. **Earlier committed batches remain.**

Because the writer is single and sequential there is **no reservation or
settlement lifecycle and no concurrent quota ledger**.

Metadata rows — identity, batch audit, checkpoint, gap and correction-audit
rows — are reported **separately**. They are bounded by the explicit window,
the batch and page sizes and the attempt and page caps. This is **not** a hard
governance cap over all affected rows, and there is no query budget.

---

## 6. Rerun semantics

A rerun is the **same command with the same `-from`/`-to`**. There is no replay
mode, no custom authorization and no run-ID lifecycle.

* Append-only correction and as-of SQL is preserved; an unchanged record is a
  **NO-OP**; a changed payload becomes a new revision plus a correction audit
  row.
* `checkpoint = max(existing, VERIFIED progress)` — it never moves backwards,
  and only verified progress may advance it. A gap-only or refused page never
  moves a watermark. Overlap is accepted, and a needed gap repair is **not**
  skipped because an older watermark already sits at the end of the window.
* A named window is rescanned sequentially and de-duplicated idempotently.
  Repair touches only stored data of the **same stream, frame and kind in the
  same transaction**; an open-interest gap is resolved on the true
  open-interest series, never on the trade 1m anchor. **Gap rows are resolved,
  never deleted.**
* Empty, refused or truncated sources are reported as gaps, `UNAVAILABLE` or
  `UNKNOWN`. **A funding absence is NOT a gap** — the venue decides when it
  settles, so funding coverage stays `UNKNOWN` and no expected count exists.
* **Execution SUCCESS ≠ source coverage COMPLETE.** The report states coverage
  per stream separately from the outcome.
* A crashed transaction rolls back (except an unknown commit acknowledgement);
  previous commits are retained; a manual same-range rerun reconciles. There is
  no auto-resume, no deletion and no evidence reset.

---

## 7. New acceptance criteria (this round)

1. Default invocation is an offline plan: no database, no network, no secret read.
2. Invalid target, date or caps are refused **before any dial**.
3. A connected identity that is not exactly the allowlisted one writes nothing.
4. Whole-run, statement, scan/lock-wait timeouts and cancellation all stop the
   run, roll back and still clean up.
5. `Retry-After` and the attempt cap behave as in §4.
6. The exact data window is stored for all four streams, with exact decimals,
   finality and aggregation assembled across pages.
7. The row cap rolls the whole current batch back atomically — new rows,
   corrections and duplicates counted as in §5 — and earlier commits survive.
8. Gaps are recorded in the correct scope; funding stays UNKNOWN.
9. No safe error echoes a DSN, host, user or password (canary-checked).
10. Success is never reported before cleanup results are read.
11. A lost commit acknowledgement is classified UNKNOWN (fake mechanism only;
    no fault is ever injected into Neon).
12. A rerun of the same window writes nothing new.

### Clarified in r2 (same contract, stated precisely)

These restate the criteria above at the level the independent review found
them to be under-specified. They add no new gate, no permit, no ledger, no
journal, no cross-run quota and no replay authorization.

13. **One allowlisted dial target.** The effective connection configuration
    must carry exactly one endpoint and **no fallback target**, and its exact
    host, port, database and role must equal the configured allowlist. A
    multi-host DSN — keyword `host`/`hostaddr`/`port` lists or a multi-host URL
    — is refused **before any dial**; a first-host match never authorizes a
    foreign fallback, and no host is rewritten from the environment.
14. **Validation at the WRITE boundary, not only on the requested URL bounds.**
    Every trade, mark, funding, open-interest and derived record is validated,
    scope-checked and window-checked immediately before it is written, as are
    the batch audit window and the checkpoint. Source rows the venue returns
    outside `[from,to)` are **discarded and reported**, never persisted, and the
    recorded window is never widened to make a row fit.
15. **Canonical keys before coverage.** Rows are sorted and de-duplicated by
    their unique event or period key before coverage, aggregation and progress
    are computed. Coverage comes from the **unique expected window set**: 48
    copies of one open-interest timestamp are one present period and 47 missing
    ones, never COMPLETE. A checkpoint advances only across the unbroken run of
    windows actually obtained.
16. **Period-level gaps.** A refused or ordinarily absent open-interest span
    records **one gap row per period**, on the true open-interest series. A
    later run that supplies one period resolves exactly that period and leaves
    the rest honestly unresolved. Gap rows are never deleted, and a repair must
    be proven by data in the stream's own table.
17. **An identity conflict is not an unchanged duplicate.** A stored funding
    event or open-interest observation is compared by value: identical is a
    NO-OP, and a changed value becomes an append-only revision on the approved
    schema's existing `revision`/`superseded_at_utc` columns. Derived
    open-interest **aggregates** have no revision column, so a changed derived
    value fails closed as `SOURCE_CHANGED_UNSUPPORTED` — nothing is overwritten
    and nothing is reported as a duplicate. See §11.
18. **Bounds that cannot become unlimited.** A positive statement timeout below
    one millisecond is rounded **up** to 1 ms before the server `SET`, because
    PostgreSQL reads `statement_timeout = 0` as unlimited. Every database
    operation — session proof reads, `SET`, `SHOW`, the schema check, the lock
    wait, `BEGIN`, `COMMIT`, and each `Exec`/`Query` including row iteration and
    `Scan` — carries its own client deadline inside the whole-run bound.
    `SET LOCAL` remains an additional defence, not the only bound. Cleanup runs
    on its own short contexts on the same connection.
19. **Spacing at one common pre-request boundary.** The minimum request spacing
    is enforced immediately before every HTTP request — first calls, retries and
    stream transitions alike — waits only the time still missing, never waits
    before the first request, and is cancelable through the run context. The
    attempt cap is charged first, so a refused attempt never sleeps. A
    `Retry-After` hint is still waited in full or the run stops.
20. **Conservative commit classification.** Only an explicit PostgreSQL
    rejection proves a transaction did not commit. Every transport closure,
    EOF, reset, cancellation or timeout at the commit boundary is reported
    `UNKNOWN_COMMIT_OUTCOME`, identified by error **type** rather than message
    text. Nothing is retried blindly; a manual idempotent rerun reconciles.
21. **The whole invocation is validated before any dial**, including
    `-venue-base`, and including in the offline plan. A refused invocation
    makes zero database connections and proves zero sessions. The retired
    bounded `execute`/`replay` verbs render a fixed, vetted error class and
    never echo the supplied mode string.

---

## 8. One-day plan figures (arithmetic, not a promise)

For one complete UTC day with all four streams and persisted 5m/15m/1h/4h
aggregates:

| Quantity | Value |
| --- | --- |
| Trade candles 1m | 1,440 |
| Mark candles 1m | 1,440 |
| Open-interest observations (5m) | 288 (upper bound) |
| Candle aggregates (both kinds) | 828 |
| Open-interest aggregates | 414 |
| **Logical data rows (upper bound)** | **4,410** |
| Funding events | **UNKNOWN** — actual venue events only; absence is not a gap |
| Series identity rows | 10 |
| Watermark rows | up to 12 |

Metadata rows (identity, batch audit, checkpoints, gaps, correction audit) are
**separate** from the 4,410 figure. **Source coverage is not guaranteed**: these
are upper bounds from window arithmetic only.

No real date is chosen here, no permit exists, and no Neon write configuration
is created.

---

## 9. Unchanged facts

* `migrations/sql/0004_market_data.sql` remains immutable, SHA-256
  `fc6c4803dd361a097b7f6148c78109280f9a1db6144bb27237e5b3379475bdf0`, and the
  migration receipt `16f4fb72…` is unchanged.
* The approved disposable test target, its credential file location and the
  unmodified `internal/testdb` guard are unchanged. `DATABASE_URL` is used as a
  local separation reference only; no development connection is made and no
  `.env` file was edited.
* `AGENTS.md` and the roadmap are unchanged; nothing here activates a future
  phase.

## 10. Known verification limits

* A native **Windows** test run is **UNAVAILABLE** in this environment. The
  CLI cross-compiles for darwin, linux and windows on amd64 and arm64, which is
  a build check, not a runtime check.
* `go test ./...` is blocked by pre-existing Phase-3 artifact copies that are
  out of scope for this subtask; the two packages touched here are tested
  directly.
* Real relation, index and WAL growth are UNKNOWN until a later approved run.

---

## 11. Known capability limitation (funding / open-interest corrections)

Reported for an Owner decision; **no schema change is proposed or made here.**

The approved `0004_market_data.sql` supports append-only revisions for
`market_funding_events` and `market_open_interest_observations`: both carry
`revision` and `superseded_at_utc`. Corrections to those two series are
therefore fully supported, and no migration is needed.

Two limits remain, and both are refusals rather than silent behaviour:

1. `market_open_interest_aggregates` has **no** `revision` or
   `superseded_at_utc` column, and its unique key does not include one. A
   changed derived aggregate therefore cannot be stored as a revision. The run
   fails closed with `SOURCE_CHANGED_UNSUPPORTED`: the stored value is left
   untouched and the change is never reported as a duplicate or a success.
   Supporting it would need a new migration, which this subtask is not
   authorized to create.
2. `market_candle_corrections` is candle-only by its own CHECK constraint, so
   **no correction-audit row exists for funding or open-interest revisions**.
   For those two series the superseded revision itself is the preserved
   history, and the correction-audit counter stays at zero by design.

This is a reduced capability compared with the candle series, disclosed for
acceptance. It is not a third schema feature and not a narrowing of the
correction contract for the candle series, which is unchanged.
