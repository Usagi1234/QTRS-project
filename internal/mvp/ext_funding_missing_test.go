package mvp

// RH01 acceptance tests for the narrow telemetry-missing exception.
//
// Everything here is synthetic and offline: an in-memory venue, a stub base
// transport that never dials, and books created in the test's own temporary
// directory. No real book, receipt, credential or network is touched.
//
// The exception under test: ONE route (Demo host, GET /fapi/v1/fundingInfo,
// empty query) answering HTTP 200 with no used-weight key of any accepted name
// may complete its reservation as UNKNOWN telemetry instead of latching the
// book - and only while every conservative condition holds. These tests pin
// both halves: the one response that may pass, and the many that must not.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"qtrs/internal/demo"
	"qtrs/internal/market"
	"strings"
	"testing"
	"time"
)

// rh01Headerless is the production shape: 200, a body, and no x-mbx keys.
func rh01Headerless() *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: http.NoBody}
}

func rh01Last(b *trialBook) trialEvent { return b.history[len(b.history)-1] }

// rh01Baseline performs one VALID observation of the Demo host so a gap has
// something fresh and same-minute to stand on.
func rh01Baseline(t *testing.T, b *trialBook, usage int) {
	t.Helper()
	if err := hit(b, demo.PathTime, func(*http.Request) (*http.Response, error) { return fundingReply(usage), nil }); err != nil {
		t.Fatalf("baseline observation refused: %v", err)
	}
	if b.counts["rate-halt"] != 0 {
		t.Fatal("baseline observation halted the book")
	}
}

// --- the real caller path -------------------------------------------------

// rh01Inventory runs the ACTUAL inventory step against a synthetic venue
// through the real rateTransport, letting the test rewrite the response headers
// of the fundingInfo read only. It mirrors the accepted caller trace fixture.
func rh01Inventory(t *testing.T, fundingInfo func(http.Header)) (*trialBook, error) {
	t.Helper()
	b, n := fundingBook(t)
	base := b.guard.Start
	*n = base.Add(time.Minute)
	b.phase = "setup"
	ctx := context.Background()
	wall := *n
	simulated := func() time.Time { return wall.Add(n.Sub(base.Add(time.Minute))) }
	cfg := freshConfig(t)
	*cfg.Account.ExpectedLeverage = 3
	cfg.Account.ExpectedMarginType = "CROSSED"
	venue, e := NewSyntheticVenue(cfg, ScenarioNominal, simulated)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = venue.Close() })
	client, e := demo.NewSyntheticLoopbackClient(venue.BaseURL())
	if e != nil {
		t.Fatal(e)
	}
	pub := market.NewPublicClient()
	fixture := fundingWire(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("X-MBX-USED-WEIGHT-1M", "1")
		if req.Method == "POST" {
			w.Header().Set("X-MBX-ORDER-COUNT-10S", "1")
			w.Header().Set("X-MBX-ORDER-COUNT-1M", "1")
		}
		p := req.URL.Path
		if p == demo.PathFundingInfo && fundingInfo != nil {
			fundingInfo(w.Header())
		}
		switch p {
		case demo.PathCommissionRate:
			fmt.Fprint(w, `{"symbol":"XAUUSDT","makerCommissionRate":"0.0001","takerCommissionRate":"0.0004"}`)
		case demo.PathLeverageBracket:
			fmt.Fprint(w, `[{"symbol":"XAUUSDT","brackets":[{"initialLeverage":10,"notionalCap":10000}]}]`)
		case market.PathOpenInterestHist:
			fmt.Fprintf(w, `[{"symbol":"XAUUSDT","sumOpenInterest":"10","sumOpenInterestValue":"37000","timestamp":%d}]`, simulated().UnixMilli())
		case market.PathExchangeInfo:
			if req.Host == market.PublicHost {
				fmt.Fprint(w, `{"symbols":[{"symbol":"XAUUSDT","contractType":"TRADIFI_PERPETUAL","baseAsset":"XAU","quoteAsset":"USDT","status":"TRADING"}]}`)
			} else {
				venue.serve(w, req)
			}
		case demo.PathFundingRate:
			fmt.Fprintf(w, `[{"symbol":"XAUUSDT","fundingTime":%d,"fundingRate":"0.0001"}]`, simulated().Truncate(8*time.Hour).UnixMilli())
		default:
			venue.serve(w, req)
		}
		return w.Result(), nil
	})
	attach := func(host string) fundingWire {
		return func(req *http.Request) (*http.Response, error) {
			req.URL.Scheme = "https"
			req.URL.Host = host
			req.Host = host
			q := req.URL.Query()
			if req.GetBody != nil {
				r, _ := req.GetBody()
				raw, _ := io.ReadAll(r)
				r.Close()
				q, _ = url.ParseQuery(string(raw))
			}
			sym := q.Get("symbol")
			if sym == "" {
				sym = "all"
			}
			k := strings.TrimSpace(host + " " + req.Method + " " + req.URL.Path + " " + sym + " " + q.Get("limit"))
			if req.URL.Path != demo.PathFundingRate {
				v := int64(5)
				if req.URL.Path == demo.PathOpenOrders || req.URL.Path == demo.PathOpenAlgoOrders {
					v = 1
					if sym == "all" {
						v = 40
					}
				}
				b.guard.Weights[k] = WeightProof{Evidence{strings.Repeat("a", 64), base, b.until}, v, 900, 9999}
			}
			return (rateTransport{fixture, b, host}).RoundTrip(req)
		}
	}
	client.SetTrialTransport(attach(demo.DemoHost), nil)
	pub.SetTrialTransport(attach(market.PublicHost), nil)
	_, err := b.inventory(ctx, client, pub)
	return b, err
}

// A1: the production shape, on the production caller path, now completes.
func TestRH01InventoryContinuesOnQualifyingMissingTelemetry(t *testing.T) {
	b, err := rh01Inventory(t, func(h http.Header) { h.Del("X-MBX-USED-WEIGHT-1M") })
	if err != nil {
		t.Fatalf("inventory refused a qualifying missing-telemetry response: %v (counts %v, last %+v)", err, b.counts, rh01Last(b))
	}
	if b.counts["rate-halt"] != 0 {
		t.Fatalf("the book latched anyway: %v", b.counts)
	}
	if b.counts["telemetry-missing"] != 1 {
		t.Fatalf("expected exactly one UNKNOWN-telemetry completion, got %v", b.counts)
	}
	if b.inFlight() {
		t.Fatal("the reservation was never paired with its completion")
	}
	var found bool
	for i, e := range b.history {
		if e.Kind != "telemetry-missing" {
			continue
		}
		found = true
		if e.Qty != "UNKNOWN" {
			t.Fatalf("the completion carries a number: %+v", e)
		}
		if !strings.Contains(e.ID, "telemetry=MISSING") || strings.Contains(e.ID, "usage=") {
			t.Fatalf("the completion does not read as typed MISSING: %q", e.ID)
		}
		if e.Side != demo.DemoHost || e.RetireThrough != 0 {
			t.Fatalf("unexpected completion shape: %+v", e)
		}
		// The reservation it closes keeps its full reserved weight.
		prev := b.history[i-1]
		if prev.Kind != "dispatch" || strings.TrimSpace(prev.ID) != fundingInfoKey() || prev.Qty != "5" {
			t.Fatalf("the paired reservation changed: %+v", prev)
		}
	}
	if !found {
		t.Fatal("no completion recorded")
	}
	// It consumes a funding slot exactly as a valid read would: the same
	// inventory with valid telemetry spends the same budget.
	valid, err := rh01Inventory(t, nil)
	if err != nil {
		t.Fatalf("the control inventory with valid telemetry failed: %v", err)
	}
	if got, want := b.slots(b.now()), valid.slots(valid.now()); got != want || want == 0 {
		t.Fatalf("the unknown read bought extra funding headroom: slots=%d, valid run=%d", got, want)
	}
}

// A2: every other response shape on that same real caller path still halts.
func TestRH01InventoryHaltsOnEveryOtherShape(t *testing.T) {
	cases := map[string]struct {
		mutate func(http.Header)
		// the typed classification the durable halt must carry
		want string
	}{
		"alias served instead of the required key": {func(h http.Header) {
			h.Del("X-MBX-USED-WEIGHT-1M")
			h.Set("X-MBX-USED-WEIGHT", "1")
		}, "telemetry=INVALID reason=alias-only"},
		"alias disagrees with the required key": {func(h http.Header) {
			h.Set("X-MBX-USED-WEIGHT", "9")
		}, "telemetry=INVALID reason=conflict"},
		"duplicate required key": {func(h http.Header) {
			h["X-Mbx-Used-Weight-1m"] = []string{"1", "2"}
		}, "telemetry=INVALID reason=duplicate"},
		"unknown used-weight variant": {func(h http.Header) {
			h.Del("X-MBX-USED-WEIGHT-1M")
			h.Set("X-MBX-USED-WEIGHT-1D", "1")
		}, "telemetry=INVALID reason=variant"},
		"non-numeric value": {func(h http.Header) {
			h.Set("X-MBX-USED-WEIGHT-1M", "none")
		}, "telemetry=INVALID reason=value"},
		"negative value": {func(h http.Header) {
			h.Set("X-MBX-USED-WEIGHT-1M", "-1")
		}, "telemetry=INVALID reason=value"},
		"retry-after served": {func(h http.Header) {
			h.Del("X-MBX-USED-WEIGHT-1M")
			h.Set("Retry-After", "10")
		}, "retry-after=10 telemetry=INVALID reason=status"},
		// served counters above this book's own dispatches: typed MISSING, but
		// refused by the exception itself rather than admitted.
		"order count above what this book dispatched": {func(h http.Header) {
			h.Del("X-MBX-USED-WEIGHT-1M")
			h.Set("X-MBX-ORDER-COUNT-1M", "3")
		}, "telemetry=MISSING orders=0/3"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			b, err := rh01Inventory(t, tc.mutate)
			if err == nil {
				t.Fatalf("inventory accepted %s", name)
			}
			if b.counts["rate-halt"] != 1 {
				t.Fatalf("no durable halt for %s: %v", name, b.counts)
			}
			if b.counts["telemetry-missing"] != 0 {
				t.Fatalf("%s was completed as UNKNOWN telemetry: %v", name, b.counts)
			}
			if done, why := b.terminal(); !done || !strings.Contains(why, tc.want) {
				t.Fatalf("halt reason is not the typed classification %q: %v %q", tc.want, done, why)
			}
		})
	}
}

// --- route, policy and baseline negatives ---------------------------------

func TestRH01ExceptionIsLimitedToOneRoute(t *testing.T) {
	t.Run("another demo route still halts", func(t *testing.T) {
		b, _ := fundingBook(t)
		rh01Baseline(t, b, 1)
		if err := hit(b, demo.PathTime, func(*http.Request) (*http.Response, error) { return rh01Headerless(), nil }); err == nil {
			t.Fatal("a non-funding route was allowed to answer without telemetry")
		}
		if b.counts["rate-halt"] != 1 || b.counts["telemetry-missing"] != 0 {
			t.Fatalf("%v", b.counts)
		}
	})
	t.Run("fundingInfo with a query is not the pinned route", func(t *testing.T) {
		b, _ := fundingBook(t)
		rh01Baseline(t, b, 1)
		// A query makes the charge key different, so the request is refused
		// before it leaves and nothing is dispatched at all.
		if err := hit(b, demo.PathFundingInfo+"?symbol=XAUUSDT", func(*http.Request) (*http.Response, error) {
			t.Fatal("a request left the book for an unpinned funding key")
			return nil, nil
		}); err == nil {
			t.Fatal("an unpinned funding key was dispatched")
		}
	})
	t.Run("the public host is never covered", func(t *testing.T) {
		b, _ := fundingBook(t)
		req, _ := http.NewRequest("GET", "https://"+market.PublicHost+demo.PathFundingInfo, nil)
		if _, err := (rateTransport{fundingWire(func(*http.Request) (*http.Response, error) {
			t.Fatal("a request left the book for the public host")
			return nil, nil
		}), b, market.PublicHost}).RoundTrip(req); err == nil {
			t.Fatal("the public host was admitted to the funding route")
		}
	})
	t.Run("the keyless fundingRate mechanism is untouched", func(t *testing.T) {
		b, n := fundingBook(t)
		rh01Baseline(t, b, 1)
		if err := hit(b, demo.PathFundingRate+"?limit=64&symbol=XAUUSDT", func(*http.Request) (*http.Response, error) {
			return fundingReply(2), nil
		}); err != nil {
			t.Fatalf("the approved UNKNOWN reservation was refused: %v", err)
		}
		var unknown int
		for _, e := range b.history {
			if e.Kind == "funding-unknown" {
				unknown++
				if e.Qty != "UNKNOWN" {
					t.Fatalf("the keyless reservation carries a number: %+v", e)
				}
			}
		}
		if unknown != 1 || b.counts["telemetry-missing"] != 0 {
			t.Fatalf("the two UNKNOWN mechanisms were merged: %d %v", unknown, b.counts)
		}
		_ = n
	})
}

func TestRH01PolicyAndBaselineNegatives(t *testing.T) {
	t.Run("no accepted funding control", func(t *testing.T) {
		b, _ := fundingBook(t)
		rh01Baseline(t, b, 1)
		b.guard.FundingAcceptance = strings.Repeat("b", 64)
		if err := hit(b, demo.PathFundingInfo, func(*http.Request) (*http.Response, error) { return rh01Headerless(), nil }); err == nil {
			t.Fatal("the exception ran without the accepted funding control")
		}
		if b.counts["telemetry-missing"] != 0 {
			t.Fatalf("%v", b.counts)
		}
	})
	t.Run("no baseline at all", func(t *testing.T) {
		b, _ := fundingBook(t)
		if err := hit(b, demo.PathFundingInfo, func(*http.Request) (*http.Response, error) { return rh01Headerless(), nil }); err == nil {
			t.Fatal("a gap was accepted with no baseline behind it")
		}
		if b.counts["rate-halt"] != 1 || b.counts["telemetry-missing"] != 0 {
			t.Fatalf("%v", b.counts)
		}
	})
	t.Run("baseline from an earlier UTC minute is never borrowed", func(t *testing.T) {
		b, n := fundingBook(t)
		rh01Baseline(t, b, 1)
		*n = n.Add(time.Minute)
		if err := hit(b, demo.PathFundingInfo, func(*http.Request) (*http.Response, error) { return rh01Headerless(), nil }); err == nil {
			t.Fatal("a stale baseline was borrowed across the minute boundary")
		}
		if b.counts["rate-halt"] != 1 || b.counts["telemetry-missing"] != 0 {
			t.Fatalf("%v", b.counts)
		}
	})
	t.Run("a gap never becomes the baseline for the next gap", func(t *testing.T) {
		b, n := fundingBook(t)
		rh01Baseline(t, b, 1)
		headerless := func(*http.Request) (*http.Response, error) { return rh01Headerless(), nil }
		if err := hit(b, demo.PathFundingInfo, headerless); err != nil {
			t.Fatalf("first gap refused: %v", err)
		}
		// Same minute: the first gap still stands on the valid observation.
		if err := hit(b, demo.PathFundingInfo, headerless); err != nil {
			t.Fatalf("second gap in the same minute refused: %v", err)
		}
		if b.counts["telemetry-missing"] != 2 || b.counts["rate-halt"] != 0 {
			t.Fatalf("%v", b.counts)
		}
		// Next minute, with no valid read in it, the gaps cannot stand on
		// themselves.
		*n = n.Add(time.Minute)
		if err := hit(b, demo.PathFundingInfo, headerless); err == nil {
			t.Fatal("a gap was used as its own baseline after the rollover")
		}
		if b.counts["rate-halt"] != 1 || b.counts["telemetry-missing"] != 2 {
			t.Fatalf("%v", b.counts)
		}
	})
	t.Run("an already halted book stays blocked", func(t *testing.T) {
		b, _ := fundingBook(t)
		rh01Baseline(t, b, 1)
		if err := hit(b, demo.PathTime, func(*http.Request) (*http.Response, error) { return rh01Headerless(), nil }); err == nil {
			t.Fatal("the first anomaly was accepted")
		}
		if err := hit(b, demo.PathFundingInfo, func(*http.Request) (*http.Response, error) {
			t.Fatal("a request left a halted book")
			return nil, nil
		}); err == nil {
			t.Fatal("a halted book admitted a further charge")
		}
		if b.counts["telemetry-missing"] != 0 {
			t.Fatalf("a halted book granted the exception: %v", b.counts)
		}
	})
	t.Run("a genuine same-minute decrease still halts", func(t *testing.T) {
		b, _ := fundingBook(t)
		rh01Baseline(t, b, 243)
		if err := hit(b, demo.PathFundingInfo, func(*http.Request) (*http.Response, error) { return fundingReply(100), nil }); err == nil {
			t.Fatal("a reported decrease was accepted")
		}
		if b.counts["rate-halt"] != 1 {
			t.Fatalf("%v", b.counts)
		}
	})
	t.Run("a real zero in a fresh minute is still an observation", func(t *testing.T) {
		b, n := fundingBook(t)
		rh01Baseline(t, b, 12)
		*n = n.Add(time.Minute)
		if err := hit(b, demo.PathTime, func(*http.Request) (*http.Response, error) { return fundingReply(0), nil }); err != nil {
			t.Fatalf("a reported zero in a new minute was refused: %v", err)
		}
		if e := rh01Last(b); e.Kind != "observed" || e.Qty != "0" {
			t.Fatalf("%+v", e)
		}
	})
}

// --- gap accounting -------------------------------------------------------

// Multiple gaps, then the next valid read: the gap reservations are never
// credited back, so the returning read still charges the whole unexplained
// increase on top of the current reservation.
func TestRH01MultipleGapsThenNextValid(t *testing.T) {
	b, _ := fundingBook(t)
	rh01Baseline(t, b, 243)
	headerless := func(*http.Request) (*http.Response, error) { return rh01Headerless(), nil }
	for i := 0; i < 2; i++ {
		if err := hit(b, demo.PathFundingInfo, headerless); err != nil {
			t.Fatalf("gap %d refused: %v", i, err)
		}
	}
	gaps := []trialEvent{}
	for _, e := range b.history {
		if e.Kind == "telemetry-missing" {
			gaps = append(gaps, e)
		}
	}
	if len(gaps) != 2 {
		t.Fatalf("expected two completions, got %d", len(gaps))
	}
	// Each completion states the local accounting it stood on: its own
	// reservation, the whole gap so far, and the baseline it compared to.
	if !strings.Contains(gaps[0].ID, "reserved=1 gap=1 baseline=243") {
		t.Fatalf("first completion accounting: %q", gaps[0].ID)
	}
	if !strings.Contains(gaps[1].ID, "reserved=1 gap=2 baseline=243") {
		t.Fatalf("second completion accounting: %q", gaps[1].ID)
	}
	// The returning valid read compares against the last VALID observation,
	// not against a gap, and credits nothing for the two gap reservations.
	if err := hit(b, demo.PathFundingInfo, func(*http.Request) (*http.Response, error) { return fundingReply(250), nil }); err != nil {
		t.Fatalf("the returning valid read was refused: %v", err)
	}
	e := rh01Last(b)
	if e.Kind != "observed" || e.Qty != "6" {
		t.Fatalf("gap reservations were credited back: %+v", e)
	}
	if b.counts["rate-halt"] != 0 || b.counts["telemetry-missing"] != 2 {
		t.Fatalf("%v", b.counts)
	}
}

// The conservative ceiling is enforced against the whole gap, not against the
// single request, so an unknown read can never be the one that overruns it.
func TestRH01GapAccountingRespectsTheMinuteCeiling(t *testing.T) {
	b, _ := fundingBook(t)
	rh01Baseline(t, b, 899)
	if err := hit(b, demo.PathFundingInfo, func(*http.Request) (*http.Response, error) { return rh01Headerless(), nil }); err == nil {
		t.Fatal("an unknown read was admitted past the per-minute ceiling")
	}
	if b.counts["rate-halt"] != 1 || b.counts["telemetry-missing"] != 0 {
		t.Fatalf("%v", b.counts)
	}
}

// --- durability, replay and two handles -----------------------------------

func TestRH01PendingUntilTheCompletionIsDurable(t *testing.T) {
	b, _ := fundingBook(t)
	rh01Baseline(t, b, 1)
	// A reservation with no completion record yet: a second handle sees the
	// book as still in flight and refuses to start anything.
	if err := b.charge(demo.DemoHost, "GET", demo.PathFundingInfo, url.Values{}, true); err != nil {
		t.Fatalf("reservation refused: %v", err)
	}
	pending := resumeTrial(t, b)
	pending.guard, pending.now, pending.mono = b.guard, b.now, b.now
	if !pending.inFlight() {
		t.Fatal("a reservation without a durable completion looked complete")
	}
	if pending.counts["telemetry-missing"] != 0 {
		t.Fatalf("%v", pending.counts)
	}
	if err := hit(pending, demo.PathTime, func(*http.Request) (*http.Response, error) {
		t.Fatal("a request left a book with an unexplained reservation")
		return nil, nil
	}); err == nil {
		t.Fatal("a pending reservation did not block the next charge")
	}
	// Now the completion is appended, durably, by the handle that owns it.
	if !b.observeRate(demo.DemoHost, rh01Headerless()) {
		t.Fatalf("the completion was refused: %v", b.counts)
	}
	replay := resumeTrial(t, b)
	replay.guard, replay.now, replay.mono = b.guard, b.now, b.now
	if replay.inFlight() || replay.counts["telemetry-missing"] != 1 || replay.counts["rate-halt"] != 0 {
		t.Fatalf("the completion did not replay: %v", replay.counts)
	}
	if replay.slots(replay.now()) != 1 {
		t.Fatalf("the funding slot was lost or aged out by the restart: %d", replay.slots(replay.now()))
	}
	// A second handle cannot close the same reservation twice: there is nothing
	// in flight, so the attempt is refused and latches instead.
	if replay.observeRate(demo.DemoHost, rh01Headerless()) {
		t.Fatal("a second completion was accepted for one reservation")
	}
	if replay.counts["telemetry-missing"] != 1 || replay.counts["rate-halt"] != 1 {
		t.Fatalf("double completion: %v", replay.counts)
	}
}

func TestRH01CompletionFailureLatchesTheBook(t *testing.T) {
	b, _ := fundingBook(t)
	rh01Baseline(t, b, 1)
	n := 0
	b.afterSync = func() error {
		n++
		if n == 2 { // the completion record, not the reservation
			return os.ErrInvalid
		}
		return nil
	}
	if err := hit(b, demo.PathFundingInfo, func(*http.Request) (*http.Response, error) { return rh01Headerless(), nil }); err == nil {
		t.Fatal("a completion that could not be made durable was reported as done")
	}
	if !b.broken {
		t.Fatal("the book did not latch on an uncertain completion")
	}
}

// --- funding budget -------------------------------------------------------

// Unknown completions consume the ten funding reads per five minutes exactly as
// valid ones do, so entry readiness never sees headroom that is not there.
func TestRH01UnknownCompletionsConsumeFundingSlots(t *testing.T) {
	b, n := fundingBook(t)
	headerless := func(*http.Request) (*http.Response, error) { return rh01Headerless(), nil }
	for i := 0; i < 10; i++ {
		rh01Baseline(t, b, 1)
		if err := hit(b, demo.PathFundingInfo, headerless); err != nil {
			t.Fatalf("gap %d refused: %v (counts %v)", i, err, b.counts)
		}
		if got := b.slots(b.now()); got != i+1 {
			t.Fatalf("slot accounting after %d gaps: %d", i+1, got)
		}
		if i >= 4 && b.guardAdmission() {
			t.Fatalf("entry admission still open with %d funding slots spent", i+1)
		}
		*n = n.Add(10 * time.Second)
	}
	if err := hit(b, demo.PathFundingInfo, headerless); err == nil {
		t.Fatal("an eleventh funding read was dispatched")
	}
	if b.counts["telemetry-missing"] != 10 {
		t.Fatalf("%v", b.counts)
	}
}

// --- the reader itself ----------------------------------------------------

func TestRH01ClassificationIsTypedAndSafe(t *testing.T) {
	cases := []struct {
		name           string
		resp           *http.Response
		status, reason string
		ok             bool
	}{
		{"absent", rh01Headerless(), rateMissing, "absent", false},
		{"reported zero", fundingReply(0), ratePresentValid, "", true},
		{"reported value", fundingReply(243), ratePresentValid, "", true},
		{"transport", nil, rateInvalid, "transport", false},
	}
	for _, tc := range cases {
		r := classifyUsage(tc.resp, false)
		if r.status != tc.status || r.reason != tc.reason || r.ok != tc.ok {
			t.Fatalf("%s classified as %+v", tc.name, r)
		}
	}
	// A reported zero and an absent key are no longer the same durable text.
	zero := classifyUsage(fundingReply(0), false)
	absent := classifyUsage(rh01Headerless(), false)
	if zero.id == absent.id {
		t.Fatalf("absence and a reported zero still render identically: %q", zero.id)
	}
	if strings.Contains(absent.id, "usage=") {
		t.Fatalf("absence still renders a usage number: %q", absent.id)
	}
	// Every refusal class carries its own reason and no header value.
	for name, build := range map[string]func() *http.Response{
		"duplicate": func() *http.Response {
			r := rh01Headerless()
			r.Header["X-Mbx-Used-Weight-1m"] = []string{"1", "2"}
			return r
		},
		"variant":     func() *http.Response { r := rh01Headerless(); r.Header.Set("X-Mbx-Used-Weight-1d", "1"); return r },
		"value":       func() *http.Response { r := rh01Headerless(); r.Header.Set("X-Mbx-Used-Weight-1m", "none"); return r },
		"conflict":    func() *http.Response { r := fundingReply(5); r.Header.Set("X-Mbx-Used-Weight", "9"); return r },
		"alias-only":  func() *http.Response { r := rh01Headerless(); r.Header.Set("X-Mbx-Used-Weight", "5"); return r },
		"status":      func() *http.Response { r := fundingReply(5); r.StatusCode = 429; return r },
		"order-count": func() *http.Response { r := fundingReply(5); r.Header.Set("X-Mbx-Order-Count-1m", "61"); return r },
	} {
		r := classifyUsage(build(), false)
		if r.status != rateInvalid || r.reason != name || r.ok {
			t.Fatalf("%s classified as %+v", name, r)
		}
		if strings.Contains(r.id, "usage=") || strings.Contains(r.id, "none") || strings.Contains(r.id, "=9") {
			t.Fatalf("%s leaked a header value into the ledger text: %q", name, r.id)
		}
	}
	// POST responses must still carry both order counters.
	if r := classifyUsage(fundingReply(5), true); r.ok || r.reason != "post-orders" {
		t.Fatalf("a POST without order counters is admissible: %+v", r)
	}
}
