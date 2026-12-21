// ADOPTED INDEPENDENT REVIEW PROPERTIES — QTRS-DEMO-MVP-001 / r4 → r5.
//
// PROVENANCE. Written by the independent Reviewer, not the Developer. Source:
//   /Users/usagi/OpenBot/Agents/agent-dc6fee8d-e0ed-4459-80de-615f3963ed1f/tmp/demo-mvp-r4-review/independent_demo_r4_test.go
//   SHA-256 12023a2a49f59cccfceafc713ae380a435574aa25d8a3ced36e23fcb3d63755b
// described in DEMO_MVP_001_R4_INDEPENDENT_REVIEW.md
//   SHA-256 596debabd6c2b947f076b7c84f26e33a250ec0cbe916f25cd0131e7b9297e560
// The properties in this file that FAILED against frozen r4 are recorded in
// that report. Bodies, inputs and assertions are byte-identical to the source
// after this comment. Do not weaken them.

package demo

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
)

func TestIndependentR4LookupQuantityEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, orig, exec string
		valid            bool
	}{
		{"legitimate partial", "0.002", "0.001", true},
		{"negative executed", "0.002", "-0.001", false},
		{"exponent original", "2e-3", "0.001", false},
		{"missing executed", "0.002", "", false},
		{"executed exceeds original", "0.002", "0.003", false},
		{"zero original positive fill", "0", "0.001", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOrderFixture(t)
			b, _ := json.Marshal(map[string]any{"orderId": 99, "clientOrderId": "qtrs-exit-123", "symbol": "BTCUSDT", "status": "PARTIALLY_FILLED", "side": "SELL", "type": "MARKET", "origQty": tc.orig, "executedQty": tc.exec, "avgPrice": "100000"})
			f.on(http.MethodGet, PathOrder, string(b))
			c := f.orderClient(t, activeGate())
			r, found, err := c.OrderByClientID(context.Background(), "qtrs-exit-123")
			t.Logf("orig=%s exec=%s verified=%v err=%v", r.OrigQty, r.ExecutedQty, found, err)
			if tc.valid {
				if !found || err != nil {
					t.Fatalf("valid answer refused: %v", err)
				}
			} else if found || !errors.Is(err, ErrLookupUnverified) {
				t.Fatal("inconsistent quantity answer was accepted as order evidence")
			}
		})
	}
}
