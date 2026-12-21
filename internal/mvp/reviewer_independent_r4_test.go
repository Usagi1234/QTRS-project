// ADOPTED INDEPENDENT REVIEW PROPERTIES — QTRS-DEMO-MVP-001 / r4 → r5.
//
// PROVENANCE. Written by the independent Reviewer, not the Developer. Source:
//   /Users/usagi/OpenBot/Agents/agent-dc6fee8d-e0ed-4459-80de-615f3963ed1f/tmp/demo-mvp-r4-review/independent_r4_test.go
//   SHA-256 2bd12b5d81f6ef242ae3bf627809f0ba6c499e3dcb184040a994c94d35e7bcc8
// described in DEMO_MVP_001_R4_INDEPENDENT_REVIEW.md
//   SHA-256 596debabd6c2b947f076b7c84f26e33a250ec0cbe916f25cd0131e7b9297e560
// The properties in this file that FAILED against frozen r4 are recorded in
// that report. Bodies, inputs and assertions are byte-identical to the source
// after this comment. Do not weaken them.

package mvp

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// SIGTERM arrives with an HTTP handler still draining. The SERVICE context,
// rather than a later loop cancellation, is the new-entry admission boundary.
func TestIndependentR4ServiceSignalBlocksEntryDuringIngressGrace(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(entered); <-release; w.WriteHeader(200) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	permitCycle := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- RunService(ctx, ServiceOptions{Listener: ln, Handler: handler, ShutdownGrace: 500 * time.Millisecond, SafetyBound: time.Second,
			Loop: func(c context.Context) error {
				<-permitCycle
				return h.rt.Run(c, nil, time.Second)
			}})
	}()
	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		c := http.Client{Timeout: time.Second}
		r, e := c.Post("http://"+ln.Addr().String()+"/interactions", "application/json", strings.NewReader("{}"))
		if e == nil {
			io.Copy(io.Discard, r.Body)
			r.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("handler never active")
	}
	cancel()
	time.Sleep(20 * time.Millisecond)
	close(permitCycle)
	select {
	case e := <-done:
		if e != nil && !errors.Is(e, context.Canceled) {
			t.Log(e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("service bound exceeded")
	}
	calls := h.svc.Venue.Mutations()
	t.Logf("signal received before Runtime.Run cycle, handler draining, mutations=%v", calls)
	for _, c := range calls {
		if strings.HasPrefix(c, "SubmitEntry") {
			t.Fatal("new entry was submitted after the service shutdown signal while ingress drained")
		}
	}
}

func TestIndependentR4SequencedProtectionSurvivesRestartCleanup(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	h.stepUntil(3, "protected", filledAndProtected)
	id := h.entryID()
	if _, e := h.rt.Step(context.Background()); e != nil {
		t.Fatal(e)
	}
	h.venue(func(v *SyntheticVenue) { v.posUnits += v.posUnits / 2 })
	if _, e := h.rt.Step(context.Background()); e != nil {
		t.Fatal(e)
	}
	base := len(h.svc.Venue.Mutations())
	h2 := newSynthHarness(t, ScenarioNominal, h)
	if err := h2.rt.eng.ExitPosition(context.Background(), "independent post-restart exit", sleepCtx); err != nil {
		t.Fatal(err)
	}
	m := h2.svc.Venue.Mutations()[base:]
	for _, leg := range []string{"-stop", "-tp", "-s1", "-t1"} {
		if count(m, "CancelOrder "+id+leg) != 1 {
			t.Fatalf("leg %s not cleaned exactly once after restart: %v", leg, m)
		}
	}
	if countPrefix(m, "SubmitEntry ") != 0 || countPrefix(m, "SubmitProtection ") != 0 || len(h2.svc.Venue.OpenConditional()) != 0 {
		t.Fatalf("restart duplicated or left orders: %v", m)
	}
	h2.assertSigned()
	t.Logf("restart mutations=%v", m)
}

func TestIndependentR4SQLCancelLatchRestartAndRelease(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := r2VerifyBaseline(t, ctx, pool)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		s, e := NewRollbackFixtureStore(tx, "r4-independent")
		if e != nil {
			t.Fatal(e)
		}
		h := newHarness(t)
		h.eng.recorder = s
		o := VenueOrder{ClientOrderID: "qtrs-long-123", OrderID: 19, Side: SideLong, Type: "LIMIT", Status: "NEW", OrigBaseQty: .002}
		h.venue.SeedOrder(o)
		h.eng.latchCancelIfTerminal(ctx, o, &VenueRejection{Code: -1130, Terminal: true, Message: "terminal"})
		st, e := s.Recover(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if len(st.Latches) != 1 {
			t.Fatalf("cancel latch not recorded: %+v", st.Latches)
		}
		h2 := newHarness(t)
		h2.eng.recorder = s
		v := &r3CancelRejectVenue{SimVenue: h2.venue}
		h2.eng.venue = v
		h2.venue.SeedOrder(o)
		for _, l := range st.Latches {
			h2.eng.RestoreLatch(l.Op, l.Fingerprint, "restored", l.AtUTC)
		}
		for i := 0; i < 2; i++ {
			_ = h2.eng.cancelWorkingEntries(ctx)
		}
		if v.cancels != 0 {
			t.Fatalf("restored unchanged cancel latch resent %d times", v.cancels)
		}
		o.FilledBaseQty = .001
		h2.venue.SeedOrder(o)
		_ = h2.eng.cancelWorkingEntries(ctx)
		if v.cancels != 1 {
			t.Fatalf("changed order did not permit exactly one retry: %d", v.cancels)
		}
		h2.venue.mu.Lock()
		delete(h2.venue.orders, o.ClientOrderID)
		h2.venue.mu.Unlock()
		if _, e = h2.eng.Reconcile(ctx); e != nil {
			t.Fatal(e)
		}
		st, e = s.Recover(ctx)
		if e != nil || len(st.Latches) != 0 {
			t.Fatalf("cleared cancel latch restored: %+v %v", st.Latches, e)
		}
		t.Log("CANCEL latch recorded without parent intent; restored across new engine; unchanged order not resent; changed order retried once; disappearance persisted CLEARED (all rollback only)")
	})
	if after := r2VerifyBaseline(t, ctx, pool); after != before {
		t.Fatal("baseline changed")
	}
}
