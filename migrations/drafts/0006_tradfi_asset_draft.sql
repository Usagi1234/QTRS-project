-- 0006_tradfi_asset_draft.sql — DRAFT for QTRS-XAU-SCOPE-001. NOT APPLIED.
--
-- STATUS: DRAFT. NOT APPLIED ANYWHERE. NO APPROVAL TO APPLY IT IS REQUESTED
-- BY THE WORK THAT PRODUCED IT.
--
-- LOCATION MATTERS, AND IT IS THE WHOLE POINT OF THIS HEADER.
-- This file lives in migrations/drafts/, NOT in migrations/sql/.
-- internal/storage/migrate.go loadFiles() accepts EVERY .sql entry in its
-- directory, hashes it and sorts it in; Up() then executes each pending
-- file's SQL and COMMITS it. There is no draft header, no approval marker and
-- no Owner check in that loop, so a sentence saying "not applied" placed in
-- migrations/sql/ would have no effect whatsoever: the next migrate run would
-- apply this ALTER against whatever DATABASE_URL points at, and IsCurrent()
-- would report a pending schema immediately. Keeping the file here makes that
-- impossible, because the migrator never looks in this directory.
--
-- WHY THIS IS NOT ADDITIVE. The four value CHECKs below belong to existing
-- objects created by migrations/sql/0004_market_data.sql, which is IMMUTABLE
-- and is not edited (SHA-256
-- fc6c4803dd361a097b7f6148c78109280f9a1db6144bb27237e5b3379475bdf0).
-- Admitting a second asset therefore requires ALTERing existing constraints.
-- There is no create-only way to widen a CHECK, and the pinned single-attempt
-- Demo installer cannot carry an ALTER either: it accepts only
-- `CREATE TABLE/INDEX IF NOT EXISTS demo_` statements.
--
-- WHAT IT DOES, AND WHAT IT DELIBERATELY DOES NOT DO.
--   * It relaxes the symbol and contract_type value CHECKs on the four tables
--     that carry them, so that BOTH the historical BTCUSDT PERPETUAL pair and
--     the active XAUUSDT TRADIFI_PERPETUAL pair are admitted. Existing BTC
--     rows stay valid; no BTC row is rewritten, relabelled or deleted.
--   * It replaces the two independent per-column CHECKs with ONE pair
--     constraint per table. Two independent checks would admit the
--     cross-labelled combinations XAUUSDT/PERPETUAL and BTCUSDT/
--     TRADIFI_PERPETUAL, which are not real instruments; a pair constraint
--     does not.
--   * It changes NO primary key, NO unique index and NO uniqueness guarantee.
--     The uniqueness that already carries asset identity is preserved exactly
--     as 0004 wrote it.
--   * It writes no row, drops no table and truncates nothing.
--
-- CONSTRAINT NAMES. The CHECKs in 0004 are written inline and unnamed, so
-- PostgreSQL generated their names (<table>_<column>_check). The DROPs below
-- use those generated names and are written IF EXISTS, so a target whose
-- generated names differ fails visibly on verification rather than silently
-- leaving an old constraint in place. ANY future application must verify the
-- actual constraint names on the target first, with:
--
--   SELECT conname, pg_get_constraintdef(oid) FROM pg_constraint
--    WHERE conrelid = 'market_series'::regclass AND contype = 'c';
--
-- THE APPLY PATH, PROPOSED ONLY.
--   1. A separate, exact Owner authorization naming the target database and
--      these final bytes. That authorization is NOT requested here.
--   2. Move this file into migrations/sql/ in that same approved change, so
--      the directory migrator is the single apply path for market DDL, and
--      record its SHA-256 in the approval.
--   3. Apply inside one transaction, verify the four constraint definitions,
--      and confirm existing BTC rows still satisfy them.
-- Until then: the directory migrator stays the FUTURE apply path for market
-- DDL, the pinned installer stays the path for the Demo schema, and the two
-- never cross.


-- The caller owns the transaction, including its migration metadata.

-- market_series (0004 lines 38-39)
ALTER TABLE market_series DROP CONSTRAINT IF EXISTS market_series_symbol_check;
ALTER TABLE market_series DROP CONSTRAINT IF EXISTS market_series_contract_type_check;
ALTER TABLE market_series ADD CONSTRAINT market_series_asset_pair_check
    CHECK ((symbol = 'BTCUSDT' AND contract_type = 'PERPETUAL')
        OR (symbol = 'XAUUSDT' AND contract_type = 'TRADIFI_PERPETUAL'));

-- market_funding_events (0004 lines 165-166)
ALTER TABLE market_funding_events DROP CONSTRAINT IF EXISTS market_funding_events_symbol_check;
ALTER TABLE market_funding_events DROP CONSTRAINT IF EXISTS market_funding_events_contract_type_check;
ALTER TABLE market_funding_events ADD CONSTRAINT market_funding_events_asset_pair_check
    CHECK ((symbol = 'BTCUSDT' AND contract_type = 'PERPETUAL')
        OR (symbol = 'XAUUSDT' AND contract_type = 'TRADIFI_PERPETUAL'));

-- market_open_interest_observations (0004 lines 204-205)
ALTER TABLE market_open_interest_observations
    DROP CONSTRAINT IF EXISTS market_open_interest_observations_symbol_check;
ALTER TABLE market_open_interest_observations
    DROP CONSTRAINT IF EXISTS market_open_interest_observations_contract_type_check;
ALTER TABLE market_open_interest_observations
    ADD CONSTRAINT market_open_interest_observations_asset_pair_check
    CHECK ((symbol = 'BTCUSDT' AND contract_type = 'PERPETUAL')
        OR (symbol = 'XAUUSDT' AND contract_type = 'TRADIFI_PERPETUAL'));

-- market_open_interest_aggregates (0004 lines 233-234)
ALTER TABLE market_open_interest_aggregates
    DROP CONSTRAINT IF EXISTS market_open_interest_aggregates_symbol_check;
ALTER TABLE market_open_interest_aggregates
    DROP CONSTRAINT IF EXISTS market_open_interest_aggregates_contract_type_check;
ALTER TABLE market_open_interest_aggregates
    ADD CONSTRAINT market_open_interest_aggregates_asset_pair_check
    CHECK ((symbol = 'BTCUSDT' AND contract_type = 'PERPETUAL')
        OR (symbol = 'XAUUSDT' AND contract_type = 'TRADIFI_PERPETUAL'));
