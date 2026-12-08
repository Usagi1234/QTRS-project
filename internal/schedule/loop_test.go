package schedule

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"qtrs/internal/delivery"
)

func run(t *testing.T, loop *Loop, waiter *fakeWaiter) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiter.cancel = cancel
	start := time.Now()
	err := loop.Run(ctx)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("loop consumed real time: %s", elapsed)
	}
	return err
}

// Test 1 — Start collects immediately: occurrence 0 equals the anchor and is sent once.
func TestImmediateFirstOccurrence(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)
	waiter := &fakeWaiter{clock: clock, maxSteps: 1}
	port := &fakePort{}
	sender := &fakeSender{responses: []Response{{Status: 202, Body: `{"status":"accepted"}`}}}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor})

	if err := run(t, loop, waiter); err != nil {
		t.Fatalf("Run=%v", err)
	}
	if len(port.claims) != 1 || !port.claims[0].Equal(anchor) {
		t.Fatalf("claims=%v want one at anchor", port.claims)
	}
	if len(sender.requests) != 1 {
		t.Fatalf("sends=%d want 1", len(sender.requests))
	}
	if countClass(out, ClassAccepted) != 1 {
		t.Fatalf("accepted events=%d\n%s", countClass(out, ClassAccepted), out.String())
	}
	if !strings.Contains(findClass(out, ClassAccepted), "not completion") {
		t.Fatalf("acceptance must not be reported as completion: %s", findClass(out, ClassAccepted))
	}
}

// Test 2 — the 4 h grid: occurrences land exactly on anchor + n*4h, one send each.
func TestFourHourGrid(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)
	waiter := &fakeWaiter{clock: clock, stopAt: anchor.Add(9 * time.Hour), maxSteps: 2000}
	// The graph stages each collection, so every occurrence settles before the finish
	// window and the post-acceptance watchdog returns at once.
	port := &fakePort{postClaimState: delivery.SlotStaged}
	sender := &fakeSender{responses: []Response{{Status: 202}}}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor})

	if err := run(t, loop, waiter); err != nil {
		t.Fatalf("Run=%v", err)
	}
	want := []time.Time{anchor, anchor.Add(4 * time.Hour), anchor.Add(8 * time.Hour)}
	if len(port.claims) != len(want) {
		t.Fatalf("claims=%v want %v", port.claims, want)
	}
	for i, w := range want {
		if !port.claims[i].Equal(w) {
			t.Fatalf("claim[%d]=%s want %s", i, port.claims[i], w)
		}
	}
	if len(sender.requests) != 3 {
		t.Fatalf("sends=%d want 3", len(sender.requests))
	}
	// Test 13 — every wait is bounded and test-controlled.
	if waiter.overLimit != 0 {
		t.Fatalf("%d waits exceeded MaxWaitStep", waiter.overLimit)
	}
	if waiter.steps < 100 {
		t.Fatalf("expected many bounded steps, got %d", waiter.steps)
	}
}

// Test 3 — later than the lateness ceiling: the authority refuses, exactly one gap event
// is recorded and NOTHING is sent.
func TestLateOccurrenceRefusedOneGapNoSend(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor.Add(20 * time.Minute))
	waiter := &fakeWaiter{clock: clock, maxSteps: 1}
	port := &fakePort{claimErr: map[string]error{
		key(anchor): fmt.Errorf("occurrence refused: lateness_exceeded"),
	}}
	sender := &fakeSender{}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor})

	if err := run(t, loop, waiter); err != nil {
		t.Fatalf("Run=%v", err)
	}
	if len(sender.requests) != 0 {
		t.Fatalf("a refused occurrence must send nothing, sent %d", len(sender.requests))
	}
	if n := countClass(out, ClassGap); n != 1 {
		t.Fatalf("gap events=%d want exactly 1\n%s", n, out.String())
	}
	if port.countClaims(anchor) != 1 {
		t.Fatalf("occurrence attempted %d times", port.countClaims(anchor))
	}
}

// Test 5a — Stop before any work: no claim, no send.
func TestStopBeforeClaimBlocksNewWork(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)
	waiter := &fakeWaiter{clock: clock}
	port := &fakePort{}
	sender := &fakeSender{}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := loop.Run(ctx); err != nil {
		t.Fatalf("Run=%v", err)
	}
	if len(port.claims) != 0 || len(sender.requests) != 0 {
		t.Fatalf("stop must block new work: claims=%d sends=%d", len(port.claims), len(sender.requests))
	}
	if countClass(out, ClassStopped) != 1 {
		t.Fatalf("missing stop event\n%s", out.String())
	}
}

// Test 5b — Stop with an UNCONSUMED claim prints the complete pre-filled recovery line
// and never runs it; Stop with a CONSUMED claim does not, because that work finishes.
func TestStopUnconsumedVersusConsumedClaim(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)

	// unconsumed: slot still `claimed`
	clock := newFakeClock(anchor)
	waiter := &fakeWaiter{clock: clock, maxSteps: 1}
	port := &fakePort{}
	sender := &fakeSender{responses: []Response{{Status: 202}}}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor})
	if err := run(t, loop, waiter); err != nil {
		t.Fatalf("Run=%v", err)
	}
	hint := findClass(out, ClassUnconsumedClaim)
	if hint == "" {
		t.Fatalf("expected an unconsumed-claim warning\n%s", out.String())
	}
	for _, want := range []string{"slot mark-failed", "--owner inv-owner", "--fence 1", "never runs this command"} {
		if !strings.Contains(hint, want) {
			t.Fatalf("recovery hint missing %q: %s", want, hint)
		}
	}

	// consumed: the verifier moved the slot to `collecting`
	clock2 := newFakeClock(anchor)
	waiter2 := &fakeWaiter{clock: clock2, maxSteps: 1}
	port2 := &fakePort{}
	sender2 := &fakeSender{responses: []Response{{Status: 202}}}
	out2 := &strings.Builder{}
	loop2 := testLoop(clock2, waiter2, port2, sender2, out2, Options{Anchor: anchor})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiter2.cancel = cancel
	// consume as soon as the claim exists by rewriting the scripted detail
	port2.details = map[string]*SlotDetail{}
	go func() {}()
	if err := loop2.Run(ctx); err != nil {
		t.Fatalf("Run=%v", err)
	}
	port2.details[key(anchor)] = &SlotDetail{State: delivery.SlotCollecting, LeaseOwner: "inv-owner", FenceToken: 1}
	out2.Reset()
	loop2.reportStop()
	if findClass(out2, ClassUnconsumedClaim) != "" {
		t.Fatalf("consumed work must not be reported as unconsumed\n%s", out2.String())
	}
}

// Test 6 + 14 — sleep/wake: only the CURRENT occurrence is evaluated, older ones are
// never attempted, and the anchor is unchanged by the clock jump.
func TestSleepWakeCurrentOccurrenceOnlyNoCatchUp(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)
	// jump 9h on the first wait: skips the +4h occurrence entirely and lands 1h late
	// inside the +8h occurrence.
	waiter := &fakeWaiter{clock: clock, jumpAt: 1, jumpBy: 9 * time.Hour, maxSteps: 3}
	port := &fakePort{
		postClaimState: delivery.SlotStaged,
		claimErr: map[string]error{
			key(anchor.Add(8 * time.Hour)): fmt.Errorf("occurrence refused: lateness_exceeded"),
		},
	}
	sender := &fakeSender{responses: []Response{{Status: 202}}}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor})

	if err := run(t, loop, waiter); err != nil {
		t.Fatalf("Run=%v", err)
	}
	if port.countClaims(anchor.Add(4*time.Hour)) != 0 {
		t.Fatalf("no catch-up allowed: the skipped +4h occurrence was attempted")
	}
	if port.countClaims(anchor.Add(8*time.Hour)) != 1 {
		t.Fatalf("current occurrence attempts=%d want 1: %v", port.countClaims(anchor.Add(8*time.Hour)), port.claims)
	}
	if countClass(out, ClassGap) != 1 {
		t.Fatalf("expected one gap for the late current occurrence\n%s", out.String())
	}
	if len(sender.requests) != 1 {
		t.Fatalf("only the on-time occurrence may send, sends=%d", len(sender.requests))
	}
	for _, c := range port.claims {
		if c.Sub(anchor)%(4*time.Hour) != 0 {
			t.Fatalf("occurrence %s is off the anchor grid", c)
		}
	}
}

// Test 7 + 8 — no occurrence is attempted twice, and retries reuse the stable delivery id.
func TestOverlapRefusedAndStableDeliveryIDAcrossRetries(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)
	waiter := &fakeWaiter{clock: clock, maxSteps: 4}
	port := &fakePort{}
	sender := &fakeSender{responses: []Response{{Status: 503}, {Status: 503}, {Status: 202}}}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor, MaxAttempts: 3})

	if err := run(t, loop, waiter); err != nil {
		t.Fatalf("Run=%v", err)
	}
	if port.countClaims(anchor) != 1 {
		t.Fatalf("one claim per occurrence required, got %d", port.countClaims(anchor))
	}
	if len(sender.requests) != 3 {
		t.Fatalf("attempts=%d want 3", len(sender.requests))
	}
	first := sender.requests[0]
	for i, r := range sender.requests {
		if r.DeliveryID != first.DeliveryID {
			t.Fatalf("attempt %d delivery id %s != %s", i, r.DeliveryID, first.DeliveryID)
		}
		if i > 0 && r.Signature == first.Signature && r.TimestampU != first.TimestampU {
			t.Fatalf("a re-signed attempt must produce a fresh signature")
		}
	}
	if countClass(out, ClassRetry) != 2 || countClass(out, ClassAccepted) != 1 {
		t.Fatalf("retry/accept accounting wrong\n%s", out.String())
	}
}

// Test 9 — a missing or too-short secret fails closed: nothing is sent, and the stuck
// claim is surfaced with its recovery line.
func TestShortSecretFailsClosedWithoutSending(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)
	waiter := &fakeWaiter{clock: clock, maxSteps: 2}
	port := &fakePort{}
	sender := &fakeSender{}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor, Secret: []byte("tooshort")})

	err := run(t, loop, waiter)
	if !errors.Is(err, ErrHalt) {
		t.Fatalf("Run=%v want ErrHalt", err)
	}
	if len(sender.requests) != 0 {
		t.Fatalf("fail-closed must send nothing, sent %d", len(sender.requests))
	}
	line := findClass(out, ClassFailClosed)
	if !strings.Contains(line, "slot mark-failed") {
		t.Fatalf("fail-closed event must carry the recovery line: %s", line)
	}
}

// Test 10 — an ignored/busy 202 is NOT collected, is not retried and invents no gap.
func TestIgnoredBusyIsNotSuccessAndNotRetried(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)
	waiter := &fakeWaiter{clock: clock, maxSteps: 1}
	port := &fakePort{}
	sender := &fakeSender{responses: []Response{{Status: 202, Body: `{"status":"ignored","reason":"busy"}`}}}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor})

	if err := run(t, loop, waiter); err != nil {
		t.Fatalf("Run=%v", err)
	}
	if len(sender.requests) != 1 {
		t.Fatalf("busy must not be retried, attempts=%d", len(sender.requests))
	}
	if countClass(out, ClassIgnored) != 1 || countClass(out, ClassAccepted) != 0 {
		t.Fatalf("busy must be ignored, never accepted\n%s", out.String())
	}
	if countClass(out, ClassGap) != 0 {
		t.Fatalf("no gap may be invented for a busy response\n%s", out.String())
	}
}

// Test 11 + 18 — an indeterminate outcome records ambiguity, never success, never a
// blind retry, and offers the recovery line.
func TestIndeterminateOutcomeIsAmbiguousNoRetry(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)
	waiter := &fakeWaiter{clock: clock, maxSteps: 2}
	port := &fakePort{}
	sender := &fakeSender{errs: []error{errors.New("read tcp 127.0.0.1:1->relay: connection reset")}}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor, MaxAttempts: 3})

	if err := run(t, loop, waiter); err != nil {
		t.Fatalf("Run=%v", err)
	}
	if len(sender.requests) != 1 {
		t.Fatalf("indeterminate must not be retried while consumer single-use is off, attempts=%d", len(sender.requests))
	}
	line := findClass(out, ClassAmbiguous)
	if line == "" {
		t.Fatalf("expected ambiguous_delivery\n%s", out.String())
	}
	for _, want := range []string{"outcome unknown", "No retry", "slot mark-failed"} {
		if !strings.Contains(line, want) {
			t.Fatalf("ambiguous event missing %q: %s", want, line)
		}
	}
	if countClass(out, ClassAccepted) != 0 {
		t.Fatalf("ambiguity must never be reported as success")
	}
}

// Test 11b — when the ledger has advanced past `claimed`, a delivery clearly landed and
// no retry happens even with consumer single-use enabled.
func TestIndeterminateWithLedgerProgressDoesNotRetry(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)
	waiter := &fakeWaiter{clock: clock, maxSteps: 2}
	port := &fakePort{}
	sender := &fakeSender{errs: []error{errors.New("timeout awaiting response")}}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor, ConsumerSingleUse: true, MaxAttempts: 3})
	// Model a verifier that consumed the handoff before the response was lost.
	port.postClaimState = delivery.SlotCollecting

	if err := run(t, loop, waiter); err != nil {
		t.Fatalf("Run=%v", err)
	}
	if len(sender.requests) != 1 {
		t.Fatalf("ledger progress must stop retries, attempts=%d", len(sender.requests))
	}
	if countClass(out, ClassLandedNoResponse) != 1 {
		t.Fatalf("expected landed-without-response\n%s", out.String())
	}
}

// Test 15 — cross_boundary_active is a distinct loud halt that names the blocker and
// prints the complete recovery command without running it.
func TestCrossBoundaryActiveHaltsLoudlyWithRecoveryCommand(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	blocking := anchor.Add(-4 * time.Hour)
	clock := newFakeClock(anchor)
	waiter := &fakeWaiter{clock: clock, maxSteps: 2}
	port := &fakePort{
		claimErr: map[string]error{key(anchor): fmt.Errorf("%w: cross_boundary_active workflow=wf-test asset=BTCUSDT other_boundary=%s owner=inv-blocker",
			delivery.ErrSlotConflict, blocking.Format(time.RFC3339))},
		details: map[string]*SlotDetail{
			key(blocking): {State: delivery.SlotClaimed, ReportID: "rep-blocking", LeaseOwner: "inv-blocker", FenceToken: 9},
		},
	}
	sender := &fakeSender{}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor})

	err := run(t, loop, waiter)
	if !errors.Is(err, ErrHalt) {
		t.Fatalf("Run=%v want ErrHalt (non-zero exit)", err)
	}
	if len(sender.requests) != 0 {
		t.Fatalf("a halt must send nothing")
	}
	line := findClass(out, ClassCrossBoundaryHalt)
	if line == "" {
		t.Fatalf("expected the halt class\n%s", out.String())
	}
	for _, want := range []string{
		"blocking_boundary=" + blocking.Format(time.RFC3339),
		"inv-blocker", "--fence 9", "slot mark-failed", "never runs the recovery command",
		"every later occurrence",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("halt event missing %q: %s", want, line)
		}
	}
	if countClass(out, ClassGap) != 0 {
		t.Fatalf("a halt must not be folded into a gap")
	}
}

// Test 4 (unit level) — a lifecycle deny halts before any network call. The durable
// disarm itself is proven against the real session store in integration_test.go.
func TestLifecycleDenyHaltsWithoutSending(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)
	waiter := &fakeWaiter{clock: clock, maxSteps: 2}
	port := &fakePort{claimErr: map[string]error{
		key(anchor): fmt.Errorf("%w: live token mismatch", delivery.ErrSessionLifecycle),
	}}
	sender := &fakeSender{}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor})

	err := run(t, loop, waiter)
	if !errors.Is(err, ErrHalt) {
		t.Fatalf("Run=%v want ErrHalt", err)
	}
	if len(sender.requests) != 0 {
		t.Fatalf("a lifecycle deny must never reach the network")
	}
	if countClass(out, ClassLifecycleDeny) != 1 {
		t.Fatalf("expected a lifecycle deny event\n%s", out.String())
	}
}

// Test 20 (cancellation) — a Waiter that reports cancellation ends the loop cleanly.
func TestWaiterCancellationEndsRun(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor.Add(-time.Hour)) // before the anchor: not due yet
	waiter := &fakeWaiter{clock: clock, maxSteps: 1}
	port := &fakePort{}
	sender := &fakeSender{}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor})

	if err := run(t, loop, waiter); err != nil {
		t.Fatalf("Run=%v", err)
	}
	if len(port.claims) != 0 {
		t.Fatalf("nothing is due before the anchor, claims=%v", port.claims)
	}
	if !waiter.cancelled || countClass(out, ClassStopped) != 1 {
		t.Fatalf("expected a clean stop\n%s", out.String())
	}
}

// Guard — compiled ceilings are refused, not silently accepted.
func TestCompiledCeilingsRefused(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)
	waiter := &fakeWaiter{clock: clock, maxSteps: 1}
	out := &strings.Builder{}

	loop := testLoop(clock, waiter, &fakePort{}, &fakeSender{}, out, Options{Anchor: anchor, Interval: time.Second})
	if err := loop.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "below compiled minimum") {
		t.Fatalf("sub-minimum interval must be refused, got %v", err)
	}
	loop = testLoop(clock, waiter, &fakePort{}, &fakeSender{}, out, Options{Anchor: anchor, Lateness: time.Hour})
	if err := loop.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "compiled ceiling") {
		t.Fatalf("lateness above the ceiling must be refused, got %v", err)
	}
}

// HARDEN item 2 — a collection that reaches a terminal ledger state before the finish
// window is settled, NOT ambiguous, and no halt occurs.
func TestWatchdogTerminalBeforeFinishWindowIsNotAmbiguous(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)
	waiter := &fakeWaiter{clock: clock, maxSteps: 200}
	port := &fakePort{terminalAfterReads: 3, terminalState: delivery.SlotStaged}
	sender := &fakeSender{responses: []Response{{Status: 202}}}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor})

	if err := run(t, loop, waiter); err != nil {
		t.Fatalf("Run=%v want a clean stop", err)
	}
	if countClass(out, ClassCollectionDone) != 1 {
		t.Fatalf("expected one terminal event\n%s", out.String())
	}
	if countClass(out, ClassAmbiguousTimeout) != 0 {
		t.Fatalf("a settled collection must never be reported as an ambiguous timeout\n%s", out.String())
	}
	if !strings.Contains(findClass(out, ClassCollectionDone), "NOT ambiguous") {
		t.Fatalf("terminal event wording: %s", findClass(out, ClassCollectionDone))
	}
	if len(sender.requests) != 1 {
		t.Fatalf("the watchdog must never re-send, attempts=%d", len(sender.requests))
	}
	// The watchdog polled before any long wait: the clock is still far from the next grid point.
	if !clock.Now().Before(anchor.Add(4 * time.Hour)) {
		t.Fatalf("watchdog must check long before the next 4h boundary, clock=%s", clock.Now())
	}
}

// HARDEN item 2 — still non-terminal after the compiled finish window: a loud ambiguous
// timeout that is neither success nor failure, mutates nothing, re-sends nothing, and
// says plainly that it does not cancel the accepted remote job.
func TestWatchdogAmbiguousTimeoutHaltsWithoutMutatingOrResending(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)
	waiter := &fakeWaiter{clock: clock, maxSteps: 500}
	port := &fakePort{}
	sender := &fakeSender{responses: []Response{{Status: 202}}}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor})

	err := run(t, loop, waiter)
	if !errors.Is(err, ErrHalt) {
		t.Fatalf("Run=%v want ErrHalt", err)
	}
	line := findClass(out, ClassAmbiguousTimeout)
	if line == "" {
		t.Fatalf("expected an ambiguous timeout halt\n%s", out.String())
	}
	for _, want := range []string{
		"AMBIGUOUS TIMEOUT", "neither success nor failure",
		"slot was NOT modified", "no mark-failed was issued", "nothing was re-sent",
		"does NOT cancel an already accepted remote job",
		"slot mark-failed", "--fence 1", "45m0s",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("timeout event missing %q: %s", want, line)
		}
	}
	if len(sender.requests) != 1 {
		t.Fatalf("a timeout must not trigger a re-send, attempts=%d", len(sender.requests))
	}
	if port.countClaims(anchor) != 1 {
		t.Fatalf("a timeout must not re-claim, claims=%d", port.countClaims(anchor))
	}
	if detail, derr := port.Detail(anchor); derr != nil || detail.State != delivery.SlotClaimed || detail.Terminal {
		t.Fatalf("the slot must be untouched: %+v err=%v", detail, derr)
	}
	// Bounded steps only, and the halt lands at the finish window - not 4 h later.
	if waiter.overLimit != 0 {
		t.Fatalf("%d waits exceeded MaxWaitStep", waiter.overLimit)
	}
	if got := clock.Now(); got.Before(anchor.Add(45*time.Minute)) || !got.Before(anchor.Add(time.Hour)) {
		t.Fatalf("timeout fired at %s, want ~anchor+45m", got)
	}
	if countClass(out, ClassCollectionDone) != 0 {
		t.Fatalf("a timeout must not also claim completion\n%s", out.String())
	}
}

// HARDEN item 2 — Stop during the watchdog ends the run cleanly: no halt, no mutation,
// no re-send; verified/consumed work is left to finish.
func TestWatchdogStopEndsCleanlyWithoutHalt(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)
	waiter := &fakeWaiter{clock: clock, maxSteps: 2}
	port := &fakePort{postClaimState: delivery.SlotCollecting}
	sender := &fakeSender{responses: []Response{{Status: 202}}}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor})

	if err := run(t, loop, waiter); err != nil {
		t.Fatalf("Run=%v want a clean stop", err)
	}
	if countClass(out, ClassAmbiguousTimeout) != 0 || countClass(out, ClassCollectionDone) != 0 {
		t.Fatalf("stop must not classify an outcome\n%s", out.String())
	}
	if countClass(out, ClassStopped) == 0 {
		t.Fatalf("expected a stop event\n%s", out.String())
	}
	if countClass(out, ClassUnconsumedClaim) != 0 {
		t.Fatalf("consumed work must not be reported as unconsumed\n%s", out.String())
	}
	if len(sender.requests) != 1 {
		t.Fatalf("stop must not re-send")
	}
}

// HARDEN item 2 — unreadable or corrupt authority state fails closed: an explicit halt
// that states neither outcome can be established.
func TestWatchdogFailsClosedOnUnreadableState(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)
	waiter := &fakeWaiter{clock: clock, maxSteps: 50}
	port := &fakePort{detailErrAfter: 1}
	sender := &fakeSender{responses: []Response{{Status: 202}}}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor})

	err := run(t, loop, waiter)
	if !errors.Is(err, ErrHalt) {
		t.Fatalf("Run=%v want ErrHalt", err)
	}
	line := findClass(out, ClassFailClosed)
	for _, want := range []string{"unreadable", "neither success nor failure", "slot mark-failed"} {
		if !strings.Contains(line, want) {
			t.Fatalf("fail-closed event missing %q: %s", want, line)
		}
	}
	if len(sender.requests) != 1 {
		t.Fatalf("fail-closed must not re-send")
	}
}

// HARDEN item 2 — an ignored/busy 202 and a transport ambiguity keep their own classes
// and are never relabelled as a finish-window timeout.
func TestIgnoredAndTransportAmbiguityAreNotTimeouts(t *testing.T) {
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)

	clock := newFakeClock(anchor)
	waiter := &fakeWaiter{clock: clock, maxSteps: 3}
	port := &fakePort{}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port,
		&fakeSender{responses: []Response{{Status: 202, Body: `{"status":"ignored","reason":"busy"}`}}}, out,
		Options{Anchor: anchor})
	if err := run(t, loop, waiter); err != nil {
		t.Fatalf("busy Run=%v", err)
	}
	if countClass(out, ClassIgnored) != 1 || countClass(out, ClassAmbiguousTimeout) != 0 {
		t.Fatalf("busy must stay ignored and never enter the watchdog\n%s", out.String())
	}
	// The watchdog never polled: the only Detail read is the one Stop performs.
	if port.detailReads > 1 {
		t.Fatalf("ignored delivery must not start the watchdog, detail reads=%d", port.detailReads)
	}

	clock2 := newFakeClock(anchor)
	waiter2 := &fakeWaiter{clock: clock2, maxSteps: 3}
	out2 := &strings.Builder{}
	loop2 := testLoop(clock2, waiter2, &fakePort{},
		&fakeSender{errs: []error{errors.New("connection reset")}}, out2, Options{Anchor: anchor})
	if err := run(t, loop2, waiter2); err != nil {
		t.Fatalf("transport Run=%v", err)
	}
	if countClass(out2, ClassAmbiguous) != 1 || countClass(out2, ClassAmbiguousTimeout) != 0 {
		t.Fatalf("transport ambiguity must keep its own class\n%s", out2.String())
	}
}
