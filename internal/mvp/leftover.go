package mvp

import (
	"context"
	"strings"
	"time"

	"qtrs/internal/demo"
)

// LEFTOVER PROTECTION AFTER A VENUE-SIDE CLOSE (Demo session of 2026-12-22).
//
// When a stop or a take-profit triggers, or the position is closed by hand,
// Binance leaves the other protective order resting. Only the engine's own
// exit used to cancel it. Because flat is proven only when NO order is working,
// the slot then stayed occupied: no new entry and no session close, and the
// stale order could have acted on the next position.

// leftoverGrace is how long the account must stay flat before a resting stop
// is cancelled. Position reads can lag, and cancelling the stop of a position
// that is still open is the worse mistake.
const leftoverGrace = 20 * time.Second

// ownProtection reports whether this bot placed the order, judged by its id.
func ownProtection(o VenueOrder) bool {
	return strings.HasPrefix(o.ClientOrderID, "qtrs-") && demo.IsConditionalClientID(o.ClientOrderID)
}

// noteLeftovers is called with every COMPLETE exchange read.
func (e *Engine) noteLeftovers(r Reconciliation) {
	found := false
	if r.Position.BaseQty <= 0 {
		for _, o := range r.Protective {
			found = found || activeOrderStatus(o.Status) && ownProtection(o)
		}
	}
	switch {
	case !found:
		e.leftoverSince = time.Time{}
	case e.leftoverSince.IsZero():
		e.leftoverSince = r.AtUTC
	}
}

// clearLeftoverProtection cancels this bot's own protective orders once the
// account has been flat for leftoverGrace AND a fresh read still says so. An
// order it did not place is never touched. A failed cancel is retried on the
// next cycle; the slot stays occupied until flat is proven.
func (e *Engine) clearLeftoverProtection(ctx context.Context) {
	if e.leftoverSince.IsZero() || e.now().UTC().Sub(e.leftoverSince) < leftoverGrace ||
		e.exposure.State == SlotAmbiguous || e.identityBlocked {
		return
	}
	e.submitMu.Lock()
	defer e.submitMu.Unlock()
	r, err := e.Reconcile(ctx)
	if err != nil || r.Position.BaseQty > 0 || len(r.EntryOrders) > 0 {
		return
	}
	for _, o := range r.Protective {
		if !activeOrderStatus(o.Status) || !ownProtection(o) || e.cancelLatched(o) {
			continue
		}
		cerr := e.venue.CancelOrder(ctx, o.ClientOrderID)
		e.accounting.RecordOrderAttempt(true)
		if cerr != nil {
			e.latchCancelIfTerminal(ctx, o, cerr)
			e.logf("leftover protective order %s could not be cancelled: %v", o.ClientOrderID, cerr)
			continue
		}
		e.logf("cancelled leftover protective order %s: the position is flat", o.ClientOrderID)
	}
	if _, err := e.Reconcile(ctx); err != nil {
		e.logf("the exchange could not be re-read after cancelling leftover protection: %v", err)
	}
}

// releaseFinishedEntry ends the ambiguity of an entry the venue shows as
// FINISHED while the account is flat: it was filled and then closed by its
// stop, its take-profit or by hand while this process was not watching. A
// restart used to keep such an entry ambiguous for ever.
//
// The same evidence appears for a moment right after a fill, when the position
// read lags, so it must persist for leftoverGrace. The slot is not freed here:
// SlotClosing keeps it occupied until flat is PROVEN.
func (e *Engine) releaseFinishedEntry(r Reconciliation, o VenueOrder) {
	if r.Position.BaseQty > 0 || len(r.EntryOrders) > 0 || !terminalExitStatus[strings.ToUpper(o.Status)] {
		e.entryGoneSince = time.Time{}
		return
	}
	if e.entryGoneSince.IsZero() {
		e.entryGoneSince = r.AtUTC
	}
	if r.AtUTC.Sub(e.entryGoneSince) < leftoverGrace {
		return
	}
	e.entryGoneSince = time.Time{}
	e.logf("entry %s is %s and the account is flat: the position was closed outside this process",
		o.ClientOrderID, o.Status)
	if r.FlatProven {
		e.exposure = Exposure{State: SlotFree, Side: SideFlat}
		return
	}
	e.exposure.State = SlotClosing
}
