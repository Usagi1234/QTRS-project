// ADOPTED INDEPENDENT REVIEW PROPERTIES — QTRS-DEMO-MVP-001 / r4 → r5.
//
// PROVENANCE. Written by the independent Reviewer, not the Developer. Source:
//   /Users/usagi/OpenBot/Agents/agent-dc6fee8d-e0ed-4459-80de-615f3963ed1f/tmp/demo-mvp-r4-review/independent_market_r4_test.go
//   SHA-256 d5a430c65308c84b77998c1659fe3a6c8be34ee8a0fe3f6d772afd0bde466c89
// described in DEMO_MVP_001_R4_INDEPENDENT_REVIEW.md
//   SHA-256 596debabd6c2b947f076b7c84f26e33a250ec0cbe916f25cd0131e7b9297e560
// The properties in this file that FAILED against frozen r4 are recorded in
// that report. Bodies, inputs and assertions are byte-identical to the source
// after this comment. Do not weaken them.

package market

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestIndependentR4ObservationClockIsLoopbackOnly(t *testing.T) {
	fixed := time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	c, e := NewLoopbackVenueClientAt(srv.URL, func() time.Time { return fixed })
	if e != nil || !c.observedNow().Equal(fixed) {
		t.Fatalf("loopback clock: %v", e)
	}
	for _, base := range []string{"https://fapi.binance.com", "https://example.com", "http://127.0.0.1.evil.invalid"} {
		if _, e = NewLoopbackVenueClientAt(base, func() time.Time { return fixed }); e == nil {
			t.Fatalf("nonloopback clock accepted: %s", base)
		}
	}
	p := NewPublicClient()
	before := time.Now().UTC()
	got := p.observedNow()
	after := time.Now().UTC()
	if p.observedClock != nil || p.testBase != nil || got.Before(before) || got.After(after) {
		t.Fatal("production clock/target changed")
	}
	t.Log("fixed loopback clock accepted; nonloopback bases refused before IO; production uses wall clock and pinned host")
}
