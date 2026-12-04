# API / Interface Specification — QTRS

**Status: Phase 1 foundation + Phase 2 intel ingest endpoints are implemented; QTRS-P2-001/r3 isolation remediation is BLOCKED on Owner-approved disposable DB provisioning before independent Reviewer/Owner acceptance.**  
Verify against `cmd/qtrs`, `internal/httpserver`, `internal/intel`, and tests before asserting readiness.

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
| `qtrs migrate [--test-db]` | Apply foundation migrations | Phase 1 | Implemented; `--test-db` refuses targeting `qtrs_dev` |
| `qtrs doctor` | Config, DB, UTC, migration, host tooling checks | Phase 1 | Implemented; non-zero exit on failures |
| `qtrs serve` | HTTP service with graceful shutdown | Phase 1 | Implemented; default `HTTP_ADDR=127.0.0.1:8080` |
| `qtrs worker --mode research` | Research worker | bootstrap / expand per phase | Implemented scaffold |
| `qtrs deliver --upstream/--replay` | Stage+POST spool bytes; `--replay` exact bytes only; `--token` rejected | Phase 3 | Implemented (APR-013 prep); secrets via `--env-file` / env |
| `qtrs slot claim\|show\|mark-staged\|begin-drain\|mark-done\|mark-gap` | Cross-process slot ledger RMW; ULID at claim | Phase 3 | Implemented (APR-013 prep) |
| `qtrs review-revision` | POST RevisionRequest keys to Reviewer origin + `/v1/intel/items/{id}/revisions` | Phase 3 | Implemented (APR-013 prep); `--token` rejected |
| `qtrs import ...` | Candle import | Phase 4 | Planned |
| `qtrs features build ...` | Feature build | Phase 5 | Planned |
| `qtrs backtest ...` | Offline backtest | Phase 6 | Planned |
| `qtrs evaluate ...` | Evaluate run | Phase 9 | Planned |
| `qtrs paper ...` | Paper trading | Phase 11 | Planned |
| `qtrs intel ingest ...` | Authenticated intel ingest CLI helper | Phase 2 | Planned (HTTP path implemented) |

Python (planned):

```bash
python -m research.train --config configs/research.yaml
```

## 2.1 HTTP foundation (`qtrs serve`)

Environment (not loaded from `.env` automatically): `HTTP_ADDR` (default `127.0.0.1:8080`), `HTTP_READ_TIMEOUT`, `HTTP_WRITE_TIMEOUT`, `HTTP_IDLE_TIMEOUT`, `HTTP_SHUTDOWN_TIMEOUT`, `READY_CHECK_TIMEOUT`.

| Endpoint | Behavior |
|---|---|
| `GET /healthz` | Process liveness. HTTP 200 while the server is serving. Does not check PostgreSQL. |
| `GET /readyz` | Readiness. HTTP 200 only when PostgreSQL is reachable within `READY_CHECK_TIMEOUT`, session timezone is UTC, and approved foundation migrations are current. Otherwise HTTP 503 JSON `{status, reason}` without secrets. Migrations are never applied inside readiness. During graceful shutdown, readiness returns 503 `shutting_down`. |

Middleware logs method/path/status/duration only (no request bodies or credentials) and recovers panics with a sanitized 500 response. SIGINT/SIGTERM marks not-ready, drains requests within `HTTP_SHUTDOWN_TIMEOUT`, then closes the DB pool.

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

### OpenBot intel report ingest (Phase 2 — implemented)
**Status: implemented in QTRS-P2-001/r2** (Owner acceptance of Phase 2 still pending after independent Reviewer of r2).

Normative schema (single source): `schemas/news-report.v1.schema.json` (SHA-256 `295bc83e20972dcd5da34cb598579486fabeb52548903ba4c2def36cedeb6757`; instance `schema_version` = `openbot_intel_report.v1`). Deprecated `$ref` stub: `docs/schemas/openbot_intel_report.v1.schema.json`. Runtime Go validation mirrors Draft 2020-12 structural/semantic gates without adding Go schema dependencies; Python `jsonschema` remains the regression suite.

Fixtures: original PoC `fixtures/news/openbot-poc-original.json` (not required to validate); normalized `fixtures/news/openbot-report-v1-valid.json`; `NO_NEW_DATA` `fixtures/news/openbot-report-v1-no-new-data.json`; event-id vectors `fixtures/news/event_id_test_vectors.json`; Phase 2 copies under `fixtures/news/phase2/`.

Producer POST bodies may set `received_at`/`feature_available_at`/`revision_available_at` only to `null`. Backend overwrites trusted timestamps after auth. Authorization is never taken from `producer.role` or body reviewer fields.

#### Authentication and limits
- Header: `Authorization: Bearer <token>`
- Server maps token → `{agent_id, role}` via `QTRS_AUTH_CREDENTIALS` (`agent_id:role:token;...`) with constant-time compare
- Missing/invalid credentials → **401**; insufficient role → **403**
- `Content-Type: application/json` with optional `charset` parameter; else **415**
- Max body `HTTP_MAX_BODY_BYTES` (default **1048576**), enforced while reading (with or without `Content-Length`) → **413**
- Serve fails closed when credentials or assets registry are missing

#### Endpoints
| Method | Path | Authority | Success |
|---|---|---|---|
| `POST` | `/v1/intel/reports` | authenticated producer roles | **201** new commit; **200** idempotent raw retry |
| `POST` | `/v1/intel/items/{event_id}/revisions` | `reviewer` only | **200** retained revision |

Error envelope: `{"error":{"code":"...","message":"...","details":...}}`  
Also used: **400** malformed JSON; **409** conflicting `report_id`; **422** schema/semantic (authenticated bounded invalid bodies are quarantined as raw without normalized rows); sanitized **500**/**503**.

Processing steps:
1. Authenticate; reject oversized/unauthorized bodies without persistence
2. Persist exact raw bytes append-only (`openbot_intel_raw_reports`) when authenticated and within limit
3. Structural/semantic validation + event-id recomputation + asset registry checks
4. Normalize to `openbot_intel_reports` / `openbot_intel_items` with dedupe/revision rules from `DATA_CONTRACT.md`
5. Leave `feature_ready=false` unless Reviewer revision sets it; `feature_available_at=max(received_at, trusted verification time, revision_available_at)` with backend-owned trusted verification time (client `reviewed_at` is untrusted metadata)

#### Example curl (synthetic; local demo tokens only)
```bash
export QTRS_AUTH_CREDENTIALS='agent-producer:chief_analyst:demo-prod-token;agent-reviewer:reviewer:demo-rev-token'
# export DATABASE_URL / LIVE_TRADING_ENABLED=false / HTTP_ADDR as usual
go run ./cmd/qtrs migrate
go run ./cmd/qtrs serve
curl -sS -X POST "$HTTP_ADDR/v1/intel/reports" \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer demo-prod-token' \
  --data-binary @fixtures/news/phase2/valid-report.json
curl -sS -X POST "$HTTP_ADDR/v1/intel/items/v1:sha256:aad82c9e16c371cfc0715de331aa0ffb3b92c12fdc0f7aea94b7f4943645d156/revisions" \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer demo-rev-token' \
  --data '{"verification_status":"VERIFIED","reviewed_at":"2026-11-30T05:00:00Z","feature_ready":true}'
```
Read-only SQL: `fixtures/news/phase2/dbeaver_readonly_verify.sql`.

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

### News item review patch (Phase 2)
`POST /v1/intel/items/{event_id}/revisions` by authenticated **reviewer** role only to set `verification_status`, `verification_qualifier`, `feature_ready`, and related Reviewer fields. Request `reviewed_at` remains untrusted external metadata (must be UTC Z). Backend derives trusted verification time and reviewer identity from the authenticated credential/clock, sets `revision_available_at`, and recomputes `feature_available_at=max(received_at, trusted verification time, revision_available_at)`. Producer tokens receive **403**. Producer ingest cannot create `VERIFIED`/`REJECTED` or trusted review metadata.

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
