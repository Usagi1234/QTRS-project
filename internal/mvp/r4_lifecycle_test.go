package mvp

// QTRS-DEMO-MVP-001 r4: integrated order-lifecycle regressions over the
// PRODUCTION Demo assembly. Each test composes composeDemo — the same code
// ComposeDemo runs — with the real demo.Client, demo.OrderClient, DemoVenue,
// DemoQuotes, market.PublicClient, NewRuntime and InteractionReceiver, against
// the stateful SyntheticVenue HTTP server on 127.0.0.1. Every request is signed
// and verified; nothing here reaches a real host. Only the fixture AI
// registry, the in-memory recorder, the silent stream and the clock are
// injected.

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type synthHarness struct {
	t     *testing.T
	svc   *LoopbackService
	rt    *Runtime
	clock *atomic.Int64
	tf    time.Duration
	stop  func()
}

func (h *synthHarness) now() time.Time { return time.Unix(0, h.clock.Load()).UTC() }

// newSynthHarness composes the production assembly over a fresh synthetic
// venue, or — with prev — over the exchange state prev's process left behind
// (a restart), prepares it exactly as DemoProcess.Run does and brings the
// stream online.
func newSynthHarness(t *testing.T, scenario LoopbackScenario, prev *synthHarness) *synthHarness {
	t.Helper()
	return synthWithSQL(t, scenario, prev, nil)
}
func synthWithSQL(t *testing.T, scenario LoopbackScenario, prev *synthHarness, store *PGStore) *synthHarness {
	cfg := newDiscordHarness(t).cfg
	tf, err := TimeframeDuration(cfg.Feed.Timeframe)
	if err != nil {
		t.Fatal(err)
	}
	h := &synthHarness{t: t, tf: tf}
	var svc *LoopbackService
	if prev == nil {
		h.clock = &atomic.Int64{}
		h.clock.Store(loopbackAt.Truncate(tf).UnixNano())
		if svc, err = newLoopbackService(cfg, scenario, h.now); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = svc.Close() })
	} else {
		prev.stop()
		h.clock = prev.clock
		if svc, err = recomposeOver(cfg, prev.svc.Venue, h.now); err != nil {
			t.Fatal(err)
		}
	}
	if store != nil {
		svc, err = composeLoopbackRecorder(cfg, svc.Venue, h.now, store)
		if err != nil {
			t.Fatal(err)
		}
	}
	h.svc, h.rt = svc, svc.Runtime
	ctx := context.Background()
	if _, _, err := svc.Process.client.SyncClock(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.rt.Prepare(ctx, Prerequisites{}, Health{AIAvailable: true, DatabaseAvailable: true}); err != nil {
		t.Logf("prepare: %v", err)
	}
	fctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); _ = h.rt.feed.Run(fctx, svc.Process.Stream, sleepCtx) }()
	var once atomic.Bool
	h.stop = func() {
		if once.CompareAndSwap(false, true) {
			cancel()
			<-done
		}
	}
	t.Cleanup(h.stop)
	deadline := time.Now().Add(3 * time.Second)
	for !h.online() {
		if time.Now().After(deadline) {
			t.Fatal("the synthetic stream never came online")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return h
}

func (h *synthHarness) online() bool {
	h.rt.feed.mu.Lock()
	defer h.rt.feed.mu.Unlock()
	return h.rt.feed.online
}

func (h *synthHarness) command(name string) {
	h.t.Helper()
	cfg := h.rt.cfg
	cmd := Command{Name: name, UserID: cfg.Discord.OwnerUserID, ChannelID: cfg.Discord.ChannelID,
		GuildID: cfg.Discord.GuildID, InteractionID: "r4-" + name + "-" + h.now().Format("150405"), AtUTC: h.now()}
	if r := h.rt.ctl.Handle(context.Background(), cmd); !r.Accepted {
		h.t.Fatalf("%s refused: %s", name, r.Refusal)
	}
}

// step runs one decision cycle, then advances the clock and the venue's
// closed bars by one timeframe, as a live run would.
func (h *synthHarness) step() {
	h.t.Helper()
	if _, err := h.rt.Step(context.Background()); err != nil {
		h.t.Logf("cycle %d: %v", h.rt.Cycles, err)
	}
	st := h.status()
	// The blockers are logged because a cycle that does nothing is otherwise
	// indistinguishable from a cycle that was refused, and the refusal reason
	// is the only thing that says which.
	h.t.Logf("cycle %d: slot=%s filled=%.8f protected=%v pos=%.8f open=%v entry_allowed=%v blockers=%v",
		h.rt.Cycles, st.SlotState, st.FilledBaseQty, st.Protected, h.svc.Venue.Position(),
		h.svc.Venue.OpenConditional(), st.NewEntryAllowed, st.EntryBlockers)
	if n := len(h.rt.Actions); n > 0 {
		h.t.Logf("cycle %d actions: %v", h.rt.Cycles, h.rt.Actions[max(0, n-6):])
	}
	h.clock.Add(int64(h.tf))
	h.svc.Venue.advance(h.now())
}

func (h *synthHarness) status() StatusReport { return h.rt.ctl.Status(context.Background()) }

func (h *synthHarness) venue(fn func(v *SyntheticVenue)) {
	v := h.svc.Venue
	v.mu.Lock()
	defer v.mu.Unlock()
	fn(v)
}

// stepUntil steps until cond holds, at most n cycles.
func (h *synthHarness) stepUntil(n int, what string, cond func(StatusReport) bool) {
	h.t.Helper()
	for i := 0; i < n; i++ {
		h.step()
		if cond(h.status()) {
			return
		}
	}
	h.t.Fatalf("not reached in %d cycles: %s; venue: %v", n, what, h.svc.Venue.Mutations())
}

func (h *synthHarness) entryID() string {
	h.t.Helper()
	for _, m := range h.svc.Venue.Mutations() {
		if id, ok := strings.CutPrefix(m, "SubmitEntry "); ok {
			return id
		}
	}
	h.t.Fatal("no entry was submitted")
	return ""
}

// assertSigned proves every request reached the synthetic venue correctly
// signed: the production signer was used end to end.
func (h *synthHarness) assertSigned() {
	h.t.Helper()
	h.venue(func(v *SyntheticVenue) {
		if v.BadSignatures != 0 || v.Requests == 0 {
			h.t.Fatalf("requests=%d bad_signatures=%d", v.Requests, v.BadSignatures)
		}
	})
}

func count(calls []string, call string) int {
	n := 0
	for _, c := range calls {
		if c == call {
			n++
		}
	}
	return n
}

func countPrefix(calls []string, prefix string) int {
	n := 0
	for _, c := range calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func filledAndProtected(st StatusReport) bool { return st.FilledBaseQty > 0 && st.Protected }

// Entry -> stop + target on the ALGO endpoint -> hold -> exit -> cleanup of
// both conditionals through the algo cancel path -> flat. Exactly once each.
func TestR4ComposedEntryProtectExitCancelFlat(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	h.stepUntil(3, "filled and protected", filledAndProtected)
	id := h.entryID()
	h.venue(func(v *SyntheticVenue) {
		for _, leg := range []string{id + "-stop", id + "-tp"} {
			if a, ok := v.algos[leg]; !ok || a.Status != "NEW" {
				t.Fatalf("%s not working on the algo endpoint: %+v", leg, a)
			}
			if _, std := v.orders[leg]; std {
				t.Fatalf("%s was placed on the standard order endpoint", leg)
			}
		}
	})
	h.stepUntil(4, "exited flat", func(st StatusReport) bool { return st.FilledBaseQty == 0 })
	m := h.svc.Venue.Mutations()
	for _, want := range []string{"SubmitEntry " + id, "SubmitProtection " + id + "-stop", "SubmitProtection " + id + "-tp",
		"CancelOrder " + id + "-stop", "CancelOrder " + id + "-tp"} {
		if count(m, want) != 1 {
			t.Fatalf("%q sent %d times: %v", want, count(m, want), m)
		}
	}
	if countPrefix(m, "ClosePosition qtrs-exit-") != 1 {
		t.Fatalf("exit sent %d times: %v", countPrefix(m, "ClosePosition qtrs-exit-"), m)
	}
	if h.svc.Venue.Position() != 0 || len(h.svc.Venue.OpenConditional()) != 0 {
		t.Fatalf("not flat and clean: pos=%v open=%v", h.svc.Venue.Position(), h.svc.Venue.OpenConditional())
	}
	h.assertSigned()
}

// Growth discovered within the unprotected limit is topped up with -s1/-t1
// legs on the algo endpoint (only the uncovered part), and the exit cleanup
// cancels every leg exactly once.
func TestR4ComposedGrowthTopUpThenCleanup(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	h.stepUntil(3, "filled and protected", filledAndProtected)
	id := h.entryID()
	ctx := context.Background()
	if _, err := h.rt.Step(ctx); err != nil { // re-verify the stop at the current clock
		t.Fatal(err)
	}
	h.venue(func(v *SyntheticVenue) { v.posUnits += v.posUnits / 2 }) // an exchange-side fill grew it
	if _, err := h.rt.Step(ctx); err != nil {                         // discovered at once: within the limit
		t.Logf("growth cycle: %v", err)
	}
	m := h.svc.Venue.Mutations()
	if count(m, "SubmitProtection "+id+"-s1") != 1 || count(m, "SubmitProtection "+id+"-t1") != 1 {
		t.Fatalf("no top-up for the growth: %v\nevents: %v", m, h.rt.eng.Events)
	}
	h.venue(func(v *SyntheticVenue) {
		if a := v.algos[id+"-s1"]; a == nil || a.Status != "NEW" || a.Qty != v.posUnits/3 {
			t.Fatalf("top-up stop is not exactly the uncovered part: %+v (position %d)", a, v.posUnits)
		}
	})
	if st := h.status(); !st.Protected {
		t.Fatalf("the grown position is not reported covered: %+v", st)
	}
	h.stepUntil(4, "exited flat", func(st StatusReport) bool { return st.FilledBaseQty == 0 })
	m = h.svc.Venue.Mutations()
	if open := h.svc.Venue.OpenConditional(); len(open) != 0 || h.svc.Venue.Position() != 0 {
		t.Fatalf("legs left working after the exit: %v pos=%v; %v", open, h.svc.Venue.Position(), m)
	}
	for _, leg := range []string{"-stop", "-tp", "-s1", "-t1"} {
		if count(m, "CancelOrder "+id+leg) != 1 {
			t.Fatalf("%s not cancelled exactly once: %v", leg, m)
		}
	}
	h.assertSigned()
}

// Growth first seen a whole timeframe after the last verified stop has been
// unprotected past the limit: the deterministic emergency exit flattens it.
func TestR4ComposedLateGrowthEmergencyFlattens(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	h.stepUntil(3, "filled and protected", filledAndProtected)
	h.venue(func(v *SyntheticVenue) { v.posUnits += v.posUnits / 2 })
	h.step()
	m := h.svc.Venue.Mutations()
	if countPrefix(m, "ClosePosition qtrs-exit-") != 1 || h.svc.Venue.Position() != 0 ||
		len(h.svc.Venue.OpenConditional()) != 0 {
		t.Fatalf("late growth was not flattened clean: pos=%v %v", h.svc.Venue.Position(), m)
	}
	if !strings.Contains(strings.Join(h.rt.Actions, "\n"), "emergency exit") {
		t.Fatalf("no emergency exit recorded: %v", h.rt.Actions)
	}
	h.assertSigned()
}

// A partial fill: exactly the filled part is protected while the remainder
// works; the exit cancels the working remainder BEFORE it closes, so nothing
// can refill the flat position. Nothing is resent.
func TestR4ComposedPartialFillProtectedRemainderCancelledBeforeClose(t *testing.T) {
	h := newSynthHarness(t, ScenarioPartialFill, nil)
	h.command("/start")
	h.stepUntil(3, "partially filled and protected", filledAndProtected)
	id := h.entryID()
	h.venue(func(v *SyntheticVenue) {
		if a := v.algos[id+"-stop"]; a == nil || a.Qty != v.posUnits || v.orders[id].Status != "PARTIALLY_FILLED" {
			t.Fatalf("stop does not cover exactly the filled part: %+v pos=%d", a, v.posUnits)
		}
	})
	h.stepUntil(4, "exited flat", func(st StatusReport) bool { return st.FilledBaseQty == 0 })
	m := h.svc.Venue.Mutations()
	if count(m, "SubmitEntry "+id) != 1 || countPrefix(m, "SubmitEntry ") != 1 {
		t.Fatalf("entry resent: %v", m)
	}
	cancel, closed := -1, -1
	for i, c := range m {
		if c == "CancelOrder "+id && cancel < 0 {
			cancel = i
		}
		if strings.HasPrefix(c, "ClosePosition ") && closed < 0 {
			closed = i
		}
	}
	if cancel < 0 || closed < 0 || cancel > closed {
		t.Fatalf("the working remainder was not cancelled before the close: %v", m)
	}
	h.venue(func(v *SyntheticVenue) {
		if v.orders[id].Status != "CANCELED" || v.posUnits != 0 {
			t.Fatalf("remainder %s, position %d", v.orders[id].Status, v.posUnits)
		}
	})
	if len(h.svc.Venue.OpenConditional()) != 0 {
		t.Fatalf("protection left working: %v", h.svc.Venue.OpenConditional())
	}
	h.assertSigned()
}

// A terminal refusal of the stop flattens the unprotected fill.
func TestR4ComposedProtectionRefusedFlattens(t *testing.T) {
	h := newSynthHarness(t, ScenarioProtectionRefused, nil)
	h.command("/start")
	for i := 0; i < 3; i++ {
		h.step()
	}
	m := h.svc.Venue.Mutations()
	id := h.entryID()
	if len(m) != 3 || m[0] != "SubmitEntry "+id || m[1] != "ProtectionRefused "+id+"-stop" ||
		!strings.HasPrefix(m[2], "ClosePosition qtrs-exit-") {
		t.Fatalf("want entry, refused stop, one flatten and nothing else: %v", m)
	}
	if h.svc.Venue.Position() != 0 {
		t.Fatalf("still exposed: %v; %v", h.svc.Venue.Position(), m)
	}
	h.assertSigned()
}

// An unknown entry answer is resolved by an exchange lookup, never resent.
func TestR4ComposedUnknownEntryResolvedNotResent(t *testing.T) {
	h := newSynthHarness(t, ScenarioUnknownEntry, nil)
	h.command("/start")
	h.stepUntil(4, "resolved, filled and protected", filledAndProtected)
	id := h.entryID()
	m := h.svc.Venue.Mutations()
	if count(m, "SubmitEntry "+id) != 1 || countPrefix(m, "SubmitEntry ") != 1 {
		t.Fatalf("the unknown entry was resent: %v", m)
	}
	h.assertSigned()
}

// Recovery: a position found at startup with no recorded stop price cannot be
// protected, so it is flattened exactly once (never left bare, never entered
// on top of); a second process composed over the same exchange state then
// sends nothing at all.
func TestR4ComposedRestartRecoversWithoutDuplicates(t *testing.T) {
	h := newSynthHarness(t, ScenarioRestartWithExposure, nil)
	h.step()
	m := h.svc.Venue.Mutations()
	if len(m) != 1 || !strings.HasPrefix(m[0], "ClosePosition qtrs-exit-") || h.svc.Venue.Position() != 0 {
		t.Fatalf("the found exposure was not flattened exactly once: pos=%v %v", h.svc.Venue.Position(), m)
	}
	base := len(h.svc.Venue.Mutations())
	h2 := newSynthHarness(t, ScenarioNominal, h)
	h2.step()
	if extra := h2.svc.Venue.Mutations()[base:]; len(extra) != 0 {
		t.Fatalf("the restarted process sent orders over a flat exchange: %v", extra)
	}
	h2.assertSigned()
}

// A second process over a nominal, protected position adopts it as is.
func TestR4ComposedRestartAdoptsProtectedPosition(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	h.stepUntil(3, "filled and protected", filledAndProtected)
	base := len(h.svc.Venue.Mutations())
	h2 := newSynthHarness(t, ScenarioNominal, h)
	h2.step()
	m := h2.svc.Venue.Mutations()[base:]
	if countPrefix(m, "SubmitProtection ") != 0 || countPrefix(m, "SubmitEntry ") != 0 {
		t.Fatalf("restart duplicated protection or entry: %v", m)
	}
	if st := h2.status(); st.FilledBaseQty == 0 || !st.Protected {
		t.Fatalf("the restarted process did not adopt the protected position: %+v", st)
	}
}

// A shutdown is reported clean only when the exchange proves the exposure
// covered; with the exchange unreadable it is NOT clean.
func TestR4ComposedShutdownCleanOnlyWhenProvenCovered(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	h.stepUntil(3, "filled and protected", filledAndProtected)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	base := len(h.svc.Venue.Mutations())
	if err := h.rt.shutdownSafety(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("a covered position did not stop clean: %v", err)
	}
	if extra := h.svc.Venue.Mutations()[base:]; len(extra) != 0 {
		t.Fatalf("a clean shutdown sent orders: %v", extra)
	}

	h2 := newSynthHarness(t, ScenarioNominal, nil)
	h2.command("/start")
	h2.stepUntil(3, "filled and protected", filledAndProtected)
	h2.venue(func(v *SyntheticVenue) { v.readFailuresLeft = 1 << 30 })
	if err := h2.rt.shutdownSafety(ctx); !errors.Is(err, ErrShutdownExposureUnresolved) {
		t.Fatalf("an unreadable exchange was reported as a clean stop: %v", err)
	}
}

// R3-01 integrated: the process context ends while the entry fill is being
// acknowledged. Runtime.Run must still leave the fill under a hard stop, and
// open nothing else.
func TestR4ComposedShutdownDuringEntryAckLeavesFillProtected(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	ctx, cancel := context.WithCancel(context.Background())
	h.venue(func(v *SyntheticVenue) { v.onEntry = cancel })
	err := h.rt.Run(ctx, nil, 10*time.Millisecond)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: %v; venue: %v", err, h.svc.Venue.Mutations())
	}
	m := h.svc.Venue.Mutations()
	id := h.entryID()
	if countPrefix(m, "SubmitEntry ") != 1 || count(m, "SubmitProtection "+id+"-stop") != 1 {
		t.Fatalf("the shutdown fill is not covered exactly once: %v", m)
	}
	h.venue(func(v *SyntheticVenue) {
		if a := v.algos[id+"-stop"]; a == nil || a.Status != "NEW" || v.posUnits == 0 {
			t.Fatalf("no working stop over the open fill: pos=%d stop=%+v", v.posUnits, a)
		}
	})
	h.assertSigned()
}

// R3-04 integrated: a definitively refused cancel of the working remainder is
// latched — not resent while the order is unchanged — and the latch releases
// the moment the exchange shows the order changed.
func TestR4ComposedCancelLatchReleasesOnOrderChange(t *testing.T) {
	h := newSynthHarness(t, ScenarioPartialFill, nil)
	h.venue(func(v *SyntheticVenue) { v.cancelRefuseLeft = 1 })
	h.command("/start")
	h.step()
	id := h.entryID()
	for i := 0; i < 4 && count(h.svc.Venue.Mutations(), "CancelRefused "+id) == 0; i++ {
		h.step()
	}
	h.step() // a further cycle with the order unchanged
	m := h.svc.Venue.Mutations()
	if count(m, "CancelRefused "+id) != 1 {
		t.Fatalf("the remainder cancel was not refused once: %v", m)
	}
	if count(m, "CancelOrder "+id) != 0 {
		t.Fatalf("a latched cancel was resent while the order was unchanged: %v", m)
	}
	if !strings.Contains(strings.Join(h.rt.eng.Latches(), ","), LatchCancelPrefix+id) {
		t.Fatalf("no CANCEL latch: %v", h.rt.eng.Latches())
	}
	h.venue(func(v *SyntheticVenue) { v.orders[id].Exec++ }) // the order's state changed on the exchange
	h.step()
	h.step()
	m = h.svc.Venue.Mutations()
	if count(m, "CancelOrder "+id) != 1 {
		t.Fatalf("the cancel was not retried exactly once after the order changed: %v", m)
	}
	if strings.Contains(strings.Join(h.rt.eng.Latches(), ","), LatchCancelPrefix+id) {
		t.Fatalf("the CANCEL latch survived the change: %v", h.rt.eng.Latches())
	}
	h.assertSigned()
}
