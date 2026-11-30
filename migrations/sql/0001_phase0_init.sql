-- Phase 0 bootstrap schema.
-- Domain tables for market/features arrive in later phases.
-- All timestamps are timestamptz (UTC storage convention).

CREATE TABLE IF NOT EXISTS schema_meta (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

INSERT INTO schema_meta (key, value)
VALUES
    ('schema_bootstrap', 'phase0'),
    ('storage_timezone', 'UTC'),
    ('report_timezone', 'Asia/Bangkok'),
    ('live_trading_enabled', 'false')
ON CONFLICT (key) DO UPDATE
SET value = EXCLUDED.value,
    updated_at = NOW();

CREATE TABLE IF NOT EXISTS worker_heartbeats (
    worker_name TEXT PRIMARY KEY,
    mode TEXT NOT NULL,
    started_at TIMESTAMPTZ NOT NULL,
    last_seen_at TIMESTAMPTZ NOT NULL,
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb
);
