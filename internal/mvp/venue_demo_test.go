package mvp

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"qtrs/internal/demo"
)

// TESTS FOR THE DEMO VENUE ADAPTER AND THE SUBMISSION QUOTE SOURCE.
//
// Both are driven by in-process fakes of the demo package's read and order
// surfaces. No test here contacts the Demo plane and none places an order; what
// is proven is the translation layer, which is where "the venue refused" and
// "we never found out" are kept apart.

// fakeDemoReader is a scripted DemoReader.
type fakeDemoReader struct {
	positions []demo.Position
	orders    []demo.OpenOrder
	posErr    error
	ordErr    error
	// PositionReads and OrderReads count the calls, so a test can prove the
	// standard and conditional sources were read as SEPARATE calls.
	PositionReads int
	OrderReads    int
}

func (f *fakeDemoReader) Positions(context.Context, string) ([]demo.Position, error) {
	f.PositionReads++
	if f.posErr != nil {
		return nil, f.posErr
	}
	return f.positions, nil
}

func (f *fakeDemoReader) OpenAlgoOrders(ctx context.Context, s string) ([]demo.OpenOrder, error) {
	rows, err := f.OpenOrders(ctx, s)
	var out []demo.OpenOrder
	for _, o := range rows {
		if o.IsConditional() {
			out = append(out, o)
		}
	}
	return out, err
}
func (f *fakeDemoReader) OpenOrders(context.Context, string) ([]demo.OpenOrder, error) {
	f.OrderReads++
	if f.ordErr != nil {
		return nil, f.ordErr
	}
	return f.orders, nil
}

// fakeDemoOrderer is a scripted DemoOrderer.
type fakeDemoOrderer struct {
	activation demo.Activation
	// Placed records every order request in order.
	Placed    []demo.OrderRequest
	Cancelled []string
	// reply decides what each PlaceOrder returns, by index.
	reply  func(n int, r demo.OrderRequest) (demo.OrderReport, error)
	cancel error
	lookup func(id string) (demo.OrderReport, bool, error)
	income []demo.IncomeEntry
	incErr error
}

func (f *fakeDemoOrderer) PlaceOrder(_ context.Context, r demo.OrderRequest) (demo.OrderReport, error) {
	n := len(f.Placed)
	f.Placed = append(f.Placed, r)
	if f.reply == nil {
		return demo.OrderReport{OrderID: int64(100 + n), ClientOrderID: r.ClientOrderID,
			Status: "FILLED", OrigQty: r.Quantity, ExecutedQty: r.Quantity, AvgPrice: "100000.0"}, nil
	}
	return f.reply(n, r)
}

func (f *fakeDemoOrderer) CancelOrder(_ context.Context, id string) (demo.OrderReport, error) {
	f.Cancelled = append(f.Cancelled, id)
	if f.cancel != nil {
		return demo.OrderReport{}, f.cancel
	}
	return demo.OrderReport{ClientOrderID: id, Status: "CANCELED"}, nil
}

func (f *fakeDemoOrderer) OrderByClientID(_ context.Context, id string) (demo.OrderReport, bool, error) {
	if f.lookup == nil {
		return demo.OrderReport{}, false, nil
	}
	return f.lookup(id)
}

func (f *fakeDemoOrderer) Income(context.Context, time.Time, int) ([]demo.IncomeEntry, error) {
	if f.incErr != nil {
		return nil, f.incErr
	}
	return f.income, nil
}

func (f *fakeDemoOrderer) Activation() demo.Activation { return f.activation }

func demoVenue(t *testing.T, r *fakeDemoReader, o *fakeDemoOrderer) *DemoVenue {
	t.Helper()
	v, err := NewDemoVenue(r, o, "XAUUSDT")
	if err != nil {
		t.Fatalf("building the Demo venue failed: %v", err)
	}
	return v
}

func TestTheDemoVenueNeedsBothAReadAndAnOrderClient(t *testing.T) {
	if _, err := NewDemoVenue(nil, &fakeDemoOrderer{}, "XAUUSDT"); err == nil {
		t.Fatal("a venue was built with no read client: reconciliation is not optional")
	}
	if _, err := NewDemoVenue(&fakeDemoReader{}, nil, "XAUUSDT"); err == nil {
		t.Fatal("a venue was built with no order client")
	}
	if _, err := NewDemoVenue(&fakeDemoReader{}, &fakeDemoOrderer{}, " "); err == nil {
		t.Fatal("a venue was built with no symbol")
	}
	// Reads stay available while ordering is off, and the gate state is
	// reportable.
	v := demoVenue(t, &fakeDemoReader{}, &fakeDemoOrderer{activation: demo.Activation{Note: "off"}})
	if ok, note := v.Activated(); ok || note != "off" {
		t.Fatalf("activated=%t note=%q", ok, note)
	}
	if _, err := v.Position(context.Background()); err != nil {
		t.Fatalf("a position read was refused while ordering is off: %v", err)
	}
	if _, err := v.OpenOrders(context.Background()); err != nil {
		t.Fatalf("an order read was refused while ordering is off: %v", err)
	}
}

func TestTheDemoVenueSendsExactDecimalStringsAndAStopBeforeATakeProfit(t *testing.T) {
	o := &fakeDemoOrderer{activation: demo.Activation{PolicyTradingEnabled: true, OperatorApproved: true}}
	v := demoVenue(t, &fakeDemoReader{}, o)

	in := Intent{
		ClientOrderID: "qtrs-entry-1", Side: SideLong,
		QtyExact:        MustParseDec("0.002"),
		StopExact:       MustParseDec("98500.1"),
		TakeProfitExact: MustParseDec("103000.4"),
	}
	ack, err := v.SubmitEntry(context.Background(), in)
	if err != nil {
		t.Fatalf("the entry failed: %v", err)
	}
	if ack.FilledBaseQty != 0.002 {
		t.Fatalf("the ack was not parsed: %+v", ack)
	}
	if _, err := v.SubmitProtection(context.Background(), in, 0.002); err != nil {
		t.Fatalf("protection failed: %v", err)
	}
	if len(o.Placed) != 3 {
		t.Fatalf("%d orders were placed: %+v", len(o.Placed), o.Placed)
	}
	entry, stop, tp := o.Placed[0], o.Placed[1], o.Placed[2]
	if entry.Quantity != "0.002" || entry.Side != "BUY" || entry.Type != "MARKET" {
		t.Fatalf("entry: %+v", entry)
	}
	// The STOP comes first, and it is the one whose result decides the answer.
	if stop.Type != "STOP_MARKET" || stop.StopPrice != "98500.1" || stop.Side != "SELL" {
		t.Fatalf("stop: %+v", stop)
	}
	if !stop.ReduceOnly || stop.WorkingType != "MARK_PRICE" || !stop.PriceProtect {
		t.Fatalf("a protective stop must be reduce-only and triggered on the mark: %+v", stop)
	}
	if stop.ClientOrderID != "qtrs-entry-1-stop" {
		t.Fatalf("the stop has no derivable identity: %+v", stop)
	}
	if tp.Type != "TAKE_PROFIT_MARKET" || tp.StopPrice != "103000.4" {
		t.Fatalf("take profit: %+v", tp)
	}
	// Every number must be a plain decimal string, never float-formatted.
	for _, r := range o.Placed {
		for _, s := range []string{r.Quantity, r.Price, r.StopPrice} {
			if s == "" {
				continue
			}
			if strings.ContainsAny(s, "eE+") {
				t.Fatalf("a number was float-formatted: %q in %+v", s, r)
			}
		}
	}
}

func TestATakeProfitFailureIsNotAProtectionFailureButIsCounted(t *testing.T) {
	o := &fakeDemoOrderer{
		activation: demo.Activation{PolicyTradingEnabled: true, OperatorApproved: true},
		reply: func(n int, r demo.OrderRequest) (demo.OrderReport, error) {
			if r.Type == "TAKE_PROFIT_MARKET" {
				return demo.OrderReport{}, &demo.VenueError{Status: http.StatusBadRequest, Code: -2021}
			}
			return demo.OrderReport{OrderID: 1, ClientOrderID: r.ClientOrderID, Status: "NEW",
				OrigQty: r.Quantity, ExecutedQty: "0", StopPrice: r.StopPrice}, nil
		},
	}
	v := demoVenue(t, &fakeDemoReader{}, o)
	in := Intent{ClientOrderID: "c-1", Side: SideLong, QtyExact: MustParseDec("0.002"),
		StopExact: MustParseDec("98500.1"), TakeProfitExact: MustParseDec("103000.4")}

	if _, err := v.SubmitProtection(context.Background(), in, 0.002); err != nil {
		t.Fatalf("a failed take-profit was reported as a protection failure: %v", err)
	}
	if v.TakeProfitFailures != 1 || v.LastTakeProfitError == "" {
		t.Fatalf("the take-profit failure was not counted: %d %q", v.TakeProfitFailures,
			v.LastTakeProfitError)
	}

	// The other way round: a failed STOP is a protection failure, whatever
	// happens to the take-profit.
	o2 := &fakeDemoOrderer{
		activation: demo.Activation{PolicyTradingEnabled: true, OperatorApproved: true},
		reply: func(_ int, r demo.OrderRequest) (demo.OrderReport, error) {
			if r.Type == "STOP_MARKET" {
				return demo.OrderReport{}, &demo.VenueError{Status: http.StatusBadRequest, Code: -2021}
			}
			return demo.OrderReport{OrderID: 2, ClientOrderID: r.ClientOrderID, Status: "NEW"}, nil
		},
	}
	v2 := demoVenue(t, &fakeDemoReader{}, o2)
	_, err := v2.SubmitProtection(context.Background(), in, 0.002)
	var rej *VenueRejection
	if !errors.As(err, &rej) || !rej.Terminal {
		t.Fatalf("a refused stop produced %v", err)
	}
	// And the take-profit must NOT have been sent after the stop failed: a
	// reduce-only profit target with no stop behind it protects nothing.
	for _, r := range o2.Placed {
		if r.Type == "TAKE_PROFIT_MARKET" {
			t.Fatalf("a take-profit was placed after the stop was refused: %+v", o2.Placed)
		}
	}
}

func TestAProtectiveOrderIsNotBuiltWithoutAnExactStopPrice(t *testing.T) {
	o := &fakeDemoOrderer{activation: demo.Activation{PolicyTradingEnabled: true, OperatorApproved: true}}
	v := demoVenue(t, &fakeDemoReader{}, o)
	cases := map[string]Intent{
		"no stop at all": {ClientOrderID: "c-1", Side: SideLong, QtyExact: MustParseDec("0.002")},
		"a zero stop": {ClientOrderID: "c-1", Side: SideLong, QtyExact: MustParseDec("0.002"),
			StopExact: DecZero},
	}
	for name, in := range cases {
		_, err := v.SubmitProtection(context.Background(), in, 0.002)
		var rej *VenueRejection
		if !errors.As(err, &rej) || !rej.Terminal {
			t.Fatalf("%s produced %v", name, err)
		}
	}
	// An entry with no exact quantity is refused the same way.
	_, err := v.SubmitEntry(context.Background(), Intent{ClientOrderID: "c-1", Side: SideLong})
	var rej *VenueRejection
	if !errors.As(err, &rej) || !rej.Terminal {
		t.Fatalf("an entry with no quantity produced %v", err)
	}
	if len(o.Placed) != 0 {
		t.Fatalf("something was sent anyway: %+v", o.Placed)
	}
}

func TestTheVenueTranslationKeepsRefusalAndUncertaintyApart(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		terminal bool
		typed    bool
	}{
		{"insufficient margin", &demo.VenueError{Status: http.StatusBadRequest, Code: -2019}, true, true},
		{"a rate limit", &demo.VenueError{Status: http.StatusTooManyRequests, Code: -1003}, false, true},
		{"a venue timeout", &demo.VenueError{Status: http.StatusBadRequest, Code: -1007}, false, false},
		{"a transport loss", demo.ErrOrderOutcomeUnknown, false, false},
		{"an opaque failure", errors.New("connection reset"), false, false},
		// DEMO2-4411-001: a required, one-time account-level agreement has not
		// been signed on the venue. Identical retries can never succeed until
		// that is done outside this process, so this is terminal, not an
		// UNKNOWN that would hold capacity and wait for a reconciliation read.
		{"an unsigned required account agreement",
			&demo.VenueError{Status: http.StatusBadRequest, Code: -4411}, true, true},
	}
	for _, c := range cases {
		o := &fakeDemoOrderer{
			activation: demo.Activation{PolicyTradingEnabled: true, OperatorApproved: true},
			reply: func(int, demo.OrderRequest) (demo.OrderReport, error) {
				return demo.OrderReport{}, c.err
			},
		}
		v := demoVenue(t, &fakeDemoReader{}, o)
		_, err := v.SubmitEntry(context.Background(), Intent{ClientOrderID: "c-1", Side: SideLong,
			QtyExact: MustParseDec("0.002")})
		var rej *VenueRejection
		switch {
		case c.typed:
			if !errors.As(err, &rej) {
				t.Fatalf("%s was not translated to a typed rejection: %v", c.name, err)
			}
			if rej.Terminal != c.terminal {
				t.Fatalf("%s terminal=%t, want %t", c.name, rej.Terminal, c.terminal)
			}
		default:
			// Anything not definitively typed must become an UNKNOWN
			// acknowledgement, which holds capacity until the exchange is read.
			if !errors.Is(err, ErrUnknownAck) {
				t.Fatalf("%s produced %v, want an UNKNOWN acknowledgement", c.name, err)
			}
			if errors.As(err, &rej) {
				t.Fatalf("%s was reported as a rejection: %v", c.name, err)
			}
		}
	}
}

func TestCancellingSomethingThatIsNotThereIsSuccess(t *testing.T) {
	for _, code := range []int64{-2011, -2013} {
		o := &fakeDemoOrderer{
			activation: demo.Activation{PolicyTradingEnabled: true, OperatorApproved: true},
			cancel:     &demo.VenueError{Status: http.StatusBadRequest, Code: code},
		}
		v := demoVenue(t, &fakeDemoReader{}, o)
		// r4 (R3-02): absence is success only for an id whose endpoint family
		// is KNOWN, here from the engine's own id grammar.
		if err := v.CancelOrder(context.Background(), "qtrs-long-1"); err != nil {
			t.Fatalf("cancelling an absent order (code %d) produced %v", code, err)
		}
		// For an id of unknown family the same answer may mean "on the other
		// endpoint", so it is UNKNOWN, not success.
		if err := v.CancelOrder(context.Background(), "c-1"); !errors.Is(err, ErrUnknownAck) {
			t.Fatalf("an unknown-family unknown-order answer (code %d) produced %v", code, err)
		}
	}
	// Any other failure is NOT success.
	o := &fakeDemoOrderer{
		activation: demo.Activation{PolicyTradingEnabled: true, OperatorApproved: true},
		cancel:     &demo.VenueError{Status: http.StatusBadRequest, Code: -1003},
	}
	v := demoVenue(t, &fakeDemoReader{}, o)
	if err := v.CancelOrder(context.Background(), "c-1"); err == nil {
		t.Fatal("a rate-limited cancellation was reported as done")
	}
}

func TestTheStandardAndConditionalSourcesAreReadAsSeparateCalls(t *testing.T) {
	r := &fakeDemoReader{orders: []demo.OpenOrder{
		{OrderID: 1, ClientOrderID: "entry-1", Side: "BUY", Type: "LIMIT", Status: "NEW",
			OrigQty: "0.002", ExecutedQty: "0.001"},
		{OrderID: 2, ClientOrderID: "entry-1-stop", Side: "SELL", Type: "STOP_MARKET", Status: "NEW",
			OrigQty: "0.001", ExecutedQty: "0", StopPrice: "98500.1", ReduceOnly: true},
		{OrderID: 3, ClientOrderID: "entry-1-tp", Side: "SELL", Type: "TAKE_PROFIT_MARKET",
			Status: "NEW", OrigQty: "0.001", ExecutedQty: "0", StopPrice: "103000.4", ReduceOnly: true},
	}}
	v := demoVenue(t, r, &fakeDemoOrderer{})

	std, err := v.OpenOrders(context.Background())
	if err != nil {
		t.Fatalf("the standard read failed: %v", err)
	}
	cond, err := v.ConditionalOrders(context.Background())
	if err != nil {
		t.Fatalf("the conditional read failed: %v", err)
	}
	if r.OrderReads != 2 {
		t.Fatalf("the two sources shared %d read(s): they must each be a read that happened",
			r.OrderReads)
	}
	if len(std) != 1 || std[0].ClientOrderID != "entry-1" {
		t.Fatalf("standard: %+v", std)
	}
	if std[0].FilledBaseQty != 0.001 || std[0].OrigBaseQty != 0.002 {
		t.Fatalf("the partial fill was not carried: %+v", std[0])
	}
	if len(cond) != 2 {
		t.Fatalf("conditional: %+v", cond)
	}
	var stops, tps int
	for _, o := range cond {
		if !o.Conditional {
			t.Fatalf("a conditional order is not marked as one: %+v", o)
		}
		switch {
		case isStopOrder(o.Type):
			stops++
			if o.StopPrice != 98500.1 {
				t.Fatalf("the stop trigger was not carried: %+v", o)
			}
		case isTakeProfitOrder(o.Type):
			tps++
		}
	}
	if stops != 1 || tps != 1 {
		t.Fatalf("a take-profit was counted as a stop: stops=%d tps=%d", stops, tps)
	}
}

func TestThePositionReadRefusesANonExactAmountAndCarriesTheUnrealizedResult(t *testing.T) {
	r := &fakeDemoReader{positions: []demo.Position{
		{Symbol: "XAUUSDT", PositionAmt: "0", EntryPrice: "0", UnrealizedProfit: "0"},
		{Symbol: "XAUUSDT", PositionAmt: "-0.002", EntryPrice: "100000.0", UnrealizedProfit: "-1.25"},
	}}
	v := demoVenue(t, r, &fakeDemoOrderer{})
	pos, err := v.Position(context.Background())
	if err != nil {
		t.Fatalf("the position read failed: %v", err)
	}
	if pos.Side != SideShort || pos.BaseQty != 0.002 {
		t.Fatalf("a short position was misread: %+v", pos)
	}
	if pos.EntryPrice != 100000 || pos.UnrealizedQuote != -1.25 {
		t.Fatalf("the exchange's own unrealized result was not carried: %+v", pos)
	}

	// A flat account is flat, not an error.
	r2 := &fakeDemoReader{positions: []demo.Position{{PositionAmt: "0"}}}
	pos, err = demoVenue(t, r2, &fakeDemoOrderer{}).Position(context.Background())
	if err != nil || pos.Side != SideFlat || pos.BaseQty != 0 {
		t.Fatalf("a flat account read as %+v (%v)", pos, err)
	}

	// An amount that is not an exact decimal is refused, NOT rounded: a
	// position size nobody can state exactly cannot be protected exactly.
	for _, amt := range []string{"abc", "2e-3", "", "0,002"} {
		r3 := &fakeDemoReader{positions: []demo.Position{{PositionAmt: amt}}}
		if _, err := demoVenue(t, r3, &fakeDemoOrderer{}).Position(context.Background()); err == nil {
			t.Fatalf("the position amount %q was accepted", amt)
		}
	}
	// A failed read is an error, never a flat account.
	r4 := &fakeDemoReader{posErr: errors.New("read failed")}
	if _, err := demoVenue(t, r4, &fakeDemoOrderer{}).Position(context.Background()); err == nil {
		t.Fatal("a failed position read was reported as flat")
	}
}

func TestTheIncomeReadKeepsRealizedFeesAndFundingApartAndSignsCostsAsCosts(t *testing.T) {
	o := &fakeDemoOrderer{income: []demo.IncomeEntry{
		{IncomeType: "REALIZED_PNL", Income: "-1.25"},
		{IncomeType: "REALIZED_PNL", Income: "3.50"},
		{IncomeType: "COMMISSION", Income: "-0.04"},
		{IncomeType: "COMMISSION", Income: "-0.08"},
		{IncomeType: "FUNDING_FEE", Income: "-0.02"},
		{IncomeType: "FUNDING_FEE", Income: "0.01"},
		{IncomeType: "TRANSFER", Income: "1000"},
	}}
	v := demoVenue(t, &fakeDemoReader{}, o)
	realized, fees, funding, err := v.Income(context.Background(), time.Now().UTC().Add(-time.Hour))
	if err != nil {
		t.Fatalf("the income read failed: %v", err)
	}
	if realized != 2.25 {
		t.Fatalf("realized=%v, want 2.25", realized)
	}
	// Commissions arrive as negative income and are reported as a POSITIVE
	// cost, so nothing subtracts them twice later.
	if fees != 0.12 {
		t.Fatalf("fees=%v, want 0.12 as a positive cost", fees)
	}
	if funding != 0.01 {
		t.Fatalf("funding=%v, want 0.01 as a net positive cost", funding)
	}

	// A transfer must NOT have been counted as a trading result.
	if realized > 100 {
		t.Fatalf("a transfer was counted as realized PnL: %v", realized)
	}
	// An unparseable income figure is refused rather than silently skipped.
	o.income = []demo.IncomeEntry{{IncomeType: "REALIZED_PNL", Income: "1.2e3"}}
	if _, _, _, err := v.Income(context.Background(), time.Now()); err == nil {
		t.Fatal("an inexact income figure was accepted")
	}
	o.income = nil
	o.incErr = errors.New("income read failed")
	if _, _, _, err := v.Income(context.Background(), time.Now()); err == nil {
		t.Fatal("a failed income read was reported as zero income")
	}
}

func TestTheOrderLookupDistinguishesAbsenceFromAFailedRead(t *testing.T) {
	o := &fakeDemoOrderer{lookup: func(id string) (demo.OrderReport, bool, error) {
		if id == "known" {
			return demo.OrderReport{OrderID: 7, ClientOrderID: id, Symbol: "XAUUSDT", Status: "FILLED", Side: "BUY",
				OrigQty: "0.002", ExecutedQty: "0.002", Type: "MARKET"}, true, nil
		}
		if id == "broken" {
			return demo.OrderReport{}, false, errors.New("lookup failed")
		}
		return demo.OrderReport{}, false, nil
	}}
	v := demoVenue(t, &fakeDemoReader{}, o)

	got, found, err := v.OrderByClientID(context.Background(), "known")
	if err != nil || !found {
		t.Fatalf("a known order was not found: %v %t", err, found)
	}
	if got.FilledBaseQty != 0.002 || got.Side != SideLong {
		t.Fatalf("the order was misread: %+v", got)
	}
	if _, found, err = v.OrderByClientID(context.Background(), "absent"); err != nil || found {
		t.Fatalf("an absent order: found=%t err=%v", found, err)
	}
	if _, found, err = v.OrderByClientID(context.Background(), "broken"); err == nil || found {
		t.Fatalf("a failed lookup was read as a proven absence: found=%t err=%v", found, err)
	}
}

// --- the submission quote source -------------------------------------------

type fakeQuoteReader struct {
	book     demo.BookTicker
	filters  demo.SymbolFilters
	bookErr  error
	filtErr  error
	BookRead int
	FiltRead int
}

func (f *fakeQuoteReader) BookTicker(context.Context, string) (demo.BookTicker, error) {
	f.BookRead++
	if f.bookErr != nil {
		return demo.BookTicker{}, f.bookErr
	}
	return f.book, nil
}

func (f *fakeQuoteReader) ExchangeFilters(context.Context, string) (demo.SymbolFilters, error) {
	f.FiltRead++
	if f.filtErr != nil {
		return demo.SymbolFilters{}, f.filtErr
	}
	return f.filters, nil
}

func goodFilters() demo.SymbolFilters {
	return demo.SymbolFilters{
		Symbol: "XAUUSDT", ContractType: "TRADIFI_PERPETUAL", Status: "TRADING", TickSize: "0.10", StepSize: "0.0001",
		MinQty: "0.0001", MaxQty: "1000", MinNotional: "50", MarketMaxQty: "120",
	}
}

func TestTheSubmissionQuoteIsReadFreshFromTheExecutionPlaneWithItsOwnFilters(t *testing.T) {
	at := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	r := &fakeQuoteReader{
		book: demo.BookTicker{Symbol: "XAUUSDT", BidPrice: "100499.9", AskPrice: "100500.1",
			Time: at.Add(-2 * time.Second).UnixMilli()},
		filters: goodFilters(),
	}
	q, err := NewDemoQuotes(r, "XAUUSDT", func() time.Time { return at })
	if err != nil {
		t.Fatalf("building the quote source failed: %v", err)
	}
	q.MarkPrice = func(context.Context) MarketObservation {
		return MarketObservation{Present: true, Value: 100500, AsOfUTC: at.Add(-time.Second),
			Source: "public-production-mark-price"}
	}

	got, err := q.Quote(context.Background(), 100480)
	if err != nil {
		t.Fatalf("the quote failed: %v", err)
	}
	if got.DemoBid != 100499.9 || got.DemoAsk != 100500.1 {
		t.Fatalf("the book was misread: %+v", got)
	}
	if got.PublicMark != 100500 {
		t.Fatalf("the public mark was not attached: %+v", got)
	}
	if got.Symbol != "XAUUSDT" || got.Source == "" {
		t.Fatalf("the quote does not name its market and plane: %+v", got)
	}
	// The VENUE'S timestamp, not ours: a local clock cannot make a stale quote
	// fresh.
	if !got.AsOfUTC.Equal(at.Add(-2 * time.Second)) {
		t.Fatalf("the quote carries the wrong time: %s", got.AsOfUTC)
	}
	// Filters are read for THIS submission, exactly as the venue publishes
	// them.
	if r.FiltRead != 1 || r.BookRead != 1 {
		t.Fatalf("reads: book=%d filters=%d", r.BookRead, r.FiltRead)
	}
	f := got.Filters
	if f.TickSize.String() != "0.1" || f.StepSize.String() != "0.0001" ||
		f.MinNotional.String() != "50" || f.MarketMaxQty.String() != "120" {
		t.Fatalf("the filters were not carried exactly: %+v", f)
	}
	if !f.AsOfUTC.Equal(at) {
		t.Fatalf("the filters carry no read time: %+v", f)
	}
	if q.LastFilters().TickSize.Cmp(f.TickSize) != 0 {
		t.Fatal("the last filter set was not recorded")
	}

	// A second quote re-reads both: nothing is served from a cache.
	if _, err := q.Quote(context.Background(), 100480); err != nil {
		t.Fatalf("the second quote failed: %v", err)
	}
	if r.FiltRead != 2 || r.BookRead != 2 {
		t.Fatalf("a quote was served from a cache: book=%d filters=%d", r.BookRead, r.FiltRead)
	}
}

func TestAQuoteIsRefusedWheneverItCannotBeTrusted(t *testing.T) {
	at := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	mark := func(context.Context) MarketObservation {
		return MarketObservation{Present: true, Value: 100500, AsOfUTC: at, Source: "mark"}
	}
	build := func(r *fakeQuoteReader, m func(context.Context) MarketObservation) *DemoQuotes {
		q, err := NewDemoQuotes(r, "XAUUSDT", func() time.Time { return at })
		if err != nil {
			t.Fatalf("building the quote source failed: %v", err)
		}
		q.MarkPrice = m
		return q
	}
	goodBook := demo.BookTicker{Symbol: "XAUUSDT", BidPrice: "100499.9", AskPrice: "100500.1"}

	cases := map[string]struct {
		reader *fakeQuoteReader
		mark   func(context.Context) MarketObservation
	}{
		"the book read failed": {&fakeQuoteReader{bookErr: errors.New("boom"), filters: goodFilters()}, mark},
		"the filter read failed": {&fakeQuoteReader{book: goodBook,
			filtErr: errors.New("boom")}, mark},
		"the bid is not an exact decimal": {&fakeQuoteReader{
			book:    demo.BookTicker{Symbol: "XAUUSDT", BidPrice: "1.0e5", AskPrice: "100500.1"},
			filters: goodFilters()}, mark},
		"the ask is not an exact decimal": {&fakeQuoteReader{
			book:    demo.BookTicker{Symbol: "XAUUSDT", BidPrice: "100499.9", AskPrice: "abc"},
			filters: goodFilters()}, mark},
		"no mark price source is wired": {&fakeQuoteReader{book: goodBook, filters: goodFilters()}, nil},
		"the mark price is unavailable": {&fakeQuoteReader{book: goodBook, filters: goodFilters()},
			func(context.Context) MarketObservation {
				return MissingObservation("the mark read failed")
			}},
	}
	for name, c := range cases {
		if _, err := build(c.reader, c.mark).Quote(context.Background(), 100480); err == nil {
			t.Fatalf("%s produced a usable quote", name)
		}
	}

	// A filter set that is incomplete, inexact, or for a symbol that is not
	// trading is refused rather than treated as "no restriction".
	bad := map[string]func(demo.SymbolFilters) demo.SymbolFilters{
		"no tick size":    func(f demo.SymbolFilters) demo.SymbolFilters { f.TickSize = ""; return f },
		"no step size":    func(f demo.SymbolFilters) demo.SymbolFilters { f.StepSize = ""; return f },
		"no minimum qty":  func(f demo.SymbolFilters) demo.SymbolFilters { f.MinQty = ""; return f },
		"no maximum qty":  func(f demo.SymbolFilters) demo.SymbolFilters { f.MaxQty = ""; return f },
		"no min notional": func(f demo.SymbolFilters) demo.SymbolFilters { f.MinNotional = ""; return f },
		"an inexact tick": func(f demo.SymbolFilters) demo.SymbolFilters { f.TickSize = "1e-1"; return f },
		"a halted symbol": func(f demo.SymbolFilters) demo.SymbolFilters { f.Status = "HALT"; return f },
		"a symbol with no status": func(f demo.SymbolFilters) demo.SymbolFilters {
			f.Status = ""
			return f
		},
	}
	for name, mutate := range bad {
		r := &fakeQuoteReader{book: goodBook, filters: mutate(goodFilters())}
		if _, err := build(r, mark).Quote(context.Background(), 100480); !errors.Is(err, ErrInvalidQuote) {
			t.Fatalf("%s produced %v", name, err)
		}
	}

	// A quote source cannot be built without a reader or a symbol.
	if _, err := NewDemoQuotes(nil, "XAUUSDT", nil); err == nil {
		t.Fatal("a quote source was built with no reader")
	}
	if _, err := NewDemoQuotes(&fakeQuoteReader{}, " ", nil); err == nil {
		t.Fatal("a quote source was built with no symbol")
	}
}

func TestAQuoteWithNoDecisionPriceStatesThatTheSlippageCheckIsANoOp(t *testing.T) {
	at := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	r := &fakeQuoteReader{
		book:    demo.BookTicker{Symbol: "XAUUSDT", BidPrice: "100499.9", AskPrice: "100500.1"},
		filters: goodFilters(),
	}
	q, err := NewDemoQuotes(r, "XAUUSDT", func() time.Time { return at })
	if err != nil {
		t.Fatalf("building the quote source failed: %v", err)
	}
	q.MarkPrice = func(context.Context) MarketObservation {
		return MarketObservation{Present: true, Value: 100500, AsOfUTC: at, Source: "mark"}
	}
	got, err := q.Quote(context.Background(), 0)
	if err != nil {
		t.Fatalf("the quote failed: %v", err)
	}
	if got.DecisionPrice != got.Mid() {
		t.Fatalf("with no decision price the reference must be the mid: %v vs %v",
			got.DecisionPrice, got.Mid())
	}
	if got.SlippageBps() != 0 {
		t.Fatalf("the slippage check must be an explicit no-op, got %v bps", got.SlippageBps())
	}
}
