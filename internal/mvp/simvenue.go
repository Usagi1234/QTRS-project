package mvp

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// SimVenue is a deterministic, in-memory execution venue.
//
// It exists so the whole entry → protection → management → exit sequence, and
// every failure race the review amendments call out, can be exercised without
// sending anything anywhere. It has NO network access of any kind: there is no
// http.Client, no socket and no host in this file. It is therefore safe to
// compile into the production binary, where the `simulate` subcommand uses it;
// the real-order path remains RefusingVenue.
//
// Behaviour is scripted rather than random, so a test asserts an exact
// exchange state rather than a probability.
type SimVenue struct {
	beforeEntry func(Intent) error // optional rehearsal admission, before any simulated effect
	history     map[string]VenueOrder
	mu          sync.Mutex

	// EntryBehaviour is consumed one element per SubmitEntry call. When it runs
	// out, the last element repeats. An empty script means FillFull.
	EntryBehaviour []SimBehaviour
	// ProtectionBehaviour is consumed the same way per SubmitProtection call.
	ProtectionBehaviour []SimBehaviour
	// CloseBehaviour is consumed the same way per ClosePosition call.
	CloseBehaviour []SimBehaviour
	// ReadFailures, when non-empty, is consumed one element per read call
	// (Position, OpenOrders and ConditionalOrders each consume one). A non-nil
	// element makes that read fail, which is how a failed reconciliation is
	// exercised.
	ReadFailures []error
	// AutoCancelProtectionOnFlat makes the simulator retire reduce-only orders
	// when the position reaches flat. It defaults to FALSE, because whether a
	// venue does this is an ASSUMPTION this task has not verified, and the
	// unsafe direction is to assume it does.
	AutoCancelProtectionOnFlat bool

	entryCalls      int
	protectionCalls int
	closeCalls      int
	readCalls       int

	// Calls records every mutating call in order, so a test can prove that a
	// resend did NOT happen.
	Calls []string

	position VenuePosition
	orders   map[string]*VenueOrder
	nextID   int64
}

// SimBehaviour scripts one venue call.
type SimBehaviour struct {
	// Outcome decides what the venue does.
	Outcome SimOutcome
	// FillFraction is used by SimPartialFill: 0 < FillFraction < 1.
	FillFraction float64
	// Price is the fill price. Zero means the intent's reference price.
	Price float64
	// Err is returned for SimReject. A nil Err yields a generic rejection.
	Err error
}

// SimOutcome enumerates the scripted venue outcomes.
type SimOutcome string

const (
	// SimFillFull fills the whole quantity immediately.
	SimFillFull SimOutcome = "FILL_FULL"
	// SimPartialFill fills part of the quantity and leaves the rest resting.
	SimPartialFill SimOutcome = "PARTIAL_FILL"
	// SimResting accepts the order with no fill at all.
	SimResting SimOutcome = "RESTING"
	// SimReject proves the venue refused: nothing was placed.
	SimReject SimOutcome = "REJECT"
	// SimUnknownAckApplied returns an UNKNOWN acknowledgement even though the
	// order WAS applied. This is the dangerous case: the caller must reconcile
	// and must not resend.
	SimUnknownAckApplied SimOutcome = "UNKNOWN_ACK_APPLIED"
	// SimUnknownAckLost returns an UNKNOWN acknowledgement for an order that
	// was NOT applied.
	SimUnknownAckLost SimOutcome = "UNKNOWN_ACK_LOST"
	// SimAckThenCancelled applies the order, acknowledges it, and then removes
	// it behind the caller's back, as a venue-side cancellation would.
	SimAckThenCancelled SimOutcome = "ACK_THEN_CANCELLED"
)

// NewSimVenue builds an empty simulated venue, flat and with no orders.
func NewSimVenue() *SimVenue {
	return &SimVenue{orders: map[string]*VenueOrder{}, nextID: 1000, position: VenuePosition{Side: SideFlat}}
}

func pick(script []SimBehaviour, n int) SimBehaviour {
	if len(script) == 0 {
		return SimBehaviour{Outcome: SimFillFull}
	}
	if n >= len(script) {
		return script[len(script)-1]
	}
	return script[n]
}

func (v *SimVenue) readFail() error {
	if len(v.ReadFailures) == 0 {
		return nil
	}
	i := v.readCalls
	v.readCalls++
	if i >= len(v.ReadFailures) {
		return nil
	}
	return v.ReadFailures[i]
}

// SeedPosition installs exposure directly, which is how a restart-with-exposure
// scenario begins.
func (v *SimVenue) SeedPosition(side Side, qty, entryPrice float64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.position = VenuePosition{Side: side, BaseQty: qty, EntryPrice: entryPrice}
}

// SeedOrder installs a resting order directly, which is how an orphan order is
// placed into the scenario.
func (v *SimVenue) SeedOrder(o VenueOrder) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if o.OrderID == 0 {
		o.OrderID = v.nextID
		v.nextID++
	}
	cp := o
	v.orders[o.ClientOrderID] = &cp
}

// RemoveOrder deletes a resting order behind the caller's back, as a venue-side
// cancellation or expiry would.
func (v *SimVenue) RemoveOrder(clientOrderID string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if o := v.orders[clientOrderID]; o != nil {
		if v.history == nil {
			v.history = map[string]VenueOrder{}
		}
		o.Status = "CANCELED"
		v.history[clientOrderID] = *o
	}
	delete(v.orders, clientOrderID)
}

// FillMore increases the filled quantity of a resting entry order and the
// position with it. This is the partial-fill-to-stop race: protection that was
// sized for the earlier fill no longer covers the position.
func (v *SimVenue) FillMore(clientOrderID string, qty, price float64) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	o, ok := v.orders[clientOrderID]
	if !ok {
		return fmt.Errorf("sim: no resting order %q", clientOrderID)
	}
	remaining := o.OrigBaseQty - o.FilledBaseQty
	if qty > remaining {
		qty = remaining
	}
	if o.ReduceOnly {
		if qty <= 0 || o.Side == v.position.Side || qty > v.position.BaseQty {
			return ErrReconcileRequired
		}
		v.position.BaseQty = roundTo(v.position.BaseQty-qty, 1e-8)
		if v.position.BaseQty == 0 {
			v.position = VenuePosition{Side: SideFlat}
		}
		o.Status = "PARTIALLY_FILLED"
	} else {
		v.applyFill(o.Side, qty, price)
	}
	o.FilledBaseQty += qty
	if o.FilledBaseQty >= o.OrigBaseQty {
		o.Status = "FILLED"
		if v.history == nil {
			v.history = map[string]VenueOrder{}
		}
		v.history[clientOrderID] = *o
	}
	if o.FilledBaseQty >= o.OrigBaseQty {
		delete(v.orders, clientOrderID)
	}
	return nil
}

// applyFill moves the position. The caller holds the lock.
func (v *SimVenue) applyFill(side Side, qty, price float64) {
	if qty <= 0 {
		return
	}
	if v.position.BaseQty <= 0 {
		v.position = VenuePosition{Side: side, BaseQty: qty, EntryPrice: price}
		return
	}
	total := v.position.BaseQty + qty
	v.position.EntryPrice = (v.position.EntryPrice*v.position.BaseQty + price*qty) / total
	v.position.BaseQty = total
}

// SubmitEntry places a scripted entry order.
func (v *SimVenue) SubmitEntry(_ context.Context, in Intent) (OrderAck, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.beforeEntry != nil {
		if err := v.beforeEntry(in); err != nil {
			return OrderAck{}, err
		}
	}
	b := pick(v.EntryBehaviour, v.entryCalls)
	v.entryCalls++
	v.Calls = append(v.Calls, "SubmitEntry:"+in.ClientOrderID)

	price := b.Price
	if price <= 0 {
		price = in.ReferencePx
	}
	place := func() (OrderAck, float64) {
		filled := 0.0
		switch b.Outcome {
		case SimFillFull, SimUnknownAckApplied, SimAckThenCancelled:
			filled = in.BaseQty
		case SimPartialFill:
			filled = in.BaseQty * b.FillFraction
		}
		id := v.nextID
		v.nextID++
		if filled < in.BaseQty {
			v.orders[in.ClientOrderID] = &VenueOrder{
				OrderID: id, ClientOrderID: in.ClientOrderID, Side: in.Side, Type: "LIMIT",
				Status: "NEW", OrigBaseQty: in.BaseQty, FilledBaseQty: filled,
			}
		}
		if v.history == nil {
			v.history = map[string]VenueOrder{}
		}
		v.history[in.ClientOrderID] = VenueOrder{OrderID: id, ClientOrderID: in.ClientOrderID, Status: "FILLED", Side: in.Side, OrigBaseQty: in.BaseQty, FilledBaseQty: filled}
		v.applyFill(in.Side, filled, price)
		return OrderAck{OrderID: id, ClientOrderID: in.ClientOrderID, Status: "NEW",
			FilledBaseQty: filled, AvgPrice: price}, filled
	}

	switch b.Outcome {
	case SimReject:
		if b.Err != nil {
			return OrderAck{}, b.Err
		}
		return OrderAck{}, errors.New("sim: the venue rejected the entry")
	case SimUnknownAckLost:
		return OrderAck{}, ErrUnknownAck
	case SimUnknownAckApplied:
		place()
		return OrderAck{}, ErrUnknownAck
	case SimAckThenCancelled:
		ack, _ := place()
		delete(v.orders, in.ClientOrderID)
		return ack, nil
	default:
		ack, _ := place()
		return ack, nil
	}
}

// SubmitProtection places scripted native protection, reduce-only, sized for
// the quantity the caller says is actually filled.
func (v *SimVenue) SubmitProtection(_ context.Context, in Intent, filledBaseQty float64) (OrderAck, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	b := pick(v.ProtectionBehaviour, v.protectionCalls)
	v.protectionCalls++
	v.Calls = append(v.Calls, fmt.Sprintf("SubmitProtection:%s:%.8f", in.ClientOrderID, filledBaseQty))

	cid, _ := protectionClientIDs(in)
	place := func() OrderAck {
		id := v.nextID
		v.nextID++
		// A protective stop sits on the opposite side and is reduce-only.
		side := SideShort
		if in.Side == SideShort {
			side = SideLong
		}
		v.orders[cid] = &VenueOrder{
			OrderID: id, ClientOrderID: cid, Side: side, Type: "STOP_MARKET", Status: "NEW",
			StopPrice: in.StopPrice, OrigBaseQty: filledBaseQty, ReduceOnly: true, Conditional: true,
		}
		return OrderAck{OrderID: id, ClientOrderID: cid, Status: "NEW"}
	}
	switch b.Outcome {
	case SimReject:
		if b.Err != nil {
			return OrderAck{}, b.Err
		}
		return OrderAck{}, errors.New("sim: the venue rejected the protective order")
	case SimUnknownAckLost:
		return OrderAck{}, ErrUnknownAck
	case SimUnknownAckApplied:
		place()
		return OrderAck{}, ErrUnknownAck
	case SimAckThenCancelled:
		ack := place()
		delete(v.orders, cid)
		return ack, nil
	default:
		return place(), nil
	}
}

// CancelOrder removes a resting order.
func (v *SimVenue) CancelOrder(_ context.Context, clientOrderID string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.Calls = append(v.Calls, "CancelOrder:"+clientOrderID)
	if _, ok := v.orders[clientOrderID]; !ok {
		return fmt.Errorf("sim: no order %q to cancel", clientOrderID)
	}
	delete(v.orders, clientOrderID)
	return nil
}

// ClosePosition reduces the position, as the deterministic emergency exit does.
func (v *SimVenue) ClosePosition(_ context.Context, side Side, baseQty float64) (OrderAck, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	b := pick(v.CloseBehaviour, v.closeCalls)
	v.closeCalls++
	v.Calls = append(v.Calls, fmt.Sprintf("ClosePosition:%s:%.8f", side, baseQty))

	reduce := func(qty float64) OrderAck {
		if qty > v.position.BaseQty {
			qty = v.position.BaseQty
		}
		entry, posSide := v.position.EntryPrice, v.position.Side
		v.position.BaseQty -= qty
		if v.position.BaseQty <= 1e-12 {
			v.position = VenuePosition{Side: SideFlat}
			// PROTECTIVE ORDERS ARE NOT RETIRED HERE.
			//
			// r1's simulator deleted every reduce-only order when the position
			// reached flat, which assumed venue behaviour that was never
			// verified. A reduce-only quantity order can survive a flat position
			// on a real venue and then act on the NEXT one. The simulator now
			// leaves them, so the engine has to cancel them explicitly and prove
			// the result — which is what a real venue requires.
			if v.AutoCancelProtectionOnFlat {
				for cid, o := range v.orders {
					if o.ReduceOnly || o.ClosePosition {
						delete(v.orders, cid)
					}
				}
			}
		}
		id := v.nextID
		v.nextID++
		price := b.Price
		if price <= 0 {
			price = entry
		}
		// A deterministic realized figure and fee, so the accounting path can be
		// exercised offline. These are simulated numbers and no profit claim.
		realized := 0.0
		if entry > 0 && price > 0 {
			switch posSide {
			case SideLong:
				realized = (price - entry) * qty
			case SideShort:
				realized = (entry - price) * qty
			}
		}
		cid := fmt.Sprintf("sim-close-%d", id)
		if v.history == nil {
			v.history = map[string]VenueOrder{}
		}
		status := "FILLED"
		if qty < baseQty {
			status = "EXPIRED"
		}
		v.history[cid] = VenueOrder{OrderID: id, ClientOrderID: cid, Side: closingSideFor(side), Type: "MARKET", OrigBaseQty: baseQty, FilledBaseQty: qty, ReduceOnly: true, Status: status}
		return OrderAck{OrderID: id, ClientOrderID: cid, Status: status, FilledBaseQty: qty, AvgPrice: price,
			RealizedQuote: realized, FeeQuote: price * qty * 0.0004}
	}
	switch b.Outcome {
	case SimReject:
		if b.Err != nil {
			return OrderAck{}, b.Err
		}
		return OrderAck{}, errors.New("sim: the venue rejected the close")
	case SimUnknownAckLost:
		id := v.nextID
		v.nextID++
		return OrderAck{ClientOrderID: fmt.Sprintf("sim-close-%d", id)}, ErrUnknownAck
	case SimUnknownAckApplied:
		qty := baseQty
		if b.FillFraction > 0 && b.FillFraction < 1 {
			qty *= b.FillFraction
		}
		a := reduce(qty)
		return OrderAck{ClientOrderID: a.ClientOrderID}, ErrUnknownAck
	case SimPartialFill:
		f := b.FillFraction
		if f <= 0 || f >= 1 {
			f = 0.5
		}
		return reduce(baseQty * f), nil
	default:
		return reduce(baseQty), nil
	}
}

// OpenOrders is the STANDARD open-order source. It returns every working order
// the venue publishes there, as the USDⓈ-M endpoint does.
func (v *SimVenue) OpenOrders(context.Context) ([]VenueOrder, error) {
	return v.snapshotOrders(func(VenueOrder) bool { return true })
}

// ConditionalOrders is the CONDITIONAL source, read as its own call. A caller
// that reads only OpenOrders must not be able to claim it saw this source.
func (v *SimVenue) ConditionalOrders(context.Context) ([]VenueOrder, error) {
	return v.snapshotOrders(func(o VenueOrder) bool { return o.Conditional })
}

func (v *SimVenue) snapshotOrders(keep func(VenueOrder) bool) ([]VenueOrder, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.readFail(); err != nil {
		return nil, err
	}
	out := make([]VenueOrder, 0, len(v.orders))
	for _, o := range v.orders {
		if keep(*o) {
			out = append(out, *o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ClientOrderID < out[j].ClientOrderID })
	return out, nil
}

// Position returns the current exposure.
func (v *SimVenue) Position(context.Context) (VenuePosition, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.readFail(); err != nil {
		return VenuePosition{}, err
	}
	p := v.position
	if p.BaseQty <= 0 {
		p.Side = SideFlat
	}
	return p, nil
}

// State renders the exact exchange state, for an assertion that is about the
// venue and not about the engine's own belief.
func (v *SimVenue) State() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	ids := make([]string, 0, len(v.orders))
	for cid, o := range v.orders {
		ids = append(ids, fmt.Sprintf("%s(%s,orig=%.8f,filled=%.8f,reduceOnly=%t)",
			cid, o.Type, o.OrigBaseQty, o.FilledBaseQty, o.ReduceOnly))
	}
	sort.Strings(ids)
	return fmt.Sprintf("position=%s/%.8f@%.2f orders=[%s]",
		v.position.Side, v.position.BaseQty, v.position.EntryPrice, strings.Join(ids, " "))
}

// MutatingCalls returns the ordered mutating-call trace.
func (v *SimVenue) MutatingCalls() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string{}, v.Calls...)
}

var _ ExecutionVenue = (*SimVenue)(nil)

// OrderByClientID also sees completed entries. In this synchronous simulator
// absence is definitive, unlike an eventually consistent remote read.
func (v *SimVenue) OrderByClientID(_ context.Context, id string) (VenueOrder, bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if o := v.orders[id]; o != nil {
		return *o, true, nil
	}
	o, ok := v.history[id]
	return o, ok, nil
}
