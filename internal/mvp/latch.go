package mvp

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// TERMINAL OUTCOMES ARE LATCHED ACROSS CYCLES (R2-D).
//
// r2 refused to resend a definitively rejected exit INSIDE one call, and then
// the next runtime cycle called Flatten again and sent the identical request.
// Every cycle repeated a request that was guaranteed to fail and consumed the
// order budget each time. A terminal answer is a fact about a request in a
// given exchange state, so it is remembered for exactly that state.
//
// A latch is keyed by the OPERATION and holds the exchange-observed
// FINGERPRINT the refusal was given for. The identical operation is not sent
// again while the fingerprint is unchanged. It is released only by an
// exchange-observed change (the position size or side moved, or the order the
// operation targeted is gone) or, for an exit, by the Owner pressing close;
// never by a timer and never by the decision loop. Each latch is persisted, so a restart does not forget it.

// Latch operations.
const (
	LatchExit    = "EXIT"
	LatchProtect = "PROTECT"
	// LatchCancelPrefix keys a CANCEL latch: "CANCEL:" + the target client id.
	// Its fingerprint is the target ORDER's observed state, not the exposure's
	// (R3-04: r3 resent a definitively refused cancel on every cycle).
	LatchCancelPrefix = "CANCEL:"
)

// orderFingerprint is the exchange-observed state a CANCEL latch is bound to.
func orderFingerprint(o VenueOrder) string {
	return fmt.Sprintf("%d|%s|%.8f|%.8f", o.OrderID, strings.ToUpper(o.Status), o.OrigBaseQty, o.FilledBaseQty)
}

// cancelLatched reports whether a definitive cancel refusal still binds this
// order in its current observed state.
func (e *Engine) cancelLatched(o VenueOrder) bool {
	l, ok := e.latch[LatchCancelPrefix+o.ClientOrderID]
	return ok && l.Fingerprint == orderFingerprint(o)
}

// latchCancelIfTerminal latches a cancel that the venue DEFINITIVELY refused.
// An unknown or retryable outcome is not latched: it may succeed next time.
func (e *Engine) latchCancelIfTerminal(ctx context.Context, o VenueOrder, cerr error) {
	if cerr == nil || ClassifyVenueError(cerr) != VenueDefinitiveReject {
		return
	}
	e.setLatchFP(ctx, LatchCancelPrefix+o.ClientOrderID, orderFingerprint(o), cerr.Error())
}

type latchEntry struct {
	Op          string
	Fingerprint string
	Reason      string
	AtUTC       time.Time
}

// LatchRecorder persists latch transitions. PGStore implements it.
type LatchRecorder interface {
	RecordLatch(ctx context.Context, intentID, op, state string, atUTC time.Time) error
}

// exposureFingerprint is the exchange-observed state a latch is bound to.
func (e *Engine) exposureFingerprint() string {
	return fmt.Sprintf("%s|%.8f", e.exposure.Side, e.exposure.FilledBaseQty)
}

// latched returns the latch for an operation when it still binds the current
// exchange state.
func (e *Engine) latched(op string) (latchEntry, bool) {
	l, ok := e.latch[op]
	if !ok || l.Fingerprint != e.exposureFingerprint() {
		return latchEntry{}, false
	}
	return l, true
}

func (e *Engine) setLatch(ctx context.Context, op, reason string) {
	e.setLatchFP(ctx, op, e.exposureFingerprint(), reason)
}

func (e *Engine) setLatchFP(ctx context.Context, op, fingerprint, reason string) {
	if e.latch == nil {
		e.latch = map[string]latchEntry{}
	}
	l := latchEntry{Op: op, Fingerprint: fingerprint, Reason: reason, AtUTC: e.now().UTC()}
	e.latch[op] = l
	e.logf("TERMINAL outcome latched for %s at %s: %s; it is not resent until the exchange state changes",
		op, l.Fingerprint, reason)
	if rec, ok := e.recorder.(LatchRecorder); ok {
		if err := rec.RecordLatch(ctx, e.exposure.IntentID, op, "LATCHED|"+l.Fingerprint, l.AtUTC); err != nil {
			e.auditFailure("latch")
		}
	}
}

// pruneLatches releases latches whose exchange state no longer holds. It runs
// only after a COMPLETE reconciliation: an incomplete read proves no change.
// An exposure latch is bound to the position; a CANCEL latch to its target
// order, and is released when that order is gone or its state changed.
func (e *Engine) pruneLatches(ctx context.Context, r Reconciliation) {
	fp := e.exposureFingerprint()
	seen := map[string]string{}
	for _, list := range [][]VenueOrder{r.EntryOrders, r.Orphans, r.Protective} {
		for _, o := range list {
			if o.ClientOrderID != "" {
				seen[o.ClientOrderID] = orderFingerprint(o)
			}
		}
	}
	for op, l := range e.latch {
		if id, isCancel := strings.CutPrefix(op, LatchCancelPrefix); isCancel {
			if now, ok := seen[id]; ok && now == l.Fingerprint {
				continue
			}
			fp := "ABSENT"
			if now, ok := seen[id]; ok {
				fp = now
			}
			delete(e.latch, op)
			e.logf("latch for %s released: the order changed from %s to %s", op, l.Fingerprint, fp)
			if rec, ok := e.recorder.(LatchRecorder); ok {
				if err := rec.RecordLatch(ctx, e.exposure.IntentID, op, "CLEARED|"+fp, e.now().UTC()); err != nil {
					e.auditFailure("latch")
				}
			}
			continue
		}
		if l.Fingerprint == fp {
			continue
		}
		delete(e.latch, op)
		e.logf("latch for %s released: the exchange state changed from %s to %s", op, l.Fingerprint, fp)
		if rec, ok := e.recorder.(LatchRecorder); ok {
			if err := rec.RecordLatch(ctx, e.exposure.IntentID, op, "CLEARED|"+fp, e.now().UTC()); err != nil {
				e.auditFailure("latch")
			}
		}
	}
}

// releaseExitLatch allows ONE new exit after the Owner explicitly pressed the
// close button. The decision loop never calls it. A new definitive refusal
// latches again.
func (e *Engine) releaseExitLatch(ctx context.Context) {
	l, ok := e.latched(LatchExit)
	if !ok {
		return
	}
	delete(e.latch, LatchExit)
	e.logf("latch for %s at %s released: the Owner pressed close (%s)", LatchExit, l.Fingerprint, l.Reason)
	if rec, ok := e.recorder.(LatchRecorder); ok {
		if err := rec.RecordLatch(ctx, e.exposure.IntentID, LatchExit, "CLEARED|"+l.Fingerprint, e.now().UTC()); err != nil {
			e.auditFailure("latch")
		}
	}
}

// RestoreLatch installs a persisted latch at restart.
func (e *Engine) RestoreLatch(op, fingerprint, reason string, at time.Time) {
	if e.latch == nil {
		e.latch = map[string]latchEntry{}
	}
	e.latch[op] = latchEntry{Op: op, Fingerprint: fingerprint, Reason: reason, AtUTC: at}
}

// Latches reports the active latches, for /status and the trace.
func (e *Engine) Latches() []string {
	out := make([]string, 0, len(e.latch))
	for op, l := range e.latch {
		out = append(out, fmt.Sprintf("%s@%s", op, l.Fingerprint))
	}
	return out
}

// protectionClientIDs derives the stable client ids of one protective
// placement. The first placement keeps the r1/r2 "-stop"/"-tp" ids; every
// later one (a top-up for a grown position, or a re-placement) carries a
// sequence so it never collides with an order that may still rest.
func protectionClientIDs(in Intent) (stop, tp string) {
	if in.ProtectionSeq <= 0 {
		return in.ClientOrderID + "-stop", in.ClientOrderID + "-tp"
	}
	n := strconv.Itoa(in.ProtectionSeq)
	return in.ClientOrderID + "-s" + n, in.ClientOrderID + "-t" + n
}

// protectionSeqOf parses the sequence back out of a protective client id, -1
// when the id is not a protective id of entry.
func protectionSeqOf(entry, id string) int {
	switch {
	case entry == "" || !strings.HasPrefix(id, entry+"-"):
		return -1
	case id == entry+"-stop" || id == entry+"-tp":
		return 0
	}
	rest := strings.TrimPrefix(id, entry+"-")
	if len(rest) < 2 || (rest[0] != 's' && rest[0] != 't') {
		return -1
	}
	n, err := strconv.Atoi(rest[1:])
	if err != nil || n < 1 {
		return -1
	}
	return n
}

// noteProtectionID raises the sequence floor past an id already used.
func (e *Engine) noteProtectionID(id string) {
	if n := protectionSeqOf(e.exposure.ClientID, id); n >= 0 && n+1 > e.protSeq {
		e.protSeq = n + 1
	}
}
