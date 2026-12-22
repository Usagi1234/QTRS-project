-- 0005_demo_mvp_draft.sql — ADDITIVE DRAFT for QTRS-DEMO-MVP-001.
--
-- STATUS: DRAFT. NOT APPLIED ANYWHERE.
--
-- LOCATION MATTERS: this file lives in migrations/drafts/, NOT in
-- migrations/sql/. The migrator applies every .sql file it finds in its
-- directory (internal/storage/migrate.go loadFiles), so a draft placed in
-- migrations/sql/ would be applied by the next `migrate` run against whatever
-- DATABASE_URL points at. Keeping it here makes that impossible. Do not move
-- this file into migrations/sql/ until the Owner approves applying it, and
-- then only against the target named in that approval.
--
-- Pin the exact bytes for the attended rehearsal. The caller owns the
-- transaction. Never run the general migrator to install this draft.
--
-- Guarantees of this draft:
--   * It is ADDITIVE ONLY. It creates new tables and indexes and nothing else.
--     There is no ALTER, no DROP, no TRUNCATE, no DELETE and no change to any
--     pre-existing object, including the immutable 0004 market-data schema.
--   * It writes no row.
--   * It is never applied to Neon. Any future application is to an authorized
--     target only, named explicitly in an Owner approval.
--   * Demo execution data lives in its own tables. It is never written into
--     the market_* history tables, because Demo quotes and fills must never be
--     served as public market history.
--
-- Asset: the Demo execution plane of this draft is bound to the ONE ACTIVE
-- asset, XAUUSDT TRADIFI_PERPETUAL. The historical BTCUSDT PERPETUAL bytes of
-- this draft are archived unchanged at
-- migrations/archive/0005_demo_mvp_draft_btc_47e2b218.sql, because the
-- installer pins this file's SHA-256 and a comment cannot preserve a pin.
--
-- Coverage: the draft holds a typed row for each thing the Owner must be able
-- to audit after the fact — the data snapshot, the decision, the model call
-- with its prompt version and ACTUAL reported usage, the entry intent, the
-- order acknowledgement including the UNKNOWN ones, the individual fills, the
-- exchange's own realized result, commission and funding, the reconciliation,
-- and every control command.
--
-- Naming: every table is prefixed demo_ so that the Demo execution plane is
-- visibly separate from the public market-data plane at a glance.


-- One control session, opened by /start and closed explicitly.
CREATE TABLE IF NOT EXISTS demo_sessions (
    session_id              TEXT PRIMARY KEY,
    policy_version          TEXT        NOT NULL,
    started_at_utc          TIMESTAMPTZ NOT NULL,
    ended_at_utc            TIMESTAMPTZ,
    ended_flat              BOOLEAN,
    ended_with_handover     BOOLEAN,
    -- The control state at the last write, for a crash-restart to read back.
    control_state           TEXT        NOT NULL
        CHECK (control_state IN ('STARTED', 'STOPPED')),
    -- The ASSET the session is bound to. Recovery compares it against the
    -- active asset and refuses to resume a session recorded against another
    -- one, instead of guessing the identity from the current configuration.
    symbol                  TEXT        NOT NULL CHECK (symbol = 'XAUUSDT'),
    contract_type           TEXT        NOT NULL CHECK (contract_type = 'TRADIFI_PERPETUAL'),
    CONSTRAINT demo_sessions_end_after_start
        CHECK (ended_at_utc IS NULL OR ended_at_utc >= started_at_utc)
);

-- The durable entry intent, written BEFORE an order is sent. This table is the
-- reason an uncertain send is recoverable: a row here with no acknowledged
-- order is exactly what reconciliation looks for.
CREATE TABLE IF NOT EXISTS demo_entry_intents (
    intent_id               TEXT PRIMARY KEY,
    session_id              TEXT        NOT NULL REFERENCES demo_sessions (session_id),
    -- A STABLE client order id used to LOOK UP an order after an uncertain
    -- send. It is deliberately NOT treated as venue-side idempotency.
    client_order_id         TEXT        NOT NULL UNIQUE,
    symbol                  TEXT        NOT NULL CHECK (symbol = 'XAUUSDT'),
    side                    TEXT        NOT NULL CHECK (side IN ('LONG', 'SHORT')),
    base_quantity           NUMERIC(38, 18) NOT NULL CHECK (base_quantity > 0),
    reference_price         NUMERIC(38, 18) NOT NULL CHECK (reference_price > 0),
    stop_price              NUMERIC(38, 18) NOT NULL CHECK (stop_price > 0),
    take_profit_price       NUMERIC(38, 18) NOT NULL CHECK (take_profit_price > 0),
    decision_note           TEXT,
    created_at_utc          TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS demo_entry_intents_session_idx
    ON demo_entry_intents (session_id, created_at_utc);

-- Every submission and its outcome, including the outcomes that are UNKNOWN.
CREATE TABLE IF NOT EXISTS demo_order_events (
    event_id                BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    intent_id               TEXT        REFERENCES demo_entry_intents (intent_id),
    client_order_id         TEXT        NOT NULL,
    venue_order_id          BIGINT,
    kind                    TEXT        NOT NULL
        CHECK (kind IN ('TEST_NOT_SENT', 'ENTRY_SUBMITTED', 'ENTRY_ACK', 'ENTRY_ACK_UNKNOWN',
                        'PROTECTION_SUBMITTED', 'PROTECTION_ACK', 'PROTECTION_ACK_UNKNOWN',
                        'EXIT_SUBMITTED', 'EXIT_ACK', 'EXIT_ACK_UNKNOWN',
                        'CANCEL_SUBMITTED', 'CANCEL_ACK', 'EMERGENCY_EXIT',
                        -- r3 (DRAFT, additive): an unknown cancel outcome and a
                        -- persisted terminal-outcome latch (status LATCHED|<fp>
                        -- or CLEARED|<fp>, client_order_id = the operation).
                        'CANCEL_ACK_UNKNOWN', 'TERMINAL_LATCH')),
    status                  TEXT,
    filled_base_quantity    NUMERIC(38, 18) CHECK (filled_base_quantity IS NULL OR filled_base_quantity >= 0),
    average_price           NUMERIC(38, 18) CHECK (average_price IS NULL OR average_price > 0),
    at_utc                  TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS demo_order_events_client_idx
    ON demo_order_events (client_order_id, at_utc);

-- What the exchange actually held at a point in time: positions plus standard
-- AND conditional orders, with the orphan count recorded rather than dropped.
CREATE TABLE IF NOT EXISTS demo_reconciliations (
    reconciliation_id       BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    session_id              TEXT        NOT NULL REFERENCES demo_sessions (session_id),
    at_utc                  TIMESTAMPTZ NOT NULL,
    position_side           TEXT        NOT NULL CHECK (position_side IN ('LONG', 'SHORT', 'FLAT')),
    position_base_quantity  NUMERIC(38, 18) NOT NULL CHECK (position_base_quantity >= 0),
    entry_price             NUMERIC(38, 18) CHECK (entry_price IS NULL OR entry_price > 0),
    unrealized_quote        NUMERIC(38, 18),
    standard_orders_seen    BOOLEAN     NOT NULL,
    conditional_orders_seen BOOLEAN     NOT NULL,
    entry_order_count       INTEGER     NOT NULL CHECK (entry_order_count >= 0),
    protective_order_count  INTEGER     NOT NULL CHECK (protective_order_count >= 0),
    orphan_order_count      INTEGER     NOT NULL CHECK (orphan_order_count >= 0),
    protected_base_quantity NUMERIC(38, 18) NOT NULL CHECK (protected_base_quantity >= 0),
    notes                   TEXT
);

CREATE INDEX IF NOT EXISTS demo_reconciliations_session_idx
    ON demo_reconciliations (session_id, at_utc);

-- The AI proposals behind a decision, so a decision is auditable without
-- trusting a model's own account of it. Rationale text is stored as opaque,
-- length-capped content that no code branches on.
CREATE TABLE IF NOT EXISTS demo_decisions (
    decision_id             BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    snapshot_id             TEXT,
    proposal_request_id     TEXT,
    checker_request_id      TEXT,
    position_id             TEXT,
    requested_at_utc        TIMESTAMPTZ,
    expires_at_utc          TIMESTAMPTZ,
    session_id              TEXT        NOT NULL REFERENCES demo_sessions (session_id),
    at_utc                  TIMESTAMPTZ NOT NULL,
    kind                    TEXT        NOT NULL CHECK (kind IN ('ENTRY', 'MANAGE')),
    resolved_action         TEXT        NOT NULL
        CHECK (resolved_action IN ('LONG', 'SHORT', 'NO_TRADE', 'HOLD', 'CLOSE')),
    blocked                 BOOLEAN     NOT NULL,
    blocked_reason          TEXT,
    proposer_adapter        TEXT,
    proposer_action         TEXT,
    proposer_confidence     NUMERIC(6, 5) CHECK (proposer_confidence IS NULL
                                                 OR (proposer_confidence >= 0 AND proposer_confidence <= 1)),
    proposer_rationale      TEXT,
    checker_adapter         TEXT,
    checker_action          TEXT,
    checker_confidence      NUMERIC(6, 5) CHECK (checker_confidence IS NULL
                                                 OR (checker_confidence >= 0 AND checker_confidence <= 1)),
    checker_rationale       TEXT,
    tokens_used             INTEGER     NOT NULL DEFAULT 0 CHECK (tokens_used >= 0),
    cost_usd                NUMERIC(18, 8) NOT NULL DEFAULT 0 CHECK (cost_usd >= 0),
    -- The snapshot the decision was made on, for reproducibility.
    snapshot_as_of_utc      TIMESTAMPTZ NOT NULL,
    snapshot_last_close     NUMERIC(38, 18),
    snapshot_data_age_ms    BIGINT      NOT NULL CHECK (snapshot_data_age_ms >= 0)
);

CREATE INDEX IF NOT EXISTS demo_decisions_session_idx
    ON demo_decisions (session_id, at_utc);

-- Money and activity accounting per UTC day and per session, inclusive of fees
-- and funding. Daily counters roll at the UTC day; a session does not reset
-- them and a day boundary does not end a session.
CREATE TABLE IF NOT EXISTS demo_accounting_days (
    utc_day                 DATE PRIMARY KEY,
    realized_quote          NUMERIC(38, 18) NOT NULL DEFAULT 0,
    fees_quote              NUMERIC(38, 18) NOT NULL DEFAULT 0,
    funding_quote           NUMERIC(38, 18) NOT NULL DEFAULT 0,
    orders_count            INTEGER     NOT NULL DEFAULT 0 CHECK (orders_count >= 0),
    ai_calls_count          INTEGER     NOT NULL DEFAULT 0 CHECK (ai_calls_count >= 0),
    ai_tokens_count         INTEGER     NOT NULL DEFAULT 0 CHECK (ai_tokens_count >= 0),
    ai_cost_usd             NUMERIC(18, 8) NOT NULL DEFAULT 0 CHECK (ai_cost_usd >= 0),
    updated_at_utc          TIMESTAMPTZ NOT NULL
);

-- After-the-fact events, including the ones whose own recording failed earlier
-- and was retried. A protective action is never withheld because this write
-- failed; the incomplete audit is reported instead.
CREATE TABLE IF NOT EXISTS demo_audit_events (
    audit_id                BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    session_id              TEXT,
    intent_id               TEXT,
    kind                    TEXT        NOT NULL,
    detail                  TEXT,
    at_utc                  TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS demo_audit_events_at_idx
    ON demo_audit_events (at_utc);

-- The SNAPSHOT a decision was made from, as its own row. A decision that
-- merely records "last close was X" cannot be re-derived; this can.
CREATE TABLE IF NOT EXISTS demo_snapshots (
    snapshot_id             TEXT PRIMARY KEY,
    symbol                  TEXT        NOT NULL CHECK (symbol = 'XAUUSDT'),
    timeframe               TEXT        NOT NULL,
    as_of_utc               TIMESTAMPTZ NOT NULL,
    last_close_time_utc     TIMESTAMPTZ NOT NULL,
    bars_used               INTEGER     NOT NULL CHECK (bars_used > 0),
    rejected_bars           INTEGER     NOT NULL DEFAULT 0 CHECK (rejected_bars >= 0),
    data_age_ms             BIGINT      NOT NULL CHECK (data_age_ms >= 0),
    last_close              NUMERIC(38, 18) NOT NULL CHECK (last_close > 0),
    -- The computed indicators a decision was actually offered, so the AI's
    -- input is auditable rather than re-derivable only from raw bars.
    sma_fast                NUMERIC(38, 18),
    sma_slow                NUMERIC(38, 18),
    atr                     NUMERIC(38, 18),
    rsi                     NUMERIC(38, 18),
    last_bar_range_bps      NUMERIC(38, 18),
    trend_sign              INTEGER,
    ready_for_new_entry     BOOLEAN     NOT NULL,
    blockers                TEXT,
    warnings                TEXT,
    -- Each auxiliary observation records PRESENCE, value, its own time and the
    -- plane it came from. An absent value is NULL with a reason, never zero.
    funding_present         BOOLEAN     NOT NULL,
    funding_rate            NUMERIC(38, 18),
    funding_as_of_utc       TIMESTAMPTZ,
    funding_source          TEXT,
    funding_missing_reason  TEXT,
    open_interest_present   BOOLEAN     NOT NULL,
    open_interest_base      NUMERIC(38, 18),
    open_interest_as_of_utc TIMESTAMPTZ,
    open_interest_source    TEXT,
    open_interest_missing   TEXT,
    mark_present            BOOLEAN     NOT NULL,
    mark_price              NUMERIC(38, 18),
    mark_as_of_utc          TIMESTAMPTZ,
    mark_source             TEXT,
    mark_missing_reason     TEXT,
    created_at_utc          TIMESTAMPTZ NOT NULL,
    CONSTRAINT demo_snapshots_funding_consistent
        CHECK ((funding_present AND funding_rate IS NOT NULL AND funding_as_of_utc IS NOT NULL
                AND funding_source IS NOT NULL)
            OR (NOT funding_present AND funding_rate IS NULL)),
    CONSTRAINT demo_snapshots_oi_consistent
        CHECK ((open_interest_present AND open_interest_base IS NOT NULL
                AND open_interest_as_of_utc IS NOT NULL AND open_interest_source IS NOT NULL)
            OR (NOT open_interest_present AND open_interest_base IS NULL)),
    CONSTRAINT demo_snapshots_mark_consistent
        CHECK ((mark_present AND mark_price IS NOT NULL AND mark_as_of_utc IS NOT NULL
                AND mark_source IS NOT NULL)
            OR (NOT mark_present AND mark_price IS NULL))
);

CREATE INDEX IF NOT EXISTS demo_snapshots_as_of_idx ON demo_snapshots (as_of_utc);

-- ONE MODEL CALL: its request identity, the prompt version it was asked with,
-- the model that answered, and the usage ACTUALLY REPORTED.
--
-- usage_reported is the field that stops an unknown spend being booked as a
-- free one. When it is false, tokens_used and cost_usd are NULL — not zero.
CREATE TABLE IF NOT EXISTS demo_ai_calls (
    request_id              TEXT PRIMARY KEY,
    session_id              TEXT        REFERENCES demo_sessions (session_id),
    snapshot_id             TEXT        REFERENCES demo_snapshots (snapshot_id),
    position_id             TEXT,
    purpose                 TEXT        NOT NULL
        CHECK (purpose IN ('ENTRY_PROPOSAL', 'ENTRY_CHECK', 'MANAGEMENT')),
    adapter                 TEXT        NOT NULL,
    provider_kind           TEXT,
    model                   TEXT,
    prompt_version          TEXT        NOT NULL,
    schema_version          TEXT,
    requested_at_utc        TIMESTAMPTZ NOT NULL,
    answered_at_utc         TIMESTAMPTZ,
    expires_at_utc          TIMESTAMPTZ NOT NULL,
    outcome                 TEXT        NOT NULL
        CHECK (outcome IN ('ANSWERED', 'SCHEMA_REFUSED', 'UNAVAILABLE', 'BUDGET_REFUSED', 'EXPIRED')),
    refusal_reason          TEXT,
    answered_action         TEXT,
    answered_confidence     NUMERIC(6, 5) CHECK (answered_confidence IS NULL
                                                 OR (answered_confidence >= 0 AND answered_confidence <= 1)),
    answered_rationale      TEXT,
    usage_reported          BOOLEAN     NOT NULL,
    tokens_used             INTEGER     CHECK (tokens_used IS NULL OR tokens_used >= 0),
    cost_usd                NUMERIC(18, 8) CHECK (cost_usd IS NULL OR cost_usd >= 0),
    CONSTRAINT demo_ai_calls_usage_consistent
        CHECK ((usage_reported AND tokens_used IS NOT NULL)
            OR (NOT usage_reported AND tokens_used IS NULL AND cost_usd IS NULL)),
    CONSTRAINT demo_ai_calls_expiry_after_request
        CHECK (expires_at_utc >= requested_at_utc)
);

CREATE INDEX IF NOT EXISTS demo_ai_calls_session_idx ON demo_ai_calls (session_id, requested_at_utc);

-- EVERY FILL, per venue trade id. An average price cannot be audited; these
-- can, and they carry the commission that the average price hides.
CREATE TABLE IF NOT EXISTS demo_fills (
    venue_trade_id          BIGINT PRIMARY KEY,
    venue_order_id          BIGINT      NOT NULL,
    client_order_id         TEXT,
    session_id              TEXT        REFERENCES demo_sessions (session_id),
    symbol                  TEXT        NOT NULL CHECK (symbol = 'XAUUSDT'),
    side                    TEXT        NOT NULL CHECK (side IN ('BUY', 'SELL')),
    price                   NUMERIC(38, 18) NOT NULL CHECK (price > 0),
    base_quantity           NUMERIC(38, 18) NOT NULL CHECK (base_quantity > 0),
    realized_quote          NUMERIC(38, 18) NOT NULL,
    commission              NUMERIC(38, 18) NOT NULL,
    commission_asset        TEXT        NOT NULL,
    is_maker                BOOLEAN     NOT NULL,
    filled_at_utc           TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS demo_fills_order_idx ON demo_fills (venue_order_id, filled_at_utc);

-- REALIZED PnL, COMMISSION and FUNDING as the exchange's own records, keyed by
-- the venue transaction id so a re-read cannot double-count. These three are
-- deliberately NOT summed into one column: a funding payment and a trading
-- loss are different facts about the account.
CREATE TABLE IF NOT EXISTS demo_income_events (
    venue_transaction_id    BIGINT PRIMARY KEY,
    session_id              TEXT        REFERENCES demo_sessions (session_id),
    symbol                  TEXT,
    income_kind             TEXT        NOT NULL
        CHECK (income_kind IN ('REALIZED_PNL', 'COMMISSION', 'FUNDING_FEE', 'OTHER')),
    -- The venue's own sign, unchanged. Normalisation belongs in one place, and
    -- that place is not the historical record.
    amount                  NUMERIC(38, 18) NOT NULL,
    asset                   TEXT        NOT NULL,
    at_utc                  TIMESTAMPTZ NOT NULL,
    utc_day                 DATE        NOT NULL
);

CREATE INDEX IF NOT EXISTS demo_income_events_day_idx ON demo_income_events (utc_day, income_kind);

-- ONE POSITION EPISODE: the holding anchor and the funding-settlement
-- evidence of a single run-owned position, separately from the fills.
--
-- Why this table exists at all. The holding deadline runs from the FIRST
-- PROVEN FILL OF THE CURRENT EPISODE, not from the session: one session can
-- contain two entry episodes, and MIN(filled_at_utc) over a session would
-- anchor a new position on a fill belonging to a position that is already
-- closed. A restart must restore the anchor it had, never restart the clock.
--
-- And why the settlement count lives here rather than being derived. A fill
-- timestamp is not evidence of how many funding settlements a position has
-- lived through, funding income lands in demo_income_events, and the ABSENCE
-- of an income row is not proof that no settlement occurred. So the count and
-- the schedule actually used for counting are recorded as their own evidence,
-- with an explicit flag for "this is not known", which refuses new entries
-- rather than guessing.
CREATE TABLE IF NOT EXISTS demo_position_episodes (
    episode_id              TEXT PRIMARY KEY,
    session_id              TEXT        NOT NULL REFERENCES demo_sessions (session_id),
    symbol                  TEXT        NOT NULL CHECK (symbol = 'XAUUSDT'),
    contract_type           TEXT        NOT NULL CHECK (contract_type = 'TRADIFI_PERPETUAL'),
    -- The entry intent and the venue order the anchor is bound to, so the
    -- anchor is provable rather than asserted.
    intent_id               TEXT        REFERENCES demo_entry_intents (intent_id),
    client_order_id         TEXT,
    venue_order_id          BIGINT,
    opened_at_utc           TIMESTAMPTZ NOT NULL,
    -- The first PROVEN fill of this episode. NULL means no fill row has been
    -- written yet, which is unproven exposure: reconcile first, admit nothing.
    first_proven_fill_utc   TIMESTAMPTZ,
    venue_trade_id          BIGINT,
    -- Settlement evidence, recorded from the execution plane or an evidenced
    -- reconciliation result. settlement_evidence_known FALSE means UNKNOWN.
    settlements_evidenced   INTEGER     NOT NULL DEFAULT 0
        CHECK (settlements_evidenced >= 0),
    settlement_evidence_known BOOLEAN   NOT NULL DEFAULT FALSE,
    -- The funding schedule actually used for counting, as read, in exact
    -- RFC3339 instants. It is evidence of WHAT was counted against.
    settlement_schedule     TEXT,
    schedule_read_at_utc    TIMESTAMPTZ,
    closed_at_utc           TIMESTAMPTZ,
    close_reason            TEXT,
    CONSTRAINT demo_position_episodes_close_after_open
        CHECK (closed_at_utc IS NULL OR closed_at_utc >= opened_at_utc),
    CONSTRAINT demo_position_episodes_fill_after_open
        CHECK (first_proven_fill_utc IS NULL OR first_proven_fill_utc >= opened_at_utc)
);

CREATE INDEX IF NOT EXISTS demo_position_episodes_session_idx
    ON demo_position_episodes (session_id, opened_at_utc);

-- EVERY control command, accepted or refused, keyed by the transport's own
-- interaction id so a redelivery is visible as one.
CREATE TABLE IF NOT EXISTS demo_control_commands (
    interaction_id          TEXT PRIMARY KEY,
    session_id              TEXT,
    command_name            TEXT        NOT NULL,
    requested_by            TEXT        NOT NULL,
    channel_id              TEXT,
    guild_id                TEXT,
    accepted                BOOLEAN     NOT NULL,
    refusal_reason          TEXT,
    was_replay              BOOLEAN     NOT NULL DEFAULT FALSE,
    at_utc                  TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS demo_control_commands_at_idx ON demo_control_commands (at_utc);
