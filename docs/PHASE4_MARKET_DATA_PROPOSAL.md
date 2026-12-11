# Phase 4 Market Data Collection + roadmap and cloud proposal

**Status: PROPOSED / IMPLEMENTATION_NOT_AUTHORIZED.**
Planning document only. **Nothing here is approved, adopted or implemented.** No code, schema, dependency,
configuration, registry entry, account, deployment or database change was made. The approved roadmap, the current
BTCUSDT-only **enabled** asset scope, the current architecture and the absence of any cloud provider commitment all remain in
force until the Owner decides each item in §7.

Phase 3 is **NOT_READY / PAUSED** (not accepted, not closed) — see `docs/DEVELOPMENT_PROGRESS.md`. This proposal does
**not** change that.

## 1. What the Owner asked, and what this document does

| Owner request | This document |
|---|---|
| Allow Phase 4 to start without Phase 3 acceptance | **Proposes** a narrow dependency exception (§2) |
| Phase 4 = market data for BTCUSDT **and** SOLUSDT Spot | **Proposes** the two-symbol scope (§3); SOL registry stays **unimplemented** |
| Prepare a Neon PostgreSQL + cloud backend approach | **Plans only** (§5), with local Compose dev/test kept unchanged |
| Keep current local development and test database | **Hard requirement** in the plan (§5.6) |
| Do not implement Phase 4 | Nothing implemented; §7 lists the decisions needed first |

## 2. Proposed roadmap change — dependency exception

**Current rule:** phases proceed in order; Phase 4 follows an accepted Phase 3.

**Proposed exception (not adopted):** Phase 4 may start on top of the **accepted Phase 1 and Phase 2** while Phase 3
stays paused, **because the market-data pipeline shares no runtime path with news intelligence**: different sources
(Binance public market data vs OpenBot/news), different tables, different identity rules, no dependency on the news
outbox, the Discord transport, the OpenBot workflow or `review-revision`.

Conditions I propose attaching to the exception:
1. Phase 4 must not read, write or depend on any `openbot_intel_*` table, the notification outbox, the slot ledger or
   the producer session machinery.
2. Phase 4 must not re-use Phase 3's unproven E2E path as evidence for anything.
3. Phase 3's exit gate is **unchanged** and still owed; starting Phase 4 is not partial acceptance of Phase 3, and
   **M2 stays incomplete**.
4. The future news→feature integration phase (Phase 8 in the approved sequence) **remains gated** on an accepted
   Phase 3. Market features may not consume news until then.
5. Phase 4's own exit gate must pass independent review on its own evidence.

**Risk to state plainly:** running two open phases splits review attention and leaves M2 unfinished for longer. The
mitigation is condition 1 — hard isolation — plus a separate acceptance record per phase.

## 3. Proposed Phase 4 scope

### 3.1 Assets and timeframes
- **BTCUSDT** and **SOLUSDT**, **Spot only**.
- **15m is the primary analysis interval; 1h is context only** — unchanged from project parameters.
- Every row, identity and file is **asset-scoped**: the symbol is part of the natural key everywhere, so a SOL row can
  never be mistaken for a BTC row. Reuses the existing unique key `(exchange, symbol, timeframe, open_at)` from
  `DATA_CONTRACT.md` §2 — **no contract change proposed**.
- **Registry state, stated precisely (read-only check of `configs/assets.yaml`):** it contains **BTCUSDT with
  `enabled: true`** and **ETHUSDT with `enabled: false`** — so it is *not* "BTCUSDT-only", it is **BTCUSDT-only
  enabled**, with one pre-existing disabled entry. **There is no SOLUSDT entry of any kind.**
- Adding SOLUSDT would mean a new registry entry. **No config edit was made and none is proposed for execution
  here.** The existing ETHUSDT row shows the pattern a future entry could follow — a **disabled** entry
  (`enabled: false`) added first, so the symbol is declared without being activated at runtime — but that pattern is
  offered **only as a proposal, applicable solely if the Owner approves it** (D2 in §7). Phase 4 **planning** scope
  covers BTCUSDT + SOLUSDT per the Owner's instruction; **runtime activation and implementation of SOLUSDT are not
  approved.**

### 3.2 Ingestion paths (three, all public market data)
1. **Historical bulk backfill** from Binance's public archives.
2. **REST backfill / gap repair** via `GET /api/v3/klines`.
3. **Live closed-candle WebSocket** for the forward edge.

### 3.3 Hard data rules (restating existing contract, not changing it)
- **Closed candles only.** The WS kline payload marks closure with **`k.x`** — documented as `"x": false, // Is this
  kline closed?`. A candle is accepted only when `x == true`. **No open-candle value may ever enter a feature,
  label or prediction input.**
- **UTC everywhere**; `close_at = open_at + interval`, exclusive.
- **Decimal, never float**, for all prices and volumes; stored at full source precision.
- **Idempotency and dedupe** on the natural key; re-import of overlapping ranges must be a no-op, not a duplicate.
- **OHLC sanity**: `high >= max(open, close)`, `low <= min(open, close)`, `volume >= 0`.
- **Data lineage**: every row records its `source` (`historical_zip` | `rest` | `ws`), ingest time and the fetch
  window it came from, so any bar can be traced to the request that produced it.
- **Append-only corrections**: exchange corrections create a revision; historical prediction inputs are never
  silently rewritten. Clarified in QTRS-P4-001/SIMPLE-REST/r2: a stored row is compared **by value**, so an
  identical re-import is a no-op while a *changed* source value is a revision, never a "duplicate". Where the
  approved schema cannot hold a revision — currently the derived open-interest aggregates — the run **fails
  closed** and reports the limitation instead of overwriting history or claiming success. See
  `docs/PHASE4_SIMPLE_REST_BACKFILL.md` §11.

### 3.4 Reliability requirements, grounded in the published API constraints
Verified from the Binance WebSocket documentation (cited §6):
- **Connection lifetime:** *"A single connection to stream.binance.com is only valid for 24 hours; expect to be
  disconnected at the 24 hour mark."* ⇒ the collector must treat a daily reconnect as **normal**, not an error, and
  schedule it rather than be surprised by it. A `serverShutdown` event precedes shutdown.
- **Keepalive:** the server pings every 20 s and *"if the WebSocket server does not receive a `pong frame` back …
  within a minute the connection will be disconnected"* ⇒ the client must answer pings with the ping's payload.
- **Message rate limit:** *"WebSocket connections have a limit of 5 incoming messages per second"*, counting PING,
  PONG and control frames; exceeding it disconnects, and *"IPs that are repeatedly disconnected may be banned."*
  ⇒ no chatty control traffic, no reconnect storms.
- **Connection attempts:** *"There is a limit of 300 connections per attempt every 5 minutes per IP"* ⇒ reconnect
  with exponential backoff and jitter, with a cap.
- **Streams per connection:** *"A single connection can listen to a maximum of 1024 streams"* ⇒ four streams
  (2 symbols × 2 intervals) fit in **one** connection; no need to fan out.
- **Cadence, with the upstream inconsistency recorded:** the page's **normative update-speed line** states
  *"1000ms for `1s`, 2000ms for the other intervals"*, while its surrounding prose elsewhere describes kline updates
  as arriving **every second**. The two statements conflict **in the upstream document itself**; I take the explicit
  update-speed line as normative and treat **neither** as an arrival guarantee. **This has no effect on correctness:**
  acceptance depends solely on `x == true`, never on arrival cadence, so a faster or slower stream changes only how
  many open-candle updates are discarded.
- **Market-data-only endpoints:** `data-api.binance.vision` (REST) and `data-stream.binance.vision` (WS) *"do not
  require any authentication (i.e. The API key is not necessary) and serve only public market data"*, and
  *"User Data Streams **cannot** be accessed through this URL."* ⇒ **proposed default**: use these hosts, so the
  collector holds **no API credentials at all**. This is a security simplification worth having.

Derived requirements: **gap detection** against the expected 15m/1h grid; **automatic REST gap-fill** after any
reconnect or restart; **restart recovery** that resumes from the last stored closed bar; **replay** of a stored range
producing byte-identical results; and **explained gaps** — a recorded reason per missing bar, never a silent hole.

### 3.5 Explicitly out of scope for Phase 4
No indicators, no features, no labels, no ML, no news integration, no predictions, no trading of any kind, no live
trading flag change, no dashboard work.

## 4. Proposed measurable exit gates and tasks

### 4.1 Gates (recommendations requiring Owner approval; thresholds are proposals, not facts)
| # | Gate | Proposed measure |
|---|---|---|
| G1 | Idempotent import | re-running any backfill range changes **0** rows and inserts **0** duplicates |
| G2 | Grid completeness | for each symbol/timeframe over the approved lookback, **0** unexplained missing bars; every gap has a recorded reason |
| G3 | Closed-candle purity | **0** stored bars with `x == false` provenance; an automated check asserts it |
| G4 | Reconnect resilience | a forced disconnect and a forced process kill both end with the grid complete after automatic gap-fill, with no duplicates |
| G5 | Replay determinism | replaying a fixed stored range reproduces identical bytes/rows |
| G6 | Cross-source agreement | **measure first, then the Owner decides the policy** — see §4.2a. No unconditional exactness is asserted as achievable |
| G7 | Rate-limit discipline | no ban, no rate-limit error, and reconnects observe backoff under a simulated flap |
| G8 | Lineage | every row resolves to source + fetch window; spot-checked by the Reviewer |
| G9 | Independent review | Phase 4 review **PASS** on its own evidence |

### 4.2 Proposed bounded initial lookback (recommendation only)
**Start small and prove the mechanics**, rather than importing years on the first pass: e.g. **90 days of 15m and 1h
for both symbols**, then extend under a separate decision once G1–G8 hold. I deliberately make **no claim** about
what history Binance actually has for either symbol, or about data quality — that must be measured, not assumed.

### 4.2a Proposed G6 reconciliation policy (replaces an unconditional "agree exactly")

I do **not** assert that archive, REST and WS bars for the same key will agree exactly — that depends on upstream
behaviour I have not measured and must not presume. Proposed policy instead:

1. **Measure before deciding.** Over an approved overlapping window, record every discrepancy per source pair: how
   many keys differ, which fields, and by how much.
2. **Report, then the Owner sets the tolerance — before acceptance, not after a failure.** If and only if
   discrepancies exist, the Owner decides whether any tolerance is acceptable, for which fields, and with what
   bound. No tolerance exists by default.
3. **Never relax a threshold quietly.** A discrepancy found after a tolerance is set reopens the Owner decision; it
   is not absorbed by widening the bound, and the measurement report stays in the evidence pack either way.
4. **Exactness stays mandatory where the data contract already demands it**: prices and volumes are compared as
   **exact decimals** (no float rounding, no epsilon), the key `(exchange, symbol, timeframe, open_at)` must match
   exactly, and OHLC sanity plus `close_at = open_at + interval` remain hard invariants.
5. A source that cannot be reconciled within the Owner-approved policy is **excluded with its reason recorded**,
   rather than silently averaged or preferred.

### 4.3 Task outline (no work started)
1. Asset registry + config for the second symbol (**Owner decision first**).
2. Migration for market-data tables/indexes if the existing Phase 1 schema does not already cover them — **to be
   verified before proposing any migration**; none is written here.
3. Historical archive importer with checksum verification and idempotent upsert.
4. REST backfill/gap-repair client with pagination, retry and rate-limit budget.
5. WS closed-candle collector: one connection, four streams, pong keepalive, scheduled 24 h reconnect, backoff.
6. Gap detector + reconciler + explained-gap ledger.
7. Replay/fixture harness and the G1–G8 checks as tests.
8. Observability: lag, gap count, reconnects, rows ingested, last closed bar per symbol/timeframe.
9. Phase 4 evidence pack + independent review.

## 5. Neon PostgreSQL + cloud backend — **planning only**

No account, project, branch, region, plan, deployment, migration or data copy exists or is proposed to be created
here. **No provider commitment.** Everything below is design analysis against published documentation.

### 5.1 Unchanged architecture
Keep the **modular monolith in Go**. Cloud deployment is a **packaging and connectivity** question, not an
architectural one; no microservices, no new runtime language, no new dependency is proposed.

### 5.2 Pooled vs direct connections — the decisive constraint
**Provenance of every figure and list in this section: the Neon connection-pooling page as of its own
`updatedOn` of 2026-11-26T17:18:03.547Z (re-fetched to resolve this point). Provider documentation changes; these are
dated reference values and examples, not guarantees, and must be re-verified before any acceptance.**

Neon's documentation distinguishes a direct host from a pooled one — *"The pooled hostname ends in `-pooler`"* — with
PgBouncer in **transaction** mode. The page's list of what is *"not supported on pooled connections"* is, verbatim:
`SET`/`RESET` (session variables); `LISTEN`/`NOTIFY`; **`WITH HOLD CURSOR`**; `PREPARE`/`DEALLOCATE` (SQL-level
prepared statements); temporary tables with `PRESERVE`/`DELETE ROWS`; **`LOAD` statement**; and **session-level
advisory locks**. The page adds *"For the complete list, see the PgBouncer features documentation"*, so **even this
list is not exhaustive**. It also warns that `SET search_path` can leak across clients. The docs direct:
*"Use a direct connection for schema migrations, `pg_dump`, logical replication, and queries that depend on SET,
LISTEN/NOTIFY, or session-level state."*

**Consequences for QTRS:**
- **Migrations must use the direct (unpooled) DSN.** Non-negotiable.
- Anything relying on **session-level advisory locks must use the direct DSN** — or not run against a pooled
  endpoint at all.
- **The existing test advisory-lock isolation guards must stay on the local dedicated approved disposable target.
  They must never be pointed at a Neon production endpoint**, pooled or direct. That is a hard rule in this plan, and
  it matters doubly because transaction pooling would silently break session-lock semantics.
- Normal collector read/write traffic can use the pooled DSN. **Dated reference figures, not guarantees** (same
  2026-11-26 page): the pooler *"accepts up to 10,000 connections"*; `default_pool_size` is `0.9 × max_connections`;
  and *"Postgres caps the number of connections based on available RAM. In Neon, that cap is `max_connections`,
  which scales with compute size"* — tabulated **per compute size**, e.g. 112 at 0.25 CU (1 GB), 450 at 1 CU (4 GB),
  up to *"For compute sizes 9 CU and above, `max_connections` is capped at 4000 regardless of RAM size"*. Seven
  connections are reserved for the Neon superuser account. **These are examples of the published table, dependent on
  a compute size we have not chosen; nothing here is a committed limit for QTRS.**
- **Connection budget to design, not assume:** a single always-running collector needs only a handful of
  connections; the budget must be written down per environment and enforced in the pool config.

### 5.3 Always-running collector vs serverless
The WS collector is a **long-lived process**: it must hold a socket, answer pings within a minute, and reconnect on
the documented 24 h boundary. That is **incompatible with a request-scoped serverless function**. Options to decide
later: a small always-on container/VM for the collector with the rest of the backend wherever convenient, or a
scheduled REST-only collector (simpler, higher latency, more gap-fill work, loses the closed-candle stream's
timeliness). **No option is selected here.** Separately, a compute that scales to zero would drop the stream, so any
scale-to-zero behaviour must be checked against the collector's needs before adoption.

### 5.4 Security
- **TLS is mandatory:** *"Neon requires that all connections use SSL/TLS encryption"*, and *"Neon supports the
  `verify-full` SSL mode for client connections"* — **`verify-full` is what this plan proposes**, so the server
  certificate and hostname are both verified. In transit, *"encryption is enforced using TLS 1.2/1.3"*; at rest,
  *"All customer and sensitive data is encrypted using AES-256 encryption at rest."*
- **Least privilege:** a dedicated Postgres role for the collector with only the privileges it needs on the
  market-data objects — no superuser, no DDL at runtime (DDL belongs to the migration role on the direct DSN). Note
  that the "least-privilege" language in Neon's security page refers to Neon's own staff IAM access, not to customer
  roles, so our role design is **our** responsibility.
- Neon states a **60-bit entropy password requirement** for Postgres roles, and that **IP allowlisting** is available
  on a paid plan tier — recorded as a fact about the product, **not** as a purchase recommendation.
- **No credential, DSN or token may be committed.** Environment-separated DSNs by name only
  (`local_dev`, `local_test_disposable`, `cloud_market`), values supplied at runtime from the existing secrets
  mechanism.

### 5.5 Backups, recovery, observability, health
- Neon's security overview states customer data backups are in versioned cloud object storage and *"is retained for
  30 days"*. It does **not** name point-in-time restore or history retention, **so I do not claim those** — they must
  be verified on the product's own feature pages before any acceptance.
- Required before any cloud use, regardless of provider: a **tested restore** (not just a backup setting), a written
  RPO/RTO, and an independent copy of anything irreplaceable.
- Observability to define: ingest lag per symbol/timeframe, gap count, reconnect count, rows/minute, last closed bar,
  connection-pool saturation, error classes. Health endpoint must report the collector's stream state, not just
  process liveness.
- **Reconnect/secrets/health behaviour must be specified and tested locally first**, against the local Compose
  database, before any cloud endpoint is used.

### 5.6 Local environments stay exactly as they are
The local Docker Compose development database and the **local disposable test database with its existing identity and
approval guards remain unchanged and remain the only target for guarded tests.** Cloud is **additive and optional**.
No test is to be repointed at a cloud endpoint.

### 5.7 Staged acceptance before any cloud use (proposed)
S1 local-only Phase 4 passes G1–G9 → S2 schema applied to an **empty non-production** cloud branch over the direct
DSN, migrations only → S3 read-only connectivity + `verify-full` + connection-budget check from the app → S4 shadow
collection into cloud for a bounded window, compared against local → S5 restore drill proven → S6 Owner decision to
make cloud authoritative. **Each stage is a separate approval.**

## 6. Sources consulted (fetched for this plan; quotes above are from these pages)
- Neon — connection pooling: `https://github.com/neondatabase/website/blob/main/content/docs/connect/connection-pooling.md`
- Neon — security overview: `https://github.com/neondatabase/website/blob/main/content/docs/security/security-overview.md`
- Binance — WebSocket streams: `https://github.com/binance/binance-spot-api-docs/blob/master/web-socket-streams.md`
- Binance — market-data-only endpoints: `https://github.com/binance/binance-spot-api-docs/blob/master/faqs/market_data_only.md`

Pages were read for this plan's technical constraints. **Nothing about actual market-data availability, history
depth, data quality, cost, region or retention pricing is asserted as fact.**

## 7. Owner decisions required before any Phase 4 work

| # | Decision | Default if undecided |
|---|---|---|
| D1 | Adopt the dependency exception (Phase 4 without Phase 3 acceptance) with the five conditions in §2? | No — roadmap order stands |
| D2 | Approve the second symbol **SOLUSDT** and its registry entry? | No — BTCUSDT remains the only enabled symbol; no SOLUSDT entry is created |
| D3 | Approve the bounded initial lookback (proposal: 90 days) and the G1–G9 gates/thresholds? | No — nothing imported |
| D4 | Pursue cloud at all, and if so commit to a provider (Neon or otherwise)? | No — local only, no provider |
| D5 | Collector shape: always-on process vs scheduled REST-only? | Undecided — no deployment |
| D6 | Cost, region and retention choices; paid tiers such as IP allowlisting | Undecided — nothing purchased |
| D7 | Authorize Phase 4 **implementation** (this document authorizes none) | No |
| D8 | Separately: resume Phase 3, and the token-artefact handling in `docs/TOKEN_ARTEFACT_HANDLING_PROPOSAL.md` | No — Phase 3 stays paused |

Until each is decided, this document remains **PROPOSED / IMPLEMENTATION_NOT_AUTHORIZED**.
