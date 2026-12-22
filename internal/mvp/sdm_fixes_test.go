package mvp

// QTRS-STANDALONE-DEMO-MVP-001, round 2 third sub-round: regressions proving
// the 3 gaps the independent standalone review (SDM-01/02/03) found are
// actually closed, over the PRODUCTION assembly and a fake clock/loopback —
// never a real database, network host or credential.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// recordingNotifier is an in-memory Notifier used only to OBSERVE what the
// runtime decided to send, never to reach a network.
type recordingNotifier struct {
	mu    sync.Mutex
	kinds []string
}

func (n *recordingNotifier) Notify(kind, _ string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.kinds = append(n.kinds, kind)
}
func (n *recordingNotifier) Close(context.Context) error { return nil }
func (n *recordingNotifier) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.kinds)
}

// SDM-01: a session that reaches its OWN configured duration bound, while
// flat, closes itself out durably AND ends the service run — the literal gap
// the review's memory-fixture probe demonstrated (the loop slept on past
// expiry instead of ending).
func TestSDM01RunEndsServiceOnceExpiredAndFlat(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	// Jump straight past the configured bound, flat, before any cycle runs:
	// the very first Step must observe expiry, finalize and (by returning
	// into Run's own check) end the service.
	h.clock.Add(int64(*h.rt.cfg.Risk.MaxSessionDuration + time.Minute))

	err := h.rt.Run(context.Background(), nil, time.Hour)
	if err != nil {
		t.Fatalf("Run must end cleanly on expiry while flat, got: %v", err)
	}
	if !h.rt.eng.sessionFinalized {
		t.Fatal("the expired session was never durably finalized")
	}
	if !h.rt.eng.health.SessionExpired {
		t.Fatal("the expiry itself was never recorded")
	}
	if h.svc.Venue.Position() != 0 {
		t.Fatalf("an entry was admitted into an already-expired session: %v", h.svc.Venue.Mutations())
	}
}

// SDM-01 (the deliberate asymmetry): a plain /stop is an Owner PAUSE, not a
// declaration that the deployment is over. Once flat it still gets its
// durable close record, but it must NOT end the service the way expiry
// does — an Owner who /starts again later must not need to restart the
// binary.
func TestSDM01PlainStopClosesSessionButDoesNotEndTheService(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	h.command("/stop")

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	err := h.rt.Run(ctx, nil, 10*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a plain /stop must keep the service running until the process context ends it; got: %v", err)
	}
	if !h.rt.eng.sessionFinalized {
		t.Fatal("a /stop'd, flat session must still be closed out durably")
	}
	if h.rt.eng.health.SessionExpired {
		t.Fatal("a plain /stop must never be recorded as an expiry")
	}
	if h.svc.Venue.Position() != 0 {
		t.Fatalf("a stopped session admitted an entry: %v", h.svc.Venue.Mutations())
	}
}

// SDM-02: a persistent management/AI failure latches to exactly ONE Discord
// notice per failure episode, and a later, SEPARATE failure episode (after
// an intervening success) notifies again. Without the latch a stalled
// provider would refire this every single cycle for as long as it stays
// down.
func TestSDM02ManagementFailureNotifiesOnceThenAgainOnlyAfterRecovery(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	rn := &recordingNotifier{}
	h.rt.notify = rn
	h.command("/start")
	h.stepUntil(3, "filled and protected", filledAndProtected)
	// The entry itself notifies ("เปิดโพซิชัน"); only the failure-episode
	// notices from here on are what this test is about.
	base := rn.count()

	failing := &FakeAdapter{AdapterName: "test-management-unavailable",
		ManageScript: []FakeReply{{Err: ErrProviderUnavailable}}}
	h.rt.run.proposer = failing

	for i := 0; i < 3; i++ {
		h.step()
	}
	if n := rn.count() - base; n != 1 {
		t.Fatalf("want exactly 1 notice across 3 consecutive failures of the SAME episode, got %d", n)
	}

	recovered := &FakeAdapter{AdapterName: "test-management-recovered",
		ManageScript: []FakeReply{{Response: RawResponse{Action: "HOLD", UsageReported: true}}}}
	h.rt.run.proposer = recovered
	h.step()
	if n := rn.count() - base; n != 1 {
		t.Fatalf("a recovery itself must not notify anything, got %d", n)
	}

	h.rt.run.proposer = failing
	h.step()
	if n := rn.count() - base; n != 2 {
		t.Fatalf("a NEW failure episode after a recovery must notify again, got %d", n)
	}
}

// SDM-01 (round 3, Owner's explicit §4 correction of round 2's reading):
// /stop must close the still-active exposure deterministically BEFORE the AI
// is ever consulted again — not as a fallback that only fires once an AI
// answer fails. A PERSISTENT HOLD adapter is scripted here precisely to
// prove this: if /stop regressed into an AI-first design, the position
// would stay open on the AI's HOLD answer and manageCalls would be nonzero.
// Per the Owner's own words, the close must not be conditional on the AI at
// all.
func TestSDM01StopClosesBeforeConsultingAIEvenOnPersistentHold(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	h.stepUntil(3, "filled and protected", filledAndProtected)

	hold := &FakeAdapter{AdapterName: "test-management-persistent-hold",
		ManageScript: []FakeReply{{Response: RawResponse{Action: "HOLD", UsageReported: true}}}}
	h.rt.run.proposer = hold

	sawProtectedWhileOpen := h.svc.Venue.Position() > 0 && h.status().Protected
	h.command("/stop")
	for i := 0; i < 8 && h.svc.Venue.Position() > 0; i++ {
		h.step()
		if h.svc.Venue.Position() == 0 {
			break
		}
		// At no point while exposure is still open may protection be
		// dropped: the deterministic close must never pass through an
		// unprotected gap.
		if !h.status().Protected {
			t.Fatal("exposure went unprotected while /stop was closing it out without AI")
		}
		sawProtectedWhileOpen = true
	}
	if got := h.svc.Venue.Position(); got != 0 {
		t.Fatalf("a /stop'd position was never closed despite a persistent AI HOLD: "+
			"position=%v mutations=%v", got, h.svc.Venue.Mutations())
	}
	if !sawProtectedWhileOpen {
		t.Fatal("test setup error: never observed the position open and protected before it closed")
	}
	if hold.manageCalls != 0 {
		t.Fatalf("a /stop'd closure must never consult the AI's management decision at all; "+
			"it was called %d time(s)", hold.manageCalls)
	}
	// Once actually flat, finalizeIfDue closes the session out durably.
	h.step()
	if !h.rt.eng.sessionFinalized || !h.rt.eng.sessionClosedFlat {
		t.Fatal("a /stop'd session that reached flat without AI must still be closed out durably as flat")
	}
}

// SDM-01 (round 3): the same /stop closure, with the AI permanently
// unavailable instead of persistently answering HOLD — the symmetric case,
// proving the fix is not merely "skip a slow/failing AI" but a genuine
// AI-independent close regardless of what the AI would have said.
func TestSDM01StopClosesDeterministicallyWithAIPermanentlyUnavailable(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	h.stepUntil(3, "filled and protected", filledAndProtected)

	unavailable := &FakeAdapter{AdapterName: "test-management-permanently-unavailable",
		ManageScript: []FakeReply{{Err: ErrProviderUnavailable}}}
	h.rt.run.proposer = unavailable
	h.command("/stop")

	for i := 0; i < 8 && h.svc.Venue.Position() > 0; i++ {
		h.step()
	}
	if got := h.svc.Venue.Position(); got != 0 {
		t.Fatalf("a /stop'd position with the AI permanently unavailable was never closed: "+
			"position=%v mutations=%v", got, h.svc.Venue.Mutations())
	}
	if unavailable.manageCalls != 0 {
		t.Fatalf("a /stop'd closure must never consult the AI at all; it was called %d time(s)",
			unavailable.manageCalls)
	}
}

// SDM-01 (round 2 re-review): a session that reaches its OWN expiry while
// exposure is still ACTIVE must close it deterministically through the SAME
// bounded exit the episode closeout already uses, with NO dependency on the
// AI ever answering. The management adapter is left permanently unavailable
// throughout: if the fix regressed into consulting it again, manageCalls
// would be nonzero.
func TestSDM01ExpiryWithActiveExposureClosesDeterministicallyWithoutAI(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	h.stepUntil(3, "filled and protected", filledAndProtected)

	unavailable := &FakeAdapter{AdapterName: "test-management-permanently-unavailable",
		ManageScript: []FakeReply{{Err: ErrProviderUnavailable}}}
	h.rt.run.proposer = unavailable
	h.rt.eng.health.SessionExpired = true

	for i := 0; i < 5; i++ {
		h.step()
		if h.svc.Venue.Position() == 0 {
			break
		}
	}
	if got := h.svc.Venue.Position(); got != 0 {
		t.Fatalf("the active exposure was never closed after expiry with AI permanently unavailable: "+
			"position=%v mutations=%v", got, h.svc.Venue.Mutations())
	}
	if unavailable.manageCalls != 0 {
		t.Fatalf("the deterministic expiry closure must never consult the AI; it was called %d time(s)",
			unavailable.manageCalls)
	}
	// Once actually flat, the existing finalizeIfDue path still durably
	// closes the session — unchanged, not reopened by this fix.
	h.step()
	if !h.rt.eng.sessionFinalized {
		t.Fatal("an expired session that is now flat must still be closed out durably")
	}
	if !h.rt.eng.sessionClosedFlat {
		t.Fatal("a genuinely flat close must be recorded as flat, not as a handover")
	}
}

// SDM-01 (round 2 re-review): an expired session with an EXPLICIT HANDOVER
// still carrying residual exposure must never be reported as "closed out" —
// that claims a flat/trading success that never happened. Run must still end
// (the handover authorizes someone else to manage it from here), but the
// flat-vs-handover state and the log text must be truthful.
func TestSDM01ExplicitHandoverAtExpiryIsReportedTruthfullyNotAsFlat(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	h.stepUntil(3, "filled and protected", filledAndProtected)

	if err := h.rt.eng.CloseSession(context.Background(), true); err != nil {
		t.Fatalf("explicit handover: %v", err)
	}
	if !h.rt.eng.sessionFinalized {
		t.Fatal("an explicit handover must still set sessionFinalized, so it is never re-attempted")
	}
	if h.rt.eng.sessionClosedFlat {
		t.Fatal("an explicit handover with residual exposure must NOT be recorded as a flat close")
	}
	h.rt.eng.health.SessionExpired = true

	err := h.rt.Run(context.Background(), nil, time.Hour)
	if err != nil {
		t.Fatalf("Run must still end cleanly on an expired, finalized session, got: %v", err)
	}
	if h.svc.Venue.Position() == 0 {
		t.Fatal("test setup error: the handover scenario must still carry residual exposure")
	}
	found := false
	for _, a := range h.rt.Actions {
		if strings.Contains(a, "EXPLICIT HANDOVER") && strings.Contains(a, "NOT flat") {
			found = true
		}
		if strings.Contains(a, "closed out") && !strings.Contains(a, "HANDOVER") {
			t.Fatalf("a handover with residual exposure must never be logged as a flat close out: %q", a)
		}
	}
	if !found {
		t.Fatalf("expected a truthful handover-not-flat message in the run log, got: %v", h.rt.Actions)
	}
}

// SDM-02 (round 2 re-review): a blocked ENTRY decision (the provider
// producing nothing usable) now notifies, latched to one notice per failure
// episode, exactly like the already-accepted management-failure latch — and
// it still never opens an order on no answer.
func TestSDM02EntryFailureNotifiesOnceThenAgainOnlyAfterRecovery(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	rn := &recordingNotifier{}
	h.rt.notify = rn
	h.command("/start")
	base := rn.count()

	// The synthetic feed alternates a usable and a stale-snapshot cycle, so
	// not every Step actually reaches EntryDecisionNow. Each phase below
	// steps until the SCRIPTED adapter was actually called the needed
	// number of times, rather than assuming a fixed step count does it.
	failing := &FakeAdapter{AdapterName: "test-entry-unavailable",
		EntryScript: []FakeReply{{Err: ErrProviderUnavailable}}}
	h.rt.run.proposer = failing
	h.rt.run.checker = failing
	for i := 0; i < 8 && failing.entryCalls < 3; i++ {
		h.step()
	}
	if failing.entryCalls < 3 {
		t.Fatalf("the failing entry provider was never actually exercised 3 times; calls=%d", failing.entryCalls)
	}
	if n := rn.count() - base; n != 1 {
		t.Fatalf("want exactly 1 notice across repeated entry failures of the SAME episode, got %d", n)
	}
	if h.svc.Venue.Position() != 0 {
		t.Fatalf("a blocked entry decision must never open an order: %v", h.svc.Venue.Mutations())
	}

	recovered := &FakeAdapter{AdapterName: "test-entry-recovered",
		EntryScript: []FakeReply{{Response: RawResponse{Action: string(ActionNoTrade), UsageReported: true}}}}
	h.rt.run.proposer = recovered
	h.rt.run.checker = recovered
	for i := 0; i < 8 && recovered.entryCalls < 1; i++ {
		h.step()
	}
	if recovered.entryCalls < 1 {
		t.Fatal("the recovered entry provider was never actually exercised")
	}
	if n := rn.count() - base; n != 1 {
		t.Fatalf("a recovery itself must not notify anything, got %d", n)
	}

	failingAgain := &FakeAdapter{AdapterName: "test-entry-unavailable-again",
		EntryScript: []FakeReply{{Err: ErrProviderUnavailable}}}
	h.rt.run.proposer = failingAgain
	h.rt.run.checker = failingAgain
	for i := 0; i < 8 && failingAgain.entryCalls < 1; i++ {
		h.step()
	}
	if failingAgain.entryCalls < 1 {
		t.Fatal("the new failure episode's entry provider was never actually exercised")
	}
	if n := rn.count() - base; n != 2 {
		t.Fatalf("a NEW entry-failure episode after a recovery must notify again, got %d", n)
	}
}

// SDM-02 (round 3): a permanently rejected (HTTP 400) final summary must be
// surfaced as a FACT by the runtime's OWN shutdown path — closeNotifier, the
// exact function Run defers at the one lifecycle boundary — not just by a
// raw WebhookNotifier.Close() call or a bare Stats() counter check. This
// drives a REAL WebhookNotifier, pointed at a rejecting local test server,
// through that real runtime function and inspects r.Actions, the same
// durable evidence the Owner's own audit trail reads.
func TestSDM02RuntimeFinalizationSurfacesARejectedFinalSummary(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	t.Setenv("QTRS_TEST_WEBHOOK", srv.URL)
	cfg := loadNotifierTestConfig(t, true)
	wn := NewNotifier(cfg).(*WebhookNotifier)

	h := newSynthHarness(t, ScenarioNominal, nil)
	h.rt.notify = wn
	wn.Notify("สรุปเซสชัน", "session closed automatically: net 0.00")

	before := len(h.rt.Actions)
	h.rt.closeNotifier()

	if got := atomic.LoadInt32(&attempts); got == 0 {
		t.Fatal("test setup error: the rejecting server was never actually contacted")
	}
	found := false
	for _, a := range h.rt.Actions[before:] {
		if strings.Contains(a, "were not delivered") {
			found = true
		}
		if strings.Contains(a, "did not drain") {
			t.Fatalf("a permanent 400, which the worker does not retry, must not be reported as a drain "+
				"timeout: %q", a)
		}
	}
	if !found {
		t.Fatalf("a rejected final summary must be surfaced via the runtime's own shutdown path, "+
			"not falsely treated as sent or silently dropped: actions=%v", h.rt.Actions[before:])
	}
}

// SDM-02 (round 3) control case: the same runtime shutdown path, with the
// final summary actually accepted, must log no delivery-failure fact at all.
func TestSDM02RuntimeFinalizationControlCaseSuccessfulDeliveryLogsNoFailure(t *testing.T) {
	received := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case received <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("QTRS_TEST_WEBHOOK", srv.URL)
	cfg := loadNotifierTestConfig(t, true)
	wn := NewNotifier(cfg).(*WebhookNotifier)

	h := newSynthHarness(t, ScenarioNominal, nil)
	h.rt.notify = wn
	wn.Notify("สรุปเซสชัน", "session closed automatically: net 0.00")

	select {
	case <-received:
	case <-time.After(2 * time.Second):
		t.Fatal("test setup error: the accepting server never received the notice")
	}

	before := len(h.rt.Actions)
	h.rt.closeNotifier()
	for _, a := range h.rt.Actions[before:] {
		if strings.Contains(a, "were not delivered") || strings.Contains(a, "did not drain") {
			t.Fatalf("a successfully delivered final summary must not be reported as a delivery "+
				"failure: %q", a)
		}
	}
}
