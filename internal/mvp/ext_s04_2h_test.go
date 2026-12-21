package mvp

// Acceptance of the Owner-authorized TWO-HOUR attended Demo session
// (S04-2H-001). The Owner's own start command is the anchor T; the whole run —
// finalization, setup, the traded stages, the single N3 launch and the owned
// close-out — lives inside T+120m, with ordinary authority ending at T+105m.
//
// Everything here is synthetic: a fake clock, a temporary book and the real
// receipt built by the accepted S04 fixture. No credential, network, SQL,
// venue, install, seal or schedule is involved, and no real book is opened.

import (
	"testing"
	"time"
)

// restrictedAt builds the real restricted receipt for a synthetic start-command
// anchor T, with the evidence window covering the whole two hours. Only the
// time fields move: the scope, caps, pins and proofs are the accepted ones.
func restrictedAt(t *testing.T, anchor time.Time) *s04Env {
	t.Helper()
	e := s04Fixture(t, true, func(g *RunGuard) {
		g.Start, g.Until = anchor, anchor.Add(extS04Approved)
		for k, w := range g.Weights {
			w.AsOf, w.Expires = anchor.Add(-time.Minute), anchor.Add(extS04Bound+time.Hour)
			g.Weights[k] = w
		}
	})
	e.start = anchor
	e.book.now = func() time.Time { return anchor }
	return e
}

// TestS04TwoHourWindowContract is the receipt-level contract. The restricted
// scope answers ONLY to U=T+105m and H=T+120m: the old Bangkok band and the
// same-UTC-day rule are replaced here, so a start command at any hour — across
// UTC midnight, across the year — is honoured, while the deferred full scope
// keeps both of them unchanged.
func TestS04TwoHourWindowContract(t *testing.T) {
	anchors := map[string]time.Time{
		"attended evening":     time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC),
		"outside the old band": time.Date(2026, 12, 21, 3, 0, 0, 0, time.UTC),
		"across UTC midnight":  time.Date(2026, 12, 21, 23, 30, 0, 0, time.UTC),
		"across the year":      time.Date(2026, 12, 31, 23, 5, 0, 0, time.UTC),
	}
	for name, anchor := range anchors {
		t.Run(name, func(t *testing.T) {
			g := RunGuard{Scope: ExtScopeS04Only, Start: anchor, Until: anchor.Add(extS04Approved)}
			if u := g.Until.Sub(g.Start); u != 105*time.Minute {
				t.Fatalf("the open authority must be exactly 105m, got %s", u)
			}
			for _, c := range []struct {
				at   time.Duration
				want bool
			}{{-time.Second, false}, {0, true}, {time.Minute, true},
				{extS04Approved - time.Second, true}, {extS04Approved, true},
				{extS04Bound - time.Second, true}, {extS04Bound, false},
				{extS04Bound + time.Second, false}, {5 * time.Hour, false}} {
				if got := g.window(anchor.Add(c.at)); got != c.want {
					t.Fatalf("window at T%+s = %v, want %v", c.at, got, c.want)
				}
			}
			// The derived end never slides because the calendar day or the year
			// changed underneath it.
			if end := g.Start.Add(extS04Bound); !end.Equal(anchor.Add(120 * time.Minute)) {
				t.Fatalf("the hard end must be T+120m, got %s", end)
			}
			// A receipt that claims any other authority is refused outright,
			// including the superseded five-hour one.
			for _, bad := range []time.Duration{5 * time.Hour, 104 * time.Minute, 106 * time.Minute, 0} {
				wrong := g
				wrong.Until = anchor.Add(bad)
				if wrong.window(anchor.Add(time.Minute)) {
					t.Fatalf("a receipt with Until=T%+s must be refused", bad)
				}
			}
			// The full scope is NOT changed by this amendment: the same anchors
			// outside the Bangkok band stay refused there, and it still needs
			// five hours.
			full := RunGuard{Start: anchor, Until: anchor.Add(5 * time.Hour)}
			if full.window(anchor.Add(time.Minute)) != (name == "attended evening") {
				t.Fatalf("the deferred full scope must keep its original band for %q", name)
			}
			if full.Until.Sub(full.Start) != 5*time.Hour {
				t.Fatal("the full scope keeps its five-hour authority")
			}
		})
	}
	// Sub-second anchors are refused in both scopes: the anchor is a whole
	// second of the start event, never a rounded-up instant.
	odd := RunGuard{Scope: ExtScopeS04Only, Start: time.Date(2026, 12, 20, 11, 0, 0, 1, time.UTC)}
	odd.Until = odd.Start.Add(extS04Approved)
	if odd.window(odd.Start.Add(time.Minute)) {
		t.Fatal("a sub-second anchor must be refused")
	}
}

// TestS04TwoHourStageLadder pins the stage deadlines as MAXIMA inside the two
// hours: nothing has to dwell to its bound, nothing may pass it, and the single
// N3 launch stays strictly before +105m.
func TestS04TwoHourStageLadder(t *testing.T) {
	anchor := time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		phase string
		bound time.Duration
	}{{"long", 80 * time.Minute}, {"short", 95 * time.Minute}, {"recovery", extS04Approved}} {
		e := restrictedAt(t, anchor)
		e.stage(t, c.phase, anchor.Add(c.bound-time.Second))
		if e.book.late() {
			t.Fatalf("%s must still be inside its bound one second before %s", c.phase, c.bound)
		}
		e.book.now = func() time.Time { return anchor.Add(c.bound) }
		if !e.book.late() {
			t.Fatalf("%s must be late exactly at %s", c.phase, c.bound)
		}
	}
	// The deferred full-scope ladder is untouched.
	full := s04Fixture(t, false, nil)
	full.stage(t, "short", full.start.Add(109*time.Minute))
	if full.book.late() {
		t.Fatal("the full scope keeps SHORT at +110m")
	}
	// ONE N3 launch, strictly before +105m, and only one.
	e := restrictedAt(t, anchor)
	e.stage(t, "recovery", anchor.Add(extS04Approved-time.Second))
	if !e.book.launchable() {
		t.Fatal("the N3 launch must be admitted one second before +105m")
	}
	if err := e.book.launchReserve(); err != nil {
		t.Fatalf("the single N3 launch must be reserved: %v", err)
	}
	if e.book.launchReserve() == nil {
		t.Fatal("a SECOND N3 launch must be refused")
	}
	e.book.now = func() time.Time { return anchor.Add(extS04Approved) }
	if e.book.launchable() {
		t.Fatal("no N3 launch may begin at or after +105m")
	}
	// The declared startup and close-out headroom is what makes that cutoff the
	// open authority itself.
	if extS04Bound-extS04LaunchHeadroom != extS04Approved {
		t.Fatal("the N3 cutoff must be the open authority")
	}
}

// TestS04TwoHourCloseOutBoundary proves the three zones of the session: ordinary
// work to U, close-out only inside the declared grace, and nothing at all from H.
func TestS04TwoHourCloseOutBoundary(t *testing.T) {
	anchor := time.Date(2026, 12, 21, 23, 40, 0, 0, time.UTC) // crosses UTC midnight
	e := restrictedAt(t, anchor)
	e.stage(t, "recovery", anchor.Add(time.Hour))
	for _, c := range []struct {
		at   time.Duration
		want trialWindow
	}{{time.Hour, trialOpen}, {extS04Approved - time.Second, trialOpen},
		{extS04Approved, trialClosingOut}, {extS04Bound - time.Second, trialClosingOut},
		{extS04Bound, trialEnded}} {
		e.book.now = func() time.Time { return anchor.Add(c.at) }
		if got := e.book.window(); got != c.want {
			t.Fatalf("at T%+s the book window is %v, want %v", c.at, got, c.want)
		}
	}
	// Inside the grace only the safety families may be reserved, and only for
	// close-out work; ordinary families are refused.
	e.book.now = func() time.Time { return anchor.Add(extS04Approved + time.Minute) }
	e.book.mu.Lock()
	closeOutDemo := e.book.allowedLocked("demo", true)
	ordinaryDemo := e.book.allowedLocked("demo", false)
	closeOutWS := e.book.allowedLocked("ws", true)
	e.book.mu.Unlock()
	if !closeOutDemo || ordinaryDemo || closeOutWS {
		t.Fatalf("grace policy wrong: closeOutDemo=%v ordinaryDemo=%v closeOutWS=%v",
			closeOutDemo, ordinaryDemo, closeOutWS)
	}
	// From H nothing survives, up to and including a reducing order.
	e.book.now = func() time.Time { return anchor.Add(extS04Bound) }
	e.book.mu.Lock()
	ended := e.book.allowedLocked("demo", true)
	e.book.mu.Unlock()
	if ended {
		t.Fatal("no attempt of any kind may survive T+120m")
	}
	// At U the stage is terminal and the reason is the window itself, not an
	// invented flat or closed state.
	e.book.now = func() time.Time { return anchor.Add(extS04Approved) }
	done, why := e.book.terminal()
	if !done || why == "" {
		t.Fatalf("the stage must be terminal at U: %v %q", done, why)
	}
	if e.book.phase == "closed" {
		t.Fatal("the close-out must not synthesize a closed stage")
	}
}

// TestS04DynamicStartHandoff is the synthetic full start-handoff: ONE captured
// anchor walks receipt → open → config/policy → proofs → binary → approval
// identity → stages → N3 → close-out, and a restart or a second handle inherits
// the same T, U, H, identity and counters. Nothing external is touched.
func TestS04DynamicStartHandoff(t *testing.T) {
	anchor := time.Date(2026, 12, 14, 6, 5, 0, 0, time.UTC)
	e := restrictedAt(t, anchor)
	id := e.book.id
	if len(id) != 64 {
		t.Fatalf("the approval identity must be the 64-hex receipt digest, got %q", id)
	}
	if !e.guard.Start.Equal(anchor) || !e.guard.Until.Equal(anchor.Add(extS04Approved)) {
		t.Fatal("the receipt must carry the captured anchor and its derived authority")
	}
	// The S1 observation and the one-time final policy are bound exactly as the
	// accepted sequence does, before the steps that read them.
	if err := e.book.mark("s1", "3:CROSSED"); err != nil {
		t.Fatal(err)
	}
	// Every restricted step binds the real receipt: config, policy, proofs,
	// binary, bindings and the account/funding pins are all verified inside
	// BindRun, at the clock of that moment.
	for i, step := range []string{"inventory", "diagnose", "books", "install-0005",
		"install-0006", "no-send", "n2-observe", "advance"} {
		e.book.now = func() time.Time { return anchor.Add(time.Duration(i) * time.Minute) }
		if err := e.bind(step); err != nil {
			t.Fatalf("step %q must bind inside the session: %v", step, err)
		}
	}
	// The identity cannot drift: the book, every child step and the window are
	// all the same bytes, and a resume may not widen the window.
	// The later stages are reached through their own production gates — the
	// recorded N2c observation and the real advance/entry/close-out ladder —
	// rather than by writing counts or phase into the book. See
	// reachRecoveryThroughGates and TestS04TwoHourLadderOverProductionGates.
	h := reachRecoveryThroughGates(t, e, anchor, time.Now())
	defer h.stop()
	e.book.now = func() time.Time { return anchor.Add(70 * time.Minute) }
	resumed, err := openTrial(e.guard.Book, id, false, e.guard.Until)
	if err != nil {
		t.Fatalf("a restart must resume the same book: %v", err)
	}
	if resumed.id != id || !resumed.until.Equal(anchor.Add(extS04Approved)) {
		t.Fatal("a restart must inherit T, U and the approval identity")
	}
	if _, err = openTrial(e.guard.Book, id, false, anchor.Add(5*time.Hour)); err == nil {
		t.Fatal("a resume must not be able to claim a wider window")
	}
	if _, err = openTrial(e.guard.Book, digest([]byte("another receipt")), false, e.guard.Until); err == nil {
		t.Fatal("a stale or foreign approval identity must be refused")
	}
	// A second handle sees the same counters, so the single N3 launch cannot be
	// taken twice by two processes.
	resumed.now = func() time.Time { return anchor.Add(90 * time.Minute) }
	e.book.now = resumed.now
	if e.book.phase != "recovery" {
		t.Fatalf("the ladder must have left the book in recovery, got %q", e.book.phase)
	}
	if err = e.bind("serve"); err != nil {
		t.Fatalf("the single N3 launch must bind in the recovery stage: %v", err)
	}
	if e.bind("serve") == nil {
		t.Fatal("a second N3 launch must be refused on the same handle")
	}
	resumed.guard = e.book.guard
	// The second handle inherits the stage and the N2c record from the durable
	// history, not from a test assignment.
	if resumed.phase != "recovery" || resumed.counts["N2c-ok"] != 1 {
		t.Fatalf("the resumed handle did not replay the ladder: phase=%q counts=%v",
			resumed.phase, resumed.counts)
	}
	if resumed.launchReserve() == nil {
		t.Fatal("the second handle must not take a second N3 launch")
	}
}

// TestS04DelayedFinalizationIsDeducted proves that preparation time comes OUT of
// the session: a late finalization is refused before anything happens, and the
// anchor is never moved forward to make it fit.
func TestS04DelayedFinalizationIsDeducted(t *testing.T) {
	anchor := time.Date(2026, 12, 14, 6, 5, 0, 0, time.UTC)
	for _, c := range []struct {
		step  string
		at    time.Duration
		binds bool
	}{
		{"inventory", 29 * time.Minute, true},
		{"inventory", 30 * time.Minute, false},
		{"install-0005", 54 * time.Minute, true},
		{"install-0005", 55 * time.Minute, false},
		{"inventory", extS04Approved, false},
		{"inventory", extS04Bound, false},
	} {
		e := restrictedAt(t, anchor)
		if err := e.book.mark("s1", "3:CROSSED"); err != nil {
			t.Fatal(err)
		}
		e.book.now = func() time.Time { return anchor.Add(c.at) }
		err := e.bind(c.step)
		if (err == nil) != c.binds {
			t.Fatalf("%s at T%+s: binds=%v (err=%v), want %v", c.step, c.at, err == nil, err, c.binds)
		}
		// A refusal happens before any EFFECT: no venue read, no SQL, no write,
		// no audit record and no launch is charged, and the clock is never
		// re-anchored to make the late step fit.
		if !c.binds {
			for _, k := range []string{"demo", "public", "sql", "write", "audit", "ws", "serve-recovery"} {
				if e.book.counts[k] != 0 {
					t.Fatalf("%s at T%+s charged %q before refusing", c.step, c.at, k)
				}
			}
			if !e.guard.Start.Equal(anchor) || !e.guard.Until.Equal(anchor.Add(extS04Approved)) {
				t.Fatalf("%s at T%+s moved the anchor", c.step, c.at)
			}
		}
	}
}

// TestS04TwoHourCrossesMidnightWithoutResettingTheSession pins the accounting
// side of a session that now may cross UTC midnight: the daily bases roll, the
// SESSION figures and limits do not.
func TestS04TwoHourCrossesMidnightWithoutResettingTheSession(t *testing.T) {
	h := newMutableHarness(t)
	acc := h.eng.Accounting()
	acc.OrdersToday, acc.OrdersSession = 7, 7
	acc.RealizedQuote, acc.FeesQuote, acc.FundingQuote = -3, 1, 0.5
	h.eng.SetAccounting(acc)
	// Advance only as far as a two-hour session that began before midnight.
	midnight := h.clock.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	h.clock = midnight.Add(time.Minute)
	if !h.ctl.RollUTCDayIfDue() {
		t.Fatal("crossing UTC midnight must roll the daily base")
	}
	got := h.eng.Accounting()
	if got.OrdersToday != 0 {
		t.Fatalf("the daily counters must reset: %+v", got)
	}
	if got.OrdersSession != 7 || got.RealizedQuote != -3 || got.FeesQuote != 1 || got.FundingQuote != 0.5 {
		t.Fatalf("the session figures must survive the roll: %+v", got)
	}
}
