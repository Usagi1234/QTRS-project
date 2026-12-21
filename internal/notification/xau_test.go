package notification

import (
	"context"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qtrs/internal/intel"
	"strings"
	"testing"
)

type capturedOutbox struct {
	pgx.Tx
	content string
}

func (c *capturedOutbox) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	c.content = string(args[2].([]byte))
	return pgconn.CommandTag{}, nil
}
func TestXAUVerifiedOutbox(t *testing.T) {
	tx := &capturedOutbox{}
	o := Outbox{Enabled: true}
	if e := o.EnqueueEligibleRevision(context.Background(), tx, intel.Item{VerificationStatus: "VERIFIED", FeatureReady: true, Title: "gold"}, 1); e != nil || !strings.Contains(tx.content, "XAUUSDT") || strings.Contains(tx.content, "BTCUSDT") {
		t.Fatal(e, tx.content)
	}
}
