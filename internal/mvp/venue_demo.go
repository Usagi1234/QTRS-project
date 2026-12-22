package mvp

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"qtrs/internal/demo"
	"qtrs/internal/market"
)

// The DEMO EXECUTION VENUE adapter (DMVP-01).
//
// This is the bridge between the engine's ExecutionVenue port and the real
// signed Demo order client. It is the piece r1 replaced with RefusingVenue,
// which refused READS as well — so nothing in the build could even observe the
// account, let alone reconcile it.
//
// The division of trust here is deliberate:
//
//   - READS are always available. Reconciliation, protection verification and
//     resolving an uncertain send must work whether or not ordering is on.
//   - WRITES are refused by the order client unless two independent switches
//     are both on, and this adapter does not and cannot override that.
//   - The venue's own typed error codes are translated into the engine's
//     typed outcomes, so "the venue refused" and "we do not know" stay
//     different facts all the way up.

// DemoReader is the read side this adapter needs. *demo.Client satisfies it.
type DemoReader interface {
	OpenAlgoOrders(context.Context, string) ([]demo.OpenOrder, error)
	Positions(ctx context.Context, symbol string) ([]demo.Position, error)
	OpenOrders(ctx context.Context, symbol string) ([]demo.OpenOrder, error)
}

// DemoOrderer is the order side. *demo.OrderClient satisfies it.
type DemoOrderer interface {
	PlaceOrder(ctx context.Context, r demo.OrderRequest) (demo.OrderReport, error)
	CancelOrder(ctx context.Context, clientOrderID string) (demo.OrderReport, error)
	OrderByClientID(ctx context.Context, clientOrderID string) (demo.OrderReport, bool, error)
	Income(ctx context.Context, since time.Time, limit int) ([]demo.IncomeEntry, error)
	Activation() demo.Activation
}

// DemoFamilyCanceller is the optional order-side method that cancels on an
// explicitly chosen endpoint family. *demo.OrderClient satisfies it.
type DemoFamilyCanceller interface {
	CancelOrderFamily(ctx context.Context, clientOrderID string, conditional bool) (demo.OrderReport, error)
}

// The engine's own client-id grammar. An id that matches one of these has a
// family that is known without any read (R3-02).
var (
	ownConditionalID = regexp.MustCompile(`^qtrs-(long|short)-[0-9]+-(stop|tp|s[0-9]+|t[0-9]+)$`)
	ownStandardID    = regexp.MustCompile(`^qtrs-(long|short|exit)-[0-9]+$`)
)

// DemoVenue implements ExecutionVenue, VenueIncome and VenueOrderLookup over
// the Demo plane.
type DemoVenue struct {
	reducing    func(context.Context, string, string, string, int64, Dec)
	trial       *trialBook
	event       func(context.Context, string, string, string)
	pendingExit string
	// familyMu guards families: the endpoint family (true = conditional) of
	// every order id this adapter placed or read in a venue book.
	familyMu       sync.Mutex
	families       map[string]bool
	incomeRecorder func(context.Context, IncomeRecord) error
	reader         DemoReader
	orderer        DemoOrderer
	symbol         string

	// WorkingType is the trigger reference for conditional orders. MARK_PRICE
	// is used because a stop on the last traded price can be triggered by a
	// single thin print.
	WorkingType string
	// Mutations counts mutating calls this adapter actually issued.
	Mutations int
	// TakeProfitFailures counts take-profit placements that failed while the
	// hard stop succeeded. A failure that is only mentioned in a comment is not
	// reported; this is the number a status answer can state.
	TakeProfitFailures int
	// LastTakeProfitError is why the last take-profit placement failed.
	LastTakeProfitError string
}

// NewDemoVenue builds the adapter.
func NewDemoVenue(reader DemoReader, orderer DemoOrderer, symbol string) (*DemoVenue, error) {
	if reader == nil {
		return nil, errors.New("mvp: the Demo venue needs a read client; reconciliation is not optional")
	}
	if orderer == nil {
		return nil, errors.New("mvp: the Demo venue needs an order client, even a deactivated one")
	}
	if symbol != market.ActiveSymbol() {
		return nil, errors.New("mvp: the Demo venue needs a symbol")
	}
	return &DemoVenue{reader: reader, orderer: orderer, symbol: strings.ToUpper(symbol),
		WorkingType: "MARK_PRICE", families: map[string]bool{}}, nil
}

func (v *DemoVenue) learnFamily(id string, conditional bool) {
	if id == "" {
		return
	}
	v.familyMu.Lock()
	defer v.familyMu.Unlock()
	if v.families == nil {
		v.families = map[string]bool{}
	}
	v.families[id] = conditional
}

// familyOf reports the endpoint family of an id and whether it is KNOWN, from
// a read, a placement or the engine's own id grammar. An unknown id is still
// routed by demo.IsConditionalClientID, but its "unknown order" answer is not
// proof of absence: it may exist on the other endpoint.
func (v *DemoVenue) familyOf(id string) (conditional, known bool) {
	v.familyMu.Lock()
	c, ok := v.families[id]
	v.familyMu.Unlock()
	switch {
	case ok:
		return c, true
	case ownConditionalID.MatchString(id):
		return true, true
	case ownStandardID.MatchString(id):
		return false, true
	}
	return demo.IsConditionalClientID(id), false
}

// releasePendingExit clears the pending-exit guard when the engine has
// resolved exactly that exit from exchange evidence (R3-03).
func (v *DemoVenue) releasePendingExit(id string) {
	if id != "" && v.pendingExit == id {
		v.pendingExit = ""
	}
}

// Activated reports whether mutating calls are permitted, with the reason.
func (v *DemoVenue) Activated() (bool, string) {
	a := v.orderer.Activation()
	return a.Allows() == nil, a.Note
}

// translate maps a demo-plane failure to the engine's typed outcome.
//
// This is where "the venue said no" stops being confused with "we never found
// out". Everything unrecognised arrives here as UNKNOWN and leaves as
// ErrUnknownAck, which holds capacity.
func translateOrderError(err error, what string) error {
	if err == nil {
		return nil
	}
	switch demo.ClassifyOrderError(err) {
	case demo.OrderTerminalReject:
		var ve *demo.VenueError
		code := 0
		if errors.As(err, &ve) {
			code = int(ve.Code)
		}
		return &VenueRejection{Code: code, Message: fmt.Sprintf("%s: %v", what, err), Terminal: true}
	case demo.OrderRetryable:
		var ve *demo.VenueError
		code := 0
		if errors.As(err, &ve) {
			code = int(ve.Code)
		}
		return &VenueRejection{Code: code, Message: fmt.Sprintf("%s: %v", what, err), Terminal: false}
	default:
		// err is wrapped, not merely interpolated with %v, so the mvp layer
		// can still errors.As/errors.Is into the original structured
		// failure (a *demo.VenueError, a transport timeout, demo's own
		// ErrOrderOutcomeUnknown) to build a sanitized, structured reason
		// for durable storage, instead of trusting this error's free-form
		// text.
		return fmt.Errorf("%w: %s: %w", ErrUnknownAck, what, err)
	}
}

func sideWord(s Side) string {
	if s == SideShort {
		return "SELL"
	}
	return "BUY"
}

// SubmitEntry sends the entry order built from the ENRICHED intent, with every
// number as an exact decimal string.
func (v *DemoVenue) SubmitEntry(ctx context.Context, in Intent) (OrderAck, error) {
	if in.Symbol != "" && in.Symbol != v.symbol {
		return OrderAck{}, ErrInvalidMarketData
	}
	if in.QtyExact.Sign() <= 0 {
		return OrderAck{}, &VenueRejection{Message: "the intent carries no exact quantity", Terminal: true}
	}
	req := demo.OrderRequest{
		Side: sideWord(in.Side), Type: "MARKET", Quantity: in.QtyExact.String(),
		ClientOrderID: in.ClientOrderID,
	}
	v.Mutations++
	v.learnFamily(req.ClientOrderID, false)
	rep, err := v.place(ctx, req)
	if err != nil {
		return OrderAck{}, translateOrderError(err, "entry submission")
	}
	return ackFromReport(rep), nil
}

// SubmitProtection places the hard STOP for the quantity actually filled, and
// a distinct take-profit when the intent carries one.
//
// The stop is placed FIRST and its result decides the return value: a
// take-profit failure must never be reported as a protection success, because a
// profit target does not protect anything.
func (v *DemoVenue) SubmitProtection(ctx context.Context, in Intent, filledBaseQty float64) (OrderAck, error) {
	if in.Symbol != "" && in.Symbol != v.symbol {
		return OrderAck{}, ErrInvalidMarketData
	}
	if in.StopExact.Sign() <= 0 {
		return OrderAck{}, &VenueRejection{
			Message: "the intent carries no exact stop price, so no protective order is built", Terminal: true}
	}
	qty, err := DecFromFloat(filledBaseQty, "filled quantity")
	if err != nil {
		return OrderAck{}, &VenueRejection{Message: err.Error(), Terminal: true}
	}
	closing := closingSideFor(in.Side)
	stopID, tpID := protectionClientIDs(in)
	stop := demo.OrderRequest{
		Side: sideWord(closing), Type: "STOP_MARKET", Quantity: qty.String(),
		StopPrice: in.StopExact.String(), ClientOrderID: stopID,
		ReduceOnly: true, WorkingType: v.WorkingType, PriceProtect: true,
	}
	v.Mutations++
	v.learnFamily(stopID, true)
	rep, serr := v.send(ctx, stop, "PROTECTION")
	if serr != nil {
		return OrderAck{}, translateOrderError(serr, "stop placement")
	}
	if in.TakeProfitExact.Sign() > 0 {
		tp := demo.OrderRequest{
			Side: sideWord(closing), Type: "TAKE_PROFIT_MARKET", Quantity: qty.String(),
			StopPrice: in.TakeProfitExact.String(), ClientOrderID: tpID,
			ReduceOnly: true, WorkingType: v.WorkingType, PriceProtect: true,
		}
		v.Mutations++
		v.learnFamily(tpID, true)
		if _, tperr := v.send(ctx, tp, "PROTECTION"); tperr != nil {
			// COUNTED and reported, and NOT treated as a protection failure:
			// the hard stop is in place, which is the part that matters. A
			// missing profit target costs upside; a missing stop costs the
			// account.
			v.TakeProfitFailures++
			v.LastTakeProfitError = tperr.Error()
			return ackFromReport(rep), nil
		}
	}
	return ackFromReport(rep), nil
}

// CancelOrder cancels one order by its stable client order id, on the
// endpoint of its family. "Unknown order" is success ONLY when the family is
// known; for an id of unknown family it may mean "on the other endpoint", so
// it is an UNKNOWN outcome (R3-02).
func (v *DemoVenue) place(ctx context.Context, req demo.OrderRequest) (demo.OrderReport, error) {
	if v.trial != nil {
		if err := v.trial.place(req); err != nil {
			return demo.OrderReport{}, err
		}
	}
	a, err := v.orderer.PlaceOrder(ctx, req)
	if err == nil && v.trial != nil && v.trial.ack(req, a) != nil {
		return demo.OrderReport{}, demo.ErrOrderOutcomeUnknown
	}
	return a, err
}

func (v *DemoVenue) CancelOrder(ctx context.Context, clientOrderID string) error {
	if v.trial != nil {
		algo, known := v.familyOf(clientOrderID)
		if _, ok := v.orderer.(DemoFamilyCanceller); !ok || !known {
			return errTrial
		}
		read := v.reader.OpenOrders
		if algo {
			read = v.reader.OpenAlgoOrders
		}
		orders, err := read(ctx, v.symbol)
		if err != nil {
			return err
		}
		var target demo.OpenOrder
		for _, o := range orders {
			if v.trial.checkOrder(o, algo, false) != nil {
				return errTrial
			}
			if o.ClientOrderID == clientOrderID {
				if target.ClientOrderID != "" {
					return errTrial
				}
				target = o
			}
		}
		if target.ClientOrderID == "" {
			// The read of this order's OWN endpoint family was complete and our
			// order is not in it: the state the caller asked for already holds.
			// Nothing is sent, so nothing is charged and no mutation is counted.
			if err := v.trial.absent(clientOrderID, algo); err != nil {
				return err
			}
			if v.event != nil {
				v.event(ctx, clientOrderID, "CANCEL_ACK", "NOT_FOUND")
			}
			return nil
		}
		if v.trial.checkOrder(target, algo, true) != nil {
			return errTrial
		}
	}
	v.Mutations++
	if v.event != nil {
		v.event(ctx, clientOrderID, "CANCEL_SUBMITTED", "")
	}
	conditional, known := v.familyOf(clientOrderID)
	var err error
	if fc, ok := v.orderer.(DemoFamilyCanceller); ok {
		_, err = fc.CancelOrderFamily(ctx, clientOrderID, conditional)
	} else {
		_, err = v.orderer.CancelOrder(ctx, clientOrderID)
	}
	if err == nil && v.event != nil {
		v.event(ctx, clientOrderID, "CANCEL_ACK", "CANCELED")
	}
	if err != nil {
		var ve *demo.VenueError
		if errors.As(err, &ve) && (ve.Code == -2011 || ve.Code == -2013) {
			if known {
				// Nothing to cancel on the order's own endpoint, which is the
				// state the caller wanted.
				if v.event != nil {
					v.event(ctx, clientOrderID, "CANCEL_ACK", "NOT_FOUND")
				}
				return nil
			}
			if v.event != nil {
				v.event(ctx, clientOrderID, "CANCEL_ACK_UNKNOWN", "UNKNOWN")
			}
			return fmt.Errorf("%w: cancellation of %s: the order family is not known, so an unknown-order "+
				"answer does not prove absence", ErrUnknownAck, clientOrderID)
		}
		// r3: every cancel now ends with a recorded outcome, so a restart can
		// tell a cancel that was answered from one that was not (R2-D).
		if v.event != nil {
			if demo.ClassifyOrderError(err) == demo.OrderUnknown {
				v.event(ctx, clientOrderID, "CANCEL_ACK_UNKNOWN", "UNKNOWN")
			} else {
				v.event(ctx, clientOrderID, "CANCEL_ACK", "REJECTED")
			}
		}
		return translateOrderError(err, "cancellation")
	}
	return nil
}

// ClosePosition closes the exposure with a reduce-only market order.
//
// While an earlier exit's outcome is unknown, no second exit is sent until a
// VALIDATED lookup of that exit proves it did nothing (absent, or terminal with
// no fill). A filled or partly filled earlier exit clears the guard but asks
// for a reconciliation first, because the position has changed (R3-03).
func (v *DemoVenue) ClosePosition(ctx context.Context, side Side, baseQty float64) (OrderAck, error) {
	qty, err := DecFromFloat(baseQty, "quantity to close")
	if err != nil {
		return OrderAck{}, &VenueRejection{Message: err.Error(), Terminal: true}
	}
	if qty.Sign() <= 0 {
		return OrderAck{}, &VenueRejection{Message: "nothing to close", Terminal: true}
	}
	if v.pendingExit != "" {
		old, found, lerr := v.OrderByClientID(ctx, v.pendingExit)
		switch {
		case lerr != nil:
			return OrderAck{}, fmt.Errorf("%w: the earlier exit %s is unverified: %v", ErrUnknownAck, v.pendingExit, lerr)
		case !found:
			v.pendingExit = ""
		case activeOrderStatus(old.Status):
			return OrderAck{}, fmt.Errorf("%w: the earlier exit %s is still working", ErrUnknownAck, v.pendingExit)
		case old.FilledBaseQty > 0:
			v.pendingExit = ""
			return OrderAck{}, fmt.Errorf("%w: the earlier exit filled %v; the position must be re-read",
				ErrReconcileRequired, old.FilledBaseQty)
		default:
			v.pendingExit = ""
		}
	}
	req := demo.OrderRequest{
		Side: sideWord(closingSideFor(side)), Type: "MARKET", Quantity: qty.String(),
		ClientOrderID: fmt.Sprintf("qtrs-exit-%d", time.Now().UTC().UnixNano()), ReduceOnly: true,
	}
	v.Mutations++
	v.learnFamily(req.ClientOrderID, false)
	rep, perr := v.send(ctx, req, "EXIT")
	if perr != nil && demo.ClassifyOrderError(perr) == demo.OrderUnknown {
		v.pendingExit = req.ClientOrderID
	}
	if perr != nil {
		return OrderAck{}, translateOrderError(perr, "exit submission")
	}
	return ackFromReport(rep), nil
}

// OpenOrders is the STANDARD order source.
func (v *DemoVenue) OpenOrders(ctx context.Context) ([]VenueOrder, error) {
	orders, err := v.reader.OpenOrders(ctx, v.symbol)
	if err != nil {
		return nil, err
	}
	out := make([]VenueOrder, 0, len(orders))
	for _, o := range orders {
		if _, real := v.reader.(*demo.Client); real && (o.Symbol != v.symbol || o.ClientOrderID == "" || !activeOrderStatus(o.Status) || o.Status == "" || o.IsConditional()) {
			return nil, ErrInvalidMarketData
		}
		if o.IsConditional() {
			continue
		}
		if v.trial != nil && v.trial.checkOrder(o, false, false) != nil {
			return nil, errTrial
		}
		v.learnFamily(o.ClientOrderID, false)
		out = append(out, venueOrderFrom(o))
	}
	return out, nil
}

// ConditionalOrders is the CONDITIONAL source, read as its own call.
func (v *DemoVenue) ConditionalOrders(ctx context.Context) ([]VenueOrder, error) {
	orders, err := v.reader.OpenAlgoOrders(ctx, v.symbol)
	if err != nil {
		return nil, err
	}
	out := make([]VenueOrder, 0, len(orders))
	for _, o := range orders {
		if !o.IsConditional() || !activeOrderStatus(o.Status) || o.Status == "" {
			return nil, fmt.Errorf("unexpected conditional order type")
		}
		if v.trial != nil && v.trial.checkOrder(o, true, false) != nil {
			return nil, errTrial
		}
		v.learnFamily(o.ClientOrderID, true)
		out = append(out, venueOrderFrom(o))
	}
	return out, nil
}

// Position reads current exposure.
func (v *DemoVenue) Position(ctx context.Context) (VenuePosition, error) {
	positions, err := v.reader.Positions(ctx, v.symbol)
	if err != nil {
		return VenuePosition{}, err
	}
	if _, real := v.reader.(*demo.Client); real {
		if len(positions) > 1 {
			return VenuePosition{}, ErrInvalidMarketData
		}
		for _, p := range positions {
			if p.Symbol != v.symbol || p.PositionSide != "BOTH" {
				return VenuePosition{}, ErrInvalidMarketData
			}
			if _, err := ParseDec(p.UnrealizedProfit); err != nil {
				return VenuePosition{}, ErrInvalidMarketData
			}
			if _, err := ParseDec(p.EntryPrice); err != nil {
				return VenuePosition{}, ErrInvalidMarketData
			}
		}
	}
	out := VenuePosition{Side: SideFlat}
	for _, p := range positions {
		amt, perr := ParseDec(strings.TrimSpace(p.PositionAmt))
		if perr != nil {
			return VenuePosition{}, fmt.Errorf("%w: the venue position amount %q is not an exact decimal",
				ErrInvalidMarketData, p.PositionAmt)
		}
		if amt.IsZero() {
			continue
		}
		side := SideLong
		qty := amt.Float()
		if amt.Sign() < 0 {
			side, qty = SideShort, -qty
		}
		entry := 0.0
		if d, eerr := ParseDec(strings.TrimSpace(p.EntryPrice)); eerr == nil {
			entry = d.Float()
		}
		unrealized := 0.0
		if d, uerr := ParseDec(strings.TrimPrefix(strings.TrimSpace(p.UnrealizedProfit), "-")); uerr == nil {
			unrealized = d.Float()
			if strings.HasPrefix(strings.TrimSpace(p.UnrealizedProfit), "-") {
				unrealized = -unrealized
			}
		}
		out = VenuePosition{Side: side, BaseQty: qty, EntryPrice: entry, UnrealizedQuote: unrealized}
		break
	}
	if v.trial != nil && v.trial.position(out) != nil {
		return VenuePosition{}, errTrial
	}
	return out, nil
}

// Income reports the exchange's own realized result, commission and funding
// since an instant, split by kind.
func (v *DemoVenue) Income(ctx context.Context, since time.Time) (realized, fees, funding float64, err error) {
	entries, ierr := v.orderer.Income(ctx, since, 1000)
	if ierr != nil {
		return 0, 0, 0, ierr
	}
	if len(entries) >= 1000 {
		return 0, 0, 0, ErrInvalidMarketData
	}
	for _, e := range entries {
		raw := strings.TrimSpace(e.Income)
		neg := strings.HasPrefix(raw, "-")
		d, perr := ParseDec(strings.TrimPrefix(raw, "-"))
		if perr != nil {
			return 0, 0, 0, fmt.Errorf("%w: income %q is not an exact decimal", ErrInvalidMarketData, e.Income)
		}
		val := d.Float()
		if neg {
			val = -val
		}
		if v.incomeRecorder != nil {
			if err := v.incomeRecorder(ctx, IncomeRecord{TransactionID: e.TranID, Symbol: e.Symbol, Kind: e.IncomeType, Asset: e.Asset, Amount: val, AtUTC: time.UnixMilli(e.Time)}); err != nil {
				return 0, 0, 0, err
			}
		}
		switch strings.ToUpper(e.IncomeType) {
		case "REALIZED_PNL":
			realized += val
		case "COMMISSION":
			// A commission is reported as a negative income. The accounting
			// treats fees as a positive COST, so the sign is normalised here
			// instead of being subtracted twice somewhere later.
			fees += -val
		case "FUNDING_FEE":
			funding += -val
		}
	}
	return realized, fees, funding, nil
}

// lookupStatus is every status a verified lookup may carry: the standard and
// the conditional enums.
var lookupStatus = map[string]bool{"NEW": true, "PARTIALLY_FILLED": true, "FILLED": true, "CANCELED": true,
	"REJECTED": true, "EXPIRED": true, "EXPIRED_IN_MATCH": true, "TRIGGERING": true, "TRIGGERED": true,
	"FINISHED": true}

// OrderByClientID looks an order up by its stable client id, including history.
// A found answer must describe exactly the requested order on this symbol with
// a known status; anything else is unverified, never evidence (R3-05).
func (v *DemoVenue) OrderByClientID(ctx context.Context, clientOrderID string) (VenueOrder, bool, error) {
	rep, found, err := v.orderer.OrderByClientID(ctx, clientOrderID)
	if err != nil || !found {
		return VenueOrder{}, false, err
	}
	if rep.ClientOrderID != clientOrderID || rep.OrderID <= 0 || !strings.EqualFold(rep.Symbol, v.symbol) ||
		!lookupStatus[strings.ToUpper(strings.TrimSpace(rep.Status))] {
		return VenueOrder{}, false, fmt.Errorf("%w: the lookup of %s answered for another or an incomplete order",
			ErrInvalidMarketData, clientOrderID)
	}
	return venueOrderFromReport(rep), true, nil
}

func ackFromReport(r demo.OrderReport) OrderAck {
	ack := OrderAck{OrderID: r.OrderID, ClientOrderID: r.ClientOrderID, Status: r.Status}
	if d, err := ParseDec(strings.TrimSpace(r.ExecutedQty)); err == nil {
		ack.FilledBaseQty = d.Float()
	}
	if d, err := ParseDec(strings.TrimSpace(r.AvgPrice)); err == nil {
		ack.AvgPrice = d.Float()
	}
	if r.RealizedPnl != nil {
		raw := strings.TrimSpace(*r.RealizedPnl)
		neg := strings.HasPrefix(raw, "-")
		if d, err := ParseDec(strings.TrimPrefix(raw, "-")); err == nil {
			ack.RealizedQuote = d.Float()
			if neg {
				ack.RealizedQuote = -ack.RealizedQuote
			}
		}
	}
	return ack
}

func venueOrderFromReport(r demo.OrderReport) VenueOrder {
	o := VenueOrder{
		ExecutionID: r.ExecutionID, OrderID: r.OrderID, ClientOrderID: r.ClientOrderID, Type: r.Type, Status: r.Status,
		ReduceOnly: r.ReduceOnly, ClosePosition: r.ClosePosition,
	}
	if strings.EqualFold(r.Side, "SELL") {
		o.Side = SideShort
	} else if strings.EqualFold(r.Side, "BUY") {
		o.Side = SideLong
	}
	if d, err := ParseDec(strings.TrimSpace(r.OrigQty)); err == nil {
		o.OrigBaseQty = d.Float()
	}
	if d, err := ParseDec(strings.TrimSpace(r.ExecutedQty)); err == nil {
		o.FilledBaseQty = d.Float()
	}
	if d, err := ParseDec(strings.TrimSpace(r.StopPrice)); err == nil {
		o.StopPrice = d.Float()
	}
	o.Conditional = strings.Contains(strings.ToUpper(r.Type), "STOP") ||
		strings.Contains(strings.ToUpper(r.Type), "TAKE_PROFIT")
	return o
}

func venueOrderFrom(o demo.OpenOrder) VenueOrder {
	out := VenueOrder{
		OrderID: o.OrderID, ClientOrderID: o.ClientOrderID, Type: o.Type, Status: o.Status,
		ReduceOnly: o.ReduceOnly, ClosePosition: o.ClosePosition, Conditional: o.IsConditional(),
	}
	if strings.EqualFold(o.Side, "SELL") {
		out.Side = SideShort
	} else if strings.EqualFold(o.Side, "BUY") {
		out.Side = SideLong
	}
	if d, err := ParseDec(strings.TrimSpace(o.OrigQty)); err == nil {
		out.OrigBaseQty = d.Float()
	}
	if d, err := ParseDec(strings.TrimSpace(o.ExecutedQty)); err == nil {
		out.FilledBaseQty = d.Float()
	}
	if d, err := ParseDec(strings.TrimSpace(o.StopPrice)); err == nil {
		out.StopPrice = d.Float()
	}
	return out
}

var (
	_ ExecutionVenue   = (*DemoVenue)(nil)
	_ VenueIncome      = (*DemoVenue)(nil)
	_ VenueOrderLookup = (*DemoVenue)(nil)
	_ DemoReader       = (*demo.Client)(nil)
	_ DemoOrderer      = (*demo.OrderClient)(nil)
)

func (v *DemoVenue) send(ctx context.Context, req demo.OrderRequest, kind string) (demo.OrderReport, error) {
	if v.reducing != nil {
		q, err := ParseDec(req.Quantity)
		if err != nil || !req.ReduceOnly {
			return demo.OrderReport{}, ErrInvalidMarketData
		}
		v.reducing(ctx, req.ClientOrderID, kind+"_SUBMITTED", "", 0, q)
	} else if v.event != nil {
		v.event(ctx, req.ClientOrderID, kind+"_SUBMITTED", "")
	}
	rep, err := v.place(ctx, req)
	if v.event != nil || v.reducing != nil {
		label, status := kind+"_ACK", rep.Status
		if err != nil {
			status = "REJECTED"
			if demo.ClassifyOrderError(err) == demo.OrderUnknown {
				label += "_UNKNOWN"
				status = "UNKNOWN"
			}
		}
		if v.reducing != nil {
			var fill Dec
			if rep.ExecutedQty != "" {
				f, parseErr := ParseDec(trimNumeric(rep.ExecutedQty))
				if parseErr == nil {
					fill = f
				}
			}
			v.reducing(ctx, req.ClientOrderID, label, status, rep.OrderID, fill)
		} else {
			v.event(ctx, req.ClientOrderID, label, status)
		}
	}
	return rep, err
}
