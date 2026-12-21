package notification

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"qtrs/internal/intel"
	"qtrs/internal/market"
)

const (
	StatusPending         = "pending"
	StatusInProgress      = "in_progress"
	StatusSent            = "sent"
	StatusFailedPermanent = "failed_permanent"
	StatusUnknown         = "unknown"
	StatusDead            = "dead"

	// AcceptanceConsumedAck is written before any external acceptance POST.
	// Rows with this acknowledgment must never be reclaimed for another send.
	AcceptanceConsumedAck = "acceptance_consumed"
)

// Outbox persists notification intents and claim/ack lifecycle.
type Outbox struct {
	Pool        *pgxpool.Pool
	Enabled     bool // when false, EnqueueEligibleRevision is a no-op
	Channel     string
	LeaseTTL    time.Duration
	MaxAttempts int
	Now         func() time.Time
}

func (o *Outbox) now() time.Time {
	if o != nil && o.Now != nil {
		return o.Now().UTC()
	}
	return time.Now().UTC()
}

func (o *Outbox) channel() string {
	if o != nil && strings.TrimSpace(o.Channel) != "" {
		return o.Channel
	}
	return ChannelDiscordResearch
}

func (o *Outbox) maxAttempts() int {
	if o != nil && o.MaxAttempts > 0 {
		return o.MaxAttempts
	}
	return DefaultMaxAttempts
}

func (o *Outbox) leaseTTL() time.Duration {
	if o != nil && o.LeaseTTL > 0 {
		return o.LeaseTTL
	}
	return 2 * time.Minute
}

// EventKeyVerified builds the unique outbox key for a Reviewer revision.
func EventKeyVerified(eventID string, revisionNo int) string {
	return fmt.Sprintf("discord:item_verified:%s:%d", eventID, revisionNo)
}

// EnqueueEligibleRevision inserts a pending Discord intent for VERIFIED+feature_ready revisions.
// Excludes NO_NEW_DATA items (no body), rejected, and non-ready results.
func (o *Outbox) EnqueueEligibleRevision(ctx context.Context, tx pgx.Tx, item intel.Item, revisionNo int) error {
	if o == nil || tx == nil {
		return nil
	}
	if !o.Enabled {
		return nil
	}
	if item.VerificationStatus != "VERIFIED" || !item.FeatureReady {
		return nil
	}
	if item.VerificationStatus == "REJECTED" {
		return nil
	}
	title := item.Title
	summary := ""
	if item.AISummary != nil {
		summary = *item.AISummary
	}
	source := ""
	if item.Source != nil {
		source = *item.Source
	}
	var urls []string
	if item.URL != nil && strings.TrimSpace(*item.URL) != "" {
		urls = append(urls, *item.URL)
	}
	facts := []string{}
	if item.CounterEvidence != nil && strings.TrimSpace(*item.CounterEvidence) != "" {
		facts = append(facts, strings.TrimSpace(*item.CounterEvidence))
	}
	judgments := []string{}
	if item.PricedInAssessment != nil && strings.TrimSpace(*item.PricedInAssessment) != "" {
		judgments = append(judgments, strings.TrimSpace(*item.PricedInAssessment))
	}
	content := ComposeResearchSummary(market.ActiveSymbol(), title, summary, source, facts, judgments, urls)
	payload := map[string]any{
		"content":          content,
		"allowed_mentions": map[string]any{"parse": []string{}},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	eventKey := EventKeyVerified(item.EventID, revisionNo)
	_, err = tx.Exec(ctx, `
INSERT INTO notification_outbox (
  event_key, channel, payload_redacted, status, attempts, next_attempt_at, created_at, updated_at
) VALUES ($1,$2,$3::jsonb,$4,0,$5,$5,$5)
ON CONFLICT (event_key) DO NOTHING
`, eventKey, o.channel(), raw, StatusPending, o.now())
	return err
}

// OutboxRow is one claimed notification record.
type OutboxRow struct {
	ID              int64
	EventKey        string
	Channel         string
	PayloadRedacted []byte
	Status          string
	Attempts        int
	FenceToken      int64
	LeaseOwner      string
}

// ClaimBatch claims due pending/expired in_progress rows with SKIP LOCKED.
func (o *Outbox) ClaimBatch(ctx context.Context, owner string, limit int) ([]OutboxRow, error) {
	if o == nil || o.Pool == nil {
		return nil, fmt.Errorf("outbox unavailable")
	}
	if limit <= 0 {
		limit = 10
	}
	now := o.now()
	leaseUntil := now.Add(o.leaseTTL())
	tx, err := o.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
WITH due AS (
  SELECT id FROM notification_outbox
  WHERE channel <> $6
    AND (
      (status = 'pending' AND next_attempt_at <= $1
        AND COALESCE(acknowledgment, '') <> $5)
      OR (
        status = 'in_progress' AND lease_until IS NOT NULL AND lease_until < $1
        AND COALESCE(acknowledgment, '') <> $5
      )
    )
  ORDER BY next_attempt_at ASC, id ASC
  FOR UPDATE SKIP LOCKED
  LIMIT $2
)
UPDATE notification_outbox o
SET status = 'in_progress',
    lease_owner = $3,
    lease_until = $4,
    fence_token = o.fence_token + 1,
    updated_at = $1
FROM due
WHERE o.id = due.id
RETURNING o.id, o.event_key, o.channel, o.payload_redacted, o.status, o.attempts, o.fence_token, o.lease_owner
`, now, limit, owner, leaseUntil, AcceptanceConsumedAck, ChannelDiscordAcceptance)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxRow
	for rows.Next() {
		var row OutboxRow
		if err := rows.Scan(&row.ID, &row.EventKey, &row.Channel, &row.PayloadRedacted, &row.Status, &row.Attempts, &row.FenceToken, &row.LeaseOwner); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// ClaimBatchAllowKey claims at most one due row matching event_key (acceptance / gated dispatch).
func (o *Outbox) ClaimBatchAllowKey(ctx context.Context, owner string, eventKey string) ([]OutboxRow, error) {
	if o == nil || o.Pool == nil {
		return nil, fmt.Errorf("outbox unavailable")
	}
	eventKey = strings.TrimSpace(eventKey)
	if eventKey == "" {
		return nil, fmt.Errorf("event_key required")
	}
	now := o.now()
	leaseUntil := now.Add(o.leaseTTL())
	tx, err := o.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
WITH due AS (
  SELECT id FROM notification_outbox
  WHERE event_key = $6
    AND channel <> $7
    AND COALESCE(acknowledgment, '') <> $5
    AND (
      (status = 'pending' AND next_attempt_at <= $1)
      OR (status = 'in_progress' AND lease_until IS NOT NULL AND lease_until < $1)
    )
  ORDER BY next_attempt_at ASC, id ASC
  FOR UPDATE SKIP LOCKED
  LIMIT $2
)
UPDATE notification_outbox o
SET status = 'in_progress',
    lease_owner = $3,
    lease_until = $4,
    fence_token = o.fence_token + 1,
    updated_at = $1
FROM due
WHERE o.id = due.id
RETURNING o.id, o.event_key, o.channel, o.payload_redacted, o.status, o.attempts, o.fence_token, o.lease_owner
`, now, 1, owner, leaseUntil, AcceptanceConsumedAck, eventKey, ChannelDiscordAcceptance)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxRow
	for rows.Next() {
		var row OutboxRow
		if err := rows.Scan(&row.ID, &row.EventKey, &row.Channel, &row.PayloadRedacted, &row.Status, &row.Attempts, &row.FenceToken, &row.LeaseOwner); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// ConsumeAcceptance locks a single pending acceptance-test row by event_key, bumps fence,
// and commits status=unknown with acknowledgment=acceptance_consumed BEFORE any external POST.
// A crash after this commit must not auto-resend; operators report and do not reclaim.
func (o *Outbox) ConsumeAcceptance(ctx context.Context, eventKey string) (*OutboxRow, error) {
	if o == nil || o.Pool == nil {
		return nil, fmt.Errorf("outbox unavailable")
	}
	eventKey = strings.TrimSpace(eventKey)
	if eventKey == "" {
		return nil, fmt.Errorf("event_key required")
	}
	now := o.now()
	tx, err := o.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var row OutboxRow
	err = tx.QueryRow(ctx, `
UPDATE notification_outbox
SET status = $1,
    acknowledgment = $2,
    fence_token = fence_token + 1,
    lease_owner = NULL,
    lease_until = NULL,
    attempts = attempts + 1,
    updated_at = $3
WHERE id = (
  SELECT id FROM notification_outbox
  WHERE event_key = $4
    AND channel = $5
    AND status = $6
    AND COALESCE(acknowledgment, '') <> $2
  ORDER BY id ASC
  FOR UPDATE SKIP LOCKED
  LIMIT 1
)
RETURNING id, event_key, channel, payload_redacted, status, attempts, fence_token, COALESCE(lease_owner, '')
`, StatusUnknown, AcceptanceConsumedAck, now, eventKey, ChannelDiscordAcceptance, StatusPending).Scan(
		&row.ID, &row.EventKey, &row.Channel, &row.PayloadRedacted, &row.Status, &row.Attempts, &row.FenceToken, &row.LeaseOwner,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("no pending acceptance row for event_key")
		}
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &row, nil
}

// CountAcceptanceChannel returns how many discord_acceptance_test rows exist (any status).
func (o *Outbox) CountAcceptanceChannel(ctx context.Context) (int, error) {
	if o == nil || o.Pool == nil {
		return 0, fmt.Errorf("outbox unavailable")
	}
	var n int
	err := o.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM notification_outbox WHERE channel = $1`, ChannelDiscordAcceptance).Scan(&n)
	return n, err
}

// InsertAcceptancePending inserts one synthetic acceptance-test outbox row (not verified news).
// Only CanonicalAcceptanceBudgetEventKey is accepted. Refuses if any acceptance-channel row already exists.
// UNIQUE(event_key) provides atomic same-key exclusion under concurrency.
func (o *Outbox) InsertAcceptancePending(ctx context.Context, eventKey string, payload []byte) error {
	if o == nil || o.Pool == nil {
		return fmt.Errorf("outbox unavailable")
	}
	eventKey = strings.TrimSpace(eventKey)
	if eventKey == "" {
		return fmt.Errorf("event_key required")
	}
	if eventKey != CanonicalAcceptanceBudgetEventKey {
		return fmt.Errorf("event_key not canonical acceptance budget key")
	}
	if len(payload) == 0 {
		return fmt.Errorf("payload required")
	}
	n, err := o.CountAcceptanceChannel(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("global acceptance budget exhausted: acceptance channel row already exists")
	}
	now := o.now()
	_, err = o.Pool.Exec(ctx, `
INSERT INTO notification_outbox (
  event_key, channel, payload_redacted, status, attempts, next_attempt_at, created_at, updated_at
) VALUES ($1,$2,$3::jsonb,$4,0,$5,$5,$5)
`, eventKey, ChannelDiscordAcceptance, payload, StatusPending, now)
	return err
}

// FinalizeAcceptanceSent marks a consumed acceptance row as sent using the pre-POST fence.
func (o *Outbox) FinalizeAcceptanceSent(ctx context.Context, id int64, fence int64, ack, messageID string) error {
	now := o.now()
	tag, err := o.Pool.Exec(ctx, `
UPDATE notification_outbox
SET status = $1, sent_at = $2, acknowledgment = $3, message_id = $4,
    lease_owner = NULL, lease_until = NULL, last_error = NULL, updated_at = $2
WHERE id = $5 AND fence_token = $6 AND status = $7 AND acknowledgment = $8
`, StatusSent, now, nullIfEmpty(ack), nullIfEmpty(messageID), id, fence, StatusUnknown, AcceptanceConsumedAck)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("stale fence or acceptance row not consumable")
	}
	return nil
}

// FinalizeAcceptancePermanent marks a consumed acceptance row permanently failed (same fence).
func (o *Outbox) FinalizeAcceptancePermanent(ctx context.Context, id int64, fence int64, errMsg string) error {
	now := o.now()
	tag, err := o.Pool.Exec(ctx, `
UPDATE notification_outbox
SET status = $1, last_error = $2, lease_owner = NULL, lease_until = NULL, updated_at = $3
WHERE id = $4 AND fence_token = $5 AND status = $6 AND acknowledgment = $7
`, StatusFailedPermanent, truncateErr(errMsg), now, id, fence, StatusUnknown, AcceptanceConsumedAck)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("stale fence or acceptance row not consumable")
	}
	return nil
}

// FinalizeAcceptanceUnknown keeps terminal unknown after ambiguous post-send (same fence; no retry).
func (o *Outbox) FinalizeAcceptanceUnknown(ctx context.Context, id int64, fence int64, errMsg string) error {
	now := o.now()
	tag, err := o.Pool.Exec(ctx, `
UPDATE notification_outbox
SET status = $1, last_error = $2, lease_owner = NULL, lease_until = NULL, updated_at = $3
WHERE id = $4 AND fence_token = $5 AND status = $6 AND acknowledgment = $7
`, StatusUnknown, truncateErr(errMsg), now, id, fence, StatusUnknown, AcceptanceConsumedAck)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("stale fence or acceptance row not consumable")
	}
	return nil
}

// MarkSent fences a successful acknowledgment.
func (o *Outbox) MarkSent(ctx context.Context, id int64, fence int64, ack, messageID string) error {
	now := o.now()
	tag, err := o.Pool.Exec(ctx, `
UPDATE notification_outbox
SET status = $1, sent_at = $2, acknowledgment = $3, message_id = $4,
    lease_owner = NULL, lease_until = NULL, last_error = NULL, updated_at = $2
WHERE id = $5 AND fence_token = $6 AND status = 'in_progress'
`, StatusSent, now, nullIfEmpty(ack), nullIfEmpty(messageID), id, fence)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("stale fence or row not in progress")
	}
	return nil
}

// MarkRetry schedules another attempt after a transient failure.
func (o *Outbox) MarkRetry(ctx context.Context, id int64, fence int64, attempts int, errMsg string) error {
	now := o.now()
	next := now.Add(NextBackoff(attempts, DefaultBackoffStart, DefaultBackoffCap))
	status := StatusPending
	if attempts >= o.maxAttempts() {
		status = StatusDead
	}
	tag, err := o.Pool.Exec(ctx, `
UPDATE notification_outbox
SET status = $1, attempts = $2, next_attempt_at = $3, last_error = $4,
    lease_owner = NULL, lease_until = NULL, updated_at = $5
WHERE id = $6 AND fence_token = $7 AND status = 'in_progress'
`, status, attempts, next, truncateErr(errMsg), now, id, fence)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("stale fence or row not in progress")
	}
	return nil
}

// MarkPermanent records a non-retryable destination/auth failure.
func (o *Outbox) MarkPermanent(ctx context.Context, id int64, fence int64, errMsg string) error {
	now := o.now()
	tag, err := o.Pool.Exec(ctx, `
UPDATE notification_outbox
SET status = $1, last_error = $2, lease_owner = NULL, lease_until = NULL, updated_at = $3
WHERE id = $4 AND fence_token = $5 AND status = 'in_progress'
`, StatusFailedPermanent, truncateErr(errMsg), now, id, fence)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("stale fence or row not in progress")
	}
	return nil
}

// MarkUnknown records ambiguous timeout-after-possible-accept.
func (o *Outbox) MarkUnknown(ctx context.Context, id int64, fence int64, errMsg string) error {
	now := o.now()
	tag, err := o.Pool.Exec(ctx, `
UPDATE notification_outbox
SET status = $1, last_error = $2, lease_owner = NULL, lease_until = NULL, updated_at = $3
WHERE id = $4 AND fence_token = $5 AND status = 'in_progress'
`, StatusUnknown, truncateErr(errMsg), now, id, fence)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("stale fence or row not in progress")
	}
	return nil
}

func nullIfEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func truncateErr(s string) string {
	s = RedactSecrets(strings.TrimSpace(s))
	if len(s) > 500 {
		return s[:500]
	}
	return s
}
