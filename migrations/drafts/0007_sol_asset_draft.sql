-- 0007_sol_asset_draft.sql - APPLIED once to the bot's Neon database on 2026-12-25 (Owner approved). Do not rerun.
--
-- Admits SOLUSDT / PERPETUAL next to XAUUSDT / TRADIFI_PERPETUAL on the five
-- demo_ tables whose CHECKs (0005) accept gold only. Existing gold rows stay
-- valid and unchanged: no row is written, no table, key or index is touched.
-- A cross-labelled pair (SOLUSDT / TRADIFI_PERPETUAL) stays refused.
-- The market_ tables are not changed: the trading bot does not write them.
--
-- Constraint names are the ones PostgreSQL generates for inline CHECKs. The
-- DROPs have no IF EXISTS on purpose: an unexpected name aborts everything.
-- Undo while no SOL row exists: restore the gold-only CHECKs of 0005.

BEGIN;
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '10s';

ALTER TABLE demo_sessions
    DROP CONSTRAINT demo_sessions_symbol_check,
    DROP CONSTRAINT demo_sessions_contract_type_check,
    ADD CONSTRAINT demo_sessions_asset_pair_check
        CHECK ((symbol = 'XAUUSDT' AND contract_type = 'TRADIFI_PERPETUAL')
            OR (symbol = 'SOLUSDT' AND contract_type = 'PERPETUAL'));

ALTER TABLE demo_position_episodes
    DROP CONSTRAINT demo_position_episodes_symbol_check,
    DROP CONSTRAINT demo_position_episodes_contract_type_check,
    ADD CONSTRAINT demo_position_episodes_asset_pair_check
        CHECK ((symbol = 'XAUUSDT' AND contract_type = 'TRADIFI_PERPETUAL')
            OR (symbol = 'SOLUSDT' AND contract_type = 'PERPETUAL'));

ALTER TABLE demo_entry_intents
    DROP CONSTRAINT demo_entry_intents_symbol_check,
    ADD CONSTRAINT demo_entry_intents_symbol_check CHECK (symbol IN ('XAUUSDT', 'SOLUSDT'));

ALTER TABLE demo_snapshots
    DROP CONSTRAINT demo_snapshots_symbol_check,
    ADD CONSTRAINT demo_snapshots_symbol_check CHECK (symbol IN ('XAUUSDT', 'SOLUSDT'));

ALTER TABLE demo_fills
    DROP CONSTRAINT demo_fills_symbol_check,
    ADD CONSTRAINT demo_fills_symbol_check CHECK (symbol IN ('XAUUSDT', 'SOLUSDT'));

COMMIT;
