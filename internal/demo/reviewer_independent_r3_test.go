// ADOPTED INDEPENDENT REVIEW PROPERTIES — QTRS-DEMO-MVP-001 / r3 → r4.
//
// PROVENANCE. Written by the independent Reviewer, not the Developer. Source:
//   /Users/usagi/OpenBot/Agents/agent-dc6fee8d-e0ed-4459-80de-615f3963ed1f/tmp/demo-mvp-r3-review/independent_demo_r3_test.go
//   SHA-256 8e66a22996137c9a8c0155a8b18ea2dbd297652331a40be75eb223fd88119b2d
// described in DEMO_MVP_001_R3_INDEPENDENT_REVIEW.md
//   SHA-256 421bf923b2c6cc8eaa396cf0b622aca67bc9f4a22dc8c8ee64effe716796f1a0
// The properties in this file that FAILED against frozen r3 are recorded in
// that report. Bodies, inputs and assertions are byte-identical to the source
// after this comment; only gofmt was applied. Do not weaken them.

package demo

import (
	"context"
	"net/http"
	"testing"
)

func TestIndependentR3SequencedStopCancelUsesConditionalEndpoint(t *testing.T) {
	for _, id := range []string{"qtrs-entry-stop", "qtrs-entry-tp", "qtrs-entry-s1", "qtrs-entry-t1"} {
		t.Run(id, func(t *testing.T) {
			f := newOrderFixture(t)
			f.on(http.MethodDelete, PathAlgoOrder, `{"algoId":9,"clientAlgoId":"`+id+`","algoStatus":"CANCELED"}`)
			f.onStatus(http.MethodDelete, PathOrder, 400, `{"code":-2011,"msg":"Unknown order sent"}`)
			c := f.orderClient(t, activeGate())
			_, err := c.CancelOrder(context.Background(), id)
			if len(f.Requests) != 1 {
				t.Fatalf("requests=%d", len(f.Requests))
			}
			t.Logf("id=%s path=%s err=%v", id, f.Requests[0].Path, err)
			if f.Requests[0].Path != PathAlgoOrder || err != nil {
				t.Fatal("sequenced protective id sent to standard cancellation endpoint")
			}
		})
	}
}

func TestIndependentR3LookupRejectsWrongIdentityAndMissingStatus(t *testing.T) {
	for name, body := range map[string]string{
		"wrong identity": `{"orderId":99,"clientOrderId":"other","symbol":"ETHUSDT","status":"FILLED"}`,
		"missing state":  `{"orderId":99,"clientOrderId":"unknown-exit","symbol":"BTCUSDT"}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newOrderFixture(t)
			f.on(http.MethodGet, PathOrder, body)
			c := f.orderClient(t, activeGate())
			r, found, err := c.OrderByClientID(context.Background(), "unknown-exit")
			t.Logf("found=%v err=%v symbol=%s client=%s state=%s", found, err, r.Symbol, r.ClientOrderID, r.Status)
			if found && err == nil {
				t.Fatal("malformed or unrelated response reported as a verified lookup")
			}
		})
	}
}
