package mvp

import (
	"context"
	"fmt"
	"strings"
)

// RESTART RECOVERY OF NON-ENTRY OPERATIONS (R2-D).
//
// r2 recovered only entry intents. An exit, protective placement or cancel
// whose outcome was UNKNOWN when the process died was forgotten, so the new
// process could send a second exit for a position the first one had already
// closed. r3 recovers each such operation, blocks new entries while any of
// them is unresolved, and resolves each one only from exchange evidence:
//
//   - EXIT: a lookup of its client id. A terminal order or the venue's proven
//     "does not exist" resolves it; an active order or a failed lookup does not.
//     Until it resolves, the DemoVenue's pending-exit guard refuses a new exit.
//   - PROTECTION and CANCEL: a COMPLETE reconciliation (position + standard +
//     conditional). After it, whatever rests is known and whatever does not is
//     not resting; protection is then re-derived from the measured coverage.
//
// Each resolution is RECORDED as the family's *_ACK with status RESOLVED_*, so
// the next restart does not recover it again.

// SetRecoveredOperations installs the unresolved non-entry operations read at
// restart.
func (e *Engine) SetRecoveredOperations(ops []UnresolvedIntent) {
	e.recovered = append([]UnresolvedIntent(nil), ops...)
	if len(ops) > 0 {
		e.readIncomplete = true
	}
}

// RecoveredOperations reports what is still unresolved, for /status.
func (e *Engine) RecoveredOperations() []string {
	out := make([]string, 0, len(e.recovered))
	for _, u := range e.recovered {
		out = append(out, u.Operation+":"+u.ClientOrderID)
	}
	return out
}

// resolveRecovered runs after a COMPLETE reconciliation only.
func (e *Engine) resolveRecovered(ctx context.Context) {
	if len(e.recovered) == 0 {
		return
	}
	keep := e.recovered[:0]
	for _, u := range e.recovered {
		status, ok := e.resolveOne(ctx, u)
		if !ok {
			keep = append(keep, u)
			continue
		}
		e.logf("recovered %s %s resolved: %s", u.Operation, u.ClientOrderID, status)
		if u.Operation == OpExit {
			// The venue's own pending-exit guard held the same unknown exit; the
			// engine has now resolved it from exchange evidence (R3-03).
			if g, ok := e.venue.(interface{ releasePendingExit(string) }); ok {
				g.releasePendingExit(u.ClientOrderID)
			}
		}
		if pg, isPG := e.recorder.(*PGStore); isPG {
			if err := pg.recordOrderEvent(ctx, u.IntentID, u.ClientOrderID, u.Operation+"_ACK", status,
				nil, nil, e.now().UTC()); err != nil {
				// Not recorded means a restart would recover it again, which is the
				// safe direction; the audit failure is still surfaced.
				e.auditFailure("recovery-resolution")
			}
		}
	}
	e.recovered = keep
}

// terminalExitStatus is the strict terminal enum that resolves a recovered
// exit. An empty, active or unrecognised status does not.
var terminalExitStatus = map[string]bool{"FILLED": true, "CANCELED": true, "REJECTED": true,
	"EXPIRED": true, "EXPIRED_IN_MATCH": true}

func (e *Engine) resolveOne(ctx context.Context, u UnresolvedIntent) (string, bool) {
	switch u.Operation {
	case OpProtection, OpCancel:
		return "RESOLVED_RECONCILED", true
	case OpExit:
		lk, ok := e.venue.(VenueOrderLookup)
		if !ok {
			return "", false
		}
		o, found, err := lk.OrderByClientID(ctx, u.ClientOrderID)
		if err != nil {
			return "", false
		}
		if !found {
			return "RESOLVED_ABSENT", true
		}
		st := strings.ToUpper(strings.TrimSpace(o.Status))
		if o.ClientOrderID != u.ClientOrderID || !terminalExitStatus[st] {
			// Only a strict terminal answer about THIS order resolves it (R3-05).
			return "", false
		}
		return "RESOLVED_" + st, true
	}
	return "", false
}

// recoveredBlocker is the gate blocker while anything recovered is unresolved.
func (e *Engine) recoveredBlocker() string {
	if len(e.recovered) == 0 {
		return ""
	}
	return fmt.Sprintf("%d operation(s) from before the restart have an unknown outcome (%s); no entry "+
		"is admitted until each is resolved from the exchange", len(e.recovered),
		strings.Join(e.RecoveredOperations(), ", "))
}
