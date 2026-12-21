package mvp

// ADOPTED INDEPENDENT REVIEW PROPERTIES — QTRS-DEMO-MVP-001 / r1 → r2.
//
// PROVENANCE. Every test in this file was written by the independent Reviewer,
// not by the Developer. The source is the Reviewer's own test-only file
//
//	/Users/usagi/OpenBot/Agents/agent-dc6fee8d-e0ed-4459-80de-615f3963ed1f/
//	tmp/demo-mvp-r1-review/reviewer_properties_test.go
//	SHA-256 830a571cb77c00b3f8d15d5487a8004e98909c209f3acd0d4c62717751ae0ba7
//
// listed in the proof index
// SHA-256 a9a8f792d0bd867340df8bb084140b2b303969d49b161dda4896711b690e0fb6
// and described in the frozen review
// SHA-256 58fcbf7c16a7c6e0e67d7f06dba9c85008e7f954a77b6498b68c358defb8b510.
//
// These 20 top-level properties and 4 subtests ALL FAILED against the r1
// implementation. They are the acceptance counterexamples for r2.
//
// WHAT WAS AND WAS NOT CHANGED. The test bodies, inputs, comparisons and
// failure messages are the Reviewer's, unchanged. No assertion was weakened,
// no case was removed, no tolerance was widened and no expectation was
// inverted. The only edits are mechanical: `gofmt` applied to the Reviewer's
// compressed layout, and this provenance header. If any assertion here is
// ever relaxed, the finding it proves is no longer evidenced — treat such a
// change as a regression, not a fix.
//
// Developer-authored tests for the same corrections live in the other
// *_test.go files of this package and in cmd/qtrs-demo; they supplement these
// properties and never replace them.
import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"testing"
	"time"
)

func TestReviewStopCoverageMustExcludeTakeProfit(t *testing.T) {
	h := newHarness(t)
	h.venue.SeedPosition(SideLong, 1, 100000)
	h.venue.SeedOrder(VenueOrder{ClientOrderID: "stop", Side: SideShort, Type: "STOP_MARKET", Status: "NEW", StopPrice: 99000, OrigBaseQty: .4, ReduceOnly: true, Conditional: true})
	h.venue.SeedOrder(VenueOrder{ClientOrderID: "tp", Side: SideShort, Type: "TAKE_PROFIT_MARKET", Status: "NEW", StopPrice: 101000, OrigBaseQty: .6, ReduceOnly: true, Conditional: true})
	r, err := h.eng.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("stop .4, TP .6, position1: reported coverage=%v protected=%v", r.ProtectedBaseQty, h.eng.Exposure().Protection.Covers(1))
	if h.eng.Exposure().Protection.Covers(1) {
		t.Fatal("profit-target quantity was counted toward the hard stop")
	}
}
func TestReviewWrongSideStopCannotProtect(t *testing.T) {
	h := newHarness(t)
	h.venue.SeedPosition(SideLong, 1, 100000)
	h.venue.SeedOrder(VenueOrder{ClientOrderID: "wrong", Side: SideLong, Type: "STOP_MARKET", Status: "NEW", StopPrice: 99000, OrigBaseQty: 1, ReduceOnly: true})
	if _, err := h.eng.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.eng.Exposure().Protection.Covers(1) {
		t.Fatal("LONG-side stop counted as protection for LONG exposure")
	}
}
func TestReviewProtectionUsesValidatedPersistedPrices(t *testing.T) {
	h := newHarness(t)
	in := h.intent("review")
	if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, in); err != nil {
		t.Fatal(err)
	}
	if err := h.eng.EnsureProtection(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	os, err := h.venue.OpenOrders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range os {
		if o.ReduceOnly && o.StopPrice <= 0 {
			t.Fatalf("confirmed invalid zero-price stop: %+v; planned stop=%v", o, h.plan.StopPrice)
		}
	}
}
func TestReviewCancelledStopAckNotConfirmed(t *testing.T) {
	h := newHarness(t)
	h.venue.ProtectionBehaviour = []SimBehaviour{{Outcome: SimAckThenCancelled}}
	in := h.intent("review")
	if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, in); err != nil {
		t.Fatal(err)
	}
	_ = h.eng.EnsureProtection(context.Background(), in)
	os, _ := h.venue.OpenOrders(context.Background())
	if len(os) == 0 && h.eng.Exposure().Protection.Covers(h.eng.Exposure().FilledBaseQty) {
		t.Fatal("ACK alone confirms stop even though venue has no protection")
	}
}
func TestReviewTransportEntryFailureMustKeepUncertainty(t *testing.T) {
	h := newHarness(t)
	h.venue.EntryBehaviour = []SimBehaviour{{Outcome: SimReject, Err: io.EOF}}
	err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, h.intent("review"))
	if err == nil {
		t.Fatal("expected error")
	}
	t.Logf("returned=%v state=%s", err, h.eng.Exposure().State)
	if !h.eng.Exposure().State.HoldsCapacity() {
		t.Fatal("unclassified EOF is treated as proven order rejection and releases capacity")
	}
}
func TestReviewPermanentExitRejectNotRetried(t *testing.T) {
	h := newHarness(t)
	h.venue.SeedPosition(SideLong, 1, 100000)
	_, _ = h.eng.Reconcile(context.Background())
	h.venue.CloseBehaviour = []SimBehaviour{{Outcome: SimReject, Err: errors.New("explicit permanent rejection")}}
	_ = h.eng.Flatten(context.Background(), "test", noSleep)
	n := countCalls(h.venue.MutatingCalls(), "ClosePosition")
	if n != 1 {
		t.Fatalf("permanent venue rejection blindly resent %d times", n)
	}
}
func TestReviewFlattenMustResolvePendingEntry(t *testing.T) {
	h := newHarness(t)
	h.venue.EntryBehaviour = []SimBehaviour{{Outcome: SimPartialFill, FillFraction: .5}}
	in := h.intent("review")
	if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, in); err != nil {
		t.Fatal(err)
	}
	err := h.eng.Flatten(context.Background(), "test", noSleep)
	os, _ := h.venue.OpenOrders(context.Background())
	t.Logf("flatten error=%v remaining orders=%+v", err, os)
	if err == nil && len(os) > 0 {
		t.Fatal("flatten reports success with live residual entry that can reopen exposure")
	}
}
func TestReviewStopInvalidatesPrecomputedGate(t *testing.T) {
	h := newHarness(t)
	h.eng.Stop()
	err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, h.intent("review"))
	if err == nil {
		t.Fatal("precomputed positive gate admits entry after /stop")
	}
}
func TestReviewHoldCannotSuppressEmergencyForever(t *testing.T) {
	cfg, s, e, a, p, h := readyState(t)
	cfg.Risk.FlattenPolicy.OnUnprotected = FlattenHoldAndLert
	e.State = SlotFilled
	e.FilledBaseQty = 1
	e.OpenedUTC = fixedNow.Add(-10 * time.Minute)
	g := EvaluateGate(cfg, s, e, a, p, h, fixedNow)
	if !g.EmergencyExitRequired {
		t.Fatal("HOLD_AND_ALERT still has no emergency action after unprotected bound elapsed")
	}
}
func TestReviewAllOrderAttemptsMustCount(t *testing.T) {
	h := newHarness(t)
	in := h.intent("review")
	if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, in); err != nil {
		t.Fatal(err)
	}
	if err := h.eng.EnsureProtection(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if err := h.eng.ExitPosition(context.Background(), "test", noSleep); err != nil {
		t.Fatal(err)
	}
	n := len(h.venue.MutatingCalls())
	if h.eng.Accounting().OrdersSession != n {
		t.Fatalf("%d venue mutating attempts, recorded orders=%d", n, h.eng.Accounting().OrdersSession)
	}
}
func TestReviewSessionLossSurvivesMidnight(t *testing.T) {
	h := newMutableHarness(t)
	a := h.eng.Accounting()
	a.RealizedQuote = -9
	h.eng.SetAccounting(a)
	before := h.eng.Accounting().LossQuote()
	h.clock = h.clock.Add(24 * time.Hour)
	h.ctl.RollUTCDayIfDue()
	if after := h.eng.Accounting().LossQuote(); after != before {
		t.Fatalf("open-session loss reset at UTC boundary: %v -> %v", before, after)
	}
}
func TestReviewAIUsageCannotBeClipped(t *testing.T) {
	cfg := freshConfig(t)
	*cfg.AI.MaxRetriesPerDecision = 0
	*cfg.AI.MaxTokensPerCall = 100
	*cfg.AI.MaxTokensPerDay = 100
	*cfg.AI.Entry.RequireAgreement = false
	ad := &FakeAdapter{AdapterName: "gpt", EntryScript: []FakeReply{{Response: RawResponse{Action: "LONG", Confidence: .5, TokensUsed: 200, CostUSD: 2}}}}
	r, _ := NewAIRunner(cfg, Registry{"gpt": ad, "claude": &FakeAdapter{AdapterName: "claude"}}, func() time.Time { return fixedNow })
	a := Accounting{AITokensToday: 99, AICostUSDToday: .99}
	d := r.EntryDecisionNow(context.Background(), &a, Brief{})
	t.Logf("decision blocked=%v tokens=%v cost=%v", d.Blocked, a.AITokensToday, a.AICostUSDToday)
	if a.AITokensToday != 299 || !d.Blocked {
		t.Fatal("over-budget response accepted and usage clipped rather than actual cost recorded")
	}
}
func TestReviewModelOutputMustBindContextAndExpiry(t *testing.T) {
	for _, obj := range []any{EntryProposal{}, ManageProposal{}} {
		typ := reflect.TypeOf(obj)
		for _, field := range []string{"SnapshotID", "SessionID", "ExpiresUTC"} {
			if _, ok := typ.FieldByName(field); !ok {
				t.Errorf("%s lacks %s", typ.Name(), field)
			}
		}
	}
}
func TestReviewFiniteRiskAndQuoteRequired(t *testing.T) {
	t.Run("NaNconfig", func(t *testing.T) {
		cfg := freshConfig(t)
		*cfg.Risk.MaxPositionNotionalQuote = math.NaN()
		if cfg.Validate() == nil {
			t.Fatal("NaN cap validates")
		}
	})
	t.Run("NaNquote", func(t *testing.T) {
		cfg := freshConfig(t)
		q := baseQuote(goldPx)
		q.DemoBid = math.NaN()
		p, err := PlanSubmission(cfg, ActionLong, q, FixtureCapital(cfg, fixedNow), fixedNow)
		if err == nil {
			t.Fatalf("NaN quote produces accepted plan=%+v", p)
		}
	})
	t.Run("futurequote", func(t *testing.T) {
		cfg := freshConfig(t)
		q := baseQuote(goldPx)
		q.AsOfUTC = fixedNow.Add(time.Hour)
		if _, err := PlanSubmission(cfg, ActionLong, q, FixtureCapital(cfg, fixedNow), fixedNow); err == nil {
			t.Fatal("future quote accepted")
		}
	})
	t.Run("crossedbook", func(t *testing.T) {
		cfg := freshConfig(t)
		q := baseQuote(goldPx)
		q.DemoBid = 100001
		q.DemoAsk = 99999
		if _, err := PlanSubmission(cfg, ActionLong, q, FixtureCapital(cfg, fixedNow), fixedNow); err == nil {
			t.Fatal("crossed book accepted")
		}
	})
}
func TestReviewFeedMustBindSymbolAndFiniteOHLC(t *testing.T) {
	f, cfg, tf := newTestFeed(t, &fixtureREST{})
	bs := SyntheticBars(*cfg.Feed.WarmupBars, tf, fixedNow.Add(-time.Second), 100000, 25)
	for _, b := range bs {
		msg := fmt.Sprintf(`{"E":%d,"s":"ETHUSDT","k":{"s":"ETHUSDT","t":%d,"T":%d,"i":"15m","o":"NaN","h":"NaN","l":"NaN","c":"NaN","v":"10","x":true}}`, fixedNow.UnixMilli(), b.OpenTimeUTC.UnixMilli(), b.CloseTimeExclusive.UnixMilli()-1)
		_, _ = f.Apply([]byte(msg))
	}
	s, err := BuildSnapshot(cfg, "XAUUSDT", tf, f.Bars(), fixedNow, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if s.Readiness.ReadyForNewEntry {
		t.Fatal("foreign-symbol NaN bars produce a ready active-asset snapshot")
	}
}
func TestReviewStreamClosureMustFitTimeframe(t *testing.T) {
	f, _, tf := newTestFeed(t, &fixtureREST{})
	b := SyntheticBars(1, tf, fixedNow, 100000, 1)[0]
	b.CloseTimeExclusive = b.OpenTimeUTC.Add(time.Second)
	accepted, err := f.Apply(klinePayload(b, "15m", true, false))
	if err == nil && accepted {
		t.Fatal("1-second candle accepted as finalized 15m bar")
	}
}
func TestReviewStatusMustReportGate(t *testing.T) {
	h := newHarness(t)
	r := h.ctl.Handle(context.Background(), h.owner("/start"))
	if !r.Accepted {
		t.Fatal(r.Refusal)
	}
	s := h.ctl.Status(context.Background())
	if !s.NewEntryAllowed && len(s.EntryBlockers) == 0 {
		t.Fatal("status always default-false without blockers; never computes actual gate")
	}
}
func TestReviewCommandReplayCannotRestartStoppedSession(t *testing.T) {
	h := newHarness(t)
	start := h.owner("/start")
	start.AtUTC = fixedNow
	if !h.ctl.Handle(context.Background(), start).Accepted {
		t.Fatal("start")
	}
	h.ctl.Handle(context.Background(), h.owner("/stop"))
	r := h.ctl.Handle(context.Background(), start)
	if r.Accepted && h.eng.Health().ControlState == ControlStarted {
		t.Fatal("delayed duplicate /start reactivates after /stop; command has no dedup ID")
	}
}

func TestReviewReconciledLossMustReachRiskBook(t *testing.T) {
	h := newHarness(t)
	h.venue.SeedPosition(SideLong, 1, 100000)
	h.venue.position.UnrealizedQuote = -100
	_, err := h.eng.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if h.eng.Accounting().UnrealizedQuote != -100 {
		t.Fatalf("exchange unrealized=-100, risk book=%v", h.eng.Accounting().UnrealizedQuote)
	}
}
func TestReviewCadenceEnforcedByActualRunner(t *testing.T) {
	cfg := freshConfig(t)
	*cfg.AI.Entry.RequireAgreement = false
	ad := &FakeAdapter{AdapterName: "gpt", EntryScript: []FakeReply{{Response: RawResponse{Action: "LONG", Confidence: .5}}}}
	r, _ := NewAIRunner(cfg, Registry{"gpt": ad, "claude": &FakeAdapter{AdapterName: "claude"}}, func() time.Time { return fixedNow })
	var a Accounting
	r.EntryDecisionNow(context.Background(), &a, Brief{})
	r.EntryDecisionNow(context.Background(), &a, Brief{})
	if a.AICallsSession > 1 {
		t.Fatalf("two immediate decisions made %d calls despite cadence", a.AICallsSession)
	}
}
