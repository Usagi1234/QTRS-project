package mvp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests drive the ACTUAL AIRunner entry points (EntryDecisionNow,
// ManageDecisionNow) with an AsyncCallbackAdapter in the proposer slot, not
// just the adapter in isolation as the first round's tests did. They cover
// the correction round's four findings: AAI-01 (a successful subscription
// answer must not be rejected as a budget violation), AAI-02 (a stale or
// cross-context answer must never be relabeled onto a new question, and a
// consumed/reopened RequestID must never be replayed), AAI-03 (a result that
// arrived within its own TTL must be consumable before the next cadence
// tick, without extending the TTL or the cadence), and AAI-04 (pending/used
// memory is bounded and swept).

func asyncRunnerFixture(t *testing.T) (*Config, *AsyncCallbackAdapter, *AIRunner) {
	t.Helper()
	cfg := freshConfig(t)
	a := newTestAsyncAdapter("")
	r, err := NewAIRunner(cfg, Registry{AdapterGPT: a, AdapterClaude: a}, func() time.Time { return fixedNow })
	if err != nil {
		t.Fatalf("NewAIRunner: %v", err)
	}
	return cfg, a, r
}

// TestAsyncRunnerManagementAcceptsFreshSubscriptionAnswer is the AAI-01
// targeted fix: a subscription adapter never reports usage, and charge() used
// to treat that as a terminal budget violation for EVERY completed answer,
// metered or not, so a management decision could never actually be produced
// through the real runner. It must now succeed end to end.
func TestAsyncRunnerManagementAcceptsFreshSubscriptionAnswer(t *testing.T) {
	_, a, r := asyncRunnerFixture(t)
	q := testManageRequest()
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m", OpenPosition: &BriefPosition{Side: "LONG"}}
	var acc Accounting
	acc.SessionID = q.SessionID

	if _, err := r.ManageDecisionNow(context.Background(), &acc, q, b); !isProviderUnavailable(err) {
		t.Fatalf("expected the opening call to be pending, got %v", err)
	}
	if err := a.completeByRequestID(q.RequestID, q.Symbol, fixedNow,
		RawResponse{Action: "CLOSE", Confidence: 0.66, Rationale: "test"}); err != nil {
		t.Fatalf("completeByRequestID: %v", err)
	}

	p, err := r.ManageDecisionNow(context.Background(), &acc, q, b)
	if err != nil {
		t.Fatalf("expected the fresh subscription answer to be accepted, got %v", err)
	}
	if p.Action != ActionClose {
		t.Fatalf("unexpected action: %+v", p)
	}
	if p.UsageKnown {
		t.Fatalf("usage must stay honestly UNKNOWN for a subscription adapter, not fabricated true")
	}
	if acc.AIUsageUnknownCalls == 0 {
		t.Fatalf("the unknown-usage call must still be counted for audit, got AIUsageUnknownCalls=%d",
			acc.AIUsageUnknownCalls)
	}
}

// TestAsyncRunnerEntrySucceedsThroughAnExplicitSubscriptionAdapter is round
// 3's AAI-01 closure. Round 2 left entry structurally impossible through a
// subscription adapter: DecideEntry's "unknown usage never authorizes an
// entry" rule blocked every answer with UNKNOWN usage, subscription or
// metered alike, which the Owner's round-3 correction required reconciled
// truthfully rather than left as a permanent limitation. A subscription
// adapter's own opt-in (Subscription()) is now carried into the proposal and
// lets it authorize an entry, while its usage still truthfully reports
// UNKNOWN -- nothing is fabricated. TestAsyncRunnerEntryBlockedForNon
// SubscriptionUnknownUsage proves the SAME rule still blocks a metered
// adapter: this is a narrow, explicit exception, not a relaxation.
func TestAsyncRunnerEntrySucceedsThroughAnExplicitSubscriptionAdapter(t *testing.T) {
	cfg, a, r := asyncRunnerFixture(t)
	*cfg.AI.Entry.RequireAgreement = false
	q := testEntryRequest()
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m"}
	var acc Accounting
	acc.SessionID = q.SessionID

	d := r.EntryDecisionNow(context.Background(), &acc, b)
	if !d.Blocked {
		t.Fatalf("expected the opening call to be pending/blocked, got %+v", d)
	}
	if err := a.completeByRequestID(q.RequestID, q.Symbol, fixedNow,
		RawResponse{Action: "LONG", Confidence: 0.9, Rationale: "test"}); err != nil {
		t.Fatalf("completeByRequestID: %v", err)
	}

	d = r.EntryDecisionNow(context.Background(), &acc, b)
	if d.Blocked || d.Action != ActionLong {
		t.Fatalf("an explicit subscription answer must now authorize an entry, got %+v", d)
	}
	if d.Proposer == nil || d.Proposer.UsageKnown || !d.Proposer.Subscription {
		t.Fatalf("usage must stay honestly UNKNOWN, with Subscription recorded truthfully, got %+v", d.Proposer)
	}
}

// TestAsyncRunnerEntryBlockedForNonSubscriptionUnknownUsage proves the
// invariant the fix above deliberately leaves untouched: an adapter that does
// NOT declare itself a subscription (standing in for a metered/paid
// provider) still has its entry blocked when its spend is unknown.
func TestAsyncRunnerEntryBlockedForNonSubscriptionUnknownUsage(t *testing.T) {
	cfg := freshConfig(t)
	*cfg.AI.Entry.RequireAgreement = false
	strict := &FakeAdapter{AdapterName: "not-subscription",
		EntryScript: []FakeReply{{Response: RawResponse{Action: "LONG", Confidence: 0.9}}}}
	r, err := NewAIRunner(cfg, Registry{AdapterGPT: strict, AdapterClaude: strict},
		func() time.Time { return fixedNow })
	if err != nil {
		t.Fatalf("NewAIRunner: %v", err)
	}
	b := boundBrief()
	var acc Accounting
	acc.SessionID = b.Context.SessionID

	d := r.EntryDecisionNow(context.Background(), &acc, b)
	if !d.Blocked || d.Action != ActionNoTrade {
		t.Fatalf("a metered adapter's unknown-usage answer must stay blocked, got %+v", d)
	}
	if !strings.Contains(d.BlockedReason, "UNKNOWN") {
		t.Fatalf("blocked reason must name the actual cause, got %q", d.BlockedReason)
	}
}

// TestAsyncRunnerManagementNeverInheritsAStaleCrossContextAnswer is the
// AAI-02 targeted fix: the old slot answered for one session/snapshot must be
// explicitly cancelled, never relabeled, when a new management call arrives
// for the same position under a different session/snapshot.
func TestAsyncRunnerManagementNeverInheritsAStaleCrossContextAnswer(t *testing.T) {
	_, a, r := asyncRunnerFixture(t)
	q := testManageRequest()
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m", OpenPosition: &BriefPosition{Side: "LONG"}}
	var acc Accounting
	acc.SessionID = q.SessionID

	if _, err := r.ManageDecisionNow(context.Background(), &acc, q, b); !isProviderUnavailable(err) {
		t.Fatalf("expected the opening call to be pending, got %v", err)
	}
	if err := a.completeByRequestID(q.RequestID, q.Symbol, fixedNow,
		RawResponse{Action: "CLOSE", Confidence: 0.9, Rationale: "old answer"}); err != nil {
		t.Fatalf("completeByRequestID: %v", err)
	}

	q2 := q
	q2.RequestID, q2.SnapshotID, q2.SessionID = "air-manage-next", "snap-next", "s2"
	acc2 := acc
	acc2.SessionID = q2.SessionID
	p, err := r.ManageDecisionNow(context.Background(), &acc2, q2, b)
	if !isProviderUnavailable(err) {
		t.Fatalf("a different session/snapshot must open its own fresh question, never reuse the old "+
			"answer; got proposal=%+v err=%v", p, err)
	}
}

// TestAsyncRunnerManagementConsumesAFreshResultBeforeTheNextCadenceTick is the
// AAI-03 targeted fix: the configured cadence (15m) is longer than the
// configured TTL (5m), so a timely answer that arrived well inside its own
// TTL must still be consumable the moment it is checked, without waiting for
// the next cadence-gated poll -- consuming an already-arrived answer opens no
// new question, so it owes the cadence nothing.
func TestAsyncRunnerManagementConsumesAFreshResultBeforeTheNextCadenceTick(t *testing.T) {
	cfg, a, _ := asyncRunnerFixture(t)
	now := fixedNow
	clock := func() time.Time { return now }
	a.Now = clock
	r, err := NewAIRunner(cfg, Registry{AdapterGPT: a, AdapterClaude: a}, clock)
	if err != nil {
		t.Fatalf("NewAIRunner: %v", err)
	}
	q := testManageRequest()
	q.RequestedUTC, q.TTL = now, *cfg.AI.MaxStaleness
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m", OpenPosition: &BriefPosition{Side: "LONG"}}
	var acc Accounting
	acc.SessionID = q.SessionID

	if _, err := r.ManageDecisionNow(context.Background(), &acc, q, b); !isProviderUnavailable(err) {
		t.Fatalf("expected the opening call to be pending, got %v", err)
	}

	// The answer arrives 1 minute later, well inside the 5-minute TTL.
	now = now.Add(time.Minute)
	if err := a.completeByRequestID(q.RequestID, q.Symbol, now,
		RawResponse{Action: "CLOSE", Confidence: 0.8, Rationale: "timely"}); err != nil {
		t.Fatalf("completeByRequestID: %v", err)
	}

	// Checked again 1 minute after that -- 2 minutes total, far short of the
	// 15-minute cadence that would otherwise gate a brand new question.
	now = now.Add(time.Minute)
	p, err := r.ManageDecisionNow(context.Background(), &acc, q, b)
	if err != nil {
		t.Fatalf("a timely result must be consumable before the next cadence tick, got %v", err)
	}
	if p.Action != ActionClose {
		t.Fatalf("unexpected action: %+v", p)
	}
}

// TestAsyncRunnerManagementLateResultIsRefused is the AAI-03 companion case:
// an answer that arrives, or is first checked, only after its own TTL has
// elapsed must stay refused -- the fix must not mask a genuinely stale
// answer by extending anything.
func TestAsyncRunnerManagementLateResultIsRefused(t *testing.T) {
	cfg, a, _ := asyncRunnerFixture(t)
	now := fixedNow
	clock := func() time.Time { return now }
	a.Now = clock
	r, err := NewAIRunner(cfg, Registry{AdapterGPT: a, AdapterClaude: a}, clock)
	if err != nil {
		t.Fatalf("NewAIRunner: %v", err)
	}
	q := testManageRequest()
	q.RequestedUTC, q.TTL = now, *cfg.AI.MaxStaleness
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m", OpenPosition: &BriefPosition{Side: "LONG"}}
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

	now = now.Add(*cfg.AI.ProposalInterval)
	if _, err := r.ManageDecisionNow(context.Background(), &acc, q, b); !isProviderUnavailable(err) {
		t.Fatalf("a position with no accepted answer must stay blocked, got %v", err)
	}
}

// TestAsyncAdapterSweepBoundsPendingAndUsedMemory is the AAI-04 targeted fix:
// a long-running session must not accumulate pending slots, used-RequestID
// memory or snapshot files without bound.
func TestAsyncAdapterSweepBoundsPendingAndUsedMemory(t *testing.T) {
	dir := t.TempDir()
	a := newTestAsyncAdapter(dir)
	now := fixedNow
	a.Now = func() time.Time { return now }

	oldQ := testAsyncRequest("air-old-001", "ETHUSDT", PurposeEntryProposal, "", now, time.Minute)
	if _, err := a.ask(Brief{Context: oldQ, Symbol: oldQ.Symbol}); !isProviderUnavailable(err) {
		t.Fatalf("expected the opening ask() to be unavailable, got %v", err)
	}
	snapshotPath := filepath.Join(dir, oldQ.RequestID+".json")
	if _, err := os.Stat(snapshotPath); err != nil {
		t.Fatalf("expected a snapshot file for the old slot: %v", err)
	}

	// Advance well past the slot's own TTL plus the retention grace, then
	// touch a DIFFERENT key: that touch must sweep the stale slot away
	// instead of letting it sit in memory and on disk forever.
	now = now.Add(time.Minute + asyncUsedRetention + time.Minute)
	otherQ := testAsyncRequest("air-new-001", "BTCUSDT", PurposeEntryProposal, "", now, time.Minute)
	if _, err := a.ask(Brief{Context: otherQ, Symbol: otherQ.Symbol}); !isProviderUnavailable(err) {
		t.Fatalf("expected the opening ask() for the new key to be unavailable, got %v", err)
	}

	if _, ok := a.pendingSnapshot(slotKey(oldQ)); ok {
		t.Fatalf("the stale slot must have been swept from memory")
	}
	if _, err := os.Stat(snapshotPath); !os.IsNotExist(err) {
		t.Fatalf("the stale slot's snapshot file must have been removed, stat err=%v", err)
	}
}
