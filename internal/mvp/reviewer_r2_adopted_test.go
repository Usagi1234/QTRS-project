// ADOPTED INDEPENDENT REVIEW PROPERTIES — QTRS-DEMO-MVP-001 / r2 → r3.
//
// PROVENANCE. Written by the independent Reviewer, not the Developer. Source:
//   /Users/usagi/OpenBot/Agents/agent-dc6fee8d-e0ed-4459-80de-615f3963ed1f/tmp/demo-mvp-r2-review/r2_properties_test.go
//   SHA-256 9e5470956ee1194ee5d6e728f512579e2c3a8226c364642a9c021e5429e30695
// described in DEMO_MVP_001_R2_FINAL_REVIEW.md
//   SHA-256 10f86d001f1ffbe4317eb90ea5443c5c1afc00f892b0f623cb4811bd39809131
// All properties in this file FAILED against frozen r2. Bodies, inputs and
// assertions are byte-identical to the source after this comment; only
// gofmt was applied. Do not weaken them.

package mvp

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestR2GrowingPartialFillMustRefreshBeforeUnprotectedBound(t *testing.T) {
	ctx := context.Background()
	l, err := NewLoopback(loopbackConfig(t), ScenarioPartialFill, ActionLong, loopbackAt)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Prepare(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err = l.Runtime.Step(ctx); err != nil {
		t.Fatal(err)
	}
	before := l.Runtime.eng.Exposure()
	if before.PendingBaseQty <= 0 {
		t.Fatal("fixture did not leave partial fill")
	}
	if err = l.Venue.FillMore(before.ClientID, before.PendingBaseQty, before.EntryPrice); err != nil {
		t.Fatal(err)
	}
	*l.Clock = l.Clock.Add(*l.Runtime.cfg.Risk.FlattenPolicy.MaxUnprotectedDuration + time.Second)
	rep, err := l.Runtime.Step(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pos, _ := l.Venue.Position(ctx)
	e := l.Runtime.eng.Exposure()
	t.Logf("actual=%v cached=%v covered=%v reportedProtected=%v action=%s", pos.BaseQty, e.FilledBaseQty, e.Protection.CoveredBaseQty, rep.Status.Protected, rep.Action)
	if pos.BaseQty > e.Protection.CoveredBaseQty && rep.Status.Protected {
		t.Fatal("runtime still reports protected after filled quantity grew beyond stop and unprotected deadline elapsed")
	}
}
func TestR2IncompleteConditionalReadMustInvalidateCoverage(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	in := h.intent("new-r2")
	if err := h.eng.OpenEntry(ctx, h.plan, h.gate, in); err != nil {
		t.Fatal(err)
	}
	if err := h.eng.EnsureProtection(ctx, in); err != nil {
		t.Fatal(err)
	}
	h.venue.SeedPosition(SideLong, 2*h.eng.Exposure().FilledBaseQty, h.plan.ReferencePx)
	h.venue.ReadFailures = []error{nil, nil, errors.New("conditional source unavailable")}
	if _, err := h.eng.Reconcile(ctx); err == nil {
		t.Fatal("expected read refusal")
	}
	e := h.eng.Exposure()
	if e.Protection.Covers(e.FilledBaseQty) {
		t.Fatalf("read position growth but retained stale protected state: filled=%v covered=%v", e.FilledBaseQty, e.Protection.CoveredBaseQty)
	}
}
func TestR2SignedCommandTimeoutIncludesSerialWait(t *testing.T) {
	h := newDiscordHarness(t)
	d := 10 * time.Millisecond
	h.cfg.Discord.CommandTimeout = &d
	h.recv.ctl.serial.Lock()
	done := make(chan struct{})
	go func() { h.post(h.ownerBody("bounded-status", "status"), nil); close(done) }()
	returned := false
	select {
	case <-done:
		returned = true
	case <-time.After(50 * time.Millisecond):
	}
	h.recv.ctl.serial.Unlock()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("handler stuck after release")
	}
	if !returned {
		t.Fatal("signed handler exceeds10ms command timeout while waiting50ms for runtime mutex; no deferred response")
	}
}

func TestR2TerminalExitMustNotBeResentEveryRuntimeCycle(t *testing.T) {
	ctx := context.Background()
	l, err := NewLoopback(loopbackConfig(t), ScenarioRestartWithExposure, ActionLong, loopbackAt)
	if err != nil {
		t.Fatal(err)
	}
	l.Venue.CloseBehaviour = []SimBehaviour{{Outcome: SimReject, Err: &VenueRejection{Terminal: true, Message: "permanent close rejection"}}}
	if err = l.Prepare(ctx, false); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err = l.Runtime.Step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	n := countCalls(l.Venue.MutatingCalls(), "ClosePosition:")
	t.Logf("terminal close attempts in2cycles=%d", n)
	if n > 1 {
		t.Fatal("terminal exit rejection resent on next cycle without a resolving state change")
	}
}
