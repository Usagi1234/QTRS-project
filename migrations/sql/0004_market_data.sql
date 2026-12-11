-- Phase 4 — public market data for Binance USDⓈ-M BTCUSDT PERPETUAL.
--
-- File revision r2 (QTRS-P4-001/r2). The r1 text was never applied to any
-- database, so this revision supersedes it outright rather than adding a new
-- migration: funding events, open-interest observations and open-interest
-- aggregates gained source_event_time_utc, batch_id and as-of indexes so that
-- their provenance matches the candle tables. The r1 file hash recorded in the
-- r1 receipt is therefore DEPRECATED, not overwritten evidence.
--
-- Additive only. Migrations 0001, 0002 and 0003 are not edited and their
-- applied checksums are unaffected. This file creates new objects exclusively.
--
-- Conventions enforced here, not left to application code:
--   * No float/double/real column anywhere: every price, quantity, rate and
--     open-interest value is NUMERIC with an explicit scale.
--   * Every timestamp is TIMESTAMPTZ; storage semantics are UTC.
--   * Candle windows are stored with an EXCLUSIVE close
--     (close_time_exclusive_utc = open_time_utc + timeframe). The venue's
--     inclusive close at open+interval-1ms is normalized once at ingest.
--   * Identity is explicit on every row: exchange, market type, symbol,
--     contract type, series kind, timeframe and environment.
--   * Demo execution data can never be stored as public market history: the
--     environment CHECK on the series table only allows production_public.
--   * Corrections are appended as new revisions; an applied row is never
--     overwritten in place.
--   * Trade candles and mark candles are separate tables, because a mark
--     candle has no traded volume at all.
--   * Open-interest observations are separate from derived aggregates, and
--     both carry an explicit unit.

-- ---------------------------------------------------------------------------
-- Series registry
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS market_series (
    series_id      BIGSERIAL PRIMARY KEY,
    exchange       TEXT NOT NULL CHECK (exchange = 'binance'),
    market_type    TEXT NOT NULL CHECK (market_type = 'futures_usdm'),
    symbol         TEXT NOT NULL CHECK (symbol = 'BTCUSDT'),
    contract_type  TEXT NOT NULL CHECK (contract_type = 'PERPETUAL'),
    series_kind    TEXT NOT NULL CHECK (series_kind IN ('trade', 'mark')),
    timeframe      TEXT NOT NULL CHECK (timeframe IN ('1m', '5m', '15m', '1h', '4h')),
    environment    TEXT NOT NULL CHECK (environment = 'production_public'),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (exchange, market_type, symbol, contract_type, series_kind, timeframe, environment)
);

COMMENT ON TABLE market_series IS
    'Identity registry for public market-data series. environment is restricted to production_public so Demo execution data cannot be recorded as market history.';

-- ---------------------------------------------------------------------------
-- Trade candles (real traded OHLCV)
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS market_trade_candles (
    series_id                 BIGINT NOT NULL REFERENCES market_series (series_id),
    open_time_utc             TIMESTAMPTZ NOT NULL,
    close_time_exclusive_utc  TIMESTAMPTZ NOT NULL,
    revision                  INTEGER NOT NULL DEFAULT 0 CHECK (revision >= 0),
    open_price                NUMERIC(38, 12) NOT NULL CHECK (open_price > 0),
    high_price                NUMERIC(38, 12) NOT NULL CHECK (high_price > 0),
    low_price                 NUMERIC(38, 12) NOT NULL CHECK (low_price > 0),
    close_price               NUMERIC(38, 12) NOT NULL CHECK (close_price > 0),
    base_volume               NUMERIC(38, 12) NOT NULL CHECK (base_volume >= 0),
    quote_volume              NUMERIC(38, 12) NOT NULL CHECK (quote_volume >= 0),
    trade_count               BIGINT NOT NULL CHECK (trade_count >= 0),
    taker_buy_base            NUMERIC(38, 12) NOT NULL CHECK (taker_buy_base >= 0),
    taker_buy_quote           NUMERIC(38, 12) NOT NULL CHECK (taker_buy_quote >= 0),
    is_final                  BOOLEAN NOT NULL,
    provenance                TEXT NOT NULL CHECK (provenance IN ('native', 'derived')),
    source_kind               TEXT NOT NULL CHECK (source_kind IN ('rest_public', 'ws_public', 'archive_public')),
    source_event_time_utc     TIMESTAMPTZ NOT NULL,
    observed_at_utc           TIMESTAMPTZ NOT NULL,
    ingested_at_utc           TIMESTAMPTZ NOT NULL,
    availability_at_utc       TIMESTAMPTZ NOT NULL,
    source_payload_sha256     TEXT NOT NULL,
    batch_id                  TEXT,
    superseded_at_utc         TIMESTAMPTZ,
    PRIMARY KEY (series_id, open_time_utc, revision),
    CHECK (high_price >= low_price),
    CHECK (open_price <= high_price AND open_price >= low_price),
    CHECK (close_price <= high_price AND close_price >= low_price),
    CHECK (close_time_exclusive_utc > open_time_utc),
    CHECK (availability_at_utc >= observed_at_utc)
);

-- One current revision per window; corrections supersede, never overwrite.
CREATE UNIQUE INDEX IF NOT EXISTS market_trade_candles_current_uidx
    ON market_trade_candles (series_id, open_time_utc)
    WHERE superseded_at_utc IS NULL;

CREATE INDEX IF NOT EXISTS market_trade_candles_asof_idx
    ON market_trade_candles (series_id, availability_at_utc, open_time_utc);

COMMENT ON COLUMN market_trade_candles.availability_at_utc IS
    'Earliest as-of time a reader may use this row. Never earlier than observation; derived rows inherit the maximum availability of their sources.';

-- ---------------------------------------------------------------------------
-- Mark price candles (no traded volume exists for a mark series)
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS market_mark_candles (
    series_id                 BIGINT NOT NULL REFERENCES market_series (series_id),
    open_time_utc             TIMESTAMPTZ NOT NULL,
    close_time_exclusive_utc  TIMESTAMPTZ NOT NULL,
    revision                  INTEGER NOT NULL DEFAULT 0 CHECK (revision >= 0),
    open_price                NUMERIC(38, 12) NOT NULL CHECK (open_price > 0),
    high_price                NUMERIC(38, 12) NOT NULL CHECK (high_price > 0),
    low_price                 NUMERIC(38, 12) NOT NULL CHECK (low_price > 0),
    close_price               NUMERIC(38, 12) NOT NULL CHECK (close_price > 0),
    is_final                  BOOLEAN NOT NULL,
    provenance                TEXT NOT NULL CHECK (provenance IN ('native', 'derived')),
    source_kind               TEXT NOT NULL CHECK (source_kind IN ('rest_public', 'ws_public', 'archive_public')),
    source_event_time_utc     TIMESTAMPTZ NOT NULL,
    observed_at_utc           TIMESTAMPTZ NOT NULL,
    ingested_at_utc           TIMESTAMPTZ NOT NULL,
    availability_at_utc       TIMESTAMPTZ NOT NULL,
    source_payload_sha256     TEXT NOT NULL,
    batch_id                  TEXT,
    superseded_at_utc         TIMESTAMPTZ,
    PRIMARY KEY (series_id, open_time_utc, revision),
    CHECK (high_price >= low_price),
    CHECK (open_price <= high_price AND open_price >= low_price),
    CHECK (close_price <= high_price AND close_price >= low_price),
    CHECK (close_time_exclusive_utc > open_time_utc),
    CHECK (availability_at_utc >= observed_at_utc)
);

CREATE UNIQUE INDEX IF NOT EXISTS market_mark_candles_current_uidx
    ON market_mark_candles (series_id, open_time_utc)
    WHERE superseded_at_utc IS NULL;

CREATE INDEX IF NOT EXISTS market_mark_candles_asof_idx
    ON market_mark_candles (series_id, availability_at_utc, open_time_utc);

COMMENT ON TABLE market_mark_candles IS
    'Mark price OHLC. There is deliberately no volume column: mark price klines carry volume-shaped fields at the venue that are NOT traded volume, and storing them would invite fabricated volume.';

-- ---------------------------------------------------------------------------
-- Correction history (append-only; supersession audit)
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS market_candle_corrections (
    correction_id     BIGSERIAL PRIMARY KEY,
    series_id         BIGINT NOT NULL REFERENCES market_series (series_id),
    series_kind       TEXT NOT NULL CHECK (series_kind IN ('trade', 'mark')),
    open_time_utc     TIMESTAMPTZ NOT NULL,
    from_revision     INTEGER NOT NULL CHECK (from_revision >= 0),
    to_revision       INTEGER NOT NULL CHECK (to_revision > 0),
    reason            TEXT NOT NULL,
    previous_payload  JSONB NOT NULL,
    new_payload       JSONB NOT NULL,
    recorded_at_utc   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (to_revision > from_revision)
);

-- ---------------------------------------------------------------------------
-- Funding events (settled vs estimated kept distinct; no 8h assumption)
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS market_funding_events (
    funding_event_id               BIGSERIAL PRIMARY KEY,
    exchange                       TEXT NOT NULL CHECK (exchange = 'binance'),
    market_type                    TEXT NOT NULL CHECK (market_type = 'futures_usdm'),
    symbol                         TEXT NOT NULL CHECK (symbol = 'BTCUSDT'),
    contract_type                  TEXT NOT NULL CHECK (contract_type = 'PERPETUAL'),
    environment                    TEXT NOT NULL CHECK (environment = 'production_public'),
    source_kind                    TEXT NOT NULL CHECK (source_kind IN ('rest_public', 'ws_public', 'archive_public')),
    settlement_kind                TEXT NOT NULL CHECK (settlement_kind IN ('settled', 'estimated')),
    funding_time_utc               TIMESTAMPTZ NOT NULL,
    funding_rate                   NUMERIC(38, 18) NOT NULL,
    mark_price                     NUMERIC(38, 12),
    interval_since_previous_seconds BIGINT CHECK (interval_since_previous_seconds IS NULL OR interval_since_previous_seconds > 0),
    revision                       INTEGER NOT NULL DEFAULT 0 CHECK (revision >= 0),
    source_event_time_utc          TIMESTAMPTZ NOT NULL,
    observed_at_utc                TIMESTAMPTZ NOT NULL,
    ingested_at_utc                TIMESTAMPTZ NOT NULL,
    availability_at_utc            TIMESTAMPTZ NOT NULL,
    source_payload_sha256          TEXT NOT NULL,
    batch_id                       TEXT,
    superseded_at_utc              TIMESTAMPTZ,
    CHECK (availability_at_utc >= observed_at_utc),
    UNIQUE (symbol, market_type, contract_type, environment, settlement_kind, funding_time_utc, revision)
);

CREATE INDEX IF NOT EXISTS market_funding_events_asof_idx
    ON market_funding_events (symbol, availability_at_utc, funding_time_utc);

CREATE UNIQUE INDEX IF NOT EXISTS market_funding_events_current_uidx
    ON market_funding_events (symbol, market_type, contract_type, settlement_kind, funding_time_utc)
    WHERE superseded_at_utc IS NULL;

COMMENT ON COLUMN market_funding_events.interval_since_previous_seconds IS
    'Observed interval between consecutive settled events. NULL for the first event in a window. No fixed 8-hour schedule is assumed anywhere.';

-- ---------------------------------------------------------------------------
-- Open interest: observations (venue) vs aggregates (derived), units explicit
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS market_open_interest_observations (
    oi_observation_id      BIGSERIAL PRIMARY KEY,
    exchange               TEXT NOT NULL CHECK (exchange = 'binance'),
    market_type            TEXT NOT NULL CHECK (market_type = 'futures_usdm'),
    symbol                 TEXT NOT NULL CHECK (symbol = 'BTCUSDT'),
    contract_type          TEXT NOT NULL CHECK (contract_type = 'PERPETUAL'),
    environment            TEXT NOT NULL CHECK (environment = 'production_public'),
    source_kind            TEXT NOT NULL CHECK (source_kind IN ('rest_public', 'ws_public', 'archive_public')),
    period                 TEXT NOT NULL,
    observed_event_at_utc  TIMESTAMPTZ NOT NULL,
    open_interest_base     NUMERIC(38, 12) CHECK (open_interest_base IS NULL OR open_interest_base >= 0),
    open_interest_quote    NUMERIC(38, 12) CHECK (open_interest_quote IS NULL OR open_interest_quote >= 0),
    unit                   TEXT NOT NULL CHECK (unit IN ('base_contracts', 'quote_usdt')),
    revision               INTEGER NOT NULL DEFAULT 0 CHECK (revision >= 0),
    source_event_time_utc  TIMESTAMPTZ NOT NULL,
    observed_at_utc        TIMESTAMPTZ NOT NULL,
    ingested_at_utc        TIMESTAMPTZ NOT NULL,
    availability_at_utc    TIMESTAMPTZ NOT NULL,
    source_payload_sha256  TEXT NOT NULL,
    batch_id               TEXT,
    superseded_at_utc      TIMESTAMPTZ,
    CHECK (open_interest_base IS NOT NULL OR open_interest_quote IS NOT NULL),
    CHECK (availability_at_utc >= observed_at_utc),
    UNIQUE (symbol, market_type, contract_type, period, observed_event_at_utc, unit, revision)
);

CREATE INDEX IF NOT EXISTS market_open_interest_observations_asof_idx
    ON market_open_interest_observations (symbol, period, unit, availability_at_utc, observed_event_at_utc);

CREATE TABLE IF NOT EXISTS market_open_interest_aggregates (
    oi_aggregate_id             BIGSERIAL PRIMARY KEY,
    exchange                    TEXT NOT NULL CHECK (exchange = 'binance'),
    market_type                 TEXT NOT NULL CHECK (market_type = 'futures_usdm'),
    symbol                      TEXT NOT NULL CHECK (symbol = 'BTCUSDT'),
    contract_type               TEXT NOT NULL CHECK (contract_type = 'PERPETUAL'),
    timeframe                   TEXT NOT NULL CHECK (timeframe IN ('5m', '15m', '1h', '4h')),
    window_open_utc             TIMESTAMPTZ NOT NULL,
    window_close_exclusive_utc  TIMESTAMPTZ NOT NULL,
    unit                        TEXT NOT NULL CHECK (unit IN ('base_contracts', 'quote_usdt')),
    observation_count           INTEGER NOT NULL CHECK (observation_count > 0),
    first_value                 NUMERIC(38, 12) NOT NULL,
    last_value                  NUMERIC(38, 12) NOT NULL,
    min_value                   NUMERIC(38, 12) NOT NULL,
    max_value                   NUMERIC(38, 12) NOT NULL,
    provenance                  TEXT NOT NULL CHECK (provenance = 'derived'),
    source_event_time_utc       TIMESTAMPTZ NOT NULL,
    observed_at_utc             TIMESTAMPTZ NOT NULL,
    ingested_at_utc             TIMESTAMPTZ NOT NULL,
    availability_at_utc         TIMESTAMPTZ NOT NULL,
    CHECK (window_close_exclusive_utc > window_open_utc),
    CHECK (max_value >= min_value),
    CHECK (availability_at_utc >= observed_at_utc),
    UNIQUE (symbol, market_type, contract_type, timeframe, window_open_utc, unit)
);

CREATE INDEX IF NOT EXISTS market_open_interest_aggregates_asof_idx
    ON market_open_interest_aggregates (symbol, timeframe, unit, availability_at_utc, window_open_utc);

COMMENT ON TABLE market_open_interest_aggregates IS
    'Locally derived open-interest statistics over finalized UTC windows. Never a sum of OHLCV volume, never mixed units: the unit is part of the identity.';

-- ---------------------------------------------------------------------------
-- Sync watermarks, gaps, batch provenance
-- ---------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS market_sync_watermarks (
    series_id                        BIGINT NOT NULL REFERENCES market_series (series_id),
    stream_kind                      TEXT NOT NULL CHECK (stream_kind IN ('trade_candles', 'mark_candles', 'funding_events', 'open_interest')),
    last_complete_close_exclusive_utc TIMESTAMPTZ,
    last_batch_id                    TEXT,
    updated_at_utc                   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (series_id, stream_kind)
);

COMMENT ON TABLE market_sync_watermarks IS
    'Resumable ingest position. Advanced only inside the same transaction as the batch that justified it, so a crash cannot leave a watermark ahead of its rows.';

CREATE TABLE IF NOT EXISTS market_gaps (
    gap_id                      BIGSERIAL PRIMARY KEY,
    series_id                   BIGINT REFERENCES market_series (series_id),
    timeframe                   TEXT NOT NULL CHECK (timeframe IN ('1m', '5m', '15m', '1h', '4h')),
    window_open_utc             TIMESTAMPTZ NOT NULL,
    window_close_exclusive_utc  TIMESTAMPTZ NOT NULL,
    reason                      TEXT NOT NULL CHECK (reason IN ('missing_source_bars', 'source_bar_not_finalized', 'source_bar_marked_non_final', 'duplicate_source_bar', 'venue_history_unavailable')),
    expected_bars               INTEGER NOT NULL CHECK (expected_bars >= 0),
    present_bars                INTEGER NOT NULL CHECK (present_bars >= 0),
    detected_at_utc             TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    resolved_at_utc             TIMESTAMPTZ,
    note                        TEXT,
    CHECK (window_close_exclusive_utc > window_open_utc),
    UNIQUE (series_id, timeframe, window_open_utc, reason)
);

CREATE TABLE IF NOT EXISTS market_ingest_batches (
    batch_id                    TEXT PRIMARY KEY,
    series_id                   BIGINT REFERENCES market_series (series_id),
    stream_kind                 TEXT NOT NULL CHECK (stream_kind IN ('trade_candles', 'mark_candles', 'funding_events', 'open_interest')),
    from_open_utc               TIMESTAMPTZ,
    to_close_exclusive_utc      TIMESTAMPTZ,
    row_count                   INTEGER NOT NULL CHECK (row_count >= 0),
    request_summary             JSONB NOT NULL DEFAULT '{}'::jsonb,
    rate_headers                JSONB NOT NULL DEFAULT '{}'::jsonb,
    started_at_utc              TIMESTAMPTZ NOT NULL,
    finished_at_utc             TIMESTAMPTZ NOT NULL
);

COMMENT ON TABLE market_ingest_batches IS
    'Provenance of each ingest batch: requested window, row count, and the venue rate headers observed. Contains no credentials and no raw response bodies.';
