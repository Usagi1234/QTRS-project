-- Phase 2 — News Intelligence Ingestion tables.
-- Preserves raw bytes append-only; normalized items are revisioned.

CREATE TABLE IF NOT EXISTS openbot_intel_raw_reports (
    raw_report_id BIGSERIAL PRIMARY KEY,
    received_at TIMESTAMPTZ NOT NULL,
    producer_agent_id TEXT NOT NULL,
    producer_role TEXT NOT NULL,
    content_type TEXT NOT NULL,
    payload BYTEA NOT NULL,
    payload_sha256 TEXT NOT NULL,
    parse_status TEXT NOT NULL CHECK (parse_status IN ('pending', 'accepted', 'quarantined')),
    schema_version_detected TEXT NULL,
    quarantine_reason TEXT NULL,
    CONSTRAINT openbot_intel_raw_reports_payload_sha256_unique UNIQUE (payload_sha256)
);

CREATE INDEX IF NOT EXISTS openbot_intel_raw_reports_received_at_idx
    ON openbot_intel_raw_reports (received_at DESC);

CREATE TABLE IF NOT EXISTS openbot_intel_reports (
    report_id TEXT PRIMARY KEY,
    schema_version TEXT NOT NULL,
    raw_report_id BIGINT NOT NULL UNIQUE REFERENCES openbot_intel_raw_reports (raw_report_id),
    produced_at TIMESTAMPTZ NOT NULL,
    as_of TIMESTAMPTZ NOT NULL,
    asset TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('OK', 'NO_NEW_DATA')),
    overall_uncertainty NUMERIC NULL,
    authenticated_agent_id TEXT NOT NULL,
    authenticated_role TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS openbot_intel_items (
    event_id TEXT NOT NULL,
    revision_no INT NOT NULL,
    report_id TEXT NOT NULL REFERENCES openbot_intel_reports (report_id),
    schema_version TEXT NOT NULL,
    source TEXT NULL,
    url TEXT NULL,
    published_at TIMESTAMPTZ NULL,
    published_at_confidence TEXT NULL,
    observed_at TIMESTAMPTZ NULL,
    received_at TIMESTAMPTZ NULL,
    reviewed_at TIMESTAMPTZ NULL,
    reviewer TEXT NULL,
    revision_available_at TIMESTAMPTZ NULL,
    title TEXT NOT NULL,
    body TEXT NULL,
    ai_summary TEXT NULL,
    language TEXT NOT NULL,
    verification_status TEXT NOT NULL CHECK (verification_status IN ('UNVERIFIED', 'VERIFIED', 'REJECTED')),
    verification_qualifier TEXT NULL,
    feature_ready BOOLEAN NOT NULL DEFAULT false,
    direction TEXT NOT NULL CHECK (direction IN ('BULLISH', 'BEARISH', 'NEUTRAL', 'UNKNOWN')),
    sentiment_score NUMERIC NULL,
    impact_score NUMERIC NULL,
    relevance_score NUMERIC NULL,
    impact_direction_by_horizon JSONB NULL,
    impact_magnitude_by_horizon JSONB NULL,
    affected_assets JSONB NULL,
    uncertainty NUMERIC NULL,
    counter_evidence TEXT NULL,
    opposing_evidence JSONB NULL,
    priced_in BOOLEAN NULL,
    priced_in_assessment TEXT NULL,
    event_category TEXT NULL,
    feature_available_at TIMESTAMPTZ NULL,
    raw_ref TEXT NULL,
    source_verification JSONB NULL,
    backfill_excluded BOOLEAN NOT NULL DEFAULT false,
    event_cluster_id TEXT NULL,
    content_sha256 TEXT NOT NULL,
    item_payload JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (event_id, revision_no),
    CONSTRAINT openbot_intel_items_feature_ready_received_at_chk
        CHECK (feature_ready = false OR received_at IS NOT NULL),
    CONSTRAINT openbot_intel_items_feature_ready_gates_chk
        CHECK (
            feature_ready = false
            OR (
                verification_status = 'VERIFIED'
                AND reviewed_at IS NOT NULL
                AND reviewer IS NOT NULL
                AND feature_available_at IS NOT NULL
                AND backfill_excluded = false
            )
        )
);

CREATE INDEX IF NOT EXISTS openbot_intel_items_event_rev_idx
    ON openbot_intel_items (event_id, revision_no DESC);
CREATE INDEX IF NOT EXISTS openbot_intel_items_received_at_idx
    ON openbot_intel_items (received_at);
CREATE INDEX IF NOT EXISTS openbot_intel_items_verification_idx
    ON openbot_intel_items (verification_status, received_at);
CREATE INDEX IF NOT EXISTS openbot_intel_items_feature_idx
    ON openbot_intel_items (feature_ready, feature_available_at);
CREATE INDEX IF NOT EXISTS openbot_intel_items_revision_available_idx
    ON openbot_intel_items (revision_available_at);
CREATE INDEX IF NOT EXISTS openbot_intel_items_report_id_idx
    ON openbot_intel_items (report_id);
CREATE INDEX IF NOT EXISTS openbot_intel_items_content_sha_idx
    ON openbot_intel_items (event_id, content_sha256);

CREATE TABLE IF NOT EXISTS openbot_intel_item_report_links (
    event_id TEXT NOT NULL,
    revision_no INT NOT NULL,
    report_id TEXT NOT NULL REFERENCES openbot_intel_reports (report_id),
    raw_report_id BIGINT NOT NULL REFERENCES openbot_intel_raw_reports (raw_report_id),
    linked_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (event_id, revision_no, report_id),
    FOREIGN KEY (event_id, revision_no) REFERENCES openbot_intel_items (event_id, revision_no)
);
