package notification

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// AcceptancePayload builds the fixed synthetic Discord JSON (not verified news).
func AcceptancePayload() ([]byte, error) {
	payload := map[string]any{
		"content":          FixedAcceptanceContent,
		"allowed_mentions": map[string]any{"parse": []string{}},
	}
	return json.Marshal(payload)
}

// RunAcceptanceSend consumes one pending acceptance row by event_key, then performs
// exactly one transport attempt. No automatic retry. Crash after consume must be reported, not resent.
func RunAcceptanceSend(ctx context.Context, outbox *Outbox, transport Transport, eventKey string) (string, error) {
	if outbox == nil || transport == nil {
		return "", fmt.Errorf("acceptance sender misconfigured")
	}
	eventKey = strings.TrimSpace(eventKey)
	if eventKey == "" {
		return "", fmt.Errorf("event_key required")
	}
	row, err := outbox.ConsumeAcceptance(ctx, eventKey)
	if err != nil {
		return "", err
	}
	res := transport.Send(ctx, row.PayloadRedacted)
	switch res.Kind {
	case "sent":
		if err := outbox.FinalizeAcceptanceSent(ctx, row.ID, row.FenceToken, res.Ack, res.MessageID); err != nil {
			return "sent_finalize_error", err
		}
		return "sent", nil
	case "unknown":
		if err := outbox.FinalizeAcceptanceUnknown(ctx, row.ID, row.FenceToken, errString(res.Err)); err != nil {
			return "unknown_finalize_error", err
		}
		return "unknown", fmt.Errorf("acceptance send ambiguous: %w", res.Err)
	case "retryable":
		// One-attempt acceptance: map retryable to permanent; do not reschedule.
		if err := outbox.FinalizeAcceptancePermanent(ctx, row.ID, row.FenceToken, errString(res.Err)); err != nil {
			return "retryable_finalize_error", err
		}
		return "failed_permanent", fmt.Errorf("acceptance send retryable treated permanent: %w", res.Err)
	default:
		if err := outbox.FinalizeAcceptancePermanent(ctx, row.ID, row.FenceToken, errString(res.Err)); err != nil {
			return "permanent_finalize_error", err
		}
		return "failed_permanent", fmt.Errorf("acceptance send permanent: %w", res.Err)
	}
}
