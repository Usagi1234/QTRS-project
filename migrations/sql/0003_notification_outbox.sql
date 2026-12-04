-- Phase 3 — durable Discord notification outbox (dispatch disabled by default).
-- Does not modify migrations 0001/0002.

CREATE TABLE IF NOT EXISTS notification_outbox (
    id BIGSERIAL PRIMARY KEY,
    event_key TEXT NOT NULL,
    channel TEXT NOT NULL,
    payload_redacted JSONB NOT NULL,
    status TEXT NOT NULL CHECK (
        status IN (
            'pending',
            'in_progress',
            'sent',
            'failed_permanent',
            'unknown',
            'dead'
        )
    ),
    attempts INT NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    lease_owner TEXT NULL,
    lease_until TIMESTAMPTZ NULL,
    fence_token BIGINT NOT NULL DEFAULT 0,
    acknowledgment TEXT NULL,
    message_id TEXT NULL,
    last_error TEXT NULL,
    sent_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT notification_outbox_event_key_unique UNIQUE (event_key)
);

CREATE INDEX IF NOT EXISTS notification_outbox_claim_idx
    ON notification_outbox (status, next_attempt_at, id);

CREATE INDEX IF NOT EXISTS notification_outbox_lease_idx
    ON notification_outbox (status, lease_until);
