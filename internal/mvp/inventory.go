package mvp

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"qtrs/internal/demo"
	"qtrs/internal/market"
)

// THE ACCOUNT-WIDE INVENTORY (Group D).
//
// The single-position scope of this package is only true if NOTHING else holds
// exposure on the account. A per-symbol read can never establish that: it
// cannot see a position or a resting order on another symbol, and an account
// that carries one is not an account this run may size a position on.
//
// This survey is therefore ACCOUNT-WIDE, and it is:
//
//   - READ-ONLY. It calls position risk, the standard order book and the
//     conditional order book, and nothing else. It cancels nothing, places
//     nothing and changes no setting.
//   - BOUNDED. Every read is capped, and a reply at the cap is treated as a
//     read that could not be completed, never as a complete picture.
//   - FAIL-CLOSED. A failed read, an unparsable figure or anything foreign
//     leaves ReadOK false or ForeignExposureFound true, and admission refuses.
//     Absence of evidence is never read as evidence of absence.
//
// InventoryReader is the read-only account surface this survey needs. It is an
// interface so the same code runs against the venue client and against a
// loopback fixture with no change.
type InventoryReader interface {
	// Positions with an empty symbol reads position risk ACCOUNT-WIDE.
	Positions(ctx context.Context, symbol string) ([]demo.Position, error)
	// OpenOrders with an empty symbol reads the standard book ACCOUNT-WIDE.
	OpenOrders(ctx context.Context, symbol string) ([]demo.OpenOrder, error)
	// AccountAlgoOrders reads the entire conditional book.
	AccountAlgoOrders(ctx context.Context) ([]demo.OpenOrder, error)
}

// MaxInventoryRows bounds each inventory read. A venue reply at or above the
// bound is treated as incomplete: a truncated survey proves nothing.
const MaxInventoryRows = 500

// AccountInventory is what the survey actually observed.
type AccountInventory struct {
	// ReadOK is true only when EVERY read in the survey completed and every
	// figure in it parsed. It is the input to the admission predicate.
	ReadOK bool
	// ForeignExposureFound is true when the account carries a position or a
	// live order on anything other than the active asset.
	ForeignExposureFound bool
	// ForeignSymbols names what was found, so the refusal is actionable.
	ForeignSymbols []string
	// ActivePositionBaseQty is the absolute size held on the active asset,
	// and ActiveOrders counts its live standard and conditional orders.
	ActivePositionBaseQty   float64
	ActiveStandardOrders    int
	ActiveConditionalOrders int
	// ConditionalScope names the symbols the conditional book was read for.
	ConditionalScope []string
	// Notes state, in words, what was read and what could not be.
	Notes []string
}

// ReadAccountInventory performs the survey. It never returns a partially
// trusted result: on any failure ReadOK is false and the reason is in Notes.
func ReadAccountInventory(ctx context.Context, r InventoryReader) (AccountInventory, error) {
	var out AccountInventory
	if r == nil {
		out.Notes = append(out.Notes, "no account read is wired, so the account-wide inventory is UNKNOWN")
		return out, errors.New("mvp: the account-wide inventory needs a read-only account source")
	}
	active := strings.ToUpper(market.ActiveSymbol())
	foreign := map[string]struct{}{}

	positions, err := r.Positions(ctx, "")
	if err != nil {
		out.Notes = append(out.Notes, "the account-wide position read failed: "+err.Error())
		return out, err
	}
	if len(positions) >= MaxInventoryRows {
		out.Notes = append(out.Notes, "the account-wide position read returned the row bound, so it is "+
			"treated as incomplete")
		return out, fmt.Errorf("mvp: the account-wide position read returned %d rows at the bound of %d, "+
			"so the inventory is incomplete", len(positions), MaxInventoryRows)
	}
	for _, p := range positions {
		if strings.TrimSpace(p.Symbol) == "" {
			return out, ErrInvalidMarketData
		}
		qty, perr := strconv.ParseFloat(strings.TrimSpace(p.PositionAmt), 64)
		if perr != nil || isNaNOrInf(qty) {
			out.Notes = append(out.Notes, "a position row carried an unreadable size, so the inventory is "+
				"UNKNOWN")
			return out, fmt.Errorf("%w: unreadable position size %q for %s", ErrInvalidMarketData,
				p.PositionAmt, p.Symbol)
		}
		if qty == 0 {
			continue
		}
		if sym := strings.ToUpper(strings.TrimSpace(p.Symbol)); sym != active {
			foreign[sym] = struct{}{}
			continue
		}
		if qty < 0 {
			qty = -qty
		}
		out.ActivePositionBaseQty += qty
	}

	standard, err := r.OpenOrders(ctx, "")
	if err != nil {
		out.Notes = append(out.Notes, "the account-wide standard order read failed: "+err.Error())
		return out, err
	}
	if len(standard) >= MaxInventoryRows {
		out.Notes = append(out.Notes, "the account-wide standard order read returned the row bound, so it "+
			"is treated as incomplete")
		return out, fmt.Errorf("mvp: the account-wide standard order read returned %d rows at the bound of "+
			"%d, so the inventory is incomplete", len(standard), MaxInventoryRows)
	}
	for _, o := range standard {
		if strings.TrimSpace(o.Symbol) == "" || o.OrderID <= 0 || o.ClientOrderID == "" || o.Status == "" {
			return out, ErrInvalidMarketData
		}
		if sym := strings.ToUpper(strings.TrimSpace(o.Symbol)); sym != active {
			foreign[sym] = struct{}{}
			continue
		}
		out.ActiveStandardOrders++
	}

	conditional, err := r.AccountAlgoOrders(ctx)
	if err != nil {
		out.Notes = append(out.Notes, "the account-wide conditional order read failed: "+err.Error())
		return out, err
	}
	if len(conditional) >= MaxInventoryRows {
		out.Notes = append(out.Notes, "the conditional order read returned the row bound, so it is treated "+
			"as incomplete")
		return out, fmt.Errorf("mvp: the conditional order read returned %d rows at the bound of %d, so "+
			"the inventory is incomplete", len(conditional), MaxInventoryRows)
	}
	for _, o := range conditional {
		if strings.TrimSpace(o.Symbol) == "" || o.OrderID <= 0 || o.ClientOrderID == "" || o.Status == "" {
			return out, ErrInvalidMarketData
		}
		if sym := strings.ToUpper(strings.TrimSpace(o.Symbol)); sym != active {
			foreign[sym] = struct{}{}
			continue
		}
		out.ActiveConditionalOrders++
	}
	out.ConditionalScope = []string{"ACCOUNT_WIDE"}

	for sym := range foreign {
		out.ForeignSymbols = append(out.ForeignSymbols, sym)
	}
	sort.Strings(out.ForeignSymbols)
	out.ForeignExposureFound = len(out.ForeignSymbols) > 0
	out.ReadOK = true
	if out.ForeignExposureFound {
		out.Notes = append(out.Notes, "the account carries exposure or live orders outside the active "+
			"asset: "+strings.Join(out.ForeignSymbols, ", ")+". No new entry is admitted, and this run "+
			"touches none of it")
	}
	out.Notes = append(out.Notes, fmt.Sprintf(
		"account-wide inventory read: positions %d rows, standard orders %d rows, conditional orders %d "+
			"rows account-wide",
		len(positions), len(standard), len(conditional)))
	return out, nil
}
