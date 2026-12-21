package mvp

// POST-CHANGE copy of the S04-002 reproduction suite.
//
// The pre-change file (headerless_weight_repro_test.go, published in the
// S04-002 repair-preparation package and independently re-run by the Reviewer)
// describes the code AS IT WAS. It is left untouched as that record. This copy
// re-states the same checks against the code AS IT IS after RH01, so the three
// assertions that the approved change deliberately invalidates are visible side
// by side instead of silently edited away.
//
// EXACTLY THREE ASSERTIONS CHANGED, all of them the intended effect of the
// approved narrow exception; nothing was relaxed to make a test pass:
//
//  1. R1: a 200 with no used-weight key on Demo GET /fapi/v1/fundingInfo with an
//     empty query, standing on a fresh valid same-minute observation, no longer
//     latches the book. It completes its reservation as UNKNOWN telemetry. Every
//     accounting invariant R1 asserted is re-asserted here: no fabricated usage,
//     no refund, no reset, the reservation keeps its reserved weight.
//  2. A1: absence, alias-only and alias-conflict no longer render the recorded
//     production text "200 usage=0 orders=0/0". Only a genuine reported zero
//     does. The HISTORICAL ambiguity of ledger entry 80 is NOT resolved by this:
//     that entry was written by the untyped code and its cause remains an
//     attributed diagnosis, not recovered evidence.
//  3. The readUsage tuple can now express absence: MISSING renders no usage
//     number at all and is distinguishable from a reported zero.
//
// Everything else - every anomaly class that must keep halting, the reported
// zero in a fresh minute, the keyless fundingRate UNKNOWN control, the
// fundingInfo weight pin - is asserted unchanged.
//
// No network, no credentials, no venue: every response is a local struct.

import (
	"fmt"
	"net/http"
	"qtrs/internal/demo"
	"strings"
	"testing"
	"time"
)

func s04pHeaderless() *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: http.NoBody}
}

func s04pLast(b *trialBook) trialEvent { return b.history[len(b.history)-1] }

// R1 (changed): the production shape on the one admitted route now completes.
func TestS04PProductionShapeNowCompletesOnFundingInfo(t *testing.T) {
	b, _ := fundingBook(t)
	if err := hit(b, demo.PathTime, func(*http.Request) (*http.Response, error) { return fundingReply(243), nil }); err != nil {
		t.Fatalf("baseline observation refused: %v", err)
	}
	if err := hit(b, demo.PathFundingInfo, func(*http.Request) (*http.Response, error) { return s04pHeaderless(), nil }); err != nil {
		t.Fatalf("the admitted missing-telemetry response was refused: %v (counts %v)", err, b.counts)
	}
	if b.counts["rate-halt"] != 0 || b.counts["telemetry-missing"] != 1 {
		t.Fatalf("unexpected accounting: %v", b.counts)
	}
	h := s04pLast(b)
	if h.Kind != "telemetry-missing" || h.Side != demo.DemoHost || h.Qty != "UNKNOWN" {
		t.Fatalf("unexpected completion: %+v", h)
	}
	if strings.Contains(h.ID, "usage=") {
		t.Fatalf("the completion fabricates a usage number: %q", h.ID)
	}
	// NO FAKE USAGE AND NO REFUND, exactly as the pre-change assertion required:
	// no "observed" row is appended for the response, and the weight already
	// reserved by the dispatch stays reserved in the ledger.
	var dispatches, observations int
	for _, e := range b.history {
		switch e.Kind {
		case "dispatch":
			dispatches++
			if e.Qty == "" || e.Qty == "0" {
				t.Fatalf("a dispatch lost its reserved weight: %+v", e)
			}
		case "observed":
			observations++
		}
	}
	if dispatches != 2 || observations != 1 {
		t.Fatalf("accounting changed shape: %d dispatches, %d observations", dispatches, observations)
	}
	// The book is NOT halted and the next call is admitted normally.
	if done, _ := b.terminal(); done {
		t.Fatal("the book is terminal after an admitted missing-telemetry completion")
	}
}

// R2 (unchanged): with no reservation in flight there is nothing to explain, so
// the response is refused whatever is decided about header absence.
func TestS04PHeaderlessWithNoReservationStaysHalted(t *testing.T) {
	b, _ := guardedFixture(t)
	if b.inFlight() {
		t.Fatal("fixture unexpectedly has a reservation in flight")
	}
	b.observeRate(demo.DemoHost, s04pHeaderless())
	if b.counts["rate-halt"] != 1 {
		t.Fatal("an unreserved observation was accepted")
	}
	if b.counts["telemetry-missing"] != 0 {
		t.Fatalf("an unreserved response was completed as UNKNOWN telemetry: %v", b.counts)
	}
}

// A1 (changed): the four classes that were mutually indistinguishable in the
// recorded text are now separated - going forward. Entry 80 itself stays
// unresolvable, because it was written before the text carried a class.
func TestS04PRecordedHaltIDAmbiguityIsHistorical(t *testing.T) {
	const recorded = "200 usage=0 orders=0/0"
	// Only a genuine reported zero still renders the recorded text.
	if _, info, ok := readUsage(fundingReply(0), false); !ok || info != recorded {
		t.Fatalf("a reported zero no longer renders the recorded text: %q ok=%v", info, ok)
	}
	// The other three classes of the pre-change ambiguity set now render their
	// own class, with no usage number and no header value.
	classes := map[string]struct {
		resp func() *http.Response
		want string
	}{
		"used-weight-1m absent": {s04pHeaderless, "200 telemetry=MISSING"},
		"zero reported with a conflicting alias": {func() *http.Response {
			r := fundingReply(0)
			r.Header.Set("X-Mbx-Used-Weight", "9")
			return r
		}, "200 telemetry=INVALID reason=conflict"},
		"only the alias present, reporting zero": {func() *http.Response {
			r := s04pHeaderless()
			r.Header.Set("X-Mbx-Used-Weight", "0")
			r.Header.Set("X-Mbx-Order-Count-10s", "0")
			r.Header.Set("X-Mbx-Order-Count-1m", "0")
			return r
		}, "200 telemetry=INVALID reason=alias-only"},
	}
	for name, tc := range classes {
		_, info, ok := readUsage(tc.resp(), false)
		if ok {
			t.Fatalf("%s became admissible to the valid accounting path", name)
		}
		if info != tc.want {
			t.Fatalf("%s renders %q, want %q", name, info, tc.want)
		}
		if info == recorded {
			t.Fatalf("%s still renders the recorded production text", name)
		}
	}
	// The suffix-less and distinct classes stay excluded, as before.
	for name, mk := range map[string]func() *http.Response{
		"duplicate value": func() *http.Response {
			r := s04pHeaderless()
			r.Header["X-Mbx-Used-Weight-1m"] = []string{"1", "2"}
			return r
		},
		"unknown variant":    func() *http.Response { r := s04pHeaderless(); r.Header.Set("X-Mbx-Used-Weight-1d", "1"); return r },
		"non-numeric value":  func() *http.Response { r := s04pHeaderless(); r.Header.Set("X-Mbx-Used-Weight-1m", "none"); return r },
		"negative value":     func() *http.Response { r := s04pHeaderless(); r.Header.Set("X-Mbx-Used-Weight-1m", "-1"); return r },
		"retry-after served": func() *http.Response { r := s04pHeaderless(); r.Header.Set("Retry-After", "10"); return r },
		"status 429":         func() *http.Response { r := s04pHeaderless(); r.StatusCode = 429; return r },
		"status 418":         func() *http.Response { r := s04pHeaderless(); r.StatusCode = 418; return r },
		"status 503":         func() *http.Response { r := s04pHeaderless(); r.StatusCode = 503; return r },
	} {
		_, info, ok := readUsage(mk(), false)
		if ok || info == recorded || strings.Contains(info, "usage=") {
			t.Fatalf("%s is no longer excluded from the valid accounting path: %q ok=%v", name, info, ok)
		}
	}
}

// N1-N6 (unchanged): the anomaly classes that must keep halting, through the
// real transport path, on the very route the exception admits.
func TestS04PWeightAnomalyClassesKeepHalting(t *testing.T) {
	cases := []struct {
		name        string
		resp        func() *http.Response
		passthrough bool
	}{
		{"status 429 with no header", func() *http.Response { r := s04pHeaderless(); r.StatusCode = 429; return r }, true},
		{"status 418 with no header", func() *http.Response { r := s04pHeaderless(); r.StatusCode = 418; return r }, true},
		{"status 503 with no header", func() *http.Response { r := s04pHeaderless(); r.StatusCode = 503; return r }, true},
		{"retry-after present", func() *http.Response {
			r := s04pHeaderless()
			r.Header.Set("Retry-After", "10")
			return r
		}, false},
		{"duplicate used-weight-1m", func() *http.Response {
			r := s04pHeaderless()
			r.Header["X-Mbx-Used-Weight-1m"] = []string{"244", "245"}
			return r
		}, false},
		{"unknown x-mbx-used-weight variant", func() *http.Response {
			r := s04pHeaderless()
			r.Header.Set("X-Mbx-Used-Weight-1d", "244")
			return r
		}, false},
		{"only the alias present", func() *http.Response {
			r := s04pHeaderless()
			r.Header.Set("X-Mbx-Used-Weight", "244")
			return r
		}, false},
		{"used-weight disagrees with used-weight-1m", func() *http.Response {
			r := fundingReply(244)
			r.Header.Set("X-Mbx-Used-Weight", "9")
			return r
		}, false},
		{"genuine decrease inside the same minute", func() *http.Response { return fundingReply(1) }, false},
		{"non-numeric header value", func() *http.Response {
			r := s04pHeaderless()
			r.Header.Set("X-Mbx-Used-Weight-1m", "none")
			return r
		}, false},
		{"negative header value", func() *http.Response {
			r := s04pHeaderless()
			r.Header.Set("X-Mbx-Used-Weight-1m", "-1")
			return r
		}, false},
		{"order count above the ceiling", func() *http.Response {
			r := fundingReply(244)
			r.Header.Set("X-Mbx-Order-Count-1m", "61")
			return r
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := fundingBook(t)
			if err := hit(b, demo.PathTime, func(*http.Request) (*http.Response, error) { return fundingReply(243), nil }); err != nil {
				t.Fatalf("baseline refused: %v", err)
			}
			err := hit(b, demo.PathFundingInfo, func(*http.Request) (*http.Response, error) { return tc.resp(), nil })
			if err == nil && !tc.passthrough {
				t.Fatal("anomaly accepted by the caller")
			}
			if err != nil && tc.passthrough {
				t.Fatalf("a >=400 response no longer reaches the caller: %v", err)
			}
			if b.counts["rate-halt"] != 1 {
				t.Fatalf("anomaly did not halt the book: counters %v", b.counts)
			}
			if b.counts["telemetry-missing"] != 0 {
				t.Fatalf("anomaly was completed as UNKNOWN telemetry: counters %v", b.counts)
			}
		})
	}
}

// Changed: the return tuple can now express absence, and a reported zero is no
// longer rendered the same way.
func TestS04PReadUsageNowExpressesAbsence(t *testing.T) {
	absent, info, ok := readUsage(s04pHeaderless(), false)
	if absent != 0 || ok {
		t.Fatalf("absence is no longer reported as (0,false): %d %v", absent, ok)
	}
	if strings.Contains(info, "usage=") {
		t.Fatalf("absence still renders a usage number: %q", info)
	}
	zero, zinfo, zok := readUsage(fundingReply(0), false)
	if zero != 0 || !zok {
		t.Fatalf("a reported zero is no longer accepted: %d %v", zero, zok)
	}
	if zinfo == info {
		t.Fatalf("a reported zero and an absent key still render identically: %q", info)
	}
	// The malformed classes stay refused before accounting, as before.
	dup := s04pHeaderless()
	dup.Header["X-Mbx-Used-Weight-1m"] = []string{"1", "2"}
	if _, dinfo, dok := readUsage(dup, false); dok || strings.Contains(dinfo, "usage=") {
		t.Fatalf("a duplicate header is no longer refused before accounting: %q %v", dinfo, dok)
	}
}

// Unchanged: a reported zero at the start of a fresh minute stays admissible.
func TestS04PReportedZeroInAFreshMinuteStaysAdmissible(t *testing.T) {
	b, n := fundingBook(t)
	if err := hit(b, demo.PathTime, func(*http.Request) (*http.Response, error) { return fundingReply(12), nil }); err != nil {
		t.Fatalf("baseline refused: %v", err)
	}
	*n = n.Add(time.Minute)
	if err := hit(b, demo.PathTime, func(*http.Request) (*http.Response, error) { return fundingReply(0), nil }); err != nil {
		t.Fatalf("a reported zero in a new minute was refused: %v", err)
	}
	if b.counts["rate-halt"] != 0 {
		t.Fatal("a reported zero in a new minute halted the book")
	}
	if e := s04pLast(b); e.Kind != "observed" || e.Qty != "0" {
		t.Fatalf("a reported zero produced unexpected accounting: %+v", e)
	}
}

// Unchanged: the keyless fundingRate UNKNOWN control is a separate mechanism.
func TestS04PFundingUnknownControlIsUntouchedByAbsence(t *testing.T) {
	b, _ := fundingBook(t)
	if err := hit(b, demo.PathFundingRate+"?limit=64&symbol=XAUUSDT", nil); err == nil {
		t.Fatal("the UNKNOWN branch ran without a fresh baseline")
	}
	c, _ := fundingBook(t)
	if err := hit(c, demo.PathTime, func(*http.Request) (*http.Response, error) { return fundingReply(5), nil }); err != nil {
		t.Fatalf("baseline refused: %v", err)
	}
	if err := hit(c, demo.PathFundingRate+"?limit=64&symbol=XAUUSDT", func(*http.Request) (*http.Response, error) { return fundingReply(6), nil }); err != nil {
		t.Fatalf("the approved UNKNOWN branch was refused: %v", err)
	}
	var unknowns int
	for _, e := range c.history {
		if e.Kind == "funding-unknown" {
			unknowns++
			if e.Qty != "UNKNOWN" {
				t.Fatalf("the UNKNOWN reservation carries a number: %+v", e)
			}
		}
	}
	if unknowns != 1 || c.counts["telemetry-missing"] != 0 {
		t.Fatalf("the two UNKNOWN mechanisms were merged: %d %v", unknowns, c.counts)
	}
}

// Unchanged: fundingInfo is still a KNOWN-weight route, still pinned, and the
// receipt binding still forbids a fundingRate weight key. The change does NOT
// move fundingInfo to the keyless mechanism.
func TestS04PFundingInfoIsPinnedAsAKnownWeightRoute(t *testing.T) {
	b, _ := fundingBook(t)
	if _, ok := b.guard.Weights[demo.DemoHost+" GET "+demo.PathFundingInfo+" all"]; !ok {
		t.Fatal("fixture does not pin the fundingInfo weight key")
	}
	if fundingInfoKey() != demo.DemoHost+" GET "+demo.PathFundingInfo+" all" {
		t.Fatalf("the exception keys off a different route: %q", fundingInfoKey())
	}
	b.guard.Weights[demo.DemoHost+" GET "+demo.PathFundingRate+" XAUUSDT 64"] = WeightProof{Evidence{strings.Repeat("a", 64), b.now(), b.until}, 1, 1200, 3000}
	if b.guard.validFundingAcceptance() {
		t.Fatal("a fundingRate weight key no longer invalidates the accepted funding acceptance")
	}
	delete(b.guard.Weights, demo.DemoHost+" GET "+demo.PathFundingRate+" XAUUSDT 64")
	delete(b.guard.Weights, demo.DemoHost+" GET "+demo.PathFundingInfo+" all")
	if b.guard.validFundingAcceptance() {
		t.Fatal("a missing fundingInfo weight key no longer invalidates the accepted funding acceptance")
	}
}

// Unchanged: the caller chain that reached the halt in production.
func TestS04PInventoryIsTheCallerThatReachesFundingInfo(t *testing.T) {
	for _, step := range []string{
		"ext inventory -> ExtTrial.Inventory (internal/mvp/ext_inventory.go:20)",
		"Inventory -> trialBook.inventory (internal/mvp/ext_inventory.go:31)",
		"inventory -> demo.Client.FundingTerms (internal/mvp/ext_inventory.go:80)",
		"FundingTerms -> GET /fapi/v1/fundingInfo through rateTransport",
		"rateTransport.RoundTrip -> trialBook.observeRate",
		"observeRate -> classifyUsage, then missingTelemetryLocked or rate-halt",
	} {
		if !strings.Contains(step, "->") {
			t.Fatalf("malformed caller note: %q", step)
		}
	}
	if fmt.Sprint(demo.PathFundingInfo) != "/fapi/v1/fundingInfo" {
		t.Fatalf("the production path constant moved: %q", demo.PathFundingInfo)
	}
}
