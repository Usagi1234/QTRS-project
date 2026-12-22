package mvp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"qtrs/internal/demo"
)

// --- durability classification -------------------------------------------

func TestClassifyCommitNeverAssumesARollback(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want CommitOutcome
	}{
		{"no error is a proven commit", nil, CommitCommitted},
		{"08007 transaction resolution unknown", &pgconn.PgError{Code: "08007"}, CommitUnknown},
		{"40003 statement completion unknown", &pgconn.PgError{Code: "40003"}, CommitUnknown},
		{"08006 connection failure", &pgconn.PgError{Code: "08006"}, CommitUnknown},
		{"08000 connection exception", &pgconn.PgError{Code: "08000"}, CommitUnknown},
		{"23505 unique violation is a proven refusal", &pgconn.PgError{Code: "23505"}, CommitRejected},
		{"42501 insufficient privilege is a proven refusal", &pgconn.PgError{Code: "42501"},
			CommitRejected},
		{"42601 syntax error is a proven refusal", &pgconn.PgError{Code: "42601"}, CommitRejected},
		{"40001 serialization failure is a proven refusal", &pgconn.PgError{Code: "40001"},
			CommitRejected},
		{"EOF at the commit boundary", io.EOF, CommitUnknown},
		{"unexpected EOF", io.ErrUnexpectedEOF, CommitUnknown},
		{"a closed connection", net.ErrClosed, CommitUnknown},
		{"a reset connection", syscall.ECONNRESET, CommitUnknown},
		{"a broken pipe", syscall.EPIPE, CommitUnknown},
		{"a timed-out socket", syscall.ETIMEDOUT, CommitUnknown},
		{"a context deadline", context.DeadlineExceeded, CommitUnknown},
		{"a cancelled context", context.Canceled, CommitUnknown},
		{"a wrapped 08007", fmt.Errorf("commit: %w", &pgconn.PgError{Code: "08007"}), CommitUnknown},
		{"a wrapped unique violation", fmt.Errorf("commit: %w", &pgconn.PgError{Code: "23505"}),
			CommitRejected},
		{"an op error", &net.OpError{Op: "write", Err: io.EOF}, CommitUnknown},
		{"anything unclassified", errors.New("who knows"), CommitUnknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ClassifyCommit(c.err); got != c.want {
				t.Fatalf("ClassifyCommit(%v) = %s, want %s", c.err, got, c.want)
			}
		})
	}
}

func TestABlanketPgErrorRuleWouldBeWrong(t *testing.T) {
	// The explicit guard against "any PgError means rolled back": these two are
	// both PgError and they must classify differently.
	if ClassifyCommit(&pgconn.PgError{Code: "08007"}) == ClassifyCommit(&pgconn.PgError{Code: "23505"}) {
		t.Fatal("08007 (unknown) and 23505 (proven refusal) must not share a verdict")
	}
}

// --- engine harness -------------------------------------------------------

type harness struct {
	cfg   *Config
	venue *SimVenue
	store *MemoryStore
	eng   *Engine
	ctl   *Controller
	plan  SubmissionPlan
	gate  Gate
	now   time.Time
	// deliveries counts control deliveries, so each one gets its own
	// interaction id.
	deliveries int
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	cfg, snap, exp, acc, pre, h := readyState(t)
	venue := NewSimVenue()
	store := NewMemoryStore()
	now := fixedNow
	eng, err := NewEngine(cfg, venue, store, func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	eng.SetPrerequisites(pre)
	eng.SetAccounting(acc)
	// The engine is given the market snapshot, because the gate it revalidates
	// at submission is the FULL gate: readiness included.
	eng.SetSnapshot(snap)
	// The harness represents a RUNNING session with no session id yet, which is
	// what a process looks like between a restart and its first /start: entries
	// are admissible once /start opens the session, and /start still opens one.
	h.ControlState = ControlStarted
	eng.SetHealth(h)
	ctl, err := NewController(cfg, eng, func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	plan, err := PlanSubmission(cfg, ActionLong, baseQuote(goldPx), FixtureCapital(cfg, now), now)
	if err != nil {
		t.Fatalf("PlanSubmission: %v", err)
	}
	gate := EvaluateGate(cfg, snap, exp, acc, pre, h, now)
	if !gate.NewEntryAllowed {
		t.Fatalf("the harness must start able to enter: %v", gate.EntryBlockers)
	}
	return &harness{cfg: cfg, venue: venue, store: store, eng: eng, ctl: ctl, plan: plan, gate: gate, now: now}
}

func (h *harness) intent(id string) Intent {
	return Intent{IntentID: "intent-" + id, ClientOrderID: "entry-" + id, SessionID: "s1", Symbol: "XAUUSDT"}
}

func countCalls(calls []string, prefix string) int {
	n := 0
	for _, c := range calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// --- intent before send ---------------------------------------------------

func TestTheIntentIsDurableBeforeAnythingIsSent(t *testing.T) {
	h := newHarness(t)
	in := h.intent("1")
	if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, in); err != nil {
		t.Fatalf("OpenEntry: %v", err)
	}
	if _, ok := h.store.Intents[in.IntentID]; !ok {
		t.Fatal("the intent must be recorded")
	}
	if got := countCalls(h.venue.MutatingCalls(), "SubmitEntry"); got != 1 {
		t.Fatalf("exactly one entry submission, got %d", got)
	}
	if st := h.eng.Exposure().State; st != SlotFilled {
		t.Fatalf("slot %s, want FILLED", st)
	}
}

func TestAProvenRecorderRefusalSendsNothing(t *testing.T) {
	h := newHarness(t)
	h.store.FailIntentCommit = &pgconn.PgError{Code: "23505", Message: "duplicate key"}
	err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, h.intent("1"))
	if !errors.Is(err, ErrIntentNotDurable) {
		t.Fatalf("want ErrIntentNotDurable, got %v", err)
	}
	if n := len(h.venue.MutatingCalls()); n != 0 {
		t.Fatalf("nothing may be sent after a proven recorder refusal, got %v", h.venue.MutatingCalls())
	}
}

func TestAnAmbiguousCommitBlocksTheSendUntilItIsResolved(t *testing.T) {
	t.Run("proven absent: nothing was sent and the slot is released", func(t *testing.T) {
		h := newHarness(t)
		h.store.FailIntentCommit = &pgconn.PgError{Code: "08007"}
		h.store.IntentVisibleDespiteError = false
		err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, h.intent("1"))
		if !errors.Is(err, ErrIntentNotDurable) {
			t.Fatalf("want ErrIntentNotDurable, got %v", err)
		}
		if n := len(h.venue.MutatingCalls()); n != 0 {
			t.Fatalf("nothing may be sent: %v", h.venue.MutatingCalls())
		}
		if st := h.eng.Exposure().State; st != SlotFree {
			t.Fatalf("a proven-absent commit releases the slot, got %s", st)
		}
	})

	t.Run("proven present: the send proceeds", func(t *testing.T) {
		h := newHarness(t)
		h.store.FailIntentCommit = &pgconn.PgError{Code: "40003"}
		h.store.IntentVisibleDespiteError = true
		if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, h.intent("1")); err != nil {
			t.Fatalf("a commit that provably took effect allows the send: %v", err)
		}
		if got := countCalls(h.venue.MutatingCalls(), "SubmitEntry"); got != 1 {
			t.Fatalf("one submission, got %d", got)
		}
	})

	t.Run("unresolvable: the send is blocked and capacity is held", func(t *testing.T) {
		h := newHarness(t)
		h.store.FailIntentCommit = io.EOF
		h.store.FailIntentExists = errors.New("the database is still unreachable")
		err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, h.intent("1"))
		if !errors.Is(err, ErrIntentUnknown) {
			t.Fatalf("want ErrIntentUnknown, got %v", err)
		}
		if n := len(h.venue.MutatingCalls()); n != 0 {
			t.Fatalf("an unresolved intent must send nothing: %v", h.venue.MutatingCalls())
		}
		if st := h.eng.Exposure().State; !st.HoldsCapacity() {
			t.Fatalf("an unresolved intent holds risk capacity, got %s", st)
		}
	})
}

// --- uncertain acknowledgements ------------------------------------------

func TestAnUnknownEntryAckMakesTheSlotAmbiguousAndIsResolvedWithoutResending(t *testing.T) {
	h := newHarness(t)
	// The venue applied the order and lost the acknowledgement: the dangerous
	// case, because a naive retry would double the position.
	h.venue.EntryBehaviour = []SimBehaviour{{Outcome: SimUnknownAckApplied, Price: 100000}}
	in := h.intent("1")
	err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, in)
	if !errors.Is(err, ErrUnknownAck) {
		t.Fatalf("want ErrUnknownAck, got %v", err)
	}
	if st := h.eng.Exposure().State; st != SlotAmbiguous {
		t.Fatalf("slot %s, want AMBIGUOUS", st)
	}

	r, rerr := h.eng.ResolveUnknownEntry(context.Background(), in.ClientOrderID)
	if rerr != nil {
		t.Fatalf("ResolveUnknownEntry: %v", rerr)
	}
	if r.Position.BaseQty <= 0 {
		t.Fatal("the resolution must find the exposure the venue actually holds")
	}
	// Exactly one submission, ever. The stable client id is a lookup aid, not
	// an idempotency guarantee, so nothing is resent.
	if got := countCalls(h.venue.MutatingCalls(), "SubmitEntry"); got != 1 {
		t.Fatalf("an unknown acknowledgement must never cause a resend, submissions: %d", got)
	}
	if st := h.eng.Exposure().State; st != SlotFilled {
		t.Fatalf("after reconciliation the slot is FILLED, got %s", st)
	}
}

func TestAnUnknownAckForAnOrderThatWasNeverAppliedResolvesToNothing(t *testing.T) {
	h := newHarness(t)
	h.venue.EntryBehaviour = []SimBehaviour{{Outcome: SimUnknownAckLost}}
	in := h.intent("1")
	if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, in); !errors.Is(err, ErrUnknownAck) {
		t.Fatalf("want ErrUnknownAck, got %v", err)
	}
	r, err := h.eng.ResolveUnknownEntry(context.Background(), in.ClientOrderID)
	if err != nil {
		t.Fatalf("ResolveUnknownEntry: %v", err)
	}
	if r.Position.BaseQty != 0 || len(r.EntryOrders) != 0 {
		t.Fatalf("the venue holds nothing: %+v", r)
	}
	if st := h.eng.Exposure().State; st != SlotFree {
		t.Fatalf("a proven-absent send releases the slot, got %s", st)
	}
	if got := countCalls(h.venue.MutatingCalls(), "SubmitEntry"); got != 1 {
		t.Fatalf("still exactly one submission, got %d", got)
	}
}

func TestAProvenVenueRejectionReleasesTheSlot(t *testing.T) {
	h := newHarness(t)
	// A PROVEN rejection is a TYPED one: the venue answered with its own code.
	// An untyped transport error is NOT a rejection and must hold capacity,
	// which the adopted review property proves separately.
	h.venue.EntryBehaviour = []SimBehaviour{{Outcome: SimReject,
		Err: &VenueRejection{Code: -2019, Message: "margin is insufficient", Terminal: true}}}
	if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, h.intent("1")); err == nil {
		t.Fatal("a rejected entry must be reported")
	}
	if st := h.eng.Exposure().State; st != SlotFree {
		t.Fatalf("a proven rejection releases the slot, got %s", st)
	}
	// And the typed classification itself is explicit.
	if got := ClassifyVenueError(&VenueRejection{Code: -2019, Terminal: true}); got != VenueDefinitiveReject {
		t.Fatalf("a typed terminal rejection classifies as %s, want %s", got, VenueDefinitiveReject)
	}
	if got := ClassifyVenueError(errors.New("who knows")); got != VenueUnknown {
		t.Fatalf("an untyped error classifies as %s, want %s", got, VenueUnknown)
	}
}

// TestAnUnsignedAccountAgreementReleasesTheSlotWithADurableTerminalStatus is
// the DEMO2-4411-001 end-to-end control: code -4411 (the venue's own typed
// answer for a required, one-time account-level agreement that is not
// signed) must classify as a terminal rejection, release the slot with no
// retry, and leave a durable, sanitized, identity-bound outcome distinct
// from both a venue acceptance and an UNKNOWN acknowledgement -- the same
// recovery path TestAProvenVenueRejectionReleasesTheSlot proves for -2019.
func TestAnUnsignedAccountAgreementReleasesTheSlotWithADurableTerminalStatus(t *testing.T) {
	h := newHarness(t)
	h.venue.EntryBehaviour = []SimBehaviour{{Outcome: SimReject,
		Err: &VenueRejection{Code: -4411, Message: "account action required", Terminal: true}}}
	if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, h.intent("1")); err == nil {
		t.Fatal("an unsigned required agreement must be reported, not silently absorbed")
	}
	if st := h.eng.Exposure().State; st != SlotFree {
		t.Fatalf("a proven terminal rejection releases the slot, got %s", st)
	}
	if got := countCalls(h.venue.MutatingCalls(), "SubmitEntry"); got != 1 {
		t.Fatalf("a terminal rejection must never be retried, submissions: %d", got)
	}
	outcome := ClassifyVenueError(&VenueRejection{Code: -4411, Terminal: true})
	if outcome != VenueDefinitiveReject {
		t.Fatalf("code -4411 classifies as %s, want %s", outcome, VenueDefinitiveReject)
	}
	if got := terminalRejectionStatus(outcome, &VenueRejection{Code: -4411, Terminal: true}); got != "REJECTED_TERMINAL|-4411" {
		t.Fatalf("durable status = %q, want %q (sanitized, code-only, no free-form venue text)",
			got, "REJECTED_TERMINAL|-4411")
	}
}

// recordBeforeReleaseSpy wraps the harness's own MemoryStore to observe the
// slot's state AT THE MOMENT RecordAcknowledgement is called, and can
// optionally fail that write, for TestAnUnsignedAccountAgreement...Ordering
// below.
type recordBeforeReleaseSpy struct {
	*MemoryStore
	eng         *Engine
	failWith    error
	called      bool
	stateAtCall SlotState
}

func (r *recordBeforeReleaseSpy) RecordAcknowledgement(ctx context.Context, clientOrderID string, ack OrderAck, at time.Time) error {
	r.called = true
	r.stateAtCall = r.eng.Exposure().State
	if r.failWith != nil {
		return r.failWith
	}
	return r.MemoryStore.RecordAcknowledgement(ctx, clientOrderID, ack, at)
}

// TestAnUnsignedAccountAgreementRecordsBeforeReleasingAndStaysHeldOnWriteFailure
// is the DEMO2-4411-001 correction's companion control (mirrors the
// independent Reviewer's recording-before-release property, reused here
// under this agent's own authorship): the durable REJECTED_TERMINAL|-4411
// row must exist BEFORE the slot is released, and if that write itself
// fails, the slot stays AMBIGUOUS (held, not released) exactly like any
// other unrecorded terminal outcome -- never silently dropped just because
// the classification itself was confident.
func TestAnUnsignedAccountAgreementRecordsBeforeReleasingAndStaysHeldOnWriteFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "recorded then released"
		if fail {
			name = "recording failed, slot stays held"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			spy := &recordBeforeReleaseSpy{MemoryStore: h.store, eng: h.eng}
			if fail {
				spy.failWith = errors.New("synthetic persistence failure")
			}
			h.eng.recorder = spy
			h.venue.EntryBehaviour = []SimBehaviour{{Outcome: SimReject,
				Err: translateOrderError(&demo.VenueError{Status: 400, Code: -4411}, "entry")}}

			err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, h.intent("1"))
			if !spy.called {
				t.Fatal("the terminal outcome was never recorded")
			}
			if spy.stateAtCall == SlotFree {
				t.Fatal("the slot was released before its outcome was durable")
			}
			if fail {
				if h.eng.Exposure().State != SlotAmbiguous {
					t.Fatalf("a failed recording must hold the slot, got %s", h.eng.Exposure().State)
				}
				if !errors.Is(err, ErrUnknownAck) {
					t.Fatalf("a failed recording must be reported as unresolved, got %v", err)
				}
				return
			}
			if h.eng.Exposure().State != SlotFree {
				t.Fatalf("a durably recorded terminal rejection releases the slot, got %s", h.eng.Exposure().State)
			}
			if len(h.store.Acks) != 1 || h.store.Acks[0].Status != "REJECTED_TERMINAL|-4411" {
				t.Fatalf("the durable row is missing or wrong: %+v", h.store.Acks)
			}
			if countCalls(h.venue.MutatingCalls(), "SubmitEntry") != 1 {
				t.Fatal("a terminal rejection must never be resent")
			}
		})
	}
}

// TestAServerFaultCarryingTheSameCodeStaysUnknownNotTerminal is the
// DEMO2-4411-001 correction's negative control at the mvp translation layer:
// a 5xx carrying the identical numeric code -4411 must translate to
// VenueUnknown, never VenueDefinitiveReject -- the code alone never decides
// this without the evidenced HTTP 400.
func TestAServerFaultCarryingTheSameCodeStaysUnknownNotTerminal(t *testing.T) {
	err := translateOrderError(&demo.VenueError{Status: 503, Code: -4411}, "entry")
	if got := ClassifyVenueError(err); got != VenueUnknown {
		t.Fatalf("a 503 carrying code -4411 translated to %s, want %s: %v", got, VenueUnknown, err)
	}
}

func TestResolveRefusesWhenTheSlotIsNotAmbiguous(t *testing.T) {
	h := newHarness(t)
	if _, err := h.eng.ResolveUnknownEntry(context.Background(), "entry-1"); err == nil {
		t.Fatal("resolution only applies to an ambiguous slot")
	}
}

// --- one position maximum -------------------------------------------------

func TestTheSecondEntryIsRefusedWhileTheSlotHoldsCapacity(t *testing.T) {
	h := newHarness(t)
	if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, h.intent("1")); err != nil {
		t.Fatalf("first entry: %v", err)
	}
	err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, h.intent("2"))
	if !errors.Is(err, ErrSlotOccupied) {
		t.Fatalf("want ErrSlotOccupied, got %v", err)
	}
	if got := countCalls(h.venue.MutatingCalls(), "SubmitEntry"); got != 1 {
		t.Fatalf("no second submission may reach the venue, got %d", got)
	}
}

// --- protection for the actual filled quantity ----------------------------

func TestProtectionIsSizedForTheQuantityActuallyFilled(t *testing.T) {
	h := newHarness(t)
	h.venue.EntryBehaviour = []SimBehaviour{{Outcome: SimPartialFill, FillFraction: 0.5, Price: 100000}}
	in := h.intent("1")
	if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, in); err != nil {
		t.Fatalf("OpenEntry: %v", err)
	}
	if st := h.eng.Exposure().State; st != SlotPartiallyFilled {
		t.Fatalf("slot %s, want PARTIALLY_FILLED", st)
	}
	filled := h.eng.Exposure().FilledBaseQty
	if err := h.eng.EnsureProtection(context.Background(), in); err != nil {
		t.Fatalf("EnsureProtection: %v", err)
	}
	want := fmt.Sprintf("SubmitProtection:%s:%.8f", in.ClientOrderID, filled)
	if calls := h.venue.MutatingCalls(); calls[len(calls)-1] != want {
		t.Fatalf("protection must be sized to the filled quantity %q, calls: %v", want, calls)
	}
	if unp, _ := h.eng.Unprotected(); unp {
		t.Fatal("the filled quantity is now covered")
	}
}

// TestThePartialFillToStopRace is the race the review amendments name: more of
// the order fills AFTER protection was placed, so the existing stop no longer
// covers the position and must be re-sized.
func TestThePartialFillToStopRace(t *testing.T) {
	h := newHarness(t)
	h.venue.EntryBehaviour = []SimBehaviour{{Outcome: SimPartialFill, FillFraction: 0.5, Price: 100000}}
	in := h.intent("1")
	if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, in); err != nil {
		t.Fatalf("OpenEntry: %v", err)
	}
	firstFill := h.eng.Exposure().FilledBaseQty
	if err := h.eng.EnsureProtection(context.Background(), in); err != nil {
		t.Fatalf("EnsureProtection: %v", err)
	}

	// The rest of the order fills at the venue.
	if err := h.venue.FillMore(in.ClientOrderID, h.plan.BaseQty-firstFill, 100000); err != nil {
		t.Fatalf("FillMore: %v", err)
	}
	if _, err := h.eng.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	grown := h.eng.Exposure().FilledBaseQty
	if grown <= firstFill {
		t.Fatalf("the position must have grown: %v then %v", firstFill, grown)
	}
	unp, _ := h.eng.Unprotected()
	if !unp {
		t.Fatal("a stop sized for the earlier, smaller fill does NOT cover the grown position")
	}

	// Re-sizing covers it again.
	if err := h.eng.EnsureProtection(context.Background(), in); err != nil {
		t.Fatalf("EnsureProtection after growth: %v", err)
	}
	if unp, _ := h.eng.Unprotected(); unp {
		t.Fatalf("the re-sized protection must cover %v", grown)
	}
	if got := countCalls(h.venue.MutatingCalls(), "SubmitProtection"); got != 2 {
		t.Fatalf("protection must have been placed twice, got %d", got)
	}
}

func TestARejectedStopLeavesAnExplicitEmergencyUnprotectedState(t *testing.T) {
	h := newHarness(t)
	h.venue.ProtectionBehaviour = []SimBehaviour{{Outcome: SimReject,
		Err: &VenueRejection{Code: -2021, Message: "order would immediately trigger", Terminal: true}}}
	in := h.intent("1")
	if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, in); err != nil {
		t.Fatalf("OpenEntry: %v", err)
	}
	if err := h.eng.EnsureProtection(context.Background(), in); err == nil {
		t.Fatal("a rejected protective order must be reported")
	}
	unp, since := h.eng.Unprotected()
	if !unp {
		t.Fatal("the position must be explicitly EMERGENCY_UNPROTECTED")
	}
	if since < 0 {
		t.Fatalf("the unprotected duration must be measured, got %s", since)
	}
	if !strings.Contains(strings.Join(h.eng.Events, " "), "EMERGENCY_UNPROTECTED") {
		t.Fatalf("the state must be stated in the trace: %v", h.eng.Events)
	}
}

func TestALostStopAckIsReconciledNotResent(t *testing.T) {
	h := newHarness(t)
	h.venue.ProtectionBehaviour = []SimBehaviour{{Outcome: SimUnknownAckApplied}}
	in := h.intent("1")
	if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, in); err != nil {
		t.Fatalf("OpenEntry: %v", err)
	}
	if err := h.eng.EnsureProtection(context.Background(), in); !errors.Is(err, ErrUnknownAck) {
		t.Fatalf("want ErrUnknownAck, got %v", err)
	}
	if got := countCalls(h.venue.MutatingCalls(), "SubmitProtection"); got != 1 {
		t.Fatalf("an unknown protection acknowledgement must not be blindly resent, got %d", got)
	}
	// Reconciliation finds the stop that was in fact placed.
	r, err := h.eng.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(r.Protective) != 1 {
		t.Fatalf("the stop was applied and must be found: %+v", r)
	}
	if unp, _ := h.eng.Unprotected(); unp {
		t.Fatal("after reconciliation the position is covered")
	}
}

func TestACancelledStopIsDetectedByReconciliation(t *testing.T) {
	h := newHarness(t)
	in := h.intent("1")
	if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, in); err != nil {
		t.Fatalf("OpenEntry: %v", err)
	}
	if err := h.eng.EnsureProtection(context.Background(), in); err != nil {
		t.Fatalf("EnsureProtection: %v", err)
	}
	if unp, _ := h.eng.Unprotected(); unp {
		t.Fatal("the position starts protected")
	}
	// The venue cancels the stop behind the engine's back.
	h.venue.RemoveOrder(in.ClientOrderID + "-stop")
	if _, err := h.eng.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	unp, _ := h.eng.Unprotected()
	if !unp {
		t.Fatal("a cancelled stop must be detected and the position reported unprotected")
	}
}

// --- orphan orders --------------------------------------------------------

func TestOrphanOrdersAreReportedNeverIgnored(t *testing.T) {
	h := newHarness(t)
	// A reduce-only order with no position, and an entry order belonging to no
	// tracked intent.
	h.venue.SeedOrder(VenueOrder{ClientOrderID: "a-stale-stop", Type: "STOP_MARKET", Status: "NEW",
		OrigBaseQty: 0.01, ReduceOnly: true, Conditional: true})
	h.venue.SeedOrder(VenueOrder{ClientOrderID: "someone-elses-entry", Type: "LIMIT", Status: "NEW",
		Side: SideLong, OrigBaseQty: 0.02})

	r, err := h.eng.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(r.Orphans) != 2 {
		t.Fatalf("both orphans must be reported, got %+v", r.Orphans)
	}
	if !r.StandardSeen || !r.ConditionalSeen {
		t.Fatal("reconciliation must record that BOTH standard and conditional orders were examined")
	}
	if len(r.Notes) == 0 || !strings.Contains(r.Notes[0], "orphan") {
		t.Fatalf("the orphans must be noted: %v", r.Notes)
	}
}

func TestStartReconcilesStandardAndConditionalOrdersBeforeAdmittingEntries(t *testing.T) {
	h := newHarness(t)
	h.venue.SeedOrder(VenueOrder{ClientOrderID: "left-over-stop", Type: "STOP_MARKET", Status: "NEW",
		OrigBaseQty: 0.01, ReduceOnly: true, Conditional: true})
	r, err := h.eng.Start(context.Background(), "s1")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !r.StandardSeen || !r.ConditionalSeen {
		t.Fatal("/start must read both order kinds")
	}
	if len(r.Orphans) != 1 {
		t.Fatalf("the left-over conditional order must be surfaced at /start: %+v", r)
	}
	if h.eng.Health().ControlState != ControlStarted {
		t.Fatal("a successful /start admits entries")
	}
}

func TestAFailedReconciliationRefusesToStartAndStillManagesExposure(t *testing.T) {
	h := newHarness(t)
	h.venue.SeedPosition(SideLong, 0.01, 100000)
	h.venue.ReadFailures = []error{errors.New("the venue read failed")}
	_, err := h.eng.Start(context.Background(), "s1")
	if !errors.Is(err, ErrReconcileRequired) {
		t.Fatalf("want ErrReconcileRequired, got %v", err)
	}
	if h.eng.Health().ControlState != ControlStopped {
		t.Fatal("a failed reconciliation must not admit new entries")
	}
	// The read failure was one-shot; management continues afterwards.
	if _, err := h.eng.Reconcile(context.Background()); err != nil {
		t.Fatalf("exposure management must continue: %v", err)
	}
	if h.eng.Exposure().FilledBaseQty != 0.01 {
		t.Fatalf("the existing exposure must be picked up, got %v", h.eng.Exposure())
	}
}

// --- restart with exposure ------------------------------------------------

func TestARestartBeginsStoppedAndStillReconcilesAndManagesExistingExposure(t *testing.T) {
	cfg, _, _, _, pre, _ := readyState(t)
	venue := NewSimVenue()
	venue.SeedPosition(SideLong, 0.004, 99000)
	// A REAL pre-existing stop: on the closing side, with a trigger price below
	// a LONG entry. Those are not decorations — a stop missing either one does
	// not protect anything, and is refused.
	venue.SeedOrder(VenueOrder{ClientOrderID: "pre-existing-stop", Side: SideShort, Type: "STOP_MARKET",
		Status: "NEW", StopPrice: 98500, OrigBaseQty: 0.004, ReduceOnly: true, Conditional: true})
	store := NewMemoryStore()
	eng, err := NewEngine(cfg, venue, store, func() time.Time { return fixedNow })
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	eng.SetPrerequisites(pre)

	if eng.Health().ControlState != ControlStopped {
		t.Fatal("a restart must begin STOPPED: it never resumes trading on its own")
	}
	r, err := eng.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if eng.Exposure().State != SlotFilled || eng.Exposure().FilledBaseQty != 0.004 {
		t.Fatalf("the restart must adopt the exchange's exposure: %+v", eng.Exposure())
	}
	if unp, _ := eng.Unprotected(); unp {
		t.Fatalf("the pre-existing stop covers the position: %+v", r)
	}
	// STOPPED blocks new entries and still allows the exit.
	g := EvaluateGate(cfg, Snapshot{Readiness: Readiness{ReadyForNewEntry: true}}, eng.Exposure(),
		eng.Accounting(), eng.Prerequisites(), eng.Health(), fixedNow)
	if g.NewEntryAllowed {
		t.Fatal("a STOPPED restart admits no new entry")
	}
	if !g.ExposureManagementAllowed {
		t.Fatal("a STOPPED restart still manages exposure")
	}
	if err := eng.ExitPosition(context.Background(), "operator exit after restart", noSleep); err != nil {
		t.Fatalf("the exit must work while STOPPED: %v", err)
	}
	if eng.Exposure().State != SlotFree {
		t.Fatalf("after the exit the slot is free: %+v", eng.Exposure())
	}
}

// --- bounded emergency exit ----------------------------------------------

func TestTheEmergencyExitIsBoundedAndReportsExhaustion(t *testing.T) {
	h := newHarness(t)
	h.venue.SeedPosition(SideLong, 0.01, 100000)
	if _, err := h.eng.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	// The bound exists for a TYPED RETRYABLE condition — a rate limit, a
	// temporary unavailability — which is the only case where resending the
	// identical request can succeed.
	h.venue.CloseBehaviour = []SimBehaviour{{Outcome: SimReject,
		Err: &VenueRejection{Code: -1003, Message: "too many requests", Terminal: false}}}
	err := h.eng.Flatten(context.Background(), "test", noSleep)
	if !errors.Is(err, ErrFlattenExhausted) {
		t.Fatalf("want ErrFlattenExhausted, got %v", err)
	}
	attempts := countCalls(h.venue.MutatingCalls(), "ClosePosition")
	if attempts != *h.cfg.Risk.FlattenPolicy.MaxFlattenAttempts {
		t.Fatalf("the exit must be bounded by max_flatten_attempts (%d), made %d",
			*h.cfg.Risk.FlattenPolicy.MaxFlattenAttempts, attempts)
	}
	if h.venue.State() == "" || h.eng.Exposure().FilledBaseQty <= 0 {
		t.Fatal("the position is still open, and the report must say so")
	}
	if !strings.Contains(err.Error(), "EMERGENCY_UNPROTECTED") {
		t.Fatalf("the failure must be explicit: %v", err)
	}
	if !h.eng.Exposure().EmergencyUnresolved {
		t.Fatal("an exhausted exit must leave an explicit unresolved emergency, not a silent state")
	}
}

// A TERMINAL refusal is a different case from a retryable one: it is not
// resent at all, because the resend is guaranteed to fail and each attempt
// consumes the order budget.
func TestATerminalExitRefusalIsNotResentAtAll(t *testing.T) {
	h := newHarness(t)
	h.venue.SeedPosition(SideLong, 0.01, 100000)
	if _, err := h.eng.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	h.venue.CloseBehaviour = []SimBehaviour{{Outcome: SimReject,
		Err: &VenueRejection{Code: -4046, Message: "reduce only rejected", Terminal: true}}}
	err := h.eng.Flatten(context.Background(), "test", noSleep)
	if err == nil {
		t.Fatal("a refused exit must be reported")
	}
	if n := countCalls(h.venue.MutatingCalls(), "ClosePosition"); n != 1 {
		t.Fatalf("a terminal refusal must be sent exactly once, got %d", n)
	}
	exp := h.eng.Exposure()
	if !exp.EmergencyUnresolved || exp.EmergencyReason == "" {
		t.Fatalf("the state must be an explicit, reported emergency: %+v", exp)
	}
	// Every attempt is still counted, including the refused one.
	if h.eng.Accounting().ProtectiveOrdersSess < 1 {
		t.Fatal("a refused protective attempt is still an attempt and must be counted")
	}
}

func TestAPartialCloseIsRetriedUntilFlat(t *testing.T) {
	h := newHarness(t)
	h.venue.SeedPosition(SideLong, 0.01, 100000)
	if _, err := h.eng.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	h.venue.CloseBehaviour = []SimBehaviour{
		{Outcome: SimPartialFill, FillFraction: 0.5},
		{Outcome: SimFillFull},
	}
	if err := h.eng.Flatten(context.Background(), "test", noSleep); err != nil {
		t.Fatalf("Flatten: %v", err)
	}
	if h.eng.Exposure().FilledBaseQty != 0 {
		t.Fatalf("the position must end flat: %+v", h.eng.Exposure())
	}
	if n := countCalls(h.venue.MutatingCalls(), "ClosePosition"); n != 2 {
		t.Fatalf("two attempts were needed, made %d", n)
	}
}

func TestAnUnknownCloseAckIsReconciledBeforeAnyRetry(t *testing.T) {
	h := newHarness(t)
	h.venue.SeedPosition(SideLong, 0.01, 100000)
	if _, err := h.eng.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	// The close was applied and the acknowledgement was lost.
	h.venue.CloseBehaviour = []SimBehaviour{{Outcome: SimUnknownAckApplied}}
	if err := h.eng.Flatten(context.Background(), "test", noSleep); err != nil {
		t.Fatalf("an applied-but-unacknowledged close must resolve to flat: %v", err)
	}
	if n := countCalls(h.venue.MutatingCalls(), "ClosePosition"); n != 1 {
		t.Fatalf("the close must not be repeated once reconciliation proves it worked, made %d", n)
	}
	if h.eng.Exposure().State != SlotFree {
		t.Fatalf("the slot must be released: %+v", h.eng.Exposure())
	}
}

// --- audit completeness is separate from exchange state -------------------

func TestAFailedAuditNeverBlocksAProtectiveActionAndIsReportedHonestly(t *testing.T) {
	h := newHarness(t)
	h.store.FailAudit = errors.New("the audit table is unreachable")
	in := h.intent("1")
	if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, in); err != nil {
		t.Fatalf("OpenEntry: %v", err)
	}
	if err := h.eng.EnsureProtection(context.Background(), in); err != nil {
		t.Fatalf("protection must succeed even when its audit fails: %v", err)
	}
	// The exchange state is correct…
	if unp, _ := h.eng.Unprotected(); unp {
		t.Fatal("the position is protected at the venue")
	}
	if !strings.Contains(h.venue.State(), "reduceOnly=true") {
		t.Fatalf("the venue must hold the protective order: %s", h.venue.State())
	}
	// …and the incomplete audit is admitted rather than hidden.
	if len(h.eng.AuditIncomplete) == 0 {
		t.Fatal("an audit failure must be reported")
	}
	if err := h.eng.ExitPosition(context.Background(), "test", noSleep); err != nil {
		t.Fatalf("the exit must also continue despite audit failure: %v", err)
	}
	if h.eng.Exposure().FilledBaseQty != 0 {
		t.Fatal("the exit happened")
	}
	if len(h.eng.AuditIncomplete) < 2 {
		t.Fatalf("both audit failures must be reported, got %v", h.eng.AuditIncomplete)
	}
	// The audit record set and the exchange state are asserted separately, on
	// purpose: one being wrong must never be read as the other being wrong.
	if len(h.store.AuditKinds()) != 0 {
		t.Fatalf("no audit record landed: %v", h.store.AuditKinds())
	}
}

func TestADecidedExitAndAnEmergencyExitAreRecordedDistinctly(t *testing.T) {
	h := newHarness(t)
	h.venue.SeedPosition(SideLong, 0.01, 100000)
	if _, err := h.eng.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if err := h.eng.ExitPosition(context.Background(), "the model said CLOSE", noSleep); err != nil {
		t.Fatalf("ExitPosition: %v", err)
	}
	h.venue.SeedPosition(SideShort, 0.01, 100000)
	if _, err := h.eng.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if err := h.eng.Flatten(context.Background(), "unprotected beyond the bound", noSleep); err != nil {
		t.Fatalf("Flatten: %v", err)
	}
	kinds := strings.Join(h.store.AuditKinds(), ",")
	if !strings.Contains(kinds, "DECIDED_EXIT") || !strings.Contains(kinds, "EMERGENCY_EXIT") {
		t.Fatalf("the two exit kinds must be distinguishable in the record: %s", kinds)
	}
}

// --- session lifecycle ----------------------------------------------------

func TestASessionCannotCloseWhileExposureOrEntryOrdersRemain(t *testing.T) {
	h := newHarness(t)
	h.venue.SeedPosition(SideLong, 0.01, 100000)
	err := h.eng.CloseSession(context.Background(), false)
	if !errors.Is(err, ErrSessionNotFlat) {
		t.Fatalf("want ErrSessionNotFlat, got %v", err)
	}
	// An explicit handover is the other authorized way out, and it says so.
	if err := h.eng.CloseSession(context.Background(), true); err != nil {
		t.Fatalf("an explicit handover must be accepted: %v", err)
	}
	if !strings.Contains(strings.Join(h.eng.Events, " "), "EXPLICIT HANDOVER") {
		t.Fatalf("the handover must be recorded: %v", h.eng.Events)
	}
}

func TestASessionWithAResidualEntryOrderIsNotFlat(t *testing.T) {
	h := newHarness(t)
	h.venue.SeedOrder(VenueOrder{ClientOrderID: "resting-entry", Type: "LIMIT", Status: "NEW",
		Side: SideLong, OrigBaseQty: 0.001})
	if err := h.eng.CloseSession(context.Background(), false); !errors.Is(err, ErrSessionNotFlat) {
		t.Fatalf("a resting entry order is residual exposure risk, got %v", err)
	}
}

func TestACleanSessionClosesFlat(t *testing.T) {
	h := newHarness(t)
	if err := h.eng.CloseSession(context.Background(), false); err != nil {
		t.Fatalf("a flat session closes: %v", err)
	}
}

// --- the production venue refuses ----------------------------------------

func TestTheProductionVenueRefusesEveryOrderOperation(t *testing.T) {
	v := RefusingVenue{}
	ctx := context.Background()
	if _, err := v.SubmitEntry(ctx, Intent{}); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("entry: %v", err)
	}
	if _, err := v.SubmitProtection(ctx, Intent{}, 1); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("protection: %v", err)
	}
	if err := v.CancelOrder(ctx, "x"); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("cancel: %v", err)
	}
	if _, err := v.ClosePosition(ctx, SideLong, 1); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("close: %v", err)
	}
	if _, err := v.OpenOrders(ctx); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("orders: %v", err)
	}
	if _, err := v.Position(ctx); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("position: %v", err)
	}
}

func TestTheEngineRefusesToBeBuiltWithoutItsDependencies(t *testing.T) {
	cfg := freshConfig(t)
	if _, err := NewEngine(nil, NewSimVenue(), NewMemoryStore(), nil); err == nil {
		t.Fatal("an engine without a policy must be refused")
	}
	if _, err := NewEngine(cfg, nil, NewMemoryStore(), nil); err == nil {
		t.Fatal("an engine without a venue must be refused")
	}
	if _, err := NewEngine(cfg, NewSimVenue(), nil, nil); err == nil {
		t.Fatal("an engine without a recorder must be refused")
	}
}

func TestAGateRefusalStopsTheEntryBeforeAnythingIsRecordedOrSent(t *testing.T) {
	h := newHarness(t)
	refused := Gate{NewEntryAllowed: false, EntryBlockers: []string{"synthetic"},
		ExposureManagementAllowed: true}
	if err := h.eng.OpenEntry(context.Background(), h.plan, refused, h.intent("1")); err == nil {
		t.Fatal("a refused gate must stop the entry")
	}
	if len(h.store.Intents) != 0 {
		t.Fatal("nothing may be recorded")
	}
	if len(h.venue.MutatingCalls()) != 0 {
		t.Fatal("nothing may be sent")
	}
}
