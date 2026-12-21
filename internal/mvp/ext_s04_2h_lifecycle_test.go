package mvp

// S04-2H-001, correction round 1, item 2H-I4.
//
// The first round proved the two-hour window at the RECEIPT level and then
// REACHED the later stages by writing counts["N2c-ok"] and phase directly. That
// is a fixture shortcut, not a handoff: it proves nothing about the stage gates
// themselves. This file walks the restricted ladder through the gates and the
// recorders the run actually uses, with the AUTHORITY CLOCK of the book placed
// at the real two-hour timestamps:
//
//	setup    -> the real receipt binding and once("N2c-ok",1)
//	long     -> real entry + sibling protection + position supervision, then the
//	            owned close-out through the production engine, which is the only
//	            thing that records flat
//	short    -> the same, then the PROTECTED crash into recovery with the
//	            position still open
//	recovery -> the ONE N3 launch slot: takeable at T+104m, taken once, refused
//	            at T+105m, terminal at T+105m
//	close-out inside the declared 15-minute grace, and nothing at all after
//	            T+120m
//
// Every transition is the production `advance` gate, every order is the
// production `place`/`ack` recorder with the exact request and report the
// DemoVenue hands it, exposure is supervised through the production `position`
// recorder, and the flat event comes only from ExtTrial.CloseOut ->
// trialBook.finish over a real Runtime.
//
// DECLARED LIMITATIONS, stated rather than implied:
//
//   - The ENTRY DECISION of the engine (Runtime.Step choosing to open) is NOT
//     driven here; the entries are recorded through the same production
//     recorders the DemoVenue calls, with exactly the request and report it
//     passes them. The engine's own decision leg is covered, over those same
//     recorders, by TestExtMechanicalRestart and the r4 lifecycle tests with an
//     unguarded book, and by TestFundingLifecycleSQL with a database.
//   - The HTTP leg of the close-out IS driven: after bind replaced the client
//     transport with the real network one, attachOfflineWire re-attaches the
//     production rateTransport over an in-process wire, so the reconcile read
//     inside finish() is signed, charged against the weight ledger and answered
//     by the loopback SyntheticVenue. That venue holds no position of ours,
//     so the flat proof is satisfied without an exchange exit: what is proven
//     here is the BOOK side of the close-out (active -> flat, once, owned,
//     inside the grace) plus the fact that the reconcile read is chargeable at
//     T+108m, which it is only because the weight evidence covers T+120m.
//   - The injected weight proofs are synthetic: the loopback venue does not
//     carry the 535 accepted caps of the real receipt. The caps themselves are
//     verified against the accepted receipt elsewhere (template comparison).
//   - No SQL: r.run.db is nil, so the episode/session close branch of finish()
//     is not exercised (TestFundingLifecycleSQL covers it).
//   - b.wsMatched is latched directly, as the accepted mechanical tests do.
//   - Nothing here reaches a real host, a credential, a database or an order.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"qtrs/internal/demo"
	"qtrs/internal/market"
)

// attachOfflineWire re-attaches, AFTER b.bind replaced it with the real
// network transport, an in-process wire that presents the Demo host to the
// production rateTransport and then answers out of the loopback SyntheticVenue.
// It is the technique the accepted funding lifecycle tests use: the request is
// still signed, still charged against the book's weight ledger and still
// refused by rateTransport when the window is shut; only the socket is absent.
// The weight proofs are injected per request because the synthetic venue does
// not carry the 535 accepted caps of the real receipt.
func attachOfflineWire(t *testing.T, b *trialBook, h *synthHarness) {
	t.Helper()
	fixture := fundingWire(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("X-MBX-USED-WEIGHT-1M", "1")
		if req.Method == "POST" {
			w.Header().Set("X-MBX-ORDER-COUNT-10S", "1")
			w.Header().Set("X-MBX-ORDER-COUNT-1M", "1")
		}
		switch req.URL.Path {
		case demo.PathCommissionRate:
			fmt.Fprint(w, `{"symbol":"XAUUSDT","makerCommissionRate":"0.0001","takerCommissionRate":"0.0004"}`)
		case demo.PathLeverageBracket:
			fmt.Fprint(w, `[{"symbol":"XAUUSDT","brackets":[{"initialLeverage":10,"notionalCap":10000}]}]`)
		default:
			h.svc.Venue.serve(w, req)
		}
		return w.Result(), nil
	})
	attach := func(host string) fundingWire {
		return func(req *http.Request) (*http.Response, error) {
			req.URL.Scheme = "https"
			req.URL.Host = host
			req.Host = host
			q := req.URL.Query()
			if req.GetBody != nil {
				r, _ := req.GetBody()
				raw, _ := io.ReadAll(r)
				_ = r.Close()
				q, _ = url.ParseQuery(string(raw))
			}
			sym := q.Get("symbol")
			if sym == "" {
				sym = "all"
			}
			k := strings.TrimSpace(host + " " + req.Method + " " + req.URL.Path + " " + sym + " " + q.Get("limit"))
			if req.URL.Path != demo.PathFundingRate {
				v := int64(5)
				if req.URL.Path == demo.PathOpenOrders || req.URL.Path == demo.PathOpenAlgoOrders {
					v = 1
					if sym == "all" {
						v = 40
					}
				}
				// The evidence must cover T..T+120m, not merely T..Until: the
				// weight proofs expire with Evidence.Expires, so a proof that
				// stopped at Until would make EVERY Demo read inside the
				// 15-minute close-out grace unchargeable. This mirrors the
				// binder, which refuses weight evidence that does not cover
				// the whole bound.
				b.guard.Weights[k] = WeightProof{Evidence{strings.Repeat("a", 64),
					b.guard.Start, b.guard.Start.Add(extS04Bound)}, v, 900, 9999}
			}
			return (rateTransport{fixture, b, host}).RoundTrip(req)
		}
	}
	h.svc.Process.client.SetTrialTransport(attach(demo.DemoHost), nil)
}

// clockAt places BOTH the wall clock and the monotonic source of the book at
// T+d, so the production clock-drift check sees a consistent clock instead of a
// 90-minute jump that would refuse admission for the wrong reason. This is the
// technique the accepted funding lifecycle uses.
func clockAt(e *s04Env, anchor, epoch time.Time, d time.Duration) {
	at := anchor.Add(d)
	e.book.now = func() time.Time { return at }
	e.book.mono = func() time.Time { return epoch.Add(d) }
	e.now = at
}

// recordEntry drives the production recorders with exactly what DemoVenue.place
// passes them for a stage entry: the MARKET request, then the acknowledgement
// of the venue, then the position read that supervises the exposure.
func recordEntry(t *testing.T, b *trialBook, id, side string, qty float64) {
	t.Helper()
	req := demo.OrderRequest{Type: "MARKET", Side: side, Quantity: fmt.Sprintf("%.8f", qty),
		ClientOrderID: id}
	if err := b.place(req); err != nil {
		t.Fatalf("the stage entry was refused: %v (phase %q counts %v)", err, b.phase, b.counts)
	}
	if err := b.ack(req, demo.OrderReport{OrderID: 4001, ClientOrderID: id,
		Symbol: market.ActiveSymbol(), Status: "FILLED", Side: side, Type: "MARKET",
		OrigQty: req.Quantity, ExecutedQty: req.Quantity}); err != nil {
		t.Fatalf("the acknowledgement of the stage entry was refused: %v", err)
	}
	exposure := VenuePosition{Side: SideLong, BaseQty: qty, EntryPrice: 3700}
	if side == "SELL" {
		exposure.Side = SideShort
	}
	if err := b.position(exposure); err != nil {
		t.Fatalf("the production position supervision refused our own exposure: %v", err)
	}
}

// recordProtection drives the reducing sibling leg, which is close-out work and
// therefore the one family allowed inside the declared grace.
func recordProtection(t *testing.T, b *trialBook, id, side string, qty float64) {
	t.Helper()
	req := demo.OrderRequest{Type: "STOP_MARKET", Side: side, Quantity: fmt.Sprintf("%.8f", qty),
		ClientOrderID: id, ReduceOnly: true, StopPrice: "3600"}
	if err := b.place(req); err != nil {
		t.Fatalf("the sibling protection was refused: %v (counts %v)", err, b.counts)
	}
	if err := b.ack(req, demo.OrderReport{OrderID: 4002, ClientOrderID: id,
		Symbol: market.ActiveSymbol(), Status: "NEW", Side: side, Type: "STOP_MARKET",
		OrigQty: req.Quantity}); err != nil {
		t.Fatalf("the acknowledgement of the protection was refused: %v", err)
	}
}

// TestS04TwoHourLadderOverProductionGates is the honest two-hour ladder: no
// seeded counter, no seeded phase, every stage entered through its own gate.
func TestS04TwoHourLadderOverProductionGates(t *testing.T) {
	ctx := context.Background()
	// s04Fixture works inside its own temporary package directory, which is
	// where BindRun reads run/bindings.json and run/proofs from. The production
	// assembly loads its example policy relative to the PACKAGE directory, so
	// the two cwds are entered deliberately rather than left to luck.
	pkg, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	anchor := time.Date(2026, 12, 14, 6, 5, 0, 0, time.UTC)
	epoch := time.Now()
	e := restrictedAt(t, anchor)
	clockAt(e, anchor, epoch, 0)

	// ---- setup: the real receipt binding and the real N2c record ----------
	if err := e.book.mark("s1", "3:CROSSED"); err != nil {
		t.Fatal(err)
	}
	clockAt(e, anchor, epoch, 4*time.Minute)
	if err := e.bind("inventory"); err != nil {
		t.Fatalf("the first setup step must bind inside the session: %v", err)
	}
	if err := os.Chdir(pkg); err != nil {
		t.Fatal(err)
	}
	// The LONG stage is gated on the N2c observation, recorded by the
	// production recorder, not by a map write.
	if e.book.advance("long") == nil {
		t.Fatal("the long stage must be refused before the N2c observation is recorded")
	}
	clockAt(e, anchor, epoch, 10*time.Minute)
	if err := e.book.once("N2c-ok", 1); err != nil {
		t.Fatalf("the N2c observation must be recordable inside the window: %v", err)
	}
	if e.book.counts["N2c-ok"] != 1 {
		t.Fatalf("the N2c record did not land in the book: %v", e.book.counts)
	}

	// ---- long: entry, protection, supervision, owned close-out ------------
	clockAt(e, anchor, epoch, 12*time.Minute)
	if err := e.book.advance("long"); err != nil {
		t.Fatalf("the long stage must open once N2c is recorded: %v", err)
	}
	if e.book.phase != "long" {
		t.Fatalf("the stage event did not move the phase: %q", e.book.phase)
	}
	h := newSynthHarness(t, ScenarioNominal, nil)
	if err := e.book.bind(h.svc.Process); err != nil {
		t.Fatalf("the restricted book must bind the production assembly: %v", err)
	}
	attachOfflineWire(t, e.book, h)
	e.book.wsMatched = true // declared stub, see the limitations above
	if !e.book.admit() {
		t.Fatalf("admission must be open at T+12m in the long stage: %v", e.book.counts)
	}
	// A SHORT entry in the LONG stage is refused by the recorder itself.
	if e.book.place(demo.OrderRequest{Type: "MARKET", Side: "SELL", Quantity: "0.00100000",
		ClientOrderID: "qtrs-long-wrong-side"}) == nil {
		t.Fatal("the long stage must refuse a SELL entry")
	}
	recordEntry(t, e.book, "qtrs-long-1", "BUY", 0.001)
	recordProtection(t, e.book, "qtrs-long-1-stop", "SELL", 0.001)
	if e.book.counts["long-entry"] != 1 || !e.book.active || e.book.side != "BUY" {
		t.Fatalf("the entry was not recorded as the long entry: %v active=%v side=%q",
			e.book.counts, e.book.active, e.book.side)
	}
	// A second entry in the same stage, and the next stage, are both refused
	// while the position is open.
	if e.book.place(demo.OrderRequest{Type: "MARKET", Side: "BUY", Quantity: "0.00100000",
		ClientOrderID: "qtrs-long-2"}) == nil {
		t.Fatal("a second long entry must be refused")
	}
	if e.book.advance("short") == nil {
		t.Fatal("the short stage must be refused while the long position is open")
	}
	// Exposure larger than our own is still caught by the production
	// supervision and latches the book.
	if e.book.position(VenuePosition{Side: SideLong, BaseQty: 9, EntryPrice: 3700}) == nil {
		t.Fatal("exposure larger than our own must be refused as foreign")
	}
	if !e.book.foreign {
		t.Fatal("the foreign exposure must latch the book")
	}
	e.book.foreign = false // the latch is proven; continue the ladder

	clockAt(e, anchor, epoch, 40*time.Minute)
	if err := (&ExtTrial{book: e.book}).CloseOut(ctx, h.svc.Process); err != nil {
		t.Fatalf("the owned close-out of the long stage failed: %v", err)
	}
	if e.book.active || e.book.counts["flat"] != 1 {
		t.Fatalf("the long stage is not flat: active=%v counts=%v", e.book.active, e.book.counts)
	}
	h.stop()

	// ---- short: entry, protection, then the PROTECTED crash ---------------
	clockAt(e, anchor, epoch, 42*time.Minute)
	if err := e.book.advance("short"); err != nil {
		t.Fatalf("the short stage must open after a flat long stage: %v", err)
	}
	h = newSynthHarness(t, ScenarioNominal, nil)
	if err := e.book.bind(h.svc.Process); err != nil {
		t.Fatal(err)
	}
	attachOfflineWire(t, e.book, h)
	e.book.wsMatched = true
	if e.book.place(demo.OrderRequest{Type: "MARKET", Side: "BUY", Quantity: "0.00100000",
		ClientOrderID: "qtrs-short-wrong-side"}) == nil {
		t.Fatal("the short stage must refuse a BUY entry")
	}
	recordEntry(t, e.book, "qtrs-short-1", "SELL", 0.001)
	recordProtection(t, e.book, "qtrs-short-1-stop", "BUY", 0.001)
	if e.book.counts["short-entry"] != 1 || !e.book.active || e.book.side != "SELL" {
		t.Fatalf("the entry was not recorded as the short entry: %v side=%q",
			e.book.counts, e.book.side)
	}

	// ---- recovery: entered WITH the position still open -------------------
	// This is the protected crash the runbook asks for: short -> recovery is the
	// one transition allowed while the book is active.
	clockAt(e, anchor, epoch, 90*time.Minute)
	if err := e.book.advance("recovery"); err != nil {
		t.Fatalf("the protected crash into recovery was refused: %v", err)
	}
	if !e.book.active {
		t.Fatal("the protected crash must carry the open position into recovery")
	}

	// ---- the ONE N3 launch, and its cutoff --------------------------------
	clockAt(e, anchor, epoch, 104*time.Minute)
	if !e.book.launchable() {
		t.Fatal("the single N3 launch must still be launchable at T+104m")
	}
	if err := e.book.launchReserve(); err != nil {
		t.Fatalf("the N3 launch slot must be takeable once: %v", err)
	}
	if e.book.launchReserve() == nil {
		t.Fatal("a second N3 launch must be refused")
	}
	clockAt(e, anchor, epoch, extS04Approved)
	if e.book.launchable() {
		t.Fatal("no launch may begin at or after T+105m")
	}
	done, why := e.book.terminal()
	if !done || why == "" {
		t.Fatalf("the recovery stage must be terminal at T+105m: %v %q", done, why)
	}

	// ---- the owned close-out inside the declared grace ---------------------
	clockAt(e, anchor, epoch, 108*time.Minute)
	if w := e.book.window(); w != trialClosingOut {
		t.Fatalf("T+108m must be the declared close-out grace, got %v", w)
	}
	// Inside the grace a reducing order is still allowed and a new entry is not.
	if e.book.place(demo.OrderRequest{Type: "MARKET", Side: "SELL", Quantity: "0.00100000",
		ClientOrderID: "qtrs-grace-entry"}) == nil {
		t.Fatal("no new entry may be sent inside the close-out grace")
	}
	recordProtection(t, e.book, "qtrs-recovery-exit", "BUY", 0.001)
	if err := (&ExtTrial{book: e.book}).CloseOut(ctx, h.svc.Process); err != nil {
		t.Fatalf("the owned close-out inside the grace failed: %v", err)
	}
	if e.book.active || e.book.counts["flat"] != 2 {
		t.Fatalf("the recovery stage is not flat: active=%v counts=%v", e.book.active, e.book.counts)
	}
	if e.book.phase == "closed" {
		t.Fatal("the close-out must not synthesize a closed package")
	}
	// Running the close-out twice must succeed rather than latch the book.
	if err := (&ExtTrial{book: e.book}).CloseOut(ctx, h.svc.Process); err != nil {
		t.Fatalf("a repeated close-out must be safe: %v", err)
	}
	if e.book.counts["flat"] != 2 {
		t.Fatalf("a repeated close-out must not record a second flat: %v", e.book.counts)
	}

	// ---- past the hard end nothing may happen any more ---------------------
	clockAt(e, anchor, epoch, extS04Bound)
	if e.book.window() != trialEnded || e.book.admit() || e.book.launchable() ||
		e.book.advance("preflight") == nil || e.book.once("N2c-ok", 2) == nil ||
		e.book.place(demo.OrderRequest{Type: "MARKET", Side: "BUY", Quantity: "0.00100000",
			ClientOrderID: "qtrs-after-the-end", ReduceOnly: true}) == nil {
		t.Fatalf("the session must be closed at T+120m: window=%v", e.book.window())
	}
	h.stop()
}

// pkgDir is the package directory, captured before any fixture chdir, because
// the production assembly loads its example policy relative to it.
var pkgDir, _ = os.Getwd()

// reachRecoveryThroughGates walks a restricted book from setup to the recovery
// stage the way the run does — once("N2c-ok",1), advance("long"), a real entry
// with its sibling protection, the owned close-out, advance("short"), a real
// entry, then the protected crash into recovery while the position is open —
// so a test that needs a later stage does not have to write counts or phase by
// hand. The gate-by-gate refusals are asserted in
// TestS04TwoHourLadderOverProductionGates above; this helper only performs the
// transitions and fails loudly if any of them is refused.
func reachRecoveryThroughGates(t *testing.T, e *s04Env, anchor, epoch time.Time) *synthHarness {
	t.Helper()
	fixtureDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(pkgDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(fixtureDir) })
	ctx := context.Background()
	clockAt(e, anchor, epoch, 10*time.Minute)
	if err := e.book.once("N2c-ok", 1); err != nil {
		t.Fatalf("the N2c observation was refused: %v", err)
	}
	clockAt(e, anchor, epoch, 12*time.Minute)
	if err := e.book.advance("long"); err != nil {
		t.Fatalf("the long stage was refused: %v", err)
	}
	h := newSynthHarness(t, ScenarioNominal, nil)
	if err := e.book.bind(h.svc.Process); err != nil {
		t.Fatalf("the book must bind the production assembly: %v", err)
	}
	attachOfflineWire(t, e.book, h)
	e.book.wsMatched = true
	recordEntry(t, e.book, "qtrs-ladder-long", "BUY", 0.001)
	recordProtection(t, e.book, "qtrs-ladder-long-stop", "SELL", 0.001)
	clockAt(e, anchor, epoch, 30*time.Minute)
	if err := (&ExtTrial{book: e.book}).CloseOut(ctx, h.svc.Process); err != nil {
		t.Fatalf("the owned close-out of the long stage failed: %v", err)
	}
	clockAt(e, anchor, epoch, 32*time.Minute)
	if err := e.book.advance("short"); err != nil {
		t.Fatalf("the short stage was refused: %v", err)
	}
	recordEntry(t, e.book, "qtrs-ladder-short", "SELL", 0.001)
	recordProtection(t, e.book, "qtrs-ladder-short-stop", "BUY", 0.001)
	clockAt(e, anchor, epoch, 45*time.Minute)
	if err := e.book.advance("recovery"); err != nil {
		t.Fatalf("the protected crash into recovery was refused: %v", err)
	}
	if e.book.phase != "recovery" || e.book.counts["N2c-ok"] != 1 {
		t.Fatalf("the ladder did not reach recovery through its gates: phase=%q counts=%v",
			e.book.phase, e.book.counts)
	}
	if err := os.Chdir(fixtureDir); err != nil {
		t.Fatal(err)
	}
	return h
}
