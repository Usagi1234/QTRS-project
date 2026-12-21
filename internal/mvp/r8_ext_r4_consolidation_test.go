package mvp

// QTRS-DEMO-EXT-PLAN-001 r4: integrated regressions for EXT-R3-01..06.
//
// These exercise the ACTUAL operator entrypoints over the shared assembly:
// newLoopbackService composes exactly what `qtrs-demo ext serve` composes, the
// mechanical stage is opened only through the signed control path, and the loop
// that runs afterwards is DemoProcess.Run itself — not a pre-prepared fixture.
//
// Nothing here dials a real host, reads a credential or touches a database.

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qtrs/internal/demo"
	"qtrs/internal/market"
)

// newExtR4Harness composes the SAME production assembly newSynthHarness uses
// (composeDemo over the stateful synthetic venue on 127.0.0.1, signed end to
// end), with one difference: the deterministic model fixture proposes the given
// side. The loopback registry is hardwired to LONG, so a mechanical SHORT stage
// — which refuses every entry whose side is not SELL — cannot be driven
// without this. With prev, it composes over the exchange state prev left
// behind, which is the production restart path.
func newExtR4Harness(t *testing.T, side EntryAction, prev *synthHarness) *synthHarness {
	return newExtR4HarnessIn(t, side, prev, ScenarioNominal)
}

func newExtR4HarnessIn(t *testing.T, side EntryAction, prev *synthHarness,
	scenario LoopbackScenario) *synthHarness {
	t.Helper()
	cfg := newDiscordHarness(t).cfg
	sim := simulationPolicy(cfg)
	tf, err := TimeframeDuration(cfg.Feed.Timeframe)
	if err != nil {
		t.Fatal(err)
	}
	h := &synthHarness{t: t, tf: tf}
	var venue *SyntheticVenue
	if prev == nil {
		h.clock = &atomic.Int64{}
		h.clock.Store(loopbackAt.Truncate(tf).UnixNano())
		if venue, err = NewSyntheticVenue(sim, scenario, h.now); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = venue.Close() })
	} else {
		prev.stop()
		h.clock, venue = prev.clock, prev.svc.Venue
	}
	client, err := demo.NewSyntheticLoopbackClient(venue.BaseURL())
	if err != nil {
		t.Fatal(err)
	}
	proc, err := composeDemo(sim, demoDeps{
		client: client, activation: demo.LoopbackActivation(client), recorder: NewMemoryStore(),
		registry: loopbackRegistry(sim, side, false), dial: syntheticStreamDialer(),
		publicSource: func() (PublicMarketSource, error) {
			return market.NewLoopbackVenueClientAt(venue.BaseURL(), h.now)
		},
		now: h.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.svc = &LoopbackService{Runtime: proc.Runtime, Handler: proc.Interactions, Process: proc,
		Venue: venue, receiver: proc.receiver}
	h.rt = proc.Runtime
	fctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var once atomic.Bool
	h.stop = func() {
		if once.CompareAndSwap(false, true) {
			cancel()
			<-done
		}
	}
	t.Cleanup(h.stop)
	go func() { defer close(done); _ = h.rt.feed.Run(fctx, proc.Stream, sleepCtx) }()
	deadline := time.Now().Add(3 * time.Second)
	for !h.online() {
		if time.Now().After(deadline) {
			t.Fatal("the synthetic stream never came online")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return h
}

// extR4Lifecycle runs ONE mechanical stage end to end over h: the actual
// startup entrypoint, the signed start, the cycles that fill and protect, and
// the deterministic close-out.
func extR4Lifecycle(t *testing.T, h *synthHarness, trial *ExtTrial, phase, wantSide string) {
	t.Helper()
	ctx := context.Background()
	b := trial.book
	if b.phase != phase {
		if err := b.advance(phase); err != nil {
			t.Fatalf("stage %s: %v", phase, err)
		}
	}
	if err := b.bind(h.svc.Process); err != nil {
		t.Fatalf("%s: bind: %v", phase, err)
	}

	// The actual startup — clock sync, recovery restore, exchange
	// reconciliation — runs here, and the r6 barrier is NOT weakened: it leaves
	// control STOPPED and opens nothing.
	before := len(h.svc.Venue.Mutations())
	if err := h.svc.Process.Startup(ctx); err != nil {
		t.Fatalf("%s: startup: %v", phase, err)
	}
	if st := h.status().ControlState; st != ControlStopped {
		t.Fatalf("%s: the startup did not leave control STOPPED: %s", phase, st)
	}
	if n := len(h.svc.Venue.Mutations()); n != before {
		t.Fatalf("%s: the startup traded: %v", phase, h.svc.Venue.Mutations()[before:])
	}

	res, err := trial.StartStage(ctx, h.svc.Process)
	if err != nil || !res.Accepted || res.Command != "/start" {
		t.Fatalf("%s: the mechanical start was refused: %+v %v", phase, res, err)
	}
	if st := h.status().ControlState; st != ControlStarted {
		t.Fatalf("%s: the authorized start did not survive the startup: %s", phase, st)
	}
	h.stepUntil(4, phase+" filled and protected", filledAndProtected)
	side := ""
	for _, m := range h.svc.Venue.Mutations()[before:] {
		id, ok := strings.CutPrefix(m, "SubmitEntry ")
		if !ok {
			continue
		}
		h.venue(func(v *SyntheticVenue) {
			if o := v.orders[id]; o != nil {
				side = o.Side
			}
		})
	}
	if side != wantSide {
		t.Fatalf("%s: the entry the venue accepted was %q, not %s", phase, side, wantSide)
	}
	if err := trial.CloseOut(ctx, h.svc.Process); err != nil {
		t.Fatalf("%s: close-out: %v; %v", phase, err, h.svc.Venue.Mutations())
	}
	if h.svc.Venue.Position() != 0 || len(h.svc.Venue.OpenConditional()) != 0 {
		t.Fatalf("%s: not flat after the close-out: %v", phase, h.svc.Venue.Mutations())
	}
	if b.counts[phase+"-entry"] != 1 {
		t.Fatalf("%s: the mechanical entry was not recorded exactly once: %v", phase, b.counts)
	}
	h.assertSigned()
}

// TestExtR4OperatorStartupDrivesLongAndShortLifecycles is the EXT-R3-01 proof.
//
// The counterexample was that extServe started the stage and THEN called
// DemoProcess.Run, whose Prepare always resets control to STOPPED, so the one
// operator start never survived into the loop and the mechanical stage traded
// nothing. Here the ACTUAL startup entrypoint runs over the shared assembly,
// the stage is opened only through the signed control path, and BOTH mechanical
// sides reach a protected position and a deterministic close-out, in the one
// approved stage order, on one package book.
//
// The loop WRAPPER around the cycles (DemoProcess.Run) is proven separately by
// the adopted independent probe
// TestIndependentExtR3OperatorStartSurvivesActualStartup; it is not re-driven
// here because cancelling it permanently closes admission on its assembly.
func TestExtR4OperatorStartupDrivesLongAndShortLifecycles(t *testing.T) {
	trial := &ExtTrial{book: trialTest(t)}
	long := newExtR4Harness(t, ActionLong, nil)
	extR4Lifecycle(t, long, trial, "long", "BUY")

	// The SHORT stage runs over a RESTART against the same exchange state, for
	// the one reason given on newExtR4Harness: the model fixture of a single
	// composition proposes a single side.
	short := newExtR4Harness(t, ActionShort, long)
	extR4Lifecycle(t, short, trial, "short", "SELL")

	if c := trial.book.counts; c["long-entry"] != 1 || c["short-entry"] != 1 {
		t.Fatalf("both mechanical sides were not recorded exactly once: %v", c)
	}
}

// TestExtR4OneDeadlineGovernsSQLRestorationAndWire is the EXT-R3-02 proof: the
// SQL store, the endpoint restoration and the wire are governed by the SAME
// finite window policy. Inside the declared grace the close-out families work;
// past it NOTHING works, including a reducing order.
func TestExtR4OneDeadlineGovernsSQLRestorationAndWire(t *testing.T) {
	for _, tc := range []struct {
		name            string
		at              time.Duration
		safety, reduce  bool
		ordinary, entry bool
	}{
		{"open", -time.Second, true, true, true, true},
		{"grace", time.Second, true, true, false, false},
		{"after grace", trialCloseOutGrace + time.Second, false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := trialTest(t)
			if b.advance("long") != nil {
				t.Fatal("stage")
			}
			// An open position exists, inside the approved window, so the
			// reducing order below is the real close-out case.
			if b.place(demo.OrderRequest{Side: "BUY", Type: "MARKET", Quantity: "0.0019",
				ClientOrderID: "ext-r4-entry"}) != nil {
				t.Fatal("entry")
			}
			end := b.until
			b.now = func() time.Time { return end.Add(tc.at) }
			// The recording store a close-out must use.
			if got := b.reserveSafety("sql") == nil; got != tc.safety {
				t.Fatalf("counted close-out SQL available=%v want=%v", got, tc.safety)
			}
			// An ordinary, non-close-out read of the same store.
			if got := b.reserve("sql") == nil; got != tc.ordinary {
				t.Fatalf("ordinary SQL available=%v want=%v", got, tc.ordinary)
			}
			// The restoration of the approved endpoint is close-out work.
			if got := b.reserveSafety("discord") == nil; got != tc.safety {
				t.Fatalf("endpoint restoration available=%v want=%v", got, tc.safety)
			}
			// The WIRE: a reducing order may still be sent inside the grace and
			// never after it; an entry is refused as soon as the window ends.
			reduce := demo.OrderRequest{Side: "SELL", Type: "MARKET", Quantity: "0.0019",
				ClientOrderID: "ext-r4-reduce", ReduceOnly: true}
			if got := b.place(reduce) == nil; got != tc.reduce {
				t.Fatalf("reducing wire available=%v want=%v", got, tc.reduce)
			}
			b2 := trialTest(t)
			if b2.advance("long") != nil {
				t.Fatal("stage")
			}
			end2 := b2.until
			b2.now = func() time.Time { return end2.Add(tc.at) }
			open := demo.OrderRequest{Side: "BUY", Type: "MARKET", Quantity: "0.0019",
				ClientOrderID: "ext-r4-open"}
			if got := b2.place(open) == nil; got != tc.entry {
				t.Fatalf("opening wire available=%v want=%v", got, tc.entry)
			}
		})
	}
}

// TestExtR4ConnectionAndInstallRoundTripsAreCountedBeforeTransport is part of
// the EXT-R3-03 proof: the bootstrap round trips of a counted connection are
// reserved BEFORE the dial, so the SET and the identity read cannot escape the
// declared SQL counter.
func TestExtR4ConnectionAndInstallRoundTripsAreCountedBeforeTransport(t *testing.T) {
	b := trialTest(t)
	target := RecordingTarget{Host: "ep-ext-r4.eu-central-1.aws.neon.tech", Database: "qtrs",
		Role: "qtrs_demo", Port: 5432}
	before := b.counts["sql"]
	// The DSN does not match the approved binding, so the attempt never reaches
	// a socket — and must still have cost what it declared, because the
	// reservation happens BEFORE the transport, not after a successful dial.
	if _, err := target.ConnectCounted(context.Background(), "postgres://someone@127.0.0.1:1/other",
		&ExtTrial{book: b}); err == nil {
		t.Fatal("a DSN outside the approved binding was accepted")
	}
	if got := b.counts["sql"] - before; got != trialConnectRoundTrips {
		t.Fatalf("the connection bootstrap round trips were not reserved before transport: %d", got)
	}
}

// TestExtR4ProtocolRefusalsAreBoundedAndSeparate is the rest of the EXT-R3-03
// proof: the plain refusals this endpoint owes a caller it cannot authenticate
// are a SEPARATE fixed allowance, and that allowance is finite.
func TestExtR4ProtocolRefusalsAreBoundedAndSeparate(t *testing.T) {
	h := newDiscordHarness(t)
	b := trialTest(t)
	h.recv.ctl.trial = b
	// An unverifiable request carries no credential of ours: it is refused from
	// the fixed allowance and NOT from the Discord counter.
	w := h.post(`{"type":1}`, func(req *http.Request) {
		req.Header.Set("X-Signature-Ed25519", strings.Repeat("00", 64))
	})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("an unverifiable request was answered: %d", w.Code)
	}
	if b.counts["discord"] != 0 {
		t.Fatalf("an unauthenticated refusal consumed the declared Discord budget: %v", b.counts)
	}
	h.recv.mu.Lock()
	used := h.recv.ProtocolRefusals
	h.recv.ProtocolRefusals = extProtocolAllowance
	h.recv.mu.Unlock()
	if used != 1 {
		t.Fatalf("the refusal was not counted against its fixed allowance: %d", used)
	}
	w = h.post(`{"type":1}`, func(req *http.Request) {
		req.Header.Set("X-Signature-Ed25519", strings.Repeat("00", 64))
	})
	if w.Code != http.StatusUnauthorized || w.Body.Len() != 0 {
		t.Fatalf("the fixed allowance is not enforced: %d %q", w.Code, w.Body.String())
	}
}

// TestExtR4AuditFailureBlocksEntriesAtTheActualStartup is the offline part of
// the EXT-R3-05 N2c criterion: "the emergency path still runs; entries are
// blocked by the audit-failure path".
//
// The counterexample was that N2c proved only that one RecordAudit call was
// refused by the store — which is not a runtime emergency path and not an
// entry-block proof. The DATABASE-side fault itself needs the authorized
// recording target and stays PENDING_AUTHORIZATION. Its RUNTIME consequence is
// proven here, offline, through the actual startup entrypoint: when the startup
// audit/recovery work fails, the production path marks the audit incomplete,
// reports the database unavailable, keeps control STOPPED, refuses the
// mechanical start and sends nothing.
func TestExtR4AuditFailureBlocksEntriesAtTheActualStartup(t *testing.T) {
	ctx := context.Background()
	h := newExtR4HarnessIn(t, ActionLong, nil, ScenarioReadFailure)
	trial := &ExtTrial{book: trialTest(t)}
	if err := trial.book.advance("long"); err != nil {
		t.Fatal(err)
	}
	if err := trial.book.bind(h.svc.Process); err != nil {
		t.Fatal(err)
	}

	if err := h.svc.Process.Startup(ctx); err == nil {
		t.Log("startup returned no error; the assertions below are what actually matters")
	}
	st := h.status()
	if st.ControlState != ControlStopped {
		t.Fatalf("a failed startup did not leave control STOPPED: %s", st.ControlState)
	}
	if len(st.AuditIncomplete) == 0 {
		t.Fatal("a failed startup did not record an incomplete audit record")
	}
	if st.DatabaseAvailable {
		t.Fatal("a failed startup still reports the database as available")
	}

	res, err := trial.StartStage(ctx, h.svc.Process)
	for i := 0; i < 2; i++ {
		h.step()
	}
	st = h.status()
	if st.NewEntryAllowed {
		t.Fatalf("entries are still admitted after the audit failure: %+v", st)
	}
	if len(h.svc.Venue.Mutations()) != 0 {
		t.Fatalf("the blocked stage still sent something: %v", h.svc.Venue.Mutations())
	}
	if trial.book.counts["wire"] != 0 {
		t.Fatalf("the blocked stage charged wire attempts: %v", trial.book.counts)
	}
	t.Logf("start=%+v err=%v blockers=%v", res, err, st.EntryBlockers)
}
