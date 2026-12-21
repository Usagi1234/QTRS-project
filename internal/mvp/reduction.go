package mvp

import (
	"context"
	"strings"
	"time"
)

// A submission identifies a candidate, never a fill. Only a matched venue
// lookup contributes cumulative executed quantity. Recompute from scratch
// on each reconciliation so replays cannot subtract the same fill twice.
type reductionRef struct {
	family    string
	requested Dec
	orderID   int64
	confirmed Dec
}

const maxReductionRefs = 32

func (e *Engine) reductionEvent(ctx context.Context, id, kind, status string, orderID int64, qty Dec) {
	parent := e.persistedIntent
	if parent.IntentID == "" || parent.IntentID != e.exposure.IntentID || parent.ClientOrderID == "" {
		e.auditFailure("unbound reduction")
		return
	}
	family, _, _ := strings.Cut(kind, "_")
	if strings.HasSuffix(kind, "_SUBMITTED") {
		if e.reductions == nil {
			e.reductions = make(map[string]reductionRef)
		}
		if _, exists := e.reductions[id]; exists || id == "" || len(e.reductions) >= maxReductionRefs || qty.Sign() <= 0 {
			e.reductionConflict = true
		} else {
			e.reductions[id] = reductionRef{family: family, requested: qty}
		}
		status = "REDUCE:" + qty.String()
	} else if ref, ok := e.reductions[id]; ok && ref.family == family {
		if orderID > 0 {
			ref.orderID = orderID
			ref.confirmed = qty
		}
		e.reductions[id] = ref
	}
	if db, ok := e.recorder.(*PGStore); ok {
		var oid, filled any
		if orderID > 0 {
			oid = orderID
			filled = qty.String()
		}
		if err := db.exec(ctx, `INSERT INTO demo_order_events
 (intent_id,client_order_id,kind,status,venue_order_id,filled_base_quantity,at_utc)
 VALUES ($1,$2,$3,$4,$5,$6,$7)`, parent.IntentID, id, kind, status, oid, filled, e.now().UTC()); err != nil {
			e.auditFailure(kind)
		}
	}
}

// The simulator returns the submitted identity even on a lost response.
// Production records the request before sending through DemoVenue.send.
func (e *Engine) simReduction(ctx context.Context, family string, requested float64, ack OrderAck, err error) {
	if _, ok := e.venue.(*SimVenue); !ok || ack.ClientOrderID == "" || e.persistedIntent.IntentID == "" {
		return
	}
	q, qerr := DecFromFloat(requested, "requested")
	fill, ferr := DecFromFloat(ack.FilledBaseQty, "executed")
	if qerr != nil || ferr != nil {
		e.reductionConflict = true
		return
	}
	e.reductionEvent(ctx, ack.ClientOrderID, family+"_SUBMITTED", "", 0, q)
	if err != nil {
		e.reductionEvent(ctx, ack.ClientOrderID, family+"_ACK_UNKNOWN", "UNKNOWN", 0, DecZero)
		return
	}
	e.reductionEvent(ctx, ack.ClientOrderID, family+"_ACK", ack.Status, ack.OrderID, fill)
}

func (e *Engine) restoreReductions(ctx context.Context, db *PGStore, in Intent) error {
	var low, high int64
	err := db.db.QueryRow(ctx, `SELECT COALESCE(min(venue_order_id),0),COALESCE(max(venue_order_id),0)
 FROM (SELECT venue_order_id FROM demo_order_events WHERE kind='ENTRY_ACK' AND client_order_id=$1
 UNION ALL SELECT venue_order_id FROM demo_position_episodes WHERE intent_id=$2 AND session_id=$3 AND client_order_id=$1 AND symbol=$4) AS ids`, in.ClientOrderID, in.IntentID, in.SessionID, in.Symbol).Scan(&low, &high)
	if err != nil {
		return err
	}
	if low != high || low < 0 {
		return ErrConfigInvalid
	}
	e.entryOrderID = low
	// Client IDs alone are insufficient. Select submissions through the exact
	// recovered parent and reject duplicates or contradictory acknowledgements.
	rows, err := db.db.Query(ctx, `SELECT a.client_order_id,a.kind,coalesce(a.status,''),coalesce(a.venue_order_id,0),coalesce(a.filled_base_quantity::text,'0')
 FROM demo_order_events a JOIN demo_entry_intents i ON a.intent_id=i.intent_id
 WHERE i.intent_id=$1 AND i.session_id=$2 AND i.symbol=$3 AND i.client_order_id=$4
 AND a.kind IN ('EXIT_SUBMITTED','EXIT_ACK','PROTECTION_SUBMITTED','PROTECTION_ACK')
 ORDER BY a.event_id LIMIT 97`, in.IntentID, in.SessionID, in.Symbol, in.ClientOrderID)
	if err != nil {
		return err
	}
	defer rows.Close()
	refs := make(map[string]reductionRef)
	n := 0
	for rows.Next() {
		var id, kind, status, filled string
		var oid int64
		if err := rows.Scan(&id, &kind, &status, &oid, &filled); err != nil {
			return err
		}
		n++
		if n > 3*maxReductionRefs || id == "" {
			return ErrConfigInvalid
		}
		family, _, _ := strings.Cut(kind, "_")
		ref, exists := refs[id]
		if strings.HasSuffix(kind, "_SUBMITTED") {
			if exists || len(refs) >= maxReductionRefs {
				return ErrConfigInvalid
			}
			ref.family = family
			if raw, ok := strings.CutPrefix(status, "REDUCE:"); ok {
				ref.requested, err = ParseDec(raw)
				if err != nil || ref.requested.Sign() <= 0 {
					return ErrConfigInvalid
				}
			}
		} else {
			if !exists {
				continue
			}
			if family != ref.family {
				return ErrConfigInvalid
			}
			if oid > 0 {
				f, err := ParseDec(trimNumeric(filled))
				if err != nil || f.Cmp(ref.confirmed) < 0 || ref.orderID != 0 && ref.orderID != oid {
					return ErrConfigInvalid
				}
				ref.orderID, ref.confirmed = oid, f
			}
		}
		refs[id] = ref
	}
	if err := rows.Err(); err != nil {
		return err
	}
	e.reductions = refs
	return nil
}

func (e *Engine) verifiedRemainder(ctx context.Context, lookup VenueOrderLookup, entry VenueOrder, x Exposure) bool {
	if e.entryOrderID != 0 && entry.OrderID != e.entryOrderID || e.reductionConflict || len(e.reductions) > maxReductionRefs || x.FilledBaseQty <= 0 || entry.FilledBaseQty > entry.OrigBaseQty {
		return false
	}
	e.entryOrderID = entry.OrderID
	remaining, err := DecFromFloat(entry.FilledBaseQty, "entry")
	if err != nil || remaining.Sign() <= 0 {
		return false
	}
	live, err := DecFromFloat(x.FilledBaseQty, "position")
	if err != nil || live.Sign() <= 0 || live.Cmp(remaining) > 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	seen := map[int64]bool{entry.OrderID: true}
	for _, family := range []string{OpExit, OpProtection} {
		for id, ref := range e.reductions {
			if ref.family != family {
				continue
			}
			o, found, err := lookup.OrderByClientID(ctx, id)
			if err != nil {
				return false
			}
			if !found {
				// A vanished protective order without an attributed fill cannot
				// explain a reduction. A missing exit remains uncertain.
				if family == OpProtection && ref.confirmed.IsZero() {
					continue
				}
				return false
			}
			if o.OrderID <= 0 || o.ClientOrderID != id || o.Side != closingSideFor(x.Side) || !o.ReduceOnly || o.ClosePosition || ref.orderID != 0 && ref.orderID != o.OrderID {
				return false
			}
			orig, oe := DecFromFloat(o.OrigBaseQty, "order")
			executed, fe := DecFromFloat(o.FilledBaseQty, "executed")
			if oe != nil || fe != nil || orig.Sign() <= 0 || orig.Cmp(e.persistedIntent.QtyExact) > 0 || !ref.requested.IsZero() && orig.Cmp(ref.requested) != 0 || executed.Cmp(ref.confirmed) < 0 || executed.Cmp(orig) > 0 {
				return false
			}
			if family == OpExit {
				if o.Type != "MARKET" || !terminalExitStatus[o.Status] {
					return false
				}
			} else if protectionSeqOf(entry.ClientOrderID, id) < 0 || !o.Conditional || o.Type != "STOP_MARKET" && o.Type != "TAKE_PROFIT_MARKET" {
				return false
			}
			if executed.Sign() > 0 {
				if !terminalExitStatus[o.Status] && o.Status != "PARTIALLY_FILLED" || o.Status == "REJECTED" {
					return false
				}
				key := o.OrderID
				if o.ExecutionID > 0 {
					key = o.ExecutionID
				}
				if seen[key] {
					return false
				}
				seen[key] = true
				remaining, err = remaining.Sub(executed)
				if err != nil || remaining.Cmp(live) < 0 {
					return false
				}
			}
			ref.orderID, ref.confirmed = o.OrderID, executed
			e.reductions[id] = ref
		}
	}
	if remaining.Cmp(live) != 0 {
		return false
	}
	if v, ok := e.venue.(*DemoVenue); ok && v.pendingExit != "" {
		if ref, known := e.reductions[v.pendingExit]; !known || ref.family != OpExit {
			return false
		}
		v.releasePendingExit(v.pendingExit)
	}
	return true
}
