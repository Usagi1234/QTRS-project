# Database Design — QTRS

Database: PostgreSQL  
Timestamps: `timestamptz` (UTC storage)  
Money/prices: `numeric`

**Status:** Bootstrap + Phase 2 intel tables + Phase 3 outbox DDL are on disk.  
**On disk today:** `migrations/sql/0001_phase0_init.sql` (`schema_meta`, `worker_heartbeats`), `migrations/sql/0002_news_intelligence.sql` (intel raw/report/item/link tables), and `migrations/sql/0003_notification_outbox.sql` (durable Discord outbox; **not applied** until authorized migrate).  
The migrator also maintains bookkeeping table `schema_migrations` (`version`, `checksum`, `applied_at`). Phase 1 foundation SQL and migration 0002 checksums remain unchanged.

## 1. Existing bootstrap tables

### schema_meta
Key/value schema configuration such as timezone flags and `live_trading_enabled`.

### worker_heartbeats
`worker_name`, `mode`, `started_at`, `last_seen_at`, `metadata`.

### schema_migrations
Applied migration versions and SHA-256 checksums. Re-apply is a no-op; checksum mismatch is rejected. Failures roll back the migration transaction.

## 2. Phase 2 intel tables (implemented)

See migration `0002_news_intelligence.sql` for exact DDL. Summary:

### openbot_intel_raw_reports / openbot_intel_reports / openbot_intel_items / openbot_intel_item_report_links
- Raw table is append-only with unique `payload_sha256`
- Normalized report unique on `report_id` and `raw_report_id`
- Items primary key `(event_id, revision_no)` with content hash; identical content links lineage without new revision
- CHECK: `feature_ready=true` requires non-null `received_at` (N1) plus verification gates
- Links table records raw/report lineage when unchanged items reappear across reports

## 3. Planned later domain tables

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

### notification_outbox (Phase 3 — migration 0003)
- Unique `event_key` (e.g. `discord:item_verified:{event_id}:{revision_no}`)
- `channel`, `payload_redacted` JSONB (sanitized; no raw bodies/secrets)
- status/attempts/next_attempt_at/lease_owner/lease_until/fence_token/acknowledgment/message_id/sent_at/last_error
- Dispatch disabled by default; claim uses `SKIP LOCKED`
- Acceptance-test rows use `channel=discord_acceptance_test`; before external POST, status→`unknown` with `acknowledgment=acceptance_consumed` and fence bump (existing columns only; no DDL change). Claim skips consumed rows.

### Deduplication behavior (persistent)
- Insert path keyed by `event_id` + content hash
- Identical hash → lineage link / idempotent no-op
- Changed hash → new `revision_no`
- Feature builders reference `(event_id, revision_no)` explicitly

## 4. Relationships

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

## 5. Integrity rules
- Foreign keys for ledger/settlement/outbox where applicable
- Candle upserts idempotent; preserve unique `(exchange, symbol, timeframe, open_at)` when additional assets are enabled later
- Features/predictions must resolve to candles whose symbol matches the model/experiment asset scope (no silent cross-asset joins)
- Outcomes settle once per prediction
- Outbox `event_key` unique per logical event
- Raw intel reports append-only; normalized items revisioned, never silently overwritten
- Labels must not be written into intel item tables; features that consume intel must snapshot `event_id`+`revision_no`+`feature_available_at`

## 6. Environments
- Separate `qtrs_dev` and `qtrs_test`
- Migrations must be re-runnable
- **Local ports (Phase 1 evidence):** Compose maps container `5432` to loopback host `POSTGRES_HOST_PORT` (Compose default remains `5433`). Reviewer/Developer migrate/serve/doctor used existing host Postgres at `127.0.0.1:5433`. Compose persistence was demonstrated on `127.0.0.1:55433` when host `5433` was already occupied. `DATABASE_URL` / `TEST_DATABASE_URL` must match the chosen host port; do not start conflicting Compose on an occupied port. See README local bring-up modes.
- **Test isolation (QTRS-P2-001/r3):** shared `internal/testdb` guard requires `DATABASE_URL`, `TEST_DATABASE_URL`, and explicit `QTRS_TEST_DB_APPROVED_IDENTITY`. A database-name suffix and matching environment identity alone are never write authorization. Non-mutating rejection runs first; migrate/`TRUNCATE`/integration sessions also require a provisioning-owned `qtrs_isolation.disposable_marker`, reject reserved/`datistemplate` databases, deny runner write privileges on the marker, and hold a database-scoped advisory lock. Tracked `.env.example` leaves approval empty until Owner-approved provisioning (`scripts/provision-test-db.sql`).

## 7. Out of scope notes
- Phase 0 docs-only work must not apply domain migrations
- Phase 2 DDL is migration `0002_news_intelligence.sql` under Owner-approved plan QTRS-P2-001/r1
