package mvp

// DEMO2-ASYNC-PENDING-001 correction: the independent Reviewer's
// TestReviewDemo2RuntimeManagementLiveContextAfterDrift (D2ASYNC-01, HIGH)
// showed the BarWindowID fix in async_adapter.go/snapshot.go/proposal.go let
// the AIRunner correctly CONSUME an already-accepted callback despite live
// observation drift within the same closed-bar window, but the EXECUTION-time
// re-check Runtime.Step performs AFTER the runner -- ProposalIdentity.
// MatchesLiveContext at proposal.go:385 (runtime.go:686) -- still required
// full SnapshotID equality against the CURRENT tick, so the correctly
// consumed CLOSE was discarded into management-unavailable/HOLD one level
// up. The correction makes MatchesLiveContext accept a BarWindowID match in
// place of full SnapshotID equality (sameBarWindowOrSnapshot, mirroring the
// async adapter's own sameOpenQuestion), with the same empty-BarWindowID
// fallback to the untouched full-SnapshotID comparison.
//
// TestDemo2ManagementLiveContextGateConsumesDespiteLiveDrift below reproduces
// the Reviewer's finding directly at the MatchesLiveContext gate, against a
// real AIRunner (the same fixture async_barwindow_fix_test.go uses). The
// other two tests go further, BEYOND the AIRunner layer, into the actual
// Runtime.Step dispatch over a real synthetic-venue Runtime with a genuinely
// open, protected position -- proving the drifted same-window CLOSE
// actually reaches ExitPosition, and that an answer past its own TTL is
// still correctly refused at that same dispatch layer. New-bar and session
// supersession at the MatchesLiveContext gate are already exercised by
// async_barwindow_fix_test.go and are not repeated here at the full
// synthetic-venue layer, since the synthetic venue's own bar-close timing
// (see demo2OpenManagementQuestion's settle step) adds timing noise
// unrelated to this fix.

import (
	"context"
	"testing"
	"time"
)

// TestDemo2ManagementLiveContextGateConsumesDespiteLiveDrift is the
// independent Reviewer's exact D2ASYNC-01 (HIGH) finding: the AIRunner
// correctly consumes an already-accepted callback despite live observation
// drift, but the EXECUTION-time re-check Runtime.Step performs immediately
// afterward -- ProposalIdentity.MatchesLiveContext, called at runtime.go:686
// -- used to still require full SnapshotID equality against the CURRENT
// tick, discarding the correctly consumed CLOSE one level up. This proves
// the fix at that exact gate, with the ORIGINAL identity/expiry preserved.
func TestDemo2ManagementLiveContextGateConsumesDespiteLiveDrift(t *testing.T) {
	cfg, a, r := asyncRunnerFixture(t)
	now := fixedNow

	snap1 := obsSnapshot(t, cfg, 4000.00, 0.0001, 1000, now)
	q := NewAIRequest(PurposeManagement, snap1, "session-demo2", "pos-demo2", now, *cfg.AI.MaxStaleness)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: q.Timeframe, OpenPosition: &BriefPosition{Side: "LONG"}}
	var acc Accounting
	acc.SessionID = q.SessionID

	if _, err := r.ManageDecisionNow(context.Background(), &acc, q, b); !isProviderUnavailable(err) {
		t.Fatalf("expected the opening call to be pending, got %v", err)
	}
	if err := a.completeByRequestID(q.RequestID, q.Symbol, now,
		RawResponse{Action: "CLOSE", Confidence: 0.8, Rationale: "test"}); err != nil {
		t.Fatalf("completeByRequestID: %v", err)
	}

	// Tick 2: SAME last closed bar, but live mark/funding/open-interest have
	// moved, exactly as a real feed would between two polls.
	now2 := now.Add(time.Minute)
	snap2 := obsSnapshot(t, cfg, 4000.37, 0.00013, 1004, now2)
	if snap2.SnapshotID == snap1.SnapshotID {
		t.Fatal("fixture error: the two snapshots must differ at the full SnapshotID level")
	}
	if snap2.BarWindowID != snap1.BarWindowID {
		t.Fatal("fixture error: the two snapshots must still share the same closed-bar window")
	}
	q2 := NewAIRequest(PurposeManagement, snap2, "session-demo2", "pos-demo2", now2, *cfg.AI.MaxStaleness)
	b2 := Brief{Context: q2, Symbol: q2.Symbol, Timeframe: q2.Timeframe, OpenPosition: &BriefPosition{Side: "LONG"}}

	p, err := r.ManageDecisionNow(context.Background(), &acc, q2, b2)
	if err != nil {
		t.Fatalf("an already-accepted callback must still be consumed despite live observation drift "+
			"alone, got %v", err)
	}
	if p.Action != ActionClose {
		t.Fatalf("unexpected action: %+v", p)
	}
	if p.SnapshotID != q.SnapshotID || p.RequestID != q.RequestID || !p.ExpiresUTC.Equal(q.RequestedUTC.Add(q.TTL)) {
		t.Fatal("original identity or expiry changed")
	}
	// This is the exact post-runner gate used by Runtime.Step at runtime.go:686.
	if err := p.MatchesLiveContext(q2, now2); err != nil {
		t.Fatalf("Runtime.Step's post-runner context gate rejects the consumed callback: %v", err)
	}
}

func demo2RuntimeDispatchObserve(mark, funding, oi float64, at time.Time) func(context.Context) (MarketObservation, MarketObservation, MarketObservation) {
	return func(context.Context) (MarketObservation, MarketObservation, MarketObservation) {
		mk := MarketObservation{Present: true, Value: mark, AsOfUTC: at, Source: "test"}
		fd := MarketObservation{Present: true, Value: funding, AsOfUTC: at, Source: "test"}
		oiv := MarketObservation{Present: true, Value: oi, AsOfUTC: at, Source: "test"}
		return mk, fd, oiv
	}
}

func demo2OpenManagementQuestion(t *testing.T, h *synthHarness, p *AsyncCallbackAdapter) (reqID, symbol string) {
	t.Helper()
	if _, err := h.rt.Step(context.Background()); err != nil {
		t.Fatalf("Step (open question): %v", err)
	}
	for _, s := range p.pending {
		reqID, symbol = s.RequestID, s.Symbol
	}
	if reqID == "" {
		t.Fatal("no management question was opened")
	}
	return reqID, symbol
}

// TestDemo2RuntimeStepManagementConsumesAcceptedCloseDespiteLiveDrift is the
// exact reported symptom reproduced through the real Runtime.Step dispatch:
// an accepted, still-fresh callback must actually close the position, not
// fall back to a protected HOLD, when only live observations moved between
// polls.
func TestDemo2RuntimeStepManagementConsumesAcceptedCloseDespiteLiveDrift(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	h.stepUntil(5, "filled and protected", filledAndProtected)

	p := NewAsyncCallbackAdapter(AdapterGPT, "")
	p.Now = h.now
	h.rt.run.proposer = p

	// The bar that just closed inside stepUntil's last cycle can still be
	// settling in the synthetic venue's own feed a moment after its close
	// boundary -- unrelated to this fix. This extra cycle, which also opens
	// the tracked management question, lets it stabilize so the test's own
	// clock advances are the only thing moving the window from here on.
	h.clock.Add(int64(5 * time.Second))
	h.rt.observe = demo2RuntimeDispatchObserve(50000.00, 0.0001, 1000, h.now())
	reqID, symbol := demo2OpenManagementQuestion(t, h, p)

	h.clock.Add(int64(time.Second))
	if err := p.completeByRequestID(reqID, symbol, h.now(),
		RawResponse{Action: "CLOSE", Confidence: 0.9, Rationale: "test"}); err != nil {
		t.Fatalf("completeByRequestID: %v", err)
	}

	// Same closed bar, same session, same position -- only live
	// mark/funding/open-interest moved, exactly as a real feed would
	// between two polls.
	h.clock.Add(int64(time.Second))
	h.rt.observe = demo2RuntimeDispatchObserve(50037.42, 0.00013, 1004, h.now())

	rep, err := h.rt.Step(context.Background())
	if err != nil {
		t.Fatalf("Step (consume despite drift): %v", err)
	}
	if rep.Detail != "the management decision was CLOSE" {
		t.Fatalf("drifted same-window CLOSE did not reach the management action, got: %q", rep.Detail)
	}
	if h.svc.Venue.Position() != 0 {
		t.Fatalf("the accepted CLOSE did not actually close the position: %v", h.svc.Venue.Mutations())
	}
}

// TestDemo2RuntimeStepManagementExpiryStillAppliesAtDispatch is the
// counterpart invariant at the same full Runtime.Step dispatch layer: an
// answer that has passed its OWN TTL must still be refused -- the
// BarWindowID correction never substitutes for, or loosens, Expired(now).
// The clock here advances well past MaxStaleness (5m) but short of the next
// bar close (15m), so this isolates expiry from the bar-window question
// entirely.
func TestDemo2RuntimeStepManagementExpiryStillAppliesAtDispatch(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	h.stepUntil(5, "filled and protected", filledAndProtected)

	p := NewAsyncCallbackAdapter(AdapterGPT, "")
	p.Now = h.now
	h.rt.run.proposer = p

	// See the positive test's comment: this also opens the tracked
	// question, letting the just-closed bar settle first.
	h.clock.Add(int64(5 * time.Second))
	h.rt.observe = demo2RuntimeDispatchObserve(50000.00, 0.0001, 1000, h.now())
	reqID, symbol := demo2OpenManagementQuestion(t, h, p)

	h.clock.Add(int64(time.Second))
	if err := p.completeByRequestID(reqID, symbol, h.now(),
		RawResponse{Action: "CLOSE", Confidence: 0.9, Rationale: "test"}); err != nil {
		t.Fatalf("completeByRequestID: %v", err)
	}

	// Same closed bar (well under the 15m timeframe), same session, same
	// position -- but now past the answer's own 5m TTL.
	h.clock.Add(int64(6 * time.Minute))
	h.rt.observe = demo2RuntimeDispatchObserve(50037.42, 0.00013, 1004, h.now())

	if h.svc.Venue.Position() == 0 {
		t.Fatal("test setup error: the position must still be open to observe expiry refusal")
	}
	rep, _ := h.rt.Step(context.Background())
	if rep.Detail == "the management decision was CLOSE" {
		t.Fatalf("an answer past its own TTL must not close the position: %+v", rep)
	}
	if h.svc.Venue.Position() == 0 {
		t.Fatal("the position was closed from an expired answer -- protection failed")
	}
}
