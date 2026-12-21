# Accelerated Demo MVP (QTRS-DEMO-MVP-001)

**Status: DEVELOPMENT-APPROVED, NOT ACTIVATED.**
The Owner approved *developing* the MVP-first proposal on 2026-12-11 (card
`f1830318-…`, action `approve_development`). That approval covers writing and
testing the code described here. It does **not** authorize a real Demo order,
a paid model call, a Neon write, or live trading. Each of those needs a
separate Owner decision.

What this document is not: an acceptance. Phase 4 stays **open**, Phase 3 stays
**NOT_READY / PAUSED**, and nothing here is claimed as a phase pass.

## 1. Scope

One Go modular-monolith process, one market, one direction at a time:

| Item | Decision |
| --- | --- |
| Instrument | XAUUSDT USDⓈ-M **TRADIFI_PERPETUAL** (active, sole traded and researched asset). A perpetual future on gold quoted in USDT — not spot gold, not a dated contract. BTCUSDT/`PERPETUAL` stays HISTORICAL read-only with its own units and is never an active fallback. |
| Trading parameters | configurable **experimental defaults**, not a proven strategy |
| Execution plane | **Demo only** (`demo-fapi.binance.com`, `demo-fstream.binance.com`) |
| Public data plane | production public REST/WS, stored separately from Demo quotes and fills |
| Concurrent positions | exactly **1**, counting a pending or partially filled slot; no pyramiding |
| Control surface | Discord `/start`, `/stop`, `/status`, `/close-session`; `discord.control_authorization` selects `owner_user` (default: one Owner id) or `channel_members` (any signed human user of the pinned application + guild + channel) |
| Decision models | GPT proposes, Claude checks (configurable, explicit policy) |
| Live trading | **disabled**; the CLI refuses external execution |

Deferred, explicitly **not** delivered and **not** passed: the full 90-day
backtest, machine learning, the dashboard, native Windows execution and the
cloud backend.

## 2. Capability evidence

The preserved December 11 observation in `artifacts/QTRS-DEMO-MVP-001/r1/demo_diagnosis.json` showed a v3 payload without the capability keys and a v2 response reporting canTrade=true. A missing Go boolean decodes to false. This explains a possible historical false reading. The measured offset was 388 ms and the round trip was 346 ms. The old narrative overstates the evidence. Neither execution permission nor coverage of conditional orders follows from these reads. No repeat probe was made in r2.

## 3. Offline exercise

```sh
go run ./cmd/qtrs-demo run -config configs/demo_mvp.example.yaml -loopback nominal -side short -at 2026-12-11T12:00:00Z
go run ./cmd/qtrs-demo scenarios -config configs/demo_mvp.example.yaml -at 2026-12-11T12:00:00Z
```

The binary uses synthetic bars, a simulated venue, deterministic models and volatile recording. Check individual results, including venue state and audit gaps. A zero suite exit code alone does not establish safety. The example keeps its original configuration identifier for compatibility. No numeric parameter is approved.

## 4. Integration boundary

`internal/mvp.ComposeDemo` assembles the public REST and WebSocket feed, Demo quotes and execution, two HTTP providers, the signed Discord interaction handler and pgx store. Construction performs no external calls. `qtrs-demo serve` is the deployable listener. It is disabled by default and starts only with service bindings (`-bindings`), policy `trading_enabled`, the environment approval and `-activate-demo` all present. `serve -loopback-deps` runs the same listener over fixtures. The listener binds loopback only, with bounded bodies, headers and timeouts; HTTPS ingress is an Owner-provided terminator. Signed commands are answered inside the Discord window even during a cycle; a `/stop` is queued and blocks entries at once. `run` stays fixture-only. An outgoing webhook cannot authorize commands. `control_authorization: channel_members` widens the IDENTITY check only, requires `application_id` and `guild_id` to be pinned, refuses bot identities, and leaves the signature, freshness, channel binding, replay protection and every stage, risk, loss, deadline and budget gate unchanged; approval authority outside the runtime stays the Owner's.

The control loop starts STOPPED. Unknown fills consume the slot. A hard stop must cover the actual position, use the closing direction and match the intended trigger when available. Standard orders and conditional algo orders have distinct reads. Management continues while entries are stopped. The emergency deadline is evaluated on each cycle. It cannot guarantee a fill or a wall-clock response during a transport outage.

The PG draft is additive and excluded from automatic migrations. Local tests run inside rollback transactions. They exercise SQL and recovery reads without proving crash durability. The recording target requires independent host, database, user and port binding, a verified client TLS handshake on the connection itself, and a session time zone set to UTC. A store over a transaction is a non-durable fixture and cannot back a real send; intents commit in their own transaction before any send. Unknown exits, protections and cancels and terminal latches survive a restart and block entries until a complete read resolves them. Model costs use configured upper bounds per reported token. Unknown usage closes paid continuation. External endpoint availability, token pricing and operational deadlines need separate verification.

## 5. Decision and evidence

The r2 final independent review is FAIL (R2-A to R2-G). The current correction is `artifacts/QTRS-DEMO-MVP-001/r3/ACTIVATION_PROPOSAL.md` and `IMPLEMENTATION_DONE.md`, awaiting review. The r1 and r2 reports remain historical. Backfill failures remain open and the archive stays paused. No activation or phase acceptance follows from this correction.

**2026-12-12, r4:** the r3 independent code review is FAIL (six HIGH, R3-01 to R3-06) and activation is NOT_READY. The r4 correction is `artifacts/QTRS-DEMO-MVP-001/r4/IMPLEMENTATION_DONE.md`, awaiting review. The `serve -loopback-deps` path now runs the same production assembly as `ComposeDemo` (signed Demo client, order client, venue, quotes, public market client, runtime, Discord receiver and `DemoProcess.Run`) against a stateful synthetic venue on 127.0.0.1. The r3 report remains historical. No activation or phase acceptance follows.

**2026-12-12, r5:** the r4 independent code review is FAIL (R4-01 HIGH, R4-02 MEDIUM) and activation is NOT_READY. The r5 correction is `artifacts/QTRS-DEMO-MVP-001/r5/IMPLEMENTATION_DONE.md`, awaiting review. `RunService` now closes entry admission the instant shutdown begins, before the interaction listener drains. Cycles still protect, exit and flatten during the drain, and the bounded final safety pass is unchanged. A `/start` arriving during shutdown is refused, and `/status` names the shutdown blocker. Order lookups now reject quantity and status combinations that no real standard order can have: zero original quantity, executed above original, or a status that disagrees with the executed amount. Such answers stay UNVERIFIED. Close-position orders keep their own rules. The r4 report remains historical. No activation or phase acceptance follows.

**2026-12-12, r6:** the r5 independent code review is FAIL (R5-01 HIGH) and activation is NOT_READY. R4-02 is resolved. The r6 correction is `artifacts/QTRS-DEMO-MVP-001/r6/IMPLEMENTATION_DONE.md`, awaiting review. In r5 the service logged "shutdown requested" before closing entry admission, so a blocked log writer could let a new `/start` and entry through after shutdown was seen. `RunService` now closes admission first, for every shutdown cause: a watcher on the shutdown signal, the listener and loop exit paths, and the first line of each shutdown branch, all before any log, callback or drain. Protection, exits, the emergency flatten and the bounded final safety pass are unchanged. No activation or phase acceptance follows.

## Controlled XAU funding amendment · 2026-12-18

QTRS-FUNDING-CONSERVATIVE-001, Owner card 02c108fc-86f9-44c0-88c5-a4df297186f7 action approve_funding. Implementation only. One attended package retains its original manifest, book, clock and all numerical ceilings. This supersedes only the prospective general weight requirement for XAUUSDT GET /fapi/v1/fundingRate on fapi.binance.com with limit 24 and explicit 24h startTime/endTime or demo-fapi.binance.com with limit 64 and no range. General debit remains UNKNOWN, Demo parity UNVERIFIED. No actual aggregate guarantee covering those unknowns. No artificial debit or per-route inference from header changes.

Before opening, pin FundingAcceptance to 2df8959ca47329201b55ec37610a8e79830d154148d0c167f3dc0b4bfda7b78a (approved report), FundingSource to the reviewed current-source manifest, FundingDependencies to the build dependency inventory, FundingEgress to attended evidence of no known competing clients on host/egress and bounded headroom. Verify each file under run/proofs/<digest> against independent review and actual build. Digests check integrity only. Unknown competing load or inability to assess known competitors blocks entry. Other NAT users cannot be ruled out. Never mix this receipt with numeric fundingRate proofs. Without the amendment retain known-charge requirements. Keep other weights including fundingInfo independently evidenced and fresh.

Use one durable rolling budget of 10 attempts in 300 seconds for both routes across all handles and stages. Reserve before dispatch and never refund. Serialize Binance HTTP through the response header observation. Keep unresolved reservations indefinitely. Release completed slots only with both elapsed clocks strictly past 300s, extending retention on restart without an earlier retirement witness. Leave at least six slots before opening for management and recovery. Keep S1 production research and Demo terms/history separate. Never renew old evidence timestamps. Exhaustion stops funding and admission, triggers bounded verified-owned closeout and can end INCOMPLETE. Existing 60 mutation attempts include 12 safety. Preserve all original exposure and expiry limits.

Require normal same-host baseline, valid minute usage and both order counters on POST. Record unexplained usage conservatively. A 429/418 even without Retry-After, missing required telemetry, contradiction or unresolved transport stops Binance HTTP including safety. Preserve native protection, hand unresolved IDs, quantity, protection uncertainty, UTC and counters to the attending operator immediately. Never declare flat from silence. No probe, new book, reset or deadline extension. No other stage authorization changes.

### Controlled XAU funding polling (FC-I1-01, r2)

During the authorized mechanical LONG, SHORT and recovery stages the optional production funding-history observation is explicitly missing. Setup still takes the production sample. Admission and open-position supervision continue using Demo terms and history with their existing freshness checks. At the rolling cap the operator follows the bounded owned close-out procedure. Venue halt takes precedence. The integrated rollback fixture exercises 30-second polling and reconstructs the open episode from its SQL rows.
