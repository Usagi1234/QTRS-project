# API / Interface Specification — QTRS

**Status: proposed / planned.**  
This document describes target interfaces. It does **not** claim every command or endpoint exists in code today. Verify against `cmd/qtrs` and tests before asserting readiness.

## 1. External market inputs

### Historical
- Binance public data archives for BTCUSDT Spot `15m` / `1h`

### REST backfill (planned usage)
- Public klines endpoint with `symbol`, `interval`, `startTime`, `limit`
- Must paginate and upsert idempotently

### WebSocket (planned usage)
- Public kline streams
- Prediction pipeline consumes closed candles only

## 2. Target CLI (`qtrs`)

| Command | Purpose | Expected phase | Readiness note |
|---|---|---|---|
| `qtrs migrate` | Apply migrations | bootstrap / ongoing | Verify in `cmd/qtrs` before relying on it |
| `qtrs doctor` | Environment checks | bootstrap / ongoing | Verify in `cmd/qtrs` before relying on it |
| `qtrs worker --mode research` | Research worker | bootstrap / expand per phase | Verify in `cmd/qtrs` before relying on it |
| `qtrs import ...` | Candle import | Phase 4 | Planned |
| `qtrs features build ...` | Feature build | Phase 5 | Planned |
| `qtrs backtest ...` | Offline backtest | Phase 6 | Planned |
| `qtrs evaluate ...` | Evaluate run | Phase 9 | Planned |
| `qtrs paper ...` | Paper trading | Phase 11 | Planned |
| `qtrs intel ingest ...` | Authenticated intel ingest | Phase 2 | Planned |

Python (planned):

```bash
python -m research.train --config configs/research.yaml
```

## 3. Logical internal records (proposed JSON)

### Prediction
```json
{
  "model_id": "string",
  "symbol": "BTCUSDT",
  "timeframe": "15m",
  "candle_open_at": "RFC3339",
  "horizon": "1h",
  "p_up": 0.0,
  "selected": false,
  "feature_version": "v0",
  "label_version": "v0"
}
```

Values above are schema examples, not measured results.

### OpenBot intel report ingest (proposed backend)
**Status: proposed.** No backend ingestion exists yet (PoC gap). Do not claim an endpoint is live.

Normative schema (single source): `schemas/news-report.v1.schema.json` (SHA-256 `295bc83e20972dcd5da34cb598579486fabeb52548903ba4c2def36cedeb6757`; instance `schema_version` = `openbot_intel_report.v1`). Deprecated `$ref` stub: `docs/schemas/openbot_intel_report.v1.schema.json`.

Fixtures: original PoC `fixtures/news/openbot-poc-original.json` (not required to validate); normalized `fixtures/news/openbot-report-v1-valid.json`; `NO_NEW_DATA` `fixtures/news/openbot-report-v1-no-new-data.json`; event-id vectors `fixtures/news/event_id_test_vectors.json`.

Producer POST bodies may set `received_at`/`feature_available_at`/`revision_available_at` only to `null`. Backend overwrites trusted timestamps after auth.

Planned CLI/API surface:
- `qtrs intel ingest --file report.json` (Phase 2 — authenticated news intelligence ingest; not Phase 1 foundation)
- Optional HTTP: `POST /v1/intel/reports` with body = `openbot_intel_report.v1` envelope

Processing steps (logical):
1. Persist raw payload append-only (`openbot_intel_raw_reports`)
2. Validate against JSON Schema for declared `schema_version` (reject drift / unknown versions)
3. Require `schema_version` + per-item `event_id`
4. Normalize to `openbot_intel_items` with dedupe/revision rules from `DATA_CONTRACT.md`
5. Leave `feature_ready=false` unless Reviewer authority sets it with timestamps

Validation failures → quarantine raw row; return structured error (`missing_schema_version`, `missing_event_id`, `schema_drift`, `overlapping_fields`, `string_too_long`).

### Compact intel envelope (agent → QTRS)
See full rules in `DATA_CONTRACT.md` §7. Required shape:

```json
{
  "schema_version": "openbot_intel_report.v1",
  "report_id": "01HQTRS00NEWS0PQC000000001",
  "produced_at": "2026-11-30T12:00:00Z",
  "producer": {"agent_id": "string", "role": "chief_analyst"},
  "asset": "BTCUSDT",
  "as_of": "2026-11-30T12:00:00Z",
  "status": "OK",
  "items": [{
    "event_id": "v1:sha256:29c114c342bbd91a6f3fb6c4ca6ac69de929dd01bd44dae8981430a428ce5916",
    "verification_status": "UNVERIFIED",
    "verification_qualifier": null,
    "feature_ready": false,
    "direction": "BEARISH",
    "sentiment_score": -0.3,
    "impact_score": 0.35,
    "relevance_score": 0.2,
    "impact_direction_by_horizon": {"15m": "NEUTRAL", "1h": "NEUTRAL", "4h": null, "24h": "BEARISH"},
    "impact_magnitude_by_horizon": {"15m": 0.1, "1h": 0.2, "4h": null, "24h": 0.4},
    "affected_assets": ["BTC"],
    "uncertainty": 0.4,
    "observed_at": "2026-11-30T11:55:00Z",
    "received_at": null,
    "title": "Example headline",
    "language": "en",
    "feature_available_at": null,
    "backfill_excluded": false,
    "trading_signal": null
  }]
}
```

Example values are illustrative only. Prefer the normalized fixtures for schema checks; the archived original PoC must not be altered to pass validation.

Token-efficiency requirements for producers:
- No extra narrative keys in the JSON body
- Bounded strings; long evidence stays in raw storage
- Enums instead of adjective phrases
- `NO_NEW_DATA` uses empty `items`

### News item review patch (proposed)
`POST /v1/intel/items/{event_id}/revisions` by Reviewer role only to set `verification_status`, `verification_qualifier`, `reviewed_at`, `feature_ready`, and related Reviewer fields. Backend sets `revision_available_at` and recomputes `feature_available_at` from trusted `received_at`/`reviewed_at` after validation.

Score ranges when present: `sentiment_score` in [-1, 1]; `impact_score`, `relevance_score`, `uncertainty`, and magnitude horizons in [0, 1]; direction horizons use enums, not free text.

## 4. Discord webhook output
- Setup guide: `DISCORD_WEBHOOK_SETUP.md`
- `POST` JSON `{ "content": "..." }`
- Never commit real webhook URLs
- Production path uses outbox in the notification phase
- Redact secrets and raw news bodies before Discord content is composed

## 5. Dashboard HTTP API
Deferred. No public HTTP surface is required to close Phase 0 documentation.

## 6. Readiness rule
An interface is “ready” only after the approved implementation phase, relevant tests/fixtures, and no open CRITICAL timing/data-integrity findings from Reviewer.
