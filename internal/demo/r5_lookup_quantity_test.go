package demo

// QTRS-DEMO-MVP-001 r5 (R4-02): the order lookup checks the RELATION between
// original quantity, executed quantity and status in exact decimals, for
// standard quantity orders, while close-position orders keep their own
// quantity-free semantics. Anything inconsistent is ErrLookupUnverified.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
)

func TestR5LookupQuantityStatusConsistency(t *testing.T) {
	cases := []struct {
		name, status, orig, exec string
		closePos, valid          bool
	}{
		// valid standard orders
		{"new nothing executed", "NEW", "0.002", "0", false, true},
		{"new zero with fraction", "NEW", "0.002", "0.000", false, true},
		{"partial", "PARTIALLY_FILLED", "0.002", "0.001", false, true},
		{"filled", "FILLED", "0.002", "0.002", false, true},
		{"filled trailing zeros", "FILLED", "0.0020", "0.002000", false, true},
		{"filled leading zero int", "FILLED", "00.002", "0.002", false, true},
		{"canceled partly executed", "CANCELED", "0.002", "0.001", false, true},
		{"canceled nothing executed", "CANCELED", "0.002", "0", false, true},
		{"expired nothing executed", "EXPIRED", "0.002", "0", false, true},
		{"expired in match", "EXPIRED_IN_MATCH", "0.002", "0", false, true},
		{"rejected", "REJECTED", "0.002", "0", false, true},
		{"large integer part", "FILLED", "12.5", "12.50", false, true},
		{"finest precision partial", "PARTIALLY_FILLED", "0.00000002", "0.00000001", false, true},
		// invalid relation
		{"executed exceeds original", "PARTIALLY_FILLED", "0.002", "0.003", false, false},
		{"exceeds by the last digit", "CANCELED", "0.00000002", "0.00000003", false, false},
		{"exceeds across magnitude", "FILLED", "0.9", "10", false, false},
		{"zero original", "PARTIALLY_FILLED", "0", "0.001", false, false},
		{"zero original new", "NEW", "0.000", "0", false, false},
		// invalid status consistency
		{"new with execution", "NEW", "0.002", "0.001", false, false},
		{"rejected with execution", "REJECTED", "0.002", "0.002", false, false},
		{"partial with nothing", "PARTIALLY_FILLED", "0.002", "0", false, false},
		{"partial with everything", "PARTIALLY_FILLED", "0.002", "0.0020", false, false},
		{"filled short", "FILLED", "0.002", "0.001", false, false},
		{"filled with nothing", "FILLED", "0.002", "0", false, false},
		// invalid precision / format (already refused by the format check)
		{"exponent executed", "PARTIALLY_FILLED", "0.002", "1e-3", false, false},
		{"negative executed", "PARTIALLY_FILLED", "0.002", "-0.001", false, false},
		{"trailing point", "FILLED", "0.002", "0.", false, false},
		// close-position orders: no fixed quantity, quantity-free rules only
		{"close position new", "NEW", "0", "0", true, true},
		{"close position filled", "FILLED", "0", "0.0019", true, true},
		{"close position canceled", "CANCELED", "0", "0", true, true},
		{"close position new executed", "NEW", "0", "0.001", true, false},
		{"close position filled nothing", "FILLED", "0", "0", true, false},
		{"close position with qty exceeded", "FILLED", "0.002", "0.003", true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newOrderFixture(t)
			f.on(http.MethodGet, PathOrder, fmt.Sprintf(`{"orderId":9,"clientOrderId":"qtrs-exit-123",`+
				`"symbol":"BTCUSDT","status":%q,"side":"SELL","type":"MARKET","origQty":%q,"executedQty":%q,`+
				`"closePosition":%t}`, c.status, c.orig, c.exec, c.closePos))
			o := f.orderClient(t, activeGate())
			rep, found, err := o.OrderByClientID(context.Background(), "qtrs-exit-123")
			if c.valid {
				if err != nil || !found || rep.ExecutedQty != c.exec {
					t.Fatalf("a consistent answer was refused: found=%t err=%v", found, err)
				}
				return
			}
			if found || !errors.Is(err, ErrLookupUnverified) {
				t.Fatalf("an inconsistent answer was accepted: found=%t err=%v rep=%+v", found, err, rep)
			}
		})
	}
}

func TestR5ExactDecimalComparison(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"0", "0.000", 0}, {"0.002", "0.0020", 0}, {"00.1", "0.1", 0},
		{"0.002", "0.003", -1}, {"0.1", "0.09999999", 1}, {"10", "9.99999999", 1},
		{"0.00000001", "0", 1}, {"123.4", "123.40000001", -1},
	} {
		if got := cmpExactDecimal(c.a, c.b); got != c.want {
			t.Fatalf("cmp(%s,%s)=%d want %d", c.a, c.b, got, c.want)
		}
		if got := cmpExactDecimal(c.b, c.a); got != -c.want {
			t.Fatalf("cmp(%s,%s)=%d want %d", c.b, c.a, got, -c.want)
		}
	}
}
