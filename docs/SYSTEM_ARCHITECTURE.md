# System Architecture — QTRS

## 1. Overview
QTRS uses a **modular monolith**: Go domain modules in one primary process, PostgreSQL as system of record, Python for ML research, OpenBot agents for planning/review/news, and Discord for research notifications.

Live trading is architecturally disabled (`live_trading.enabled=false`). No real execution adapter exists in current scope.

## 2. High-level diagram

```mermaid
flowchart TD
  A[Binance Public REST / Historical / WS] --> B[Go Collector internal/market]
  B --> C[(PostgreSQL)]
  C --> D[Feature Engine internal/features]
  D --> E[Python research train/infer]
  E --> F[Prediction Registry]
  F --> G[Signal and Risk internal/strategy]
  G --> H[Backtest / Paper Broker]
  F --> I[Outcome Evaluator]
  H --> C
  I --> C
  OB[OpenBot Agents / News Intelligence] --> N[News Ingest untrusted]
  N --> C
  C --> J[Reports / Dashboard web]
  G --> K[Notification Outbox]
  J --> K
  K --> L[Discord Webhook]
```

## 3. Components

| Component | Tech | Role |
|---|---|---|
| CLI / Worker | Go (`cmd/qtrs`) | migrate, doctor, scheduler, research worker |
| Domain modules | Go (`internal/*`) | market, features, prediction, strategy, backtest, paper, evaluation, notification, storage, config, logging |
| Research | Python (`research/`) | training, evaluation, artifacts |
| Database | PostgreSQL | market data, experiments, ledgers |
| Local infra | Docker Compose | Postgres dev/test |
| Dashboard | Next.js (`web/`) | later-phase UI |
| Agent layer | OpenBot | plan, implement, review, collect news |
| Alerts | Discord Webhook | research notifications |

## 4. Target layout

```text
qtrs/
  cmd/qtrs/
  internal/{config,market,storage,features,prediction,strategy,backtest,paper,evaluation,notification,scheduler,logging}
  research/
  migrations/
  configs/
  tests/fixtures/
  artifacts/
  web/
  docs/
  compose.yaml
  AGENTS.md
```

## 5. Critical data-flow rules
- Ingest closed candles only into the prediction pipeline
- Feature joins across timeframes may use only already-closed bars as of time `t`
- Primary 1h labels created every 15m **overlap**; splits must purge/embargo at least **4 bars** (1h) / **16 bars** (4h) / **1 bar** (15m)
- News features may use only Reviewer-approved items with `feature_ready=true` and `feature_available_at <= as_of`, where availability is `max(received_at, trusted verification time, revision_available_at)` and trusted verification time is backend-owned
- Predictions settle idempotently once at `target_at`

## 6. Runtime modes

| Mode | Behavior |
|---|---|
| research worker | Heartbeats and research jobs; no real orders |
| backtest | Offline historical simulation |
| paper | Virtual capital only |
| live | Disabled until a separate approved program |

## 7. Asset configuration (planned; not implemented in Phase 0)
Centralized asset registry (documented target path: `configs/assets.yaml`) is the **authoritative** source of asset definitions:

| Field (planned) | Purpose |
|---|---|
| `exchange` | e.g. `binance_public` |
| `market_type` | e.g. Spot |
| `symbol` | e.g. `BTCUSDT` |
| `base` / `quote` | e.g. BTC / USDT |
| `enabled` | Only Owner-approved assets may be `true`; initially only `BTCUSDT` |
| `timeframes` | Allowed candle intervals for that asset |
| `news_keywords` / `aliases` | Asset-specific news matching aids |

`configs/research.yaml` must **reference** the enabled asset from the registry (or duplicate only a pointer such as `market.asset_id` / `market.symbol` that resolves to the registry). It must not maintain a conflicting independent symbol list.

Reusable Go/Python modules take asset identifiers from configuration — never embed a single hard-coded symbol in shared business logic. Enabling another asset requires explicit Owner approval; live trading remains disabled.

Phase 0 documents this plan only. Do **not** create `configs/assets.yaml` or other new runtime config files during Phase 0 documentation tasks.

## 8. Architecture decisions
- No microservices in early research
- Postgres outbox before external queues
- Optional later inference HTTP service if live-research latency requires it
- Dashboard must not block data/model phases
- Multi-asset ready by configuration and identity lineage; single enabled asset until Owner approval

## 9. Risks to watch
- Look-ahead via timeframe joins or news timestamps
- Mixing direction labels with economic outcomes
- Secrets leaking into git or Discord payloads
- Drift between docs and existing bootstrap code — docs win until an implementation phase is approved
- Cross-asset contamination (joining features/labels/models across symbols without explicit scope)
- Conflicting asset definitions across config files
