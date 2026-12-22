package mvp

import (
	"context"
	"testing"
	"time"

	"qtrs/internal/demo"
)

// lagReader answers the next `stale` position reads with `answer`, reproducing
// the lag seen on Binance Demo on 2026-12-22.
type lagReader struct {
	DemoReader
	stale  int
	answer []demo.Position
	served int
}

func (l *lagReader) Positions(ctx context.Context, s string) ([]demo.Position, error) {
	if l.stale > 0 {
		l.stale--
		l.served++
		return l.answer, nil
	}
	return l.DemoReader.Positions(ctx, s)
}

func lagHarness(t *testing.T) (*synthHarness, *lagReader) {
	t.Helper()
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	h.stepUntil(5, "filled and protected", filledAndProtected)
	v := h.rt.eng.venue.(*DemoVenue)
	l := &lagReader{DemoReader: v.reader, answer: []demo.Position{}}
	v.reader = l
	h.rt.eng.settle = positionSettle{reads: positionSettleReads, interval: time.Second,
		sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }}
	return h, l
}

func TestStaleFlatReadNeverErasesAKnownFill(t *testing.T) {
	h, l := lagHarness(t)
	before := h.rt.eng.Exposure()

	// The defect: without the re-read, one stale answer erases the fill.
	settle := h.rt.eng.settle
	h.rt.eng.settle = positionSettle{}
	l.stale = 1
	if _, err := h.rt.eng.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.rt.eng.Exposure().FilledBaseQty != 0 {
		t.Fatal("fixture no longer reproduces the stale-read defect")
	}
	if _, err := h.rt.eng.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}

	h.rt.eng.settle = settle
	l.stale = 3
	r, err := h.rt.eng.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	exp := h.rt.eng.Exposure()
	if r.FlatProven || len(r.Orphans) != 0 || exp.State != SlotFilled || exp.FilledBaseQty != before.FilledBaseQty || !exp.Protection.StopConfirmed {
		t.Fatalf("a stale flat read changed a live position: %+v", exp)
	}
}

func TestStaleFlatReadDuringExitStillClosesThePosition(t *testing.T) {
	h, l := lagHarness(t)
	l.stale = 3
	if _, err := h.rt.eng.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The mirror image: after the close fills, the venue still says "open".
	exp := h.rt.eng.Exposure()
	open, err := l.DemoReader.Positions(context.Background(), h.rt.cfg.Account.Symbol)
	if err != nil || len(open) == 0 {
		t.Fatalf("fixture: %v %v", open, err)
	}
	l.answer, l.stale = open, 0
	h.rt.eng.settle.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	v := h.rt.eng.venue.(*DemoVenue)
	v.reader = &openAfterClose{lagReader: l, venue: v, before: v.Mutations}
	if err := h.rt.eng.ExitPosition(context.Background(), "test", nil); err != nil {
		t.Fatalf("exit of %.8f: %v", exp.FilledBaseQty, err)
	}
	if h.svc.Venue.Position() != 0 || len(h.svc.Venue.OpenConditional()) != 0 {
		t.Fatalf("left behind: pos=%v conditional=%v", h.svc.Venue.Position(), h.svc.Venue.OpenConditional())
	}
	if got := h.rt.eng.Exposure(); got.State != SlotFree || got.EmergencyUnresolved {
		t.Fatalf("exit did not finish cleanly: %+v", got)
	}
	if l.served < 5 {
		t.Fatalf("the stale answers were not exercised: %d", l.served)
	}
}

// openAfterClose starts serving stale "open" answers once an exit was sent.
type openAfterClose struct {
	*lagReader
	venue  *DemoVenue
	before int
	armed  bool
}

func (o *openAfterClose) Positions(ctx context.Context, s string) ([]demo.Position, error) {
	if !o.armed && o.venue.Mutations > o.before {
		o.armed, o.lagReader.stale = true, 2
	}
	return o.lagReader.Positions(ctx, s)
}

func TestPersistentFlatReadIsAcceptedAndCancellationIsNot(t *testing.T) {
	h, l := lagHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	l.stale = 1
	if _, err := h.rt.eng.Reconcile(ctx); err == nil {
		t.Fatal("a cancelled settle must be an incomplete read, not a flat one")
	}
	if e := h.rt.eng.Exposure(); e.FilledBaseQty <= 0 || e.State == SlotFree {
		t.Fatalf("cancellation released the slot: %+v", e)
	}
	l.stale = 1 + positionSettleReads
	if _, err := h.rt.eng.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e := h.rt.eng.Exposure(); e.FilledBaseQty != 0 {
		t.Fatalf("a persistent flat answer must win: %+v", e)
	}
}

func TestPositionSettleIsOnlyForTheRealHost(t *testing.T) {
	real, err := NewDemoVenue(demo.NewClient(nil), &demo.OrderClient{}, "XAUUSDT")
	if err != nil {
		t.Fatal(err)
	}
	if positionSettleFor(real).reads != positionSettleReads {
		t.Fatal("the real Demo host must re-read a contradicting position")
	}
	h := newSynthHarness(t, ScenarioNominal, nil)
	if positionSettleFor(h.rt.eng.venue).reads != 0 {
		t.Fatal("a loopback venue must not wait")
	}
}
