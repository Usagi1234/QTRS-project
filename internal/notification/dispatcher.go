package notification

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Dispatcher claims outbox rows and invokes Transport outside the DB transaction.
type Dispatcher struct {
	Outbox    *Outbox
	Transport Transport
	Owner     string
	BatchSize int
	Enabled   bool
	// AllowEventKey when nonempty restricts claims to that exact event_key (gated dispatch).
	AllowEventKey string
}

// RunOnce processes one claim batch. Network calls happen after DB claim commit.
func (d *Dispatcher) RunOnce(ctx context.Context) (int, error) {
	if d == nil || d.Outbox == nil || d.Transport == nil {
		return 0, fmt.Errorf("dispatcher misconfigured")
	}
	if !d.Enabled {
		return 0, nil
	}
	owner := d.Owner
	if owner == "" {
		owner = "qtrs-notify"
	}
	var batch []OutboxRow
	var err error
	if key := strings.TrimSpace(d.AllowEventKey); key != "" {
		batch, err = d.Outbox.ClaimBatchAllowKey(ctx, owner, key)
	} else {
		batch, err = d.Outbox.ClaimBatch(ctx, owner, d.BatchSize)
	}
	if err != nil {
		return 0, err
	}
	for _, row := range batch {
		res := d.Transport.Send(ctx, row.PayloadRedacted)
		attempts := row.Attempts + 1
		switch res.Kind {
		case "sent":
			if err := d.Outbox.MarkSent(ctx, row.ID, row.FenceToken, res.Ack, res.MessageID); err != nil {
				return len(batch), err
			}
		case "retryable":
			_ = res.RetryAfter
			if err := d.Outbox.MarkRetry(ctx, row.ID, row.FenceToken, attempts, errString(res.Err)); err != nil {
				return len(batch), err
			}
		case "unknown":
			if err := d.Outbox.MarkUnknown(ctx, row.ID, row.FenceToken, errString(res.Err)); err != nil {
				return len(batch), err
			}
		default:
			if err := d.Outbox.MarkPermanent(ctx, row.ID, row.FenceToken, errString(res.Err)); err != nil {
				return len(batch), err
			}
		}
	}
	return len(batch), nil
}

// RunLoop polls until context cancellation.
func (d *Dispatcher) RunLoop(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if _, err := d.RunOnce(ctx); err != nil && ctx.Err() == nil {
			// Keep looping; surface via return only on cancel.
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return RedactSecrets(err.Error())
}
