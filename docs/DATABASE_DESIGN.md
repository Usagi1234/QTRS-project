# Database Design — QTRS

Database: PostgreSQL  
Timestamps: `timestamptz` (UTC storage)  
Money/prices: `numeric`

**Status:** Domain tables below are **logical / proposed** design for later approved implementation phases.  
**On disk today:** `migrations/sql/0001_phase0_init.sql` provides bootstrap tables only (`schema_meta`, `worker_heartbeats`).

## 1. Existing bootstrap tables

### schema_meta
Key/value schema configuration such as timezone flags and `live_trading_enabled`.

### worker_heartbeats
`worker_name`, `mode`, `started_at`, `last_seen_at`, `metadata`.

## 2. Planned domain tables

### candles
- Unique `(exchange, symbol, timeframe, open_at)`
- OHLCV + `close_at` + `source` + `ingested_at`
- Index: `(symbol, timeframe, open_at DESC)`

### features
- Unique `(candle_id, feature_version)`
- `values` JSONB + `feature_available_at`

### models
- `artifact_hash`, `trained_until`, `feature_version`, `label_version`, metadata
- Training window fields: `train_start`, `train_end`, `validation_start`, `validation_end`, `final_test_start`, `final_test_end`
- **Asset scope (required):** store `exchange`, `symbol` (and timeframe/horizon scope as applicable). A model is valid only for its recorded asset scope unless re-validated.

### predictions
- Unique `(model_id, candle_id)`
- `p_up`, `selected`, `predicted_at`, `target_at`, `reference_price`
- Candle FK must match the model's asset scope (no cross-symbol predictions)

### outcomes
- `prediction_id` PK/FK; single settlement row

### experiments
- hashes, `commit_sha`, metrics JSONB, timestamps
- **Asset scope (required):** `exchange`, `symbol`, primary timeframe/horizon; metrics are interpreted only within that scope

### backtest_runs (planned)
- Record `exchange`, `symbol`, timeframe, model/experiment references, fee/slippage config hashes
- Results are asset-specific; do not aggregate across symbols as if they were one market without an explicit multi-asset protocol

### experiment_trials
- `experiment_id`, `trial_no`, `hypothesis_note`, `params` JSONB, `status`, `metrics` JSONB, `created_at`
- Logs every threshold/model/filter attempt, including abandoned trials (supports multiple-testing control)

### paper_accounts / paper_orders / paper_fills / equity_snapshots
- Virtual ledger with transactional consistency
- Store FX fields used at account start (`fx_pair=USDTTHB`, rate, as_of, source)

### notification_outbox
- Unique `event_key`
- status/attempts/next_attempt_at/sent_at/last_error

### openbot_intel_raw_reports
- `raw_report_id` PK
- `received_at` timestamptz NOT NULL
- `producer_agent_id`, `producer_role`
- `content_type` (`application/json` \| `text/plain`)
- `payload` BYTEA/TEXT NOT NULL (exact original bytes/text)
- `payload_sha256` UNIQUE NOT NULL
- `parse_status` (`pending` \| `accepted` \| `quarantined`)
- `schema_version_detected` text null
- Purpose: append-only raw OpenBot PoC/report capture before normalization

### openbot_intel_reports
- `report_id` PK
- `schema_version` NOT NULL (e.g. `openbot_intel_report.v1`)
- `raw_report_id` FK → raw table
- `produced_at`, `as_of`, `asset`
- `status` (`OK` \| `NO_NEW_DATA`)
- `overall_uncertainty` numeric null
- Unique `(raw_report_id)` when one normalized report per raw blob

### openbot_intel_items (canonical table name; formerly also called `news_items`)
- Primary key: `(event_id, revision_no)`
- `event_id` NOT NULL (article identity `v1:sha256:…`; indexed)
- `event_cluster_id` text null (Reviewer cross-source cluster)
- `revision_no` INT NOT NULL DEFAULT 1
- `report_id` FK
- `schema_version` NOT NULL
- `source`, `url`, `published_at`, `published_at_confidence`
- `observed_at` timestamptz null (producer-reported)
- `received_at` timestamptz **null until backend assigns**; never copy `observed_at`
- `reviewed_at`, `reviewer`
- `revision_available_at` timestamptz null (backend-set per revision)
- `title`, `body`, `ai_summary`, `language`
- `verification_status` (`UNVERIFIED`|`VERIFIED`|`REJECTED`)
- `verification_qualifier` (`FULL`|`PARTIAL`|`SOURCE_LIMITED`| null; only with VERIFIED)
- `feature_ready` boolean NOT NULL DEFAULT false
- `direction` (`BULLISH`|`BEARISH`|`NEUTRAL`|`UNKNOWN`)
- `sentiment_score` numeric null check [-1,1]
- `impact_score` / `relevance_score` numeric null check [0,1]
- `impact_direction_by_horizon` JSONB null (direction enums)
- `impact_magnitude_by_horizon` JSONB null (0..1)
- `affected_assets` JSONB null
- `uncertainty` numeric null check [0,1]
- `counter_evidence`, `opposing_evidence` JSONB null, `priced_in`, `priced_in_assessment`, `event_category`
- `feature_available_at` null unless `feature_ready=true` (backend-set)
- `backfill_excluded` boolean NOT NULL DEFAULT false
- `source_verification` JSONB null
- `payload_sha256` of normalized item JSON
- Indexes: `(event_id, revision_no DESC)`, `(received_at)`, `(verification_status, received_at)`, `(feature_ready, feature_available_at)`, `(revision_available_at)`, `(report_id)`
- History always retained by revision; feature selection uses `revision_available_at <= as_of`

### Deduplication behavior (persistent)
- Insert path keyed by `event_id` + content hash
- Identical hash → idempotent no-op
- Changed hash → new `revision_no`
- Feature builders reference `(event_id, revision_no)` explicitly

## 3. Relationships

```mermaid
erDiagram
  candles ||--o{ features : has
  models ||--o{ predictions : produces
  candles ||--o{ predictions : on
  predictions ||--o| outcomes : settled_by
  paper_accounts ||--o{ paper_orders : places
  paper_orders ||--o{ paper_fills : filled_by
  paper_accounts ||--o{ equity_snapshots : tracks
  openbot_intel_raw_reports ||--o| openbot_intel_reports : normalizes
  openbot_intel_reports ||--o{ openbot_intel_items : contains
```

## 4. Integrity rules
- Foreign keys for ledger/settlement/outbox where applicable
- Candle upserts idempotent; preserve unique `(exchange, symbol, timeframe, open_at)` when additional assets are enabled later
- Features/predictions must resolve to candles whose symbol matches the model/experiment asset scope (no silent cross-asset joins)
- Outcomes settle once per prediction
- Outbox `event_key` unique per logical event
- Raw intel reports append-only; normalized items revisioned, never silently overwritten
- Labels must not be written into intel item tables; features that consume intel must snapshot `event_id`+`revision_no`+`feature_available_at`

## 5. Environments
- Separate `qtrs_dev` and `qtrs_test`
- Migrations must be re-runnable

## 6. Out of scope for documentation-only work
- Do not apply new domain migrations in Phase 0 docs
- DDL lands in the approved implementation phase
