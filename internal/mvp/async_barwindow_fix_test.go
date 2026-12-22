package mvp

import (
	"context"
	"errors"
	"testing"
	"time"
)

// DEMO2-ASYNC-PENDING-001.
//
// Root cause: SnapshotID (snapshot.go's snapshotIdentity) hashes the
// closed-bar window TOGETHER with live Funding/OpenInterest/Mark values,
// which drift on nearly every tick even when no new bar has closed.
// AsyncCallbackAdapter's resultReady/originalRequest/ask used that same
// full SnapshotID to decide whether a later poll is still about the SAME
// outstanding async question. A real callback, already accepted and placed
// on the pending slot, was therefore discarded (never consumed, and the
// slot itself cancelled as "superseded") the moment the NEXT poll's live
// observations had moved even slightly -- which, under a live feed, is
// every poll.
//
// The fix (BarWindowID, snapshot.go/proposal.go/async_adapter.go) keys the
// "same open question" decision on the closed-bar window ALONE, leaving
// SnapshotID, its use validating a model's own answer, TTL/expiry and
// session boundaries completely untouched.
//
// obsSnapshot builds a real Snapshot through the real BuildSnapshotWithObservations
// entry point, with a live mark/funding/open-interest triple that the
// caller controls, everything else held fixed -- the same bar warmup
// fixture every other snapshot test in this package already uses.
func obsSnapshot(t *testing.T, cfg *Config, mark, funding, oi float64, at time.Time) Snapshot {
	t.Helper()
	bars, tf := warmupBars(t, cfg, *cfg.Feed.WarmupBars)
	s, err := BuildSnapshotWithObservations(cfg, "XAUUSDT", tf, bars, at,
		MarketObservation{Present: true, Value: funding, AsOfUTC: at, Source: "test"},
		MarketObservation{Present: true, Value: oi, AsOfUTC: at, Source: "test"},
		MarketObservation{Present: true, Value: mark, AsOfUTC: at, Source: "test"})
	if err != nil {
		t.Fatalf("BuildSnapshotWithObservations: %v", err)
	}
	return s
}

// TestBarWindowFixManagementConsumesAnAcceptedCallbackDespiteLiveDrift is the
// targeted regression for the actual reported symptom: an async management
// question opened on tick 1's snapshot, answered by a callback that already
// arrived, must still be CONSUMED on tick 2 even though tick 2's own live
// Mark/Funding/OpenInterest (and therefore its full SnapshotID) differ from
// tick 1's -- as long as no new bar closed.
//
// Before the fix (BarWindowID absent, matching done on the full SnapshotID)
// this failed: tick 2's ask() saw p.SnapshotID != q.SnapshotID, treated the
// slot as superseded by a "different question", deleted it (discarding the
// already-placed Result) and opened a brand-new one, so ManageDecisionNow
// returned ErrProviderUnavailable again instead of the CLOSE answer.
func TestBarWindowFixManagementConsumesAnAcceptedCallbackDespiteLiveDrift(t *testing.T) {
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
}

// TestBarWindowFixEntryConsumesAnAcceptedCallbackDespiteLiveDrift is the
// entry-path counterpart, through the real EntryDecisionNow caller chain.
func TestBarWindowFixEntryConsumesAnAcceptedCallbackDespiteLiveDrift(t *testing.T) {
	cfg, a, r := asyncRunnerFixture(t)
	*cfg.AI.Entry.RequireAgreement = false
	now := fixedNow

	snap1 := obsSnapshot(t, cfg, 4000.00, 0.0001, 1000, now)
	q := NewAIRequest(PurposeEntryProposal, snap1, "session-demo2-entry", "", now, *cfg.AI.MaxStaleness)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: q.Timeframe}
	var acc Accounting
	acc.SessionID = q.SessionID

	d := r.EntryDecisionNow(context.Background(), &acc, b)
	if !d.Blocked {
		t.Fatalf("expected the opening call to be pending/blocked, got %+v", d)
	}
	if err := a.completeByRequestID(q.RequestID, q.Symbol, now,
		RawResponse{Action: "LONG", Confidence: 0.9, Rationale: "test"}); err != nil {
		t.Fatalf("completeByRequestID: %v", err)
	}

	now2 := now.Add(time.Minute)
	snap2 := obsSnapshot(t, cfg, 4000.37, 0.00013, 1004, now2)
	q2 := NewAIRequest(PurposeEntryProposal, snap2, "session-demo2-entry", "", now2, *cfg.AI.MaxStaleness)
	b2 := Brief{Context: q2, Symbol: q2.Symbol, Timeframe: q2.Timeframe}

	d = r.EntryDecisionNow(context.Background(), &acc, b2)
	if d.Blocked || d.Action != ActionLong {
		t.Fatalf("an already-accepted callback must still authorize entry despite live observation drift "+
			"alone, got %+v", d)
	}
}

// TestBarWindowFixManagementStillSupersedesOnANewClosedBar proves the
// legitimate case the fix must NOT relax: when the bar window genuinely
// changes (a new bar closed), the old slot is still cancelled as
// superseded and a fresh question opens -- never the stale answer.
func TestBarWindowFixManagementStillSupersedesOnANewClosedBar(t *testing.T) {
	cfg, a, r := asyncRunnerFixture(t)
	now := fixedNow

	snap1 := obsSnapshot(t, cfg, 4000.00, 0.0001, 1000, now)
	q := NewAIRequest(PurposeManagement, snap1, "session-demo2-bar", "pos-demo2-bar", now, *cfg.AI.MaxStaleness)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: q.Timeframe, OpenPosition: &BriefPosition{Side: "LONG"}}
	var acc Accounting
	acc.SessionID = q.SessionID

	if _, err := r.ManageDecisionNow(context.Background(), &acc, q, b); !isProviderUnavailable(err) {
		t.Fatalf("expected the opening call to be pending, got %v", err)
	}
	if err := a.completeByRequestID(q.RequestID, q.Symbol, now,
		RawResponse{Action: "CLOSE", Confidence: 0.8, Rationale: "old bar"}); err != nil {
		t.Fatalf("completeByRequestID: %v", err)
	}

	// Tick 2: a genuinely NEW bar closed -- one extra bar appended to the
	// warmup window, which shifts LastClosedCloseUTC and therefore
	// BarWindowID too, not just SnapshotID.
	tf, err := TimeframeDuration(cfg.Feed.Timeframe)
	if err != nil {
		t.Fatalf("timeframe: %v", err)
	}
	now2 := now.Add(tf)
	bars := SyntheticBars(*cfg.Feed.WarmupBars+1, tf, now2, 100000, 25)
	snap2, err := BuildSnapshotWithObservations(cfg, "XAUUSDT", tf, bars, now2,
		MarketObservation{Present: true, Value: 0.0001, AsOfUTC: now2, Source: "test"},
		MarketObservation{Present: true, Value: 1000, AsOfUTC: now2, Source: "test"},
		MarketObservation{Present: true, Value: 4000.00, AsOfUTC: now2, Source: "test"})
	if err != nil {
		t.Fatalf("BuildSnapshotWithObservations: %v", err)
	}
	if snap2.BarWindowID == snap1.BarWindowID {
		t.Fatal("fixture error: a new closed bar must change BarWindowID")
	}
	q2 := NewAIRequest(PurposeManagement, snap2, "session-demo2-bar", "pos-demo2-bar", now2, *cfg.AI.MaxStaleness)
	b2 := Brief{Context: q2, Symbol: q2.Symbol, Timeframe: q2.Timeframe, OpenPosition: &BriefPosition{Side: "LONG"}}

	if _, err := r.ManageDecisionNow(context.Background(), &acc, q2, b2); !isProviderUnavailable(err) {
		t.Fatalf("a genuinely new closed bar must open its own fresh question, never reuse the old "+
			"answer; got err=%v", err)
	}
}

// TestBarWindowFixManagementStillSupersedesOnASessionChange re-asserts the
// untouched AAI-02 boundary: a different session is still always a
// different question, regardless of BarWindowID.
func TestBarWindowFixManagementStillSupersedesOnASessionChange(t *testing.T) {
	cfg, a, r := asyncRunnerFixture(t)
	now := fixedNow

	snap1 := obsSnapshot(t, cfg, 4000.00, 0.0001, 1000, now)
	q := NewAIRequest(PurposeManagement, snap1, "session-A", "pos-demo2-sess", now, *cfg.AI.MaxStaleness)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: q.Timeframe, OpenPosition: &BriefPosition{Side: "LONG"}}
	var acc Accounting
	acc.SessionID = q.SessionID

	if _, err := r.ManageDecisionNow(context.Background(), &acc, q, b); !isProviderUnavailable(err) {
		t.Fatalf("expected the opening call to be pending, got %v", err)
	}
	if err := a.completeByRequestID(q.RequestID, q.Symbol, now,
		RawResponse{Action: "CLOSE", Confidence: 0.8, Rationale: "session A"}); err != nil {
		t.Fatalf("completeByRequestID: %v", err)
	}

	now2 := now.Add(time.Minute)
	snap2 := obsSnapshot(t, cfg, 4000.00, 0.0001, 1000, now2)
	q2 := NewAIRequest(PurposeManagement, snap2, "session-B", "pos-demo2-sess", now2, *cfg.AI.MaxStaleness)
	acc2 := acc
	acc2.SessionID = q2.SessionID
	b2 := Brief{Context: q2, Symbol: q2.Symbol, Timeframe: q2.Timeframe, OpenPosition: &BriefPosition{Side: "LONG"}}

	if _, err := r.ManageDecisionNow(context.Background(), &acc2, q2, b2); !isProviderUnavailable(err) {
		t.Fatalf("a different session must still open its own fresh question, never reuse the old "+
			"answer, got err=%v", err)
	}
}

// TestBarWindowFixManagementExpiryStillAppliesDespiteSameBarWindow proves
// TTL/expiry is untouched: an answer that arrives, or is first checked,
// after its own TTL has elapsed must stay refused even when BarWindowID
// matches exactly.
func TestBarWindowFixManagementExpiryStillAppliesDespiteSameBarWindow(t *testing.T) {
	cfg, a, _ := asyncRunnerFixture(t)
	now := fixedNow
	clock := func() time.Time { return now }
	a.Now = clock
	r, err := NewAIRunner(cfg, Registry{AdapterGPT: a, AdapterClaude: a}, clock)
	if err != nil {
		t.Fatalf("NewAIRunner: %v", err)
	}

	snap1 := obsSnapshot(t, cfg, 4000.00, 0.0001, 1000, now)
	q := NewAIRequest(PurposeManagement, snap1, "session-demo2-ttl", "pos-demo2-ttl", now, *cfg.AI.MaxStaleness)
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: q.Timeframe, OpenPosition: &BriefPosition{Side: "LONG"}}
	var acc Accounting
	acc.SessionID = q.SessionID

	if _, err := r.ManageDecisionNow(context.Background(), &acc, q, b); !isProviderUnavailable(err) {
		t.Fatalf("expected the opening call to be pending, got %v", err)
	}

	now = now.Add(*cfg.AI.MaxStaleness + time.Minute)
	if err := a.completeByRequestID(q.RequestID, q.Symbol, now,
		RawResponse{Action: "CLOSE", Confidence: 0.8, Rationale: "late"}); !errors.Is(err, errAsyncStale) {
		t.Fatalf("expected the late callback itself to be refused as stale, got %v", err)
	}

	// Checked again with the SAME bar window (no new bar closed, only time
	// passing), well past the cadence too.
	now = now.Add(*cfg.AI.ProposalInterval)
	snap2 := obsSnapshot(t, cfg, 4000.00, 0.0001, 1000, now)
	if snap2.BarWindowID != snap1.BarWindowID {
		t.Fatal("fixture error: this case must keep the same bar window throughout")
	}
	q2 := NewAIRequest(PurposeManagement, snap2, "session-demo2-ttl", "pos-demo2-ttl", now, *cfg.AI.MaxStaleness)
	b2 := Brief{Context: q2, Symbol: q2.Symbol, Timeframe: q2.Timeframe, OpenPosition: &BriefPosition{Side: "LONG"}}
	if _, err := r.ManageDecisionNow(context.Background(), &acc, q2, b2); !isProviderUnavailable(err) {
		t.Fatalf("a position with no accepted (stale was refused) answer must stay blocked, got %v", err)
	}
}
