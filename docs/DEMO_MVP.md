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
| Instrument | BTCUSDT USDⓈ-M **PERPETUAL** |
| Execution plane | **Demo only** (`demo-fapi.binance.com`, `demo-fstream.binance.com`) |
| Public data plane | production public REST/WS, stored separately from Demo quotes and fills |
| Concurrent positions | exactly **1**, counting a pending or partially filled slot; no pyramiding |
| Control surface | Discord `/start`, `/stop`, `/status`, `/close-session`, Owner-scoped |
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

`internal/mvp.ComposeDemo` assembles the public REST and WebSocket feed, Demo quotes and execution, two HTTP providers, the signed Discord interaction handler and pgx store. Construction performs no external calls. The CLI rejects external runs. Deployment still needs explicit service bindings and TLS hosting for incoming interactions. An outgoing webhook cannot authorize commands.

The control loop starts STOPPED. Unknown fills consume the slot. A hard stop must cover the actual position, use the closing direction and match the intended trigger when available. Standard orders and conditional algo orders have distinct reads. Management continues while entries are stopped. The emergency deadline is evaluated on each cycle. It cannot guarantee a fill or a wall-clock response during a transport outage.

The PG draft is additive and excluded from automatic migrations. Local tests run inside rollback transactions. They exercise SQL and recovery reads without proving crash durability. The recording target requires independent host, database, user and port binding, verified TLS and UTC. Model costs use configured upper bounds per reported token. Unknown usage closes paid continuation. External endpoint availability, token pricing and operational deadlines need separate verification.

## 5. Decision and evidence

See `artifacts/QTRS-DEMO-MVP-001/r2/ACTIVATION_PROPOSAL.md` and `IMPLEMENTATION_DONE.md`. The earlier report remains historical. Backfill failures remain open and the archive stays paused. No activation or phase acceptance follows from this correction.
