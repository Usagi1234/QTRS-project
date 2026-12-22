package mvp

import (
	"context"
	"time"

	"qtrs/internal/demo"
)

// POSITION READS LAG FILLS (observed on Binance Demo, 2026-12-22 22:24 +07).
//
// After a FILLED market entry the position endpoint still answered "flat",
// and after a FILLED close it still answered "open". Reconcile treats the
// position read as the authority, so one stale answer could free the slot of a
// live position, or let an exit cancel the stop of a position still open.
//
// A read that CONTRADICTS a fill this engine already knows about is therefore
// repeated for a short bounded time. Agreement is accepted at once, so an
// ordinary cycle costs nothing. If the contradiction survives every re-read,
// the exchange wins: a stop really can have closed the position.
const (
	positionSettleReads    = 6
	positionSettleInterval = time.Second
	// exitSettleWindow is how long after an acknowledged full exit an "open"
	// answer is still suspected of being stale.
	exitSettleWindow = 15 * time.Second
)

// positionSettle bounds the re-reads. The zero value disables them.
type positionSettle struct {
	reads    int
	interval time.Duration
	sleep    func(context.Context, time.Duration) error
}

// positionSettleFor enables the re-reads for the real Demo host only. The
// simulated and loopback venues answer immediately and consistently.
func positionSettleFor(venue ExecutionVenue) positionSettle {
	v, ok := venue.(*DemoVenue)
	if !ok {
		return positionSettle{}
	}
	c, ok := v.reader.(*demo.Client)
	if !ok || c.IsLoopback() {
		return positionSettle{}
	}
	return positionSettle{reads: positionSettleReads, interval: positionSettleInterval, sleep: sleepContext}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// contradictsKnownFill reports whether a position read disagrees with a fill
// this engine has already been told about.
func (e *Engine) contradictsKnownFill(pos VenuePosition) bool {
	if pos.BaseQty <= 0 {
		return e.exposure.FilledBaseQty > 0
	}
	return e.exposure.FilledBaseQty <= 0 && !e.exitFilledUTC.IsZero() &&
		e.now().UTC().Sub(e.exitFilledUTC) < exitSettleWindow
}

// readPosition reads the position, repeating a read that contradicts a known
// fill. A failure or a cancellation while settling is an incomplete read, never
// a flat one.
func (e *Engine) readPosition(ctx context.Context) (VenuePosition, error) {
	pos, err := e.venue.Position(ctx)
	for i := 0; err == nil && i < e.settle.reads && e.contradictsKnownFill(pos); i++ {
		e.logf("position read (%.8f) contradicts a known fill; re-reading %d/%d", pos.BaseQty, i+1, e.settle.reads)
		if serr := e.settle.sleep(ctx, e.settle.interval); serr != nil {
			return VenuePosition{}, serr
		}
		pos, err = e.venue.Position(ctx)
	}
	return pos, err
}
